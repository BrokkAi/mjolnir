import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { selectDetailError, selectDetailLoading, selectSessionRowOr, useRetainedSessionDetail, useSessionStore } from '../../stores/useSessionStore';
import { cursor, jsonResponse, liveRow, mockFetch, snapshot, summaryRow } from '../../test-utils';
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
  rerender({ workspace: 'b' });
  expect(result.current.rows).toEqual([]);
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

it('keeps a failed Load more reported through list refreshes, including one that fails', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  let pageTwoAttempts = 0;
  let firstPageReads = 0;
  const cursors: string[] = [];
  mockFetch({
    '/api/v1/viewer/sessions': url => {
      const cursor = new URL(url, 'http://localhost').searchParams.get('cursor');
      if (!cursor) {
        firstPageReads += 1;
        if (firstPageReads === 2) return jsonResponse({ error: 'refresh failed' }, { status: 500 });
        // The later refresh moves the page boundary: the first page now ends at another row.
        return jsonResponse({ sessions: [liveRow('a')], total: 2, has_more: true, next_cursor: firstPageReads === 1 ? 'old-boundary' : 'new-boundary' });
      }
      cursors.push(cursor);
      if (++pageTwoAttempts === 1) return jsonResponse({ error: 'failed' }, { status: 500 });
      return jsonResponse({ sessions: [liveRow('b')], total: 2, has_more: false });
    },
    '/api/v1/sessions/other/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.hasMore).toBe(true));
  act(() => result.current.loadMore());
  await waitFor(() => expect(result.current.error).toBe('failed'));
  // Another session going missing refreshes every list, and that refresh fails: it is reported first.
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('other').catch(() => {}); });
  await waitFor(() => expect(result.current.error).toBe('refresh failed'));
  // Only pages that loaded are re-read, so once the refresh succeeds the failed page is reported again.
  act(() => result.current.retry());
  await waitFor(() => expect(firstPageReads).toBe(3));
  await waitFor(() => expect(result.current.loading).toBe(false));
  expect(result.current.error).toBe('failed');
  act(() => result.current.retry());
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['a', 'b']));
  expect(result.current.error).toBe('');
  // Retry resumed from the refreshed boundary, not the one the failed request used.
  expect(cursors).toEqual(['old-boundary', 'new-boundary']);
});

it.each(['suspended', 'stopped', 'children'] as const)('ignores unrelated child invalidations during %s pagination and replays loaded pages for its own change', async scope => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  let releaseSecond!: (response: Response) => void;
  let firstPageCount = 0;
  let secondPageCount = 0;
  let pendingSignal: AbortSignal | undefined;
  mockFetch({ '/api/v1/viewer/sessions': (url, init) => {
    const pageCursor = new URL(url, 'http://localhost').searchParams.get('cursor');
    if (!pageCursor) {
      firstPageCount++;
      return jsonResponse({ sessions: [liveRow(firstPageCount === 1 ? 'a' : 'updated-a')], total: 2, has_more: true, next_cursor: 'next' });
    }
    secondPageCount++;
    if (secondPageCount === 1) {
      pendingSignal = init?.signal ?? undefined;
      return new Promise<Response>(resolve => { releaseSecond = resolve; });
    }
    return jsonResponse({ sessions: [liveRow('updated-b')], total: 2, has_more: false });
  } });
  const { result } = renderHook(() => useViewerSessionsPage(scope === 'children' ? { scope, parent_id: 'my-parent' } : { scope }));
  await waitFor(() => expect(result.current.hasMore).toBe(true));
  act(() => result.current.loadMore());
  await waitFor(() => expect(secondPageCount).toBe(1));
  act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' }, sessions: [], detail_changed: [], interned: {}, children_changed_parents: ['other-parent'] }));
  expect(pendingSignal?.aborted).toBe(false);
  expect(firstPageCount).toBe(1);
  await act(async () => releaseSecond(jsonResponse({ sessions: [liveRow('b')], total: 2, has_more: false })));
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['a', 'b']));
  act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(2), cursor: cursor(3), metadata: { revision: 3, server_time_ms: 3, generated_at: 't3' }, sessions: [], detail_changed: [], interned: {}, ...(scope === 'children' ? { children_changed_parents: ['my-parent'] } : { suspended_sessions_changed: true }) }));
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['updated-a', 'updated-b']));
  expect(firstPageCount).toBe(2);
  expect(secondPageCount).toBe(2);
  expect(result.current.total).toBe(2);
  act(() => useSessionStore.getState().applySnapshot(snapshot([], { sequence: 4 })));
  await waitFor(() => expect(firstPageCount).toBe(3));
  expect(secondPageCount).toBe(3);
});

