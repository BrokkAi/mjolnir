import { LoaderCircle, WifiOff } from 'lucide-react';
import { t } from '../../l10n';
import { selectConnection, useSessionStore } from '../../stores/useSessionStore';

export function UpgradeBanner() {
  const warning = useSessionStore(state => state.meta?.staging_warning);
  return (
    <>
      <ConnectionBanner />
      {warning && (
        <p role="status" className="shrink-0 bg-warn/15 px-4 py-2 text-sm text-warn">
          {warning}
        </p>
      )}
    </>
  );
}

/**
 * Says why the app is not live. An upgrade handoff is reported as such: the
 * app waits and sends the same requests again once the new daemon answers.
 */
function ConnectionBanner() {
  const connection = useSessionStore(selectConnection);
  if (connection === 'upgrading') {
    return (
      <p role="status" className="flex shrink-0 items-center gap-2 bg-warn/15 px-4 py-2 text-sm text-warn">
        <LoaderCircle className="size-4 animate-spin" aria-hidden />
        {t('Mjolnir is upgrading. Your requests will go through when it is back.')}
      </p>
    );
  }
  if (connection === 'offline') {
    return (
      <p role="status" className="flex shrink-0 items-center gap-2 bg-danger/15 px-4 py-2 text-sm text-danger">
        <WifiOff className="size-4" aria-hidden />
        {t('Offline. Showing the last state received.')}
      </p>
    );
  }
  if (connection === 'reconnecting') {
    return (
      <p role="status" className="flex shrink-0 items-center gap-2 bg-warn/15 px-4 py-2 text-sm text-warn">
        <LoaderCircle className="size-4 animate-spin" aria-hidden />
        {t('Reconnecting…')}
      </p>
    );
  }
  return null;
}
