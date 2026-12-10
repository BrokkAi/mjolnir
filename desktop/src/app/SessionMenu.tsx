// The session actions menu, and the one place that says what it offers.
//
// The … button in a conversation's header, the … handle on a sidebar row, a
// right-click on a row and the `.` key all open this menu for one session, as
// the terminal dashboard's row menu does. They only say which session and
// where to hang it (`useDesktop().sessionMenu`); none keeps a list of its own,
// so an action cannot be offered in one place and missing in another.

import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import {
  Bell, BellOff, CheckCheck, Columns2, Copy, Eye, FileDiff, FolderInput, LoaderCircle, MoreHorizontal, MoveRight,
  PauseCircle, Pencil, Play, RefreshCw, RotateCcw, SlidersHorizontal, Trash2, Upload,
} from 'lucide-react';
import { apiFetch } from '@/api/client';
import type { ControllerAction, NotificationDismissal, SessionRow } from '@/api/types';
import { copySessionId } from '@/components/copySessionId';
import { describeError } from '@/features/conversation/format';
import { useLifecycleModal } from '@/features/lifecycle/useLifecycleModal';
import { notificationsIgnored } from '@/features/notifications/notificationsLogic';
import { retainSessionDetail, selectSessionRow, useSessionStore } from '@/stores/useSessionStore';
import { useTranscriptStore } from '@/stores/useTranscriptStore';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { useDesktop, type SessionMenuAnchor } from './store';
import { Button } from './ui';

type Opener = SessionMenuAnchor['from'];

/** Open a session's menu hanging from a button, right edges aligned. */
export function openSessionMenuUnder(element: Element, sessionId: string, from: Opener, row?: SessionRow): void {
  const rect = element.getBoundingClientRect();
  useDesktop.getState().set({ sessionMenu: { sessionId, row, from, x: rect.right, y: rect.bottom + 4, align: 'end' } });
}

/** Open a row's menu where the pointer is, as a context menu. */
export function openSessionMenuAt(point: { clientX: number; clientY: number }, sessionId: string, row?: SessionRow): void {
  useDesktop.getState().set({ sessionMenu: { sessionId, row, from: 'row', x: point.clientX, y: point.clientY, align: 'start' } });
}

/** Open the menu of a session shown in a pane from its header button, for the keyboard. */
export function openSessionMenuFromHeader(sessionId: string): boolean {
  const button = document.querySelector(`[data-session-menu="header:${CSS.escape(sessionId)}"]`);
  if (!button) return false;
  openSessionMenuUnder(button, sessionId, 'header');
  return true;
}

/** Whether this session's menu is open from this kind of control. The button and its row both ask here. */
export function useSessionMenuOpen(sessionId: string, from: Opener): boolean {
  return useDesktop(state => state.sessionMenu?.sessionId === sessionId && state.sessionMenu.from === from);
}

/** The … control that opens a session's menu. The header and the sidebar row style it differently. */
export function SessionMenuButton({ sessionId, row, from, size, className, tabStop = true }: { sessionId: string; row?: SessionRow; from: Opener; size: number; className: string; tabStop?: boolean }) {
  const open = useSessionMenuOpen(sessionId, from);
  return (
    <button
      type="button"
      tabIndex={tabStop ? undefined : -1}
      title={t('Session actions')}
      aria-label={t('Session actions')}
      aria-haspopup="menu"
      aria-expanded={open}
      data-session-menu={`${from}:${sessionId}`}
      onClick={event => {
        event.stopPropagation();
        openSessionMenuUnder(event.currentTarget, sessionId, from, row);
      }}
      className={`${className} ${open ? 'bg-raised text-fg' : 'text-muted'}`}
    >
      <MoreHorizontal size={size} aria-hidden />
    </button>
  );
}

interface MenuItem {
  id: string;
  label: string;
  icon: ReactNode;
  run: () => void;
  danger?: boolean;
}

/**
 * What dismissing the session's notification would clear: its notification
 * card's own dismissal, or the plain notification's. The web viewer's
 * Activity feed no longer offers this; the desktop's session menu still does.
 */
