// Auth, the runtime snapshot, and its live stream.
//
// Boot is deliberately thin: one `GET /api/v1/snapshot` answers both "am I
// signed in" (401 means no) and "what is the state". It does not call
// `/auth/session` or `/api/v1/options`. When the initial route is a
// conversation, that conversation's fetch starts in parallel with the
// snapshot, since neither needs the other.
//
// Rows live in `sessionsById`. A summary row (`detail: false`) is replaced by
// a detail row as soon as `ensureSessionDetail` fetches one, even when the
// stream moved the row meanwhile (the row then stays stale and is read again
// after a backoff). A later stream change (a new summary row or a `detail_changed`
// notice) never takes a detail row away: the row stays in place, marked in
// the stale flag, and the next detail fetch replaces it. A mounted
// conversation therefore keeps its scroll, focus, attachments and open
// elicitations while its detail refreshes.

import { useEffect, useRef } from 'react';
import { create } from 'zustand';
import { attentionSessions, visibleLaunchFailures } from './selectors';
import {
  ApiError,
  configureApi,
  dispatchAction as postAction,
  getSessionRow,
  getSnapshot,
  login,
  logout,
} from '../api/client';
import { ViewerEventStream, type StreamStatus } from '../api/events';
import { t, tf } from '../l10n';
import {
  isSummaryRow,
  resolveSessionInterned,
  type ConversationVersion,
  type DecisionCard,
  type InternedTable,
  type PriorityActionKind,
  type PriorityActionRequest,
  type PriorityActionResult,
  type PriorityItem,
  type RuntimeCursor,
  type SessionRow,
  type SessionSummary,
  type SnapshotMetadata,
  type ViewerFrame,
  type ViewerSession,
  type ViewerSnapshotWire,
} from '../api/types';
import { elicitationSubmissionKey, parseRoute, useUiStore } from './useUiStore';
import { useTranscriptStore } from './useTranscriptStore';
import { priorityActionKey, visiblePriorityDecisionItems, type PendingPriorityAction } from './priorityDecisions';
import { clearAllDraftState } from '../features/conversation/draftQueue';
import { failureDismissalTarget } from '../features/notifications/notificationsLogic';
import {
  clearAllElicitationDrafts,
  hasElicitationDrafts,
  pruneElicitationDrafts,
} from '../features/elicitation/elicitationDrafts';

export type AuthState = 'checking' | 'signed_out' | 'signed_in';
/** `upgrading` overrides the stream status while the daemon hands off. */
export type ConnectionState = StreamStatus | 'upgrading';

export const sameCursor = (a: RuntimeCursor | null, b: RuntimeCursor | null): boolean =>
  Boolean(a && b && a.incarnation === b.incarnation && a.sequence === b.sequence);

interface SessionDetail {
  row?: ViewerSession;
  pins?: number;
  stale?: boolean;
  epoch: number;
  /** The one request allowed to publish; `abort` cancels its fetch once the record no longer carries it. */
  request?: { promise: Promise<void>; abort: () => void };
  /** A scheduled re-read after the stream moved the session mid-fetch. */
  retry?: ReturnType<typeof setTimeout>;
  error?: string;
}

export { priorityActionKey, visiblePriorityDecisionItems } from './priorityDecisions';
export type { PendingPriorityAction } from './priorityDecisions';

interface SessionState {
  auth: AuthState;
  streamStatus: StreamStatus;
  upgrading: boolean;
  bootError: string | null;
  meta: SnapshotMetadata | null;
  decisionCards: DecisionCard[];
  decisionCardsCursor: RuntimeCursor | null;
  sessionsById: Record<string, SessionRow>;
  pendingPriorityActions: Record<string, PendingPriorityAction>;
  priorityAction: (item: PriorityItem, action: PriorityActionKind) => Promise<PriorityActionResult | null>;
  details: Record<string, SessionDetail>;
  missingSessions: Record<string, true>;
  onDemandOrder: string[];
  sessionRemovalEpoch: number;
  suspendedCatalogEpoch: number;
  childCatalogEpoch: number;
  childCatalogEpochs: Record<string, number>;
  catalogResetEpoch: number;
  /** Moves whenever a session becomes confirmed missing or stops being so; every list refreshes on it. */
  missingEpoch: number;
  attentionRowIds: ReadonlySet<string>;
  elicitationRowIds: ReadonlySet<string>;
  dismissedLaunchFailureIds: Record<string, true>;
  /** Daemon incarnation for the displayed snapshot; survives `reset_required` until replaced. */
  snapshotIncarnation: string | null;
  attentionCount: number;
  hasStartupAttention: boolean;
  interned: InternedTable;
  cursor: RuntimeCursor | null;
  /** Latest server transcript version per session, from stream frames and conversation fetches. */
  conversationVersions: Record<string, ConversationVersion>;

  boot: () => Promise<void>;
  /** Reconnect the active runtime stream after the desktop window resumes. */
  reconnectAfterResume: () => void;
  signIn: (code: string) => Promise<void>;
  signOut: () => Promise<void>;
  /** Install a snapshot and start the stream. Public so tests and re-sync can use it. */
  applySnapshot: (snapshot: ViewerSnapshotWire, versions?: Record<string, ConversationVersion>) => void;
  /** Apply a stream frame. Returns whether state changed. Throws when the frame cannot apply. */
  applyFrame: (frame: ViewerFrame) => boolean;
  /** Fetch detail for a summary row or a stale detail row; resolves with the fresh row. */
  ensureSessionDetail: (id: string, options?: { force?: boolean }) => Promise<SessionRow | undefined>;
  dispatchAction: typeof postAction;
  dismissNotification: (row: SessionRow) => Promise<void>;
  dismissLaunchFailure: (id: string) => void;
  noteDestroyRequested: (id: string) => void;
  /** Record a conversation version seen outside the stream; never lowers a known `latest_seq`. */
  noteConversationVersion: (id: string, version: ConversationVersion) => void;
  handleSignedOut: () => void;
}

let decisionCardBatch: { mode: 'replace' | 'patch'; entries: Map<string, DecisionCard | null> } | null = null;

