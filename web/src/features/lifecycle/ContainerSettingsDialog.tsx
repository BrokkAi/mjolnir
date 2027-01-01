import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
import { AlertTriangle, LoaderCircle, Plus, Trash2 } from 'lucide-react';
import { useState } from 'react';
import {
  normalizeMountAccess,
  serializeAdditionalMount,
  type ContainerUpgradePreview,
  type MountAccess,
  type ViewerSession,
  type ViewerTarget,
} from '../../api/types';
import { t, tf, tn } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { containerSizeOf, hostTotals, readSizeEdit, sizeFields } from '../containerSize';
import { displayGiBLimit } from '../gib';
import {
  activeMounts,
  DirectoriesLeftOut,
  MountDraftEditor,
  mountDrafts,
} from '../new-session/MountsEditor';
import { ContainerUpgradeReview, upgradeContainerAction } from './ContainerUpgradeReview';
import { DialogButton, ModalFrame } from './ModalFrame';

const ACCESS_LABEL: Record<MountAccess, () => string> = {
  ro: () => t('Read only'),
  cow: () => t('Copy on write'),
  rw: () => t('Read/write'),
};

export function ContainerSettingsDialog({
  session,
  target,
  onClose,
}: {
  session: ViewerSession;
  target: ViewerTarget | undefined;
  onClose: () => void;
}) {
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const pushToast = useUiStore(state => state.pushToast);
  const recordedSize = containerSizeOf(session.resource_allocation);
  const [sizeEdit, setSizeEdit] = useState(() => sizeFields(session.target_id, recordedSize));
  const [drafts, setDrafts] = useState(() =>
    mountDrafts((session.additional_mounts ?? []).map(normalizeMountAccess)),
  );
  const removeOnly = !target?.offers_attached_directories;
  const mounts = activeMounts(drafts, removeOnly);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [preview, setPreview] = useState<ContainerUpgradePreview | null>(null);
  const [acknowledge, setAcknowledge] = useState(false);

  const limits = hostTotals(target);
  const isContainerTarget = target?.resource_allocation_kind === 'container';
  const upgradeInFlight = Boolean(session.operation?.cancellable);

  const updateMount = (index: number, patch: Partial<{ source: string; destination: string; access: MountAccess }>) => {
    setDrafts(current =>
      current.map((draft, at) =>
        at === index ? { ...draft, mount: { ...draft.mount, ...patch } } : draft,
      ),
    );
  };

  const saveSettings = async () => {
    if (busy) return;
    setError(null);
    if (!sizeEdit.cpu !== !sizeEdit.memory) {
      setError(t('Enter both CPUs and memory, or leave both empty for the target default.'));
      return;
    }
    const typedSize = sizeEdit.cpu ? readSizeEdit(sizeEdit, target, recordedSize) : undefined;
    if (typedSize?.error) {
      setError(typedSize.error);
      return;
    }
    if (mounts.some(mount => !mount.source.trim() || !mount.destination.trim())) {
      setError(t('Every attached directory needs a source and a destination.'));
      return;
    }
    setBusy(true);
    try {
      const result = await dispatchAction({
        action: 'set-container-settings',
        session_id: session.id,
        resource_allocation: typedSize?.size ? { kind: 'container', ...typedSize.size } : null,
        mounts: mounts.map(serializeAdditionalMount),
      });
      if (result.preview) {
        setPreview(result.preview);
        setAcknowledge(false);
        setBusy(false);
        return;
      }
      pushToast('success', t('Container settings saved.'));
      onClose();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
      setBusy(false);
    }
  };

  const upgrade = async () => {
    if (!preview || !acknowledge || busy) return;
    setBusy(true);
    setError(null);
    try {
      await dispatchAction(upgradeContainerAction(preview));
      pushToast('success', t('Container replacement pending.'));
      onClose();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
      setBusy(false);
    }
  };

  const cancelUpgrade = async () => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await dispatchAction({ action: 'cancel-container-upgrade', session_id: session.id });
      pushToast('info', t('Container upgrade cancellation requested.'));
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  return (
    <ModalFrame
      title={t('Container settings')}
      subtitle={<ClippedSessionTitle row={session} />}
      onClose={onClose}
      wide
      footer={
        preview ? (
          <>
            <DialogButton onClick={() => setPreview(null)} disabled={busy}>
              {t('Back to settings')}
            </DialogButton>
            <DialogButton
              tone="danger"
              onClick={() => void upgrade()}
              disabled={busy || !acknowledge || !preview.available}
            >
              {busy && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
              {t('Upgrade container')}
            </DialogButton>
          </>
        ) : (
          <>
            <DialogButton onClick={onClose} disabled={busy}>
              {t('Cancel')}
            </DialogButton>
            <DialogButton tone="primary" onClick={() => void saveSettings()} disabled={busy}>
              {busy && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
              {t('Save container settings')}
            </DialogButton>
          </>
        )
      }
    >
      <div className="flex flex-col gap-3.5">
        {!isContainerTarget && target && (
          <p className="rounded-lg bg-warn/10 p-2 text-xs text-warn">
            {tf(
              'This target reports %s allocation rather than container sizing. Changing these fields may be refused by the server.',
              target.resource_allocation_kind,
            )}
          </p>
        )}

        {upgradeInFlight && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg bg-warn/10 p-2.5 text-xs text-warn">
            <span className="inline-flex items-center gap-1.5">
              <AlertTriangle className="size-3.5" aria-hidden />
              {t('A container upgrade is in progress.')}
            </span>
            <button
              type="button"
              onClick={() => void cancelUpgrade()}
              disabled={busy}
              className="h-8 rounded-lg border border-warn/40 px-2 text-xs font-semibold text-warn disabled:opacity-50"
            >
              {t('Cancel upgrade')}
            </button>
          </div>
        )}

        {preview ? (
          <ContainerUpgradeReview
            preview={preview}
            acknowledged={acknowledge}
            onAcknowledge={setAcknowledge}
            disabled={busy}
          />
        ) : (
          <>
            <div className="grid gap-2 sm:grid-cols-2">
              <label className="flex flex-col gap-1 text-xs">
                <span className="text-muted">{t('CPUs')}</span>
                <input
                  type="number"
                  min={1}
                  step={1}
                  inputMode="numeric"
                  aria-label={t('CPUs')}
                  value={sizeEdit.cpu}
                  onChange={event => setSizeEdit({ ...sizeEdit, cpu: event.target.value })}
                  className="h-10 rounded-lg border border-line bg-bg px-2.5 text-sm text-fg"
                />
              </label>
              <label className="flex flex-col gap-1 text-xs">
                <span className="text-muted">{t('Memory (GiB)')}</span>
                <input
                  type="number"
                  min={0}
                  step="any"
                  inputMode="decimal"
                  aria-label={t('Memory (GiB)')}
                  value={sizeEdit.memory}
                  onChange={event => setSizeEdit({ ...sizeEdit, memory: event.target.value })}
                  className="h-10 rounded-lg border border-line bg-bg px-2.5 text-sm text-fg"
                />
              </label>
            </div>
            <p className="text-xs text-muted">
              {limits
                ? tn(
                    limits.cpus,
                    'Host limit: %d CPU and %s GiB RAM per container.',
                    'Host limit: %d CPUs and %s GiB RAM per container.',
                    limits.cpus,
                    displayGiBLimit(limits.memory_bytes),
                  )
                : t('The target did not report container host limits.')}
              {target?.container_memory_hard_limit_reason
                ? ` ${target.container_memory_hard_limit_reason}`
                : ''}
            </p>

            {removeOnly ? (
              mounts.length > 0 && (
                <fieldset disabled={busy} className="flex min-w-0 flex-col gap-2">
                  <legend className="text-xs font-semibold uppercase tracking-wide text-muted">
                    {t('Attached directories')}
                  </legend>
                  <MountDraftEditor drafts={drafts} mounts={mounts} removeOnly onChange={setDrafts} />
                  <DirectoriesLeftOut sources={mounts.map(mount => mount.source)} />
                </fieldset>
              )
            ) : (
              <div className="flex flex-col gap-2">
                <div className="flex items-center justify-between gap-2">
                  <p className="text-xs font-semibold uppercase tracking-wide text-muted">
                    {t('Attached directories')}
                  </p>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() =>
                      setDrafts(current => [
                        ...current,
                        { mount: { source: '', destination: '', access: 'cow' } },
                      ])
                    }
                    className="inline-flex h-8 items-center gap-1 rounded-lg border border-line px-2 text-xs font-medium text-fg hover:bg-raised disabled:opacity-50"
                  >
                    <Plus className="size-3.5" aria-hidden /> {t('Add mount')}
                  </button>
                </div>
                <p className="text-xs text-muted">
                  {t("Source directories must exist on the selected target's host.")}
                </p>
                {mounts.length === 0 ? (
                  <p className="text-xs text-muted">{t('No additional directories are attached.')}</p>
                ) : (
                  <ul className="flex flex-col gap-2">
                    {mounts.map((mount, index) => (
                      <li
                        key={index}
                        className="flex flex-col gap-2 rounded-lg border border-line p-2.5"
                      >
                        <label className="flex flex-col gap-1 text-xs">
                          <span className="text-muted">{t('Source')}</span>
                          <input
                            type="text"
                            aria-label={tf('Mount %d source', index + 1)}
                            value={mount.source}
                            onChange={event => updateMount(index, { source: event.target.value })}
                            className="h-9 rounded-lg border border-line bg-bg px-2 font-mono text-xs text-fg"
                          />
                        </label>
                        <label className="flex flex-col gap-1 text-xs">
                          <span className="text-muted">{t('Destination')}</span>
                          <input
                            type="text"
                            aria-label={tf('Mount %d destination', index + 1)}
                            value={mount.destination}
                            onChange={event => updateMount(index, { destination: event.target.value })}
                            className="h-9 rounded-lg border border-line bg-bg px-2 font-mono text-xs text-fg"
                          />
                        </label>
                        <div className="flex items-end gap-2">
                          <label className="flex min-w-0 flex-1 flex-col gap-1 text-xs">
                            <span className="text-muted">{t('Access')}</span>
                            <select
                              aria-label={tf('Mount %d access', index + 1)}
                              value={mount.access}
                              onChange={event =>
                                updateMount(index, { access: event.target.value as MountAccess })
                              }
                              className="h-9 rounded-lg border border-line bg-bg px-2 text-xs text-fg"
                            >
                              {(['ro', 'cow', 'rw'] as const).map(access => (
                                <option key={access} value={access}>
                                  {ACCESS_LABEL[access]()}
                                </option>
                              ))}
                            </select>
                          </label>
                          <button
                            type="button"
                            aria-label={tf('Remove mount %d', index + 1)}
                            disabled={busy}
                            onClick={() =>
                              setDrafts(current => current.filter((_, mountIndex) => mountIndex !== index))
                            }
                            className="grid size-9 place-items-center rounded-lg border border-line text-muted hover:bg-raised hover:text-danger disabled:opacity-50"
                          >
                            <Trash2 className="size-3.5" aria-hidden />
                          </button>
                        </div>
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            )}

            <p className="text-xs text-muted">
              {t(
                'Size changes can take effect immediately. Changing mounts or removing limits may require your confirmation to replace the container. Some changes apply the next time a container is created.',
              )}
            </p>
          </>
        )}

        {error && (
          <p role="alert" className="rounded-lg bg-danger/10 p-2 text-sm text-danger">
            {error}
          </p>
        )}
      </div>
    </ModalFrame>
  );
}
