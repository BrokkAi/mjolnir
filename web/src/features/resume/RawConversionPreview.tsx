import type { RawConversionPreview as RawConversionPreviewData } from '../../api/types';
import { activeLocale, t, tf, tn } from '../../l10n';
import { visiblePath } from '../../visibleText';

/** Rounds to the nearest shown digit, or down when the size is a minimum. */
export function formatBytes(bytes: number | undefined, down = false): string {
  const value = Number(bytes ?? 0);
  if (!Number.isFinite(value) || value < 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let scaled = value;
  let unit = 0;
  while (scaled >= 1024 && unit < units.length - 1) {
    scaled /= 1024;
    unit += 1;
  }
  const digits = scaled < 10 && unit > 0 ? 1 : 0;
  if (down) scaled = Math.floor(scaled * 10 ** digits) / 10 ** digits;
  const number = (digits ? scaled : Math.round(scaled)).toLocaleString(activeLocale(), {
    minimumFractionDigits: digits,
    maximumFractionDigits: digits,
    useGrouping: false,
  });
  return `${number} ${units[unit]}`;
}

/** What converting a local checkout into an isolated workspace will do. */
export function RawConversionPreview({ preview }: { preview: RawConversionPreviewData }) {
  // Names keep their spaces and show every character (#2850): the elements that hold them use `whitespace-pre-wrap`.
  const fetchUrl = visiblePath(preview.fetch_url);
  const push = preview.push_urls.length ? preview.push_urls.map(visiblePath).join(', ') : fetchUrl;
  const checkout = visiblePath(preview.checkout);
  const dirty = preview.staged_files + preview.unstaged_files + preview.untracked_files;
  return (
    <div className="flex flex-col gap-2 rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm">
      <p className="font-medium text-warn">{t('This local checkout will move into an isolated workspace.')}</p>
      <p className="whitespace-pre-wrap break-words text-fg">
        {preview.branch
          ? tf(
              'Clone %s (default branch %s) into %s on branch %s; push to %s.',
              fetchUrl,
              visiblePath(preview.default_branch),
              visiblePath(preview.destination),
              visiblePath(preview.branch),
              push,
            )
          : tf(
              'Clone %s (default branch %s) into %s on a detached head; push to %s.',
              fetchUrl,
              visiblePath(preview.default_branch),
              visiblePath(preview.destination),
              push,
            )}
      </p>
      {preview.capture_description ? <p className="text-xs text-warn">{preview.capture_description}</p> : <>
      <dl className="grid grid-cols-2 gap-x-3 gap-y-1 text-xs">
        <dt className="text-muted">{t('Checkout')}</dt>
        <dd className="whitespace-pre-wrap break-all font-mono text-fg">{checkout}</dd>
        <dt className="text-muted">{t('Branch')}</dt>
        <dd className="whitespace-pre-wrap break-all font-mono text-fg">{preview.branch ? visiblePath(preview.branch) : t('detached')}</dd>
        <dt className="text-muted">{t('Unpushed commits')}</dt>
        <dd className={preview.unpushed_commits > 0 ? 'text-warn' : 'text-fg'}>{preview.unpushed_commits}</dd>
        <dt className="text-muted">{t('Working tree')}</dt>
        <dd className={dirty > 0 ? 'text-warn' : 'text-fg'}>
          {tf(
            '%d staged · %d unstaged · %d untracked (%s)',
            preview.staged_files,
            preview.unstaged_files,
            preview.untracked_files,
            formatBytes(preview.untracked_bytes),
          )}
        </dd>
        <dt className="text-muted">{t('Host checkout retained')}</dt>
        <dd className="text-fg">{preview.host_checkout_retained ? t('Yes') : t('No')}</dd>
      </dl>
      {preview.unpushed_commits > 0 && (
        <p className="text-xs text-warn">
          {tn(
            preview.unpushed_commits,
            '%d commit travels in the checkpoint. Push first when the history is large.',
            '%d commits travel in the checkpoint. Push first when the history is large.',
            preview.unpushed_commits,
          )}
        </p>
      )}
      {preview.staged_files + preview.unstaged_files > 0 && (
        <p className="text-xs text-warn">{t('Staged and unstaged changes are copied into the container.')}</p>
      )}
      {preview.untracked_files > 0 && (
        <p className="text-xs text-warn">
          {preview.host_checkout_retained
            ? t('Untracked files are not copied. They stay in the original checkout.')
            : t('Untracked files are not copied and will be lost.')}
        </p>
      )}
      {dirty > 0 && (
        <p className="text-xs text-warn">
          {t('Ignored files such as build output, .env, and node_modules are not copied.')}
        </p>
      )}
      {preview.host_checkout_retained && (
        <p className="whitespace-pre-wrap break-words text-xs text-muted">
          {tf(
            '%s stays on this machine but stops tracking this session. Push the branch or move the session back to bring changes home.',
            checkout,
          )}
        </p>
      )}
      </>}
    </div>
  );
}