export function reconcilePriorityActions(
  pending: Record<string, PendingPriorityAction>,
  meta: SnapshotMetadata | null,
): Record<string, PendingPriorityAction> {
  const decisions = meta?.priority_decisions;
  const activity = meta?.priority_activity;
  const entries = Object.entries(pending).filter(([, action]) => {
    if (decisions && decisions.incarnation !== action.incarnation) return false;
    if (activity && activity.incarnation !== action.incarnation) return false;
    return action.status !== 'settled' || !decisions || !activity ||
      decisions.revision < action.decisions_revision || activity.revision < action.activity_revision;
  });
  return entries.length === Object.keys(pending).length ? pending : Object.fromEntries(entries);
}

function compareDecisionCards(a: DecisionCard, b: DecisionCard): number {
  return b.created_at_ms - a.created_at_ms || (a.decision_id < b.decision_id ? -1 : a.decision_id > b.decision_id ? 1 : 0);
}

function sortDecisionCards(cards: Iterable<DecisionCard>): DecisionCard[] {
  return [...cards].sort(compareDecisionCards);
}

function upsertSortedDecisionCard(cards: readonly DecisionCard[], card: DecisionCard): DecisionCard[] {
  const result = cards.filter(existing => existing.decision_id !== card.decision_id);
  const index = result.findIndex(existing => compareDecisionCards(card, existing) < 0);
  result.splice(index < 0 ? result.length : index, 0, card);
  return result;
}

let stream: ViewerEventStream | undefined;
let lastDetailEpoch = 0;

/**
 * Store `detail`, or drop it when nothing holds it (a live row, a cached row, a request,
 * a scheduled retry or a pin). Dropping revokes request authority, and a retry timer the
 * record no longer carries is cancelled.
 */
function putDetail(details: Record<string, SessionDetail>, id: string, detail: SessionDetail | undefined, live: boolean): void {
  const timer = details[id]?.retry;
  const request = details[id]?.request;
  const keep = Boolean(detail && (live || detail.row || detail.request || detail.retry !== undefined || (detail.pins ?? 0) > 0));
  if (timer !== undefined && (!keep || detail?.retry !== timer)) clearTimeout(timer);
  // A request the record no longer carries has lost its authority; stop its fetch too.
  if (request && (!keep || detail?.request !== request)) request.abort();
  if (detail && keep) details[id] = detail;
  else delete details[id];
}

/** Retain a view's detail until it unmounts. */
export function retainSessionDetail(id: string): () => void {
  useSessionStore.setState(state => ({ details: { ...state.details, [id]: {
    ...state.details[id], epoch: state.details[id]?.epoch ?? ++lastDetailEpoch,
    pins: (state.details[id]?.pins ?? 0) + 1,
  } } }));
  let released = false;
  return () => {
    if (released) return;
    released = true;
    useSessionStore.setState(state => {
      const existing = state.details[id];
      if (!existing?.pins) return state;
      const details = { ...state.details };
      putDetail(details, id, { ...existing, pins: existing.pins - 1 }, Boolean(state.sessionsById[id]));
      return { details };
    });
  };
}

const reportedRefreshFailures = new WeakSet<object>();

/**
 * An explicit Refresh or Retry of a session: reads its detail again even over a full row or a
 * missing mark (only a successful read clears one), and reports a failure. A view without a row,
 * or with only a summary, shows the recorded detail error itself, so the toast is for a full row.
 */
export function refreshSessionDetail(id: string): void {
  useSessionStore.getState().ensureSessionDetail(id, { force: true }).catch(error => {
    // Overlapping refreshes join one read and are rejected with its one error: report it once.
    if (typeof error === 'object' && error !== null) {
      if (reportedRefreshFailures.has(error)) return;
      reportedRefreshFailures.add(error);
    }
    const row = selectSessionRow(useSessionStore.getState(), id);
    if (row && !isSummaryRow(row)) useUiStore.getState().pushToast('error', tf('Could not refresh: %s', describe(error)));
  });
}

/**
 * Single owner for keeping an open session's detail row hydrated, pinned against
 * on-demand LRU eviction, refreshed on live-to-stopped transitions, and refreshed
 * whenever the stale flag or summary rows mark it outdated.
 */
export function useRetainedSessionDetail(
  id: string | null | undefined,
  onError?: (error: unknown) => void,
): void {
  const signedOut = useSessionStore(state => state.auth === 'signed_out');
  const inLive = useSessionStore(state => Boolean(id && state.sessionsById[id]));
  const needsDetail = useSessionStore(state =>
    Boolean(id && !state.missingSessions[id] && (state.sessionsById[id]?.detail === false || state.details[id]?.stale === true || (!selectSessionRow(state, id) && !selectDetailError(state, id)))),
  );
  const detailEpoch = useSessionStore(state => (id ? state.details[id]?.epoch ?? 0 : 0));
  const onErrorRef = useRef(onError);
  onErrorRef.current = onError;
  const prior = useRef({ id, inLive });

  useEffect(() => {
    if (!id || signedOut) return;
    let cancelled = false;
    const release = retainSessionDetail(id);
    const state = useSessionStore.getState();
    const liveRow = state.sessionsById[id];
    if ((!liveRow || liveRow.detail === false || state.details[id]?.stale)) {
      void state.ensureSessionDetail(id).catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    }
    return () => {
      cancelled = true;
      release();
    };
  }, [id, signedOut]);

  useEffect(() => {
    const removed = prior.current.id === id && prior.current.inLive && !inLive;
    prior.current = { id, inLive };
    // A session already confirmed missing has nothing to refresh when the stream drops it.
    if (!removed || !id || signedOut || useSessionStore.getState().missingSessions[id]) return;
    let cancelled = false;
    void useSessionStore
      .getState()
      .ensureSessionDetail(id, { force: true })
      .catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    return () => {
      cancelled = true;
    };
  }, [id, inLive, signedOut]);

  useEffect(() => {
    if (!id || signedOut || !needsDetail) return;
    let cancelled = false;
    void useSessionStore
      .getState()
      .ensureSessionDetail(id)
      .catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    return () => {
      cancelled = true;
    };
  }, [id, needsDetail, detailEpoch, signedOut]);
}
/** Wait before reading a row again after the stream moved it mid-fetch; one timer per session. */
export const DETAIL_RETRY_BACKOFF_MS = 1000;
function setDetailRetry(id: string, retry: ReturnType<typeof setTimeout> | undefined): void {
  useSessionStore.setState(state => {
    const details = { ...state.details };
    const detail: SessionDetail = { ...state.details[id], epoch: state.details[id]?.epoch ?? ++lastDetailEpoch, retry };
    if (retry === undefined) delete detail.retry;
    putDetail(details, id, detail, Boolean(state.sessionsById[id]));
    return { details };
  });
}

