import { useEffect, useLayoutEffect, useMemo, useState } from 'react';
import { flushSync } from 'react-dom';
import { BarChart3, Bell, CircleHelp, Columns2, Download, Gauge, LoaderCircle, Monitor, Moon, PanelLeft, PanelRight, Search, Server, Settings, Smartphone, SquareTerminal, Sun } from 'lucide-react';
import type { SessionRow } from '@/api/types';
import { quotaRemainingPercent } from '@/features/quota/quotaReading';
import { useViewerSessionsPage } from '@/features/useViewerSessionsPage';
import { useDecisionInbox } from './useDecisionInbox';
import { useActivitySinceViewed } from '@/stores/activitySinceViewed';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore, type Route, type Theme } from '@/stores/useUiStore';
import { t, tc, tf, tn } from '@/l10n';
import { AwayButton, goAfk } from './Away';
import { bridge, connectionName, MOD, type AppUpdateState } from './bridge';
import { displayAttention, effectiveAttention, isSuspending, lastActivityMs, projectOf, rank, visibleDecisionCounts } from './model';
import { useConnections } from './Runtimes';
import { openPriority } from './sessionNavigation';
import { useDesktop } from './store';
import { AttentionGlyph, IconButton } from './ui';

interface Shortcut {
  command: string;
  /** `KeyboardEvent.key`, lower case. */
  key: string;
  /** Held with Ctrl or Cmd, so it also works while typing. */
  mod?: boolean;
  /** Held with Ctrl on every platform, macOS too, as editors do for the terminal. It also works while typing. */
  ctrl?: boolean;
  /** This shortcut also works in inputs. The composer handles its own sends. */
  scope?: 'anywhere' | 'composer';
  /** Held with Shift as well. */
  shift?: boolean;
  /** `KeyboardEvent.code` to match in place of `key`, for a key whose character moves between keyboard layouts. */
  code?: string;
  /** What it does, in the language shown when it is drawn. */
  label: () => string;
}

/** Every key the shell answers. The key handler, the button and palette hints and the help dialog all read this list. */
export const SHORTCUTS: Shortcut[] = [
  { command: 'palette', key: 'k', mod: true, label: () => t('Search sessions and commands') },
  { command: 'find', key: 'f', mod: true, label: () => t('Find in page') },
  { command: 'recent', key: 'tab', ctrl: true, label: () => t('Switch to recent session') },
  { command: 'recent-reverse', key: 'tab', ctrl: true, shift: true, label: () => t('Cycle recent sessions in reverse') },
  { command: 'focus-pane', key: 'f6', scope: 'anywhere', label: () => t('Focus other conversation') },
  { command: 'send-next', key: 'enter', mod: true, shift: true, scope: 'composer', label: () => t('Send & Next') },
  { command: 'priority', key: 'p', mod: true, label: () => t('Open priority') },
  { command: 'toggle-sidebar', key: 'b', mod: true, label: () => t('Toggle sidebar') },
  { command: 'toggle-panel', key: 'd', mod: true, label: () => t('Toggle changes, review and agents') },
  { command: 'toggle-split', key: '\\', mod: true, label: () => t('Toggle split view') },
  { command: 'toggle-terminal', key: '`', code: 'Backquote', ctrl: true, label: () => t('Toggle terminal') },
  { command: 'dictate', key: 'm', mod: true, shift: true, label: () => t('Start or stop dictation') },
  { command: 'settings', key: ',', mod: true, label: () => t('Open settings') },
  { command: 'shortcuts', key: '/', mod: true, label: () => t('Show keyboard shortcuts') },
  { command: 'go-afk', key: 'l', mod: true, label: () => t('Go AFK') },
  { command: 'new-session', key: 'n', label: () => t('New session') },
  { command: 'next-session', key: 'j', label: () => t('Next session in the sidebar') },
  { command: 'previous-session', key: 'k', label: () => t('Previous session in the sidebar') },
  { command: 'session-menu', key: '.', label: () => t('Actions for the session on screen') },
  { command: 'page-back', key: 'escape', label: () => t('Leave a page') },
];

/** How a command's shortcut is written for the person: "Ctrl K", "N". */
export function shortcutKeys(command: string): string {
  const shortcut = SHORTCUTS.find(item => item.command === command);
  if (!shortcut) return '';
  const key = ({ escape: 'Esc', enter: 'Enter', tab: 'Tab' } as Record<string, string>)[shortcut.key] ?? shortcut.key.toUpperCase();
  const held = shortcut.ctrl ? 'Ctrl ' : shortcut.mod ? `${MOD} ` : '';
  return `${held}${shortcut.shift ? 'Shift ' : ''}${key}`;
}

