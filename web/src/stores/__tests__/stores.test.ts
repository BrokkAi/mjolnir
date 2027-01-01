import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { isSummaryRow, type ActionResult, type ViewerFrame, type ViewerSession, type WireSessionRow } from '../../api/types';
import {
  FakeEventSource,
  cursor,
  entry,
  flush,
  jsonResponse,
  liveRow,
  mockFetch,
  snapshot,
  summaryRow,
  transcript,
} from '../../test-utils';
import { MIN_BACKOFF_MS } from '../../api/events';
import { visiblePriorityNotificationCount } from '../priorityNotifications';
import { configureLanguage } from '../../l10n';
import { hasStartupAttention } from '../selectors';
import { DETAIL_RETRY_BACKOFF_MS, pruneElicitationSubmissionsForSessions, retainSessionDetail, selectDetailError, selectSessionRow, useSessionStore } from '../useSessionStore';
import { clearElicitationDraft, loadElicitationDraft, saveElicitationDraft } from '../../features/elicitation/elicitationDrafts';
import {
  TRANSCRIPT_CACHE_CAPACITY,
  applyTranscriptResponse,
  emptyTranscript,
  startTranscriptSync,
  useTranscriptStore,
  visibleOlderItems,
} from '../useTranscriptStore';
import { installUiListeners, isImplicitRoute, parseRoute, routeHash, useUiStore, type Route } from '../useUiStore';

const v = (latest_seq: number, presentation_key = 'k') => ({ latest_seq, presentation_key });
const sessions = () => useSessionStore.getState();
/** Notifications the person still sees waiting: the daemon's, less those being dismissed here. */
const waitingCount = () => visiblePriorityNotificationCount(sessions().meta?.priority_notifications, sessions().pendingPriorityActions);
const transcripts = () => useTranscriptStore.getState();

