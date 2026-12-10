import { useEffect, useMemo, useState } from 'react';
import { BarChart3, Bell, Columns2, Gauge, Monitor, Moon, PanelLeft, PanelRight, Search, Server, Smartphone, SquareTerminal, Sun } from 'lucide-react';
import type { SessionRow } from '@/api/types';
import { useAttentionCount } from '@/components/shell/useSessionSelectors';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore, type Route, type Theme } from '@/stores/useUiStore';
import { bridge, isMac, MOD, type ConnectionState } from './bridge';
import { lastActivityMs, projectOf, rank } from './model';
import { useDesktop } from './store';
import { AttentionGlyph, IconButton } from './ui';

const THEME_NEXT: Record<Theme, Theme> = { system: 'dark', dark: 'light', light: 'system' };
const THEME_ICON = { system: Monitor, dark: Moon, light: Sun };

export function TitleBar() {
  const sidebarOpen = useDesktop(state => state.sidebarOpen);
  const panel = useDesktop(state => state.panel);
  const split = useDesktop(state => state.splitId !== null);
  const terminal = useDesktop(state => state.terminalOpen);
  const set = useDesktop(state => state.set);
  const theme = useUiStore(state => state.theme);
  const route = useUiStore(state => state.route.name);
  const attention = useAttentionCount();
  const navigate = (next: Route) => useUiStore.getState().navigate(next);
  const ThemeIcon = THEME_ICON[theme];
  return (
    // macOS draws its window buttons over the left edge of a hidden title bar.
    <div className={`drag-region flex h-10 shrink-0 items-center gap-1 border-b border-line bg-surface pr-2 ${isMac && bridge ? 'pl-20' : 'pl-2'}`}>
      <IconButton title={`Toggle sidebar (${MOD} B)`} active={sidebarOpen} onClick={() => set({ sidebarOpen: !sidebarOpen })}><PanelLeft size={15} /></IconButton>
      <span className="px-1 font-semibold tracking-wide">Mjolnir</span>
      <button
        type="button"
        onClick={() => set({ paletteOpen: true })}
        className="mx-auto flex h-7 w-[420px] max-w-[36vw] items-center gap-2 rounded border border-line bg-bg px-2 text-[12px] text-muted hover:border-muted"
      >
        <Search size={13} aria-hidden /> Search sessions and commands
        <span className="ml-auto"><kbd>{MOD} K</kbd></span>
      </button>
      <span className="relative">
        <IconButton title="Priority" active={route === 'priority'} onClick={() => navigate({ name: 'priority' })}><Bell size={15} /></IconButton>
        {attention > 0 && <span className="pointer-events-none absolute -right-0.5 -top-0.5 min-w-4 rounded-full bg-danger px-1 text-center text-[10px] font-semibold leading-4 text-white">{attention}</span>}
      </span>
      <IconButton title="Targets" active={route === 'targets'} onClick={() => navigate({ name: 'targets' })}><Server size={15} /></IconButton>
      <IconButton title="Quota" active={route === 'quota'} onClick={() => navigate({ name: 'quota' })}><Gauge size={15} /></IconButton>
      <IconButton title="Usage" active={route === 'usage'} onClick={() => navigate({ name: 'usage' })}><BarChart3 size={15} /></IconButton>
      <button
        type="button"
        title="Open on your phone"
        onClick={() => set({ phoneOpen: true })}
        className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded px-2 text-[12px] text-muted hover:bg-raised hover:text-fg"
      >
        <Smartphone size={14} aria-hidden /> Phone
      </button>
      <span className="mx-1 h-4 w-px bg-line" aria-hidden />
      <IconButton title="Terminal (Ctrl `)" active={terminal} onClick={() => set({ terminalOpen: !terminal })}><SquareTerminal size={15} /></IconButton>
      <IconButton title={`Split view (${MOD} \\)`} active={split} onClick={() => window.dispatchEvent(new CustomEvent('mj-command', { detail: 'toggle-split' }))}><Columns2 size={15} /></IconButton>
      <IconButton title={`Changes, review and agents (${MOD} D)`} active={panel !== null} onClick={() => set({ panel: panel ? null : 'changes' })}><PanelRight size={15} /></IconButton>
      <IconButton title={`Theme: ${theme}`} onClick={() => useUiStore.getState().setTheme(THEME_NEXT[theme])}><ThemeIcon size={15} /></IconButton>
    </div>
  );
}