function dismissalTarget(row: SessionRow): NotificationDismissal | null {
  return row.notification_card ? row.notification_card.dismissal : (row.notification_dismissal ?? null);
}

/**
 * What the menu offers for this session now, in groups. Every gate is a
 * capability, verdict or field the daemon sent; the client never derives one.
 */
function menuGroups(session: SessionRow, from: Opener): MenuItem[][] {
  const id = session.id;
  const desktop = useDesktop.getState();
  const ui = useUiStore.getState();
  const capabilities = session.capabilities;
  const transitioning = Boolean(session.transitioning || session.verdict.transition);
  /** Run an action; `failure` says what went wrong in a sentence that holds the reason. */
  const run = (action: ControllerAction, failure: (reason: string) => string) =>
    void useSessionStore
      .getState()
      .dispatchAction(action)
      .catch(error => useUiStore.getState().pushToast('error', failure(describeError(error))));
  const modal = (kind: 'rename' | 'change-workspace' | 'container-settings' | 'suspend' | 'destroy') =>
    useLifecycleModal.getState().openModal({ kind, sessionId: id });
  const mainId = ui.route.name === 'conversation' ? ui.route.sessionId : null;
  const row = from === 'row';
  const dismissal = dismissalTarget(session);
  const ignored = notificationsIgnored(session);

  const groups: (MenuItem | false | null | undefined)[][] = [
    // What the header of an open conversation already shows as buttons.
    row
      ? [
          mainId !== null && mainId !== id && desktop.splitId !== id && { id: 'split', label: t('Open in split view'), icon: <Columns2 size={14} />, run: () => desktop.open(id, true) },
          {
            id: 'changes', label: t('Show changes'), icon: <FileDiff size={14} />,
            run: () => {
              desktop.open(id);
              desktop.set({ panel: 'changes' });
            },
          },
          session.lifecycle === 'suspended' && capabilities.resume && session.workspace_id
            ? { id: 'resume', label: t('Resume…'), icon: <Play size={14} />, run: () => ui.navigate({ name: 'resume', workspaceId: session.workspace_id ?? '', sessionId: id }) }
            : undefined,
        ]
      : [],
    [
      capabilities.open && !transitioning && { id: 'review', label: t('Start review'), icon: <Eye size={14} />, run: () => run({ action: 'start-review', session_id: id }, reason => tf('Could not start a review: %s', reason)) },
      // Refresh reloads the conversation on screen, which a row's session may not be.
      !row && {
        id: 'refresh', label: t('Refresh'), icon: <RefreshCw size={14} />,
        run: () => {
          const store = useSessionStore.getState();
          if (!store.sessionsById[id] || selectSessionRow(store, id)?.detail === false) void store.ensureSessionDetail(id).catch(() => {});
          void useTranscriptStore.getState().syncConversation(id, { force: true });
        },
      },
      dismissal && { id: 'dismiss', label: t('Dismiss notification'), icon: <CheckCheck size={14} />, run: () => run({ action: 'dismiss-notification', session_id: id, target: dismissal }, reason => tf('Could not dismiss the notification: %s', reason)) },
      // A summary row does not say whether the session is ignored, so it offers neither direction.
      session.detail !== false && {
        id: 'ignore',
        label: ignored ? t('Stop ignoring notifications') : t('Ignore notifications'),
        icon: ignored ? <Bell size={14} /> : <BellOff size={14} />,
        run: () => run({ action: 'set-session-notifications-ignored', session_id: id, ignored: !ignored }, reason => tf('Could not change notifications: %s', reason)),
      },
    ],
    [
      session.lifecycle === 'live' && capabilities.open && { id: 'push', label: t('Push branch…'), icon: <Upload size={14} />, run: () => desktop.set({ pushBranchFor: id }) },
      capabilities.move_session && session.verdict.move_session === 'ready' && session.workspace_id
        ? { id: 'move', label: t('Move to another target…'), icon: <MoveRight size={14} />, run: () => ui.navigate({ name: 'move', workspaceId: session.workspace_id ?? '', sessionId: id }) }
        : undefined,
      capabilities.rename && { id: 'rename', label: t('Rename…'), icon: <Pencil size={14} />, run: () => modal('rename') },
      capabilities.change_workspace && session.verdict.change_workspace === 'ready' && { id: 'workspace', label: t('Change workspace…'), icon: <FolderInput size={14} />, run: () => modal('change-workspace') },
      capabilities.container_settings && session.lifecycle === 'live' && { id: 'container', label: t('Container settings…'), icon: <SlidersHorizontal size={14} />, run: () => modal('container-settings') },
    ],
    [
      capabilities.restart && session.verdict.restart === 'ready' && { id: 'restart', label: t('Restart'), icon: <RotateCcw size={14} />, run: () => run({ action: 'restart', session_id: id }, reason => tf('Could not restart: %s', reason)) },
      capabilities.suspend && session.lifecycle === 'live' && { id: 'suspend', label: t('Suspend…'), icon: <PauseCircle size={14} />, run: () => modal('suspend') },
      capabilities.destroy && { id: 'destroy', label: t('Destroy…'), icon: <Trash2 size={14} />, danger: true, run: () => modal('destroy') },
    ],
    [{ id: 'copy', label: t('Copy session ID'), icon: <Copy size={14} />, run: () => void copySessionId(id) }],
  ];
  return groups.map(group => group.filter((item): item is MenuItem => Boolean(item))).filter(group => group.length > 0);
}

