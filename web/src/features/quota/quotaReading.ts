import type { ViewerQuotaWindow } from '../../api/types';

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
