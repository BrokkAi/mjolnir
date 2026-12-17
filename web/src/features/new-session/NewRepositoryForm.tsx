import { useState } from 'react';
import { LoaderCircle } from 'lucide-react';
import type { CreateProjectRequest } from '../../api/types';
import { t } from '../../l10n';

/** A creation that failed, kept with what was asked for. */
export interface FailedCreation {
  request: CreateProjectRequest;
  message: string;
  /** The repository is on GitHub all the same. */
  exists: boolean;
}

/**
 * Asks for a GitHub repository for the new session. With `place`, the
 * repository is also cloned into that folder on the target's machine, and an
 * empty name means the folder's own name.
 */
export function NewRepositoryForm({
  place,
  creating,
  failure,
  onSubmit,
}: {
  place?: { targetId: string; directory: string };
  creating: boolean;
  failure: FailedCreation | null;
  onSubmit: (request: CreateProjectRequest) => void;
}) {
  const [name, setName] = useState(failure?.request.repository ?? '');
  const [isPublic, setIsPublic] = useState(failure?.request.public ?? false);

  const directory = place?.directory.trim() ?? '';
  const folderName = directory.split(/[\\/]/).filter(Boolean).pop() ?? '';
  const repository = name.trim() || folderName;
  // A failure speaks only of the repository and the folder it was about.
  const current =
    failure &&
    failure.request.repository === repository &&
    failure.request.target_id === place?.targetId &&
    (failure.request.directory ?? '') === directory
      ? failure
      : null;

  const submit = (useExisting: boolean) =>
    onSubmit({
      repository,
      public: isPublic,
      use_existing: useExisting,
      ...(place ? { target_id: place.targetId, directory } : {}),
    });

  return (
    <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
      <label className="flex min-w-0 flex-col gap-1 text-xs text-muted">
        <span>{t('GitHub repository name')}</span>
        <input
          value={name}
          disabled={creating}
          onChange={event => setName(event.target.value)}
          placeholder={folderName || t('name or owner/name')}
          spellCheck={false}
          autoCapitalize="none"
          autoComplete="off"
          className="min-w-0 rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg placeholder:text-muted/70"
        />
      </label>
      <p className="text-xs text-muted">
        {place
          ? t('Creates the repository with a README and clones it into the project directory.')
          : t('Creates the repository with a README and uses it for this session.')}
      </p>
      <label className="flex items-center gap-2 text-sm text-fg">
        <input
          type="checkbox"
          checked={isPublic}
          disabled={creating}
          onChange={event => setIsPublic(event.target.checked)}
        />
        {t('Public (anyone can see it; otherwise private)')}
      </label>
      {current && <p className="text-sm text-danger" role="alert">{current.message}</p>}
      <div className="flex flex-wrap gap-2">
        <button
          type="button"
          disabled={creating || !repository || (place !== undefined && !directory)}
          onClick={() => submit(false)}
          className="inline-flex min-h-9 items-center gap-1.5 rounded-md bg-accent px-3 text-sm font-medium text-accent-fg disabled:opacity-50"
        >
          {creating && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
          {t('Create project')}
        </button>
        {current?.exists && (
          <button
            type="button"
            disabled={creating}
            onClick={() => submit(true)}
            className="inline-flex min-h-9 items-center rounded-md border border-line px-3 text-sm text-fg hover:bg-surface"
          >
            {t('Use the existing repository')}
          </button>
        )}
      </div>
    </div>
  );
}
