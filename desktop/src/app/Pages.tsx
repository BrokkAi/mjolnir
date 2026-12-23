import { lazy, Suspense, useEffect, useRef, useState } from 'react';
import { ArrowLeft, LoaderCircle, Trash2 } from 'lucide-react';
import { RouteErrorBoundary } from '@/components/shell/RouteOutlet';
import { routeTitle } from '@/components/shell/routeMeta';
import { routeHash, useUiStore, type Route } from '@/stores/useUiStore';
import { useSessionStore } from '@/stores/useSessionStore';
import { t, tf } from '@/l10n';
import { bridge, connectionName, type ConnectionState } from './bridge';
import { openNewSession } from './newSession';
import { useConnections } from './Runtimes';
import { isPriorityProjectionMissing } from './decisionInbox';
import { DesktopSettingsCard } from './DesktopSettings';
import { Button, withElements } from './ui';

// The web viewer's screens for everything that is not a conversation. They
// are the same components the browser shows, hosted in the desktop window.
const NotificationsView = lazy(() => import('@/features/notifications/NotificationsView'));
const NewSessionView = lazy(() => import('@/features/new-session/NewSessionView'));
const ResumeView = lazy(() => import('@/features/resume/ResumeView'));
const MoveView = lazy(() => import('@/features/move/MoveView'));
const TargetsView = lazy(() => import('@/features/targets/TargetsView'));
const UsageView = lazy(() => import('@/features/usage/UsageView'));
const QuotaView = lazy(() => import('@/features/quota/QuotaView'));
const SettingsView = lazy(() => import('@/features/settings/SettingsView'));

export type PageRoute = Exclude<Route, { name: 'conversation' } | { name: 'workspace' }>;

export function isPageRoute(route: Route): route is PageRoute {
  return route.name !== 'conversation' && route.name !== 'workspace';
}

function view(route: PageRoute, hasConversation: boolean, onBack: () => void) {
  switch (route.name) {
    case 'priority':
      return (
        <NotificationsView
          emptyAction={
            hasConversation
              ? { label: t('Back'), onClick: onBack }
              : { label: t('New session'), onClick: () => openNewSession('new') }
          }
        />
      );
    case 'new':
      return <NewSessionView workspaceId={route.workspaceId} />;
    case 'resume':
      return <ResumeView workspaceId={route.workspaceId} sessionId={route.sessionId} wikiId={route.wikiId} from={route.from} />;
    case 'move':
      return <MoveView workspaceId={route.workspaceId} sessionId={route.sessionId} />;
    case 'targets':
      return <TargetsView />;
    case 'usage':
      return <UsageView />;
    case 'quota':
      return <QuotaView />;
    case 'settings':
      return <>{route.path.length === 0 && bridge && <DesktopSettingsCard />}<SettingsView path={route.path} /></>;
  }
}

export function Page({ route, onBack, hasConversation }: { route: PageRoute; onBack: () => void; hasConversation: boolean }) {
  const title = routeTitle(route, () => undefined);
  const auth = useSessionStore(state => state.auth);
  const meta = useSessionStore(state => state.meta);
  const connections = useConnections();
  const active = connections?.connections.find(item => item.id === connections.activeId);
  const oldDaemon = route.name === 'priority' && isPriorityProjectionMissing(auth, meta);
  const daemonName = active ? connectionName(active) : t('Daemon');
  // UsageView renders its own <main>; other shared views expect the shell's <main> scrollport.
  const Body = route.name === 'usage' ? 'div' : 'main';
  return (
    <section className="flex min-w-0 flex-1 flex-col bg-bg" aria-label={title}>
      <header className="flex h-11 shrink-0 items-center gap-2 border-b border-line bg-surface px-3">
        <Button onClick={onBack} title={t('Back to the conversation (Esc)')}><ArrowLeft size={13} aria-hidden /> {t('Back')}</Button>
        <h1 className="truncate text-[14px] font-semibold">{title}</h1>
      </header>
      <Body className="relative min-h-0 flex-1 overflow-y-auto overscroll-contain">
        {oldDaemon ? <p role="status" className="m-3 rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-sm text-fg">
          {tf('Update the connected daemon %s to use Priority.', daemonName)}
        </p> : <RouteErrorBoundary resetKey={routeHash(route)}>
          <Suspense fallback={<div className="grid h-full place-items-center text-muted"><LoaderCircle className="size-6 animate-spin" aria-hidden /></div>}>
            {view(route, hasConversation, onBack)}
          </Suspense>
        </RouteErrorBoundary>}
      </Body>
    </section>
  );
}

/**
 * The address of Mjolnir on another computer, checked and saved. Connecting is
 * the saved list's job: its rows come from the live connection list, so no
 * Connect button outlives its connection.
 */
