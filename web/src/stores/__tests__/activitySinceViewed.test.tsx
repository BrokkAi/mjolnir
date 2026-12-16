import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { metadata, liveRow, cursor, mockFetch, jsonResponse, flush } from '../../test-utils';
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

it('never creates a cardless item when a decision closes', () => {
  const row = liveRow('s', { attention: 'needs_input', notification_card: null });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: row }, decisionCards: [decision('d')] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual(['decision:d']);
  expect(result.current.count).toBe(1);
  act(() => useSessionStore.setState({ decisionCards: [] }));
  expect(result.current.entries?.map(entry => entry.id)).toEqual([]);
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

it('acknowledges the rendered daemon deck only after cards sync and the covering dialog closes', async () => {
  const { calls } = mockFetch({ '/api/v1/activity/read': () => jsonResponse({ read_through_seq: 12, high_water_seq: 12 }) });
  const feed = { incarnation: 'daemon-1', revision: 5, read_through_seq: 0, high_water_seq: 12, entries: [{
    kind: 'completion' as const, seq: 12, session_id: 's', created_at_ms: 100,
    completion: { completed_ordinal: 7, kind: 'important' as const, message: { found: 'answer' } },
  }] };
  const current = cursor(3);
  useSessionStore.setState({ auth: 'signed_in', cursor: current, snapshotIncarnation: current.incarnation,
    meta: metadata({ activity_feed: feed }), sessionsById: { s: liveRow('s', { notification_card: null }) } });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  const dialog = document.createElement('div');
  dialog.setAttribute('role', 'dialog');
  try {
    act(() => setActivityViewing(true, feed));
    expect(result.current).toBe(1);
    document.body.appendChild(dialog);
    act(() => {
      useSessionStore.setState({ decisionCardsCursor: current });
      setActivityViewing(true, feed, current);
    });
    expect(calls).toHaveLength(0);
    await act(async () => { dialog.remove(); await flush(); });
    expect(calls).toHaveLength(1);
    expect(JSON.parse(String(calls[0].init?.body))).toEqual({ through_seq: 12, incarnation: 'daemon-1' });
    expect(result.current).toBe(0);
    act(() => setActivityViewing(false));
    act(() => useSessionStore.setState({ meta: metadata({ activity_feed: { ...feed, read_through_seq: 12 } }) }));
    expect(getPriorityActivityEntries()[0]).toMatchObject({ completion: { message: { found: 'answer' } } });
  } finally {
    dialog.remove();
    act(() => { setActivityViewing(false); stop(); });
  }
});

it('keeps both requests in FIFO order around a different session’s update', () => {
  const feed = { incarnation: 'stream', revision: 1, read_through_seq: 0, high_water_seq: 3, entries: [
    { kind: 'form' as const, seq: 1, session_id: 's', holder: 's', created_at_ms: 10, request_id: 'a', form_message: 'First' },
    { kind: 'completion' as const, seq: 2, session_id: 'other', created_at_ms: 20,
      completion: { completed_ordinal: 5, kind: 'important' as const, message: 'none' as const } },
    { kind: 'form' as const, seq: 3, session_id: 's', holder: 's', created_at_ms: 30, request_id: 'b', form_message: 'Second' },
  ] };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ activity_feed: feed }),
    sessionsById: { s: liveRow('s', { notification_card: null }), other: liveRow('other') } });
  const stop = installActivitySinceViewed();
  try {
    const entries = getPriorityActivityEntries();
    expect(entries.map(entry => entry.sessionId)).toEqual(['s', 'other', 's']);
    expect(entries.map(entry => entry.kind === 'notification' && entry.item.row.notification_card?.form?.message))
      .toEqual(['First', undefined, 'Second']);
  } finally {
    stop();
  }
});

