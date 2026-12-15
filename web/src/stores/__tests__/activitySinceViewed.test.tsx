import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { metadata, liveRow } from '../../test-utils';
import type { DecisionCard, ViewerLaunchFailure } from '../../api/types';
import { installActivitySinceViewed, setActivityViewing, useActivitySinceViewed } from '../activitySinceViewed';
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
