// Small, pure formatters shared by the conversation surfaces.

import { activeLocale, t, tf } from '../../l10n';

/** Who a row is from, by the role the daemon names it with (`core.TranscriptRole`, and the live feed's `plan-proposal`). */
const ROLE_LABEL: Record<string, () => string> = {
  User: () => t('You'),
  user: () => t('You'),
  Agent: () => t('Assistant'),
  agent: () => t('Assistant'),
  Message: () => t('Message'),
  message: () => t('Message'),
  Thought: () => t('Thinking'),
  thought: () => t('Thinking'),
  Tool: () => t('Tool'),
  tool: () => t('Tool'),
  Terminal: () => t('Terminal'),
  terminal: () => t('Terminal'),
  Plan: () => t('Plan'),
  plan: () => t('Plan'),
  PlanProposal: () => t('Plan proposal'),
  plan_proposal: () => t('Plan proposal'),
  'plan-proposal': () => t('Plan proposal'),
  System: () => t('System'),
  system: () => t('System'),
};

/** A row's own label, or its role in the reader's language. */
export function roleLabel(row: { role: string; label?: string | null }): string {
  return row.label || ROLE_LABEL[row.role]?.() || row.role;
}

/** A number in the active language with `digits` decimals at most, or exactly when `exact`. */
export function formatNumber(value: number, digits: number, exact = false): string {
  return new Intl.NumberFormat(activeLocale(), {
    minimumFractionDigits: exact ? digits : 0,
    maximumFractionDigits: digits,
    useGrouping: false,
  }).format(value);
}

/** `850` → `0.9s`, `12_400` → `12s`, `63_000` → `1m 3s`. */
export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return '';
  if (ms < 1000) return tf('%ss', formatNumber(Math.round(ms / 100) / 10, 1));
  if (ms < 60_000) return tf('%ss', formatNumber(Math.round(ms / 1000), 0));
  const minutes = Math.floor(ms / 60_000);
  const seconds = Math.round((ms % 60_000) / 1000);
  return seconds ? tf('%dm %ds', minutes, seconds) : tf('%dm', minutes);
}

/** A size in each unit, smallest first. */
const BYTE_UNITS: readonly ((value: string) => string)[] = [
  value => tf('%s B', value),
  value => tf('%s KB', value),
  value => tf('%s MB', value),
  value => tf('%s GB', value),
  value => tf('%s TB', value),
];

/** `1536` → `1.5 KB`. */
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '';
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < BYTE_UNITS.length - 1) {
    value /= 1024;
    unit += 1;
  }
  const digits = unit === 0 || value >= 100 ? 0 : 1;
  return BYTE_UNITS[unit](formatNumber(value, digits, true));
}

/** How long before `now` a start time was, e.g. `2m 5s`; both are on the daemon's clock. */
export function formatSince(startedAtMs: number | null | undefined, now: number): string | null {
  if (startedAtMs === null || startedAtMs === undefined || !Number.isFinite(startedAtMs)) return null;
  return formatDuration(Math.max(0, now - startedAtMs));
}

export function describeError(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