function useConnections(): ConnectionState | null {
  const [state, setState] = useState<ConnectionState | null>(null);
  useEffect(() => {
    void bridge?.state().then(setState);
  }, []);
  return state;
}

export function StatusBar({ onConnections }: { onConnections: () => void }) {
  const rows = useSessionStore(state => state.sessionsById);
  const meta = useSessionStore(state => state.meta);
  const status = useSessionStore(state => (state.upgrading ? 'upgrading' : state.streamStatus));
  const connections = useConnections();
  const set = useDesktop(state => state.set);
  const all = Object.values(rows);
  const you = all.filter(row => rank(row.attention) <= 2).length;
  const working = all.filter(row => row.verdict.working).length;
  const active = connections?.connections.find(item => item.id === connections.activeId);
  const live = status === 'live';
  const quotas = (meta?.profiles ?? []).filter(profile => profile.quota?.windows?.some(window => window.percent_used !== undefined));
  return (
    <div className="flex h-7 shrink-0 items-center gap-4 border-t border-line bg-surface px-3 text-[11px] text-muted">
      <button type="button" onClick={onConnections} disabled={!bridge} title="Daemon connection" className="flex items-center gap-1.5 enabled:hover:text-fg">
        <span className={`size-1.5 rounded-full ${live ? 'bg-ok' : 'animate-pulse bg-warn'}`} aria-hidden />
        {active?.name ?? 'Daemon'}
        <span className="opacity-70">
          {live ? (meta?.server_version ? 'mj ' + meta.server_version.split('+')[0] : 'connected') : status === 'upgrading' ? 'upgrading…' : 'reconnecting…'}
        </span>
      </button>
      <button type="button" onClick={() => set({ groupBy: 'attention', sidebarOpen: true })} className="hover:text-fg">
        <span className={you ? 'font-semibold text-warn' : ''}>{you} need you</span> · {working} working · {all.length} sessions
      </button>
      <button type="button" onClick={() => set({ phoneOpen: true })} title="Show the QR code and address that open these sessions on a phone" className="flex items-center gap-1 hover:text-fg">
        <Smartphone size={11} aria-hidden /> Open on phone
      </button>
      <span className="ml-auto flex min-w-0 items-center gap-4 overflow-hidden">
        {quotas.slice(0, 4).map(profile => {
          const windows = profile.quota?.windows ?? [];
          const worst = windows.reduce((max, window) => Math.max(max, window.percent_used ?? 0), 0);
          return (
            <button
              key={profile.id}
              type="button"
              onClick={() => useUiStore.getState().navigate({ name: 'quota' })}
              title={windows.map(window => `${window.label}: ${Math.round(window.percent_used ?? 0)}% used`).join(' · ')}
              className="flex shrink-0 items-center gap-1.5 hover:text-fg"
            >
              {profile.id}
              <span className="h-1.5 w-12 overflow-hidden rounded-full bg-line">
                <span className={`block h-full ${worst > 80 ? 'bg-danger' : worst > 60 ? 'bg-warn' : 'bg-ok'}`} style={{ width: Math.min(100, worst) + '%' }} />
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
  const { set, open } = useDesktop.getState();
  const [query, setQuery] = useState('');
  const [index, setIndex] = useState(0);
  const close = () => set({ paletteOpen: false });
  const commands = useMemo<Command[]>(() => {
    const navigate = (route: Route) => useUiStore.getState().navigate(route);
    const emit = (name: string) => window.dispatchEvent(new CustomEvent('mj-command', { detail: name }));
    const actions: Command[] = [
      { id: 'new', label: 'New session…', hint: 'N', run: () => emit('new-session') },
      { id: 'resume', label: 'Resume a suspended session…', run: () => emit('resume-session') },
      { id: 'split', label: 'Toggle split view', hint: MOD + ' \\', run: () => emit('toggle-split') },
      { id: 'terminal', label: 'Toggle terminal', hint: 'Ctrl `', run: () => emit('toggle-terminal') },
      { id: 'dictate', label: 'Start or stop dictation', hint: MOD + ' Shift M', run: () => emit('dictate') },
      { id: 'phone', label: 'Open on your phone…', run: () => emit('phone') },
      { id: 'changes', label: 'Show changes', hint: MOD + ' D', run: () => set({ panel: 'changes' }) },
      { id: 'review', label: 'Show review', run: () => set({ panel: 'review' }) },
      { id: 'agents', label: 'Show sub-agents', run: () => set({ panel: 'agents' }) },
      { id: 'info', label: 'Show session info', run: () => set({ panel: 'info' }) },
      { id: 'inbox', label: 'Group sessions by attention (inbox)', run: () => set({ groupBy: 'attention' }) },
      { id: 'project', label: 'Group sessions by project', run: () => set({ groupBy: 'project' }) },
      { id: 'target', label: 'Group sessions by target', run: () => set({ groupBy: 'target' }) },
      { id: 'priority', label: 'Open priority', run: () => navigate({ name: 'priority' }) },
      { id: 'targets', label: 'Open targets', run: () => navigate({ name: 'targets' }) },
      { id: 'quota', label: 'Open quota', run: () => navigate({ name: 'quota' }) },
      { id: 'usage', label: 'Open usage', run: () => navigate({ name: 'usage' }) },
      { id: 'settings', label: 'Open settings', run: () => navigate({ name: 'settings', path: [] }) },
      ...(bridge ? [{ id: 'connections', label: 'Daemon connections…', run: onConnections }] : []),
    ];
    const jump: Command[] = Object.values(rows)
      .sort((a, b) => rank(a.attention) - rank(b.attention) || lastActivityMs(b) - lastActivityMs(a))
      .map(row => ({ id: 's:' + row.id, label: row.title || row.id, hint: projectOf(row) + ' · ' + row.target_id, row, run: () => open(row.id) }));
    const needle = query.trim().toLowerCase();
    return [...jump, ...actions].filter(command => !needle || (command.label + ' ' + (command.hint ?? '')).toLowerCase().includes(needle));
  }, [query, rows, open, set, onConnections]);
  const active = Math.min(index, Math.max(commands.length - 1, 0));
  const run = (command?: Command) => {
    if (!command) return;
    close();
    command.run();
  };
  return (
    <div className="fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[12vh]" onMouseDown={close}>
      <div role="dialog" aria-label="Command palette" className="h-fit w-[620px] overflow-hidden rounded-lg border border-line bg-surface shadow-2xl" onMouseDown={event => event.stopPropagation()}>
        <input
          autoFocus
          value={query}
          onChange={event => {
            setQuery(event.target.value);
            setIndex(0);
          }}
          onKeyDown={event => {
            if (event.key === 'ArrowDown') { event.preventDefault(); setIndex(Math.min(active + 1, commands.length - 1)); }
            if (event.key === 'ArrowUp') { event.preventDefault(); setIndex(Math.max(active - 1, 0)); }
            if (event.key === 'Enter') run(commands[active]);
            if (event.key === 'Escape') { event.stopPropagation(); close(); }
          }}
          placeholder="Jump to a session or run a command"
          aria-label="Search sessions and commands"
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
              onMouseMove={() => setIndex(i)}
              onClick={() => run(command)}
              className={`flex w-full items-center gap-2 px-4 py-1.5 text-left ${i === active ? 'bg-raised' : ''}`}
            >
              {command.row ? <AttentionGlyph attention={command.row.attention} /> : <span className="w-4 text-center text-muted" aria-hidden>›</span>}
              <span className="truncate">{command.label}</span>
              {command.hint && <span className="ml-auto shrink-0 text-[11px] text-muted">{command.hint}</span>}
            </button>
          ))}
          {commands.length === 0 && <p className="px-4 py-6 text-center text-muted">Nothing matches.</p>}
        </div>
      </div>
    </div>
  );
}
