import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { metadata, liveRow } from '../../test-utils';
import type { DecisionCard, ViewerLaunchFailure } from '../../api/types';
import { getPriorityActivityEntries, installActivitySinceViewed, setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../activitySinceViewed';
import { useSessionStore } from '../useSessionStore';
import { useUiStore } from '../useUiStore';

const decision = (id: string): DecisionCard => ({
  decision_id: id, session_id: 's', status: 'open', created_at_ms: 1,
  updated_at_ms: 1, headline: id, options: [],
});

afterEach(() => useSessionStore.getState().handleSignedOut());

it('counts distinct retained events until Activity is viewed, including arrivals on Decisions', () => {
  useUiStore.setState({ route: { name: 'workspace' }, implicitRoute: false, priorityTab: 'activity' });
  useSessionStore.setState({ auth: 'signed_in', snapshotIncarnation: 'one', meta: metadata(), sessionsById: { s: liveRow('s') }, decisionCards: [decision('a')] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  expect(result.current).toBe(0);
  act(() => useSessionStore.setState({ decisionCards: [decision('a'), decision('b')] }));
  expect(result.current).toBe(0);
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ decisionCards: [decision('a'), decision('b'), decision('c')] }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  expect(result.current).toBe(0);
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ decisionCards: [] }));
  act(() => useSessionStore.setState({ decisionCards: [decision('a'), decision('b'), decision('c')] }));
  expect(result.current).toBe(0);
  act(() => useSessionStore.setState({ snapshotIncarnation: 'restarted' }));
  expect(result.current).toBe(0);
  act(() => useSessionStore.getState().handleSignedOut());
  act(() => useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: liveRow('s') }, decisionCards: [decision('a')] }));
  expect(result.current).toBe(1);
  act(() => { setActivityViewing(false); stop(); });
});

it('counts only the last thousand retained event identities', () => {
  const failures: ViewerLaunchFailure[] = Array.from({ length: 1001 }, (_, i) => ({ id: String(i).padStart(4, '0'), workspace_id: 'w' }));
  useUiStore.setState({ route: { name: 'workspace' }, implicitRoute: false, priorityTab: 'activity' });
  useSessionStore.setState({ auth: 'signed_in', snapshotIncarnation: 'one', meta: metadata({ launch_failures: failures }), sessionsById: {}, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  expect(result.current).toBe(1000);
  act(() => setActivityViewing(true));
  expect(result.current).toBe(0);
  act(() => { setActivityViewing(false); stop(); });
});


it('does not mark arrivals viewed while the document is hidden', () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: liveRow('s') }, decisionCards: [decision('a')] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  act(() => setActivityViewing(true));
  expect(result.current).toBe(1);
  visibility.mockReturnValue('visible');
  act(() => document.dispatchEvent(new Event('visibilitychange')));
  expect(result.current).toBe(0);
  act(() => { setActivityViewing(false); stop(); });
  visibility.mockRestore();
});

it('appends late observations and failures at capacity, refreshing existing entries in place', () => {
  const launches = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: index + 100,
  }));
  const card = { badge: 'important' as const, holder: null, dismissal: null, form: null, since_ms: 1,
    entries: [{ completed_ordinal: 1, completed_at_ms: 1, kind: 'important' as const, message: 'none' as const }] };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches, server_time_ms: 50_000 }),
    sessionsById: { s: liveRow('s', { attention: 'idle' }) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  const failed = liveRow('s', { attention: 'failed', last_activity_at_ms: 1, notification_card: card,
    notification_dismissal: { failure: { generation: 1, state: 'error' } } });
  act(() => useSessionStore.setState({ sessionsById: { s: failed } }));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.slice(-2).map(entry => entry.id))
    .toEqual(['completion:s:1', 'failure:s:1:failed:observed:1']);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0001')).toBe(false);
  expect(result.current.count).toBe(2);
  const failure = result.current.entries?.at(-1);
  expect(failure?.kind === 'notification' && failure.item.timestamp).toBe(0);
  const changed = { ...failed, activity: 'new text', notification_card: { ...card, entries: [{ ...card.entries[0], completed_at_ms: 999_999, kind: 'needs_input' as const }] } };
  act(() => useSessionStore.setState({ sessionsById: { s: changed } }));
  expect(result.current.entries?.slice(-2).map(entry => entry.id))
    .toEqual(['completion:s:1', 'failure:s:1:failed:observed:1']);
  const completion = result.current.entries?.at(-2);
  expect(completion?.kind === 'notification' && completion.completion?.kind).toBe('needs_input');
  expect(result.current.count).toBe(2);
  act(() => { setActivityViewing(false); stop(); });
});

