import { LoaderCircle } from 'lucide-react';
import { useEffect, useState } from 'react';
import { getContainerUpgradePreview } from '../../api/client';
import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
import type { ContainerUpgradePreview, ViewerSession } from '../../api/types';
import { t, tf } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { RecoveryHoldNotice } from './ContainerUpgradeHold';
import { ContainerUpgradeReview, upgradeContainerAction } from './ContainerUpgradeReview';
import { DialogButton, ModalFrame } from './ModalFrame';

/**
 * Retries a container upgrade that committed and stopped. The daemon retains
 * the upgrade, so the dialog loads that preview and sends it back unchanged
 * with the person's acknowledgment; it plans nothing itself.
 */
export function RetryContainerUpgradeDialog({
  session,
  onClose,
}: {
  session: ViewerSession;
  onClose: () => void;
}) {
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const pushToast = useUiStore(state => state.pushToast);
  const [preview, setPreview] = useState<ContainerUpgradePreview | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [acknowledge, setAcknowledge] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const retry = session.capabilities.retry_container_upgrade === true;
  useEffect(() => {
    setError(null);
    setPreview(null);
    setLoadError(null);
    setAcknowledge(false);
    if (!retry) return;
    const controller = new AbortController();
    getContainerUpgradePreview(session.id, controller.signal).then(
      loaded => {
        if (!controller.signal.aborted) setPreview(loaded);
      },
      failure => {
        if (controller.signal.aborted) return;
        setLoadError(failure instanceof Error ? failure.message : String(failure));
      },
    );
    return () => controller.abort();
  }, [session.id, attempt, retry]);

  const upgrade = async () => {
    if (!retry || !preview || !acknowledge || busy) return;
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

  return (
    <ModalFrame
      title={t('Retry container upgrade')}
      subtitle={<ClippedSessionTitle row={session} />}
      onClose={onClose}
      wide
      footer={
        <>
          <DialogButton onClick={onClose} disabled={busy}>
            {t('Cancel')}
          </DialogButton>
          {loadError && (
            <DialogButton onClick={() => setAttempt(value => value + 1)}>{t('Retry')}</DialogButton>
          )}
          <DialogButton
            tone="danger"
            onClick={() => void upgrade()}
            disabled={!retry || busy || !preview || !acknowledge || !preview.available}
          >
            {busy && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
            {t('Retry upgrade')}
          </DialogButton>
        </>
      }
    >
      <div className="flex flex-col gap-3.5">
        {!retry ? (
          <RecoveryHoldNotice session={session} />
        ) : preview ? (
          <ContainerUpgradeReview
            preview={preview}
            acknowledged={acknowledge}
            onAcknowledge={setAcknowledge}
            disabled={busy}
          />
        ) : loadError ? (
          <p role="alert" className="rounded-lg bg-danger/10 p-2.5 text-sm text-danger">
            {tf('Could not load the container upgrade: %s', loadError)}
          </p>
        ) : (
          <p role="status" className="flex items-center gap-2 text-sm text-muted">
            <LoaderCircle className="size-4 animate-spin" aria-hidden /> {t('Loading the container upgrade…')}
          </p>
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