const THEME_NEXT: Record<Theme, Theme> = { system: 'dark', dark: 'light', light: 'system' };
const THEME_ICON = { system: Monitor, dark: Moon, light: Sun };
const THEME_NAME: Record<Theme, () => string> = {
  system: () => tc('theme', 'System'),
  dark: () => tc('theme', 'Dark'),
  light: () => tc('theme', 'Light'),
};

/** The title bar's update control: download progress, then one click to install the new version and reopen. */
function UpdateButton() {
  const [update, setUpdate] = useState<AppUpdateState>({ phase: 'idle' });
  useEffect(() => {
    if (!bridge) return;
    let live = true;
    // A change reported while this was on its way is newer; keep it.
    void bridge.appUpdate().then(now => live && setUpdate(current => current.phase === 'idle' ? now : current));
    const off = bridge.onAppUpdate(setUpdate);
    return () => {
      live = false;
      off();
    };
  }, []);
  if (update.phase === 'idle') return null;
  if (update.phase === 'downloading') {
    return (
      <span
        title={tf('Downloading version %s of this app. Choose Restart to update when it finishes; your sessions keep running.', update.version)}
        className="inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap px-2 text-[12px] text-muted"
      >
        <Download size={13} aria-hidden />
        {update.percent === null ? t('Downloading update…') : tf('Downloading %d%%', update.percent)}
      </span>
    );
  }
  if (update.phase === 'installing') {
    return (
      <button
        type="button"
        disabled
        title={tf('Installing version %s of this app. Mjolnir will reopen when it finishes. Your sessions keep running.', update.version)}
        className="inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border border-line px-2 text-[12px] font-medium text-muted"
      >
        <LoaderCircle size={13} className="animate-spin" aria-hidden /> {t('Installing update…')}
      </button>
    );
  }
  return (
    <button
      type="button"
      onClick={() => bridge?.restartToUpdate()}
      title={tf('Version %s of this app is downloaded. Restarting installs it and reopens Mjolnir. Your sessions keep running.', update.version)}
      className="inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border border-accent px-2 text-[12px] font-medium text-accent hover:bg-raised"
    >
      <Download size={13} aria-hidden /> {t('Restart to update')}
    </button>
  );
}

