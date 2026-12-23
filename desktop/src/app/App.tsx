import { Fragment, useEffect, useRef, useState } from 'react';
import { LoaderCircle } from 'lucide-react';
import { isSummaryRow } from '@/api/types';
import { configureApi, currentApiSignIn } from '@/api/client';
import { SessionActionModal } from '@/features/lifecycle/SessionActionModal';
import { ToastContainer } from '@/components/shell/ToastContainer';
import { UpgradeBanner } from '@/components/shell/UpgradeBanner';
import { useConversationRoute } from '@/components/shell/useConversationRoute';
import { installActivitySinceViewed } from '@/stores/activitySinceViewed';
import { selectSessionRow, useSessionStore } from '@/stores/useSessionStore';
import { startTranscriptSync } from '@/stores/useTranscriptStore';
import { installUiListeners, usePendingDecisionInputGuard, useUiStore } from '@/stores/useUiStore';
import { LoginView } from '@/features/auth/LoginView';
import { DICTATE_EVENT } from '@/features/conversation/dictation';
import { presenceFailureCurrent, setOperatorAway, useOperatorActivity, useOperatorAway } from '@/features/notifications/operatorPresence';
import { AUTO, configureLanguage, t, tf, useLanguage } from '@/l10n';
import { AwayScreen, goAfk } from './Away';
import { bridge, type ConnectionState } from './bridge';
import { commandDisposition } from './commandGate';
import { useDesktopPrefs } from './desktopPrefs';
import { CommandPalette, SHORTCUTS, ShortcutsDialog, shortcutKeys, StatusBar, TitleBar } from './Chrome';
import { Conversation, useSplitConversation } from './Conversation';
import { FindBar, openFind } from './FindBar';
import { openNewSession } from './newSession';
import { AddRemoteForm, ConnectionsDialog, isPageRoute, Page, SavedConnections } from './Pages';
import { PhoneDialog } from './PhoneDialog';
import { openSessionMenuFromHeader, PushBranchModal, SessionMenuHost } from './SessionMenu';
import { currentCommandContext, clearRecentSessions, cycleRecentSession, finishRecentSessionCycle, focusOtherPane, openPriority, recordFocusedSession } from './sessionNavigation';
import { screenLockHandler } from './screenLock';
import { Sidebar, visibleSessionIds } from './Sidebar';
import { SidePanel } from './SidePanel';
import { useDesktop, useFocusedSessionId } from './store';
import { useSystemAttention } from './systemAttention';
import { notifyTerminalsResume, TerminalDrawer } from './TerminalDrawer';
import { Button, Divider, DragStrip, withElements } from './ui';

// Presence requests share the same immutable document context as notifications.
if (bridge) {
  const { getAttentionContext } = bridge;
  configureApi({ presenceEpoch: async () => (await getAttentionContext())?.epoch ?? null });
}

