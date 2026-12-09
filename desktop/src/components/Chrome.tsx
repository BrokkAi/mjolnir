import { useEffect, useMemo, useRef, useState } from 'react';
import { Columns2, Moon, PanelBottom, PanelLeft, PanelRight, Search, Sun, X } from 'lucide-react';
import { hosts, projects, quotas, terminalLines } from '../mock/fixtures';
import { rank, useApp, useSession } from '../state';
import { AttentionGlyph, Button, hostName, IconButton } from './ui';

const MOD = navigator.platform.toLowerCase().includes('mac') ? '⌘' : 'Ctrl';

export function TitleBar() {
  const sidebarOpen = useApp(state => state.sidebarOpen);
  const panel = useApp(state => state.panel);
  const terminalOpen = useApp(state => state.terminalOpen);
  const split = useApp(state => state.panes.length > 1);
  const theme = useApp(state => state.theme);
  const { set, toggleSplit } = useApp.getState();
  return (
    <div className="flex h-10 shrink-0 items-center gap-2 border-b border-line bg-surface px-2">
      <IconButton title={`Toggle sidebar (${MOD} B)`} active={sidebarOpen} onClick={() => set({ sidebarOpen: !sidebarOpen })}><PanelLeft size={15} /></IconButton>
      <span className="font-semibold tracking-wide">Mjolnir</span>
      <span className="rounded border border-line px-1.5 text-[10px] uppercase text-muted">mock</span>
      <button
        type="button"
        onClick={() => set({ paletteOpen: true })}
        className="mx-auto flex h-7 w-[420px] max-w-[40vw] items-center gap-2 rounded border border-line bg-bg px-2 text-[12px] text-muted hover:border-muted"
      >
        <Search size={13} /> Search sessions and commands
        <span className="ml-auto"><kbd>{MOD} K</kbd></span>
      </button>
      <IconButton title={`Split view (${MOD} \\)`} active={split} onClick={toggleSplit}><Columns2 size={15} /></IconButton>
      <IconButton title={`Toggle terminal (${MOD} J)`} active={terminalOpen} onClick={() => set({ terminalOpen: !terminalOpen })}><PanelBottom size={15} /></IconButton>
      <IconButton title={`Toggle changes and review (${MOD} D)`} active={panel !== null} onClick={() => set({ panel: panel ? null : 'changes' })}><PanelRight size={15} /></IconButton>
      <IconButton title="Switch theme" onClick={() => set({ theme: theme === 'dark' ? 'light' : 'dark' })}>{theme === 'dark' ? <Sun size={15} /> : <Moon size={15} />}</IconButton>
    </div>
  );
}

export function StatusBar() {
  const sessions = useApp(state => state.sessions);
  const set = useApp(state => state.set);
  const you = sessions.filter(session => rank(session.attention) <= 2).length;
  const working = sessions.filter(session => session.attention === 'working').length;
  return (
    <div className="flex h-7 shrink-0 items-center gap-4 border-t border-line bg-surface px-3 text-[11px] text-muted">
      <button type="button" onClick={() => set({ groupBy: 'attention', sidebarOpen: true })} className="flex items-center gap-1.5 hover:text-fg">
        <span className={you ? 'font-semibold text-warn' : ''}>{you} need you</span> · {working} working · {sessions.length} sessions
      </button>
      <button type="button" onClick={() => set({ groupBy: 'host', sidebarOpen: true })} className="flex items-center gap-3 hover:text-fg">
        {hosts.map(host => (
          <span key={host.id} title={`${host.detail} · daemon ${host.daemon}`} className="flex items-center gap-1.5">
            <span className={`h-1.5 w-1.5 rounded-full ${host.status === 'connected' ? 'bg-ok' : 'animate-pulse bg-warn'}`} />
            {host.name}
            <span className="opacity-70">{host.status === 'connected' ? host.daemon : 'reconnecting…'}</span>
          </span>
        ))}
      </button>
      <span className="ml-auto flex items-center gap-4">
        {quotas.map(quota => (
          <span key={quota.profile} title={`${quota.provider} · 5-hour window ${quota.window}% used, resets in ${quota.resets} · week ${quota.week}% used`} className="flex items-center gap-1.5">
            {quota.profile}
            <span className="h-1.5 w-12 overflow-hidden rounded-full bg-line">
              <span className={`block h-full ${quota.window > 60 ? 'bg-warn' : 'bg-ok'}`} style={{ width: quota.window + '%' }} />
            </span>
            {quota.window}%
            <span className={quota.week > 70 ? 'text-warn' : ''}>wk {quota.week}%</span>
          </span>
        ))}
      </span>
    </div>
  );
}