function cancelDetailRetry(id: string): void {
  if (useSessionStore.getState().details[id]?.retry !== undefined) setDetailRetry(id, undefined);
}

// A confirmed-missing session is read again only on request (Retry), never by a timer; marking a
// session missing also cancels its pending timer (`putDetail`).
function scheduleDetailRetry(id: string): void {
  const state = useSessionStore.getState();
  if (state.missingSessions[id] || state.details[id]?.retry !== undefined) return;
  const timer: ReturnType<typeof setTimeout> = setTimeout(() => {
    if (useSessionStore.getState().details[id]?.retry !== timer) return;
    setDetailRetry(id, undefined);
    useSessionStore
      .getState()
      .ensureSessionDetail(id, { force: true })
      .catch(error => console.warn('Could not refresh session detail', error));
  }, DETAIL_RETRY_BACKOFF_MS);
  setDetailRetry(id, timer);
}
let bootGeneration = 0;

function stopStream(): void {
  stream?.stop();
  stream = undefined;
}

/**
 * Retire non-submitting elicitation markers only once every cached session
 * projection has dropped the request. Reviewer permissions appear on both
 * the reviewed parent (`review.<child>.<inner>`) and the reviewer child
 * (`<inner>`), whose detail updates can arrive independently.
 */
export function pruneElicitationSubmissionsForSessions(
  sessionsById: Record<string, SessionRow>,
  extraSession?: ViewerSession,
): void {
  const hasSubmissions = Object.keys(useUiStore.getState().elicitationSubmissions).length > 0;
  const hasDrafts = hasElicitationDrafts();
  if (!hasSubmissions && !hasDrafts) return;
  const storeState = useSessionStore.getState();
  const rows: SessionRow[] = [];
  const seen = new Set<string>();
  const addRow = (row: SessionRow | undefined) => {
    if (!row || seen.has(row.id)) return;
    seen.add(row.id);
    rows.push(row);
  };
  if (sessionsById === storeState.sessionsById) {
    for (const id of new Set([...storeState.elicitationRowIds, ...storeState.onDemandOrder])) {
      if (id !== extraSession?.id) addRow(selectSessionRow(storeState, id));
    }
  } else {
    for (const row of Object.values(sessionsById)) {
      if (row.id !== extraSession?.id) addRow(row);
    }
  }
  addRow(extraSession);
  const liveKeys = new Set<string>();
  const pendingSummaryIds = new Set<string>();
  for (const row of rows) {
    if (row.detail === false) {
      for (const id of row.pending_elicitation_ids ?? []) {
        liveKeys.add(elicitationSubmissionKey(row.id, id));
      }
      if ((row.pending_elicitation_ids?.length ?? 0) === 0 && row.pending_elicitation_count > 0) {
        pendingSummaryIds.add(row.id);
        for (const reviewerId of row.reviewer_session_ids ?? []) {
          pendingSummaryIds.add(reviewerId);
        }
      }
    } else {
      for (const req of row.pending_elicitations ?? []) {
        liveKeys.add(elicitationSubmissionKey(row.id, req.id));
      }
    }
    const card = row.notification_card;
    const form = card?.form;
    if (form?.source === 'elicitation' && form.request_id) {
      liveKeys.add(elicitationSubmissionKey(card?.holder || row.id, form.request_id));
    }
  }
  const isLive = (key: string): boolean => {
    if (liveKeys.has(key)) return true;
    const sep = key.indexOf(':');
    return sep > 0 && pendingSummaryIds.has(key.slice(0, sep));
  };
  if (hasSubmissions) {
    useUiStore.getState().pruneElicitationSubmissions(isLive);
  }
  if (hasDrafts) {
    pruneElicitationDrafts(isLive);
  }
}