function runCommand(name: string, heldControl = false): void {
  const disposition = commandDisposition(name, currentCommandContext());
  if (disposition === 'ignore') return;
  const desktop = useDesktop.getState();
  if (disposition === 'close-modal') {
    desktop.closeModal();
    return;
  }
  if (name === 'end-afk') {
    void setOperatorAway(false);
    return;
  }
  const ui = useUiStore.getState();
  const mainId = ui.route.name === 'conversation' ? ui.route.sessionId : null;
  const focusedId = desktop.focused === 'split' && desktop.splitRoute ? desktop.splitRoute.sessionId : mainId;
  switch (name) {
    case 'find':
    case 'recent':
    case 'recent-reverse':
    case 'focus-pane':
      if (name === 'find') openFind();
      else if (name === 'focus-pane') focusOtherPane();
      else {
        cycleRecentSession(name === 'recent-reverse');
        if (!heldControl) finishRecentSessionCycle();
      }
      break;
    case 'new-session':
    case 'resume-session':
      openNewSession(name === 'new-session' ? 'new' : 'resume');
      break;
    case 'toggle-split': {
      if (desktop.splitRoute) {
        desktop.closeSplit();
        break;
      }
      const other = visibleSessionIds().find(id => id !== mainId);
      if (mainId && other) desktop.open(other, true);
      break;
    }
    case 'toggle-sidebar':
      desktop.set({ sidebarOpen: !desktop.sidebarOpen });
      break;
    case 'toggle-panel':
      desktop.set({ panel: desktop.panel ? null : 'changes' });
      break;
    case 'palette':
      desktop.toggleModal('palette');
      break;
    case 'priority':
      openPriority();
      break;
    case 'toggle-terminal':
      desktop.set({ terminalOpen: !desktop.terminalOpen });
      break;
    case 'phone':
      desktop.openModal({ kind: 'phone' });
      break;
    case 'dictate': {
      // The composer of the pane the person is working in.
      const state = useSessionStore.getState();
      const row = focusedId ? selectSessionRow(state, focusedId) : undefined;
      if (state.auth === 'signed_in' && focusedId && row && !isSummaryRow(row) && row.capabilities.open) {
        window.dispatchEvent(new CustomEvent(DICTATE_EVENT, { detail: focusedId }));
      } else {
        ui.pushToast('info', t('Open a live session to dictate.'));
      }
      break;
    }
    case 'settings':
      ui.navigate({ name: 'settings', path: [] });
      break;
    case 'shortcuts':
      desktop.toggleModal('shortcuts');
      break;
    case 'go-afk':
      goAfk();
      break;
    case 'session-menu': {
      // The menu of the session in the focused pane, as `.` opens it on the terminal dashboard.
      if (focusedId) openSessionMenuFromHeader(focusedId);
      break;
    }
    case 'next-session':
    case 'previous-session': {
      // Walk the sidebar in the order it is shown.
      const ids = visibleSessionIds();
      const at = focusedId ? ids.indexOf(focusedId) : -1;
      const next = ids[Math.max(0, Math.min(ids.length - 1, at + (name === 'next-session' ? 1 : -1)))];
      if (next) {
        desktop.open(next);
        document.querySelector(`[data-session="${next}"]`)?.scrollIntoView({ block: 'nearest' });
      }
      break;
    }
  }
}

function isTyping(target: EventTarget | null): boolean {
  const element = target as HTMLElement | null;
  if (!element?.tagName) return false;
  return element.tagName === 'INPUT' || element.tagName === 'TEXTAREA' || element.tagName === 'SELECT' || element.isContentEditable;
}

function useShortcuts(): void {
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.isComposing || event.keyCode === 229 || event.altKey) return;
      const mod = event.metaKey || event.ctrlKey;
      const key = event.key.toLowerCase();
      const shortcut = SHORTCUTS.find(
        item =>
          (item.code ? event.code === item.code : item.key === key) &&
          Boolean(item.shift) === event.shiftKey &&
          (item.ctrl ? event.ctrlKey && !event.metaKey : Boolean(item.mod) === mod),
      );
      if (!shortcut || shortcut.scope === 'composer') return;
      if (commandDisposition(shortcut.command, currentCommandContext()) === 'ignore') return;
      if (mod || shortcut.scope === 'anywhere') {
        event.preventDefault();
        runCommand(shortcut.command, event.ctrlKey);
        return;
      }
      if (isTyping(event.target)) return;
      // Escape is left to whoever else wants it unless a page is showing.
      if (shortcut.command === 'page-back' && !isPageRoute(useUiStore.getState().route)) return;
      event.preventDefault();
      // The page's Back handler listens for the event; `runCommand` hears it too.
      window.dispatchEvent(new CustomEvent('mj-command', { detail: shortcut.command }));
    };
    const onKeyUp = (event: KeyboardEvent) => {
      if (event.key === 'Control') finishRecentSessionCycle();
    };
    const onCommand = (event: Event) => runCommand((event as CustomEvent<string>).detail);
    window.addEventListener('keydown', onKey);
    window.addEventListener('keyup', onKeyUp);
    window.addEventListener('blur', finishRecentSessionCycle);
    window.addEventListener('mj-command', onCommand);
    const offMenu = bridge?.onCommand(runCommand);
    return () => {
      window.removeEventListener('keydown', onKey);
      window.removeEventListener('keyup', onKeyUp);
      window.removeEventListener('blur', finishRecentSessionCycle);
      window.removeEventListener('mj-command', onCommand);
      offMenu?.();
    };
  }, []);
}