export function TitleBar() {
  const sidebarOpen = useDesktop(state => state.sidebarOpen);
  const panel = useDesktop(state => state.panel);
  const split = useDesktop(state => state.splitRoute !== null);
  const terminal = useDesktop(state => state.terminalOpen);
  const shortcutsOpen = useDesktop(state => state.shortcutsOpen);
  const set = useDesktop(state => state.set);
  const theme = useUiStore(state => state.theme);
  const route = useUiStore(state => state.route.name);
  const unseen = useActivitySinceViewed();
  const decisions = useDecisionInbox().count;
  const attention = decisions > 0 ? decisions : unseen;
  const navigate = (next: Route) => useUiStore.getState().navigate(next);
  const ThemeIcon = THEME_ICON[theme];
  return (
    // macOS draws its window buttons over the left edge of a hidden title bar.
    <div className="drag-region titlebar-insets flex h-10 shrink-0 items-center gap-1 border-b border-line bg-surface">
      <IconButton title={tf('Toggle sidebar (%s)', shortcutKeys('toggle-sidebar'))} active={sidebarOpen} onClick={() => set({ sidebarOpen: !sidebarOpen })}><PanelLeft size={15} /></IconButton>
      <span className="px-1 font-semibold tracking-wide">Mjolnir</span> {/* l10n-ignore: the product name */}
      <button
        type="button"
        onClick={() => set({ paletteOpen: true })}
        className="mx-auto flex h-7 w-[420px] max-w-[36vw] items-center gap-2 rounded border border-line bg-bg px-2 text-[12px] text-muted hover:border-muted"
      >
        <Search size={13} aria-hidden /> {t('Search sessions and commands')}
        <span className="ml-auto"><kbd>{shortcutKeys('palette')}</kbd></span>
      </button>
      <UpdateButton />
      <AwayButton shortcut={shortcutKeys('go-afk')} />
      <span className="relative">
        <IconButton title={tf('Priority (%s)', shortcutKeys('priority'))} active={route === 'priority'} onClick={() => openPriority(decisions > 0 ? { tab: 'decisions' } : unseen > 0 ? { tab: 'activity' } : undefined)}><Bell size={15} /></IconButton>
        {attention > 0 && <span className="pointer-events-none absolute -right-0.5 -top-0.5 min-w-4 rounded-full bg-danger px-1 text-center text-[10px] font-semibold leading-4 text-white">{attention}</span>}
      </span>
      <IconButton title={t('Targets')} active={route === 'targets'} onClick={() => navigate({ name: 'targets' })}><Server size={15} /></IconButton>
      <IconButton title={t('Quota')} active={route === 'quota'} onClick={() => navigate({ name: 'quota' })}><Gauge size={15} /></IconButton>
      <IconButton title={t('Usage')} active={route === 'usage'} onClick={() => navigate({ name: 'usage' })}><BarChart3 size={15} /></IconButton>
      <IconButton title={tf('Settings (%s)', shortcutKeys('settings'))} active={route === 'settings'} onClick={() => navigate({ name: 'settings', path: [] })}><Settings size={15} /></IconButton>
      <button
        type="button"
        title={t('Open on your phone')}
        onClick={() => set({ phoneOpen: true })}
        className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded px-2 text-[12px] text-muted hover:bg-raised hover:text-fg"
      >
        <Smartphone size={14} aria-hidden /> {t('Phone')}
      </button>
      <span className="mx-1 h-4 w-px bg-line" aria-hidden />
      <IconButton title={tf('Terminal (%s)', shortcutKeys('toggle-terminal'))} active={terminal} onClick={() => set({ terminalOpen: !terminal })}><SquareTerminal size={15} /></IconButton>
      <IconButton title={tf('Split view (%s)', shortcutKeys('toggle-split'))} active={split} onClick={() => window.dispatchEvent(new CustomEvent('mj-command', { detail: 'toggle-split' }))}><Columns2 size={15} /></IconButton>
      <IconButton title={tf('Changes, review and agents (%s)', shortcutKeys('toggle-panel'))} active={panel !== null} onClick={() => set({ panel: panel ? null : 'changes' })}><PanelRight size={15} /></IconButton>
      <IconButton title={tf('Theme: %s', THEME_NAME[theme]())} onClick={() => useUiStore.getState().setTheme(THEME_NEXT[theme])}><ThemeIcon size={15} /></IconButton>
      <IconButton title={tf('Keyboard shortcuts (%s)', shortcutKeys('shortcuts'))} active={shortcutsOpen} onClick={() => set({ shortcutsOpen: !shortcutsOpen })}><CircleHelp size={15} /></IconButton>
    </div>
  );
}