/**
 * Push the session's current commit to a branch on the repository's push
 * remote, through the daemon's export route. The daemon refuses when the
 * session is mid-turn or has no remote, and says why; that reason is shown.
 */
function PushBranchDialog({ session, onClose }: { session: SessionRow; onClose: () => void }) {
  const current = session.detail === false ? undefined : session.branch;
  const [branch, setBranch] = useState(current ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const push = async () => {
    setBusy(true);
    setError(null);
    try {
      const result = await apiFetch<{ branch: string; remote: string }>(`/api/v1/sessions/${encodeURIComponent(session.id)}/export`, {
        method: 'POST',
        json: { kind: 'branch', branch: branch.trim() },
      });
      useUiStore.getState().pushToast('success', tf('Pushed %s to %s.', result.branch, result.remote));
      onClose();
    } catch (failure) {
      setError(describeError(failure));
      setBusy(false);
    }
  };
  return (
    <div className="fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[16vh]" onMouseDown={onClose}>
      <form
        role="dialog"
        aria-label={t('Push branch')}
        className="h-fit w-[440px] rounded-lg border border-line bg-surface p-4 shadow-2xl"
        onMouseDown={event => event.stopPropagation()}
        onSubmit={event => {
          event.preventDefault();
          void push();
        }}
      >
        <h2 className="text-[15px] font-semibold">{t('Push branch')}</h2>
        <p className="mt-1 truncate text-[12px] text-muted">{session.title || session.id}</p>
        <p className="mt-1 text-[12px] text-muted">
          {t("Pushes the session's committed work to this branch on the repository's push remote. Uncommitted changes stay in the session.")}
        </p>
        <input
          autoFocus
          value={branch}
          onChange={event => setBranch(event.target.value)}
          placeholder={t('Branch name, for example fix/login')}
          aria-label={t('Branch name')}
          className="mt-3 h-8 w-full rounded border border-line bg-bg px-2 font-mono text-[12px] outline-none focus:border-accent"
        />
        {error && <p role="alert" className="mt-2 text-[12px] text-danger">{error}</p>}
        <div className="mt-3 flex justify-end gap-2">
          <Button onClick={onClose}>{t('Cancel')}</Button>
          <button type="submit" disabled={busy || !branch.trim()} className="inline-flex h-7 items-center gap-1.5 rounded bg-accent px-3 text-[12px] font-medium text-accent-fg disabled:opacity-50">
            {busy && <LoaderCircle size={13} className="animate-spin" aria-hidden />} {t('Push')}
          </button>
        </div>
      </form>
    </div>
  );
}

const EDGE = 8;

function Popup({ menu, session }: { menu: SessionMenuAnchor; session: SessionRow }) {
  const box = useRef<HTMLDivElement>(null);
  /** What had the keyboard before the menu took it, so closing the menu can hand it back. */
  const opener = useRef<Element | null>(null);
  const [place, setPlace] = useState<{ left: number; top: number } | null>(null);
  const groups = menuGroups(session, menu.from);
  const count = groups.reduce((sum, group) => sum + group.length, 0);
  const close = () => useDesktop.getState().set({ sessionMenu: null });
  const dismiss = () => {
    close();
    // A row's handle is only drawn while the pointer is on its row, so the row takes the focus for it.
    const back = opener.current?.closest<HTMLElement>('[data-session]') ?? opener.current;
    if (back instanceof HTMLElement && back.isConnected) back.focus();
  };

  // The menu is measured where it will be drawn, then kept inside the window:
  // a row near the bottom edge opens its menu upward instead of off screen.
  // React applies the placement before the browser paints, so the unplaced
  // menu is never seen. It must not be hidden meanwhile: the effect below
  // focuses its first item, and a hidden element cannot take the focus.
  useLayoutEffect(() => {
    const node = box.current;
    if (!node) return;
    const { width, height } = node.getBoundingClientRect();
    const left = menu.align === 'end' ? menu.x - width : menu.x;
    setPlace({
      left: Math.max(EDGE, Math.min(left, window.innerWidth - width - EDGE)),
      top: Math.max(EDGE, Math.min(menu.y, window.innerHeight - height - EDGE)),
    });
  }, [menu, count]);

  useEffect(() => {
    const items = () => [...(box.current?.querySelectorAll<HTMLElement>('[role="menuitem"]') ?? [])];
    // Only what had the focus before the menu did: this effect can run again while the menu is open.
    if (!box.current?.contains(document.activeElement)) opener.current = document.activeElement;
    // While the menu is open the keyboard is its own: the window's
    // single-letter shortcuts would otherwise walk the sidebar underneath it,
    // also after a row update removed the item that had the focus.
    const onKey = (event: KeyboardEvent) => {
      event.stopPropagation();
      const all = items();
      const at = all.indexOf(document.activeElement as HTMLElement);
      const next = { ArrowDown: at + 1, ArrowUp: Math.max(at, 0) - 1, Home: 0, End: all.length - 1 }[event.key];
      if (next !== undefined) {
        event.preventDefault();
        all[(next + all.length) % all.length]?.focus();
      } else if (event.key === 'Escape' || event.key === 'Tab') {
        event.preventDefault();
        dismiss();
      }
    };
    // The anchor is a point on screen; it means nothing once the window changes.
    window.addEventListener('keydown', onKey, true);
    window.addEventListener('resize', close);
    window.addEventListener('blur', close);
    return () => {
      window.removeEventListener('keydown', onKey, true);
      window.removeEventListener('resize', close);
      window.removeEventListener('blur', close);
    };
  }, [menu]);

  // The first item has the keyboard when the menu opens, and an item takes it
  // again whenever a row update removes the one that had it, so Enter always
  // has something to run. Declared after the effect that records the opener.
  useEffect(() => {
    if (!box.current?.contains(document.activeElement)) {
      box.current?.querySelector<HTMLElement>('[role="menuitem"]')?.focus({ preventScroll: true });
    }
  });

  return (
    <>
      {/* A click outside only closes the menu. A right-click closes it on the press, so the context
          menu request that follows lands on what is underneath: another row's menu opens in its place. */}
      <div className="fixed inset-0 z-40" aria-hidden onClick={close} onMouseDown={event => event.button !== 0 && close()} />
      <div
        ref={box}
        role="menu"
        aria-label={tf('Actions for %s', session.title || session.id)}
        // A press on the title or a divider must not take the focus off the items.
        onMouseDown={event => event.preventDefault()}
        style={{ left: place?.left ?? 0, top: place?.top ?? 0, maxHeight: `calc(100vh - ${2 * EDGE}px)` }}
        className="fixed z-50 w-60 overflow-y-auto rounded-md border border-line bg-surface py-1 shadow-xl"
      >
        {menu.from === 'row' && (
          <p className="truncate border-b border-line px-3 pb-1.5 pt-1 text-[11px] font-semibold text-muted" title={session.title}>
            {session.title || session.id}
          </p>
        )}
        {groups.map((group, index) => (
          <div key={group[0].id} className={index > 0 ? 'mt-1 border-t border-line pt-1' : menu.from === 'row' ? 'pt-1' : ''}>
            {group.map(item => (
              <button
                key={item.id}
                type="button"
                role="menuitem"
                onClick={() => {
                  // The opener gets the keyboard back first; an action that opens a dialog then moves it there.
                  dismiss();
                  item.run();
                }}
                className={`flex w-full items-center gap-2 px-3 py-1.5 text-left outline-none hover:bg-raised focus-visible:bg-raised ${item.danger ? 'text-danger' : ''}`}
              >
                <span className="text-muted" aria-hidden>{item.icon}</span>
                {item.label}
              </button>
            ))}
          </div>
        ))}
      </div>
    </>
  );
}

function PendingPopup({ menu, error }: { menu: SessionMenuAnchor; error?: string }) {
  const close = () => useDesktop.getState().set({ sessionMenu: null });
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(); }
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, []);
  return (
    <>
      <div className="fixed inset-0 z-40" aria-hidden onClick={close} />
      <div role="menu" style={{ left: Math.max(EDGE, Math.min(menu.align === 'end' ? menu.x - 240 : menu.x, window.innerWidth - 240 - EDGE)), top: Math.max(EDGE, Math.min(menu.y, window.innerHeight - 100)) }} className="fixed z-50 w-60 rounded-md border border-line bg-surface p-3 shadow-xl">
        {error ? <><p role="alert" className="text-danger">{error}</p><button type="button" role="menuitem" onClick={() => void useSessionStore.getState().ensureSessionDetail(menu.sessionId, { force: true }).catch(() => {})}>{t('Retry')}</button></> : <p role="status">{t('Loading…')}</p>}
      </div>
    </>
  );
}