it('keeps a failure occurrence identity across mute and unmute', () => {
  const row = liveRow('s', { attention: 'unreachable', notification_dismissal: null });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: row }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  const id = result.current.entries?.[0].id;
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: { ...row, notifications_ignored: true } } }));
  expect(result.current.entries).toHaveLength(0);
  act(() => useSessionStore.setState({ sessionsById: { s: row } }));
  expect(result.current.entries).toHaveLength(0);
  expect(result.current.count).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: { ...row, attention: 'failed' } } }));
  expect(result.current.entries?.[0].id).not.toBe(id);
  expect(result.current.count).toBe(1);
  act(() => { setActivityViewing(false); stop(); });
});

it('orders simultaneous arrivals deterministically with failures last', () => {
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ server_time_ms: 1 }),
    sessionsById: { s: liveRow('s'), f: liveRow('f') }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useTrackedActivity());
  act(() => useSessionStore.setState({
    sessionsById: { s: liveRow('s'), f: liveRow('f', { attention: 'failed', last_activity_at_ms: 1 }) },
    decisionCards: [decision('a'), decision('b')],
  }));
  expect(result.current?.map(entry => entry.id))
    .toEqual(['decision:b', 'decision:a', 'failure:f:observed:1']);
  act(() => stop());
});

it('suppresses muted history on unmute, including delayed decisions, but shows later events and check-ins', () => {
  const makeEntries = (last: number) => Array.from({ length: last }, (_, index) => ({
    completed_ordinal: index + 1, completed_at_ms: index + 1,
    kind: 'important' as const, message: 'none' as const,
  }));
  const card = (last: number) => ({ badge: 'needs_input' as const, holder: null, dismissal: { read_through: 1002 }, since_ms: 1,
    entries: makeEntries(last), form: { request_id: 'form', raised_at_ms: 1, message: 'Old form' } });
  const active = liveRow('s', { attention: 'failed', notification_card: card(1001),
    notification_dismissal: { failure: { generation: 1, state: 'error' } } });
  const ordinary = { ...decision('old'), created_at_ms: 2002, hidden_in_priority: false };
  const checkin = { ...decision('gate'), created_at_ms: 2000, kind: 'review_checkin' as const };
  const other = { ...decision('other'), created_at_ms: 2001, session_id: 'other' };
  const launch = { id: 'launch', workspace_id: 'w', session_id: 's', created_at_ms: 1 };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: [launch] }),
    sessionsById: { s: active, other: liveRow('other') }, decisionCards: [ordinary, checkin, other] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'completion:s:1')).toBe(false);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  const hidden = { ...ordinary, hidden_in_priority: true };
  // The daemon removes the notification card, but keeps a hidden Decision Card.
  act(() => useSessionStore.setState({ sessionsById: { s: { ...active, notifications_ignored: true, notification_card: null }, other: liveRow('other') },
    decisionCards: [hidden, checkin, other] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:gate', 'decision:other']);
  // Completion 1002 and another hidden decision were raised while muted.
  const hiddenNew = { ...decision('while-muted'), hidden_in_priority: true };
  act(() => useSessionStore.setState({ decisionCards: [hidden, hiddenNew, checkin, other] }));
  act(() => useSessionStore.setState({ sessionsById: { s: { ...active, notification_card: card(1002) }, other: liveRow('other') } }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:gate', 'decision:other']);
  expect(result.current.count).toBe(0);
  // An accepted card may temporarily hide the same IDs; clearing it must not
  // resurrect the history suppressed at unmute.
  act(() => useSessionStore.setState({ acceptedDismissals: { s: { card: true, target: JSON.stringify({ read_through: 1002 }) } } }));
  act(() => useSessionStore.setState({ acceptedDismissals: {} }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:gate', 'decision:other']);
  // Decision visibility changes arrive after the unmute row.
  act(() => useSessionStore.setState({ decisionCards: [ordinary, { ...hiddenNew, hidden_in_priority: false }, checkin, other] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:gate', 'decision:other']);
  expect(result.current.count).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: { ...active, notification_card: card(1003) }, other: liveRow('other') },
    decisionCards: [ordinary, { ...hiddenNew, hidden_in_priority: false }, checkin, other, decision('new')] }));
  expect(result.current.entries?.slice(-2).map(entry => entry.id)).toEqual(['decision:new', 'completion:s:1003']);
  expect(result.current.count).toBe(2);
  expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(result.current.entries?.map(entry => entry.id));
  act(() => { setActivityViewing(false); stop(); });
});

it('frees an accepted work-complete event before retaining a new arrival', () => {
  const launches = Array.from({ length: 999 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: index + 2,
  }));
  const row = liveRow('s', { attention: 'idle' });
  row.verdict = { ...row.verdict, working: false, idle: true, subtree_idle: true,
    work_complete: { episode_id: 'ep', idle_since_ms: 1, completed_ordinal: 1, completed_at_ms: 1 } };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches }), sessionsById: { s: row }, decisionCards: [], acceptedWorkCompleteDismissals: {} });
  const stop = installActivitySinceViewed();
  expect(getPriorityActivityEntries()).toHaveLength(1000);
  act(() => useSessionStore.setState({ acceptedWorkCompleteDismissals: { s: 'ep' } }));
  expect(getPriorityActivityEntries()).toHaveLength(999);
  act(() => useSessionStore.setState({ meta: metadata({ launch_failures: [...launches, { id: 'new', workspace_id: 'w', created_at_ms: 2000 }] }) }));
  expect(getPriorityActivityEntries()).toHaveLength(1000);
  expect(getPriorityActivityEntries().some(entry => entry.id === 'launch-failure:0000')).toBe(true);
  act(() => stop());
});

