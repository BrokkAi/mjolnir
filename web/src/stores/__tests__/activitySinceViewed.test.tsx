import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { metadata, liveRow } from '../../test-utils';
import type { DecisionCard, ViewerLaunchFailure } from '../../api/types';
import { installActivitySinceViewed, setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../activitySinceViewed';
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
  expect(result.current.entries?.[0].id).toBe(id);
  expect(result.current.count).toBe(0);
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