export function StatusBar({ onConnections }: { onConnections: () => void }) {
  const rows = useSessionStore(state => state.sessionsById);
  const meta = useSessionStore(state => state.meta);
  const status = useSessionStore(state => (state.upgrading ? 'upgrading' : state.streamStatus));
  const connections = useConnections();
  const set = useDesktop(state => state.set);
  const all = Object.values(rows);
  const totalSessions = meta?.total_sessions ?? all.length;
  const activityCount = useActivitySinceViewed();
  const decisionCount = useDecisionInbox().count;
  const working = all.filter(row => row.verdict.working && !isSuspending(row)).length;
  const active = connections?.connections.find(item => item.id === connections.activeId);
  const live = status === 'live';
  const quotas = (meta?.profiles ?? []).filter(profile =>
    profile.quota?.windows?.some(window => quotaRemainingPercent(window) !== undefined),
  );
  return (
    <div className="flex h-7 shrink-0 items-center gap-4 border-t border-line bg-surface px-3 text-[11px] text-muted">
      <button type="button" onClick={onConnections} disabled={!bridge} title={t('Mjolnir this window shows: choose to switch to Mjolnir on another computer')} className="flex items-center gap-1.5 enabled:hover:text-fg">
        <span className={`size-1.5 rounded-full ${live ? 'bg-ok' : 'animate-pulse bg-warn'}`} aria-hidden />
        {active ? connectionName(active) : t('Daemon')}
        <span className="opacity-70">
          {live ? (meta?.server_version ? 'mj ' + meta.server_version.split('+')[0] : t('connected')) : status === 'upgrading' ? t('upgrading…') : t('reconnecting…')}
        </span>
      </button>
      <span className="flex items-center gap-1.5">
        <button type="button" onClick={() => openPriority({ tab: 'decisions' })} className={decisionCount ? 'font-semibold text-warn hover:underline' : 'hover:text-fg'}>
          {tn(decisionCount, '%d decision', '%d decisions', decisionCount)}
        </button>
        <span aria-hidden>·</span>
        <button
          type="button"
          onClick={() => openPriority({ tab: 'activity' })}
          title={tf('Priority (%s)', shortcutKeys('priority'))}
          className={activityCount ? 'font-semibold text-warn hover:underline' : 'hover:text-fg'}
        >
          {tf('Activity (%d)', activityCount)}
        </button>
        <span aria-hidden>·</span>
        <button type="button" onClick={() => set({ groupBy: 'attention', sidebarOpen: true })} className="hover:text-fg">
          {tn(working, '%d working', '%d working', working)} · {tn(totalSessions, '%d session', '%d sessions', totalSessions)}
        </button>
      </span>
      <button type="button" onClick={() => set({ phoneOpen: true })} title={t('Show the QR code and address that open these sessions on a phone')} className="flex items-center gap-1 hover:text-fg">
        <Smartphone size={11} aria-hidden /> {t('Open on phone')}
      </button>
      <span className="ml-auto flex min-w-0 items-center gap-4 overflow-hidden">
        {quotas.slice(0, 4).map(profile => {
          const readings = (profile.quota?.windows ?? []).flatMap(window => {
            const remaining = quotaRemainingPercent(window);
            return remaining === undefined ? [] : [{ label: window.label, remaining }];
          });
          const worst = Math.min(...readings.map(reading => reading.remaining));
          return (
            <button
              key={profile.id}
              type="button"
              onClick={() => useUiStore.getState().navigate({ name: 'quota' })}
              title={readings.map(reading => tf('%s: %d%% remaining', reading.label, Math.round(reading.remaining))).join(' · ')}
              className="flex shrink-0 items-center gap-1.5 hover:text-fg"
            >
              {profile.id}
              <span className="h-1.5 w-12 overflow-hidden rounded-full bg-line">
                <span className={`block h-full ${worst < 20 ? 'bg-danger' : worst < 40 ? 'bg-warn' : 'bg-ok'}`} style={{ width: Math.min(100, worst) + '%' }} />
              </span>
              {Math.round(worst)}%
            </button>
          );
        })}
      </span>
    </div>
  );
}

interface Command {
  id: string;
  label: string;
  hint?: string;
  row?: SessionRow;
  run: () => void;
}