export const useSessionStore = create<SessionState>((set, get) => ({
  auth: 'checking',
  streamStatus: 'idle',
  upgrading: false,
  bootError: null,
  meta: null,
  decisionCards: [],
  decisionCardsCursor: null,
  sessionsById: {},
  pendingPriorityActions: {},
  priorityAction: async (item, action) => {
    const key = priorityActionKey(item, action);
    if (get().pendingPriorityActions[key]?.status === 'in_flight') return null;
    const incarnation = item.kind === 'launch'
      ? get().meta?.priority_activity?.incarnation
      : get().meta?.priority_decisions?.incarnation ?? get().meta?.priority_activity?.incarnation;
    if (!incarnation) throw new Error(t('Priority is not available from this daemon.'));
    const flight: PendingPriorityAction = { incarnation, status: 'in_flight' };
    const request: PriorityActionRequest = {
      session_id: item.session_id,
      item_id: item.id,
      action,
      ...(action === 'acknowledge_work' && item.episode_id ? { episode_id: item.episode_id } : {}),
    };
    set(state => {
      const pendingPriorityActions = { ...state.pendingPriorityActions, [key]: flight };
      return {
        pendingPriorityActions,
        ...derived({ ...state, pendingPriorityActions }, state.sessionsById, [], visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds)),
      };
    });
    try {
      const result = await get().dispatchAction({ action: 'priority-action', priority_action: request });
      const settled = result.priority_action;
      if (!settled) throw new Error(t('The daemon returned an invalid Priority action result.'));
      let owned = false;
      set(state => {
        if (state.pendingPriorityActions[key] !== flight) return state;
        owned = true;
        const pendingPriorityActions = reconcilePriorityActions({
          ...state.pendingPriorityActions,
          [key]: { status: 'settled' as const, ...settled },
        }, state.meta);
        return {
          pendingPriorityActions,
          ...derived({ ...state, pendingPriorityActions }, state.sessionsById, [], visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds)),
        };
      });
      return owned ? settled : null;
    } catch (error) {
      let owned = false;
      set(state => {
        if (state.pendingPriorityActions[key] !== flight) return state;
        owned = true;
        const pendingPriorityActions = { ...state.pendingPriorityActions };
        delete pendingPriorityActions[key];
        return {
          pendingPriorityActions,
          ...derived({ ...state, pendingPriorityActions }, state.sessionsById, [], visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds)),
        };
      });
      if (owned) throw error;
      return null;
    }
  },
  details: {}, missingSessions: {}, onDemandOrder: [], sessionRemovalEpoch: 0, suspendedCatalogEpoch: 0, childCatalogEpoch: 0, childCatalogEpochs: {}, catalogResetEpoch: 0, missingEpoch: 0,
  attentionRowIds: new Set(), elicitationRowIds: new Set(), dismissedLaunchFailureIds: {}, snapshotIncarnation: null, attentionCount: 0, hasStartupAttention: false,
  interned: {},
  cursor: null,
  conversationVersions: {},

  dismissNotification: async row => {
    const target = failureDismissalTarget(row);
    if (!target) throw new Error(t('This notification cannot be dismissed.'));
    await get().dispatchAction({ action: 'dismiss-notification', session_id: row.id, target });
  },

  reconnectAfterResume: () => {
    if (get().auth !== 'signed_in' || !stream) return;
    stream.reconnectNow();
  },

  boot: async () => {
    const generation = ++bootGeneration;
    configureApi({
      signIn: () => bootGeneration,
      onUnauthorized: () => get().handleSignedOut(),
      onUpgrade: pending => set({ upgrading: pending }),
    });
    set(state => {
      const details = { ...state.details };
      for (const [id, detail] of Object.entries(details)) {
        if (!detail.request) continue;
        const next = { ...detail };
        delete next.request;
        putDetail(details, id, next, Boolean(state.sessionsById[id]));
      }
      return { auth: 'checking', upgrading: false, bootError: null, details };
    });
    // A conversation route starts its fetch now; the snapshot is not needed to ask for it.
    const route = parseRoute(location.hash);
    if (route.name === 'conversation') {
      void useTranscriptStore.getState().openConversation(route.sessionId);
    }
    // Panes that stayed mounted across a sign-out (the desktop split) watch
    // the same conversations again.
    for (const id of useTranscriptStore.getState().watchedIds) {
      void useTranscriptStore.getState().watchConversation(id);
    }
    try {
      const snapshot = await getSnapshot();
      if (generation !== bootGeneration) return;
      get().applySnapshot(snapshot);
      set({ auth: 'signed_in' });
      startStream();
    } catch (error) {
      if (generation !== bootGeneration) return;
      if (error instanceof ApiError && error.status === 401) return; // `handleSignedOut` already ran
      set({ auth: 'checking', bootError: error instanceof Error ? error.message : String(error) });
      useUiStore.getState().pushToast('error', tf('Could not load Mjolnir: %s', describe(error)));
    }
  },

  signIn: async code => {
    await login(code);
    await get().boot();
  },

  signOut: async () => {
    try {
      await logout();
    } catch (error) {
      useUiStore.getState().pushToast('error', tf('Could not sign out: %s', describe(error)));
      return;
    }
    useUiStore.getState().setPendingDecisionId(null);
    get().handleSignedOut();
  },

  handleSignedOut: () => {
    bootGeneration += 1;
    stopStream();
    for (const detail of Object.values(get().details)) {
      if (detail.retry !== undefined) clearTimeout(detail.retry);
      detail.request?.abort();
    }
    decisionCardBatch = null;
    // Nothing from the previous viewer survives a sign-out in this tab, except
    // UI navigation intent (route, tab, pending decision target) across an
    // initial 401 sign-in prompt.
    useTranscriptStore.getState().clearAll();
    clearAllDraftState();
    clearAllElicitationDrafts();
    useUiStore.getState().clearElicitationSubmissions();
    set({
      auth: 'signed_out',
      streamStatus: 'idle',
      upgrading: false,
      bootError: null,
      meta: null,
      decisionCards: [],
      decisionCardsCursor: null,
      sessionsById: {},
      pendingPriorityActions: {},
      details: {}, missingSessions: {}, onDemandOrder: [], sessionRemovalEpoch: 0, suspendedCatalogEpoch: 0, childCatalogEpoch: 0, childCatalogEpochs: {}, catalogResetEpoch: 0, missingEpoch: 0,
  attentionRowIds: new Set(), elicitationRowIds: new Set(), dismissedLaunchFailureIds: {}, snapshotIncarnation: null, attentionCount: 0, hasStartupAttention: false,
      interned: {},
      cursor: null,
      conversationVersions: {},
    });
  },

  applySnapshot: (snapshot, versions) => {
    const interned = snapshot.interned ?? {};
    const rows: Record<string, SessionRow> = {};
    for (const wire of snapshot.sessions) {
      const row = resolveSessionInterned(wire, interned);
      rows[row.id] = row;
    }
    const { sessions: _sessions, cursor, interned: _interned, ...meta } = snapshot;
    decisionCardBatch = null;
    set(state => {
      const membershipChanges = [
        ...Object.values(state.sessionsById).filter(row => !rows[row.id]),
        ...Object.values(rows).filter(row => !state.sessionsById[row.id]),
      ];
      const catalog = catalogEpochs(state, membershipChanges, false, []);
      const details: Record<string, SessionDetail> = {};
      for (const id of new Set([...Object.keys(state.details), ...Object.keys(rows)])) {
        const old = state.details[id];
        const detail: SessionDetail = { ...old, epoch: ++lastDetailEpoch };
        if (rows[id]) { delete detail.row; delete detail.stale; }
        else if (detail.row && state.meta !== null) detail.stale = true;
        putDetail(details, id, detail, Boolean(rows[id]));
      }
      const incarnation = cursor?.incarnation || null;
      const sameIncarnation = incarnation !== null && incarnation === state.snapshotIncarnation;
      const dismissedLaunchFailureIds = sameIncarnation
        ? pruneDismissedFailures(state.dismissedLaunchFailureIds, meta.launch_failures)
        : {};
      const nextMeta = meta as SnapshotMetadata;
      const pendingPriorityActions = sameIncarnation ? reconcilePriorityActions(state.pendingPriorityActions, nextMeta) : {};
      return {
      ...catalog,
      catalogResetEpoch: state.catalogResetEpoch + (state.meta !== null ? 1 : 0),
      meta: nextMeta,
      decisionCards: snapshot.decision_cards !== undefined ? sortDecisionCards(snapshot.decision_cards) : state.decisionCards,
      decisionCardsCursor: snapshot.decision_cards !== undefined ? snapshot.cursor : null,
      sessionsById: rows,
      pendingPriorityActions,
      sessionRemovalEpoch: state.sessionRemovalEpoch + (Object.keys(state.sessionsById).some(id => !rows[id]) ? 1 : 0),
      dismissedLaunchFailureIds,
      snapshotIncarnation: incarnation,
      ...derived({ ...state, meta: nextMeta, pendingPriorityActions }, rows, Object.keys(rows), visibleLaunchFailures(meta.launch_failures, dismissedLaunchFailureIds), true),
      details,
      onDemandOrder: state.onDemandOrder.filter(id => Boolean(details[id]?.row)),
      interned,
      cursor,
      // A snapshot frame lists every session; the REST snapshot lists none, so keep what is known.
      conversationVersions: versions ? { ...versions } : state.conversationVersions,
    }; });
    useUiStore.getState().pruneSkippedPriorityIds(Object.keys(get().sessionsById));
    pruneElicitationSubmissionsForSessions(get().sessionsById);
  },

  applyFrame: frame => {
    if (frame.kind === 'reset_required') {
      decisionCardBatch = null;
      // The snapshot that follows on the same stream replaces everything.
      set({ cursor: null, decisionCardsCursor: null });
      return false;
    }
    if (frame.kind === 'decision_cards_reset' || frame.kind === 'decision_cards_batch') {
      decisionCardBatch = { mode: frame.kind === 'decision_cards_reset' ? 'replace' : 'patch', entries: new Map() };
      return true;
    }
    if (frame.kind === 'decision_card') {
      if (decisionCardBatch !== null) {
        decisionCardBatch.entries.set(frame.card.decision_id, frame.card);
        return true;
      }
      set(state => ({ decisionCards: upsertSortedDecisionCard(state.decisionCards, frame.card) }));
      return true;
    }
    if (frame.kind === 'decision_cards_synced') {
      const batch = decisionCardBatch;
      decisionCardBatch = null;
      if (batch?.mode === 'replace') {
        set(state => ({ decisionCards: sortDecisionCards([...batch.entries.values()].filter((card): card is DecisionCard => card !== null)), decisionCardsCursor: state.cursor }));
      } else if (batch?.mode === 'patch') {
        set(state => {
          const byId = new Map(state.decisionCards.map(card => [card.decision_id, card]));
          for (const [id, card] of batch.entries) {
            if (card === null) byId.delete(id);
            else byId.set(id, card);
          }
          return { decisionCards: sortDecisionCards(byId.values()), decisionCardsCursor: state.cursor };
        });
      }
      return true;
    }
    if (frame.kind === 'decision_card_removed') {
      if (decisionCardBatch !== null) {
        if (decisionCardBatch.mode === 'replace') decisionCardBatch.entries.delete(frame.decision_id);
        else decisionCardBatch.entries.set(frame.decision_id, null);
        return true;
      }
      set(state => state.decisionCards.some(card => card.decision_id === frame.decision_id)
        ? { decisionCards: state.decisionCards.filter(card => card.decision_id !== frame.decision_id) }
        : state);
      return true;
    }
    if (frame.kind === 'snapshot') {
      get().applySnapshot({ ...frame.snapshot, cursor: frame.cursor }, frame.conversation_versions ?? {});
      set({ cursor: frame.cursor });
      return true;
    }
    if (frame.kind !== 'delta') throw new Error('Unknown runtime publication');
    const state = get();
    if (sameCursor(state.cursor, frame.cursor)) {
      // A transcript-only frame advances conversation versions without moving the runtime
      // cursor (from == cursor). Any other repeat of the current cursor is a duplicate.
      const versions = Object.entries(frame.conversation_versions ?? {});
      if (versions.length === 0 || !sameCursor(state.cursor, frame.from)) return false;
      set(current => {
        let conversationVersions = current.conversationVersions;
        let versionsCloned = false;
        for (const [id, version] of versions) {
          const previous = conversationVersions[id];
          if (current.sessionsById[id] && (previous?.latest_seq !== version.latest_seq || previous?.presentation_key !== version.presentation_key)) {
            if (!versionsCloned) {
              conversationVersions = { ...conversationVersions };
              versionsCloned = true;
            }
            conversationVersions[id] = version;
          }
        }
        return versionsCloned ? { conversationVersions } : current;
      });
      return true;
    }
    if (!sameCursor(state.cursor, frame.from)) throw new Error('Runtime cursor gap');
    if (
      !frame.cursor ||
      frame.cursor.incarnation !== frame.from.incarnation ||
      frame.cursor.sequence <= frame.from.sequence
    ) {
      throw new Error('Invalid runtime cursor');
    }
    const interned: InternedTable = Object.keys(frame.interned ?? {}).length ? { ...state.interned, ...frame.interned } : state.interned;
    // Resolve every row first: an unknown reference must leave state untouched.
    const changes = frame.sessions.map(([id, row]) => {
      if (row && row.id !== id) throw new Error('Invalid runtime session changes');
      return [id, row ? resolveSessionInterned(row, interned) : null] as const;
    });
    if (frame.metadata.decision_cards !== undefined) decisionCardBatch = null;
    set(current => {
      const sessionsChanged = changes.length > 0;
      const detailChangedIds = frame.detail_changed ?? [];
      const sessionsById = sessionsChanged ? { ...current.sessionsById } : current.sessionsById;
      let details = current.details;
      const editDetail = (id: string, edit: (detail: SessionDetail) => void) => {
        if (details === current.details) details = { ...details };
        const detail = { ...details[id], epoch: ++lastDetailEpoch };
        edit(detail);
        putDetail(details, id, detail, Boolean(sessionsById[id]));
      };
      let conversationVersions = current.conversationVersions;
      let versionsCloned = false;
      let onDemandOrder = current.onDemandOrder;
      let sessionRemovalEpoch = current.sessionRemovalEpoch;
      const membershipChanges: SessionRow[] = [];
      const cloneVersions = () => {
        if (!versionsCloned) {
          conversationVersions = { ...conversationVersions };
          versionsCloned = true;
        }
      };
      const removeVersion = (id: string) => {
        if (id in conversationVersions) {
          cloneVersions();
          delete conversationVersions[id];
        }
      };
      for (const [id, row] of changes) {
        const held = sessionsById[id];
        if (
          !held &&
          row &&
          (row.subagent_parent_id ||
            row.lifecycle === 'suspended' ||
            row.capabilities.resume === true ||
            row.state === 'lost' ||
            row.state === 'destroyed-with-data-loss')
        ) {
          membershipChanges.push(row);
        }
        if (held && !row) membershipChanges.push(held);
        if (!row) {
          if (held) sessionRemovalEpoch++;
          delete sessionsById[id];
          removeVersion(id);
        } else if (held && held.detail !== false && row.detail === false) {
          // Keep the mounted detail row; the summary's fields are newer, the rest refreshes.
          sessionsById[id] = overlaySummary(held, row);
        } else {
          sessionsById[id] = row;
        }
      }
      for (const [id, row] of changes) {
        const previous = current.sessionsById[id];
        editDetail(id, detail => {
          if (row) {
            delete detail.row;
            if (previous && previous.detail !== false && row.detail === false) detail.stale = true; else delete detail.stale;
          } else delete detail.stale;
        });
      }
      if (changes.length) onDemandOrder = onDemandOrder.filter(id => Boolean(details[id]?.row));
      for (const id of detailChangedIds) {
        if (!details[id]) continue;
        const held = sessionsById[id];
        editDetail(id, detail => {
          if ((held && held.detail !== false) || (!held && detail.row)) detail.stale = true;
        });
      }
      for (const [id, version] of Object.entries(frame.conversation_versions ?? {})) {
        if (sessionsById[id] && (conversationVersions[id]?.latest_seq !== version.latest_seq || conversationVersions[id]?.presentation_key !== version.presentation_key)) {
          cloneVersions();
          conversationVersions[id] = version;
        }
      }
      const { sessions: _s, cursor: _c, interned: _i, ...metadata } = frame.metadata as Record<string, unknown>;
      const needsDerived =
        changes.length > 0 ||
        frame.metadata.decision_cards !== undefined ||
        frame.metadata.activity_feed !== undefined ||
        frame.metadata.priority_decisions !== undefined ||
        frame.metadata.priority_activity !== undefined ||
        frame.metadata.launch_failures !== undefined;
      const meta = { ...(current.meta as SnapshotMetadata), ...(metadata as Partial<SnapshotMetadata>) };
      const nextFailures = frame.metadata.launch_failures ?? current.meta?.launch_failures;
      const dismissedLaunchFailureIds = frame.metadata.launch_failures !== undefined
        ? pruneDismissedFailures(current.dismissedLaunchFailureIds, nextFailures)
        : current.dismissedLaunchFailureIds;
      const pendingPriorityActions = reconcilePriorityActions(current.pendingPriorityActions, meta);
      return {
        sessionsById, details, onDemandOrder, sessionRemovalEpoch, dismissedLaunchFailureIds,
        pendingPriorityActions,
        ...catalogEpochs(current, membershipChanges, frame.suspended_sessions_changed === true, frame.children_changed_parents ?? []),
        ...(needsDerived
          ? derived({ ...current, meta, pendingPriorityActions }, sessionsById, changes.map(([id]) => id), visibleLaunchFailures(nextFailures, dismissedLaunchFailureIds))
          : {}),
        conversationVersions,
        interned,
        meta,
        decisionCards: frame.metadata.decision_cards !== undefined ? sortDecisionCards(frame.metadata.decision_cards) : current.decisionCards,
        decisionCardsCursor: frame.metadata.decision_cards !== undefined || (!frame.decision_cards_changed && sameCursor(current.decisionCardsCursor, frame.from))
          ? frame.cursor : current.decisionCardsCursor,
        cursor: frame.cursor,
      };
    });
    useUiStore.getState().pruneSkippedPriorityIds(Object.keys(get().sessionsById));
    pruneElicitationSubmissionsForSessions(get().sessionsById);
    return true;
  },

  ensureSessionDetail: async (id, options) => {
    const state = get();
    // A confirmed-missing session is asked about again only on request (Retry), never automatically.
    if (!options?.force && state.missingSessions[id]) return undefined;
    const current = state.sessionsById[id];
    if (!options?.force && current && current.detail !== false && !state.details[id]?.stale) return current;
    const active = state.details[id]?.request;
    if (active) { await active.promise; return selectSessionRow(get(), id); }
    const generation = bootGeneration;
    const epoch = state.details[id]?.epoch ?? ++lastDetailEpoch;
    let resolve!: () => void;
    let reject!: (error: unknown) => void;
    const fetching = new AbortController();
    const token = { promise: new Promise<void>((ok, fail) => { resolve = ok; reject = fail; }), abort: () => fetching.abort() };
    // This read replaces any queued retry: its own outcome decides whether to read again.
    set(state => {
      const details = { ...state.details };
      putDetail(details, id, { ...state.details[id], epoch, request: token, error: undefined, retry: undefined }, Boolean(state.sessionsById[id]));
      return { details };
    });
    const authoritative = () => generation === bootGeneration && get().details[id]?.request === token;
    void (async () => {
      try {
        const result = await getSessionRow(id, fetching.signal);
        if (!authoritative()) return;
        if (!result?.row || result.row.id !== id) throw new Error(t('The server returned an invalid session detail row'));
        const row = result.row;
        let changed = false;
        set(state => {
          if (!authoritative()) return state;
          const detail = { ...state.details[id] };
          changed = detail.epoch !== epoch;
          detail.error = undefined;
          const held = state.sessionsById[id];
          const details = { ...state.details };
          let onDemandOrder = state.onDemandOrder;
          if (!held) {
            detail.row = row;
            if (changed) detail.stale = true; else delete detail.stale;
            onDemandOrder = [...onDemandOrder.filter(key => key !== id), id];
            while (onDemandOrder.length > 64) {
              const index = onDemandOrder.findIndex(other => other !== id && !(details[other]?.pins));
              if (index < 0) break;
              const [evicted] = onDemandOrder.splice(index, 1);
              const old = { ...details[evicted] };
              delete old.row;
              putDetail(details, evicted, old, Boolean(state.sessionsById[evicted]));
            }
            details[id] = detail;
            return { details, onDemandOrder, ...withoutMissing(state, [id]) };
          }
          if (!changed || held.detail === false) {
            const rows = { ...state.sessionsById, [id]: changed ? overlaySummary(row, held as SessionSummary) : row };
            if (changed) detail.stale = true; else delete detail.stale;
            details[id] = detail;
            return { sessionsById: rows, details, ...withoutMissing(state, [id]), ...derived(state, rows, [id], visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds)) };
          }
          details[id] = detail;
          return { details, ...withoutMissing(state, [id]) };
        });
        if (!authoritative()) return;
        if (changed) scheduleDetailRetry(id); else cancelDetailRetry(id);
        pruneElicitationSubmissionsForSessions(get().sessionsById);
      } catch (error) {
        if (!authoritative()) return;
        // The caller always learns how its read failed. If the session changed meanwhile, the
        // failure may describe the older state: a 404 then marks nothing missing (only a 404 for
        // the current state may) and leaves any existing mark; any other failure is read again
        // after a backoff, unless the session is missing (see `scheduleDetailRetry`).
        const raced = get().details[id]?.epoch !== epoch;
        const notFound = error instanceof ApiError && error.status === 404;
        if (notFound && !raced) {
          set(state => ({
            ...dropSessionDetail(state, id),
            missingSessions: { ...state.missingSessions, [id]: true },
            missingEpoch: state.missingEpoch + (state.missingSessions[id] ? 0 : 1),
          }));
          throw error;
        }
        set(state => ({ details: { ...state.details, [id]: { ...state.details[id], error: describe(error) } } }));
        if (raced && !notFound) scheduleDetailRetry(id);
        throw error;
      } finally {
        if (authoritative()) set(state => {
          const details = { ...state.details };
          const detail = { ...details[id] };
          delete detail.request;
          putDetail(details, id, detail, Boolean(state.sessionsById[id]));
          return { details };
        });
      }
    })().then(resolve, reject);
    await token.promise;
    return selectSessionRow(get(), id);
  },

  dispatchAction: async (action, options) => {
    const result = await postAction(action, options);
    if ('session_id' in action && get().details[action.session_id]?.row) {
      void get().ensureSessionDetail(action.session_id, { force: true }).catch(error => console.warn('Could not refresh session detail', error));
    }
    return result;
  },

  dismissLaunchFailure: id =>
    set(state => {
      if (state.dismissedLaunchFailureIds[id]) return state;
      const dismissedLaunchFailureIds: Record<string, true> = {
        ...state.dismissedLaunchFailureIds,
        [id]: true,
      };
      return {
        dismissedLaunchFailureIds,
        ...derived(state, state.sessionsById, [], visibleLaunchFailures(state.meta?.launch_failures, dismissedLaunchFailureIds)),
      };
    }),

  noteDestroyRequested: id => {
    // An accepted destroy changes what the catalogs list; a 404 refreshes lists through
    // `missingEpoch` instead, so a repeated 404 for a session already missing refreshes nothing.
    set(state => {
      const row = selectSessionRow(state, id);
      return { ...dropSessionDetail(state, id), sessionRemovalEpoch: state.sessionRemovalEpoch + 1, ...catalogEpochs(state, row ? [row] : [], !row, []) };
    });
  },

  noteConversationVersion: (id, version) =>
    set(state => {
      const known = state.conversationVersions[id];
      // The event stream owns this fact; a fetch only seeds it when absent or
      // strictly ahead, so an in-flight response never replaces a newer key
      // announced at the same sequence.
      if (known && known.latest_seq >= version.latest_seq) return state;
      return { conversationVersions: { ...state.conversationVersions, [id]: version } };
    }),
}));

