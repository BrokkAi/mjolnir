import { useEffect, useState } from 'react';
import { getGuardianStats } from '../../api/client';
import type { GuardianStats } from '../../api/types';

type Latency = Pick<GuardianStats, 'local_scored' | 'p50_local_latency_ms' | 'avg_local_latency_ms'>;

function latency(stats: Latency): string {
  if (!stats.local_scored) return '—';
  const value = (ms: number | null | undefined) => ms == null ? '—' : `${Math.round(ms)} ms`;
  return `p50 ${value(stats.p50_local_latency_ms)} · avg ${value(stats.avg_local_latency_ms)}`;
}

function percentages(local: number, total: number): [number, number] {
  const localPct = total ? Math.round(local / total * 100) : 0;
  return [localPct, total ? 100 - localPct : 0];
}

export function GuardianStatsCard() {
  const [stats, setStats] = useState<GuardianStats | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [revision, setRevision] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError(null);
    void getGuardianStats(controller.signal).then(response => {
      if (!controller.signal.aborted) setStats(response.stats);
    }).catch((failure: unknown) => {
      if (!controller.signal.aborted) setError(failure instanceof Error ? failure.message : String(failure));
    }).finally(() => {
      if (!controller.signal.aborted) setLoading(false);
    });
    return () => controller.abort();
  }, [revision]);

  const [localPct, stage2Pct] = percentages(stats?.local_reviews ?? 0, stats?.total_reviews ?? 0);
  return (
    <section aria-labelledby="guardian-stats-heading" className="flex flex-col gap-3 rounded-xl border border-line bg-surface p-3.5">
      <div className="flex items-center justify-between gap-2">
        <h3 id="guardian-stats-heading" className="text-sm font-semibold">Local classifier stats</h3>
        <button type="button" onClick={() => setRevision(value => value + 1)} disabled={loading}
          className="inline-flex h-8 items-center rounded-lg border border-line px-2.5 text-xs font-medium text-fg hover:bg-raised disabled:opacity-50">
          Refresh
        </button>
      </div>
      {loading && <p role="status" className="text-sm text-muted">Loading Guardian stats…</p>}
      {error && <p role="alert" className="rounded-lg bg-danger/10 p-2 text-sm text-danger">{error}</p>}
      {!loading && !error && stats && (stats.total_reviews === 0 ? (
        <p className="text-sm text-muted">No Guardian reviews recorded yet.</p>
      ) : (
        <>
          <p className="text-sm text-muted">{stats.total_reviews} reviews · Local {localPct}% · Stage 2 {stage2Pct}% · {latency(stats)}</p>
          <div className="flex flex-wrap gap-4 text-xs text-muted">
            <span className="flex items-center gap-1.5"><span className="size-2.5 rounded-sm bg-accent" />Local (Wolf)</span>
            <span className="flex items-center gap-1.5"><span className="size-2.5 rounded-sm bg-warn" />Stage 2</span>
          </div>
          <div className="flex flex-col gap-3">
            {stats.providers.filter(provider => provider.total_reviews > 0).map(provider => {
              const [local, stage2] = percentages(provider.local_reviews, provider.total_reviews);
              return (
                <div key={provider.harness} className="flex flex-col gap-1">
                  <div className="flex justify-between gap-2 text-sm"><span className="font-medium text-fg">{provider.display_name}</span><span className="text-muted">{provider.total_reviews} reviews</span></div>
                  <div role="img" aria-label={`${provider.display_name}: Local ${provider.local_reviews}, Stage 2 ${provider.stage2_reviews} reviews`} className="flex h-2 overflow-hidden rounded-full bg-raised">
                    <span className="bg-accent" style={{ width: `${local}%` }} />
                    <span className="bg-warn" style={{ width: `${stage2}%` }} />
                  </div>
                  <p className="text-xs text-muted">Local {local}% · Stage 2 {stage2}% · {latency(provider)}</p>
                </div>
              );
            })}
          </div>
        </>
      ))}
    </section>
  );
}
