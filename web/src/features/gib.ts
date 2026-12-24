import { activeLocale } from '../l10n';

export const GIB = 1024 ** 3;

/** Bytes as an exact GiB number for an input field: `parseGiB` reads the same bytes back. 4.5 GiB -> "4.5". */
export function formatGiB(bytes: number): string {
  const value = Number(bytes);
  if (!Number.isFinite(value) || value <= 0) return '0';
  // A whole number of bytes needs at most 30 decimals.
  return (value / GIB).toFixed(30).replace(/\.?0+$/, '');
}

/** Bytes as GiB for reading: at most four decimals, with the active language's decimal mark. */
export function displayGiB(bytes: number): string {
  return Number(formatGiB(bytes)).toLocaleString(activeLocale(), {
    maximumFractionDigits: 4,
    useGrouping: false,
  });
}

/** `displayGiB` for a limit, rounded down so that the amount shown is accepted when typed. */
export function displayGiBLimit(bytes: number): string {
  return displayGiB((Math.floor((bytes / GIB) * 1e4) / 1e4) * GIB);
}

/** The GiB amount in a number field, in bytes; `null` when it is not a positive amount. */
export function parseGiB(text: string): number | null {
  const bytes = Math.round(Number(text) * GIB);
  return Number.isSafeInteger(bytes) && bytes > 0 ? bytes : null;
}
