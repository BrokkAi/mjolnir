import { act, fireEvent, render, renderHook, screen } from '@testing-library/react';
import { afterEach, expect, it } from 'vitest';
import { liveRow, metadata } from '../../../test-utils';
import { installActivitySinceViewed, setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../../../stores/activitySinceViewed';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import NotificationsView from '../NotificationsView';

afterEach(() => useSessionStore.getState().handleSignedOut());

it('counts a recurring failure once per occurrence, without counting republication', () => {
  const recorded = (generation: number) => liveRow('s', {
    attention: 'failed',
    notification_dismissal: { failure: { generation, state: 'error' } },
  });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: recorded(1) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: recorded(1) } }));
  expect(result.current).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: recorded(2) } }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'unreachable', notification_dismissal: null }) } }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'unreachable', notification_dismissal: null, last_activity_at_ms: 123 }) } }));
  expect(result.current).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'failed', notification_dismissal: null }) } }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'idle' }) } }));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'unreachable', notification_dismissal: null }) } }));
  expect(result.current).toBe(1);
  act(() => { setActivityViewing(false); stop(); });
});


it('does not restore evicted equal-time events after a newer one disappears', () => {
  const failures = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const card = { decision_id: 'd', session_id: 's', status: 'open' as const,
    created_at_ms: 2, updated_at_ms: 2, headline: 'Still available', options: [] };
  useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'activity' });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: failures }),
    sessionsById: { s: liveRow('s') }, decisionCards: [card] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(0, -1) } })));
  expect(result.current.entries).toHaveLength(999);
  expect(result.current.count).toBe(0);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  const late = { id: 'late', workspace_id: 'w', created_at_ms: 1 };
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: [...failures.slice(0, -1), late] } })));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:late')).toBe(true);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  expect(result.current.count).toBe(1);
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(1, -1) } })));
  expect(result.current.entries).toHaveLength(999);
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(0, -1) } })));
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(true);
  expect(result.current.count).toBe(1);
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(1, -1) } })));
  const view = render(<NotificationsView />);
  expect(screen.getAllByRole('listitem')).toHaveLength(999);
  fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
  expect(screen.getByText('Still available')).toBeInTheDocument();
  view.unmount();
  act(() => useSessionStore.getState().handleSignedOut());
  act(() => useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: failures.slice(0, -1) }),
    sessionsById: { s: liveRow('s') }, decisionCards: [card] }));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(true);
  act(() => { setActivityViewing(false); stop(); });
});

it('does not move a discarded failure when the same occurrence is republished', () => {
  const failures = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const row = (lastActivity: number) => liveRow('s', {
    attention: 'failed', last_activity_at_ms: lastActivity,
    notification_dismissal: { failure: { generation: 1, state: 'error' } },
  });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: failures }),
    sessionsById: { s: row(1) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useTrackedActivity());
  expect(result.current?.some(entry => entry.id === 'failure:s:1:failed:observed:0')).toBe(false);
  act(() => useSessionStore.setState({ sessionsById: { s: row(3) } }));
  expect(result.current?.some(entry => entry.id === 'failure:s:1:failed:observed:0')).toBe(false);
  act(() => { setActivityViewing(false); stop(); });
});