it('tracks a cardless input episode only when an open decision does not explain it', () => {
  const row = liveRow('s', { attention: 'needs_input', notification_card: null });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: row }, decisionCards: [decision('d')] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:d']);
  expect(result.current.count).toBe(1);
  act(() => useSessionStore.setState({ decisionCards: [] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['notification:s:observed:1']);
  act(() => useSessionStore.setState({ decisionCards: [decision('d')] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:d']);
  act(() => stop());
});

it('keeps evicted work-complete episodes discarded while hidden by a decision card', () => {
  const launches = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: index + 10,
  }));
  const row = liveRow('s', { attention: 'idle' });
  row.verdict = { ...row.verdict, working: false, idle: true, subtree_idle: true,
    work_complete: { episode_id: 'ep1', idle_since_ms: 1, completed_ordinal: 1, completed_at_ms: 1 } };
  useSessionStore.setState({
    auth: 'signed_in', meta: metadata({ launch_failures: launches }),
    sessionsById: { s: row }, decisionCards: [],
  });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  // ep1 is oldest (timestamp 1) and evicted immediately by the 1,000 newer launch failures.
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'work_complete:s:ep1')).toBe(false);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  // An open Decision Card hides ep1, then clears; ep1 must stay discarded.
  act(() => useSessionStore.setState({ decisionCards: [{ ...decision('d'), created_at_ms: 2000 }] }));
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ decisionCards: [] }));
  expect(result.current.entries?.some(entry => entry.id === 'work_complete:s:ep1')).toBe(false);
  expect(result.current.count).toBe(0);
  // A genuinely new episode after resuming still arrives as unread.
  const nextRow = liveRow('s', { attention: 'idle' });
  nextRow.verdict = { ...nextRow.verdict, working: false, idle: true, subtree_idle: true,
    work_complete: { episode_id: 'ep2', idle_since_ms: 3000, completed_ordinal: 2, completed_at_ms: 3000 } };
  act(() => useSessionStore.setState({ sessionsById: { s: nextRow } }));
  expect(result.current.entries?.at(-1)?.id).toBe('work_complete:s:ep2');
  expect(result.current.count).toBe(1);
  act(() => { setActivityViewing(false); stop(); });
});

it('suppresses a muted work-complete episode hidden by a decision card across unmute', () => {
  const row = liveRow('s', { attention: 'idle', notifications_ignored: true });
  row.verdict = { ...row.verdict, working: false, idle: true, subtree_idle: true,
    work_complete: { episode_id: 'ep1', idle_since_ms: 10, completed_ordinal: 1, completed_at_ms: 10 } };
  const checkin = { ...decision('gate'), created_at_ms: 20, kind: 'review_checkin' as const };
  useSessionStore.setState({
    auth: 'signed_in', meta: metadata(),
    sessionsById: { s: row }, decisionCards: [checkin],
  });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:gate']);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  // Unmute while the review check-in still hides ep1, then answer the check-in.
  act(() => useSessionStore.setState({ sessionsById: { s: { ...row, notifications_ignored: false } } }));
  act(() => useSessionStore.setState({ decisionCards: [] }));
  expect(result.current.entries).toEqual([]);
  expect(result.current.count).toBe(0);
  act(() => { setActivityViewing(false); stop(); });
});

it('preserves a seen cardless question identity while a decision card temporarily hides it', () => {
  const row = liveRow('s', { attention: 'needs_input', notification_card: null });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: row }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  const initialId = result.current.entries?.[0]?.id;
  expect(initialId).toBe('notification:s');
  expect(result.current.count).toBe(1);
  // Mark the cardless question seen.
  act(() => setActivityViewing(true));
  expect(result.current.count).toBe(0);
  act(() => setActivityViewing(false));
  // An open Decision Card temporarily hides the fallback question; view Activity while it is open.
  act(() => useSessionStore.setState({ decisionCards: [decision('d')] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:d']);
  act(() => setActivityViewing(true));
  expect(result.current.count).toBe(0);
  act(() => setActivityViewing(false));
  // When the Decision Card clears and the same cardless question remains, keep the same seen identity.
  act(() => useSessionStore.setState({ decisionCards: [] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual([initialId]);
  expect(result.current.count).toBe(0);
  act(() => { setActivityViewing(false); stop(); });
});
