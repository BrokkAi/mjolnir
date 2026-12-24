import { checkoutLabel, checkoutPath, type SuspendPreflight } from '../../api/types';
import { t, tc, tf, tn } from '../../l10n';

/** Counts what will be lost. A checkout's keep directory counts once, however many agents wrote in it. */
export function countUntracked(preflight: SuspendPreflight): number {
  return preflight.untracked.length + preflight.nested_repositories.length + preflight.untracked_stashes.length +
    new Set(preflight.keep_dirs.map(({ checkout }) => JSON.stringify([checkout.repository_id, checkout.checkout_path]))).size;
}

/** Says which Git operations stay in a raw checkout, where the capture leaves out the tracked changes. */
export function operationsLeftBehind({ raw, operations }: SuspendPreflight): string | null {
  if (!raw || operations.length === 0) return null;
  return tf(
    'In-progress Git operation (%s) stays in the raw checkout. Uncommitted changes to tracked files there do not travel with the session.',
    operations.map(operation => checkoutLabel(operation.checkout, operation.kind)).join(', '),
  );
}

export function pathList(paths: string[], empty: string) {
  if (paths.length === 0) return <p className="text-xs text-muted">{empty}</p>;
  const shown = paths.slice(0, 20);
  return (
    <div className="flex flex-col gap-1">
      <ul className="ml-4 list-disc break-all text-xs text-fg">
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
            preflight.untracked.map(checkoutPath),
            tc('file list', 'None'),
          )}
        </div>
      )}
      {preflight.nested_repositories.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Nested repositories')}</p>
          {pathList(
            preflight.nested_repositories.map(entry => tf('%s (nested repository)', checkoutPath(entry))),
            tc('file list', 'None'),
          )}
        </div>
      )}
      {preflight.untracked_stashes.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Untracked stashes')}</p>
          {pathList(
            preflight.untracked_stashes.map(entry =>
              checkoutLabel(entry.checkout, tf('stash %s (%s)', entry.commit.slice(0, 8), entry.message)),
            ),
            tc('file list', 'None'),
          )}
        </div>
      )}
    </>
  );
}
