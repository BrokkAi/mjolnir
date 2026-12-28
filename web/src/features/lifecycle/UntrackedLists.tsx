import { checkoutLabel, checkoutPath, type SuspendBlocker, type SuspendPreflight } from '../../api/types';
import { t, tc, tf, tn } from '../../l10n';
import { visiblePath, visibleText } from '../../visibleText';

/** Counts what will be lost. A checkout's keep directory counts once, however many agents wrote in it. */
export function countUntracked(preflight: SuspendPreflight): number {
  return preflight.untracked.length + preflight.nested_repositories.length + preflight.untracked_stashes.length +
    new Set(preflight.keep_dirs.map(({ checkout }) => JSON.stringify([checkout.repository_id, checkout.checkout_path]))).size;
}

/** Says which Git operations stay in a raw checkout, while tracked changes are saved. */
export function operationsLeftBehind({ raw, operations }: SuspendPreflight): string | null {
  if (!raw || operations.length === 0) return null;
  return tf(
    'In-progress Git operation (%s) stays in the raw checkout and does not travel with the session.',
    operations.map(operation => checkoutLabel(operation.checkout, operation.kind)).join(', '),
  );
}

/**
 * `paths` are already drawn with `visiblePath`; the list keeps their spaces.
 * Without `limit` every path is listed.
 */
export function pathList(paths: string[], empty: string, limit = Infinity) {
  if (paths.length === 0) return <p className="text-xs text-muted">{empty}</p>;
  const shown = paths.slice(0, limit);
  return (
    <div className="flex flex-col gap-1">
      <ul className="ml-4 list-disc whitespace-pre-wrap break-all text-xs text-fg">
        {shown.map((path, index) => (
          <li key={`${path}-${index}`}>{path}</li>
        ))}
      </ul>
      {paths.length > shown.length && (
        <p className="text-xs text-muted">
          {tn(paths.length - shown.length, 'and %d more', 'and %d more', paths.length - shown.length)}
        </p>
      )}
    </div>
  );
}

/** What a preflight found that Git does not track, by kind. The caller lists the keep directories. */
export function UntrackedLists({ preflight }: { preflight: SuspendPreflight }) {
  return (
    <>
      {preflight.untracked.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Files')}</p>
          {pathList(
            preflight.untracked.map(entry => visiblePath(checkoutPath(entry.checkout, entry.path))),
            tc('file list', 'None'),
            20,
          )}
        </div>
      )}
      {preflight.nested_repositories.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Nested repositories')}</p>
          {pathList(
            preflight.nested_repositories.map(entry => tf('%s (nested repository)', visiblePath(checkoutPath(entry.checkout, entry.path)))),
            tc('file list', 'None'),
            20,
          )}
        </div>
      )}
      {preflight.untracked_stashes.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Untracked stashes')}</p>
          {pathList(
            preflight.untracked_stashes.map(entry =>
              checkoutLabel(entry.checkout, tf('stash %s (%s)', entry.commit.slice(0, 8), visibleText(entry.message))),
            ),
            tc('file list', 'None'),
            20,
          )}
        </div>
      )}
    </>
  );
}

/** What stops a Suspend or a Move, each blocker with its paths and its fix. */
export function BlockerList({ blockers }: { blockers: SuspendBlocker[] }) {
  return (
    <ul className="flex flex-col gap-2">
      {blockers.map((blocker, index) => (
        <li key={`${blocker.kind}-${index}`} className="rounded-lg bg-danger/10 p-2.5">
          <p className="text-xs font-semibold text-danger">
            {blocker.kind.replaceAll('_', ' ')}
          </p>
          <div className="mt-1">{pathList(blocker.paths.map(visiblePath), t('No paths reported.'))}</div>
          <p className="mt-1 whitespace-pre-wrap break-words text-xs text-muted">{tf('Fix: %s', visibleText(blocker.remedy))}</p>
        </li>
      ))}
    </ul>
  );
}