function delta(
  from: number,
  to: number,
  extra: Partial<Extract<ViewerFrame, { kind: 'delta' }>> = {},
): Extract<ViewerFrame, { kind: 'delta' }> {
  return {
    kind: 'delta',
    from: cursor(from),
    cursor: cursor(to),
    metadata: { revision: to, server_time_ms: to, generated_at: `t${to}` },
    sessions: [],
    detail_changed: [],
    interned: {},
    ...extra,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
}

function resetStores() {
  sessions().handleSignedOut();
  // No pane stays mounted between tests.
  useTranscriptStore.setState({ watchedIds: [] });
  useUiStore.setState({ layers: [], toasts: [], drawerOpen: false });
  location.hash = '';
}

beforeEach(() => {
  FakeEventSource.reset();
  vi.stubGlobal('EventSource', FakeEventSource);
  resetStores();
});

afterEach(() => {
  resetStores();
  vi.unstubAllGlobals();
});

describe('session store: snapshot and stream frames', () => {
  it('preserves maps on metadata-only deltas', () => {
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
    const before = sessions();
    sessions().applyFrame(delta(1, 2));
    expect(sessions().sessionsById).toBe(before.sessionsById);
    expect(sessions().details).toBe(before.details);
    expect(sessions().conversationVersions).toBe(before.conversationVersions);
  });

  it('hydrates absent rows separately and removes them on live entry', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    mockFetch({ '/api/v1/sessions/s1/row': () => jsonResponse({ row: liveRow('s1') }) });
    await sessions().ensureSessionDetail('s1');
    expect(sessions().details['s1']?.row).toBeDefined();
    expect(sessions().sessionsById.s1).toBeUndefined();
    sessions().applyFrame(delta(1, 2, { sessions: [['s1', liveRow('s1')]] }));
    expect(sessions().details['s1']?.row).toBeUndefined();
    expect(sessions().sessionsById.s1).toBeDefined();
  });

  it('keeps elicitation state for loaded on-demand detail rows while another card prunes', async () => {
    sessions().applySnapshot(snapshot([liveRow('parent-1')], { sequence: 1 }));
    const fields = [{ id: 'reason', title: 'Reason', kind: 'text' as const, required: false }];
    const child1 = liveRow('child-1', { pending_elicitations: [{ id: 'perm-1', message: 'One?', fields }] });
    const child2 = liveRow('child-2', { pending_elicitations: [{ id: 'perm-2', message: 'Two?', fields }] });
    mockFetch({
      '/api/v1/sessions/child-1/row': () => jsonResponse({ row: child1 }),
      '/api/v1/sessions/child-2/row': () => jsonResponse({ row: child2 }),
    });
    await sessions().ensureSessionDetail('child-1');
    await sessions().ensureSessionDetail('child-2');
    useUiStore.getState().setElicitationSubmission('child-1', 'perm-1', { status: 'answered' });
    useUiStore.getState().setElicitationSubmission('child-2', 'perm-2', { status: 'answered' });
    saveElicitationDraft('child-1', 'perm-1', { values: { reason: 'one' }, step: 0 }, new Set());
    saveElicitationDraft('child-2', 'perm-2', { values: { reason: 'two' }, step: 0 }, new Set());
    const child1Row = sessions().details['child-1']?.row;
    pruneElicitationSubmissionsForSessions(sessions().sessionsById, child1Row);
    expect(useUiStore.getState().elicitationSubmissions['child-1:perm-1']?.status).toBe('answered');
    expect(useUiStore.getState().elicitationSubmissions['child-2:perm-2']?.status).toBe('answered');
    expect(loadElicitationDraft('child-1', 'perm-1')).not.toBeNull();
    expect(loadElicitationDraft('child-2', 'perm-2')).not.toBeNull();

    useSessionStore.setState(state => {
      const details = { ...state.details };
      delete details['child-2'];
      return { details, onDemandOrder: state.onDemandOrder.filter(id => id !== 'child-2') };
    });
    pruneElicitationSubmissionsForSessions(sessions().sessionsById, child1Row);
    expect(useUiStore.getState().elicitationSubmissions['child-1:perm-1']?.status).toBe('answered');
    expect(useUiStore.getState().elicitationSubmissions['child-2:perm-2']).toBeUndefined();
    expect(loadElicitationDraft('child-1', 'perm-1')).not.toBeNull();
    expect(loadElicitationDraft('child-2', 'perm-2')).toBeNull();
    clearElicitationDraft('child-1', 'perm-1');
  });

  it('allows a fresh detail read after an accepted destroy fails', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    const release = retainSessionDetail('s1');
    mockFetch({ '/api/v1/sessions/s1/row': () => jsonResponse({ row: liveRow('s1') }) });
    sessions().noteDestroyRequested('s1');
    await sessions().ensureSessionDetail('s1', { force: true });
    expect(selectSessionRow(sessions(), 's1')).toBeDefined();
    release();
  });

  it('evicts least recently used stopped rows and force refreshes', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    const routes = Object.fromEntries(Array.from({ length: 65 }, (_, i) => [
      `/api/v1/sessions/s${i}/row`, () => jsonResponse({ row: liveRow(`s${i}`) }),
    ]));
    const { calls } = mockFetch(routes);
    for (let i = 0; i < 64; i++) await sessions().ensureSessionDetail(`s${i}`);
    await sessions().ensureSessionDetail('s0');
    await sessions().ensureSessionDetail('s64');
    expect(sessions().onDemandOrder).toHaveLength(64);
    expect(sessions().details['s1']?.row).toBeUndefined();
    expect(sessions().details['s0']?.row).toBeDefined();
    await sessions().ensureSessionDetail('s0', { force: true });
    expect(calls.filter(call => call.url.endsWith('/s0/row'))).toHaveLength(3);
  });

  it('never evicts a retained on-demand session row until released', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    const routes = Object.fromEntries(Array.from({ length: 67 }, (_, i) => [
      `/api/v1/sessions/s${i}/row`, () => jsonResponse({ row: liveRow(`s${i}`) }),
    ]));
    mockFetch(routes);
    const release = retainSessionDetail('s0');
    await sessions().ensureSessionDetail('s0');
    for (let i = 1; i <= 65; i++) await sessions().ensureSessionDetail(`s${i}`);
    expect(sessions().details['s0']?.row).toBeDefined();
    expect(sessions().details['s1']?.row).toBeUndefined();
    release();
    await sessions().ensureSessionDetail('s66');
    expect(sessions().details['s0']?.row).toBeUndefined();
  });

  it('revalidates cached stopped rows and evicts them on 404', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    let request = 0;
    mockFetch({ '/api/v1/sessions/s1/row': () => {
      request++;
      return request === 3 ? new Response(JSON.stringify({ error: 'Not found' }), { status: 404 }) : jsonResponse({ row: liveRow('s1', { title: `Version ${request}` }) });
    } });
    await sessions().ensureSessionDetail('s1');
    await sessions().ensureSessionDetail('s1');
    expect(sessions().details['s1']?.row?.title).toBe('Version 2');
    await expect(sessions().ensureSessionDetail('s1')).rejects.toThrow();
    expect(sessions().details['s1']?.row).toBeUndefined();
    expect(sessions().onDemandOrder).not.toContain('s1');
    expect(sessions().details['s1']).toBeUndefined();
  });

  it('fetches a removed live row into the stopped cache and records missing rows', async () => {
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
    mockFetch({
      '/api/v1/sessions/s1/row': () => jsonResponse({ row: liveRow('s1', { lifecycle: 'suspended' }) }),
      '/api/v1/sessions/missing/row': () => new Response(JSON.stringify({ error: 'Not found' }), { status: 404 }),
    });
    sessions().applyFrame(delta(1, 2, { sessions: [['s1', null]] }));
    expect(sessions().sessionRemovalEpoch).toBe(1);
    await sessions().ensureSessionDetail('s1', { force: true });
    expect(sessions().details['s1']?.row?.lifecycle).toBe('suspended');
    await expect(sessions().ensureSessionDetail('missing')).rejects.toThrow();
    expect(sessions().details['missing']).toBeUndefined();
  });

  it('opens Priority at startup for a failure without inflating the Decisions badge', () => {
    const base = liveRow('failed', { attention: 'failed' });
    const failed = { ...base, verdict: { ...base.verdict, needs_person: true } };
    sessions().applySnapshot(snapshot([failed], { sequence: 1 }));
    expect(waitingCount()).toBe(0);
    expect(hasStartupAttention(sessions())).toBe(true);
    sessions().applySnapshot(snapshot([{ ...failed, notifications_ignored: true }], { sequence: 2 }));
    expect(waitingCount()).toBe(0);
    expect(hasStartupAttention(sessions())).toBe(false);
  });

  it('tracks live versus historical Activity failures for startup attention', () => {
    const item = { id: 'failure:s1:1', session_id: 's1', kind: 'failure' as const, created_at_ms: 1, historical: false, actions: { open_session: true } };
    const activity = { incarnation: 'inc', revision: 1, read_through_seq: 0, high_water_seq: 1, unread_count: 1, items: [item] };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
    sessions().applyFrame(delta(1, 2, { metadata: { revision: 2, server_time_ms: 2, generated_at: 't', priority_activity: activity } }));
    expect(waitingCount()).toBe(0);
    expect(hasStartupAttention(sessions())).toBe(true);
    sessions().applyFrame(delta(2, 3, { metadata: {
      revision: 3, server_time_ms: 3, generated_at: 't',
      priority_activity: { ...activity, revision: 2, items: [{ ...item, historical: true }] },
    } }));
    expect(waitingCount()).toBe(0);
    expect(hasStartupAttention(sessions())).toBe(false);
  });

  it('preserves skipped FIFO order across session removal and snapshot omission', () => {
    useUiStore.setState({ skippedPriorityIds: [] });
    useUiStore.getState().skipPriority('decision:one');
    useUiStore.getState().skipPriority('decision:two');
    sessions().applySnapshot(snapshot([liveRow('s1'), liveRow('s2')], { sequence: 1 }));
    sessions().applyFrame(delta(1, 2, { sessions: [['s1', null]] }));
    expect(useUiStore.getState().skippedPriorityIds).toEqual(['decision:one', 'decision:two']);
    sessions().applySnapshot(snapshot([liveRow('s2')], { sequence: 3 }));
    expect(useUiStore.getState().skippedPriorityIds).toEqual(['decision:one', 'decision:two']);
    sessions().applySnapshot(snapshot([liveRow('s1'), liveRow('s2')], { sequence: 4 }));
    expect(useUiStore.getState().skippedPriorityIds).toEqual(['decision:one', 'decision:two']);
    useUiStore.getState().skipPriority('decision:one');
    expect(useUiStore.getState().skippedPriorityIds).toEqual(['decision:two', 'decision:one']);
  });

  it('clears what the viewer typed, sent or deferred in Priority on sign-out', () => {
    const ui = useUiStore.getState();
    ui.skipPriority('decision:one');
    ui.setReplyDraft('follow_up:s1', { draft: 'unsent reply' });
    ui.setDecisionDraft('d1', { draft: 'unsent answer' });
    ui.setElicitationSubmission('s1', 'e1', { status: 'submitting' });
    sessions().handleSignedOut();
    const { skippedPriorityIds, replyDrafts, decisionDrafts, elicitationSubmissions } = useUiStore.getState();
    expect({ skippedPriorityIds, replyDrafts, decisionDrafts, elicitationSubmissions })
      .toEqual({ skippedPriorityIds: [], replyDrafts: {}, decisionDrafts: {}, elicitationSubmissions: {} });
  });

  it('drops the viewer’s toasts on sign-out but keeps the app’s own from before a sign-in', () => {
    useSessionStore.setState({ auth: 'checking' });
    useUiStore.getState().pushToast('success', 'Updated Mjolnir');
    sessions().handleSignedOut();
    expect(useUiStore.getState().toasts).toMatchObject([{ text: 'Updated Mjolnir' }]);
    useSessionStore.setState({ auth: 'signed_in' });
    useUiStore.getState().pushToast('error', 'Could not send your Quick Reply in Session one: failed');
    sessions().handleSignedOut();
    expect(useUiStore.getState().toasts).toEqual([]);
  });

  it('keeps pending Priority dismissals until both returned revisions arrive', async () => {
    const item = { id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up' as const, created_at_ms: 1, episode_id: 'ep', actions: { dismiss: true } };
    const decisions = { incarnation: 'inc', revision: 1, items: [item], count: 1, waiting_session_ids: ['s1'] };
    const activity = { incarnation: 'inc', revision: 1, read_through_seq: 0, high_water_seq: 1, unread_count: 1, items: [item] };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: { priority_notifications: decisions, priority_activity: activity } }));
    const original = sessions().dispatchAction;
    useSessionStore.setState({ dispatchAction: vi.fn(async () => ({ accepted: true as const, priority_action: { incarnation: 'inc', notifications_revision: 2, activity_revision: 2 } })) });
    try {
      await sessions().priorityAction(item, 'dismiss');
      expect(sessions().pendingPriorityActions['reply:s1:r1|dismiss']?.status).toBe('settled');
      expect(waitingCount()).toBe(0);
      sessions().applyFrame(delta(1, 2, { metadata: { revision: 2, server_time_ms: 2, generated_at: 't', priority_notifications: { ...decisions, revision: 2, items: [], count: 0 } } }));
      expect(sessions().pendingPriorityActions['reply:s1:r1|dismiss']).toBeDefined();
      sessions().applyFrame(delta(2, 3, { metadata: { revision: 3, server_time_ms: 3, generated_at: 't', priority_activity: { ...activity, revision: 2 } } }));
      expect(sessions().pendingPriorityActions).toEqual({});
    } finally {
      useSessionStore.setState({ dispatchAction: original });
    }
  });

  it('reconciles a late dismiss response immediately across episode changes', async () => {
    const item = { id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up' as const, created_at_ms: 1, episode_id: 'ep', actions: { dismiss: true } };
    const decisions = { incarnation: 'inc', revision: 1, items: [item], count: 1, waiting_session_ids: ['s1'] };
    const activity = { incarnation: 'inc', revision: 1, read_through_seq: 0, high_water_seq: 1, unread_count: 1, items: [item] };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: { priority_notifications: decisions, priority_activity: activity } }));
    let resolve!: (value: ActionResult) => void;
    const response = new Promise<ActionResult>(promise => { resolve = promise; });
    const dispatch = vi.fn(() => response);
    const original = sessions().dispatchAction;
    useSessionStore.setState({ dispatchAction: dispatch });
    try {
      const pending = sessions().priorityAction(item, 'dismiss');
      const withoutEpisode = { ...item, episode_id: undefined };
      sessions().applyFrame(delta(1, 2, { metadata: {
        revision: 2, server_time_ms: 2, generated_at: 't',
        priority_notifications: { ...decisions, revision: 2, items: [withoutEpisode] },
        priority_activity: { ...activity, revision: 2, items: [withoutEpisode] },
      } }));
      expect(sessions().pendingPriorityActions['reply:s1:r1|dismiss']?.status).toBe('in_flight');
      expect(waitingCount()).toBe(0);
      resolve({ accepted: true, priority_action: { incarnation: 'inc', notifications_revision: 2, activity_revision: 2 } });
      await pending;
      expect(sessions().pendingPriorityActions).toEqual({});
      expect(dispatch).toHaveBeenCalledWith({ action: 'priority-action', priority_action: { session_id: 's1', item_id: item.id, action: 'dismiss' } });
    } finally {
      useSessionStore.setState({ dispatchAction: original });
    }
  });

  it('clears an in-flight Priority action on error', async () => {
    const item = { id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up' as const, created_at_ms: 1, actions: { dismiss: true } };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: { priority_notifications: { incarnation: 'inc', revision: 1, items: [item], count: 1, waiting_session_ids: ['s1'] } } }));
    const original = sessions().dispatchAction;
    useSessionStore.setState({ dispatchAction: vi.fn(async () => { throw new Error('failed'); }) });
    try {
      await expect(sessions().priorityAction(item, 'dismiss')).rejects.toThrow('failed');
      expect(sessions().pendingPriorityActions).toEqual({});
      expect(waitingCount()).toBe(1);
    } finally {
      useSessionStore.setState({ dispatchAction: original });
    }
  });

  it.each(['reject', 'resolve'] as const)('keeps the replacement flight when an older action settles late: %s', async late => {
    const item = { id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up' as const, created_at_ms: 1, episode_id: 'ep', actions: { dismiss: true } };
    const decisions = { incarnation: 'one', revision: 1, items: [item], count: 1, waiting_session_ids: ['s1'] };
    const activity = { incarnation: 'one', revision: 1, read_through_seq: 0, high_water_seq: 1, unread_count: 1, items: [item] };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: { priority_notifications: decisions, priority_activity: activity } }));
    const a = deferred<ActionResult>();
    const b = deferred<ActionResult>();
    const dispatch = vi.fn().mockReturnValueOnce(a.promise).mockReturnValueOnce(b.promise);
    const original = sessions().dispatchAction;
    useSessionStore.setState({ dispatchAction: dispatch });
    try {
      const first = sessions().priorityAction(item, 'dismiss');
      sessions().applySnapshot({
        ...snapshot([liveRow('s1')], { sequence: 2, meta: {
          priority_notifications: { ...decisions, incarnation: 'two' },
          priority_activity: { ...activity, incarnation: 'two' },
        } }),
        cursor: cursor(2, 'two'),
      });
      expect(sessions().pendingPriorityActions).toEqual({});
      const second = sessions().priorityAction(item, 'dismiss');
      expect(dispatch).toHaveBeenCalledTimes(2);
      if (late === 'reject') {
        a.reject(new Error('old daemon failed'));
        await expect(first).resolves.toBeNull();
        expect(sessions().pendingPriorityActions['reply:s1:r1|dismiss']?.status).toBe('in_flight');
        expect(waitingCount()).toBe(0);
      }
      b.resolve({ accepted: true, priority_action: { incarnation: 'two', notifications_revision: 2, activity_revision: 2 } });
      await expect(second).resolves.toEqual({ incarnation: 'two', notifications_revision: 2, activity_revision: 2 });
      if (late === 'resolve') {
        a.resolve({ accepted: true, priority_action: { incarnation: 'one', notifications_revision: 9, activity_revision: 9 } });
        await expect(first).resolves.toBeNull();
      }
      expect(sessions().pendingPriorityActions['reply:s1:r1|dismiss']).toMatchObject({
        incarnation: 'two', status: 'settled', notifications_revision: 2, activity_revision: 2,
      });
      expect(waitingCount()).toBe(0);
    } finally {
      useSessionStore.setState({ dispatchAction: original });
    }
  });

  it('drops a signed-out flight without touching its same-incarnation replacement', async () => {
    const item = { id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up' as const, created_at_ms: 1, episode_id: 'ep', actions: { dismiss: true } };
    const decisions = { incarnation: 'inc', revision: 1, items: [item], count: 1, waiting_session_ids: ['s1'] };
    const activity = { incarnation: 'inc', revision: 1, read_through_seq: 0, high_water_seq: 1, unread_count: 1, items: [item] };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: { priority_notifications: decisions, priority_activity: activity } }));
    const a = deferred<ActionResult>();
    const b = deferred<ActionResult>();
    const dispatch = vi.fn().mockReturnValueOnce(a.promise).mockReturnValueOnce(b.promise);
    const original = sessions().dispatchAction;
    useSessionStore.setState({ dispatchAction: dispatch });
    try {
      const first = sessions().priorityAction(item, 'dismiss');
      sessions().handleSignedOut();
      expect(sessions().pendingPriorityActions).toEqual({});
      sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: { priority_notifications: decisions, priority_activity: activity } }));
      const second = sessions().priorityAction(item, 'dismiss');
      a.reject(new Error('cancelled by sign-out'));
      await expect(first).resolves.toBeNull();
      expect(sessions().pendingPriorityActions['reply:s1:r1|dismiss']?.status).toBe('in_flight');
      b.resolve({ accepted: true, priority_action: { incarnation: 'inc', notifications_revision: 2, activity_revision: 2 } });
      await expect(second).resolves.toEqual({ incarnation: 'inc', notifications_revision: 2, activity_revision: 2 });
      expect(waitingCount()).toBe(0);
    } finally {
      useSessionStore.setState({ dispatchAction: original });
    }
  });

  it('coalesces duplicate in-flight acknowledge requests', async () => {
    const item = { id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up' as const, created_at_ms: 1, episode_id: 'ep', actions: { ack_work_on_open: true } };
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1, meta: {
      priority_notifications: { incarnation: 'inc', revision: 1, items: [item], count: 1, waiting_session_ids: ['s1'] },
    } }));
    const flight = deferred<ActionResult>();
    const dispatch = vi.fn(() => flight.promise);
    const original = sessions().dispatchAction;
    useSessionStore.setState({ dispatchAction: dispatch });
    try {
      const first = sessions().priorityAction(item, 'acknowledge_work');
      await expect(sessions().priorityAction(item, 'acknowledge_work')).resolves.toBeNull();
      expect(dispatch).toHaveBeenCalledTimes(1);
      flight.resolve({ accepted: true, priority_action: { incarnation: 'inc', notifications_revision: 2, activity_revision: 2 } });
      await expect(first).resolves.toEqual({ incarnation: 'inc', notifications_revision: 2, activity_revision: 2 });
    } finally {
      useSessionStore.setState({ dispatchAction: original });
    }
  });

  it('invalidates only affected suspended and child catalogs', () => {
    sessions().applySnapshot(snapshot([liveRow('root'), liveRow('child', { subagent_parent_id: 'other-parent' })], { sequence: 1 }));
    const start = sessions();
    sessions().applyFrame(delta(1, 2, { sessions: [['child', null]], children_changed_parents: ['other-parent'] }));
    expect(sessions().suspendedCatalogEpoch).toBe(start.suspendedCatalogEpoch);
    expect(sessions().childCatalogEpochs['other-parent']).toBe((start.childCatalogEpochs['other-parent'] ?? 0) + 1);
    expect(sessions().childCatalogEpochs['my-parent']).toBeUndefined();
    sessions().applyFrame(delta(2, 3, { suspended_sessions_changed: true }));
    expect(sessions().suspendedCatalogEpoch).toBe(start.suspendedCatalogEpoch + 1);
    // Creating an unrelated live top-level session must not invalidate the suspended catalog.
    sessions().applyFrame(delta(3, 4, { sessions: [['new-live', liveRow('new-live')]] }));
    expect(sessions().suspendedCatalogEpoch).toBe(start.suspendedCatalogEpoch + 1);
    sessions().applySnapshot(snapshot([], { sequence: 5 }));
    expect(sessions().suspendedCatalogEpoch).toBe(start.suspendedCatalogEpoch + 2);
  });

  it('invalidates the appropriate catalog when a cached session is destroyed', () => {
    useSessionStore.setState({ details: { child: { row: liveRow('child', { subagent_parent_id: 'parent' }), epoch: 1 }, root: { row: liveRow('root'), epoch: 2 } }, onDemandOrder: ['child', 'root'] });
    const before = sessions().suspendedCatalogEpoch;
    sessions().noteDestroyRequested('child');
    expect(sessions().suspendedCatalogEpoch).toBe(before);
    expect(sessions().childCatalogEpochs.parent).toBe(1);
    sessions().noteDestroyRequested('root');
    sessions().noteDestroyRequested('unknown');
    expect(sessions().suspendedCatalogEpoch).toBe(before + 2);
  });

  it('invalidates only tracked on-demand details and refreshes or evicts them', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    let missing = false;
    mockFetch({ '/api/v1/sessions/stopped-1/row': () => missing
      ? jsonResponse({ error: 'gone' }, { status: 404 })
      : jsonResponse({ row: liveRow('stopped-1', { title: 'Updated' }) }) });
    useSessionStore.setState({ details: { 'stopped-1': { row: liveRow('stopped-1'), epoch: 1 } }, onDemandOrder: ['stopped-1'] });
    const before = sessions();
    sessions().applyFrame(delta(1, 2, { detail_changed: ['stopped-1', 'unknown-stopped'] }));
    expect(sessions().sessionsById).toBe(before.sessionsById);
    expect(sessions().details['stopped-1']?.stale).toBe(true);
    expect(sessions().details['stopped-1']?.epoch).toBeDefined();
    expect(sessions().details['unknown-stopped']?.epoch).toBeUndefined();
    expect(sessions().details['unknown-stopped']?.stale).toBeUndefined();
    await sessions().ensureSessionDetail('stopped-1');
    expect(sessions().details['stopped-1']?.row?.title).toBe('Updated');
    expect(sessions().details['stopped-1']?.stale).toBeUndefined();
    missing = true;
    sessions().applyFrame(delta(2, 3, { detail_changed: ['stopped-1'] }));
    await expect(sessions().ensureSessionDetail('stopped-1')).rejects.toThrow();
    expect(sessions().details['stopped-1']?.row).toBeUndefined();
    expect(sessions().details['stopped-1']?.stale).toBeUndefined();
    expect(sessions().details['stopped-1']).toBeUndefined();
    const current = sessions();
    sessions().applyFrame(delta(3, 4, { detail_changed: ['unrelated'] }));
    expect(sessions().sessionsById).toBe(current.sessionsById);
    expect(sessions().details).toBe(current.details);
  });

  it('keeps missing markers across snapshots while applying live rows', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    mockFetch({ '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }) });
    await expect(sessions().ensureSessionDetail('s1')).rejects.toThrow();
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 2 }));
    expect(selectSessionRow(sessions(), 's1')).toBeDefined();
    expect(sessions().missingSessions.s1).toBe(true);
  });

  it('cancels the fetch of a detail request once destroy is accepted', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    let signal: AbortSignal | null | undefined;
    mockFetch({ '/api/v1/sessions/s1/row': (_url, init) => {
      signal = init?.signal;
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
      });
    } });
    const pending = sessions().ensureSessionDetail('s1');
    await vi.waitFor(() => expect(signal).toBeTruthy());
    sessions().noteDestroyRequested('s1');
    expect(signal?.aborted).toBe(true);
    // Its callers settle instead of waiting for an answer nobody may use.
    await expect(pending).resolves.toBeUndefined();
  });

  it('reports a Retry that fails for another reason instead of repeating that the session is missing', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    const release = retainSessionDetail('s1');
    let reads = 0;
    mockFetch({ '/api/v1/sessions/s1/row': () => ++reads === 1
      ? jsonResponse({ error: 'gone' }, { status: 404 })
      : jsonResponse({ error: 'upstream unavailable' }, { status: 500 }) });
    await sessions().ensureSessionDetail('s1').catch(() => {});
    expect(selectDetailError(sessions(), 's1')).toBe('This session no longer exists.');
    await sessions().ensureSessionDetail('s1', { force: true }).catch(() => {});
    // Still missing for borrowed rows, but the view says what the latest lookup ran into.
    expect(sessions().missingSessions.s1).toBe(true);
    expect(selectDetailError(sessions(), 's1')).toBe('upstream unavailable');
    release();
  });

  it('reports a 404 that raced a stream update without marking the session missing or reading again', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    const release = retainSessionDetail('s1');
    let answer: ((response: Response) => void) | undefined;
    mockFetch({ '/api/v1/sessions/s1/row': () => new Promise<Response>(resolve => { answer = resolve; }) });
    const missingEpoch = sessions().missingEpoch;
    const pending = sessions().ensureSessionDetail('s1');
    await vi.waitFor(() => expect(answer).toBeDefined());
    // The stream shows the session while the older lookup is still out.
    sessions().applyFrame(delta(1, 2, { sessions: [['s1', liveRow('s1')]] }));
    answer?.(jsonResponse({ error: 'gone' }, { status: 404 }));
    await expect(pending).rejects.toThrow('gone');
    expect(sessions().missingSessions.s1).toBeUndefined();
    expect(sessions().missingEpoch).toBe(missingEpoch);
    expect(sessions().details.s1?.retry).toBeUndefined();
    expect(selectDetailError(sessions(), 's1')).toBe('gone');
    release();
  });

  it.each([404, 500])('keeps a session missing and reports its Retry when that %d raced a stream update', async status => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    const release = retainSessionDetail('s1');
    let reads = 0;
    let answer: ((response: Response) => void) | undefined;
    mockFetch({ '/api/v1/sessions/s1/row': () => ++reads === 1
      ? jsonResponse({ error: 'gone' }, { status: 404 })
      : new Promise<Response>(resolve => { answer = resolve; }) });
    await sessions().ensureSessionDetail('s1').catch(() => {});
    expect(sessions().missingSessions.s1).toBe(true);
    const missingEpoch = sessions().missingEpoch;
    const retry = sessions().ensureSessionDetail('s1', { force: true });
    await vi.waitFor(() => expect(answer).toBeDefined());
    sessions().applyFrame(delta(1, 2, { sessions: [['s1', summaryRow('s1')]] }));
    answer?.(jsonResponse({ error: 'still failing' }, { status }));
    await expect(retry).rejects.toThrow('still failing');
    // Still missing, so nothing reads it again until the next Retry.
    expect(sessions().missingSessions.s1).toBe(true);
    expect(sessions().missingEpoch).toBe(missingEpoch);
    expect(sessions().details.s1?.retry).toBeUndefined();
    expect(selectDetailError(sessions(), 's1')).toBe('still failing');
    release();
  });

  it('keeps detail epochs only for sessions still held, cached or being fetched', async () => {
    sessions().applySnapshot(snapshot([liveRow('a'), liveRow('b')], { sequence: 1 }));
    let release!: (response: Response) => void;
    mockFetch({
      '/api/v1/sessions/b/row': () => new Promise<Response>(resolve => { release = resolve; }),
      '/api/v1/sessions/gone/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
      '/api/v1/sessions/new/row': () => jsonResponse({ row: liveRow('new') }),
    });
    const pending = sessions().ensureSessionDetail('b', { force: true });
    // Both leave the feed: only the one with a request in flight keeps an epoch,
    // and that request still sees that its session changed.
    sessions().applyFrame(delta(1, 2, { sessions: [['a', null], ['b', null]] }));
    expect(Object.keys(sessions().details)).toEqual(['b']);
    release(jsonResponse({ row: liveRow('b', { title: 'Old' }) }));
    await pending;
    expect(sessions().details['b']?.stale).toBe(true);

    // Every way out of the cache releases the epoch too: a 404 once its request ends,
    // eviction, and forgetting a destroyed session.
    const old = Array.from({ length: 64 }, (_, index) => `old-${index}`);
    useSessionStore.setState(state => ({
      details: { ...state.details, gone: { row: liveRow('gone'), epoch: 1 }, ...Object.fromEntries(old.map(id => [id, { row: liveRow(id), epoch: 1 }])) },
      onDemandOrder: [...old, ...state.onDemandOrder, 'gone'],
    }));
    sessions().applyFrame(delta(2, 3, { detail_changed: ['gone', 'old-0'] }));
    expect(sessions().details['gone']?.epoch).toBeDefined();
    expect(sessions().details['old-0']?.epoch).toBeDefined();
    await expect(sessions().ensureSessionDetail('gone')).rejects.toThrow();
    expect(sessions().details['gone']?.epoch).toBeUndefined();
    await sessions().ensureSessionDetail('new');
    expect(sessions().details['old-0']?.row).toBeUndefined();
    expect(sessions().details['old-0']?.epoch).toBeUndefined();
    sessions().noteDestroyRequested('b');
    expect(sessions().details['b']?.epoch).toBeUndefined();

    // A replacement snapshot keeps epochs for its rows and the cached detail, not for history.
    sessions().applySnapshot(snapshot([liveRow('c')], { sequence: 4 }));
    expect(Object.keys(sessions().details).sort()).toEqual(['c', ...sessions().onDemandOrder].sort());
  });

  it('keeps on-demand detail stale when it changes during an in-flight fetch', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    let release!: (response: Response) => void;
    let count = 0;
    mockFetch({ '/api/v1/sessions/stopped/row': () => ++count === 1
      ? new Promise<Response>(resolve => { release = resolve; })
      : jsonResponse({ row: liveRow('stopped', { title: 'Fresh' }) }) });
    const pending = sessions().ensureSessionDetail('stopped');
    sessions().applyFrame(delta(1, 2, { detail_changed: ['stopped'] }));
    expect(sessions().details['stopped']?.epoch).toBeDefined();
    release(jsonResponse({ row: liveRow('stopped', { title: 'Old' }) }));
    await pending;
    expect(sessions().details['stopped']?.stale).toBe(true);
    await sessions().ensureSessionDetail('stopped');
    expect(sessions().details['stopped']?.row?.title).toBe('Fresh');
    expect(sessions().details['stopped']?.stale).toBeUndefined();
  });

  it('does not clear reconnect staleness with an older in-flight response', async () => {
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    useSessionStore.setState({ details: { stopped: { row: liveRow('stopped'), epoch: 1 } }, onDemandOrder: ['stopped'] });
    let release!: (response: Response) => void;
    let count = 0;
    mockFetch({ '/api/v1/sessions/stopped/row': () => ++count === 1
      ? new Promise<Response>(resolve => { release = resolve; })
      : jsonResponse({ row: liveRow('stopped', { title: 'Fresh' }) }) });
    const pending = sessions().ensureSessionDetail('stopped');
    sessions().applySnapshot(snapshot([], { sequence: 2 }));
    release(jsonResponse({ row: liveRow('stopped', { title: 'Old' }) }));
    await pending;
    expect(sessions().details['stopped']?.stale).toBe(true);
    await sessions().ensureSessionDetail('stopped');
    expect(sessions().details['stopped']?.row?.title).toBe('Fresh');
    expect(sessions().details['stopped']?.stale).toBeUndefined();
  });

  it('marks remaining on-demand rows stale after reconnect but not initial boot', () => {
    useSessionStore.setState({ details: { stopped: { row: liveRow('stopped'), epoch: 1 } }, onDemandOrder: ['stopped'] });
    sessions().applySnapshot(snapshot([], { sequence: 1 }));
    expect(sessions().details['stopped']?.stale).toBeUndefined();
    sessions().applySnapshot(snapshot([], { sequence: 2 }));
    expect(sessions().details['stopped']?.stale).toBe(true);
  });

  it('installs a snapshot, expanding interned fields, and merges deltas without touching other rows', () => {
    const { capabilities, ...rest } = liveRow('s1');
    const wire = { ...rest, capabilities_ref: '1111111111111111' } as unknown as WireSessionRow;
    sessions().applySnapshot(
      snapshot([wire, liveRow('s2')], { interned: { '1111111111111111': capabilities as never }, sequence: 1 }),
    );
    expect(sessions().sessionsById.s1.capabilities).toEqual(capabilities);
    const s2 = sessions().sessionsById.s2;

    // New row via a ref that arrives in the same delta, a removed row, and changed metadata.
    const added = { ...liveRow('s3'), capabilities_ref: '2222222222222222' } as unknown as WireSessionRow;
    delete (added as Partial<ViewerSession>).capabilities;
    expect(
      sessions().applyFrame(
        delta(1, 2, {
          sessions: [
            ['s3', added],
            ['s1', null],
          ],
          interned: { '2222222222222222': { ...capabilities, prompt: false } as never },
          metadata: { revision: 2, server_time_ms: 5, generated_at: 't2', operator_away: true },
        }),
      ),
    ).toBe(true);

    const state = sessions();
    expect(Object.keys(state.sessionsById).sort()).toEqual(['s2', 's3']);
    expect(state.sessionsById.s2).toBe(s2);
    expect(state.sessionsById.s3.capabilities.prompt).toBe(false);
    expect(state.meta?.operator_away).toBe(true);
    expect(state.meta?.profiles).toEqual([]);
    expect(state.cursor).toEqual(cursor(2));
  });

  it('ignores a repeated cursor, refuses a gap, and leaves state untouched on an unknown reference', () => {
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
    expect(sessions().applyFrame(delta(1, 2))).toBe(true);
    expect(sessions().applyFrame(delta(1, 2))).toBe(false);
    expect(() => sessions().applyFrame(delta(5, 6))).toThrow(/gap/);

    const before = sessions().sessionsById;
    const bad = { ...liveRow('s9'), capabilities_ref: '9999999999999999' } as unknown as WireSessionRow;
    expect(() => sessions().applyFrame(delta(2, 3, { sessions: [['s9', bad]] }))).toThrow(/interned/);
    expect(sessions().sessionsById).toBe(before);
    expect(sessions().cursor).toEqual(cursor(2));
  });

  it('replaces everything on a snapshot frame after reset_required, taking its conversation_versions', () => {
    sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(4) } }));
    expect(sessions().conversationVersions).toEqual({ s1: v(4) });

    expect(sessions().applyFrame({ kind: 'reset_required' })).toBe(false);
    expect(sessions().cursor).toBeNull();
    sessions().applyFrame({
      kind: 'snapshot',
      cursor: cursor(1, 'new'),
      snapshot: snapshot([liveRow('s7')], { sequence: 1 }),
      conversation_versions: { s7: v(2) },
    });
    expect(Object.keys(sessions().sessionsById)).toEqual(['s7']);
    expect(sessions().conversationVersions).toEqual({ s7: v(2) });
    expect(sessions().cursor).toEqual(cursor(1, 'new'));
  });

  it('keeps an attached detail row in place when the stream says detail changed, then swaps in the fresh row', async () => {
    sessions().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
    const detail = liveRow('s1', { title: 'Detailed' });
    let fresh = detail;
    mockFetch({ '/api/v1/sessions/s1/row': () => jsonResponse({ revision: 1, row: fresh }) });

    await sessions().ensureSessionDetail('s1');
    expect(sessions().sessionsById.s1).toEqual(detail);
    expect(sessions().sessionsById.s1.detail).toBeUndefined();

    const mounted = sessions().sessionsById.s1;
    sessions().applyFrame(delta(1, 2, { detail_changed: ['s1'] }));
    // The mounted row stays a detail row, marked stale, so a view never unmounts.
    expect(sessions().sessionsById.s1).toBe(mounted);
    expect(sessions().details['s1']?.stale).toBe(true);

    fresh = liveRow('s1', { title: 'Fresher' });
    await sessions().ensureSessionDetail('s1');
    expect(sessions().sessionsById.s1.title).toBe('Fresher');
    expect(sessions().details['s1']?.stale).toBeUndefined();
  });

  it('overlays a changed summary row on the detail row instead of dropping back to a summary', async () => {
    sessions().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
    mockFetch({
      '/api/v1/sessions/s1/row': () => jsonResponse({ revision: 1, row: liveRow('s1', { title: 'Detailed', display_title: 'Detailed · abcdef02', waking: true, notifications_ignored: true }) }),
    });
    await sessions().ensureSessionDetail('s1');

    const changed = { ...summaryRow('s1'), title: 'Renamed' } as unknown as WireSessionRow;
    sessions().applyFrame(delta(1, 2, { sessions: [['s1', changed]] }));

    const row = sessions().sessionsById.s1;
    expect(row.detail).toBeUndefined();
    expect(row.title).toBe('Renamed');
    expect(row.display_title).toBeUndefined();
    expect(row.notifications_ignored).toBe(false);
    expect(row.waking).toBe(false);
    expect('queued_prompt_count' in row).toBe(false);
    expect(sessions().details['s1']?.stale).toBe(true);
  });

  it('mounts the detail row from the first answer even when the stream moved the row mid-fetch, then reads it again once after a backoff', async () => {
    vi.useFakeTimers();
    try {
      sessions().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
      let release!: () => void;
      let requests = 0;
      mockFetch({
        '/api/v1/sessions/s1/row': () => {
          requests += 1;
          if (requests > 1) return jsonResponse({ revision: 2, row: liveRow('s1', { title: 'Fresh' }) });
          return new Promise<Response>(resolve => {
            release = () => resolve(jsonResponse({ revision: 1, row: liveRow('s1', { title: 'Older' }) }));
          });
        },
      });
      const pending = sessions().ensureSessionDetail('s1');
      await vi.advanceTimersByTimeAsync(0);
      sessions().applyFrame(delta(1, 2, { detail_changed: ['s1'] }));
      release();
      await pending;

      // The older detail row replaces the summary placeholder at once and is marked stale.
      expect(isSummaryRow(sessions().sessionsById.s1)).toBe(false);
      expect(sessions().sessionsById.s1).toMatchObject({ profile_id: 'p1', harness_kind: 'claude' });
      expect(sessions().details['s1']?.stale).toBe(true);
      // No tight loop: nothing else is fetched until the backoff passes.
      await vi.advanceTimersByTimeAsync(DETAIL_RETRY_BACKOFF_MS - 1);
      expect(requests).toBe(1);

      await vi.advanceTimersByTimeAsync(1);
      expect(requests).toBe(2);
      expect(sessions().sessionsById.s1.title).toBe('Fresh');
      expect(sessions().details['s1']?.stale).toBeUndefined();
      await vi.advanceTimersByTimeAsync(DETAIL_RETRY_BACKOFF_MS * 3);
      expect(requests).toBe(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps the retry of an unpinned read whose session changed before the read failed', async () => {
    vi.useFakeTimers();
    try {
      sessions().applySnapshot(snapshot([], { sequence: 1 }));
      let fail!: () => void;
      let requests = 0;
      mockFetch({
        '/api/v1/sessions/ancestor/row': () => {
          requests += 1;
          return requests === 1
            ? new Promise<Response>(resolve => { fail = () => resolve(jsonResponse({ error: 'busy' }, { status: 500 })); })
            : jsonResponse({ row: liveRow('ancestor', { title: 'Found' }) });
        },
      });
      // Nothing pins or holds the session; only the read and then its retry do.
      const pending = sessions().ensureSessionDetail('ancestor');
      await vi.advanceTimersByTimeAsync(0);
      sessions().applyFrame(delta(1, 2, { detail_changed: ['ancestor'] }));
      fail();
      await expect(pending).rejects.toThrow('busy');
      await vi.advanceTimersByTimeAsync(DETAIL_RETRY_BACKOFF_MS);
      expect(requests).toBe(2);
      expect(selectSessionRow(sessions(), 'ancestor')?.title).toBe('Found');
    } finally {
      vi.useRealTimers();
    }
  });

  it('lets a newer lookup replace a queued retry, so its raced 404 reads nothing more', async () => {
    vi.useFakeTimers();
    try {
      sessions().applySnapshot(snapshot([], { sequence: 1 }));
      const release = retainSessionDetail('s1');
      const answers: Array<(response: Response) => void> = [];
      mockFetch({ '/api/v1/sessions/s1/row': () => new Promise<Response>(resolve => { answers.push(resolve); }) });
      const first = sessions().ensureSessionDetail('s1');
      await vi.advanceTimersByTimeAsync(0);
      sessions().applyFrame(delta(1, 2, { detail_changed: ['s1'] }));
      answers[0](jsonResponse({ error: 'busy' }, { status: 500 }));
      await expect(first).rejects.toThrow('busy');
      expect(sessions().details.s1?.retry).toBeDefined();
      const retry = sessions().ensureSessionDetail('s1', { force: true });
      await vi.advanceTimersByTimeAsync(0);
      sessions().applyFrame(delta(2, 3, { detail_changed: ['s1'] }));
      answers[1](jsonResponse({ error: 'gone' }, { status: 404 }));
      await expect(retry).rejects.toThrow('gone');
      await vi.advanceTimersByTimeAsync(DETAIL_RETRY_BACKOFF_MS);
      expect(answers).toHaveLength(2);
      expect(sessions().missingSessions.s1).toBeUndefined();
      release();
    } finally {
      vi.useRealTimers();
    }
  });

  it('cancels a pending detail retry on sign-out', async () => {
    vi.useFakeTimers();
    try {
      sessions().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
      let release!: () => void;
      let requests = 0;
      mockFetch({
        '/api/v1/sessions/s1/row': () => {
          requests += 1;
          return new Promise<Response>(resolve => {
            release = () => resolve(jsonResponse({ revision: 1, row: liveRow('s1') }));
          });
        },
      });
      const pending = sessions().ensureSessionDetail('s1');
      await vi.advanceTimersByTimeAsync(0);
      sessions().applyFrame(delta(1, 2, { detail_changed: ['s1'] }));
      release();
      await pending;
      sessions().handleSignedOut();
      await vi.advanceTimersByTimeAsync(DETAIL_RETRY_BACKOFF_MS * 3);
      expect(requests).toBe(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps a detail request from before sign-out from ending its replacement', async () => {
    sessions().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
    const releases: (() => void)[] = [];
    mockFetch({
      '/api/v1/sessions/s1/row': () =>
        new Promise<Response>(resolve => releases.push(() => resolve(jsonResponse({ revision: 1, row: liveRow('s1') })))),
    });
    const old = sessions().ensureSessionDetail('s1');
    await flush();
    sessions().handleSignedOut();
    sessions().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
    const replacement = sessions().ensureSessionDetail('s1');
    await flush();
    expect(releases).toHaveLength(2);

    releases[0]();
    await old;
    expect(sessions().details['s1']?.request).toBeDefined();
    releases[1]();
    await replacement;
    expect(sessions().details['s1']?.request).toBeUndefined();
    expect(sessions().sessionsById.s1.detail).not.toBe(false);
  });
});

describe('boot', () => {
  it('clears the previous sign-in’s upgrade banner when boot starts', async () => {
    useSessionStore.setState({ upgrading: true });
    mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([])) });
    const boot = sessions().boot();
    expect(sessions().upgrading).toBe(false);
    await boot;
  });

  it('fetches the snapshot, and an initial conversation route fetches its transcript in parallel, without /auth/session or /options', async () => {
    location.hash = '#/conversation/s1';
    const net = mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1')])),
      '/api/v1/conversations/s1': () => jsonResponse(transcript()),
    });
    sessions().boot();
    await flush();
    expect(net.urls().sort()).toEqual(['/api/v1/conversations/s1', '/api/v1/snapshot']);
    expect(sessions().auth).toBe('signed_in');
    expect(FakeEventSource.last.url).toContain('since=inc%3A1');
    expect(transcripts().entries.s1.latestSeq).toBe(3);
    // The conversation fetch recorded its sequence so a return visit needs no request.
    expect(sessions().conversationVersions.s1).toEqual(v(3));
  });

  it('reopens a watched pane that stayed mounted across signing out and back in', async () => {
    location.hash = '#/conversation/s1';
    const net = mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1'), liveRow('split')])),
      '/api/v1/conversations/s1': () => jsonResponse(transcript()),
      '/api/v1/conversations/split': () => jsonResponse(transcript()),
    });
    sessions().boot();
    await flush();
    await transcripts().watchConversation('split');
    sessions().handleSignedOut();
    expect(transcripts().entries.split).toBeUndefined();

    sessions().boot();
    await flush();
    expect(net.urls().filter(url => url === '/api/v1/conversations/split')).toHaveLength(2);
    expect(transcripts().entries.split?.hasLoaded).toBe(true);
  });

  it('keeps a request from before sign-out from clearing or consuming the bookkeeping of its replacement', async () => {
    location.hash = '#/conversation/s1';
    const releases: ((response: Response) => void)[] = [];
    const net = mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1')])),
      '/api/v1/conversations/s1': () => new Promise<Response>(resolve => releases.push(resolve)),
    });
    const s1Calls = () => net.urls().filter(url => url.startsWith('/api/v1/conversations/s1'));
    sessions().boot();
    await flush();
    expect(s1Calls()).toHaveLength(1);
    sessions().handleSignedOut();
    sessions().boot();
    await flush();
    expect(s1Calls()).toHaveLength(2);
    void transcripts().syncConversation('s1', { force: true });

    // The old request finishing must neither start the replacement's queued
    // refresh nor free the slot, so nothing overlaps the replacement.
    releases[0](jsonResponse(transcript()));
    await flush();
    expect(s1Calls()).toHaveLength(2);
    void transcripts().syncConversation('s1', { force: true });
    await flush();
    expect(s1Calls()).toHaveLength(2);

    // The replacement runs the queued refresh exactly once.
    releases[1](jsonResponse(transcript()));
    await flush();
    expect(s1Calls()).toHaveLength(3);
    releases[2](jsonResponse(transcript()));
    await flush();
    expect(s1Calls()).toHaveLength(3);
    expect(transcripts().entries.s1?.hasLoaded).toBe(true);
  });

  it('keeps a new sign-in when a request from the previous one answers 401 late', async () => {
    location.hash = '#/conversation/s1';
    const releases: ((response: Response) => void)[] = [];
    mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1')])),
      '/api/v1/conversations/s1': () => new Promise<Response>(resolve => releases.push(resolve)),
    });
    sessions().boot();
    await flush();
    sessions().handleSignedOut();
    sessions().boot();
    await flush();
    expect(sessions().auth).toBe('signed_in');

    releases[0](new Response('', { status: 401 }));
    await flush();
    expect(sessions().auth).toBe('signed_in');
    releases[1](jsonResponse(transcript()));
    await flush();
    expect(transcripts().entries.s1?.hasLoaded).toBe(true);
  });

  it('shows signed_out on a 401 snapshot and clears state', async () => {
    mockFetch({ '/api/v1/snapshot': () => new Response('', { status: 401 }) });
    await sessions().boot();
    expect(sessions().auth).toBe('signed_out');
    expect(FakeEventSource.instances).toHaveLength(0);
  });
});

