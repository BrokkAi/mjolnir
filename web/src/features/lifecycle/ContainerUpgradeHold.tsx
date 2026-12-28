import type { SessionRow } from '../../api/types';
import { t } from '../../l10n';
import { useLifecycleModal } from './useLifecycleModal';

export { hasRecoveryHold } from '../../api/types';

export function containerUpgradeInProgress(row: Pick<SessionRow, 'verdict'>): boolean {
  return row.verdict?.container_upgrade === 'committed' && row.verdict.transition != null;
}

/** Why Resume is unavailable, and what can go on; null when there is no hold. */
export function recoveryHoldText(row: Pick<SessionRow, 'verdict'>): string | null {
  if (row.verdict?.failed_destroy) {
    return t('Destroy failed. This session cannot be resumed. Choose Destroy to finish cleanup.');
  }
  switch (row.verdict?.container_upgrade) {
    case 'held':
      return t(
        'Cleanup of this session began while its container upgrade was kept, so it cannot be resumed, restarted, moved or upgraded. Only Destroy can go on.',
      );
    case 'committed':
      if (containerUpgradeInProgress(row)) return t('A container upgrade is in progress.');
      return t(
        "This session's container upgrade stopped after it committed, and its source and storage are kept. Retry the upgrade or destroy the session; it cannot be resumed.",
      );
    default:
      return null;
  }
}

/** The hold text, with the controls the daemon offers for it when `actions` is set. */
export function RecoveryHoldNotice({
  session,
  actions = false,
}: {
  session: SessionRow;
  actions?: boolean;
}) {
  const text = recoveryHoldText(session);
  if (text === null) return null;
  const openModal = useLifecycleModal.getState().openModal;
  const retry = session.capabilities?.retry_container_upgrade === true;
  const destroy = session.capabilities?.destroy === true;
  return (
    <div
      data-testid="container-upgrade-hold"
      className="flex flex-col items-start gap-2 rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn"
    >
      <p>{text}</p>
      {actions && !containerUpgradeInProgress(session) && (retry || destroy) && (
        <div className="flex flex-wrap gap-2">
          {retry && (
            <button
              type="button"
              onClick={() => openModal({ kind: 'retry-container-upgrade', sessionId: session.id })}
              className="min-h-10 rounded-lg border border-line bg-bg px-3 text-sm font-semibold text-fg hover:bg-raised"
            >
              {t('Retry container upgrade…')}
            </button>
          )}
          {destroy && (
            <button
              type="button"
              onClick={() => openModal({ kind: 'destroy', sessionId: session.id })}
              className="min-h-10 rounded-lg border border-danger/40 bg-bg px-3 text-sm font-semibold text-danger hover:bg-raised"
            >
              {t('Destroy…')}
            </button>
          )}
        </div>
      )}
    </div>
  );
}
