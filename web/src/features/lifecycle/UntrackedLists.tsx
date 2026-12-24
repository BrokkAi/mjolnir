import type { SuspendPreflight } from '../../api/types';
import { t, tc, tf, tn } from '../../l10n';

const UNREADABLE_IDENTITY_PREFIX = 'unreadable:';

export function unreadable(identity: string): boolean {
  return identity.startsWith(UNREADABLE_IDENTITY_PREFIX);
}

export function untrackedCount(preflight: SuspendPreflight): number {
  return preflight.untracked.length + preflight.nested_repositories.length +
    preflight.untracked_stashes.length + preflight.keep_dir_entries.length;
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

/** What a preflight found that Git does not track, by kind. */
export function UntrackedLists({ preflight }: { preflight: SuspendPreflight }) {
  return (
    <>
      {preflight.untracked.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Files')}</p>
          {pathList(
            preflight.untracked.map(entry =>
              unreadable(entry.identity) ? tf('%s (unreadable)', entry.path) : entry.path,
            ),
            tc('file list', 'None'),
          )}
        </div>
      )}
      {preflight.nested_repositories.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Nested repositories')}</p>
          {pathList(
            preflight.nested_repositories.map(entry =>
              unreadable(entry.identity)
                ? tf('%s (nested repository, unreadable)', entry.path)
                : tf('%s (nested repository)', entry.path),
            ),
            tc('file list', 'None'),
          )}
        </div>
      )}
      {preflight.untracked_stashes.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Untracked stashes')}</p>
          {pathList(
            preflight.untracked_stashes.map(entry =>
              tf('stash %s (%s)', entry.commit.slice(0, 8), entry.message),
            ),
            tc('file list', 'None'),
          )}
        </div>
      )}
      {preflight.keep_dir_entries.length > 0 && (
        <div>
          <p className="text-xs font-medium text-fg">{t('Keep directory files')}</p>
          {pathList(
            preflight.keep_dir_entries.map(entry => {
              const path = `.mj/keep/${entry.path}`;
              return unreadable(entry.identity) ? tf('%s (unreadable)', path) : path;
            }),
            tc('file list', 'None'),
          )}
        </div>
      )}
    </>
  );
}
