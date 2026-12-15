// Compact status and controls for this device's Web Push subscription.
// It is embedded in the Priority header and can be dismissed.

import { Bell, BellOff, BellRing, X } from 'lucide-react';
import { t } from '../../l10n';
import { isDesktopApp, useWebPush } from './useWebPush';

export interface PushBannerProps {
  className?: string;
  variant?: 'banner' | 'settings';
}

export function PushBanner({ className = '', variant = 'banner' }: PushBannerProps) {
  const push = useWebPush();
  if (isDesktopApp()) return null;
  const healthy = push.enabled && push.subscribed && !push.error;
  const Icon = healthy ? BellRing : Bell;
  if (variant === 'banner' && (push.loading || healthy || push.bannerDismissed)) return null;
  return (
    <section
      aria-label={t('Push notifications')}
      className={`min-w-0 rounded-xl border border-line bg-raised px-3 py-2 ${className}`}
    >
      {variant === 'settings' && <h3 className="mb-2 text-sm font-semibold">{t('Push notifications')}</h3>}
      <div className="flex flex-wrap items-center gap-2">
        <span className={healthy ? 'text-ok' : 'text-muted'}>
          <Icon className="size-4" aria-hidden />
        </span>
        <span className="min-w-0 flex-1 basis-[12rem] break-words text-[13px] text-fg">
          {push.loading ? t('Checking notifications…') : push.statusText}
        </span>
        <div className="flex flex-wrap items-center gap-1.5">
          {push.supported && !healthy && push.permission !== 'denied' && (
            <button
              type="button"
              onClick={() => void push.enable()}
              disabled={push.busy}
              className="min-h-9 rounded-lg bg-accent px-3 text-xs font-semibold text-accent-fg disabled:opacity-50"
            >
              {push.enabled ? t('Retry') : t('Enable')}
            </button>
          )}
          {variant === 'settings' && push.supported && push.enabled && (
            <button
              type="button"
              onClick={() => void push.disable()}
              disabled={push.busy}
              className="inline-flex min-h-9 items-center gap-1 rounded-lg border border-line bg-surface px-3 text-xs font-semibold text-fg disabled:opacity-50"
            >
              <BellOff className="size-3.5" aria-hidden />
              {t('Disable')}
            </button>
          )}
          {variant === 'settings' && push.supported && push.subscribed && (
            <button
              type="button"
              onClick={() => void push.test()}
              disabled={push.busy || !push.subscribed}
              className="min-h-9 rounded-lg border border-line bg-surface px-3 text-xs font-semibold text-fg disabled:opacity-50"
            >
              {t('Send test')}
            </button>
          )}
          {variant === 'banner' && !healthy && (
            <button
              type="button"
              aria-label={t('Dismiss notification prompt')}
              onClick={() => void push.dismissBanner()}
              className="inline-flex size-11 items-center justify-center rounded-lg text-muted hover:text-fg"
            >
              <X className="size-4" aria-hidden />
            </button>
          )}
        </div>
      </div>
      {variant === 'banner' && !push.enabled && push.permission === 'default' && (
        <p className="mt-1 text-[12px] text-muted">
          {t('Get notified on this device when a session needs you.')}
        </p>
      )}
      {push.error && (
        <p role="alert" className="mt-1 break-words text-[12px] font-medium text-danger">
          {push.error}
        </p>
      )}
    </section>
  );
}