describe('conversation fetch gating', () => {
  let net: ReturnType<typeof mockFetch>;
  let stop: () => void;

  async function open(id: string) {
    await transcripts().openConversation(id);
  }
  const conversationCalls = () => net.urls().filter(url => url.startsWith('/api/v1/conversations/'));

  beforeEach(() => {
    sessions().applySnapshot(snapshot([liveRow('s1'), liveRow('s2')], { sequence: 1 }));
    useSessionStore.setState({ auth: 'signed_in' });
    net = mockFetch({
      '/api/v1/conversations/s1': () => jsonResponse(transcript()),
      '/api/v1/conversations/s2': () => jsonResponse(transcript({ latest_seq: 3 })),
    });
    stop = startTranscriptSync();
  });
  afterEach(() => stop());

  it('sends no request for an unrelated session delta, one incremental request when the active conversation advances', async () => {
    await open('s1');
    expect(conversationCalls()).toEqual(['/api/v1/conversations/s1']);

    sessions().applyFrame(delta(1, 2, { conversation_versions: { s2: v(99) } }));
    await flush();
    expect(conversationCalls()).toHaveLength(1);

    net.impl.mockClear();
    net.calls.length = 0;
    sessions().applyFrame(delta(2, 3, { conversation_versions: { s1: v(5) } }));
    await flush();
    expect(conversationCalls()).toEqual(['/api/v1/conversations/s1?after_seq=3&presentation_key=k']);
  });

  it('refetches and replaces the transcript when only the presentation key changes at the same sequence', async () => {
    await open('s1');
    net = mockFetch({
      '/api/v1/conversations/s1': () =>
        jsonResponse(
          transcript({
            latest_seq: 3,
            presentation_key: 'regrouped',
            reset: true,
            entries: [entry(3, { stable_id: 'thought:3' }), entry(1, { stable_id: 'tool:1' })],
          }),
        ),
    });
    sessions().applyFrame(delta(1, 1, { conversation_versions: { s1: v(3, 'regrouped') } }));
    await flush();
    expect(conversationCalls()).toEqual(['/api/v1/conversations/s1?after_seq=3&presentation_key=k']);
    expect(transcripts().entries.s1.orderedIds).toEqual(['thought:3', 'tool:1']);
    expect(transcripts().entries.s1.presentationKey).toBe('regrouped');
  });

  it('applies a transcript-only frame whose runtime cursor did not move, and ignores a bare repeat', async () => {
    await open('s1');
    net.calls.length = 0;
    expect(sessions().applyFrame(delta(1, 1))).toBe(false);
    await flush();
    expect(conversationCalls()).toHaveLength(0);

    expect(sessions().applyFrame(delta(1, 1, { conversation_versions: { s1: v(4), gone: v(9) } }))).toBe(true);
    expect(sessions().conversationVersions.s1).toEqual(v(4));
    expect(sessions().conversationVersions.gone).toBeUndefined();
    expect(sessions().cursor).toEqual(cursor(1));
    await flush();
    expect(conversationCalls()).toEqual(['/api/v1/conversations/s1?after_seq=3&presentation_key=k']);
  });

  describe('stopped sessions with stored history only', () => {
    const page = (before: { position: number; stable_id: string } | null = null) => ({
      items: [
        { stable_id: 'user:1', position: 1, role: 'user', text: 'do it' },
        { stable_id: 'agent:2', position: 2, role: 'agent', text: 'done' },
      ],
      before,
      frontier: 2,
    });
    const stopped = (id: string) => {
      const row = liveRow(id, { lifecycle: 'suspended', subagent_parent_id: 's1' });
      return {
        ...row,
        capabilities: { ...row.capabilities, open: false, read_history: true, resume: false },
      };
    };

    it('loads history when stopped detail arrives after the conversation 404', async () => {
      net = mockFetch({
        '/api/v1/conversations/c1': () => jsonResponse({ error: 'gone' }, { status: 404 }),
        '/api/v1/sessions/c1/row': () => jsonResponse({ row: stopped('c1') }),
        '/api/v1/sessions/c1/history': () => jsonResponse(page()),
      });
      await open('c1');
      expect(transcripts().entries.c1.blocked).toBe('unavailable');
      await sessions().ensureSessionDetail('c1');
      await flush();
      expect(net.urls()).toContain('/api/v1/sessions/c1/history');
      expect(transcripts().entries.c1.blocked).toBeNull();
      expect(transcripts().entries.c1.olderItems).toHaveLength(2);
    });

    it('does not overwrite history when stopped detail arrives before an in-flight 404', async () => {
      let release!: (response: Response) => void;
      net = mockFetch({
        '/api/v1/conversations/c1': () => new Promise<Response>(resolve => { release = resolve; }),
        '/api/v1/sessions/c1/row': () => jsonResponse({ row: stopped('c1') }),
        '/api/v1/sessions/c1/history': () => jsonResponse(page()),
      });
      const opening = transcripts().openConversation('c1');
      await sessions().ensureSessionDetail('c1');
      release(jsonResponse({ error: 'gone' }, { status: 404 }));
      await opening;
      await flush();
      expect(net.urls().filter(url => url === '/api/v1/conversations/c1')).toHaveLength(1);
      expect(net.urls().filter(url => url === '/api/v1/sessions/c1/history')).toHaveLength(1);
      expect(transcripts().entries.c1.blocked).toBeNull();
      expect(transcripts().entries.c1.olderItems).toHaveLength(2);
    });

    it('replaces a loaded live transcript with complete stored history after stopping', async () => {
      const live = liveRow('c1');
      sessions().applySnapshot(snapshot([live], { sequence: 1 }));
      net = mockFetch({
        '/api/v1/conversations/c1': () => jsonResponse(transcript()),
        '/api/v1/sessions/c1/row': () => jsonResponse({ row: stopped('c1') }),
        '/api/v1/sessions/c1/history': () => jsonResponse(page()),
      });
      await open('c1');
      expect(transcripts().entries.c1.orderedIds).toHaveLength(3);
      sessions().applyFrame(delta(1, 2, { sessions: [['c1', null]] }));
      await sessions().ensureSessionDetail('c1');
      await flush();
      expect(net.urls()).toContain('/api/v1/sessions/c1/history');
      expect(transcripts().entries.c1.orderedIds).toEqual([]);
      expect(transcripts().entries.c1.entriesById).toEqual({});
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2']);
      expect(transcripts().entries.c1.blocked).toBeNull();
      await transcripts().syncConversation('c1', { force: true });
      expect(net.urls().filter(url => url === '/api/v1/sessions/c1/history')).toHaveLength(2);
    });

    it('loads stored history when a cached live session stops while inactive and is reopened', async () => {
      sessions().applySnapshot(snapshot([liveRow('s1'), liveRow('c1')], { sequence: 1 }));
      net = mockFetch({
        '/api/v1/conversations/c1': () => jsonResponse(transcript({ latest_seq: 1, entries: [entry(1)] })),
        '/api/v1/conversations/s1': () => jsonResponse(transcript({ latest_seq: 1, entries: [entry(1)] })),
        '/api/v1/sessions/c1/history': () => jsonResponse(page()),
      });
      await open('c1');
      expect(transcripts().entries.c1.historyLoaded).toBe(false);
      await open('s1');
      sessions().applyFrame(delta(1, 2, { sessions: [['c1', stopped('c1')]] }));
      await flush();
      expect(net.urls().filter(url => url === '/api/v1/sessions/c1/history')).toHaveLength(0);

      await open('c1');
      expect(transcripts().entries.c1.historyLoaded).toBe(true);
      expect(transcripts().entries.c1.orderedIds).toEqual([]);
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2']);
      expect(net.urls().filter(url => url === '/api/v1/sessions/c1/history')).toHaveLength(1);
    });

    it('loads stored history when an open live session transitions to history-only in place', async () => {
      sessions().applySnapshot(snapshot([liveRow('c1')], { sequence: 1 }));
      net = mockFetch({
        '/api/v1/conversations/c1': () => jsonResponse(transcript({ latest_seq: 1, entries: [entry(1)] })),
        '/api/v1/sessions/c1/history': () => jsonResponse(page()),
      });
      await open('c1');
      sessions().applyFrame(delta(1, 2, { sessions: [['c1', stopped('c1')]] }));
      await flush();
      expect(transcripts().entries.c1.historyLoaded).toBe(true);
      expect(transcripts().entries.c1.orderedIds).toEqual([]);
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2']);
    });

    it('reads GET /sessions/{id}/history once and never asks for a live conversation', async () => {
      sessions().applySnapshot(snapshot([liveRow('s1'), stopped('c1')], { sequence: 1 }));
      net = mockFetch({ '/api/v1/sessions/c1/history': () => jsonResponse(page()) });
      await open('c1');
      const cached = transcripts().entries.c1;
      expect(cached.hasLoaded).toBe(true);
      expect(cached.blocked).toBeNull();
      expect(cached.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2']);
      expect(cached.hasMoreHistory).toBe(false);
      expect(visibleOlderItems(cached)).toHaveLength(2);

      await open('c1');
      expect(net.urls()).toEqual(['/api/v1/sessions/c1/history']);
    });

    it('refreshes cached history when a parked child wakes, runs, and parks again while inactive', async () => {
      sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
      let historyCalls = 0;
      net = mockFetch({
        '/api/v1/sessions/c1/row': () => jsonResponse({ row: stopped('c1') }),
        '/api/v1/sessions/c1/history': () => {
          historyCalls += 1;
          return jsonResponse(
            historyCalls === 1
              ? page()
              : {
                  items: [
                    { stable_id: 'user:1', position: 1, role: 'user', text: 'do it' },
                    { stable_id: 'agent:2', position: 2, role: 'agent', text: 'done' },
                    { stable_id: 'agent:3', position: 3, role: 'agent', text: 'second turn' },
                  ],
                  before: null,
                  frontier: 3,
                },
          );
        },
        '/api/v1/conversations/s1': () => jsonResponse(transcript()),
      });
      await sessions().ensureSessionDetail('c1');
      await open('c1');
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2']);

      // Navigate away to parent; child runs again and parks again.
      await open('s1');
      sessions().applyFrame(delta(1, 2, { sessions: [['c1', liveRow('c1', { subagent_parent_id: 's1' })]] }));
      sessions().applyFrame(delta(2, 3, { sessions: [['c1', null]] }));
      await flush();

      // Reopening c1 must fetch the updated stored history.
      await sessions().ensureSessionDetail('c1');
      await open('c1');
      expect(historyCalls).toBe(2);
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2', 'agent:3']);
    });

    it('refreshes cached history when a stopped session row arrives with a newer event ordinal', async () => {
      sessions().applySnapshot(snapshot([liveRow('s1')], { sequence: 1 }));
      let ordinal = 2;
      let historyCalls = 0;
      net = mockFetch({
        '/api/v1/sessions/c1/row': () => jsonResponse({ row: { ...stopped('c1'), latest_event_ordinal: ordinal } }),
        '/api/v1/sessions/c1/history': () => {
          historyCalls += 1;
          return jsonResponse({
            items: [{ stable_id: `agent:${ordinal}`, position: ordinal, role: 'agent', text: `turn ${ordinal}` }],
            before: null,
            frontier: ordinal,
          });
        },
      });
      await sessions().ensureSessionDetail('c1');
      await open('c1');
      expect(historyCalls).toBe(1);

      ordinal = 5;
      await sessions().ensureSessionDetail('c1', { force: true });
      await flush();
      expect(historyCalls).toBe(2);
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['agent:5']);
    });

    it('keeps a watched split conversation cached and refreshes its stored history on reconnect snapshot', async () => {
      sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 1 }));
      let historyCalls = 0;
      net = mockFetch({
        '/api/v1/sessions/split/row': () => jsonResponse({ row: { ...stopped('split'), latest_event_ordinal: 2 } }),
        '/api/v1/sessions/split/history': () => {
          historyCalls += 1;
          return jsonResponse({
            items: [{ stable_id: `split:${historyCalls}`, position: historyCalls, role: 'agent', text: `v${historyCalls}` }],
            before: null,
            frontier: historyCalls,
          });
        },
        '/api/v1/conversations/main': () => jsonResponse(transcript()),
      });
      await open('main');
      await sessions().ensureSessionDetail('split');
      await transcripts().watchConversation('split');
      expect(historyCalls).toBe(1);
      expect(transcripts().entries.split.olderItems.map(item => item.stable_id)).toEqual(['split:1']);

      // Reconnect snapshot leaves the stopped split row's ordinal unchanged, yet marks history stale and refreshes.
      sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 5 }));
      await flush();
      expect(historyCalls).toBe(2);
      expect(transcripts().entries.split.olderItems.map(item => item.stable_id)).toEqual(['split:2']);
      transcripts().unwatchConversation('split');
    });

    it('immediately retries stored history when the session updates while the initial history read is in flight', async () => {
      sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 1 }));
      let ordinal = 2;
      let historyCalls = 0;
      let releaseFirst!: (response: Response) => void;
      net = mockFetch({
        '/api/v1/sessions/c1/row': () => jsonResponse({ row: { ...stopped('c1'), latest_event_ordinal: ordinal } }),
        '/api/v1/sessions/c1/history': () => {
          historyCalls += 1;
          if (historyCalls === 1) {
            return new Promise<Response>(resolve => {
              releaseFirst = resolve;
            });
          }
          return jsonResponse({
            items: [{ stable_id: 'agent:5', position: 5, role: 'agent', text: 'latest turn' }],
            before: null,
            frontier: 5,
          });
        },
      });
      await sessions().ensureSessionDetail('c1');
      const opening = transcripts().openConversation('c1');
      expect(historyCalls).toBe(1);

      // While the first history request is still in flight, c1 changes and its detail refreshes first.
      ordinal = 5;
      sessions().applyFrame(delta(1, 2, { detail_changed: ['c1'] }));
      await sessions().ensureSessionDetail('c1');

      // When the initial history response arrives, it must queue and run the replacement read.
      releaseFirst(
        jsonResponse({
          items: [{ stable_id: 'agent:2', position: 2, role: 'agent', text: 'older turn' }],
          before: null,
          frontier: 2,
        }),
      );
      await opening;
      await flush();
      expect(historyCalls).toBe(2);
      expect(transcripts().entries.c1.historyStale).toBe(false);
      expect(transcripts().entries.c1.olderItems.map(item => item.stable_id)).toEqual(['agent:5']);
    });

    it('discards an in-flight history response if the session resumes live and discards a live response if it stops', async () => {
      sessions().applySnapshot(snapshot([stopped('c1')], { sequence: 1 }));
      let releaseHistory!: (response: Response) => void;
      net = mockFetch({
        '/api/v1/sessions/c1/history': () =>
          new Promise<Response>(resolve => {
            releaseHistory = resolve;
          }),
        '/api/v1/conversations/c1': () => new Response('temporary outage', { status: 500 }),
      });
      const opening = transcripts().openConversation('c1');
      // Session resumes while stored history is in flight, and the queued live fetch fails.
      sessions().applyFrame(delta(1, 2, { sessions: [['c1', liveRow('c1')]] }));
      releaseHistory(jsonResponse(page()));
      await opening;
      await flush();
      expect(transcripts().entries.c1.historyLoaded).toBe(false);
      expect(transcripts().entries.c1.olderItems).toEqual([]);
      expect(transcripts().entries.c1.error).toBe('temporary outage');

      // Reverse: live request in flight when session stops -> late live response is discarded and stored history loads.
      sessions().applySnapshot(snapshot([liveRow('c2')], { sequence: 3 }));
      let releaseLive!: (response: Response) => void;
      net = mockFetch({
        '/api/v1/conversations/c2': () =>
          new Promise<Response>(resolve => {
            releaseLive = resolve;
          }),
        '/api/v1/sessions/c2/history': () => jsonResponse(page()),
      });
      const openingLive = transcripts().openConversation('c2');
      sessions().applyFrame(delta(3, 4, { sessions: [['c2', stopped('c2')]] }));
      releaseLive(jsonResponse(transcript({ latest_seq: 9, entries: [entry(9, { stable_id: 'stale-live:9' })] })));
      await openingLive;
      await flush();
      expect(transcripts().entries.c2.historyLoaded).toBe(true);
      expect(transcripts().entries.c2.orderedIds).toEqual([]);
      expect(transcripts().entries.c2.olderItems.map(item => item.stable_id)).toEqual(['user:1', 'agent:2']);
    });

    it('falls back to stored history when the live conversation answers 404', async () => {
      const row = liveRow('c2');
      sessions().applySnapshot(
        snapshot([{ ...row, capabilities: { ...row.capabilities, read_history: true } }], { sequence: 1 }),
      );
      net = mockFetch({
        '/api/v1/conversations/c2': () => jsonResponse({ error: 'gone' }, { status: 404 }),
        '/api/v1/sessions/c2/history': () => jsonResponse(page({ position: 1, stable_id: 'user:1' })),
      });
      await open('c2');
      const cached = transcripts().entries.c2;
      expect(cached.blocked).toBeNull();
      expect(cached.hasLoaded).toBe(true);
      expect(cached.olderItems).toHaveLength(2);
      expect(cached.hasMoreHistory).toBe(true);
    });
  });

  it('merges the incremental answer by stable identity and keeps order', async () => {
    await open('s1');
    net = mockFetch({
      '/api/v1/conversations/s1': () =>
        jsonResponse(
          transcript({
            latest_seq: 5,
            entries: [entry(3, { updated_seq: 5, lines: ['edited'] }), entry(4, { stable_id: 'tool:1' })],
          }),
        ),
    });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(5) } }));
    await flush();
    const cached = transcripts().entries.s1;
    expect(cached.orderedIds).toEqual(['ordinal:1', 'ordinal:2', 'ordinal:3', 'tool:1']);
    expect(cached.entriesById['ordinal:3'].lines).toEqual(['edited']);
    expect(cached.latestSeq).toBe(5);
  });

  it('returns to an unchanged cached session with zero requests', async () => {
    await open('s1');
    await open('s2');
    expect(conversationCalls()).toHaveLength(2);
    transcripts().closeConversation();
    net.calls.length = 0;
    await open('s1');
    await open('s2');
    await open('s1');
    expect(conversationCalls()).toHaveLength(0);
    expect(transcripts().entries.s1.orderedIds).toHaveLength(3);
  });

  it('fetches only the missing part when a cached session comes back behind the server', async () => {
    await open('s1');
    transcripts().closeConversation();
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(6) } }));
    await flush();
    expect(conversationCalls()).toHaveLength(1); // not the active conversation: nothing fetched
    await open('s1');
    expect(conversationCalls().at(-1)).toBe('/api/v1/conversations/s1?after_seq=3&presentation_key=k');
  });

  it('coalesces deltas that arrive while a fetch is in flight into one follow-up', async () => {
    await open('s1');
    let release!: (response: Response) => void;
    let seen = 0;
    net = mockFetch({
      '/api/v1/conversations/s1': () => {
        seen += 1;
        return seen === 1
          ? new Promise<Response>(resolve => (release = resolve))
          : jsonResponse(transcript({ latest_seq: 9, entries: [entry(9)] }));
      },
    });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(6) } }));
    await flush(1);
    sessions().applyFrame(delta(2, 3, { conversation_versions: { s1: v(7) } }));
    sessions().applyFrame(delta(3, 4, { conversation_versions: { s1: v(8) } }));
    release(jsonResponse(transcript({ latest_seq: 6, entries: [entry(6)] })));
    await flush();
    expect(conversationCalls()).toHaveLength(2);
    expect(transcripts().entries.s1.latestSeq).toBe(9);
  });

  it('keeps a presentation key the stream announced while an older fetch was in flight, then fetches it', async () => {
    await open('s1');
    let release!: (response: Response) => void;
    let seen = 0;
    net = mockFetch({
      '/api/v1/conversations/s1': () => {
        seen += 1;
        return seen === 1
          ? new Promise<Response>(resolve => (release = resolve))
          : jsonResponse(
              transcript({
                latest_seq: 5,
                presentation_key: 'B',
                reset: true,
                entries: [entry(5, { stable_id: 'regrouped:5' })],
              }),
            );
      },
    });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(5, 'A') } }));
    await flush(1);
    sessions().applyFrame(delta(2, 3, { conversation_versions: { s1: v(5, 'B') } }));
    release(jsonResponse(transcript({ latest_seq: 5, presentation_key: 'A', entries: [entry(5)] })));
    await flush();

    expect(conversationCalls()).toEqual([
      '/api/v1/conversations/s1?after_seq=3&presentation_key=k',
      '/api/v1/conversations/s1?after_seq=5&presentation_key=A',
    ]);
    expect(sessions().conversationVersions.s1.presentation_key).toBe('B');
    expect(transcripts().entries.s1.presentationKey).toBe('B');
    expect(transcripts().entries.s1.orderedIds).toEqual(['regrouped:5']);
  });

  it('does not retry by itself after a failed fetch', async () => {
    await open('s1');
    net = mockFetch({ '/api/v1/conversations/s1': () => new Response('boom', { status: 500 }) });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(6) } }));
    sessions().applyFrame(delta(2, 3, { conversation_versions: { s1: v(7) } }));
    await flush();
    expect(transcripts().entries.s1.error).toBe('boom');
    const after = conversationCalls().length;
    await flush();
    expect(conversationCalls()).toHaveLength(after);
  });

  it('runs the one queued follow-up after a failed fetch, and stops when the follow-up fails with nothing queued', async () => {
    await open('s1');
    let release!: (response: Response) => void;
    let seen = 0;
    net = mockFetch({
      '/api/v1/conversations/s1': () => {
        seen += 1;
        if (seen === 1) return new Promise<Response>(resolve => (release = resolve));
        return seen === 2
          ? jsonResponse(transcript({ latest_seq: 7, entries: [entry(7)] }))
          : new Response('boom', { status: 500 });
      },
    });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(6) } }));
    await flush(1);
    sessions().applyFrame(delta(2, 3, { conversation_versions: { s1: v(7) } }));
    release(new Response('boom', { status: 500 }));
    await flush();
    expect(conversationCalls()).toHaveLength(2);
    expect(transcripts().entries.s1.latestSeq).toBe(7);

    // A failed fetch with nothing queued behind it does not loop.
    sessions().applyFrame(delta(3, 4, { conversation_versions: { s1: v(8) } }));
    await flush();
    await flush();
    expect(conversationCalls()).toHaveLength(3);
  });

  it('retries a failed fetch when the stream reconnects or the browser comes back online', async () => {
    await open('s1');
    net = mockFetch({ '/api/v1/conversations/s1': () => new Response('boom', { status: 500 }) });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(6) } }));
    await flush();
    expect(transcripts().entries.s1.error).toBe('boom');
    expect(transcripts().entries.s1.latestSeq).toBe(3);

    useSessionStore.setState({ streamStatus: 'reconnecting' });
    net = mockFetch({
      '/api/v1/conversations/s1': () => jsonResponse(transcript({ latest_seq: 6, entries: [entry(6)] })),
    });
    useSessionStore.setState({ streamStatus: 'live' });
    await flush();
    expect(conversationCalls()).toEqual(['/api/v1/conversations/s1?after_seq=3&presentation_key=k']);
    expect(transcripts().entries.s1.error).toBeNull();
    expect(transcripts().entries.s1.latestSeq).toBe(6);

    // The same recovery on `online`, and nothing when the cache is already current.
    net = mockFetch({ '/api/v1/conversations/s1': () => new Response('boom', { status: 500 }) });
    sessions().applyFrame(delta(2, 3, { conversation_versions: { s1: v(9) } }));
    await flush();
    expect(transcripts().entries.s1.error).toBe('boom');
    net = mockFetch({
      '/api/v1/conversations/s1': () => jsonResponse(transcript({ latest_seq: 9, entries: [entry(9)] })),
    });
    window.dispatchEvent(new Event('online'));
    await flush();
    expect(transcripts().entries.s1.latestSeq).toBe(9);
    net.calls.length = 0;
    window.dispatchEvent(new Event('online'));
    await flush();
    expect(conversationCalls()).toHaveLength(0);
  });

  it('fetches again when a transitioning conversation becomes readable', async () => {
    sessions().applyFrame(
      delta(1, 2, {
        sessions: [['s1', liveRow('s1', { transitioning: true, verdict: { ...liveRow('s1').verdict, transition: 'moving' } })]],
      }),
    );
    net = mockFetch({
      '/api/v1/conversations/s1': () => new Response('{"error":"transitioning"}', { status: 409 }),
    });
    await open('s1');
    expect(transcripts().entries.s1.blocked).toBe('transitioning');

    net = mockFetch({ '/api/v1/conversations/s1': () => jsonResponse(transcript()) });
    sessions().applyFrame(delta(2, 3, { sessions: [['s1', liveRow('s1')]] }));
    await flush();
    expect(conversationCalls()).toHaveLength(1);
    expect(transcripts().entries.s1.blocked).toBeNull();
    expect(transcripts().entries.s1.hasLoaded).toBe(true);
  });

  it('keeps at most 16 sessions, never evicting the open one, and refetches an evicted session in full', async () => {
    const routes: Parameters<typeof mockFetch>[0] = {};
    for (let i = 0; i < TRANSCRIPT_CACHE_CAPACITY + 1; i += 1) {
      routes[`/api/v1/conversations/c${i}`] = () => jsonResponse(transcript());
    }
    net = mockFetch(routes);
    for (let i = 0; i < TRANSCRIPT_CACHE_CAPACITY + 1; i += 1) await open(`c${i}`);
    const cached = Object.keys(transcripts().entries);
    expect(cached).toHaveLength(TRANSCRIPT_CACHE_CAPACITY);
    expect(cached).not.toContain('c0');
    expect(cached).toContain(`c${TRANSCRIPT_CACHE_CAPACITY}`);
    net.calls.length = 0;
    await open('c0');
    expect(net.urls()).toEqual(['/api/v1/conversations/c0']);
  });

  it('fetches an evicted in-flight conversation again at once when it is reopened, ignoring the old answer', async () => {
    const releases: ((response: Response) => void)[] = [];
    const routes: Parameters<typeof mockFetch>[0] = {
      '/api/v1/conversations/c0': () => new Promise<Response>(resolve => releases.push(resolve)),
    };
    for (let i = 1; i <= TRANSCRIPT_CACHE_CAPACITY; i += 1) {
      routes[`/api/v1/conversations/c${i}`] = () => jsonResponse(transcript());
    }
    net = mockFetch(routes);
    const c0Calls = () => net.urls().filter(url => url.startsWith('/api/v1/conversations/c0'));
    void open('c0');
    await flush();
    for (let i = 1; i <= TRANSCRIPT_CACHE_CAPACITY; i += 1) await open(`c${i}`);
    expect(transcripts().entries.c0).toBeUndefined();

    void open('c0');
    await flush();
    expect(c0Calls()).toHaveLength(2);
    releases[0](jsonResponse(transcript({ latest_seq: 1, entries: [entry(1)] })));
    await flush();
    expect(transcripts().entries.c0.hasLoaded).toBe(false);
    releases[1](jsonResponse(transcript({ latest_seq: 7, entries: [entry(7)] })));
    await flush();
    expect(transcripts().entries.c0.latestSeq).toBe(7);
    expect(c0Calls()).toHaveLength(2);
  });

  it('drops a pending local prompt once the server row with its command_id arrives', async () => {
    await open('s1');
    transcripts().addOptimisticPrompt('s1', 'cmd-1', 'hello');
    transcripts().addOptimisticPrompt('s1', 'cmd-1', 'hello');
    expect(transcripts().entries.s1.pendingLocalPrompts).toHaveLength(1);
    net = mockFetch({
      '/api/v1/conversations/s1': () =>
        jsonResponse(transcript({ latest_seq: 4, entries: [entry(4, { role: 'user', command_id: 'cmd-1' })] })),
    });
    sessions().applyFrame(delta(1, 2, { conversation_versions: { s1: v(4) } }));
    await flush();
    expect(transcripts().entries.s1.pendingLocalPrompts).toHaveLength(0);
  });

  it('pages older history from the oldest live row and hides stored rows the live window already shows', async () => {
    await open('s1');
    net = mockFetch({
      '/api/v1/sessions/s1/history': () =>
        jsonResponse({
          items: [
            { stable_id: 'a', position: 0, role: 'user', text: 'old' },
            { stable_id: 'b', position: 1, role: 'agent', text: 'overlaps live row 1' },
          ],
          before: null,
          frontier: 3,
        }),
    });
    await transcripts().loadEarlierHistory('s1');
    expect(net.urls()).toEqual(['/api/v1/sessions/s1/history?before_position=1&before_id=']);
    const cached = transcripts().entries.s1;
    expect(cached.hasMoreHistory).toBe(false);
    expect(visibleOlderItems(cached).map(item => item.stable_id)).toEqual(['a']);
    expect(cached.olderPrepends).toBe(1);
  });

  it('uses the minimum live id for earlier history when a newer thought is projected before an older tool', async () => {
    net = mockFetch({
      '/api/v1/conversations/s1': () =>
        jsonResponse(
          transcript({
            latest_seq: 11,
            window_start_seq: 11,
            entries: [
              entry(11, { stable_id: 'thought-11', role: 'thought', lines: ['thinking'] }),
              entry(10, { stable_id: 'tool-10', role: 'tool', tone: 'running', tool_status: 'running', lines: ['Read main.go'] }),
            ],
          }),
        ),
      '/api/v1/sessions/s1/history': () =>
        jsonResponse({
          items: [
            { stable_id: 'old-9', position: 9, role: 'user', text: 'earlier' },
            { stable_id: 'tool-10', position: 10, role: 'tool', text: 'Read main.go' },
          ],
          before: null,
          frontier: 11,
        }),
    });
    await open('s1');
    await transcripts().loadEarlierHistory('s1');
    expect(net.urls()).toContain('/api/v1/sessions/s1/history?before_position=10&before_id=');
    const cached = transcripts().entries.s1;
    expect(cached.orderedIds).toEqual(['thought-11', 'tool-10']);
    expect(visibleOlderItems(cached).map(item => item.stable_id)).toEqual(['old-9']);
  });

  it('discards an in-flight loadEarlierHistory page after a stopped session resumes live', async () => {
    sessions().applySnapshot(
      snapshot(
        [
          {
            ...liveRow('c1'),
            lifecycle: 'suspended',
            capabilities: { ...liveRow('c1').capabilities, open: false, read_history: true },
          },
        ],
        { sequence: 1 },
      ),
    );
    let releaseEarlier!: (response: Response) => void;
    let historyCalls = 0;
    net = mockFetch({
      '/api/v1/sessions/c1/history': () => {
        historyCalls += 1;
        if (historyCalls === 1) {
          return jsonResponse({
            items: [{ stable_id: 'h20', position: 20, role: 'agent', text: 'stopped page' }],
            before: { position: 20, stable_id: 'h20' },
            frontier: 21,
          });
        }
        return new Promise<Response>(resolve => {
          releaseEarlier = resolve;
        });
      },
      '/api/v1/conversations/c1': () =>
        jsonResponse(transcript({ latest_seq: 30, entries: [entry(30, { stable_id: 'live:30' })] })),
    });
    await open('c1');
    expect(transcripts().entries.c1.historyLoaded).toBe(true);
    const earlierPromise = transcripts().loadEarlierHistory('c1');
    expect(transcripts().entries.c1.loadingOlder).toBe(true);

    // Session resumes while loadEarlierHistory is still in flight.
    sessions().applyFrame(delta(1, 2, { sessions: [['c1', liveRow('c1')]] }));
    await flush();
    expect(transcripts().entries.c1.historyLoaded).toBe(false);
    expect(transcripts().entries.c1.olderItems).toEqual([]);
    expect(transcripts().entries.c1.historyCursor).toBeNull();
    expect(transcripts().entries.c1.loadingOlder).toBe(false);

    // The pre-resume page resolves late and must not clobber the live window's cursor.
    releaseEarlier(
      jsonResponse({
        items: [{ stable_id: 'h10', position: 10, role: 'user', text: 'stale older' }],
        before: { position: 10, stable_id: 'h10' },
        frontier: 21,
      }),
    );
    await earlierPromise;
    expect(transcripts().entries.c1.olderItems).toEqual([]);
    expect(transcripts().entries.c1.historyCursor).toBeNull();
    expect(transcripts().entries.c1.hasMoreHistory).toBe(true);
  });

  it('discards an in-flight loadEarlierHistory error after a live session becomes history-only', async () => {
    await open('s1');
    let releaseEarlier!: (response: Response) => void;
    let historyCalls = 0;
    net = mockFetch({
      '/api/v1/sessions/s1/history': () => {
        historyCalls += 1;
        if (historyCalls === 1) {
          return new Promise<Response>(resolve => {
            releaseEarlier = resolve;
          });
        }
        return jsonResponse({
          items: [{ stable_id: 'final:4', position: 4, role: 'agent', text: 'final history' }],
          before: null,
          frontier: 5,
        });
      },
    });
    const earlierPromise = transcripts().loadEarlierHistory('s1');
    sessions().applyFrame(
      delta(1, 2, {
        sessions: [
          [
            's1',
            {
              ...liveRow('s1'),
              lifecycle: 'suspended',
              capabilities: { ...liveRow('s1').capabilities, open: false, read_history: true },
            },
          ],
        ],
      }),
    );
    await flush();
    expect(transcripts().entries.s1.historyLoaded).toBe(true);
    expect(transcripts().entries.s1.olderItems.map(item => item.stable_id)).toEqual(['final:4']);

    releaseEarlier(new Response('stale failure', { status: 500 }));
    await earlierPromise;
    expect(transcripts().entries.s1.error).toBeNull();
    expect(transcripts().entries.s1.olderItems.map(item => item.stable_id)).toEqual(['final:4']);
  });

  it('preserves loaded earlier history pages and cursor across a contiguous reconnect refresh', async () => {
    const parked = {
      ...liveRow('p1'),
      lifecycle: 'suspended' as const,
      state: 'parked',
      capabilities: { ...liveRow('p1').capabilities, open: false, read_history: true },
    };
    sessions().applySnapshot(snapshot([parked], { sequence: 1 }));
    let latestCalls = 0;
    net = mockFetch({
      '/api/v1/sessions/p1/history': url => {
        const params = new URL(url, 'http://localhost').searchParams;
        if (params.get('before_position') === '11') {
          return jsonResponse({
            items: [
              { stable_id: 'h1', position: 1, role: 'user', text: 'oldest' },
              { stable_id: 'h10', position: 10, role: 'agent', text: 'page 2 tail' },
            ],
            before: { position: 1, stable_id: 'h1' },
            frontier: 21,
          });
        }
        latestCalls += 1;
        if (latestCalls === 1) {
          return jsonResponse({
            items: [
              { stable_id: 'h11', position: 11, role: 'user', text: 'page 1 head' },
              { stable_id: 'h20', position: 20, role: 'agent', text: 'page 1 tail' },
            ],
            before: { position: 11, stable_id: 'h11' },
            frontier: 21,
          });
        }
        // Reconnect returns an overlapping latest page with one newly appended item.
        return jsonResponse({
          items: [
            { stable_id: 'h11', position: 11, role: 'user', text: 'page 1 head' },
            { stable_id: 'h20', position: 20, role: 'agent', text: 'page 1 tail updated' },
            { stable_id: 'h21', position: 21, role: 'agent', text: 'after reconnect' },
          ],
          before: { position: 11, stable_id: 'h11' },
          frontier: 22,
        });
      },
    });
    await open('p1');
    await transcripts().loadEarlierHistory('p1');
    expect(transcripts().entries.p1.olderItems.map(item => item.stable_id)).toEqual(['h1', 'h10', 'h11', 'h20']);
    expect(transcripts().entries.p1.historyCursor).toEqual({ position: 1, stable_id: 'h1' });

    // Replacement snapshot marks history stale and triggers same-mode refresh.
    sessions().applySnapshot(snapshot([parked], { sequence: 2 }));
    await flush();
    const refreshed = transcripts().entries.p1;
    expect(latestCalls).toBe(2);
    expect(refreshed.olderItems.map(item => item.stable_id)).toEqual(['h1', 'h10', 'h11', 'h20', 'h21']);
    expect(refreshed.olderItems.find(item => item.stable_id === 'h20')?.text).toBe('page 1 tail updated');
    expect(refreshed.historyCursor).toEqual({ position: 1, stable_id: 'h1' });
    expect(refreshed.hasMoreHistory).toBe(true);
  });

  it('replaces the history window without a gap when a reconnect refresh is disjoint', async () => {
    const parked = {
      ...liveRow('p2'),
      lifecycle: 'suspended' as const,
      state: 'parked',
      capabilities: { ...liveRow('p2').capabilities, open: false, read_history: true },
    };
    sessions().applySnapshot(snapshot([parked], { sequence: 1 }));
    let latestCalls = 0;
    net = mockFetch({
      '/api/v1/sessions/p2/history': url => {
        const params = new URL(url, 'http://localhost').searchParams;
        if (params.get('before_position') === '11') {
          return jsonResponse({
            items: [{ stable_id: 'h1', position: 1, role: 'user', text: 'oldest' }],
            before: { position: 1, stable_id: 'h1' },
            frontier: 21,
          });
        }
        latestCalls += 1;
        if (latestCalls === 1) {
          return jsonResponse({
            items: [{ stable_id: 'h11', position: 11, role: 'agent', text: 'page 1' }],
            before: { position: 11, stable_id: 'h11' },
            frontier: 21,
          });
        }
        // More than one full page arrived while disconnected: no overlap with cached items.
        return jsonResponse({
          items: [{ stable_id: 'h50', position: 50, role: 'agent', text: 'much newer' }],
          before: { position: 50, stable_id: 'h50' },
          frontier: 51,
        });
      },
    });
    await open('p2');
    await transcripts().loadEarlierHistory('p2');
    expect(transcripts().entries.p2.olderItems.map(item => item.stable_id)).toEqual(['h1', 'h11']);
    expect(transcripts().entries.p2.olderPrepends).toBe(1);

    sessions().applySnapshot(snapshot([parked], { sequence: 2 }));
    await flush();
    const refreshed = transcripts().entries.p2;
    expect(refreshed.olderItems.map(item => item.stable_id)).toEqual(['h50']);
    expect(refreshed.historyCursor).toEqual({ position: 50, stable_id: 'h50' });
    expect(refreshed.hasMoreHistory).toBe(true);
    // Replacing the window is not a prepend: the scroll view must not anchor.
    expect(refreshed.olderPrepends).toBe(1);
  });

  it('uses SQLite UTF-8 binary cursor order when refreshing a page split across equal positions', async () => {
    const parked = {
      ...liveRow('p3'),
      lifecycle: 'suspended' as const,
      state: 'parked',
      capabilities: { ...liveRow('p3').capabilities, open: false, read_history: true },
    };
    sessions().applySnapshot(snapshot([parked], { sequence: 1 }));
    // In SQLite BINARY collation, 'B' (0x42) < '_' (0x5F) < 'a' (0x61), whereas localeCompare orders 'a' before 'B'.
    net = mockFetch({
      '/api/v1/sessions/p3/history': url => {
        const params = new URL(url, 'http://localhost').searchParams;
        if (params.get('before_position') === '10' && params.get('before_id') === 'a') {
          return jsonResponse({
            items: [
              { stable_id: 'B', position: 10, role: 'user', text: 'upper comes first in binary order' },
              { stable_id: '_', position: 10, role: 'agent', text: 'underscore before lower' },
            ],
            before: null,
            frontier: 20,
          });
        }
        return jsonResponse({
          items: [
            { stable_id: 'a', position: 10, role: 'user', text: 'lower comes after upper in binary order' },
            { stable_id: 'z', position: 20, role: 'agent', text: 'newest' },
          ],
          before: { position: 10, stable_id: 'a' },
          frontier: 20,
        });
      },
    });
    await open('p3');
    await transcripts().loadEarlierHistory('p3');
    expect(transcripts().entries.p3.olderItems.map(item => item.stable_id)).toEqual(['B', '_', 'a', 'z']);
    expect(transcripts().entries.p3.hasMoreHistory).toBe(false);

    // Reconnect refreshes page 1 starting at (10, 'a'); 'B' and '_' must remain preserved in binary order.
    sessions().applySnapshot(snapshot([parked], { sequence: 2 }));
    await flush();
    const refreshed = transcripts().entries.p3;
    expect(refreshed.olderItems.map(item => item.stable_id)).toEqual(['B', '_', 'a', 'z']);
    expect(refreshed.hasMoreHistory).toBe(false);
    expect(refreshed.historyCursor).toBeNull();
  });
});

