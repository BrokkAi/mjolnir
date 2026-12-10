import { useEffect, useMemo, useState } from 'react';
import { Copy, ExternalLink, LoaderCircle } from 'lucide-react';
import qrcode from 'qrcode-generator';
import { ApiError, getWebAccess } from '@/api/client';
import type { WebViewerAccess } from '@/api/types';
import { describeError } from '@/features/conversation/format';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { bridge } from './bridge';
import { Button } from './ui';

const QUIET_ZONE = 4;
const DOCS = 'https://mjolnir.brokk.ai/web-viewer/#reach-it-through-tailscale';

/** A QR code as one SVG path. It is always dark on white: a themed code does not scan reliably. */
function QrCode({ text }: { text: string }) {
  const { size, path } = useMemo(() => {
    const code = qrcode(0, 'M');
    code.addData(text);
    code.make();
    const count = code.getModuleCount();
    let d = '';
    for (let row = 0; row < count; row += 1) {
      for (let column = 0; column < count; column += 1) {
        if (code.isDark(row, column)) d += `M${column + QUIET_ZONE} ${row + QUIET_ZONE}h1v1h-1z`;
      }
    }
    return { size: count + QUIET_ZONE * 2, path: d };
  }, [text]);
  return (
    <svg role="img" aria-label={t('QR code that signs a phone in to the Web UI')} viewBox={`0 0 ${size} ${size}`} shapeRendering="crispEdges" className="size-56 rounded-md">
      <rect width={size} height={size} fill="#ffffff" />
      <path d={path} fill="#000000" />
    </svg>
  );
}

/** What a copy button copies, and what it says about it. */
const COPIED = {
  address: { button: () => t('Copy the address'), done: () => t('Copied the address.'), failed: () => t('Could not copy the address.') },
  code: { button: () => t('Copy the code'), done: () => t('Copied the code.'), failed: () => t('Could not copy the code.') },
};

function copy(text: string, what: keyof typeof COPIED): void {
  void navigator.clipboard.writeText(text).then(
    () => useUiStore.getState().pushToast('success', COPIED[what].done()),
    () => useUiStore.getState().pushToast('error', COPIED[what].failed()),
  );
}

function openInBrowser(url: string): void {
  if (bridge) void bridge.openExternal(url);
  else window.open(url, '_blank', 'noopener');
}

function Detail({ label, value, what }: { label: string; value: string; what: keyof typeof COPIED }) {
  return (
    <div className="flex items-center gap-2">
      <span className="w-16 shrink-0 text-[11px] uppercase tracking-wide text-muted">{label}</span>
      <code className="min-w-0 flex-1 select-text truncate rounded bg-raised px-2 py-1 font-mono text-[12px]">{value}</code>
      <button type="button" aria-label={COPIED[what].button()} title={t('Copy')} onClick={() => copy(value, what)} className="text-muted hover:text-fg">
        <Copy size={14} />
      </button>
    </div>
  );
}

function Access({ access }: { access: WebViewerAccess }) {
  if (access === 'Starting') {
    return <p className="flex items-center gap-2 text-muted"><LoaderCircle size={14} className="animate-spin" aria-hidden /> {t('The Web UI is starting…')}</p>;
  }
  if ('Failed' in access) {
    return <p role="alert" className="select-text whitespace-pre-wrap text-danger">{tf('The Web UI could not start on %s: %s', access.Failed.address, access.Failed.message)}</p>;
  }
  if ('Unavailable' in access) {
    return <p role="alert" className="select-text whitespace-pre-wrap text-danger">{access.Unavailable}</p>;
  }
  const { viewer_url: url, viewer_code: code, qr_login_url: login, fallback_reason: reason } = access.Ready;
  if (login) {
    return (
      <div className="flex gap-4">
        <QrCode text={login} />
        <div className="flex min-w-0 flex-1 flex-col gap-3">
          <p>{t("Point your phone's camera at the code. It opens the Web UI already signed in: the same sessions, live, with notifications.")}</p>
          <p className="text-[12px] text-muted">{t('Or open the address on any device and type the code.')}</p>
          <Detail label={t('Address')} value={url} what="address" />
          <Detail label={t('Code')} value={code} what="code" />
          <p className="text-[12px] text-warn">{t('Anyone who scans this can run your sessions. Do not share a screenshot of it.')}</p>
        </div>
      </div>
    );
  }
  return (
    <div className="flex flex-col gap-3">
      <p>{t('The Web UI is running, but only this computer can reach it. A phone needs it served over HTTPS at an address it can reach.')}</p>
      {reason && <p className="select-text whitespace-pre-wrap rounded border border-line bg-bg p-2 text-[12px] text-muted">{reason}</p>}
      <p className="text-[12px] text-muted">
        {t('The quickest way is Tailscale: with MagicDNS and HTTPS certificates turned on for your tailnet, Mjolnir serves the Web UI to your other devices by itself, and this window shows a code to scan.')}
      </p>
      <div><Button primary onClick={() => openInBrowser(DOCS)}><ExternalLink size={13} aria-hidden /> {t('How to set it up')}</Button></div>
      <p className="mt-1 text-[12px] text-muted">{t('On this computer:')}</p>
      <Detail label={t('Address')} value={url} what="address" />
      <Detail label={t('Code')} value={code} what="code" />
      <div><Button onClick={() => openInBrowser(url)}><ExternalLink size={13} aria-hidden /> {t('Open in the browser')}</Button></div>
    </div>
  );
}

/** How to open these sessions on a phone: the Web UI's QR sign-in, address and code. */
export function PhoneDialog({ onClose }: { onClose: () => void }) {
  const [access, setAccess] = useState<WebViewerAccess | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    const load = () => {
      getWebAccess(controller.signal).then(
        next => {
          setAccess(next);
          // "Starting" resolves by itself within moments; ask again until it has.
          if (next === 'Starting') timer = window.setTimeout(load, 1000);
        },
        failure => {
          if (controller.signal.aborted) return;
          setError(failure instanceof ApiError && failure.status === 404 ? t('This daemon is too old to show its phone sign-in here. Update Mjolnir on its machine, or run `mj daemon status` there for the address and code.') : describeError(failure));
        },
      );
    };
    load();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, []);
  useEffect(() => {
    // Captured at the window so Escape closes this dialog and nothing under it.
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.stopPropagation();
      onClose();
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, [onClose]);
  return (
    <div className="fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[10vh]" onMouseDown={onClose}>
      <div
        role="dialog"
        aria-label={t('Open on your phone')}
        // Focused so keys typed while it is open do not reach the message box behind it.
        tabIndex={-1}
        ref={node => node?.focus()}
        className="h-fit w-[620px] rounded-lg border border-line bg-surface p-4 shadow-2xl outline-none"
        onMouseDown={event => event.stopPropagation()}
      >
        <h2 className="text-[15px] font-semibold">{t('Open on your phone')}</h2>
        <div className="mt-3">
          {error ? (
            <p role="alert" className="select-text whitespace-pre-wrap text-danger">{error}</p>
          ) : access ? (
            <Access access={access} />
          ) : (
            <p className="flex items-center gap-2 text-muted"><LoaderCircle size={14} className="animate-spin" aria-hidden /> {t('Asking the daemon…')}</p>
          )}
        </div>
        <div className="mt-4 flex justify-end"><Button onClick={onClose}>{t('Close')}</Button></div>
      </div>
    </div>
  );
}