it('lets an in-flight loadMore finish during a matching catalog update and then replays both pages', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  let releasePageTwo!: (response: Response) => void;
  let pageTwoSignal: AbortSignal | undefined;
  let firstCalls = 0;
  let secondCalls = 0;
  mockFetch({
    '/api/v1/viewer/sessions': (url, init) => {
      const pageCursor = new URL(url, 'http://localhost').searchParams.get('cursor');
      if (!pageCursor) {
        firstCalls++;
        return jsonResponse({
          sessions: [liveRow(firstCalls === 1 ? 'a1' : 'a2')],
          total: 2,
          has_more: true,
          next_cursor: 'p2',
        });
      }
      secondCalls++;
      if (secondCalls === 1) {
        pageTwoSignal = init?.signal ?? undefined;
        return new Promise<Response>(resolve => {
          releasePageTwo = resolve;
        });
      }
      return jsonResponse({ sessions: [liveRow('b2')], total: 2, has_more: false });
    },
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.hasMore).toBe(true));

  act(() => result.current.loadMore());
  await waitFor(() => expect(secondCalls).toBe(1));

  // Catalog invalidation arrives while page 2 is in flight: must NOT abort page 2.
  act(() =>
    useSessionStore.getState().applyFrame({
      kind: 'delta',
      from: cursor(1),
      cursor: cursor(2),
      metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' },
      sessions: [],
      detail_changed: [],
      interned: {},
      suspended_sessions_changed: true,
    }),
  );
  expect(pageTwoSignal?.aborted).toBe(false);
  expect(firstCalls).toBe(1);

  await act(async () => releasePageTwo(jsonResponse({ sessions: [liveRow('b1')], total: 2, has_more: false })));
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['a2', 'b2']));
  expect(firstCalls).toBe(2);
  expect(secondCalls).toBe(2);
});

it('discards superseded scope=search responses on query change and refreshes on parked-child invalidation', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const pending = new Map<string, (response: Response) => void>();
  let parkedCalls = 0;
  mockFetch({
    '/api/v1/viewer/sessions': url => {
      const q = new URL(url, 'http://localhost').searchParams.get('q') ?? '';
      if (q === 'second') {
        parkedCalls++;
        return jsonResponse({
          sessions: [liveRow(parkedCalls === 1 ? 'parked-1' : 'parked-2', { title: 'Unique parked child' })],
          total: 1,
          has_more: false,
        });
      }
      return new Promise<Response>(resolve => {
        pending.set(q, resolve);
      });
    },
  });
  const { result, rerender } = renderHook(
    ({ q }: { q: string }) => useViewerSessionsPage(q ? { scope: 'search', q } : null, { enabled: Boolean(q) }),
    { initialProps: { q: 'first' } },
  );
  await waitFor(() => expect(pending.has('first')).toBe(true));

  // Query changes before the first response returns: stale result must be ignored.
  rerender({ q: 'second' });
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['parked-1']));
  await act(async () => pending.get('first')!(jsonResponse({ sessions: [liveRow('stale-first')], total: 1, has_more: false })));
  expect(result.current.rows.map(row => row.id)).toEqual(['parked-1']);

  // An excluded parked child update triggers a search refresh via childCatalogEpoch.
  act(() =>
    useSessionStore.getState().applyFrame({
      kind: 'delta',
      from: cursor(1),
      cursor: cursor(2),
      metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' },
      sessions: [],
      detail_changed: [],
      interned: {},
      children_changed_parents: ['some-parent'],
    }),
  );
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['parked-2']));
  expect(parkedCalls).toBe(2);
});

it('refreshes filtered scope=stopped pages on parked-child catalog changes', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  let calls = 0;
  mockFetch({
    '/api/v1/viewer/sessions': () => {
      calls++;
      return jsonResponse({ sessions: [liveRow(`child-${calls}`)], total: 1, has_more: false });
    },
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'stopped', q: 'orchid' }));
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['child-1']));
  act(() =>
    useSessionStore.getState().applyFrame({
      kind: 'delta',
      from: cursor(1),
      cursor: cursor(2),
      metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' },
      sessions: [],
      detail_changed: [],
      interned: {},
      children_changed_parents: ['parent-1'],
    }),
  );
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['child-2']));
  expect(calls).toBe(2);
});

