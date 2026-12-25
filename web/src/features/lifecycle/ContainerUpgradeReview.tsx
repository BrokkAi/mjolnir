import { AlertTriangle, ArrowRight } from 'lucide-react';
import type { ContainerUpgradePreview, ControllerAction } from '../../api/types';
import { t, tf } from '../../l10n';

/** The action that starts the replacement a person confirmed after reading `preview`. */
export function upgradeContainerAction(preview: ContainerUpgradePreview): ControllerAction {
  return {
    action: 'upgrade-container',
    request: { selection: preview, acknowledge_writable_layer_loss: true },
  };
}

/** What a container replacement keeps and loses, and the person's acknowledgment of the loss. */
export function ContainerUpgradeReview({
  preview,
  acknowledged,
  onAcknowledge,
  disabled,
}: {
  preview: ContainerUpgradePreview;
  acknowledged: boolean;
  onAcknowledge: (acknowledged: boolean) => void;
  disabled?: boolean;
}) {
  return (
    <div className="flex flex-col gap-3">
      <div className="rounded-lg border border-line p-3">
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span className="font-mono text-xs text-muted">{preview.current_image}</span>
          <ArrowRight className="size-4 text-muted" aria-hidden />
          <span className="font-mono text-xs text-fg">{preview.target_image}</span>
        </div>
        <p className="mt-1 text-xs text-muted">
          {preview.target_image_id
            ? tf('Target image %s', preview.target_image_id)
            : t('The target image is not cached yet.')}
        </p>
      </div>
      <p className="flex items-start gap-2 rounded-lg bg-danger/10 p-3 text-sm text-danger">
        <AlertTriangle className="mt-0.5 size-4 shrink-0" aria-hidden />
        <span>{preview.warning}</span>
      </p>
      {preview.retained_mounts.length > 0 && (
        <div>
          <p className="text-xs font-semibold text-fg">{t('Retained mounts')}</p>
          <ul className="ml-4 list-disc break-all text-xs text-muted">
            {preview.retained_mounts.map(mount => (
              <li key={mount}>{mount}</li>
            ))}
          </ul>
        </div>
      )}
      {!preview.available && (
        <p className="rounded-lg bg-warn/10 p-2 text-xs text-warn" role="alert">
          {t('The server reports that this replacement is not currently available.')}
        </p>
      )}
      <label className="flex items-start gap-2 rounded-lg border border-danger/40 p-2.5 text-xs text-fg">
        <input
          type="checkbox"
          checked={acknowledged}
          disabled={disabled}
          onChange={event => onAcknowledge(event.target.checked)}
          className="mt-0.5 size-4 shrink-0"
        />
        <span>
          {t(
            "I understand that state in the container's writable layer, including manually installed packages, may be lost, and that a checkpoint does not preserve the whole environment.",
          )}
        </span>
      </label>
    </div>
  );
}
