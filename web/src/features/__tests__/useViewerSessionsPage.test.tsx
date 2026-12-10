import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useSessionStore } from '../../stores/useSessionStore';
import { jsonResponse, liveRow, mockFetch } from '../../test-utils';
import { useViewerSessionsPage } from '../useViewerSessionsPage';

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  vi.unstubAllGlobals();
});

it('ignores superseded results and clears state when disabled', async () => {
  const pending: Array<(response: Response) => void> = [];
  mockFetch({ '/api/v1/viewer/sessions': () => new Promise<Response>(resolve => pending.push(resolve)) });
  const { result, rerender } = renderHook(({ workspace }: { workspace: string | null }) =>
    useViewerSessionsPage(workspace ? { scope: 'suspended', workspace_id: workspace } : null),
  { initialProps: { workspace: 'a' as string | null } });
  await waitFor(() => expect(pending).toHaveLength(1));
  act(() => result.current.refresh());
  await waitFor(() => expect(pending).toHaveLength(2));
  await act(async () => pending[1](jsonResponse({ sessions: [liveRow('fresh')], total: 1, has_more: false })));
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['fresh']));
  await act(async () => pending[0](jsonResponse({ sessions: [liveRow('stale')], total: 1, has_more: false })));
  expect(result.current.rows.map(row => row.id)).toEqual(['fresh']);
  rerender({ workspace: null });
  await waitFor(() => expect(result.current.rows).toEqual([]));
  expect(result.current).toMatchObject({ total: 0, loading: false, error: '', hasMore: false });
});

it('retries a failed second page and deduplicates rows by id', async () => {
  let pageTwoAttempts = 0;
  mockFetch({ '/api/v1/viewer/sessions': url => {
    if (!new URL(url, 'http://localhost').searchParams.get('cursor')) return jsonResponse({ sessions: [liveRow('a')], total: 2, has_more: true, next_cursor: 'next' });
    if (++pageTwoAttempts === 1) return jsonResponse({ error: 'failed' }, { status: 500 });
    return jsonResponse({ sessions: [liveRow('a'), liveRow('b')], total: 2, has_more: false });
  } });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.hasMore).toBe(true));
  act(() => result.current.loadMore());
  await waitFor(() => expect(result.current.error).toBe('failed'));
  expect(result.current.rows.map(row => row.id)).toEqual(['a']);
  act(() => result.current.retry());
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['a', 'b']));
  expect(pageTwoAttempts).toBe(2);
});
