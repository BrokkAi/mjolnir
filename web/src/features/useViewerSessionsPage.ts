import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { getViewerSessions } from '../api/client';
import type { SessionRow, ViewerSessionsQuery } from '../api/types';
import { useSessionStore } from '../stores/useSessionStore';
import { describeError } from './conversation/format';

export type ViewerSessionsPageQuery = Omit<ViewerSessionsQuery, 'limit' | 'cursor'>;
export interface ViewerSessionsPageState {
  rows: SessionRow[];
  total: number;
  loading: boolean;
  error: string;
  hasMore: boolean;
  loadMore: () => void;
  retry: () => void;
  refresh: () => void;
}

type PageData = Omit<ViewerSessionsPageState, 'loadMore' | 'retry' | 'refresh'> & {
  queryKey: string;
  nextCursor?: string;
  failedCursor?: string;
};
// One shared empty list, so an empty or not-yet-loaded page keeps its identity across renders.
const NO_ROWS: SessionRow[] = [];
const emptyPage = (queryKey = '', loading = false): PageData => ({ queryKey, rows: NO_ROWS, total: 0, loading, error: '', hasMore: false });

export function useViewerSessionsPage(query: ViewerSessionsPageQuery | null, options?: { enabled?: boolean; limit?: number }): ViewerSessionsPageState {
  // Confirmed-missing sessions the stream does not hold; the stream's own sessions always stay.
  // Selected as one string so unrelated stream changes do not re-render the page.
  const hiddenKey = useSessionStore(state => Object.keys(state.missingSessions).filter(id => !state.sessionsById[id]).sort().join('\n'));
  const hidden = useMemo(() => new Set(hiddenKey ? hiddenKey.split('\n') : []), [hiddenKey]);
  const scopeEpoch = useSessionStore(state => {
    const base =
      query?.scope === 'suspended'
        ? state.suspendedCatalogEpoch
        : query?.scope === 'stopped'
          ? state.suspendedCatalogEpoch + (query.q ? state.childCatalogEpoch : 0)
          : query?.scope === 'search'
            ? state.suspendedCatalogEpoch + state.childCatalogEpoch + state.sessionRemovalEpoch
            : query?.scope === 'children' && query.parent_id
              ? (state.childCatalogEpochs[query.parent_id] ?? 0)
              : 0;
    return base + state.catalogResetEpoch;
  });
  const enabled = (options?.enabled ?? true) && query !== null;
  const limit = options?.limit ?? 50;
  const scope = query?.scope;
  const workspaceId = query?.workspace_id;
  const parentId = query?.parent_id;
  const childKind = query?.child_kind;
  const q = query?.q;
  const params = useMemo(() => scope ? { scope, workspace_id: workspaceId, parent_id: parentId, child_kind: childKind, q, limit } : null,
    [scope, workspaceId, parentId, childKind, q, limit]);
  const key = JSON.stringify([enabled, scope, workspaceId, parentId, childKind, q, limit]);
  const [page, setPage] = useState<PageData>(() => emptyPage(key, enabled));
  const pageRef = useRef(page);
  pageRef.current = page;
  const generation = useRef(0);
  const controller = useRef<AbortController | null>(null);
  const active = useRef(false);
  const previousKey = useRef<string | undefined>(undefined);
  const [refreshEpoch, setRefreshEpoch] = useState(0);
  const pagesLoaded = useRef(1);
  const failedReplay = useRef(false);
  const pendingRefresh = useRef(false);
  const observedScopeEpoch = useRef(scopeEpoch);

  const fetchPage = useCallback((cursor: string | undefined, request: AbortController, currentGeneration: number, replay = false) => {
    if (!params) return;
    active.current = true;
    setPage(previous => ({ ...(previous.queryKey === key ? previous : emptyPage(key)), loading: true, error: '' }));
    const run = async () => {
      let next = cursor;
      let result;
      const accumulated: SessionRow[] = [];
      let fetched = 0;
      do {
        result = await getViewerSessions({ ...params, cursor: next }, request.signal);
        if (request.signal.aborted || generation.current !== currentGeneration) return;
        accumulated.push(...result.sessions);
        fetched++;
        next = result.has_more ? result.next_cursor : undefined;
      } while (replay && fetched < pagesLoaded.current && next);
      if (!result || request.signal.aborted || generation.current !== currentGeneration) return;
      if (cursor && !replay) pagesLoaded.current++;
      if (replay) pagesLoaded.current = fetched;
      failedReplay.current = false;
      setPage(previous => {
        const seen = new Set<string>();
        const rows = (cursor && !replay ? [...previous.rows, ...accumulated] : accumulated).filter(row => {
          if (seen.has(row.id)) return false;
          seen.add(row.id);
          return true;
        });
        return { queryKey: key, rows, total: result.total, loading: false, error: '', hasMore: result.has_more, nextCursor: result.next_cursor };
      });
    };
    void run().catch(error => {
      if (request.signal.aborted || generation.current !== currentGeneration) return;
      failedReplay.current = replay;
      setPage(previous => ({ ...(previous.queryKey === key ? previous : emptyPage(key)), loading: false, error: describeError(error), failedCursor: cursor }));
    }).finally(() => {
      if (request.signal.aborted || generation.current !== currentGeneration) return;
      active.current = false;
      if (pendingRefresh.current) {
        pendingRefresh.current = false;
        fetchPage(undefined, request, currentGeneration, true);
      }
    });
  }, [key, params]);

  useEffect(() => {
    controller.current?.abort();
    const currentGeneration = ++generation.current;
    active.current = false;
    pendingRefresh.current = false;
    observedScopeEpoch.current = scopeEpoch;
    const changed = previousKey.current !== key;
    previousKey.current = key;
    if (!enabled || !params) {
      pagesLoaded.current = 1;
      failedReplay.current = false;
      controller.current = null;
      setPage(emptyPage(key, false));
      return;
    }
    if (changed) {
      pagesLoaded.current = 1;
      failedReplay.current = false;
      setPage(emptyPage(key, true));
    }
    const request = new AbortController();
    controller.current = request;
    fetchPage(undefined, request, currentGeneration, !changed);
    return () => { generation.current++; request.abort(); };
  }, [key, enabled, params, refreshEpoch, fetchPage]);

  // Ask for the loaded pages again, after the read in flight if there is one.
  const replay = useCallback(() => {
    const request = controller.current;
    if (!enabled || !params || !request || request.signal.aborted) return;
    if (active.current) {
      pendingRefresh.current = true;
      return;
    }
    fetchPage(undefined, request, generation.current, true);
  }, [enabled, params, fetchPage]);

  // One refresh per event. The pages are asked for again when the catalog changes, or when a row
  // of this list becomes confirmed missing (it leaves at once; the store cannot tell which list
  // held a session it had no row for). `covered` holds the missing sessions a refresh already
  // asked for answers that exclude them: a refresh asked for on a catalog change covers every
  // session missing by then, including one whose row turns up on a page that was in flight.
  const covered = useRef(new Set<string>());
  useEffect(() => {
    const scopeChanged = observedScopeEpoch.current !== scopeEpoch;
    observedScopeEpoch.current = scopeEpoch;
    for (const id of covered.current) if (!hidden.has(id)) covered.current.delete(id);
    const fresh = scopeChanged ? [] : page.rows.filter(row => hidden.has(row.id) && !covered.current.has(row.id));
    for (const id of scopeChanged ? hidden : fresh.map(row => row.id)) covered.current.add(id);
    if (scopeChanged || fresh.length > 0) replay();
  }, [scopeEpoch, page.rows, hidden, replay]);

  const loadMore = useCallback(() => {
    const request = controller.current;
    const current = pageRef.current;
    if (!request || request.signal.aborted || active.current || current.loading || current.queryKey !== key || !current.nextCursor) return;
    fetchPage(current.nextCursor, request, generation.current);
  }, [fetchPage, key]);
  const retry = useCallback(() => {
    const request = controller.current;
    if (!request || request.signal.aborted || active.current || pageRef.current.loading) return;
    fetchPage(pageRef.current.failedCursor, request, generation.current, failedReplay.current);
  }, [fetchPage]);
  const refresh = useCallback(() => setRefreshEpoch(value => value + 1), []);
  const visible = page.queryKey === key ? page : emptyPage(key, enabled);
  // Keep the page's own array unless a confirmed-missing session has to leave it, so callers' memoization holds.
  const rows = useMemo(() => {
    const kept = visible.rows.filter(row => !hidden.has(row.id));
    return kept.length === visible.rows.length ? visible.rows : kept;
  }, [visible.rows, hidden]);
  return { rows, total: Math.max(0, visible.total - (visible.rows.length - rows.length)), loading: visible.loading, error: visible.error, hasMore: visible.hasMore, loadMore, retry, refresh };
}
