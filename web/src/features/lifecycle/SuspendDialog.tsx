import { AlertTriangle, CheckCircle2, ChevronRight, LoaderCircle, RefreshCw } from 'lucide-react';
import { useEffect, useState, type ReactNode } from 'react';
import { listSessionFiles, suspendPreflight } from '../../api/client';
import { checkoutLabel, checkoutPath } from '../../api/types';
import type {
  ControllerAction,
  ExistingCheckpointSummary,
  ListedEntry,
  SuspendPreflight,
  UntrackedItem,
  ViewerSession,
} from '../../api/types';
import { activeLocale, t, tc, tf, tn } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { DialogButton, ModalFrame } from './ModalFrame';

const INTERRUPT_REFUSAL_HINT = 'pass --interrupt';
export function isInterruptSuspendRefusal(message: string): boolean {
  return message.includes(INTERRUPT_REFUSAL_HINT);
}

/** The exact externally tagged `UntrackedConsent::Shown` items for a preflight. */
export function shownUntrackedItems(preflight: SuspendPreflight): UntrackedItem[] {
  const items: UntrackedItem[] = [];
  for (const entry of preflight.untracked) {
    items.push({
      Path: { checkout: entry.checkout, path: entry.path },
    });
  }
  for (const entry of preflight.nested_repositories) {
    items.push({
      NestedRepository: { checkout: entry.checkout, path: entry.path },
    });
  }
  for (const entry of preflight.untracked_stashes) {
    items.push({
      Stash: { checkout: entry.checkout, commit: entry.commit, message: entry.message },
    });
  }
  const seen = new Set<string>();
  for (const { checkout } of preflight.keep_dirs) {
    const key = JSON.stringify([checkout.repository_id, checkout.checkout_path]);
    if (!seen.has(key)) {
      seen.add(key);
      items.push({ KeepDir: { checkout } });
    }
  }
  return items;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '—';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  const shown = unit === 0 || value >= 10 ? Math.round(value) : Math.round(value * 10) / 10;
  return `${shown.toLocaleString(activeLocale(), { useGrouping: false })} ${units[unit]}`;
}