describe('hash routing', () => {
  const cases: [string, Route][] = [
    ['#priority', { name: 'priority' }],
    ['#notifications', { name: 'priority' }],
    ['#priority/decision:dec_1/dec_1-a2/100', { name: 'priority', image: { decisionId: 'dec_1', artifactId: 'dec_1-a2', natural: true } }],
    ['#priority/s1', { name: 'conversation', sessionId: 's1', from: 'priority' }],
    ['#priority/w1/s2', { name: 'resume', workspaceId: 'w1', sessionId: 's2', from: 'priority' }],
    ['#notifications/w1/s2', { name: 'resume', workspaceId: 'w1', sessionId: 's2', from: 'priority' }],
    ['#workspace/w1', { name: 'workspace', workspaceId: 'w1' }],
    ['#conversation/s1', { name: 'conversation', sessionId: 's1' }],
    ['#/conversation/s1', { name: 'conversation', sessionId: 's1' }],
    ['#workspace/w1/new', { name: 'new', workspaceId: 'w1' }],
    ['#workspace/w1/resume', { name: 'resume', workspaceId: 'w1' }],
    ['#workspace/w1/resume/s2', { name: 'resume', workspaceId: 'w1', sessionId: 's2' }],
    ['#workspace/w1/resume/archive/x9', { name: 'resume', workspaceId: 'w1', wikiId: 'x9' }],
    ['#workspace/w1/move/s2', { name: 'move', workspaceId: 'w1', sessionId: 's2' }],
    ['#targets', { name: 'targets' }],
    ['#quota', { name: 'quota' }],
    ['#settings', { name: 'settings', path: [] }],
    ['#settings/env/MY%20KEY', { name: 'settings', path: ['env', 'MY KEY'] }],
    ['#notifications/s1', { name: 'conversation', sessionId: 's1', from: 'priority' }],
    ['#subagents/p1/s1', { name: 'conversation', sessionId: 's1', subagentParentId: 'p1' }],
    ['#reviewers/p1', { name: 'workspace', subagentParentId: 'p1', childKind: 'reviewer' }],
  ];

  it('parses every legacy hash form', () => {
    for (const [hash, route] of cases) expect(parseRoute(hash), hash).toEqual(route);
    expect(parseRoute('')).toEqual({ name: 'workspace' });
    expect(parseRoute('#nonsense/zz')).toEqual({ name: 'workspace' });
  });

  it('writes the canonical hash for each route, so parse(hash(route)) is the route', () => {
    for (const [hash, route] of cases) {
      const canonical = routeHash(route);
      expect(parseRoute(canonical), `${hash} -> ${canonical}`).toEqual(route);
    }
    expect(routeHash({ name: 'conversation', sessionId: 's1' })).toBe('#conversation/s1');
    expect(routeHash({ name: 'workspace' })).toBe('');
    expect(routeHash({ name: 'priority' })).toBe('#priority');
    expect(routeHash({ name: 'conversation', sessionId: 's1', from: 'priority' })).toBe('#priority/s1');
  });

  it('tells an implicit hash apart', () => {
    expect(isImplicitRoute('')).toBe(true);
    expect(isImplicitRoute('#workspace/w1')).toBe(false);
  });

  it('navigate updates the store and location.hash, and a hashchange updates the store', async () => {
    const remove = installUiListeners();
    useUiStore.getState().navigate({ name: 'conversation', sessionId: 's4' });
    expect(location.hash).toBe('#conversation/s4');
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's4' });
    expect(useUiStore.getState().implicitRoute).toBe(false);

    location.hash = '#targets';
    await flush();
    expect(useUiStore.getState().route).toEqual({ name: 'targets' });
    remove();
  });

  it('keeps an explicit All workspaces selection after its hash change', async () => {
    const remove = installUiListeners();
    useUiStore.getState().navigate({ name: 'workspace', workspaceId: 'w1' });
    await flush();
    useUiStore.getState().navigate({ name: 'workspace' });
    await flush();
    expect(useUiStore.getState().implicitRoute).toBe(false);
    expect(useUiStore.getState().route).toEqual({ name: 'workspace' });
    remove();
  });

  it('opens an app URL from a notification through the router, ignoring other origins', () => {
    useUiStore.getState().navigateToUrl(`${location.origin}/#conversation/s8`);
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's8' });
    useUiStore.getState().navigateToUrl('https://elsewhere.example/#targets');
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's8' });
  });
});