export function CommandPalette({ onConnections }: { onConnections: () => void }) {
  const rows = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const { set, open } = useDesktop.getState();
  const [query, setQuery] = useState('');
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const trimmed = query.trim();
  const search = useViewerSessionsPage(
    trimmed ? { scope: 'search', q: trimmed } : null,
    { enabled: Boolean(trimmed), limit: 50 },
  );
  const close = () => set({ paletteOpen: false });
  const decisionCounts = useMemo(() => visibleDecisionCounts(decisionCards, rows), [decisionCards, rows]);
  const commands = useMemo<Command[]>(() => {
    const navigate = (route: Route) => useUiStore.getState().navigate(route);
    const emit = (name: string) => window.dispatchEvent(new CustomEvent('mj-command', { detail: name }));
    const actions: Command[] = [
      { id: 'new', label: t('New session…'), hint: shortcutKeys('new-session'), run: () => emit('new-session') },
      { id: 'afk', label: t('Go AFK'), hint: shortcutKeys('go-afk'), run: goAfk },
      { id: 'resume', label: t('Resume a suspended session…'), run: () => emit('resume-session') },
      { id: 'split', label: t('Toggle split view'), hint: shortcutKeys('toggle-split'), run: () => emit('toggle-split') },
      ...SHORTCUTS.filter(item => ['find', 'recent', 'focus-pane'].includes(item.command)).map(item => ({
        id: item.command, label: item.label(), hint: shortcutKeys(item.command),
        run: () => emit(item.command),
      })),
      { id: 'terminal', label: t('Toggle terminal'), hint: shortcutKeys('toggle-terminal'), run: () => emit('toggle-terminal') },
      { id: 'dictate', label: t('Start or stop dictation'), hint: shortcutKeys('dictate'), run: () => emit('dictate') },
      { id: 'phone', label: t('Open on your phone…'), run: () => emit('phone') },
      { id: 'changes', label: t('Show changes'), hint: shortcutKeys('toggle-panel'), run: () => set({ panel: 'changes' }) },
      { id: 'review', label: t('Show review'), run: () => set({ panel: 'review' }) },
      { id: 'agents', label: t('Show sub-agents'), run: () => set({ panel: 'agents' }) },
      { id: 'info', label: t('Show session info'), run: () => set({ panel: 'info' }) },
      { id: 'inbox', label: t('Group sessions by attention (inbox)'), run: () => set({ groupBy: 'attention' }) },
      { id: 'project', label: t('Group sessions by project'), run: () => set({ groupBy: 'project' }) },
      { id: 'target', label: t('Group sessions by target'), run: () => set({ groupBy: 'target' }) },
      { id: 'priority', label: t('Open priority'), hint: shortcutKeys('priority'), run: () => openPriority() },
      { id: 'targets', label: t('Open targets'), run: () => navigate({ name: 'targets' }) },
      // Settings offers the way back to the screen these were chosen from.
      { id: 'add-machine', label: t('Add machine…'), run: () => useUiStore.getState().addMachine(useUiStore.getState().route) },
      { id: 'detect-runtimes', label: t('Detect runtimes…'), run: () => useUiStore.getState().detectRuntimes(useUiStore.getState().route) },
      { id: 'quota', label: t('Open quota'), run: () => navigate({ name: 'quota' }) },
      { id: 'usage', label: t('Open usage'), run: () => navigate({ name: 'usage' }) },
      { id: 'settings', label: t('Open settings'), hint: shortcutKeys('settings'), run: () => navigate({ name: 'settings', path: [] }) },
      { id: 'shortcuts', label: t('Keyboard shortcuts'), hint: shortcutKeys('shortcuts'), run: () => set({ shortcutsOpen: true }) },
      ...(bridge ? [{ id: 'connections', label: t('Switch to Mjolnir on another computer…'), run: onConnections }] : []),
    ];
    const needle = trimmed.toLowerCase();
    // Live sessions are matched locally in real time; `scope=search` supplies excluded
    // stopped roots and parked children without consuming page budget on live rows.
    const liveMatches = Object.values(rows).filter(row => {
      if (!needle) return true;
      const label = row.title || row.id;
      const hint = projectOf(row) + ' · ' + row.target_id;
      return [
        row.title,
        row.id,
        row.project_label ?? '',
        row.display_location,
        row.target_id,
        label + ' ' + hint,
      ].some(text => text.toLowerCase().includes(needle));
    });
    const nonLiveMatches = trimmed ? search.rows.filter(row => !rows[row.id]) : [];
    const jump: Command[] = [...liveMatches, ...nonLiveMatches]
      .sort((a, b) => rank(effectiveAttention(a, decisionCounts)) - rank(effectiveAttention(b, decisionCounts)) || lastActivityMs(b) - lastActivityMs(a))
      .map(row => ({ id: 's:' + row.id, label: row.title || row.id, hint: projectOf(row) + ' · ' + row.target_id, row, run: () => open(row.id) }));
    const filteredActions = actions.filter(command => !needle || (command.label + ' ' + (command.hint ?? '')).toLowerCase().includes(needle));
    return [...jump, ...filteredActions];
  }, [trimmed, rows, search.rows, decisionCounts, open, set, onConnections]);
  const active = useMemo(() => {
    if (commands.length === 0) return -1;
    if (selectedId) {
      const found = commands.findIndex(command => command.id === selectedId);
      if (found >= 0) return found;
    }
    return 0;
  }, [commands, selectedId]);
  const activeId = active >= 0 ? commands[active].id : null;
  // Pin the currently highlighted command ID (initial match or fallback if the
  // prior item disappeared) so arriving async search results cannot shift Enter.
  useLayoutEffect(() => {
    if (activeId !== selectedId) setSelectedId(activeId);
  }, [activeId, selectedId]);
  const run = (command?: Command) => {
    if (!command) return;
    // Release the dialog's focus before a command checks for open dialogs.
    flushSync(close);
    command.run();
  };
  return (
    <div className="fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[12vh]" onMouseDown={close}>
      <div role="dialog" aria-label={t('Command palette')} className="h-fit w-[620px] overflow-hidden rounded-lg border border-line bg-surface shadow-2xl" onMouseDown={event => event.stopPropagation()}>
        <input
          autoFocus
          value={query}
          onChange={event => {
            setQuery(event.target.value);
            setSelectedId(null);
          }}
          onKeyDown={event => {
            if (event.key === 'ArrowDown') {
              event.preventDefault();
              if (commands.length > 0) setSelectedId(commands[Math.min(active + 1, commands.length - 1)].id);
            }
            if (event.key === 'ArrowUp') {
              event.preventDefault();
              if (commands.length > 0) setSelectedId(commands[Math.max(active - 1, 0)].id);
            }
            if (event.key === 'Enter' && active >= 0 && !event.nativeEvent.isComposing && event.keyCode !== 229) {
              // The command may focus a text area before Enter's default action.
              event.preventDefault();
              run(commands[active]);
            }
            if (event.key === 'Escape') { event.stopPropagation(); close(); }
          }}
          placeholder={t('Jump to a session or run a command')}
          aria-label={t('Search sessions and commands')}
          className="block w-full border-b border-line bg-transparent px-4 py-3 text-[14px] outline-none placeholder:text-muted"
        />
        <div className="max-h-[50vh] overflow-y-auto py-1">
          {commands.map((command, i) => (
            <button
              key={command.id}
              type="button"
              ref={node => {
                if (i === active) node?.scrollIntoView({ block: 'nearest' });
              }}
              onMouseMove={() => setSelectedId(command.id)}
              onClick={() => run(command)}
              className={`flex w-full items-center gap-2 px-4 py-1.5 text-left ${i === active ? 'bg-raised' : ''}`}
            >
              {command.row ? <AttentionGlyph {...displayAttention(command.row)} /> : <span className="w-4 text-center text-muted" aria-hidden>›</span>}
              <span className="truncate">{command.label}</span>
              {command.hint && <span className="ml-auto shrink-0 text-[11px] text-muted">{command.hint}</span>}
            </button>
          ))}
          {commands.length === 0 && !search.loading && !search.error && <p className="px-4 py-6 text-center text-muted">{t('Nothing matches.')}</p>}
          {search.loading && <p className="px-4 py-2 text-center text-[12px] text-muted" role="status">{t('Loading…')}</p>}
          {search.error && <button type="button" onClick={search.retry} className="block w-full px-4 py-2 text-left text-[12px] text-danger" role="alert">{search.error}</button>}
          {search.hasMore && <button type="button" disabled={search.loading} onClick={search.loadMore} className="block w-full px-4 py-2 text-left text-[12px] text-accent">{t('Load more')}</button>}
        </div>
      </div>
    </div>
  );
}

