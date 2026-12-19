import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { jsonResponse, liveRow, metadata, mockFetch, priorityActivity, priorityItem } from '../../test-utils';
import { getPriorityActivityEntries, installActivitySinceViewed, setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../activitySinceViewed';
import { useSessionStore } from '../useSessionStore';

function install(items = [priorityItem({ seq: 40, unread_seq: 42 }), priorityItem({ id: 'other', session_id: 's2', seq: 41, unread_seq: 41 })]) {
  const activity = priorityActivity(items, { incarnation: 'daemon-1', high_water_seq: 42, unread_count: 2 });
  const sessionsById = Object.fromEntries(items.filter(item => item.kind !== 'launch').map(item => [item.session_id, liveRow(item.session_id)]));
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ priority_activity: activity }), sessionsById });
  return { activity, stop: installActivitySinceViewed() };
}

afterEach(() => {
  act(() => setActivityViewing(false));
  useSessionStore.getState().handleSignedOut();
  vi.unstubAllGlobals();
});

it('acknowledges the greatest rendered non-launch unread sequence without waiting for decision cards', async () => {
  const { calls } = mockFetch({ '/api/v1/activity/read': () => jsonResponse({ read_through_seq: 42, high_water_seq: 42 }) });
  const { activity, stop } = install();
  const { result } = renderHook(() => useActivitySinceViewed());
  expect(result.current).toBe(2);
  act(() => setActivityViewing(true, activity));
  expect(result.current).toBe(0);
  await vi.waitFor(() => expect(calls.filter(call => call.url === '/api/v1/activity/read')).toHaveLength(1));
  expect(JSON.parse(String(calls[0].init?.body))).toEqual({ through_seq: 42, incarnation: 'daemon-1' });
  stop();
});

it('does not acknowledge while hidden or covered by a dialog', () => {
  const fetch = mockFetch({});
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
  const { activity, stop } = install();
  const { result } = renderHook(() => useActivitySinceViewed());
  act(() => setActivityViewing(true, activity));
  expect(result.current).toBe(2);
  visibility.mockReturnValue('visible');
  const dialog = document.createElement('dialog');
  dialog.open = true;
  document.body.append(dialog);
  act(() => document.dispatchEvent(new Event('visibilitychange')));
  expect(result.current).toBe(2);
  dialog.remove();
  stop();
  expect(fetch.calls.filter(call => call.url === '/api/v1/activity/read')).toHaveLength(0);
  visibility.mockRestore();
});

it('tracks launch unread locally and resets on incarnation change', () => {
  const launch = priorityItem({ id: 'launch:one', kind: 'launch', launch: { launch_id: 'one' }, actions: {} });
  const { activity, stop } = install([launch]);
  const { result } = renderHook(() => useActivitySinceViewed());
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true, activity));
  expect(result.current).toBe(0);
  act(() => setActivityViewing(false));
  const restarted = priorityActivity([launch], { incarnation: 'daemon-2', unread_count: 0 });
  act(() => useSessionStore.setState({ meta: metadata({ priority_activity: restarted }) }));
  expect(result.current).toBe(1);
  stop();
});

it('acknowledges and counts only non-launch items whose sessions render', async () => {
  const rendered = priorityItem({ id: 'rendered', session_id: 's1', unread_seq: 42 });
  const missing = priorityItem({ id: 'missing', session_id: 'missing', unread_seq: 99 });
  const activity = priorityActivity([rendered, missing], { incarnation: 'daemon-1', high_water_seq: 99, unread_count: 2 });
  const { calls } = mockFetch({ '/api/v1/activity/read': () => jsonResponse({ read_through_seq: 42, high_water_seq: 99 }) });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ priority_activity: activity }), sessionsById: { s1: liveRow('s1') } });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true, activity));
  expect(result.current).toBe(0);
  await vi.waitFor(() => expect(calls).toHaveLength(1));
  expect(JSON.parse(String(calls[0].init?.body))).toEqual({ through_seq: 42, incarnation: 'daemon-1' });
  stop();
});

it('exposes exactly the daemon items to Activity', () => {
  const items = [priorityItem({ id: 'one' }), priorityItem({ id: 'two', session_id: 's2' })];
  const { stop } = install(items);
  const { result } = renderHook(() => useTrackedActivity());
  expect(result.current).toEqual(items);
  expect(getPriorityActivityEntries()).toEqual(items);
  stop();
});