describe('back layers, toasts, theme', () => {
  it('closes layers topmost first and reports whether one was open', () => {
    const remove = installUiListeners();
    const ui = useUiStore.getState();
    const closed: string[] = [];
    const unregisterA = ui.registerBackLayer(() => closed.push('a'));
    const unregisterB = ui.registerBackLayer(() => closed.push('b'));
    expect(useUiStore.getState().closeTopmostBackLayer()).toBe(true);
    unregisterB();
    expect(useUiStore.getState().closeTopmostBackLayer()).toBe(true);
    unregisterA();
    expect(closed).toEqual(['b', 'a']);
    expect(useUiStore.getState().closeTopmostBackLayer()).toBe(false);
    remove();
  });

  it('navigating retires open layers so closing one afterwards leaves history alone', () => {
    const remove = installUiListeners();
    const back = vi.spyOn(history, 'back');
    const unregister = useUiStore.getState().registerBackLayer(() => undefined);
    useUiStore.getState().navigate({ name: 'targets' });
    expect(useUiStore.getState().layers).toEqual([]);
    unregister();
    expect(back).not.toHaveBeenCalled();
    back.mockRestore();
    remove();
  });

  it('closes the topmost layer on Escape', () => {
    const remove = installUiListeners();
    const closed: string[] = [];
    const unregister = useUiStore.getState().registerBackLayer(() => closed.push('sheet'));
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', cancelable: true }));
    expect(closed).toEqual(['sheet']);
    unregister();
    remove();
  });

  it('queues and dismisses toasts, and applies and persists the theme without inline script', () => {
    const id = useUiStore.getState().pushToast('error', 'Nope');
    expect(useUiStore.getState().toasts).toMatchObject([{ id, kind: 'error', text: 'Nope' }]);
    useUiStore.getState().dismissToast(id);
    expect(useUiStore.getState().toasts).toEqual([]);

    useUiStore.getState().setTheme('light');
    expect(document.documentElement.getAttribute('data-theme')).toBe('light');
    expect(localStorage.getItem('mj-theme')).toBe('light');
    useUiStore.getState().setTheme('system');
    expect(document.documentElement.hasAttribute('data-theme')).toBe(false);
  });
});

