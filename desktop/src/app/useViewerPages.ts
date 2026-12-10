import { useCallback, useEffect, useRef, useState } from 'react';
import { getViewerSessions } from '@/api/client';
import type { SessionRow, ViewerSessionsQuery } from '@/api/types';
import { describeError } from '@/features/conversation/format';

export function useViewerPages(query: ViewerSessionsQuery, enabled: boolean, epoch: number) {
  const [rows, setRows] = useState<SessionRow[]>([]);
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const generation = useRef(0);
  const key = JSON.stringify(query);
  const load = useCallback(async (cursor: string | null, generationAtStart: number) => {
    setLoading(true);
    setError(null);
    try {
      const page = await getViewerSessions({ ...JSON.parse(key), limit: 50, cursor: cursor ?? undefined });
      if (generation.current !== generationAtStart) return;
      setRows(previous => cursor === null ? page.sessions : [...previous, ...page.sessions.filter(row => !previous.some(old => old.id === row.id))]);
      setNextCursor(page.has_more && page.next_cursor ? page.next_cursor : null);
    } catch (failure) {
      if (generation.current === generationAtStart) setError(describeError(failure));
    } finally {
      if (generation.current === generationAtStart) setLoading(false);
    }
  }, [key]);
  useEffect(() => {
    const current = ++generation.current;
    setRows([]);
    setNextCursor(null);
    setError(null);
    setLoading(false);
    if (enabled) void load(null, current);
    return () => { generation.current++; };
  }, [enabled, key, epoch, load]);
  return { rows, error, loading, hasMore: nextCursor !== null, loadMore: () => { if (nextCursor !== null && !loading) void load(nextCursor, generation.current); }, retry: () => void load(null, generation.current) };
}
