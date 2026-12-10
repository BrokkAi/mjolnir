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
  nextCursor?: string;
  failedCursor?: string;
};
const emptyPage = (): PageData => ({ rows: [], total: 0, loading: false, error: '', hasMore: false });

export function useViewerSessionsPage(query: ViewerSessionsPageQuery | null, options?: { enabled?: boolean; limit?: number }): ViewerSessionsPageState {
  const removalEpoch = useSessionStore(state => state.sessionRemovalEpoch);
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
  const [page, setPage] = useState<PageData>(emptyPage);
  const pageRef = useRef(page);
  pageRef.current = page;
  const generation = useRef(0);
  const controller = useRef<AbortController | null>(null);
  const active = useRef(false);
  const previousKey = useRef<string | undefined>(undefined);
  const [refreshEpoch, setRefreshEpoch] = useState(0);

  const fetchPage = useCallback((cursor: string | undefined, request: AbortController, currentGeneration: number) => {
    if (!params) return;
    active.current = true;
    setPage(previous => ({ ...previous, loading: true, error: '' }));
    void getViewerSessions({ ...params, cursor }, request.signal).then(result => {
      if (request.signal.aborted || generation.current !== currentGeneration) return;
      setPage(previous => {
        const seen = new Set<string>();
        const rows = (cursor ? [...previous.rows, ...result.sessions] : result.sessions).filter(row => {
          if (seen.has(row.id)) return false;
          seen.add(row.id);
          return true;
        });
        return { rows, total: result.total, loading: false, error: '', hasMore: result.has_more, nextCursor: result.next_cursor };
      });
    }).catch(error => {
      if (request.signal.aborted || generation.current !== currentGeneration) return;
      setPage(previous => ({ ...previous, loading: false, error: describeError(error), failedCursor: cursor }));
    }).finally(() => {
      if (!request.signal.aborted && generation.current === currentGeneration) active.current = false;
    });
  }, [params]);

  useEffect(() => {
    controller.current?.abort();
    const currentGeneration = ++generation.current;
    active.current = false;
    const changed = previousKey.current !== key;
    previousKey.current = key;
    if (!enabled || !params) {
      controller.current = null;
      setPage(emptyPage());
      return;
    }
    if (changed) setPage(emptyPage());
    const request = new AbortController();
    controller.current = request;
    fetchPage(undefined, request, currentGeneration);
    return () => { generation.current++; request.abort(); };
  }, [key, enabled, params, removalEpoch, refreshEpoch, fetchPage]);

  const loadMore = useCallback(() => {
    const request = controller.current;
    const current = pageRef.current;
    if (!request || request.signal.aborted || active.current || current.loading || !current.nextCursor) return;
    fetchPage(current.nextCursor, request, generation.current);
  }, [fetchPage]);
  const retry = useCallback(() => {
    const request = controller.current;
    if (!request || request.signal.aborted || active.current || pageRef.current.loading) return;
    fetchPage(pageRef.current.failedCursor, request, generation.current);
  }, [fetchPage]);
  const refresh = useCallback(() => setRefreshEpoch(value => value + 1), []);
  return { rows: page.rows, total: page.total, loading: page.loading, error: page.error, hasMore: page.hasMore, loadMore, retry, refresh };
}