function Welcome() {
  const count = useSessionStore(state => state.meta?.total_sessions ?? Object.keys(state.sessionsById).length);
  const ui = () => useUiStore.getState();
  return (
    <div className="flex min-w-0 flex-1 flex-col items-center justify-center gap-3 text-center text-muted">
      <p className="text-[15px] text-fg">{count === 0 ? t('No sessions yet') : t('Select a session')}</p>
      <p className="max-w-sm">
        {count === 0 ? t('Start an agent on a project. It keeps running when this window closes.') : t('Pick one from the sidebar, or press J and K to move through them.')}
      </p>
      <Button primary onClick={() => runCommand('new-session')}>{t('New session')} <kbd className="border-accent-fg/40 bg-transparent text-accent-fg">{shortcutKeys('new-session')}</kbd></Button>
      {/* Where sessions run is the first thing to settle, so its two ways out sit under New session. */}
      {count === 0 && (
        <div className="mt-3 flex max-w-md flex-col items-center gap-2 border-t border-line pt-4">
          <p>{t('Sessions run on this computer. They can also run on any computer you can SSH to, or you can use Mjolnir that is already running on another computer.')}</p>
          <div className="flex flex-wrap justify-center gap-2">
            <Button onClick={() => ui().addMachine(ui().route)}>{t('Add machine…')}</Button>
            {bridge && <Button onClick={() => useDesktop.getState().openModal({ kind: 'connections' })}>{t('Switch to Mjolnir on another computer…')}</Button>}
          </div>
        </div>
      )}
    </div>
  );
}

/**
 * First run for someone who installed only this app: offer to install Mjolnir
 * with the project's own installer, and show what it prints while it runs.
 */
function InstallMjolnir({ outdated }: { outdated: boolean }) {
  const [running, setRunning] = useState(false);
  const [lines, setLines] = useState<string[]>([]);
  const [failure, setFailure] = useState<string | null>(null);
  const log = useRef<HTMLPreElement>(null);
  useEffect(() => bridge?.onInstallOutput(line => setLines(current => [...current.slice(-200), line])), []);
  useEffect(() => {
    log.current?.scrollTo({ top: log.current.scrollHeight });
  }, [lines.length]);
  const install = async () => {
    setRunning(true);
    setFailure(null);
    setLines([]);
    const result = (await bridge?.install()) ?? null;
    // On success the main process reloads the window, connected.
    if (result !== null) {
      setFailure(result);
      setRunning(false);
    }
  };
  return (
    <main className="grid h-full place-items-center overflow-y-auto bg-bg p-6 pt-12">
      <div className="flex w-full max-w-lg flex-col items-center gap-3 text-center">
        <p className="text-[17px] font-semibold">{outdated ? t('Update Mjolnir') : t('Install Mjolnir')}</p>
        <p className="text-muted">
          {withElements(
            outdated
              ? t('Mjolnir on this computer is older than this app, so the app cannot sign in to it. Updating downloads the release that matches this app from GitHub and replaces the %s command in your user account. It does not need administrator rights. Your sessions keep running.')
              : t('This app is a window onto Mjolnir, which runs your agent sessions. Mjolnir is not installed on this computer yet. Installing downloads the release that matches this app from GitHub and places the %s command in your user account. It does not need administrator rights.'),
            <code className="rounded bg-raised px-1">mj</code>, // l10n-ignore: the command a person types
          )}
        </p>
        <div className="flex gap-2">
          <Button primary disabled={running} onClick={() => void install()}>
            {running && <LoaderCircle size={13} className="animate-spin" aria-hidden />}
            {running ? (outdated ? t('Updating…') : t('Installing…')) : failure ? t('Try again') : outdated ? t('Update Mjolnir') : t('Install Mjolnir')}
          </Button>
          <Button disabled={running} onClick={() => void bridge?.retryLocal()}>{outdated ? t('I updated it myself') : t('I installed it myself')}</Button>
          <Button disabled={running} onClick={() => useDesktop.getState().openModal({ kind: 'connections' })}>{t('Use Mjolnir on another computer…')}</Button>
        </div>
        {failure && <p role="alert" className="select-text whitespace-pre-wrap text-left text-[12px] text-danger">{failure}</p>}
        {lines.length > 0 && (
          <pre ref={log} aria-label={t('Installer output')} className="max-h-48 w-full select-text overflow-y-auto whitespace-pre-wrap break-all rounded border border-line bg-surface p-2 text-left font-mono text-[11px] text-muted">
            {lines.join('\n')}
          </pre>
        )}
      </div>
    </main>
  );
}