it('reports loading=true synchronously on initial render and query changes for enabled queries, and loading=false when disabled', async () => {
  const pending: Array<(response: Response) => void> = [];
  mockFetch({
    '/api/v1/viewer/sessions': () => new Promise<Response>(resolve => pending.push(resolve)),
  });
  const observed: Array<{ workspace: string | null; loading: boolean }> = [];
  const { result, rerender } = renderHook(
    ({ workspace }: { workspace: string | null }) => {
      const page = useViewerSessionsPage(workspace ? { scope: 'suspended', workspace_id: workspace } : null);
      observed.push({ workspace, loading: page.loading });
      return page;
    },
    { initialProps: { workspace: 'w1' as string | null } },
  );
  // First synchronous render before effects flush must report loading=true.
  expect(observed[0]).toEqual({ workspace: 'w1', loading: true });
  await waitFor(() => expect(pending).toHaveLength(1));
  await act(async () => pending[0](jsonResponse({ sessions: [liveRow('s1')], total: 1, has_more: false })));
  await waitFor(() => expect(result.current.loading).toBe(false));

  const beforeChange = observed.length;
  rerender({ workspace: 'w2' });
  expect(observed[beforeChange]).toEqual({ workspace: 'w2', loading: true });

  const beforeDisable = observed.length;
  rerender({ workspace: null });
  expect(observed[beforeDisable]).toEqual({ workspace: null, loading: false });
  expect(result.current.loading).toBe(false);

  const disabledObserved: boolean[] = [];
  renderHook(() => {
    const page = useViewerSessionsPage({ scope: 'suspended' }, { enabled: false });
    disabledObserved.push(page.loading);
    return page;
  });
  expect(disabledObserved[0]).toBe(false);
});

it('hides a confirmed missing catalog row until a successful detail retry', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  let catalogCalls = 0;
  let releaseCatalog!: (response: Response) => void;
  let releaseRetry!: (response: Response) => void;
  let detailCalls = 0;
  const row = liveRow('missing', { lifecycle: 'suspended' });
  mockFetch({
    '/api/v1/viewer/sessions': () => ++catalogCalls === 1
      ? jsonResponse({ sessions: [row], total: 1, has_more: false })
      : new Promise<Response>(resolve => { releaseCatalog = resolve; }),
    '/api/v1/sessions/missing/row': () => ++detailCalls === 1
      ? jsonResponse({ error: 'missing' }, { status: 404 })
      : new Promise<Response>(resolve => { releaseRetry = resolve; }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('missing').catch(() => {}); });
  await waitFor(() => expect(catalogCalls).toBe(2));
  expect(result.current.rows).toEqual([]);
  expect(result.current.total).toBe(0);
  let retry!: Promise<unknown>;
  act(() => { retry = useSessionStore.getState().ensureSessionDetail('missing', { force: true }); });
  // While Retry asks, the borrowed row stays hidden and the lookup shows instead of the old error.
  expect(selectSessionRowOr(useSessionStore.getState(), 'missing', row)).toBeUndefined();
  expect(selectDetailError(useSessionStore.getState(), 'missing')).toBeUndefined();
  expect(selectDetailLoading(useSessionStore.getState(), 'missing')).toBe(true);
  await act(async () => { releaseRetry(jsonResponse({ row })); await retry; });
  await act(async () => releaseCatalog(jsonResponse({ sessions: [row], total: 1, has_more: false })));
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  expect(selectSessionRowOr(useSessionStore.getState(), 'missing', row)).toBeDefined();
});

