import { useEffect, useMemo, useReducer, useState } from 'react';
import { FileDiff, LoaderCircle, RotateCw } from 'lucide-react';
import { getSessionDiff } from '../../api/client';
import type { SessionDiff } from '../../api/types';
import { UnifiedDiffView } from './UnifiedDiffView';
import { OverlaySheet } from './OverlaySheet';
import { describeError } from './format';
import { t, tf, tn } from '../../l10n';
import { visiblePath } from '../../visibleText';

/**
 * The session's working-tree diff, filtered by file. The tracked file list is
 * the index: tapping a file asks the server for just that path, so a phone
 * never downloads a large repository diff it did not ask for.
 */

export interface SessionDiffSheetProps {
  sessionId: string;
  onClose: () => void;
}

type DiffRequest = { sessionId: string; paths?: string[] };

function useDiffRequest(request: DiffRequest | null, enabled = true) {
  const [result, setResult] = useState<{ request: DiffRequest; diff?: SessionDiff; error?: string }>();
  // Keep the session's index until a new one succeeds. A patch belongs
  // only to the request created from that index and the current selection.
  const keptIndex = request && !request.paths && request.sessionId === result?.request.sessionId ? result.diff : undefined;
  const current = result?.request === request;
  const pending = enabled && !current ? request : null;
  useEffect(() => {
    if (!pending) return;
    const abort = new AbortController();
    getSessionDiff(pending.sessionId, { paths: pending.paths }, abort.signal)
      .then(diff => {
        if (!abort.signal.aborted) setResult({ request: pending, diff });
      })
      .catch(failure => {
        if (!abort.signal.aborted) setResult({ request: pending, error: describeError(failure), diff: keptIndex });
      });
    return () => abort.abort();
  }, [pending, keptIndex]);
  return {
    diff: current ? result?.diff : keptIndex,
    loading: Boolean(pending),
    error: enabled && current ? result?.error : undefined,
  };
}

export function useSessionDiff(sessionId: string, wholeDiffLimit = 0) {
  const [reloadToken, refresh] = useReducer(value => value + 1, 0);
  const [selection, setSelection] = useState<{ sessionId: string; path: string } | null>(null);
  const summary = useMemo(() => ({ sessionId }), [sessionId, reloadToken]);
  const indexResult = useDiffRequest(summary);
  const index = indexResult.diff;
  const selectedPath = selection?.sessionId === sessionId && index?.tracked_files?.some(file => file.path === selection.path)
    ? selection.path : null;
  if (selection && !selectedPath) setSelection(null);
  const patchRequest = useMemo(() => {
    const files = index?.tracked_files ?? [];
    if (!selectedPath && files.length > wholeDiffLimit) return null;
    const paths = selectedPath ? [selectedPath] : files.filter(file => !file.binary).map(file => file.path);
    return paths.length ? { sessionId, paths } : null;
  }, [index, selectedPath, sessionId, wholeDiffLimit]);
  const patch = useDiffRequest(patchRequest, !indexResult.loading);
  return {
    index,
    // The response on screen: its text, commits and ancestry belong together,
    // because the list and a patch are read at different times.
    shown: patchRequest ? patch.diff : index,
    hasPatchRequest: Boolean(patchRequest),
    loading: indexResult.loading || patch.loading,
    error: patch.error ?? indexResult.error,
    selectedPath,
    setSelectedPath: (path: string | null) => setSelection(path ? { sessionId, path } : null),
    refresh,
  };
}

export function DiffWarning({ diff }: { diff: SessionDiff }) {
  if (diff.head_descends_from_base !== false) return null;
  return (
    <p className="rounded-md border border-warn/40 bg-warn/10 px-2.5 py-1.5 text-[12px] text-warn">
      {t('The head does not descend from the base commit.')}
    </p>
  );
}

export function pickFileLabel(count: number): string {
  return tn(count, '%d file changed. Pick one above to read its diff.', '%d files changed. Pick one above to read its diff.', count);
}

export function untrackedLabel(diff: SessionDiff) {
  const count = diff.untracked_files?.length ?? 0;
  return diff.untracked_total && diff.untracked_total > count
    ? tf('Untracked files (%d of %d)', count, diff.untracked_total)
    : tf('Untracked files (%d)', count);
}

