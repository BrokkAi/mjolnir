import { useEffect, useRef, useState } from 'react';
import { LoaderCircle, Trash2 } from 'lucide-react';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { DesktopModal } from './DesktopModal';
import { bridge, connectionName, type LocalStatus } from './bridge';
import { useConnectionState } from './connectionsStore';
import { Button, withElements } from './ui';

function RemoteConnectForm({ onCancel }: { onCancel?: () => void }) {
  const [name, setName] = useState('');
  const [url, setUrl] = useState('');
  const [error, setError] = useState<string | null>(null);
  const [connecting, setConnecting] = useState(false);
  const activeToken = useRef<string | null>(null);
  const mounted = useRef(true);
  const field = 'h-8 w-full rounded border border-line bg-bg px-2 text-[12px] outline-none focus:border-accent';

  function cancelPending() {
    if (!activeToken.current) return;
    bridge?.cancelConnect(activeToken.current);
    activeToken.current = null;
    if (mounted.current) setConnecting(false);
  }

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      cancelPending();
    };
  }, []);

  async function connect() {
    if (!bridge || !url.trim()) return;
    cancelPending();
    const token = crypto.randomUUID();
    activeToken.current = token;
    setError(null);
    setConnecting(true);
    try {
      const result = await bridge.connectRemote({ name: name.trim(), url: url.trim(), token });
      if (!mounted.current || activeToken.current !== token) return;
      activeToken.current = null;
      if (result.status === 'connected') return; // The window is reloading.
      setConnecting(false);
      if (result.status === 'error') setError(result.error);
    } catch (failure) {
      if (!mounted.current || activeToken.current !== token) return;
      activeToken.current = null;
      setConnecting(false);
      setError(failure instanceof Error ? failure.message : String(failure));
    }
  }
  return (
    <form className="text-left" onSubmit={event => { event.preventDefault(); void connect(); }}>
      <p className="text-[12px] text-muted">
        {withElements(
          t('On that machine, %s prints the web viewer address and the viewer code. The address must be reachable from here; the code is asked for when you connect.'),
          <code className="rounded bg-raised px-1">mj daemon status</code>, // l10n-ignore: the command a person types
        )}
      </p>
      <div className="mt-2 grid grid-cols-2 gap-2">
        <input className={field} autoFocus placeholder="https://host.tailnet.ts.net:3765" value={url} onChange={event => { cancelPending(); setError(null); setUrl(event.target.value); }} aria-label={t('Address')} /> {/* l10n-ignore: an example address, not words */}
        <input className={field} placeholder={t('Name (optional)')} disabled={connecting} value={name} onChange={event => setName(event.target.value)} aria-label={t('Name')} />
      </div>
      {error && <p role="alert" className="mt-2 select-text text-[12px] text-danger">{error}</p>}
      <div className="mt-3 flex justify-end gap-2">
        {!onCancel && connecting && <Button onClick={cancelPending}>{t('Cancel')}</Button>}
        {onCancel && <Button onClick={() => { cancelPending(); onCancel(); }}>{t('Close')}</Button>}
        <button
          type="submit"
          disabled={connecting || !url.trim()}
          className="inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border border-accent bg-accent px-2.5 text-[12px] font-medium text-accent-fg hover:opacity-90 disabled:opacity-50"
        >
          {connecting && <LoaderCircle size={13} className="animate-spin" aria-hidden />}
          {t('Connect')}
        </button>
      </div>
    </form>
  );
}

function SavedConnections({ remotesOnly = false, connected = true, onRetry }: {
  remotesOnly?: boolean;
  connected?: boolean;
  onRetry?: () => void;
}) {
  const state = useConnectionState();
  const items = state?.connections.filter(item => !remotesOnly || !item.local) ?? [];
  if (remotesOnly && items.length === 0) return null;
  return (
    <ul className="divide-y divide-line rounded border border-line text-left">
      {items.map(item => (
        <li key={item.id} className="flex items-center gap-2 px-3 py-2">
          <span className={`size-2 shrink-0 rounded-full ${connected && item.id === state?.activeId ? 'bg-ok' : 'border border-muted'}`} aria-hidden />
          <span className="min-w-0 flex-1">
            <span className="block truncate font-medium">{connectionName(item)}</span>
            <span className="block truncate text-[11px] text-muted">{item.origin}</span>
          </span>
          {connected && item.id === state?.activeId ? (
            <span className="text-[11px] text-muted">{t('connected')}</span>
          ) : onRetry && item.id === state?.activeId ? (
            <Button primary onClick={onRetry}>{t('Try again')}</Button>
          ) : (
            <Button primary={remotesOnly} onClick={() => void bridge?.select(item.id)}>{t('Connect')}</Button>
          )}
          {!item.local && (
            <button type="button" aria-label={tf('Remove %s', item.name)} title={t('Remove')} onClick={() => void bridge?.remove(item.id)} className="text-muted hover:text-danger">
              <Trash2 size={14} />
            </button>
          )}
        </li>
      ))}
      {state && items.length === 0 && <li className="px-3 py-3 text-muted">{t('No daemon found on this computer.')}</li>}
    </ul>
  );
}

