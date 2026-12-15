import { useEffect, useRef, useState } from 'react';
import { t, tf } from '../../l10n';

type LoginStatus =
  | { kind: 'connecting' }
  | { kind: 'ready' }
  | { kind: 'exited'; code: number }
  | { kind: 'failed'; message?: string }
  | { kind: 'ended' };

/** The daemon-owned sign-in terminal for one saved profile, in a modal. */
export function ProfileLoginDialog({
  profileId,
  onClose,
  onSignedIn,
}: {
  profileId: string;
  onClose: () => void;
  onSignedIn: () => void;
}) {
  const [status, setStatus] = useState<LoginStatus>({ kind: 'connecting' });
  const [src, setSrc] = useState<string | null>(null);
  const frame = useRef<HTMLIFrameElement>(null);
  const signedIn = useRef(onSignedIn);
  signedIn.current = onSignedIn;

  useEffect(() => {
    // Start the frame only after the listener is attached, so its first
    // messages cannot arrive before anyone hears them.
    setStatus({ kind: 'connecting' });
    setSrc(`/login-terminal.html?profile=${encodeURIComponent(profileId)}`);
    const onMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin || event.source !== frame.current?.contentWindow) return;
      const data = event.data as { source?: unknown; event?: unknown; code?: unknown; message?: unknown } | null;
      if (data?.source !== 'mj-login-terminal') return;
      if (data.event === 'ready') {
        setStatus({ kind: 'ready' });
      } else if (data.event === 'exited' && typeof data.code === 'number') {
        setStatus({ kind: 'exited', code: data.code });
        if (data.code === 0) signedIn.current();
      } else if (data.event === 'failed') {
        setStatus({ kind: 'failed', message: typeof data.message === 'string' && data.message ? data.message : undefined });
      } else if (data.event === 'ended') {
        setStatus({ kind: 'ended' });
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [profileId]);

  const close = () => {
    frame.current?.contentWindow?.postMessage({ source: 'mj-login-terminal-host', command: 'close' }, window.location.origin);
    onClose();
  };

  let done = false;
  let statusText: string;
  let tone = 'text-muted';
  switch (status.kind) {
    case 'connecting':
      statusText = t('Connecting to the daemon…');
      break;
    case 'ready':
      statusText = t('Sign in on the daemon. Browser localhost callbacks may need that computer.');
      break;
    case 'exited':
      done = true;
      if (status.code === 0) {
        statusText = t('Signed in. Close this window to return to Settings.');
        tone = 'text-ok';
      } else {
        statusText = tf('Login exited with code %d.', status.code);
        tone = 'text-danger';
      }
      break;
    case 'failed':
      done = true;
      statusText = status.message || t('The sign-in terminal could not be opened.');
      tone = 'text-danger';
      break;
    case 'ended':
      done = true;
      statusText = t('The sign-in terminal ended before sign-in finished.');
      tone = 'text-danger';
      break;
  }

  return (
    <div className="fixed inset-0 z-[70] flex items-center justify-center bg-black/50 p-2 sm:p-6">
      <div
        role="dialog"
        aria-modal="true"
        aria-label={tf('Sign in · %s', profileId)}
        className="flex h-[min(85dvh,640px)] w-full max-w-3xl flex-col overflow-hidden rounded-xl border border-line bg-surface shadow-2xl"
      >
        <header className="flex shrink-0 items-center gap-3 border-b border-line px-4 py-3">
          <h2 className="min-w-0 flex-1 truncate text-sm font-semibold">{tf('Sign in · %s', profileId)}</h2>
          <button
            type="button"
            onClick={close}
            className="h-9 rounded-lg border border-line px-3 text-xs font-medium text-fg hover:bg-raised"
          >
            {done ? t('Close') : t('Cancel')}
          </button>
        </header>
        <p role="status" className={`shrink-0 border-b border-line bg-bg px-4 py-2 text-xs ${tone}`}>
          {statusText}
        </p>
        <iframe
          ref={frame}
          title={tf('Sign in for %s', profileId)}
          src={src ?? undefined}
          className="min-h-0 w-full flex-1 border-0 bg-bg"
        />
      </div>
    </div>
  );
}