export function SessionDiffSheet({ sessionId, onClose }: SessionDiffSheetProps) {
  const { index: diff, shown, hasPatchRequest, loading, error, selectedPath, setSelectedPath, refresh } = useSessionDiff(sessionId);
  const tracked = diff?.tracked_files ?? [];
  const untracked = diff?.untracked_files ?? [];
  const described = shown ?? diff;

  return (
    <OverlaySheet
      title={t('Session diff')}
      subtitle={selectedPath ? tf('Filtered to %s', visiblePath(selectedPath)) : t('Working tree changes')}
      onClose={onClose}
      testId="session-diff-sheet"
      footer={
        <div className="flex items-center justify-between gap-2 text-[11px] text-muted">
          <span>
            {described ? (
              <>
                <span className="font-mono">{described.base || t('base')}</span> →{' '}
                <span className="font-mono">{described.head || t('working tree')}</span>
              </>
            ) : (
              t('Loading…')
            )}
          </span>
          <button
            type="button"
            onClick={refresh}
            disabled={loading}
            className="inline-flex min-h-8 items-center gap-1.5 rounded-lg border border-line px-2 py-1 text-[11px] text-fg disabled:opacity-60"
          >
            <RotateCw className={`size-3.5 ${loading ? 'animate-spin' : ''}`} aria-hidden />
            {t('Refresh')}
          </button>
        </div>
      }
    >
      {loading && !diff && (
        <p className="flex items-center gap-2 py-6 text-sm text-muted" role="status">
          <LoaderCircle className="size-4 animate-spin" aria-hidden />
          {t('Loading diff…')}
        </p>
      )}
      {error && (
        <div className="rounded-lg border border-danger/40 bg-danger/10 p-3">
          <p role="alert" className="text-sm text-danger">
            {tf('Could not load the diff: %s', error)}
          </p>
          <button
            type="button"
            onClick={refresh}
            className="mt-2 inline-flex min-h-8 items-center gap-1.5 rounded-lg border border-line bg-surface px-2 py-1 text-xs text-fg"
          >
            <RotateCw className="size-3.5" aria-hidden />
            {t('Try again')}
          </button>
        </div>
      )}
      {diff && (
        <div className="space-y-4">
          <DiffWarning diff={shown ?? diff} />

          {tracked.length > 0 && (
            <section>
              <div className="mb-1 flex items-center justify-between gap-2">
                <h3 className="text-[11px] uppercase tracking-wide text-muted">
                  {tf('Tracked files (%d)', tracked.length)}
                </h3>
                {selectedPath && (
                  <button
                    type="button"
                    onClick={() => setSelectedPath(null)}
                    className="rounded border border-line px-2 py-0.5 text-[11px] text-muted hover:text-fg"
                  >
                    {t('Show all files')}
                  </button>
                )}
              </div>
              <ul className="divide-y divide-line/60 overflow-hidden rounded-lg border border-line">
                {tracked.map(file => {
                  const selected = file.path === selectedPath;
                  return (
                    <li key={file.path}>
                      <button
                        type="button"
                        onClick={() => setSelectedPath(selected ? null : file.path)}
                        aria-pressed={selected}
                        className={`flex min-h-9 w-full items-center gap-2 px-2.5 py-1 text-left text-[12.5px] ${
                          selected ? 'bg-accent/10' : 'hover:bg-raised/60'
                        }`}
                      >
                        <FileDiff className="size-3.5 shrink-0 text-muted" aria-hidden />
                        <span className="min-w-0 flex-1 overflow-hidden text-ellipsis whitespace-pre font-mono">{visiblePath(file.path)}</span>
                        {file.binary ? (
                          <span className="shrink-0 text-[10px] text-muted">{t('binary')}</span>
                        ) : (
                          <span className="shrink-0 space-x-1 tabular-nums">
                            <span className="text-ok">+{file.insertions ?? 0}</span>
                            <span className="text-danger">-{file.deletions ?? 0}</span>
                          </span>
                        )}
                      </button>
                    </li>
                  );
                })}
              </ul>
            </section>
          )}

          {untracked.length > 0 && (
            <section>
              <h3 className="mb-1 text-[11px] uppercase tracking-wide text-muted">
                {untrackedLabel(diff)}
              </h3>
              <ul className="space-y-1">
                {untracked.map(path => (
                  <li
                    key={path}
                    className="whitespace-pre-wrap break-all rounded-md border border-line bg-surface px-2 py-1 font-mono text-[11.5px] text-muted"
                  >
                    {visiblePath(path)}
                  </li>
                ))}
              </ul>
            </section>
          )}

          <section>
            <h3 className="mb-1 text-[11px] uppercase tracking-wide text-muted">{t('Diff')}</h3>
            {shown?.diff?.trim() ? (
              <UnifiedDiffView text={shown.diff} />
            ) : loading ? t('Loading diff…') : error ? null : (
              <p className="rounded-md border border-line bg-surface px-3 py-2 text-[13px] text-muted">
                {selectedPath
                  ? t('No tracked changes for this file.')
                  : !hasPatchRequest && tracked.length > 0 ? pickFileLabel(tracked.length) : t('No tracked changes.')}
              </p>
            )}
          </section>
        </div>
      )}
    </OverlaySheet>
  );
}