/** Draws the open session menu and the Push branch dialog it can start. Mounted once, by the app. */
export function SessionMenuHost() {
  const menu = useDesktop(state => state.sessionMenu);
  const pushId = useDesktop(state => state.pushBranchFor);
  const storeSession = useSessionStore(state => (menu ? selectSessionRow(state, menu.sessionId) : undefined));
  const pushing = useSessionStore(state => (pushId ? selectSessionRow(state, pushId) : undefined));
  const menuId = menu?.sessionId;
  const menuStale = useSessionStore(state => (menuId ? state.staleDetailIds[menuId] === true : false));
  const menuLoading = useSessionStore(state => (menuId ? state.detailLoadingIds[menuId] === true : false));
  const menuError = useSessionStore(state => (menuId ? state.detailErrors[menuId] : undefined));
  const session = storeSession ?? (menuError ? undefined : menu?.row);
  useEffect(() => {
    if (!menuId) return;
    const release = retainSessionDetail(menuId);
    const store = useSessionStore.getState();
    if (!store.sessionsById[menuId]) void store.ensureSessionDetail(menuId).catch(() => {});
    return release;
  }, [menuId]);
  useEffect(() => (pushId ? retainSessionDetail(pushId) : undefined), [pushId]);
  useEffect(() => {
    if (menuId && menuStale) void useSessionStore.getState().ensureSessionDetail(menuId).catch(() => {});
  }, [menuId, menuStale]);
  // A session that goes away takes its menu and its dialog with it.
  useEffect(() => {
    const current = useSessionStore.getState();
    if (menu && !session && !menuLoading && !menuError && !current.detailLoadingIds[menu.sessionId] && !current.detailErrors[menu.sessionId] && !selectSessionRow(current, menu.sessionId)) useDesktop.getState().set({ sessionMenu: null });
    if (pushId && !pushing) useDesktop.getState().set({ pushBranchFor: null });
  }, [menu, session, menuLoading, menuError, pushId, pushing]);
  return (
    <>
      {menu && session && <Popup menu={menu} session={session} />}
      {menu && !session && (menuLoading || menuError) && <PendingPopup menu={menu} error={menuError} />}
      {pushing && <PushBranchDialog key={pushing.id} session={pushing} onClose={() => useDesktop.getState().set({ pushBranchFor: null })} />}
    </>
  );
}
