import type { ViewerProfile, ViewerQuotaWindow } from '../../api/types';

export function quotaBarTone(remaining: number | undefined): string {
  return remaining === undefined ? 'bg-muted' : remaining <= 10 ? 'bg-danger' : remaining <= 25 ? 'bg-warn' : 'bg-accent';
}

function clampPercent(value: number): number {
  return Math.min(100, Math.max(0, value));
}

/**
 * The share of a quota window still available. Quota bars fill with the
 * remaining allowance, matching the terminal dashboard.
 */
export function quotaRemainingPercent(window: ViewerQuotaWindow): number | undefined {
  if (window.percent_used !== undefined) return clampPercent(100 - window.percent_used);
  if (window.fable_remaining_percent !== undefined) return clampPercent(window.fable_remaining_percent);
  return undefined;
}

export interface QuotaReading {
  label: string;
  remaining: number;
}

/** One status-bar quota indicator. Profiles sharing an account identity collapse into one. */
export interface QuotaBar {
  key: string;
  /** Stable name for the indicator, taken from the first profile in the group. */
  label: string;
  /** Every profile whose quota this bar represents. */
  profiles: string[];
  readings: QuotaReading[];
  /** The tightest window reading. */
  remaining: number;
}

/** Quota indicators for the desktop status bar, one per shared quota. */
export function quotaBars(profiles: readonly ViewerProfile[]): QuotaBar[] {
  const bars: QuotaBar[] = [];
  const byIdentity = new Map<string, { bar: QuotaBar; refreshed: number }>();
  for (const profile of profiles) {
    const readings = (profile.quota?.windows ?? []).flatMap(window => {
      const remaining = quotaRemainingPercent(window);
      return remaining === undefined ? [] : [{ label: window.label, remaining }];
    });
    if (readings.length === 0) continue;
    const remaining = Math.min(...readings.map(reading => reading.remaining));
    const refreshed = profile.quota?.refreshed_at_epoch_seconds ?? 0;
    const identity = profile.quota?.account_identity_hash;
    const shared = identity ? byIdentity.get(identity) : undefined;
    if (shared) {
      shared.bar.profiles.push(profile.id);
      // Keep the first profile's name stable, but show the freshest reading.
      if (refreshed > shared.refreshed) {
        shared.bar.readings = readings;
        shared.bar.remaining = remaining;
        shared.refreshed = refreshed;
      }
      continue;
    }
    const bar: QuotaBar = { key: profile.id, label: profile.id, profiles: [profile.id], readings, remaining };
    bars.push(bar);
    if (identity) byIdentity.set(identity, { bar, refreshed });
  }
  return bars;
}
