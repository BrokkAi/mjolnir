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

// `error` is the failure of the read that loads the list (the first read or a refresh), and
// `moreError` that of Load more. Each read clears and sets only its own, so neither hides the other.
type PageData = Omit<ViewerSessionsPageState, 'loadMore' | 'retry' | 'refresh'> & {
  queryKey: string;
  nextCursor?: string;
  moreError: string;
};
// One shared empty list, so an empty or not-yet-loaded page keeps its identity across renders.
const NO_ROWS: SessionRow[] = [];
const emptyPage = (queryKey = '', loading = false): PageData => ({ queryKey, rows: NO_ROWS, total: 0, loading, error: '', moreError: '', hasMore: false });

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
    // A session becoming confirmed missing (or found again) refreshes every list: the store may
    // not know which list held it, and 404s are rare. It is the lists' only refresh trigger.
    return base + state.catalogResetEpoch + state.missingEpoch;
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
  const pendingRefresh = useRef(false);
  const observedScopeEpoch = useRef(scopeEpoch);

  const fetchPage = useCallback((cursor: string | undefined, request: AbortController, currentGeneration: number, replay = false) => {
    if (!params) return;
    active.current = true;
    setPage(previous => {
      const base = previous.queryKey === key ? previous : emptyPage(key);
      return { ...base, loading: true, ...(cursor ? { moreError: '' } : { error: '' }) };
    });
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
      setPage(previous => {
        const seen = new Set<string>();
        const rows = (cursor && !replay ? [...previous.rows, ...accumulated] : accumulated).filter(row => {
          if (seen.has(row.id)) return false;
          seen.add(row.id);
          return true;
        });
        const kept = previous.queryKey === key ? previous : emptyPage(key);
        // A refresh re-reads only pages that loaded, so a failed Load more stays reported until it is
        // retried, unless the refreshed list has no further page to ask for.
        return {
          queryKey: key, rows, total: result.total, loading: false, hasMore: result.has_more, nextCursor: result.next_cursor,
          error: cursor ? kept.error : '',
          moreError: cursor || !result.has_more ? '' : kept.moreError,
        };
      });
    };
    void run().catch(error => {
      if (request.signal.aborted || generation.current !== currentGeneration) return;
      setPage(previous => ({ ...(previous.queryKey === key ? previous : emptyPage(key)), loading: false, [cursor ? 'moreError' : 'error']: describeError(error) }));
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
      controller.current = null;
      setPage(emptyPage(key, false));
      return;
    }
    if (changed) {
      pagesLoaded.current = 1;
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

  useEffect(() => {
    if (observedScopeEpoch.current === scopeEpoch) return;
    observedScopeEpoch.current = scopeEpoch;
    replay();
  }, [scopeEpoch, replay]);

  const loadMore = useCallback(() => {
    const request = controller.current;
    const current = pageRef.current;
    if (!request || request.signal.aborted || active.current || current.loading || current.queryKey !== key || !current.nextCursor) return;
    fetchPage(current.nextCursor, request, generation.current);
  }, [fetchPage, key]);
  // Retry the list's own read first; a failed Load more asks for the page after the loaded ones.
  const retry = useCallback(() => {
    const request = controller.current;
    const current = pageRef.current;
    if (!request || request.signal.aborted || active.current || current.loading || current.queryKey !== key) return;
    if (current.error) fetchPage(undefined, request, generation.current, true);
    else if (current.moreError && current.nextCursor) fetchPage(current.nextCursor, request, generation.current);
  }, [fetchPage, key]);
  const refresh = useCallback(() => setRefreshEpoch(value => value + 1), []);
  const visible = page.queryKey === key ? page : emptyPage(key, enabled);
  // Keep the page's own array unless a confirmed-missing session has to leave it, so callers' memoization holds.
  const rows = useMemo(() => {
    const kept = visible.rows.filter(row => !hidden.has(row.id));
    return kept.length === visible.rows.length ? visible.rows : kept;
  }, [visible.rows, hidden]);
  return { rows, total: Math.max(0, visible.total - (visible.rows.length - rows.length)), loading: visible.loading, error: visible.error || visible.moreError, hasMore: visible.hasMore, loadMore, retry, refresh };
}
