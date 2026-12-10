import { t } from '../l10n';

/**
 * Said wherever runtimes are listed when this computer has no container
 * engine (the daemon's `no_container_engine`): the standard container
 * runtimes are left out of the list without a line of their own, so nothing
 * else says a container is one install away.
 */
export function NoContainerEngine() {
  return (
    <p role="note" className="mt-1 max-w-prose text-xs text-muted">
      {t('No container engine was found on this computer. Install Podman or Docker to run sessions in a container here; its runtime is then listed.')}
    </p>
  );
}