export function acknowledgeWorkOnOpen(item: PriorityItem): void {
  if (!item.actions.ack_work_on_open || !item.episode_id) return;
  void useSessionStore.getState().priorityAction(item, 'acknowledge_work').catch(error =>
    useUiStore.getState().pushToast('error', tf('Could not update notifications: %s', error instanceof Error ? error.message : String(error))),
  );
}

/** A summary row's fields laid over the detail row it must not unmount. */
function overlaySummary(held: SessionRow, summary: SessionSummary): SessionRow {
  const {
    detail: _detail,
    queued_prompt_count: _queued,
    pending_elicitation_count: _pending,
    pending_elicitation_ids: _ids,
    ...fields
  } = summary;
  // Both preferences are omitted when false, even after a true detail row.
  return { ...held, ...fields, notifications_ignored: summary.notifications_ignored === true,
    work_complete_ignored: summary.work_complete_ignored === true } as SessionRow;
}

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function startStream(): void {
  stopStream();
  stream = new ViewerEventStream({
    getCursor: () => useSessionStore.getState().cursor,
    getDecisionCardsCursor: () => useSessionStore.getState().decisionCardsCursor,
    onStatus: status => useSessionStore.setState({ streamStatus: status }),
    onFrame: frame => {
      useSessionStore.getState().applyFrame(frame);
    },
  });
  stream.start();
}