describe('applyTranscriptResponse keeps the server row order', () => {
  it('does not sort rows by id on reset, and appends new rows in server order on increments', () => {
    const loaded = applyTranscriptResponse(
      emptyTranscript('s1'),
      transcript({ reset: true, entries: [entry(5, { stable_id: 'thought:5' }), entry(2, { stable_id: 'tool:2' })] }),
    );
    expect(loaded.orderedIds).toEqual(['thought:5', 'tool:2']);

    const next = applyTranscriptResponse(
      loaded,
      transcript({
        latest_seq: 9,
        reset: false,
        entries: [
          entry(8, { stable_id: 'tool:8' }),
          entry(5, { stable_id: 'thought:5', updated_seq: 9, lines: ['edited'] }),
          entry(7, { stable_id: 'thought:7' }),
        ],
      }),
    );
    expect(next.orderedIds).toEqual(['thought:5', 'tool:2', 'tool:8', 'thought:7']);
    expect(next.entriesById['thought:5'].lines).toEqual(['edited']);
    // Neither the first load nor an increment starts a new window.
    expect([loaded.historyEpoch, next.historyEpoch]).toEqual([0, 0]);

    // A live reset (compaction, regrouping) replaces the rows on screen: a new
    // window, so an earlier page requested against the old one is dropped and
    // the scroll view does not anchor across it.
    const reset = applyTranscriptResponse(
      { ...next, loadingOlder: true },
      transcript({ latest_seq: 10, reset: true, entries: [entry(9, { stable_id: 'thought:9' })] }),
    );
    expect(reset.historyEpoch).toBe(1);
    expect(reset.loadingOlder).toBe(false);
  });
});