function pathList(paths: string[], empty: string) {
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

function KeepDirectories({ id, dirs }: { id: string; dirs: SuspendPreflight['keep_dirs'] }) {
  if (!dirs.length) return null;
  return (
    <div>
      <p className="text-xs text-warn">{t('Suspend deletes the keep directory without saving its contents.')}</p>
      <ul className="mt-1 max-h-[35dvh] overflow-auto rounded-lg border border-line p-1 text-xs text-fg">
        {dirs.map(dir => (
          <KeepDirectory key={dir.path} id={id} path={dir.path} title={dir.title}
            initiallyOpen={dirs.length === 1 || dir.session_id === id} />
        ))}
      </ul>
    </div>
  );
}

function KeepDirectory({ id, path, title, initiallyOpen = false, date }: {
  id: string;
  path: string;
  title: string;
  initiallyOpen?: boolean;
  date?: ReactNode;
}) {
  const [open, setOpen] = useState(initiallyOpen);
  return (
    <li>
      <button type="button" aria-expanded={open} onClick={() => setOpen(!open)}
        className="flex min-h-8 w-full items-center gap-1 rounded px-1 text-left font-medium hover:bg-raised">
        <ChevronRight aria-hidden className={`size-4 shrink-0 ${open ? 'rotate-90' : ''}`} />
        <span className="min-w-0 flex-1 break-all">{title}</span>
        {date}
      </button>
      {open && <KeepListing id={id} path={path} />}
    </li>
  );
}

function KeepListing({ id, path }: { id: string; path: string }) {
  const [entries, setEntries] = useState<ListedEntry[]>([]);
  const [total, setTotal] = useState(0);
  const [offset, setOffset] = useState(0);
  const [status, setStatus] = useState<'loading' | 'ready' | { error: string }>('loading');

  useEffect(() => {
    if (status !== 'loading') return;
    const controller = new AbortController();
    const { signal } = controller;
    listSessionFiles(id, path, 'newest', offset, offset === 0 ? 30 : 100, signal)
      .then(page => {
        if (signal.aborted) return;
        // A new file can shift a name onto the next page. Advance by the
        // raw page length, even when that name is already on screen.
        setEntries(previous => {
          const byName = new Map(previous.map(entry => [entry.name, entry]));
          for (const entry of page.entries) byName.set(entry.name, entry);
          return [...byName.values()];
        });
        setOffset(offset + page.entries.length);
        setTotal(page.total ?? 0);
        setStatus('ready');
      })
      .catch(error => {
        if (!signal.aborted) setStatus({ error: error instanceof Error ? error.message : String(error) });
      });
    return () => controller.abort();
  }, [id, path, offset, status]);

  const separator = path.startsWith('/') ? '/' : '\\';
  const remaining = total - entries.length;
  return (
    <ul className="ml-2 border-l border-line pl-1">
      {entries.map(entry => {
        const date = (
          <span className="shrink-0 font-normal text-muted">
            {entry.modified ? new Date(entry.modified).toLocaleDateString(activeLocale()) : '—'}
          </span>
        );
        return entry.kind === 'directory' ? (
          <KeepDirectory key={entry.name} id={id} path={path + separator + entry.name}
            title={entry.name + '/'} date={date} />
        ) : (
          <li key={entry.name} className="flex items-center gap-2 py-1 pl-6 pr-1">
            <span className="min-w-0 flex-1 break-all">{entry.name}</span>
            {entry.kind === 'file' && <span className="shrink-0 text-muted">{formatBytes(entry.size)}</span>}
            {date}
          </li>
        );
      })}
      {status === 'loading' && <li role="status" className="p-2 text-muted">{t('Loading…')}</li>}
      {status === 'ready' && entries.length === 0 && <li className="p-2 text-muted">{t('This directory is empty.')}</li>}
      {typeof status === 'object' && (
        <li className="break-all text-danger">
          {status.error}
          <button type="button" className="p-2 underline" onClick={() => setStatus('loading')}>{t('Retry')}</button>
        </li>
      )}
      {status === 'ready' && offset < total && (
        <li>
          <button type="button" className="p-2 underline" onClick={() => setStatus('loading')}>
            {tn(remaining, '… and %d more', '… and %d more', remaining)}
          </button>
        </li>
      )}
    </ul>
  );
}

function Section({
  title,
  tone = 'normal',
  children,
}: {
  title: string;
  tone?: 'normal' | 'warn' | 'danger';
  children: ReactNode;
}) {
  const color = tone === 'danger' ? 'text-danger' : tone === 'warn' ? 'text-warn' : 'text-muted';
  return (
    <section className="flex flex-col gap-1.5">
      <h3 className={`text-xs font-semibold uppercase tracking-wide ${color}`}>{title}</h3>
      {children}
    </section>
  );
}

export function SuspendDialog({
  session,
  onClose,
}: {
  session: ViewerSession;
  onClose: () => void;
}) {
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const pushToast = useUiStore(state => state.pushToast);
  const [preflight, setPreflight] = useState<SuspendPreflight | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [interruptActiveWork, setInterruptActiveWork] = useState(false);
  const [reloadKey, setReloadKey] = useState(0);
  const [withoutCheckpoint, setWithoutCheckpoint] = useState(false);
  const [historyOnly, setHistoryOnly] = useState(false);
  const [acknowledgeUntracked, setAcknowledgeUntracked] = useState(false);
  const [lastSubmittedInterrupt, setLastSubmittedInterrupt] = useState(false);
  const [acknowledgeOperations, setAcknowledgeOperations] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    let cancelled = false;
    setLoading(true);
    setAcknowledgeUntracked(false);
    setAcknowledgeOperations(false);
    setInterruptActiveWork(false);
    setError(null);
    setLastSubmittedInterrupt(false);
    suspendPreflight(
      session.id,
      { without_checkpoint: withoutCheckpoint, history_only: historyOnly },
      controller.signal,
    )
      .then(result => {
        if (cancelled) return;
        setPreflight(result);
        setInterruptActiveWork(false);
        setLastSubmittedInterrupt(false);
        setLoading(false);
      })
      .catch(failure => {
        if (cancelled || controller.signal.aborted) return;
        setError(failure instanceof Error ? failure.message : String(failure));
        setLoading(false);
      });
    return () => {
      cancelled = true;
      controller.abort();
    };
  }, [session.id, withoutCheckpoint, historyOnly, reloadKey]);

  const untrackedItems = preflight ? shownUntrackedItems(preflight) : [];
  const operations = preflight?.operations ?? [];
  const blockers = preflight?.blockers ?? [];
  const needsUntracked = untrackedItems.length > 0 && !preflight?.raw;
  const needsOperations = operations.length > 0;
  const blocked = blockers.length > 0 && !historyOnly;
  const confirmationMissing =
    (needsUntracked && !acknowledgeUntracked) || (needsOperations && !acknowledgeOperations);
  const canSubmit = Boolean(preflight) && !loading && !busy && !blocked && !confirmationMissing;

  const submit = async (options?: { interrupt?: boolean }) => {
    if (!canSubmit) return;
    const shouldInterrupt = Boolean(options?.interrupt || interruptActiveWork);
    setLastSubmittedInterrupt(shouldInterrupt);
    setBusy(true);
    setError(null);
    const action: Extract<ControllerAction, { action: 'suspend' }> = {
      action: 'suspend',
      session_id: session.id,
    };
    if (shouldInterrupt) action.interrupt = true;
    if (needsUntracked) action.discard_untracked = { Shown: untrackedItems };
    if (needsOperations) action.abort_operations = { Shown: operations };
    if (withoutCheckpoint) {
      action.without_checkpoint = true;
      action.confirm_no_checkpoint = true;
    }
    if (historyOnly) action.history_only = true;
    try {
      await dispatchAction(action);
      pushToast('success', t('Session suspension requested.'));
      onClose();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
      setBusy(false);
    }
  };

  return (
    <ModalFrame
      title={t('Suspend session')}
      subtitle={session.title}
      onClose={onClose}
      wide
      footer={
        <>
          <DialogButton onClick={onClose} disabled={busy}>
            {t('Cancel')}
          </DialogButton>
          <DialogButton tone="danger" onClick={() => void submit()} disabled={!canSubmit}>
            {busy && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
            {t('Suspend session')}
          </DialogButton>
        </>
      }
    >
      <div className="flex flex-col gap-3.5">
        <p className="text-sm text-muted">
          {t('Save a recovery copy and release the environment. You can resume this session later.')}
        </p>

        {loading && (
          <p role="status" className="flex items-center gap-2 text-sm text-muted">
            <LoaderCircle className="size-4 animate-spin" aria-hidden /> {t('Checking the workspace…')}
          </p>
        )}

        {error && (
          <div role="alert" className="flex flex-wrap items-center justify-between gap-2 rounded-lg bg-danger/10 p-2.5 text-sm text-danger">
            <span className="min-w-0 break-words">{error}</span>
            {!lastSubmittedInterrupt && isInterruptSuspendRefusal(error) && (
              <button type="button" disabled={!canSubmit} onClick={() => void submit({ interrupt: true })}
                className="inline-flex h-8 items-center rounded-lg border border-danger/40 px-2 text-xs font-medium">
                {t('Interrupt & suspend')}
              </button>
            )}
            <button
              type="button"
              onClick={() => setReloadKey(key => key + 1)}
              className="inline-flex h-8 items-center gap-1 rounded-lg border border-danger/40 px-2 text-xs font-medium"
            >
              <RefreshCw className="size-3.5" aria-hidden /> {t('Check again')}
            </button>
          </div>
        )}

        {preflight && (
          <>
            {preflight.raw && (
              <p className="rounded-lg bg-raised p-2 text-xs text-muted">
                {t(
                  'Raw checkout is kept in place; untracked files and unsupported Git state do not travel with the snapshot.',
                )}
              </p>
            )}

            {preflight.interrupting && (
              <p className="text-xs text-warn">
                {t(
                  'A turn was running when this check ran. Select "Interrupt active work" below to stop active work, or leave it unchecked to suspend only if idle.',
                )}
              </p>
            )}

            {preflight.existing_checkpoint && (
              <p className="flex items-center gap-1.5 rounded-lg bg-ok/10 p-2 text-xs text-ok">
                <CheckCircle2 className="size-3.5" aria-hidden />
                {existingCheckpointText(preflight.existing_checkpoint)}
              </p>
            )}

            {blockers.length > 0 && (
              <Section title={t('Cannot suspend until these blockers are resolved')} tone="danger">
                <ul className="flex flex-col gap-2">
                  {blockers.map((blocker, index) => (
                    <li key={`${blocker.kind}-${index}`} className="rounded-lg bg-danger/10 p-2.5">
                      <p className="text-xs font-semibold text-danger">
                        {blocker.kind.replaceAll('_', ' ')}
                      </p>
                      <div className="mt-1">{pathList(blocker.paths, t('No paths reported.'))}</div>
                      <p className="mt-1 text-xs text-muted">{tf('Fix: %s', blocker.remedy)}</p>
                    </li>
                  ))}
                </ul>
              </Section>
            )}

            {untrackedItems.length > 0 && (
              <Section
                title={
                  preflight.raw
                    ? tn(
                        untrackedItems.length,
                        '%d untracked item will stay in the raw checkout',
                        '%d untracked items will stay in the raw checkout',
                        untrackedItems.length,
                      )
                    : tn(
                        untrackedItems.length,
                        '%d untracked item will not be kept',
                        '%d untracked items will not be kept',
                        untrackedItems.length,
                      )
                }
                tone={preflight.raw ? 'normal' : 'danger'}
              >
                {needsUntracked && <p className="text-xs text-muted">{t('Ignored files are never kept.')}</p>}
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
                {!loading && <KeepDirectories id={session.id} dirs={preflight.keep_dirs} />}
                {needsUntracked && (
                  <label className="mt-1 flex items-start gap-2 rounded-lg bg-danger/5 p-2 text-xs text-fg">
                    <input
                      type="checkbox"
                      checked={acknowledgeUntracked}
                      disabled={busy || loading}
                      onChange={event => setAcknowledgeUntracked(event.target.checked)}
                      className="mt-0.5 size-4 shrink-0"
                    />
                    <span>
                      {t('I understand these untracked files, nested repositories, stashes and keep files will be discarded.')}
                    </span>
                  </label>
                )}
              </Section>
            )}

            {operations.length > 0 && (
              <Section title={t('In-progress Git operations will be aborted')} tone="danger">
                <p className="text-xs text-fg">
                  {tf(
                    '%s: conflict resolution is discarded.',
                    operations.map(operation => checkoutLabel(operation.checkout, operation.kind)).join(', '),
                  )}
                </p>
                <label className="flex items-start gap-2 rounded-lg bg-danger/5 p-2 text-xs text-fg">
                  <input
                    type="checkbox"
                    checked={acknowledgeOperations}
                    disabled={busy || loading}
                    onChange={event => setAcknowledgeOperations(event.target.checked)}
                    className="mt-0.5 size-4 shrink-0"
                  />
                  <span>{t('I understand these Git operations will be aborted.')}</span>
                </label>
              </Section>
            )}

            {preflight.children_not_handed_back.length > 0 && (
              <Section title={t('Sub-agents not handed back')} tone="warn">
                <p className="text-xs text-fg">
                  {tn(
                    preflight.children_not_handed_back.length,
                    '%d sub-agent has not handed back; suspending stops it.',
                    '%d sub-agents have not handed back; suspending stops them.',
                    preflight.children_not_handed_back.length,
                  )}
                </p>
                {pathList(preflight.children_not_handed_back, tc('file list', 'None'))}
              </Section>
            )}

            {preflight.owning_children_to_suspend !== undefined &&
              preflight.owning_children_to_suspend > 0 && (
                <p className="flex items-start gap-1.5 rounded-lg bg-warn/10 p-2 text-xs text-warn">
                  <AlertTriangle className="mt-0.5 size-3.5 shrink-0" aria-hidden />
                  {tn(
                    preflight.owning_children_to_suspend,
                    'Suspending also suspends %d child with their own environment and drops their untracked files.',
                    'Suspending also suspends %d children with their own environments and drops their untracked files.',
                    preflight.owning_children_to_suspend,
                  )}
                </p>
              )}

            {preflight.dry_run && (
              <p className="text-xs text-muted">
                {preflight.dry_run.git_delta_bytes !== undefined
                  ? tf(
                      'Estimated transfer: %d bytes of session state, %d bytes of keep directory, %d bytes of Git delta.',
                      preflight.dry_run.session_state_bytes ?? 0,
                      preflight.dry_run.keep_dir_bytes,
                      preflight.dry_run.git_delta_bytes,
                    )
                  : tf(
                      'Estimated transfer: %d bytes of session state, %d bytes of keep directory.',
                      preflight.dry_run.session_state_bytes ?? 0,
                      preflight.dry_run.keep_dir_bytes,
                    )}
              </p>
            )}

            <div className="flex flex-col gap-2 rounded-lg border border-line p-2.5">
              <p className="text-xs font-semibold text-fg">{t('Options')}</p>
              <label className="flex items-start gap-2 text-xs text-fg">
                <input type="checkbox" checked={interruptActiveWork} disabled={busy || loading} onChange={event => setInterruptActiveWork(event.target.checked)} className="mt-0.5 size-4 shrink-0" />
                <span>
                  {t('Interrupt active work')}
                  <span className="mt-0.5 block text-muted">
                    {t('Stop running turns, monitors, or queued work instead of refusing.')}
                  </span>
                </span>
              </label>
              <label className="flex items-start gap-2 text-xs text-fg">
                <input
                  type="checkbox"
                  checked={withoutCheckpoint}
                  disabled={busy}
                  onChange={event => {
                    setWithoutCheckpoint(event.target.checked);
                    if (event.target.checked) setHistoryOnly(false);
                  }}
                  className="mt-0.5 size-4 shrink-0"
                />
                <span>
                  {t('Suspend without a checkpoint')}
                  <span className="mt-0.5 block text-muted">
                    {t('No recovery copy is saved; only the session history can be resumed.')}
                  </span>
                </span>
              </label>
              <label className="flex items-start gap-2 text-xs text-fg">
                <input
                  type="checkbox"
                  checked={historyOnly}
                  disabled={busy}
                  onChange={event => {
                    setHistoryOnly(event.target.checked);
                    if (event.target.checked) setWithoutCheckpoint(false);
                  }}
                  className="mt-0.5 size-4 shrink-0"
                />
                <span>
                  {t('Suspend with history only')}
                  <span className="mt-0.5 block text-muted">
                    {t(
                      'Discard workspace Git changes and save the conversation history only. Resuming starts from a fresh checkout.',
                    )}
                  </span>
                </span>
              </label>
            </div>
          </>
        )}
      </div>
    </ModalFrame>
  );
}

