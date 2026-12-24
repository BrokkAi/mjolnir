// Web Push, owned by the browser tab.
//
// The durable device intent lives in IndexedDB behind `/push-sync.js`
// (`globalThis.MjPush`), which the service worker also imports. That script is
// loaded on demand from this same origin, so the strict `script-src 'self'`
// CSP still holds and a browser without Push support never pays for it.

import { useCallback, useEffect, useRef, useState } from 'react';
import { dispatchAction, getPushStatus } from '../../api/client';
import { activeLanguage, t, tf } from '../../l10n';

interface MjPushState {
  enabled: boolean;
  endpoints: string[];
  dismissed?: boolean;
}

interface MjPushApi {
  state: () => Promise<MjPushState>;
  dismiss: () => Promise<void>;
  /** `language` is what the daemon words this device's notifications in; the service worker, which cannot know it, leaves it as it was. */
  reconcile: (registration: ServiceWorkerRegistration, oldEndpoint?: string, language?: string) => Promise<boolean>;
  setEnabled: (enabled: boolean, registration: ServiceWorkerRegistration, language: string) => Promise<boolean>;
}

type PermissionState = NotificationPermission | 'unsupported';

export interface WebPushController {
  supported: boolean;
  loading: boolean;
  busy: boolean;
  enabled: boolean;
  subscribed: boolean;
  bannerDismissed: boolean;
  permission: PermissionState;
  statusText: string;
  error: string | null;
  enable: () => Promise<void>;
  disable: () => Promise<void>;
  test: () => Promise<void>;
  dismissBanner: () => Promise<void>;
  refresh: () => Promise<void>;
}

function currentMjPush(): MjPushApi | undefined {
  return (globalThis as { MjPush?: MjPushApi }).MjPush;
}

let scriptRequest: Promise<MjPushApi> | null = null;

function loadMjPush(): Promise<MjPushApi> {
  const existing = currentMjPush();
  if (existing) return Promise.resolve(existing);
  if (scriptRequest) return scriptRequest;
  const request = new Promise<MjPushApi>((resolve, reject) => {
    if (typeof document === 'undefined') {
      reject(new Error(t('Notifications are unavailable in this browser.')));
      return;
    }
    const script = document.createElement('script');
    script.src = '/push-sync.js';
    script.async = true;
    script.onload = () => {
      const api = currentMjPush();
      if (api) resolve(api);
      else reject(new Error(t('Notification support did not initialize. Reload and try again.')));
    };
    script.onerror = () => reject(new Error(t('Could not load notification support. Reload and try again.')));
    document.head.append(script);
  }).catch(error => {
    scriptRequest = null;
    throw error;
  });
  scriptRequest = request;
  return request;
}

export function isDesktopApp(): boolean {
  return typeof window !== 'undefined' &&
    (Boolean((window as { mjDesktop?: unknown }).mjDesktop) || window.location?.protocol === 'mj:');
}

/** Whether this browser can subscribe at all. */
export function pushSupported(): boolean {
  if (typeof window === 'undefined' || isDesktopApp()) return false;
  return Boolean(
    window.isSecureContext &&
      'Notification' in window &&
      'serviceWorker' in navigator &&
      'PushManager' in window,
  );
}

function permissionState(): PermissionState {
  return typeof Notification === 'undefined' ? 'unsupported' : Notification.permission;
}

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

async function activeRegistration(): Promise<ServiceWorkerRegistration> {
  const registration = await navigator.serviceWorker.getRegistration();
  if (!registration?.active) {
    throw new Error(t('The app is still preparing notifications. Reload and try again.'));
  }
  return registration;
}

let pendingReconcile: { language: string; done: Promise<void> } | null = null;

/**
 * Finish durable push intent that an earlier session left behind (an enable or
 * disable whose server call failed, a renewed endpoint). Sends no request when
 * the browser cannot do Push, has no service worker, or has nothing pending:
 * the pending check reads IndexedDB only. An enabled device also reports the
 * language this page is shown in, so a call after it changes runs again. Never
 * throws.
 */
export function reconcilePendingPush(): Promise<void> {
  const language = activeLanguage();
  if (pendingReconcile) {
    return pendingReconcile.language === language ? pendingReconcile.done : pendingReconcile.done.then(reconcilePendingPush);
  }
  const done = (async () => {
    if (!pushSupported()) return;
    const registration = await navigator.serviceWorker.getRegistration();
    if (!registration) return;
    const api = await loadMjPush();
    const state = await api.state();
    if (state.enabled !== true && !(state.endpoints?.length > 0)) return;
    await api.reconcile(registration, undefined, language);
  })()
    .catch(error => console.warn('Could not reconcile notification state', messageOf(error)))
    .finally(() => {
      pendingReconcile = null;
    });
  pendingReconcile = { language, done };
  return done;
}