export function ShortcutsDialog() {
  const close = () => useDesktop.getState().set({ shortcutsOpen: false });
  useEffect(() => {
    // Captured at the window so Escape closes this dialog and nothing under it.
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.stopPropagation();
      close();
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, []);
  const groups = [
    { title: t('Anywhere'), items: SHORTCUTS.filter(item => item.scope !== 'composer' && (item.mod || item.ctrl || item.scope === 'anywhere')) },
    { title: t('In the message box'), items: SHORTCUTS.filter(item => item.scope === 'composer') },
    { title: t('When not typing'), items: SHORTCUTS.filter(item => !item.mod && !item.ctrl && !item.scope) },
  ];
  return (
    <div className="fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[10vh]" onMouseDown={close}>
      {/* Focused so keys typed while it is open do not reach the message box behind it. */}
      <div role="dialog" aria-label={t('Keyboard shortcuts')} tabIndex={-1} ref={node => node?.focus()} className="h-fit max-h-[80vh] w-[420px] overflow-y-auto rounded-lg border border-line bg-surface p-4 shadow-2xl outline-none" onMouseDown={event => event.stopPropagation()}>
        <h2 className="text-[15px] font-semibold">{t('Keyboard shortcuts')}</h2>
        {groups.map(group => (
          <section key={group.title} className="mt-3">
            <h3 className="text-[11px] font-semibold uppercase tracking-wide text-muted">{group.title}</h3>
            <ul className="mt-1 divide-y divide-line rounded border border-line">
              {group.items.map(item => (
                <li key={item.command} className="flex items-center gap-2 px-3 py-1.5">
                  <span className="min-w-0 flex-1 truncate">{item.label()}</span>
                  <kbd>{shortcutKeys(item.command)}</kbd>
                </li>
              ))}
            </ul>
          </section>
        ))}
      </div>
    </div>
  );
}