export function AddRemoteForm({ onCancel }: { onCancel?: () => void }) {
  const [name, setName] = useState('');
  const [url, setUrl] = useState('');
  const [error, setError] = useState<string | null>(null);
  const [adding, setAdding] = useState(false);
  // The latest submission; an earlier one that finishes later is not shown.
  const attempt = useRef(0);
  const field = 'h-8 w-full rounded border border-line bg-bg px-2 text-[12px] outline-none focus:border-accent';
  // Submitting again starts a new check without waiting for the last one, so
  // a corrected address, or one whose server never answers, is no dead end.
  const add = async () => {
    if (!url.trim()) return;
    const mine = ++attempt.current;
    const submitted = { name, url };
    setError(null);
    setAdding(true);
    const result = await bridge?.add({ name: name.trim(), url: url.trim() });
    if (mine !== attempt.current || !result) return;
    setAdding(false);
    if ('error' in result) {
      setError(result.error);
      return;
    }
    // The new connection is in the list above, with its Connect button. A
    // field edited while the check ran keeps the edit.
    setName(current => (current === submitted.name ? '' : current));
    setUrl(current => (current === submitted.url ? '' : current));
  };
  return (
    <form className="text-left" onSubmit={event => { event.preventDefault(); void add(); }}>
      <p className="text-[12px] text-muted">
        {withElements(
          t('On that machine, %s prints the web viewer address and the viewer code. The address must be reachable from here; the code is asked for when you connect.'),
          <code className="rounded bg-raised px-1">mj daemon status</code>, // l10n-ignore: the command a person types
        )}
      </p>
      <div className="mt-2 grid grid-cols-2 gap-2">
        <input className={field} autoFocus placeholder="https://host.tailnet.ts.net:3765" value={url} onChange={event => setUrl(event.target.value)} aria-label={t('Address')} /> {/* l10n-ignore: an example address, not words */}
        <input className={field} placeholder={t('Name (optional)')} value={name} onChange={event => setName(event.target.value)} aria-label={t('Name')} />
      </div>
      {error && <p role="alert" className="mt-2 select-text text-[12px] text-danger">{error}</p>}
      <div className="mt-3 flex justify-end gap-2">
        {onCancel && <Button onClick={onCancel}>{t('Close')}</Button>}
        <button
          type="submit"
          disabled={!url.trim()}
          className="inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border border-accent bg-accent px-2.5 text-[12px] font-medium text-accent-fg hover:opacity-90 disabled:opacity-50"
        >
          {adding && <LoaderCircle size={13} className="animate-spin" aria-hidden />}
          {t('Add and test')}
        </button>
      </div>
    </form>
  );
}

/** The connection list, as the main process reports it now and after every change. */
function useLiveConnections(): ConnectionState | null {
  const [state, setState] = useState<ConnectionState | null>(null);
  useEffect(() => {
    void bridge?.stateNow().then(setState);
    return bridge?.onConnectionState(setState);
  }, []);
  return state;
}

/**
 * Connections to pick from: each with Connect, or marked connected, and a
 * remote one with Remove. `remotesOnly` leaves out this computer, for the
 * screen that says no daemon was found on it, and draws nothing when there
 * are no remotes.
 */
export function SavedConnections({ remotesOnly = false }: { remotesOnly?: boolean }) {
  const state = useLiveConnections();
  const items = state?.connections.filter(item => !remotesOnly || !item.local) ?? [];
  if (remotesOnly && items.length === 0) return null;
  return (
    <ul className="divide-y divide-line rounded border border-line text-left">
      {items.map(item => (
        <li key={item.id} className="flex items-center gap-2 px-3 py-2">
          <span className={`size-2 shrink-0 rounded-full ${item.id === state?.activeId ? 'bg-ok' : 'border border-muted'}`} aria-hidden />
          <span className="min-w-0 flex-1">
            <span className="block truncate font-medium">{connectionName(item)}</span>
            <span className="block truncate text-[11px] text-muted">{item.origin}</span>
          </span>
          {item.id === state?.activeId ? (
            <span className="text-[11px] text-muted">{t('connected')}</span>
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
  useEffect(() => {
    // Captured at the window, as the phone dialog does, so Escape closes this
    // dialog and nothing under it, such as the page behind it.
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.stopPropagation();
      onClose();
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, [onClose]);
  // The screens behind this dialog can be window-drag areas, which on Windows
  // and macOS take every click inside their bounds, whatever covers them,
  // unless the covering element opts out: hence no-drag on the backdrop.
  return (
    <div className="no-drag fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[10vh]" onMouseDown={onClose}>
      <div role="dialog" aria-modal="true" aria-label={t('Mjolnir on other computers')} className="h-fit w-[560px] rounded-lg border border-line bg-surface p-4 shadow-2xl" onMouseDown={event => event.stopPropagation()}>
        <h2 className="text-[15px] font-semibold">{t('Mjolnir on other computers')}</h2>
        <p className="mt-1 text-[12px] text-muted">
          {t('This window shows the sessions of one Mjolnir at a time. Connect to Mjolnir running on another computer to see and run its sessions here.')}
        </p>
        <p className="mt-1 flex items-center gap-2 text-[12px] text-muted">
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
        </p>
        <div className="mt-3"><SavedConnections /></div>
        <h3 className="mt-4 mb-1 text-[11px] font-semibold uppercase tracking-wide text-muted">{t('Add Mjolnir on another computer')}</h3>
        <AddRemoteForm onCancel={onClose} />
      </div>
    </div>
  );
}
