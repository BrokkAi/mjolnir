import { useCallback, useEffect, useRef, useState } from 'react';
import { getViewerSessions } from '@/api/client';
import type { SessionRow, ViewerSessionsQuery } from '@/api/types';
import { describeError } from '@/features/conversation/format';

export function useViewerPages(query: ViewerSessionsQuery, enabled: boolean, epoch: number) {
  const [rows, setRows] = useState<SessionRow[]>([]);
  const [next, setNext] = useState<number | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const generation = useRef(0);
  const key = JSON.stringify(query);
  const load = useCallback(async (offset: number, generationAtStart: number) => {
    setLoading(true);
    setError(null);
    try {
      const page = await getViewerSessions({ ...JSON.parse(key), limit: 50, offset });
      if (generation.current !== generationAtStart) return;
      setRows(previous => offset === 0 ? page.sessions : [...previous, ...page.sessions.filter(row => !previous.some(old => old.id === row.id))]);
      setNext(page.has_more ? page.next_offset : null);
    } catch (failure) {
      if (generation.current === generationAtStart) setError(describeError(failure));
    } finally {
      if (generation.current === generationAtStart) setLoading(false);
    }
  }, [key]);
  useEffect(() => {
    const current = ++generation.current;
    setRows([]);
    setNext(null);
    setError(null);
    setLoading(false);
    if (enabled) void load(0, current);
    return () => { generation.current++; };
  }, [enabled, key, epoch, load]);
  return { rows, error, loading, hasMore: next !== null, loadMore: () => { if (next !== null && !loading) void load(next, generation.current); }, retry: () => void load(0, generation.current) };
}
