import { activeLocale } from '../l10n';

export const GIB = 1024 ** 3;

/** Bytes as a GiB number without trailing zeros: 4 GiB -> "4", 4.5 GiB -> "4.5". */
export function formatGiB(bytes: number): string {
  const value = Number(bytes);
  if (!Number.isFinite(value) || value <= 0) return '0';
  return String(Number((value / GIB).toFixed(4)));
}

/** `formatGiB` for reading, with the active language's decimal mark; an input field keeps `formatGiB`. */
export function displayGiB(bytes: number): string {
  return Number(formatGiB(bytes)).toLocaleString(activeLocale(), {
    maximumFractionDigits: 4,
    useGrouping: false,
  });
}

/**
 * A decimal GiB amount typed by the user, in bytes; `null` when it is not a plain decimal. `total`, as
 * `formatGiB` shows it, reads back as `total` itself: its rounded text can be more than the host has.
 */
export function parseGiB(text: string, total?: number): number | null {
  if (total && text.trim() === formatGiB(total)) return total;
  const match = /^(\d+)(?:\.(\d*))?$/.exec(text.trim());
  if (!match) return null;
  const whole = Number(match[1]);
  const fractionText = (match[2] ?? '').slice(0, 9);
  const fraction = fractionText ? Number(fractionText) / 10 ** fractionText.length : 0;
  return Math.round((whole + fraction) * GIB);
}
