import { useState } from 'react';
import { LoaderCircle } from 'lucide-react';
import { ApiError, createProject } from '../../api/client';
import { GITHUB_REPOSITORY_EXISTS, type CreatedProject, type CreateProjectRequest } from '../../api/types';
import { t } from '../../l10n';

/**
 * Creates a GitHub repository for the new session. With `place`, the
 * repository is also cloned into that folder on the target's machine, and an
 * empty name means the folder's own name.
 */
export function NewRepositoryForm({
  place,
  onCreated,
}: {
  place?: { targetId: string; directory: string };
  onCreated: (created: CreatedProject, targetId?: string) => void;
}) {
  const [name, setName] = useState('');
  const [isPublic, setIsPublic] = useState(false);
  const [creating, setCreating] = useState(false);
  const [error, setError] = useState('');
  const [exists, setExists] = useState(false);

  const directory = place?.directory.trim() ?? '';
  const folderName = directory.split(/[\\/]/).filter(Boolean).pop() ?? '';
  const repository = name.trim() || folderName;

  const submit = async (useExisting: boolean) => {
    const request: CreateProjectRequest = { repository, public: isPublic, use_existing: useExisting };
    if (place) {
      request.target_id = place.targetId;
      request.directory = directory;
    }
    setCreating(true);
    setError('');
    setExists(false);
    try {
      onCreated(await createProject(request), place?.targetId);
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
      setExists(failure instanceof ApiError && failure.code === GITHUB_REPOSITORY_EXISTS);
    } finally {
      setCreating(false);
    }
  };

  return (
    <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
      <label className="flex min-w-0 flex-col gap-1 text-xs text-muted">
        <span>{t('GitHub repository name')}</span>
        <input
          value={name}
          disabled={creating}
          onChange={event => {
            setName(event.target.value);
            setExists(false);
            setError('');
          }}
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
      {error && <p className="text-sm text-danger" role="alert">{error}</p>}
      <div className="flex flex-wrap gap-2">
        <button
          type="button"
          disabled={creating || !repository || (place !== undefined && !directory)}
          onClick={() => void submit(false)}
          className="inline-flex min-h-9 items-center gap-1.5 rounded-md bg-accent px-3 text-sm font-medium text-accent-fg disabled:opacity-50"
        >
          {creating && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
          {t('Create project')}
        </button>
        {exists && (
          <button
            type="button"
            onClick={() => void submit(true)}
            className="inline-flex min-h-9 items-center rounded-md border border-line px-3 text-sm text-fg hover:bg-surface"
          >
            {t('Use the existing repository')}
          </button>
        )}
      </div>
    </div>
  );
}