describe('transcript cache: display and language changes', () => {
  const languageOf = (init?: RequestInit) => new Headers(init?.headers).get('accept-language') ?? '';
  /** Every answer names the language it was asked for in, as the daemon words a row's label. */
  const live = (language: string, id: number) => transcript({ latest_seq: id, entries: [entry(id, { stable_id: `m${id}`, label: language })] });
  const page = (language: string, position: number) => ({
    items: [{ stable_id: `old:${position}`, position, role: 'agent', label: language, text: 'earlier' }],
    before: { position, stable_id: `old:${position}` },
    frontier: 9,
  });
  const labels = (id: string) => {
    const cached = transcripts().entries[id];
    return [...cached.olderItems.map(item => item.label), ...cached.orderedIds.map(key => cached.entriesById[key].label)];
  };
  let stop: () => void;

  beforeEach(async () => {
    await configureLanguage('en');
    stop = startTranscriptSync();
  });

  afterEach(async () => {
    stop();
    await configureLanguage('en');
  });

  it('discards delayed earlier pages and retries the entire cached range when watched', async () => {
    sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 1 }));
    let release!: (response: Response) => void;
    let requests = 0;
    mockFetch({
      '/api/v1/conversations/main': () => jsonResponse(live('live', 9)),
      '/api/v1/sessions/main/history': () => {
        switch (++requests) {
          case 1: return jsonResponse(page('old', 5));
          case 2: return jsonResponse(page('old', 3));
          case 3: return new Promise<Response>(resolve => { release = resolve; });
          case 4: throw new Error('offline');
          case 5: return jsonResponse(page('new', 5));
          default: return jsonResponse(page('new', 3));
        }
      },
    });
    await transcripts().openConversation('main');
    await transcripts().loadEarlierHistory('main');
    await transcripts().loadEarlierHistory('main');
    const pending = transcripts().loadEarlierHistory('main');
    transcripts().closeConversation();
    useSessionStore.setState({ meta: { ...sessions().meta!, tool_output: 'inline' } });
    release(jsonResponse(page('obsolete', 1)));
    await pending;
    expect(requests).toBe(3);
    expect(labels('main')).toEqual(['old', 'old', 'live']);
    await transcripts().watchConversation('main');
    expect(transcripts().entries.main).toMatchObject({ loadingOlder: false, displayError: expect.stringContaining('offline') });
    expect(labels('main')).toEqual(['old', 'old', 'live']);
    await transcripts().syncConversation('main');
    expect(labels('main')).toEqual(['new', 'new', 'live']);
    expect(transcripts().entries.main).toMatchObject({ olderPrepends: 2, displayError: null, historyCursor: page('', 3).before });
  });

  it('reissues a pending first earlier page on a display change and ignores the late answer', async () => {
    sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 1 }));
    let release!: (response: Response) => void;
    let requests = 0;
    mockFetch({
      '/api/v1/conversations/main': () => jsonResponse(live('live', 9)),
      '/api/v1/sessions/main/history': () => {
        if (++requests === 1) return new Promise<Response>(resolve => { release = resolve; });
        return jsonResponse(page('new', 5));
      },
    });
    await transcripts().openConversation('main');
    const pending = transcripts().loadEarlierHistory('main');
    useSessionStore.setState({ meta: { ...sessions().meta!, tool_output: 'inline' } });
    await flush();
    expect(labels('main')).toEqual(['new', 'live']);
    release(jsonResponse(page('obsolete', 2)));
    await pending;
    expect(labels('main')).toEqual(['new', 'live']);
    expect(transcripts().entries.main).toMatchObject({ loadingOlder: false, olderPrepends: 1, historyCursor: page('', 5).before });
  });

  it('ignores superseded initial and display reads of a stopped session', async () => {
    const stopped = liveRow('main', { state: 'stopped', capabilities: { ...liveRow('main').capabilities, open: false, read_history: true } });
    sessions().applySnapshot(snapshot([stopped], { sequence: 1 }));
    const pending: ((response: Response) => void)[] = [];
    mockFetch({
      '/api/v1/sessions/main/history': () => new Promise<Response>(resolve => pending.push(resolve)),
    });
    const first = transcripts().openConversation('main');
    const setLines = (tool_output_lines: number) =>
      useSessionStore.setState({ meta: { ...sessions().meta!, tool_output: 'inline', tool_output_lines } });
    setLines(0);
    pending[1](jsonResponse(page('zero', 5)));
    await flush();
    pending[0](jsonResponse(page('obsolete', 3)));
    await first;
    expect(labels('main')).toEqual(['zero']);
    setLines(1);
    setLines(5);
    setLines(5);
    expect(pending).toHaveLength(4);
    pending[3](jsonResponse(page('five', 5)));
    await flush();
    pending[2](jsonResponse(page('one', 5)));
    await flush();
    expect(labels('main')).toEqual(['five']);
    expect(transcripts().entries.main).toMatchObject({ displayStale: false, loading: false, olderPrepends: 0 });
  });

  it('keeps live resets moving while a display read stalls and fails', async () => {
    sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 1 }));
    let fail!: (error: Error) => void;
    let position = 9;
    let requests = 0;
    const net = mockFetch({
      '/api/v1/conversations/main': () => jsonResponse({ ...live('live', position), latest_seq: position === 4 ? 9 : position, reset: true }),
      '/api/v1/sessions/main/history': () => {
        if (++requests === 1) return jsonResponse(page('old', 5));
        if (requests === 2) return new Promise<Response>((_, reject) => { fail = reject; });
        throw new Error('offline');
      },
    });
    await transcripts().openConversation('main');
    await transcripts().loadEarlierHistory('main');
    position = 4;
    await transcripts().syncConversation('main', { force: true });
    useSessionStore.setState({ meta: { ...sessions().meta!, tool_output: 'inline' } });
    expect(net.urls()).toContainEqual(expect.stringContaining('before_position=6'));
    position = 10;
    void transcripts().syncConversation('main', { force: true });
    await flush();
    expect(transcripts().entries.main.latestSeq).toBe(10);
    fail(new Error('offline'));
    await flush();
    position = 11;
    await transcripts().syncConversation('main', { force: true });
    expect(transcripts().entries.main).toMatchObject({ latestSeq: 11, displayError: expect.stringContaining('offline') });
    expect(labels('main')).toEqual(['old', 'live']);
  });

  it('drops every cached conversation and reads the open and watched ones again, keeping unanswered prompts', async () => {
    const stopped = liveRow('split', { state: 'stopped', capabilities: { ...liveRow('split').capabilities, open: false, read_history: true } });
    sessions().applySnapshot(snapshot([liveRow('other'), liveRow('main'), stopped], { sequence: 1 }));
    const net = mockFetch({
      '/api/v1/conversations/other': (_url, init) => jsonResponse(live(languageOf(init), 9)),
      '/api/v1/conversations/main': (_url, init) => jsonResponse(live(languageOf(init), 9)),
      '/api/v1/sessions/main/history': (_url, init) => jsonResponse(page(languageOf(init), 5)),
      '/api/v1/sessions/split/history': (_url, init) => jsonResponse(page(languageOf(init), 5)),
    });
    await transcripts().openConversation('other');
    await transcripts().openConversation('main');
    await transcripts().loadEarlierHistory('main');
    await transcripts().watchConversation('split');
    transcripts().addOptimisticPrompt('main', 'cmd-1', 'not answered yet');
    expect([labels('other'), labels('main'), labels('split')]).toEqual([['en'], ['en', 'en'], ['en']]);
    const before = net.calls.length;

    await configureLanguage('fr');
    await flush();

    expect(transcripts()).toMatchObject({ activeId: 'main', watchedIds: ['split'] });
    // The whole window is asked for: an increment would leave the rows already loaded in English.
    expect(net.urls().slice(before)).toEqual(['/api/v1/conversations/main', '/api/v1/sessions/split/history']);
    expect([labels('main'), labels('split')]).toEqual([['fr'], ['fr']]);
    expect(transcripts().entries.main.pendingLocalPrompts.map(prompt => prompt.text)).toEqual(['not answered yet']);
    // A conversation nobody is looking at is read when it is opened, though its version has not moved.
    await transcripts().openConversation('other');
    expect(labels('other')).toEqual(['fr']);
    await transcripts().loadEarlierHistory('main');
    expect(labels('main')).toEqual(['fr', 'fr']);
  });

  it.each(['before', 'after'] as const)('discards answers asked for in the previous language that arrive %s the new ones', async order => {
    sessions().applySnapshot(snapshot([liveRow('main')], { sequence: 1 }));
    const held: { language: string; path: string; answer: (response: Response) => void }[] = [];
    const hold = (path: string) => (_url: string, init?: RequestInit) =>
      new Promise<Response>(answer => held.push({ language: languageOf(init), path, answer }));
    const conversation = hold('live');
    let holding = false;
    mockFetch({
      '/api/v1/conversations/main': (url, init) => holding ? conversation(url, init) : jsonResponse(live(languageOf(init), 9)),
      '/api/v1/sessions/main/history': hold('history'),
    });
    await transcripts().openConversation('main');
    holding = true;
    // An increment and an earlier page are both on their way when the language changes.
    void transcripts().syncConversation('main', { force: true });
    void transcripts().loadEarlierHistory('main');
    await configureLanguage('fr');
    await flush();
    const release = async (language: string) => {
      for (const request of held.filter(one => one.language === language)) {
        request.answer(jsonResponse(request.path === 'live' ? live(language, language === 'en' ? 12 : 9) : page(language, 5)));
      }
      await flush();
    };
    for (const language of order === 'before' ? ['en', 'fr'] : ['fr', 'en']) await release(language);
    expect(labels('main')).toEqual(['fr']);
    expect(transcripts().entries.main).toMatchObject({ latestSeq: 9, loading: false, loadingOlder: false, hasMoreHistory: true, historyCursor: null });
    expect(held.map(({ language, path }) => `${language} ${path}`)).toEqual(['en live', 'en history', 'fr live']);
  });
});

