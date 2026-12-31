import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { LoaderCircle } from 'lucide-react';
import { preflightNew } from '../../api/client';
import type { PreflightNew, PreflightResume } from '../../api/types';
import { t, tf } from '../../l10n';
import { visiblePath } from '../../visibleText';
import { PathInput } from '../new-session/PathInput';

export type MissingDirectoryPreflight = Extract<PreflightResume, { kind: 'missing-directory' }>;

/** What Resume sends once a replacement directory has validated. */
export interface ReplacementDirectory {
  /** The directory the validator returned, not the text typed. */
  directory: string;
  /** True only when the person opted in. */
  restoreUncommittedEdits: boolean;
}

/** How long typing pauses before the directory is checked. */
const VALIDATION_DELAY_MS = 250;

/** Saved edits apply only into a committed Git checkout, which the validator reports by omitting `plain_directory`. */
function restoreOfferable(preflight: MissingDirectoryPreflight, validation: PreflightNew): boolean {
  return preflight.has_saved_uncommitted_edits === true && !validation.plain_directory;
}

type Validation =
  | { state: 'idle' }
  | { state: 'checking'; input: string }
  | { state: 'valid'; input: string; directory: string; result: PreflightNew }
  | { state: 'invalid'; input: string; message: string };

export interface MissingDirectoryResumeProps {
  preflight: MissingDirectoryPreflight;
  profileId: string;
  targetId: string;
  /** Called with the validated replacement, or null while there is none. */
  onChange: (replacement: ReplacementDirectory | null) => void;
}

/**
 * Asks for another existing directory on the target when a session's recorded
 * working directory is gone. The parent keys this on session, target and
 * profile, so a change of any of them starts from an empty field. Each check
 * of the typed text aborts the one before it, and a reply is used only while
 * it still answers the current text.
 */
export function MissingDirectoryResume({ preflight, profileId, targetId, onChange }: MissingDirectoryResumeProps) {
  const [input, setInput] = useState('');
  const [validation, setValidation] = useState<Validation>({ state: 'idle' });
  const [restore, setRestore] = useState(false);
  const sequence = useRef(0);
  const onChangeRef = useRef(onChange);
  onChangeRef.current = onChange;

  useEffect(() => {
    const typed = input.trim();
    const mine = ++sequence.current;
    setRestore(false);
    if (!typed) {
      setValidation({ state: 'idle' });
      return undefined;
    }
    setValidation({ state: 'checking', input: typed });
    const controller = new AbortController();
    const timer = window.setTimeout(() => {
      preflightNew(
        { profile_id: profileId, bundle_id: '', target_id: targetId, project_directory: typed },
        controller.signal,
      )
        .then(result => {
          if (controller.signal.aborted || sequence.current !== mine) return;
          if (!result.project_directory) throw new Error(t('The directory could not be checked.'));
          setValidation({ state: 'valid', input: typed, directory: result.project_directory, result });
        })
        .catch(error => {
          if (controller.signal.aborted || sequence.current !== mine) return;
          setValidation({
            state: 'invalid',
            input: typed,
            message: error instanceof Error ? error.message : String(error),
          });
        });
    }, VALIDATION_DELAY_MS);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [input, profileId, targetId]);

  const current = validation.state === 'valid' && validation.input === input.trim() ? validation : null;
  const offered = current !== null && restoreOfferable(preflight, current.result);
  const restoring = offered && restore;
  const directory = current?.directory;

  // A layout effect, so the parent holds the replacement that matches what this
  // renders before the browser paints or the person can click Resume; a passive
  // effect left a frame where Resume used the previous one.
  useLayoutEffect(() => {
    onChangeRef.current(directory === undefined ? null : { directory, restoreUncommittedEdits: restoring });
  }, [directory, restoring]);

  return (
    <div className="flex flex-col gap-2 rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-fg">
      <p className="font-medium">{t("This session's working directory no longer exists.")}</p>
      <p className="whitespace-pre-wrap break-words">
        {tf('Missing directory: %s', visiblePath(preflight.original_directory))}
      </p>
      <p className="break-words">{tf('Target: %s', preflight.target_id)}</p>
      <p className="text-xs text-muted">{t('Choose an existing directory on this target to resume in.')}</p>
      <PathInput
        id="resume-replacement-directory"
        label={t('Replacement directory')}
        value={input}
        onChange={setInput}
        targetId={targetId}
        kind="directories"
        placeholder="~/projects/app" // l10n-ignore: an example path, not words
        hint={t("The directory must exist on the selected target's host.")}
      />
      {validation.state === 'checking' && (
        <p className="flex items-center gap-2 text-xs text-muted" role="status">
          <LoaderCircle className="size-4 animate-spin" aria-hidden />
          {t('Checking the directory…')}
        </p>
      )}
      {validation.state === 'invalid' && validation.input === input.trim() && (
        <p className="text-sm text-danger" role="alert">
          {validation.message}
        </p>
      )}
      {current && (
        <p className="break-words text-sm text-ok" role="status">
          {tf('Resume will use %s.', visiblePath(current.directory))}
        </p>
      )}
      {current && preflight.has_saved_uncommitted_edits === true && !offered && (
        <p className="text-xs text-muted">{t('Saved edits can only be restored into a Git checkout.')}</p>
      )}
      {offered && (
        <label className="flex items-start gap-2">
          <input
            type="checkbox"
            checked={restore}
            onChange={event => setRestore(event.target.checked)}
            className="mt-0.5"
          />
          <span className="flex flex-col gap-0.5">
            <span>{t('Restore saved uncommitted edits')}</span>
            <span className="text-xs text-muted">
              {t(
                'Saved tracked edits may be available. Staging is not kept. Resume checks that they apply before writing anything, and refuses without changing the directory if they conflict.',
              )}
            </span>
          </span>
        </label>
      )}
    </div>
  );
}