/**
 * The connection state, kept current: what is known at once, then every
 * change the main process reports while it finds and signs in to the daemon.
 */
function useConnectionState(): ConnectionState | null {
  const [state, setState] = useState<ConnectionState | null>(null);
  useEffect(() => {
    if (!bridge) return;
    let live = true;
    // A change reported while this was on its way is newer; keep it.
    void bridge.stateNow().then(now => live && setState(current => current ?? now));
    const off = bridge.onConnectionState(setState);
    return () => {
      live = false;
      off();
    };
  }, []);
  return state;
}

/** Seconds since `since`, counting while the screen shows. */
function useElapsed(since: number | null): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (since === null) return;
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [since]);
  return since === null ? 0 : Math.max(0, Math.floor((now - since) / 1000));
}

/** Seconds after which the startup screen explains that waiting is normal. */
const SLOW_START_SECONDS = 4;
/** Seconds after which it also offers another daemon. */
const OFFER_OTHERS_SECONDS = 15;

/**
 * What the window shows while it finds the daemon, signs in and loads the
 * first snapshot: the step it is on, how long it has taken, and what `mj`
 * last reported while it waited (a slow start, an upgrade it is waiting for).
 */
function Starting({ connection }: { connection: ConnectionState | null }) {
  const progress = connection?.progress ?? null;
  // The count runs from when this wait began: the first attempt's start, or
  // this screen's when the main process has not said yet. It does not jump
  // back when the attempt ends and the sessions load.
  const origin = useRef<number | null>(null);
  origin.current ??= progress?.since ?? Date.now();
  const elapsed = useElapsed(origin.current);
  const active = connection?.connections.find(item => item.id === connection.activeId);
  let title: string;
  let detail: string | null = null;
  let hint: string | null = null;
  if (!progress && active && !active.local) {
    title = tf('Connecting to %s…', active.name);
  } else if (!progress && connection) {
    title = t('Loading your sessions…');
  } else if (progress?.step === 'signing-in') {
    title = t('Signing in…');
  } else if (progress?.step === 'updating') {
    title = t('Updating Mjolnir on this computer to match this app…');
    detail = progress.detail;
    if (elapsed >= SLOW_START_SECONDS) hint = t('Your sessions keep running.');
  } else if (progress?.step === 'daemon') {
    title = t('Starting Mjolnir…');
    // What `mj` last reported, such as an upgrade it is waiting for.
    detail = progress.detail;
    if (elapsed >= SLOW_START_SECONDS) {
      hint = t('The daemon that runs your sessions is starting. The first start, and the first after an update, can take a minute while it brings its data up to date.');
    }
  } else {
    title = t('Looking for Mjolnir on this computer…');
  }
  return (
    <main className="grid h-full place-items-center overflow-y-auto bg-bg p-6 pt-12">
      <div role="status" aria-live="polite" className="flex max-w-md flex-col items-center gap-3 text-center">
        <LoaderCircle className="size-6 animate-spin text-muted" aria-hidden />
        <p className="text-[15px] font-semibold">{title}</p>
        {detail && <p className="select-text whitespace-pre-wrap text-[12px]">{detail}</p>}
        {hint && <p className="text-[12px] text-muted">{hint}</p>}
        {elapsed >= SLOW_START_SECONDS && <p className="text-[11px] tabular-nums text-muted">{elapsed} s</p>}
        {bridge && elapsed >= OFFER_OTHERS_SECONDS && (
          <Button onClick={() => useDesktop.getState().openModal({ kind: 'connections' })}>{t('Use Mjolnir on another computer…')}</Button>
        )}
      </div>
    </main>
  );
}