// The desktop app holds a notification button press until the store has caught up.
it('a requested snapshot catches the store up even when nothing changed', async () => {
  mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([], { sequence: 4 })) });
  await sessions().boot();
  const caughtUp = () => [sessions().streamStatus, sessions().caughtUp];
  // The stream is live before it delivers anything.
  FakeEventSource.last.emit('open');
  expect(caughtUp()).toEqual(['live', false]);
  FakeEventSource.last.emit('runtime', delta(4, 5));
  expect(caughtUp()).toEqual(['live', true]);
  sessions().requestFreshSnapshot();
  expect(caughtUp()).toEqual(['reconnecting', false]);
  // A failed attempt still owes the whole snapshot.
  vi.useFakeTimers();
  try {
    FakeEventSource.last.emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS);
  } finally { vi.useRealTimers(); }
  expect(FakeEventSource.instances).toHaveLength(3);
  expect(FakeEventSource.last.url).not.toContain('since=');
  FakeEventSource.last.emit('open');
  expect(caughtUp()).toEqual(['live', false]);
  FakeEventSource.last.emit('runtime', { kind: 'snapshot', cursor: cursor(5), snapshot: snapshot([], { sequence: 5 }) });
  expect(caughtUp()).toEqual(['live', true]);
  // Nothing here is current while the daemon replaces it.
  FakeEventSource.last.emit('runtime', { kind: 'reset_required' });
  expect(caughtUp()).toEqual(['live', false]);
});

describe('runtime stream: a change of language', () => {
  afterEach(() => configureLanguage('en'));

  it('replaces what the daemon worded for the previous language, and follows the new one', async () => {
    await configureLanguage('en');
    const waiting = (language: string) => liveRow('s1', { pending_elicitations: [{ id: 'q1', message: `asked in ${language}`, fields: [] }] });
    mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([waiting('en')], { sequence: 4 })) });
    await sessions().boot();
    const english = FakeEventSource.last;
    expect(english.url).toContain('language=en');

    await configureLanguage('fr');
    const french = FakeEventSource.last;
    expect(new URL(french.url, 'http://x').searchParams.get('language')).toBe('fr');
    // Resuming from a cursor would send only later changes.
    expect(french.url).not.toContain('since=');
    expect(english.closed).toBe(true);
    french.emit('runtime', { kind: 'snapshot', cursor: cursor(4), snapshot: snapshot([waiting('fr')], { sequence: 4 }) });
    const row = sessions().sessionsById.s1 as ViewerSession;
    expect(row.pending_elicitations?.[0].message).toBe('asked in fr');

    // The configuration names the same language again with every snapshot; that is not a change.
    const connections = FakeEventSource.instances.length;
    await configureLanguage('fr');
    expect(FakeEventSource.instances).toHaveLength(connections);
  });

  it('reads an open stopped session again in the new language, and settles', async () => {
    await configureLanguage('en');
    const stop = startTranscriptSync();
    try {
      const stopped = liveRow('s1', { state: 'stopped', latest_event_ordinal: 2, capabilities: { ...liveRow('s1').capabilities, open: false, read_history: true } });
      const net = mockFetch({
        '/api/v1/snapshot': () => jsonResponse(snapshot([], { sequence: 4 })),
        '/api/v1/sessions/s1/row': () => jsonResponse({ row: stopped }),
        '/api/v1/sessions/s1/history': (_url, init) => jsonResponse({
          items: [{ stable_id: 'a1', position: 1, role: 'agent', label: new Headers(init?.headers).get('accept-language'), text: 'reply' }],
          before: null,
          frontier: 1,
        }),
      });
      await sessions().boot();
      await sessions().ensureSessionDetail('s1');
      await transcripts().openConversation('s1');
      const labels = () => transcripts().entries.s1.olderItems.map(item => item.label);
      expect(labels()).toEqual(['en']);

      await configureLanguage('fr');
      await flush();
      expect(labels()).toEqual(['fr']);
      FakeEventSource.last.emit('runtime', { kind: 'snapshot', cursor: cursor(4), snapshot: snapshot([], { sequence: 4 }) });
      await flush();
      expect(transcripts().activeId).toBe('s1');
      expect(labels()).toEqual(['fr']);
      expect(transcripts().entries.s1).toMatchObject({ loading: false, historyLoaded: true, error: null });
      // One read for the new language and one for the new connection, as any reconnection makes.
      const reads = () => net.urls().filter(url => url.endsWith('/history')).length;
      expect(reads()).toBe(3);
      await flush();
      expect(reads()).toBe(3);
    } finally {
      stop();
    }
  });
});
