import { useEffect, useState } from 'react';
import { getGuardianStats } from '../../api/client';
import type { GuardianStats } from '../../api/types';
import { t, tf, tn } from '../../l10n';

type Latency = Pick<GuardianStats, 'local_scored' | 'p50_local_latency_ms' | 'avg_local_latency_ms'>;

function latency(stats: Latency): string {
  if (!stats.local_scored) return '—';
  const value = (ms: number | null | undefined) => ms == null ? '—' : `${Math.round(ms)} ms`;
  return tf('p50 %s · avg %s', value(stats.p50_local_latency_ms), value(stats.avg_local_latency_ms));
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
        <h3 id="guardian-stats-heading" className="text-sm font-semibold">{t('Local classifier stats')}</h3>
        <button type="button" onClick={() => setRevision(value => value + 1)} disabled={loading}
          className="inline-flex h-8 items-center rounded-lg border border-line px-2.5 text-xs font-medium text-fg hover:bg-raised disabled:opacity-50">
          {t('Refresh')}
        </button>
      </div>
      {loading && <p role="status" className="text-sm text-muted">{t('Loading Guardian stats…')}</p>}
      {error && <p role="alert" className="rounded-lg bg-danger/10 p-2 text-sm text-danger">{error}</p>}
      {!loading && !error && stats && (stats.total_reviews === 0 ? (
        <p className="text-sm text-muted">{t('No Guardian reviews recorded yet.')}</p>
      ) : (
        <>
          <p className="text-sm text-muted">
            {tn(
              stats.total_reviews,
              '%d review · Local %d%% · Stage 2 %d%% · %s',
              '%d reviews · Local %d%% · Stage 2 %d%% · %s',
              stats.total_reviews,
              localPct,
              stage2Pct,
              latency(stats),
            )}
          </p>
          <div className="flex flex-wrap gap-4 text-xs text-muted">
            <span className="flex items-center gap-1.5"><span className="size-2.5 rounded-sm bg-accent" />{t('Local (Wolf)')}</span>
            <span className="flex items-center gap-1.5"><span className="size-2.5 rounded-sm bg-warn" />{t('Stage 2')}</span>
          </div>
          <div className="flex flex-col gap-3">
            {stats.providers.filter(provider => provider.total_reviews > 0).map(provider => {
              const [local, stage2] = percentages(provider.local_reviews, provider.total_reviews);
              return (
                <div key={provider.harness} className="flex flex-col gap-1">
                  <div className="flex justify-between gap-2 text-sm"><span className="font-medium text-fg">{provider.display_name}</span><span className="text-muted">{tn(provider.total_reviews, '%d review', '%d reviews', provider.total_reviews)}</span></div>
                  <div role="img" aria-label={tf('%s: Local %d, Stage 2 %d reviews', provider.display_name, provider.local_reviews, provider.stage2_reviews)} className="flex h-2 overflow-hidden rounded-full bg-raised">
                    <span className="bg-accent" style={{ width: `${local}%` }} />
                    <span className="bg-warn" style={{ width: `${stage2}%` }} />
                  </div>
                  <p className="text-xs text-muted">{tf('Local %d%% · Stage 2 %d%% · %s', local, stage2, latency(provider))}</p>
                </div>
              );
            })}
          </div>
        </>
      ))}
    </section>
  );
}