it('interleaves browser launch failures without reordering the shared FIFO by timestamp', () => {
  const launches = ['3', '1', '2', '0', 'unpublished'].map(id => ({ id, workspace_id: 'w' }));
  const feed = { incarnation: 'stream', revision: 1, read_through_seq: 5, high_water_seq: 6,
    entries: ['0', null, '1', '2', null, '3'].map((id, i) => id === null ? {
      kind: 'completion' as const, seq: i + 1, session_id: 's', created_at_ms: 10 - i,
      completion: { completed_ordinal: i + 1, kind: 'important' as const, message: 'none' as const },
    } : { kind: 'launch' as const, launch_id: id, seq: i + 1, session_id: '', created_at_ms: 0 }) };
  const { calls } = mockFetch({});
  const current = cursor(3);
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ activity_feed: feed, launch_failures: launches }),
    sessionsById: { s: liveRow('s') }, decisionCards: [], cursor: current, decisionCardsCursor: current });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  try {
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual([
      'launch-failure:0', 'completion:s:2', 'launch-failure:1', 'launch-failure:2', 'completion:s:5', 'launch-failure:3',
    ]);
    // The terminal read through 5 but does not display browser alerts.
    expect(result.current).toBe(4);
    act(() => setActivityViewing(true, feed, current));
    expect(result.current).toBe(0);
    expect(calls).toHaveLength(0);
  } finally {
    act(() => { setActivityViewing(false); stop(); });
  }
});

it('renders a decision event even after its live card is gone', () => {
  const feed = { incarnation: 'events', revision: 1, read_through_seq: 0, high_water_seq: 1, entries: [
    { kind: 'decision' as const, seq: 1, session_id: 's', created_at_ms: 10, decision_id: 'open', headline: 'Which region?' },
  ] };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ activity_feed: feed }),
    sessionsById: { s: liveRow('s', { attention: 'failed' }) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  try {
    expect(getPriorityActivityEntries()).toMatchObject([{ kind: 'history', headline: 'Which region?' }]);
  } finally {
    stop();
  }
});

it('keeps prior requests, work and failures as text beside a new live request', () => {
  const prior = { session_id: 's', created_at_ms: 10, historical: true };
  const form = { ...prior, kind: 'form' as const, holder: 's', request_id: 'slot', form_message: 'First' };
  const feed = { incarnation: 'history', revision: 1, read_through_seq: 0, high_water_seq: 4, entries: [
    { ...form, seq: 1 },
    { ...prior, seq: 2, kind: 'work_complete' as const, episode_id: 'done' },
    { ...prior, seq: 3, kind: 'failure' as const, headline: 'Worker stopped' },
    { ...form, seq: 4, historical: false, form_message: 'Second' },
  ] };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ activity_feed: feed }),
    sessionsById: { s: liveRow('s') }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  try {
    expect(getPriorityActivityEntries()).toMatchObject([
      { kind: 'history', headline: 'First' },
      { kind: 'history', label: 'Work complete' },
      { kind: 'history', headline: 'Worker stopped' },
      { kind: 'notification', part: 'form' },
    ]);
  } finally {
    stop();
  }
});

it('retains dismissed and displaced launch errors and muted review answers in FIFO order', () => {
  const feed = { incarnation: 'session', revision: 1, read_through_seq: 0, high_water_seq: 4, entries: [
    { kind: 'launch' as const, launch_id: 'missing', launch_workspace_id: 'project', headline: 'Disk full', session_id: '', seq: 1, created_at_ms: 1 },
    { kind: 'launch' as const, launch_id: 'dismissed', headline: 'No space', session_id: '', seq: 2, created_at_ms: 2 },
    { kind: 'decision' as const, session_id: 's', review_checkin: true, decision_id: 'gate', seq: 3, created_at_ms: 3, headline: 'Continue?' },
    { kind: 'response' as const, session_id: 's', review_checkin: true, decision_id: 'gate', seq: 4, created_at_ms: 4, response: { choice: 'Yes' } },
  ] };
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ activity_feed: feed,
    launch_failures: [{ id: 'dismissed', workspace_id: 'project', error: 'No space' }] }),
    sessionsById: { s: liveRow('s', { notifications_ignored: true }) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  try {
    act(() => useSessionStore.getState().dismissLaunchFailure('dismissed'));
    expect(getPriorityActivityEntries()).toMatchObject([
      { kind: 'launch', historical: true, failure: { error: 'Disk full', workspace_id: 'project' } },
      { kind: 'launch', historical: true, failure: { error: 'No space' } },
      { kind: 'history', headline: 'Continue?' },
      { kind: 'history', response: { choice: 'Yes' } },
    ]);
  } finally {
    stop();
  }
});