/**
 * Shown until the first snapshot arrives. A local daemon is signed in to by
 * the main process; any other daemon asks for its viewer code here, with the
 * same form the browser viewer uses.
 */
function Boot() {
  const [installing, setInstalling] = useState(false);
  const auth = useSessionStore(state => state.auth);
  const error = useSessionStore(state => state.bootError);
  const connection = useConnectionState();
  // An attempt in progress is what the screen shows, not the failure of the
  // attempt before it.
  const finding = connection?.progress != null;
  const noDaemon = finding ? null : (connection?.error ?? null);
  if (auth === 'signed_out' && !noDaemon && !finding) {
    return (
      <div className="relative h-full">
        <LoginView />
        {bridge && (
          <div className="absolute inset-x-0 bottom-6 flex flex-col items-center gap-2 text-[12px] text-muted">
            <span>{t("The code is printed by `mj daemon status` on the daemon's machine.")}</span>
            <Button onClick={() => useDesktop.getState().openModal({ kind: 'connections' })}>{t('Connections…')}</Button>
          </div>
        )}
      </div>
    );
  }
  // Without a usable `mj` here the person may well use Mjolnir on another
  // computer, so installing or updating is offered beside connecting to it
  // rather than ahead of it.
  if (bridge && !finding && installing && (connection?.notInstalled || connection?.outdated)) {
    return <InstallMjolnir outdated={connection.outdated} />;
  }
  const message = noDaemon ?? (error && !finding ? tf('Could not reach the Mjolnir daemon: %s', error) : null);
  if (!message) return <Starting connection={connection} />;
  if (bridge && noDaemon) {
    // Not finding a daemon here is an ordinary start for a computer that uses
    // Mjolnir on another one, so the screen leads with connecting to it. What
    // `mj` printed is kept out of the way, for whoever needs it.
    return (
      <main className="grid h-full place-items-center overflow-y-auto bg-bg p-6 pt-12">
        <div className="flex w-full max-w-lg flex-col gap-4 rounded-lg border border-line bg-surface p-6 shadow-xl">
          <div>
            <h1 className="text-[17px] font-semibold">{t('No Mjolnir daemon found on this computer')}</h1>
            <p className="mt-1 text-[13px] text-muted">{t('Connect to Mjolnir running on another computer to see and run its sessions here.')}</p>
          </div>
          <SavedConnections remotesOnly />
          <AddRemoteForm />
          <div className="flex flex-wrap items-center gap-2 border-t border-line pt-3 text-[12px] text-muted">
            {connection?.outdated
              ? <Button onClick={() => setInstalling(true)}>{t('Update Mjolnir on this computer…')}</Button>
              : connection?.notInstalled
                ? <Button onClick={() => setInstalling(true)}>{t('Install Mjolnir on this computer…')}</Button>
                : <Button onClick={() => void bridge?.retryLocal()}>{t('Look on this computer again')}</Button>}
          </div>
          <details className="-mt-2 text-[12px] text-muted">
            <summary className="cursor-pointer select-none">{t('Details')}</summary>
            <pre className="mt-2 max-h-40 select-text overflow-y-auto whitespace-pre-wrap break-all rounded border border-line bg-bg p-2 font-mono text-[11px]">{noDaemon}</pre>
          </details>
        </div>
      </main>
    );
  }
  return (
    <main className="grid h-full place-items-center overflow-y-auto bg-bg p-6 pt-12">
      <div role="alert" className="flex max-w-md flex-col items-center gap-3 text-center">
        <p className="text-[15px] font-semibold">{t('Not connected')}</p>
        <p className="select-text whitespace-pre-wrap text-muted">{message}</p>
        <div className="flex gap-2">
          <Button primary onClick={() => void useSessionStore.getState().boot()}>{t('Try again')}</Button>
          {bridge && <Button onClick={() => useDesktop.getState().openModal({ kind: 'connections' })}>{t('Connections…')}</Button>}
        </div>
      </div>
    </main>
  );
}