function formatAge(seconds: number): string {
  if (seconds < 60) {
    const count = Math.max(1, Math.floor(seconds));
    return tn(count, '%ds ago', '%ds ago', count);
  }
  if (seconds < 3_600) {
    const count = Math.floor(seconds / 60);
    return tn(count, '%dm ago', '%dm ago', count);
  }
  if (seconds < 86_400) {
    const count = Math.floor(seconds / 3_600);
    return tn(count, '%dh ago', '%dh ago', count);
  }
  const count = Math.floor(seconds / 86_400);
  return tn(count, '%dd ago', '%dd ago', count);
}

function existingCheckpointText(checkpoint: ExistingCheckpointSummary): string {
  const { created_at: createdAt, age_seconds: age, verified } = checkpoint;
  if (createdAt && age !== undefined) {
    return verified
      ? tf('Existing checkpoint from %s (%s), verified.', createdAt, formatAge(age))
      : tf('Existing checkpoint from %s (%s), unverified.', createdAt, formatAge(age));
  }
  if (createdAt) {
    return verified
      ? tf('Existing checkpoint from %s, verified.', createdAt)
      : tf('Existing checkpoint from %s, unverified.', createdAt);
  }
  if (age !== undefined) {
    return verified
      ? tf('Existing checkpoint (%s), verified.', formatAge(age))
      : tf('Existing checkpoint (%s), unverified.', formatAge(age));
  }
  return verified ? t('Existing checkpoint, verified.') : t('Existing checkpoint, unverified.');
}