/** Add, pick and remove daemons. Selecting one reloads the window against it. */
export function ConnectionsDialog({ onClose }: { onClose: () => void }) {
  const signedIn = useSessionStore(state => state.auth === 'signed_in' && state.meta !== null);
  return (
    <DesktopModal label={t('Mjolnir on other computers')} onClose={onClose} className="w-[560px] p-4">
      <h2 className="text-[15px] font-semibold">{t('Mjolnir on other computers')}</h2>
      <p className="mt-1 text-[12px] text-muted">
        {t('This window shows the sessions of one Mjolnir at a time. Connect to Mjolnir running on another computer to see and run its sessions here.')}
      </p>
      {signedIn && <p className="mt-1 flex items-center gap-2 text-[12px] text-muted">
        <span>{t("To run this Mjolnir's sessions on another computer you can SSH to, add that computer instead.")}</span>
        <Button
          onClick={() => {
            onClose();
            const ui = useUiStore.getState();
            ui.addMachine(ui.route);
          }}
        >
          {t('Add machine…')}
        </Button>
      </p>}
      <div className="mt-3"><SavedConnections connected={signedIn} /></div>
      <h3 className="mt-4 mb-1 text-[11px] font-semibold uppercase tracking-wide text-muted">{t('Connect to another computer')}</h3>
      <RemoteConnectForm onCancel={onClose} />
    </DesktopModal>
  );
}

type ConnectScreenProps =
  | { mode: 'local-unavailable'; reason: Extract<LocalStatus, { status: 'unavailable' }>['reason']; detail: string; onInstall: () => void }
  | { mode: 'remote-unreachable'; targetName: string; detail: string };

export function ConnectScreen(props: ConnectScreenProps) {
  const state = useConnectionState();
  const local = props.mode === 'local-unavailable';
  const hasLocal = state?.connections.some(item => item.local);
  return (
    <main className="grid h-full place-items-center overflow-y-auto bg-bg p-6 pt-12">
      <div className="flex w-full max-w-lg flex-col gap-4 rounded-lg border border-line bg-surface p-6 shadow-xl">
        <div>
          <h1 className="break-words text-[17px] font-semibold">
            {local ? t('No Mjolnir daemon found on this computer') : tf('Could not connect to %s', props.targetName)}
          </h1>
          <p className="mt-1 text-[13px] text-muted">{t('Connect to Mjolnir running on another computer to see and run its sessions here.')}</p>
        </div>
        <SavedConnections remotesOnly={local} connected={false} onRetry={() => void useSessionStore.getState().boot()} />
        <RemoteConnectForm />
        {!hasLocal && (
          <div className="flex flex-wrap items-center gap-2 border-t border-line pt-3 text-[12px] text-muted">
            {local && props.reason === 'outdated'
              ? <Button onClick={props.onInstall}>{t('Update Mjolnir on this computer…')}</Button>
              : local && props.reason === 'not-installed'
                ? <Button onClick={props.onInstall}>{t('Install Mjolnir on this computer…')}</Button>
                : <Button onClick={() => void bridge?.retryLocal()}>{local ? t('Look on this computer again') : t('Look on this computer')}</Button>}
          </div>
        )}
        <details className="-mt-2 text-[12px] text-muted">
          <summary className="cursor-pointer select-none">{t('Details')}</summary>
          <pre className="mt-2 max-h-40 select-text overflow-y-auto whitespace-pre-wrap break-all rounded border border-line bg-bg p-2 font-mono text-[11px]">{props.detail}</pre>
        </details>
      </div>
    </main>
  );
}