/**
 * Show the desktop window's language choice, or the language the daemon's
 * configuration chooses when the desktop follows it, once its snapshot has
 * arrived; until then the language this window showed last stands.
 */
function useConfiguredLanguage(): void {
  const configured = useSessionStore(state => (state.meta === null ? null : (state.meta.language ?? AUTO)));
  const desktop = useDesktopPrefs();
  const preference = desktop.prefs?.language;
  useEffect(() => {
    if (configured === null) return;
    // Wait for the saved desktop preference before applying the daemon's
    // language, so a local choice does not flash the daemon's language first.
    if (bridge && !desktop.ready) return;
    const choice = preference && preference !== 'daemon' ? preference : configured;
    configureLanguage(choice).catch((error: unknown) => {
      useUiStore.getState().pushToast('error', tf('Could not load the translation: %s', String(error)));
    });
  }, [configured, desktop.ready, preference]);
}

function useDesktopThemeSync(): void {
  const theme = useUiStore(state => state.theme);
  useEffect(() => {
    if (!bridge) return;
    const desktop = bridge;
    const media = window.matchMedia('(prefers-color-scheme: light)');
    const sync = () => desktop.setTheme(theme === 'system' ? (media.matches ? 'light' : 'dark') : theme);
    sync();
    media.addEventListener('change', sync);
    return () => media.removeEventListener('change', sync);
  }, [theme]);
}

function usePowerEvents(): void {
  useEffect(() => {
    if (!bridge) return;
    const offResume = bridge.onResume(() => {
      useSessionStore.getState().reconnectAfterResume();
      notifyTerminalsResume();
    });
    const lock = screenLockHandler({
      eligible: () => {
        const state = useSessionStore.getState();
        return state.auth === 'signed_in' && state.meta !== null;
      },
      signedIn: () => useSessionStore.getState().auth === 'signed_in',
      currentSignIn: currentApiSignIn,
      request: (lockId, signal) => setOperatorAway(true, {
        signal, optimistic: false, headers: { 'x-mj-desktop-lock': lockId },
      }),
      report: error => {
        if (presenceFailureCurrent(error)) useUiStore.getState().pushToast('error', tf('Could not go AFK: %s', error));
      },
    });
    const offLock = bridge.onScreenLock(lock.onLock);
    return () => { offResume(); offLock(); lock.dispose(); };
  }, []);
}

function ModalHost({ signedIn, inert = false }: { signedIn: boolean; inert?: boolean }) {
  const modal = useDesktop(state => state.modal);
  const close = useDesktop(state => state.closeModal);
  if (!modal || (!signedIn && modal.kind !== 'connections')) return null;
  let content;
  switch (modal.kind) {
    case 'connections': content = <ConnectionsDialog onClose={close} />; break;
    case 'phone': content = <PhoneDialog onClose={close} />; break;
    case 'palette': content = <CommandPalette />; break;
    case 'shortcuts': content = <ShortcutsDialog />; break;
    case 'push-branch':
      // A push can finish after its dialog was dismissed and another opened.
      content = <PushBranchModal sessionId={modal.sessionId} onClose={() => {
        if (useDesktop.getState().modal === modal) close();
      }} />;
      break;
  }
  return <div inert={inert}>{content}</div>;
}