/** The connection the shell shows: an upgrade handoff outranks the stream's own status. */
export function selectConnection(state: Pick<SessionState, 'upgrading' | 'streamStatus'>): ConnectionState {
  return state.upgrading ? 'upgrading' : state.streamStatus;
}

export function selectSessionRow(state: Pick<SessionState, 'sessionsById' | 'details'>, id: string): SessionRow | undefined {
  return state.sessionsById[id] ?? state.details[id]?.row;
}
export const selectDetailLoading = (state: SessionState, id: string): boolean => Boolean(state.details[id]?.request);
// The latest lookup's own failure comes first (a Retry that hit a network error must say so);
// otherwise a confirmed-missing session reads as an error, except while a lookup is asking again.
export const selectDetailError = (state: SessionState, id: string): string | undefined =>
  state.details[id]?.error ?? (state.missingSessions[id] && !state.details[id]?.request ? t('This session no longer exists.') : undefined);
/**
 * The row to show for `id`: the store's, else one the caller got elsewhere (a catalog
 * page, the row a menu opened with), but never once the store knows the session is gone.
 */
export function selectSessionRowOr(state: SessionState, id: string, fallback: SessionRow | undefined): SessionRow | undefined {
  return selectSessionRow(state, id) ?? (state.missingSessions[id] ? undefined : fallback);
}
export const selectDetailStale = (state: SessionState, id: string): boolean => state.details[id]?.stale === true;
export const selectDetailEpoch = (state: SessionState, id: string): number => state.details[id]?.epoch ?? 0;