it('does not restore catalog actions after an old upsert and removal following destroy acceptance', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const row = liveRow('s1', { lifecycle: 'suspended' });
  let catalogCalls = 0;
  let releaseRefresh!: (response: Response) => void;
  mockFetch({
    '/api/v1/viewer/sessions': () => ++catalogCalls === 1
      ? jsonResponse({ sessions: [row], total: 1, has_more: false })
      : new Promise<Response>(resolve => { releaseRefresh = resolve; }),
    '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'missing' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  act(() => useSessionStore.getState().noteDestroyRequested('s1'));
  await waitFor(() => expect(catalogCalls).toBe(2));
  act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' }, sessions: [['s1', row]], detail_changed: [], interned: {} }));
  act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(2), cursor: cursor(3), metadata: { revision: 3, server_time_ms: 3, generated_at: 't3' }, sessions: [['s1', null]], detail_changed: [], interned: {} }));
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('s1').catch(() => {}); });
  await act(async () => releaseRefresh(jsonResponse({ sessions: [row], total: 1, has_more: false })));
  expect(result.current.rows).toEqual([]);
  expect(selectSessionRowOr(useSessionStore.getState(), 's1', row)).toBeUndefined();
});

// A 404 must not make a retained summary fetch again when its epoch changes.
it('keeps the live summary and does not refetch a missing detail on stream changes', async () => {
  useSessionStore.setState({ auth: 'signed_in' });
  useSessionStore.getState().applySnapshot(snapshot([summaryRow('s1')], { sequence: 1 }));
  let calls = 0;
  mockFetch({ '/api/v1/sessions/s1/row': () => { calls++; return jsonResponse({ error: 'gone' }, { status: 404 }); } });
  const view = renderHook(() => useRetainedSessionDetail('s1'));
  await waitFor(() => expect(useSessionStore.getState().missingSessions.s1).toBe(true));
  expect(useSessionStore.getState().sessionsById.s1).toBeDefined();
  for (let n = 1; n <= 3; n++) {
    act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(n), cursor: cursor(n + 1), metadata: { revision: n + 1, server_time_ms: n + 1, generated_at: 't' }, sessions: [['s1', summaryRow('s1')]], detail_changed: ['s1'], interned: {} }));
  }
  // Nor when the stream drops it, nor when a view opens it again: only Retry asks.
  act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(4), cursor: cursor(5), metadata: { revision: 5, server_time_ms: 5, generated_at: 't' }, sessions: [['s1', null]], detail_changed: [], interned: {} }));
  view.unmount();
  renderHook(() => useRetainedSessionDetail('s1'));
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  expect(calls).toBe(1);
  await useSessionStore.getState().ensureSessionDetail('s1', { force: true }).catch(() => {});
  expect(calls).toBe(2);
});

it('asks for a child list again when one of its catalog-only children answers 404', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const child = liveRow('child-1', { subagent_parent_id: 'parent-1' });
  const sibling = liveRow('child-2', { subagent_parent_id: 'parent-1' });
  let pageReads = 0;
  mockFetch({
    '/api/v1/viewer/sessions': () => ++pageReads === 1
      ? jsonResponse({ sessions: [child], total: 1, has_more: true, next_cursor: 'c1' })
      : jsonResponse({ sessions: [sibling], total: 1, has_more: false }),
    '/api/v1/sessions/child-1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'children', parent_id: 'parent-1', child_kind: 'subagent' }));
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['child-1']));
  // The store never held the child, so it cannot name the parent's list; the list refills itself.
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('child-1').catch(() => {}); });
  await waitFor(() => expect(result.current.rows.map(row => row.id)).toEqual(['child-2']));
  expect(pageReads).toBe(2);
});

it('refreshes a search list once when one of its rows answers 404', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const row = liveRow('s1', { lifecycle: 'suspended' });
  let pageReads = 0;
  mockFetch({
    '/api/v1/viewer/sessions': () => {
      pageReads += 1;
      return jsonResponse({ sessions: pageReads === 1 ? [row] : [], total: pageReads === 1 ? 1 : 0, has_more: false });
    },
    '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'search', q: 's1' }));
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  // The 404 both moves the search scope's epoch and hides the row: one refresh, not two.
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('s1').catch(() => {}); });
  await waitFor(() => expect(result.current.rows).toEqual([]));
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  expect(pageReads).toBe(2);
});