export function App() {
  useEffect(() => installActivitySinceViewed(), []);
  const language = useLanguage();
  useConfiguredLanguage();
  useDesktopThemeSync();
  usePowerEvents();
  // The menus and what the main process says follow the window's language.
  useEffect(() => bridge?.setLanguage(language), [language]);
  // What the main process has to tell the person, such as an update of Mjolnir on this computer.
  useEffect(() => bridge?.onNotice(notice => void useUiStore.getState().pushToast(notice.kind, notice.text)), []);
  const auth = useSessionStore(state => state.auth);
  const loaded = useSessionStore(state => state.meta !== null);
  const route = useUiStore(state => state.route);
  const sidebarOpen = useDesktop(state => state.sidebarOpen);
  const panel = useDesktop(state => state.panel);
  const splitId = useDesktop(state => state.splitRoute?.sessionId ?? null);
  const splitPercent = useDesktop(state => state.splitPercent);
  const modal = useDesktop(state => state.modal);
  const { away } = useOperatorAway();
  const set = useDesktop(state => state.set);
  useEffect(() => {
    if (auth === 'signed_in' && loaded) return;
    const desktop = useDesktop.getState();
    if (desktop.sessionMenu) desktop.set({ sessionMenu: null });
    if (desktop.modal && desktop.modal.kind !== 'connections') desktop.closeModal();
  }, [auth, loaded]);
  const focusedId = useFocusedSessionId();
  /** The conversation a page was opened over, so Back returns to it. */
  const lastConversation = useRef<string | null>(null);
  const mainId = route.name === 'conversation' ? route.sessionId : null;
  useEffect(() => {
    if (auth !== 'signed_in') clearRecentSessions();
    else recordFocusedSession(mainId ? focusedId : null);
  }, [auth, mainId, focusedId]);
  if (mainId) lastConversation.current = mainId;
  const lastId = lastConversation.current;
  const hasConversation = useSessionStore(state => Boolean(lastId && selectSessionRow(state, lastId)));

  useEffect(() => {
    // Activity links and history can replace the main route without calling
    // desktop.open. A conversation promoted to main must have only one pane.
    const stopFollowingRoute = useUiStore.subscribe(({ route }, previous) => {
      if (route === previous.route || route.name !== 'conversation') return;
      const desktop = useDesktop.getState();
      if (route.sessionId === desktop.splitRoute?.sessionId) desktop.closeSplit();
      else desktop.focus('main');
    });
    const removeListeners = installUiListeners();
    const stopSync = startTranscriptSync();
    void useSessionStore.getState().boot();
    return () => {
      stopSync();
      removeListeners();
      stopFollowingRoute();
    };
  }, []);
  useConversationRoute();
  useSplitConversation(splitId);
  // A launch that names no screen opens Priority when anything needs the
  // person, otherwise the first row of the inbox right away so a stalled or
  // failing event stream never leaves the window on Welcome. If the person has
  // not moved on or acted before the first decision-card sync arrives, open
  // Priority when synced cards need them.
  const implicit = useUiStore(state => state.implicitRoute);
  const decisionCardsSynced = useSessionStore(state => state.decisionCardsCursor !== null);
  const startup = useRef<'pending' | 'done' | { route: typeof route }>('pending');
  useEffect(() => {
    if (!loaded) {
      if (startup.current !== 'pending') startup.current = 'done';
      return;
    }
    if (startup.current === 'done') return;
    if (startup.current === 'pending') {
      if (!implicit || route.name !== 'workspace') {
        startup.current = 'done';
        return;
      }
      if (useSessionStore.getState().hasStartupAttention) {
        startup.current = 'done';
        useUiStore.getState().navigate({ name: 'priority' });
        return;
      }
      const first = visibleSessionIds()[0];
      if (first) useDesktop.getState().open(first);
      if (decisionCardsSynced) {
        startup.current = 'done';
        return;
      }
      startup.current = { route: useUiStore.getState().route };
    } else {
      if (route !== startup.current.route || splitId !== null || modal !== null) {
        startup.current = 'done';
        return;
      }
      if (decisionCardsSynced) {
        startup.current = 'done';
        if (useSessionStore.getState().hasStartupAttention) {
          useUiStore.getState().navigate({ name: 'priority' });
        }
        return;
      }
    }
    const cancel = () => {
      startup.current = 'done';
    };
    window.addEventListener('pointerdown', cancel, { capture: true, once: true });
    window.addEventListener('keydown', cancel, { capture: true, once: true });
    window.addEventListener('wheel', cancel, { capture: true, once: true, passive: true });
    window.addEventListener('touchstart', cancel, { capture: true, once: true, passive: true });
    return () => {
      window.removeEventListener('pointerdown', cancel, true);
      window.removeEventListener('keydown', cancel, true);
      window.removeEventListener('wheel', cancel, true);
      window.removeEventListener('touchstart', cancel, true);
    };
  }, [loaded, decisionCardsSynced, implicit, route, splitId, modal]);
  useShortcuts();
  useSystemAttention();
  // Input anywhere in the window counts as presence for auto-AFK.
  useOperatorActivity();
  usePendingDecisionInputGuard(loaded);
  useEffect(() => {
    if (loaded && modal !== null) {
      useUiStore.getState().setPendingDecisionId(null);
    }
  }, [loaded, modal]);

  const back = () => {
    const ui = useUiStore.getState();
    if (ui.route.name === 'resume' && ui.route.from === 'priority') {
      ui.navigate({ name: 'priority' });
      return;
    }
    if (lastConversation.current && selectSessionRow(useSessionStore.getState(), lastConversation.current)) {
      ui.navigate({ name: 'conversation', sessionId: lastConversation.current });
    } else {
      ui.navigate({ name: 'workspace' });
    }
  };
  useEffect(() => {
    const onCommand = (event: Event) => {
      if ((event as CustomEvent<string>).detail === 'page-back' && commandDisposition('page-back', currentCommandContext()) === 'run') back();
    };
    window.addEventListener('mj-command', onCommand);
    return () => window.removeEventListener('mj-command', onCommand);
  }, []);

  // A change of language draws the whole tree again, so no string translated
  // into the previous language survives in a component that did not re-render.
  // The terminal frames reload with it and attach to their shells again.
  if (auth !== 'signed_in' || !loaded) {
    return (
      <Fragment key={language}>
        <div className="relative h-full" inert={modal?.kind === 'connections'}>
          <DragStrip />
          <Boot />
        </div>
        <ToastContainer />
        <ModalHost signedIn={false} />
      </Fragment>
    );
  }

  const page = isPageRoute(route) ? route : null;
  return (
    <Fragment key={language}>
    <div className="flex h-full flex-col" inert={modal !== null || away}>
      <TitleBar />
      <FindBar />
      <UpgradeBanner />
      <div className="flex min-h-0 flex-1">
        {sidebarOpen && (
          <>
            <Sidebar />
            <Divider onDrag={x => set({ sidebarWidth: Math.max(220, Math.min(520, x)) })} />
          </>
        )}
        {/* The terminal drawer keeps its place in the tree whatever is above
            it, so opening a screen such as Settings does not end the shells. */}
        <div className="flex min-w-0 flex-1 flex-col">
          <div className="flex min-h-0 flex-1" style={!page && mainId && splitId ? {
            display: 'grid',
            gridTemplateColumns: `minmax(0, ${splitPercent}fr) 1px minmax(0, ${100 - splitPercent}fr)`,
            gridTemplateRows: 'minmax(0, 1fr)',
          } : undefined}>
            {page ? (
              <Page route={page} onBack={back} hasConversation={hasConversation} />
            ) : (
              <>
                {/* Keep both conversations as keyed siblings so a split promoted
                    by Back or a direct link keeps its composer and local files. */}
                {mainId ? <Conversation key={mainId} sessionId={mainId} pane="main" /> : <Welcome />}
                {mainId && splitId && (
                  <Divider
                    label={t('Resize conversations')}
                    percent={splitPercent}
                    onResize={value => useDesktop.setState({ splitPercent: value })}
                    onCommit={value => set({ splitPercent: value })}
                  />
                )}
                {mainId && splitId && <Conversation key={splitId} sessionId={splitId} pane="split" />}
              </>
            )}
          </div>
          {/* Under a screen such as Settings, it still shows the shell of the conversation that screen was opened over. */}
          <TerminalDrawer sessionId={focusedId ?? (page ? lastConversation.current : null)} />
        </div>
        {!page && panel && focusedId && (
          <>
            <Divider onDrag={x => set({ panelWidth: Math.max(320, Math.min(900, window.innerWidth - x)) })} />
            <SidePanel sessionId={focusedId} />
          </>
        )}
      </div>
      <StatusBar />
      <SessionMenuHost />
      <SessionActionModal />
    </div>
    <ToastContainer />
    <ModalHost signedIn inert={away} />
    <AwayScreen />
    </Fragment>
  );
}