export function TerminalDrawer({ sessionId }: { sessionId: string }) {
  const session = useSession(sessionId);
  const set = useApp(state => state.set);
  const [lines, setLines] = useState<Record<string, string[]>>({});
  const [input, setInput] = useState('');
  const shown = [...(terminalLines[sessionId] ?? ['$ git status --short', session.files ? ` M ${session.files} files changed` : 'nothing to commit, working tree clean']), ...(lines[sessionId] ?? [])];
  const end = useRef<HTMLDivElement>(null);
  useEffect(() => {
    // Braces matter: newer Chromium returns a promise from scrollIntoView, and
    // React would take a returned value for the effect's cleanup.
    end.current?.scrollIntoView();
  }, [shown.length]);
  const prompt = `agent@${hostName(session)}:/workspace/${session.project} (${session.branch})`;
  return (
    <div className="flex h-56 shrink-0 flex-col border-t border-line bg-bg">
      <div className="flex h-8 shrink-0 items-center gap-2 border-b border-line bg-surface px-3 text-[12px]">
        <span className="font-medium">Terminal</span>
        <span className="truncate text-muted">{session.title} · {session.target} on {hostName(session)}</span>
        <span className="ml-auto"><IconButton title="Close terminal" onClick={() => set({ terminalOpen: false })}><X size={14} /></IconButton></span>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto px-3 py-2 font-mono text-[12px] leading-relaxed" onClick={event => event.currentTarget.querySelector('input')?.focus()}>
        {shown.map((line, index) => <div key={index} className={line.startsWith('$') ? 'text-fg' : 'text-muted'}>{line || ' '}</div>)}
        <form
          className="flex gap-2"
          onSubmit={event => {
            event.preventDefault();
            if (!input.trim()) return;
            setLines({ ...lines, [sessionId]: [...(lines[sessionId] ?? []), '$ ' + input, 'mock terminal: the real one is a shell in the session workspace'] });
            setInput('');
          }}
        >
          <span className="shrink-0 text-ok">{prompt}$</span>
          <input value={input} onChange={event => setInput(event.target.value)} className="min-w-0 flex-1 bg-transparent outline-none" aria-label="Terminal input" />
        </form>
        <div ref={end} />
      </div>
    </div>
  );
}

interface Command {
  id: string;
  label: string;
  hint?: string;
  run(): void;
}

export function CommandPalette() {
  const sessions = useApp(state => state.sessions);
  const { set, open, toggleSplit, notify } = useApp.getState();
  const [query, setQuery] = useState('');
  const [index, setIndex] = useState(0);
  const close = () => set({ paletteOpen: false });
  const commands = useMemo<Command[]>(() => {
    const state = useApp.getState();
    const actions: Command[] = [
      { id: 'new', label: 'New session…', hint: 'N', run: () => set({ newSessionOpen: true }) },
      { id: 'split', label: 'Toggle split view', hint: MOD + ' \\', run: toggleSplit },
      { id: 'changes', label: 'Show changes', hint: MOD + ' D', run: () => set({ panel: 'changes' }) },
      { id: 'review', label: 'Show review findings', run: () => set({ panel: 'review' }) },
      { id: 'both', label: 'Show changes with review findings inline', run: () => set({ panel: 'both' }) },
      { id: 'agents', label: 'Show sub-agents', run: () => set({ panel: 'agents' }) },
      { id: 'terminal', label: 'Toggle terminal', hint: MOD + ' J', run: () => set({ terminalOpen: !state.terminalOpen }) },
      { id: 'inbox', label: 'Group sessions by attention (inbox)', run: () => set({ groupBy: 'attention' }) },
      { id: 'project', label: 'Group sessions by project', run: () => set({ groupBy: 'project' }) },
      { id: 'host', label: 'Group sessions by host', run: () => set({ groupBy: 'host' }) },
      { id: 'connect', label: 'Connect to another daemon…', run: () => notify('Mock: would open the connections screen') },
      { id: 'theme', label: 'Switch theme', run: () => set({ theme: state.theme === 'dark' ? 'light' : 'dark' }) },
    ];
    const jump: Command[] = [...sessions]
      .sort((a, b) => rank(a.attention) - rank(b.attention))
      .map(session => ({ id: 's:' + session.id, label: session.title, hint: session.project + ' · ' + hostName(session), run: () => open(session.id) }));
    const needle = query.trim().toLowerCase();
    return [...jump, ...actions].filter(command => !needle || (command.label + ' ' + (command.hint ?? '')).toLowerCase().includes(needle));
  }, [query, sessions]);
  const active = Math.min(index, Math.max(commands.length - 1, 0));
  const run = (command?: Command) => {
    if (!command) return;
    close();
    command.run();
  };
  return (
    <div className="fixed inset-0 z-50 flex justify-center bg-black/40 pt-[12vh]" onMouseDown={close}>
      <div className="h-fit w-[620px] overflow-hidden rounded-lg border border-line bg-surface shadow-2xl" onMouseDown={event => event.stopPropagation()}>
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
            if (event.key === 'Escape') close();
          }}
          placeholder="Jump to a session or run a command"
          className="block w-full border-b border-line bg-transparent px-4 py-3 text-[14px] outline-none placeholder:text-muted"
        />
        <div className="max-h-[50vh] overflow-y-auto py-1">
          {commands.map((command, i) => {
            const session = command.id.startsWith('s:') ? sessions.find(item => 's:' + item.id === command.id) : undefined;
            return (
              <button
                key={command.id}
                type="button"
                ref={node => { if (i === active) node?.scrollIntoView({ block: 'nearest' }); }}
                onMouseEnter={() => setIndex(i)}
                onClick={() => run(command)}
                className={`flex w-full items-center gap-2 px-4 py-1.5 text-left ${i === active ? 'bg-raised' : ''}`}
              >
                {session ? <AttentionGlyph attention={session.attention} /> : <span className="w-4 text-center text-muted">›</span>}
                <span className="truncate">{command.label}</span>
                {command.hint && <span className="ml-auto shrink-0 text-[11px] text-muted">{command.hint}</span>}
              </button>
            );
          })}
          {commands.length === 0 && <p className="px-4 py-6 text-center text-muted">Nothing matches.</p>}
        </div>
      </div>
    </div>
  );
}