function derived(state: SessionState, rows: Record<string, SessionRow>, ids: string[], failures: SnapshotMetadata['launch_failures'] | undefined, reset = false) {
  const attentionRowIds = new Set(reset ? [] : state.attentionRowIds);
  const elicitationRowIds = new Set(reset ? [] : state.elicitationRowIds);
  for (const id of ids) {
    const row = rows[id];
    if (row && attentionSessions([row]).length) attentionRowIds.add(id); else attentionRowIds.delete(id);
    if (row && ((row.detail === false ? (row.pending_elicitation_count > 0 || (row.pending_elicitation_ids?.length ?? 0) > 0) : (row.pending_elicitations?.length ?? 0) > 0) || row.notification_card?.form?.source === 'elicitation')) elicitationRowIds.add(id); else elicitationRowIds.delete(id);
  }
  const hiddenDismissals = (state.meta?.priority_decisions?.items.length ?? 0) -
    visiblePriorityDecisionItems(state.meta?.priority_decisions, state.pendingPriorityActions).length;
  const decisionCount = Math.max(0, (state.meta?.priority_decisions?.count ?? 0) - hiddenDismissals);
  const attentionCount = decisionCount + (failures?.length ?? 0);
  const activityFailure = state.meta?.priority_activity?.items.some(item => item.kind === 'failure' && !item.historical) === true;
  const sessionFailure = Object.values(rows).some(row =>
    (row as SessionRow & { archived?: boolean }).archived !== true && !row.notifications_ignored &&
    (row.attention === 'failed' || row.attention === 'unreachable') && row.verdict.needs_person,
  );
  return { attentionRowIds, elicitationRowIds, attentionCount, hasStartupAttention: attentionCount > 0 || activityFailure || sessionFailure };
}