it('refreshes once when the missing row arrives on a page that was in flight', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const row = liveRow('s1', { lifecycle: 'suspended' });
  let pageReads = 0;
  const answers: Array<(response: Response) => void> = [];
  mockFetch({
    '/api/v1/viewer/sessions': () => {
      pageReads += 1;
      return new Promise<Response>(resolve => { answers.push(resolve); });
    },
    '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'search', q: 's1' }));
  await waitFor(() => expect(pageReads).toBe(1));
  // The 404 lands while the first page is loading; that page then still lists the session,
  // and renders while the refresh the 404 asked for is in flight.
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('s1').catch(() => {}); });
  await act(async () => answers[0](jsonResponse({ sessions: [row], total: 1, has_more: false })));
  await waitFor(() => expect(pageReads).toBe(2));
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  await act(async () => answers[1](jsonResponse({ sessions: [], total: 0, has_more: false })));
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  expect(result.current.rows).toEqual([]);
  expect(pageReads).toBe(2);
});

it('does not refresh a new search because a 404 landed with the query change', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const row = liveRow('s1', { lifecycle: 'suspended' });
  const queries: string[] = [];
  mockFetch({
    '/api/v1/viewer/sessions': url => {
      queries.push(new URL(String(url), 'http://viewer').searchParams.get('q') ?? '');
      return jsonResponse({ sessions: [row], total: 1, has_more: false });
    },
  });
  const { result, rerender } = renderHook(({ q }) => useViewerSessionsPage({ scope: 'search', q }), { initialProps: { q: 'a' } });
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  // The 404's store update (missing mark, list epochs) and the new query land in one render.
  act(() => {
    useSessionStore.setState(state => ({
      missingSessions: { ...state.missingSessions, s1: true },
      missingEpoch: state.missingEpoch + 1,
      sessionRemovalEpoch: state.sessionRemovalEpoch + 1,
    }));
    rerender({ q: 'b' });
  });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  expect(queries.filter(q => q === 'b')).toHaveLength(1);
});

it('refreshes lists once when a session goes missing, not again on a repeated 404', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const row = liveRow('s1', { lifecycle: 'suspended' });
  let pageReads = 0;
  mockFetch({
    '/api/v1/viewer/sessions': () => {
      pageReads += 1;
      return jsonResponse({ sessions: pageReads === 1 ? [row] : [], total: pageReads === 1 ? 1 : 0, has_more: false });
    },
    '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('s1').catch(() => {}); });
  await waitFor(() => expect(pageReads).toBe(2));
  // Retrying a session already known missing and getting another 404 changes no list.
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('s1', { force: true }).catch(() => {}); });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  expect(pageReads).toBe(2);
});

it('keeps the catalog row of a missing session while the stream still holds it', async () => {
  const row = liveRow('s1', { lifecycle: 'suspended' });
  useSessionStore.getState().applySnapshot(snapshot([row], { sequence: 1 }));
  mockFetch({
    '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [row], total: 1, has_more: false }),
    '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
  });
  const { result } = renderHook(() => useViewerSessionsPage({ scope: 'suspended' }));
  await waitFor(() => expect(result.current.rows).toHaveLength(1));
  await act(async () => { await useSessionStore.getState().ensureSessionDetail('s1', { force: true }).catch(() => {}); });
  expect(useSessionStore.getState().missingSessions.s1).toBe(true);
  // The stream owns the session until it removes it; then the catalog entry leaves with it.
  expect(result.current.rows.map(entry => entry.id)).toEqual(['s1']);
  expect(result.current.total).toBe(1);
  act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't' }, sessions: [['s1', null]], detail_changed: [], interned: {} }));
  await waitFor(() => expect(result.current.rows).toEqual([]));
});

// A captured menu row stays hidden after old stream events until a detail read succeeds.
it('keeps a captured row suppressed across an upsert and removal', async () => {
  useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
  const row = liveRow('s1');
  let exists = false;
  mockFetch({ '/api/v1/sessions/s1/row': () => exists ? jsonResponse({ row }) : jsonResponse({ error: 'gone' }, { status: 404 }) });
  await useSessionStore.getState().ensureSessionDetail('s1').catch(() => {});
  useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't' }, sessions: [['s1', row]], detail_changed: [], interned: {} });
  useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(2), cursor: cursor(3), metadata: { revision: 3, server_time_ms: 3, generated_at: 't' }, sessions: [['s1', null]], detail_changed: [], interned: {} });
  expect(selectSessionRowOr(useSessionStore.getState(), 's1', row)).toBeUndefined();
  exists = true;
  await useSessionStore.getState().ensureSessionDetail('s1', { force: true });
  expect(selectSessionRowOr(useSessionStore.getState(), 's1', row)).toBeDefined();
});