export function NewSession() {
  const { set, notify } = useApp.getState();
  const close = () => set({ newSessionOpen: false });
  const select = 'h-8 w-full rounded border border-line bg-bg px-2 text-[12px] outline-none focus:border-accent';
  const label = 'mb-1 block text-[11px] font-medium uppercase tracking-wide text-muted';
  return (
    <div className="fixed inset-0 z-50 flex justify-center bg-black/40 pt-[10vh]" onMouseDown={close}>
      <form
        className="h-fit w-[640px] rounded-lg border border-line bg-surface p-4 shadow-2xl"
        onMouseDown={event => event.stopPropagation()}
        onSubmit={event => {
          event.preventDefault();
          close();
          notify('Mock: would create the session and open it');
        }}
      >
        <h2 className="text-[15px] font-semibold">New session</h2>
        <textarea autoFocus rows={4} placeholder="What should the agent do?" className="mt-3 block w-full resize-none rounded border border-line bg-bg px-3 py-2 outline-none placeholder:text-muted focus:border-accent" />
        <div className="mt-3 grid grid-cols-2 gap-3">
          <div><label className={label}>Project</label><select className={select}>{projects.map(project => <option key={project}>{project}</option>)}</select></div>
          <div>
            <label className={label}>Runs on</label>
            <select className={select}>
              <option>laptop · container (recommended)</option>
              <option>laptop · no isolation</option>
              <option>forge · container</option>
              <option>forge · SSH, no isolation</option>
              <option>ec2-build-7 · EC2 (reconnecting)</option>
              <option>New EC2 host…</option>
            </select>
          </div>
          <div>
            <label className={label}>Agent</label>
            <select className={select}><option>Claude Code · fable-5.2</option><option>Claude Code · sonnet-5.5</option><option>Codex · gpt-5-codex</option><option>OpenCode</option></select>
          </div>
          <div>
            <label className={label}>Subscription</label>
            <select className={select}><option>Automatic: least used (claude-max-b, 18%)</option>{quotas.map(quota => <option key={quota.profile}>{quota.profile} · {quota.window}% used</option>)}</select>
          </div>
        </div>
        <div className="mt-3 flex items-center gap-4 text-[12px] text-muted">
          <label className="flex items-center gap-1.5"><input type="checkbox" defaultChecked /> Review before push</label>
          <label className="flex items-center gap-1.5"><input type="checkbox" defaultChecked /> Allow sub-agents</label>
          <label className="flex items-center gap-1.5"><input type="checkbox" /> Start in plan mode</label>
          <span className="ml-auto flex gap-2">
            <Button onClick={close}>Cancel</Button>
            <button type="submit" className="inline-flex h-7 items-center rounded bg-accent px-3 text-[12px] font-medium text-accent-fg">Start session</button>
          </span>
        </div>
      </form>
    </div>
  );
}