function pruneDismissedFailures(
  dismissed: Record<string, true>,
  failures: SnapshotMetadata['launch_failures'] | undefined,
): Record<string, true> {
  const keys = Object.keys(dismissed);
  if (keys.length === 0) return dismissed;
  const active = new Set((failures ?? []).map(failure => failure.id));
  if (keys.every(id => active.has(id))) return dismissed;
  const next: Record<string, true> = {};
  for (const id of keys) {
    if (active.has(id)) next[id] = true;
  }
  return next;
}

useSessionStore.subscribe((state, previous) => {
  if (state.sessionsById !== previous.sessionsById && state.attentionRowIds === previous.attentionRowIds) {
    useSessionStore.setState(derived(state, state.sessionsById, Object.keys(state.sessionsById), visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds), true));
    return;
  }
  if (
    state.meta?.priority_decisions !== previous.meta?.priority_decisions ||
    state.meta?.priority_activity !== previous.meta?.priority_activity ||
    state.pendingPriorityActions !== previous.pendingPriorityActions ||
    state.meta?.launch_failures !== previous.meta?.launch_failures ||
    state.dismissedLaunchFailureIds !== previous.dismissedLaunchFailureIds
  ) {
    const next = derived(state, state.sessionsById, [], visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds));
    if (next.attentionCount !== state.attentionCount || next.hasStartupAttention !== state.hasStartupAttention) {
      useSessionStore.setState({ attentionCount: next.attentionCount, hasStartupAttention: next.hasStartupAttention });
    }
  }
});

function catalogEpochs(state: SessionState, membershipChanges: SessionRow[], suspendedChanged: boolean, changedParents: readonly string[]) {
  const parents = new Set(changedParents);
  for (const row of membershipChanges) {
    if (row.subagent_parent_id) parents.add(row.subagent_parent_id);
    else suspendedChanged = true;
  }
  let childCatalogEpochs = state.childCatalogEpochs;
  if (parents.size) {
    childCatalogEpochs = { ...childCatalogEpochs };
    for (const id of parents) childCatalogEpochs[id] = (childCatalogEpochs[id] ?? 0) + 1;
  }
  return {
    suspendedCatalogEpoch: state.suspendedCatalogEpoch + (suspendedChanged ? 1 : 0),
    childCatalogEpoch: state.childCatalogEpoch + (parents.size ? 1 : 0),
    childCatalogEpochs,
  };
}

/** `ids` no longer missing, moving `missingEpoch` when that changes anything so lists refresh. */
function withoutMissing(state: SessionState, ids: string[]): Pick<SessionState, 'missingSessions' | 'missingEpoch'> {
  const missingSessions = clearMissing(state.missingSessions, ids);
  return { missingSessions, missingEpoch: state.missingEpoch + (missingSessions === state.missingSessions ? 0 : 1) };
}

function clearMissing(missing: Record<string, true>, ids: string[]): Record<string, true> {
  if (!ids.some(id => missing[id])) return missing;
  const next = { ...missing };
  for (const id of ids) delete next[id];
  return next;
}

/**
 * Drop the session's cached row and revoke its request; lists are not this helper's business.
 * A live row the stream still holds keeps its stale flag: failing to read newer detail does not
 * make the detail it has current.
 */
function dropSessionDetail(state: SessionState, id: string) {
  const details = { ...state.details };
  const live = Boolean(state.sessionsById[id]);
  const stale = live && details[id]?.stale ? { stale: true } : {};
  putDetail(details, id, { epoch: ++lastDetailEpoch, pins: details[id]?.pins, ...stale }, live);
  return { details, onDemandOrder: state.onDemandOrder.filter(key => key !== id) };
}