const BANNER_DISMISSED_KEY = 'mj.web.push_banner_dismissed';

function readBannerDismissed(): boolean {
  try {
    return localStorage.getItem(BANNER_DISMISSED_KEY) === 'true';
  } catch {
    return false;
  }
}

export function useWebPush(): WebPushController {
  const supported = pushSupported();
  const [loading, setLoading] = useState(supported);
  const [busy, setBusy] = useState(false);
  const [enabled, setEnabled] = useState(false);
  const [subscribed, setSubscribed] = useState(false);
  const [bannerDismissed, setBannerDismissed] = useState(readBannerDismissed);
  const [permission, setPermission] = useState<PermissionState>(() => permissionState());
  const [statusText, setStatusText] = useState(() =>
    supported
      ? t('Checking notifications…')
      : t('Notifications need a supported browser and HTTPS. On iOS, add Mjolnir to the Home Screen.'),
  );
  const [error, setError] = useState<string | null>(null);
  const mounted = useRef(true);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const refresh = useCallback(async () => {
    if (!pushSupported()) {
      setLoading(false);
      setPermission(permissionState());
      setStatusText(t('Notifications need a supported browser and HTTPS. On iOS, add Mjolnir to the Home Screen.'));
      return;
    }
    setPermission(permissionState());
    try {
      const api = await loadMjPush();
      const local = await api.state();
      const registration = await navigator.serviceWorker.getRegistration();
      const subscription = registration?.active
        ? await registration.pushManager.getSubscription()
        : null;
      const status = subscription
        ? await getPushStatus(subscription.endpoint)
        : null;
      if (!mounted.current) return;
      setEnabled(local.enabled === true);
      setBannerDismissed(previous => previous || local.dismissed === true || readBannerDismissed());
      setSubscribed(status?.subscribed === true);
      setPermission(permissionState());
      setError(status?.error ?? null);
      if (status?.error) setStatusText(tf('Notification delivery: %s', status.error));
      else if (status?.subscribed) setStatusText(t('Enabled on this device'));
      else if (permissionState() === 'denied') {
        setStatusText(t('Notifications are blocked in this browser’s site settings.'));
      } else {
        setStatusText(tf('Not enabled (permission: %s)', permissionState()));
      }
    } catch (failure) {
      if (mounted.current) {
        setError(messageOf(failure));
        setStatusText(t('Notifications are unavailable on this device.'));
      }
    } finally {
      if (mounted.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const enable = useCallback(async () => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      // Ask inside the tap gesture: iOS rejects a permission request that
      // happens after an await.
      const permissionResult = await Notification.requestPermission();
      setPermission(permissionResult);
      if (permissionResult !== 'granted') {
        throw new Error(
          t('Notification permission was not granted. Allow it in this browser’s site settings to enable notifications.'),
        );
      }
      const api = await loadMjPush();
      const registration = await activeRegistration();
      await api.setEnabled(true, registration, activeLanguage());
      await refresh();
    } catch (failure) {
      if (mounted.current) setError(messageOf(failure));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }, [busy, refresh]);

  const disable = useCallback(async () => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const api = await loadMjPush();
      const registration = await activeRegistration();
      await api.setEnabled(false, registration, activeLanguage());
      await refresh();
    } catch (failure) {
      if (mounted.current) setError(messageOf(failure));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }, [busy, refresh]);

  const test = useCallback(async () => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const registration = await activeRegistration();
      const subscription = await registration.pushManager.getSubscription();
      if (!subscription) throw new Error(t('Enable notifications first.'));
      await dispatchAction({ action: 'push-test', endpoint: subscription.endpoint });
      if (mounted.current) setStatusText(t('Test notification requested.'));
    } catch (failure) {
      if (mounted.current) setError(messageOf(failure));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }, [busy]);

  const dismissBanner = useCallback(async () => {
    setBannerDismissed(true);
    try {
      localStorage.setItem(BANNER_DISMISSED_KEY, 'true');
    } catch {
      // Storage can be unavailable in private browsing.
    }
    if (!pushSupported()) return;
    try {
      const api = await loadMjPush();
      await api.dismiss();
    } catch (failure) {
      console.warn('Could not persist notification dismissal', messageOf(failure));
    }
  }, []);

  return {
    supported,
    loading,
    busy,
    enabled,
    subscribed,
    bannerDismissed,
    permission,
    statusText,
    error,
    enable,
    disable,
    test,
    dismissBanner,
    refresh,
  };
}
