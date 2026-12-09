import { ChevronDown, ChevronRight, Columns2, Plus, Search } from 'lucide-react';
import { hosts, projects, type Session } from '../mock/fixtures';
import { childrenOf, isCollapsed, rank, treeAttention, useApp, type GroupBy } from '../state';
import { AttentionGlyph, hostName, TargetIcon } from './ui';

interface Group {
  key: string;
  label: string;
  note?: string;
  sessions: Session[];
}

const ATTENTION_GROUPS: { key: string; label: string; match: (r: number) => boolean }[] = [
  { key: 'you', label: 'Needs you', match: r => r <= 2 },
  { key: 'unread', label: 'Unread', match: r => r === 3 },
  { key: 'working', label: 'Working', match: r => r === 4 },
  { key: 'quiet', label: 'Quiet', match: r => r >= 5 },
];

function buildGroups(sessions: Session[], groupBy: GroupBy, filter: string): Group[] {
  const needle = filter.trim().toLowerCase();
  const matches = (session: Session) =>
    !needle || [session.title, session.project, session.snippet, session.branch].some(text => text.toLowerCase().includes(needle));
  const roots = sessions
    .filter(session => !session.parentId)
    .filter(session => matches(session) || childrenOf(sessions, session.id).some(matches))
    .sort((a, b) => rank(treeAttention(sessions, a)) - rank(treeAttention(sessions, b)));

  if (groupBy === 'project') {
    return projects.map(project => ({ key: project, label: project, sessions: roots.filter(session => session.project === project) }));
  }
  if (groupBy === 'host') {
    return hosts.map(host => ({
      key: host.id,
      label: host.name,
      note: host.status === 'reconnecting' ? 'reconnecting' : host.daemon,
      sessions: roots.filter(session => session.hostId === host.id),
    }));
  }
  return ATTENTION_GROUPS.map(group => ({
    key: group.key,
    label: group.label,
    sessions: roots.filter(session => group.match(rank(treeAttention(sessions, session)))),
  }));
}

/** The visible rows in order, for keyboard navigation. */
export function visibleSessionIds(): string[] {
  const state = useApp.getState();
  const { sessions, groupBy, filter, collapsed } = state;
  return buildGroups(sessions, groupBy, filter).flatMap(group =>
    collapsed['group:' + group.key]
      ? []
      : group.sessions.flatMap(session => [
          session.id,
          ...(isCollapsed(state, session.id) ? [] : childrenOf(sessions, session.id).map(child => child.id)),
        ]),
  );
}

function Row({ session, child }: { session: Session; child?: boolean }) {
  const sessions = useApp(state => state.sessions);
  const panes = useApp(state => state.panes);
  const focused = useApp(state => state.focused);
  const collapsed = useApp(state => isCollapsed(state, session.id));
  const groupBy = useApp(state => state.groupBy);
  const { open, toggleCollapsed } = useApp.getState();
  const kids = childrenOf(sessions, session.id);
  const paneIndex = panes.indexOf(session.id);
  const selected = paneIndex === focused;
  const shown = paneIndex >= 0;
  const waitingKids = kids.filter(kid => rank(kid.attention) <= 2).length;
  const urgent = rank(session.attention) <= 2;

  return (
    <>
      <div
        role="button"
        tabIndex={0}
        data-session={session.id}
        onClick={event => open(session.id, event.altKey)}
        onKeyDown={event => event.key === 'Enter' && open(session.id)}
        className={`group relative flex cursor-pointer gap-2 border-l-2 py-1.5 pr-2 ${child ? 'pl-7' : 'pl-2'} ${
          selected ? 'border-accent bg-raised' : shown ? 'border-line bg-raised/50' : 'border-transparent hover:bg-raised/60'
        }`}
      >
        {!child && (
          <button
            type="button"
            aria-label={collapsed ? 'Expand sub-agents' : 'Collapse sub-agents'}
            onClick={event => {
              event.stopPropagation();
              toggleCollapsed(session.id);
            }}
            className={`mt-0.5 h-4 w-3 shrink-0 text-muted ${kids.length ? '' : 'invisible'}`}
          >
            {collapsed ? <ChevronRight size={12} /> : <ChevronDown size={12} />}
          </button>
        )}
        <span className="mt-0.5"><AttentionGlyph attention={session.attention} /></span>
        <div className="min-w-0 flex-1">
          <div className="flex items-baseline gap-2">
            <span className={`truncate ${urgent || session.attention === 'unread' ? 'font-semibold text-fg' : 'text-fg/90'}`}>{session.title}</span>
            <span className="ml-auto shrink-0 text-[11px] text-muted group-hover:invisible">{session.age}</span>
          </div>
          <div className={`truncate text-[12px] ${urgent ? 'text-fg/80' : 'text-muted'}`}>{session.snippet}</div>
          {!child && (
            <div className="mt-0.5 flex items-center gap-1.5 text-[11px] text-muted">
              {groupBy !== 'project' && <span>{session.project}</span>}
              {groupBy !== 'project' && groupBy !== 'host' && <span>·</span>}
              {groupBy !== 'host' && (
                <span className="inline-flex items-center gap-1"><TargetIcon target={session.target} size={11} />{hostName(session)}</span>
              )}
              {kids.length > 0 && <span>· {kids.length} agents</span>}
              {collapsed && waitingKids > 0 && <span className="text-warn">· {waitingKids} waiting</span>}
              {session.review === 'findings' && <span className="text-danger">· review blocked</span>}
              {session.review === 'running' && <span>· in review</span>}
            </div>
          )}
          {child && session.role && <div className="text-[11px] text-muted">{session.role} · {session.model}</div>}
        </div>
        <button
          type="button"
          title="Open beside the current session (Alt-click)"
          aria-label="Open in split"
          onClick={event => {
            event.stopPropagation();
            open(session.id, true);
          }}
          className="absolute right-1.5 top-1.5 hidden rounded bg-surface p-0.5 text-muted hover:text-fg group-hover:block"
        >
          <Columns2 size={13} />
        </button>
      </div>
      {!child && !collapsed && kids.map(kid => <Row key={kid.id} session={kid} child />)}
    </>
  );
}

export function Sidebar() {
  const sessions = useApp(state => state.sessions);
  const groupBy = useApp(state => state.groupBy);
  const filter = useApp(state => state.filter);
  const collapsed = useApp(state => state.collapsed);
  const { set, toggleCollapsed } = useApp.getState();
  const groups = buildGroups(sessions, groupBy, filter).filter(group => group.sessions.length > 0);

  return (
    <aside className="flex w-[320px] shrink-0 flex-col border-r border-line bg-surface">
      <div className="flex items-center gap-2 px-2 pt-2">
        <label className="flex h-7 flex-1 items-center gap-1.5 rounded border border-line bg-bg px-2 text-muted focus-within:border-accent">
          <Search size={13} />
          <input
            value={filter}
            onChange={event => set({ filter: event.target.value })}
            placeholder="Filter sessions"
            className="w-full bg-transparent text-[12px] text-fg outline-none placeholder:text-muted"
          />
        </label>
        <button
          type="button"
          title="New session (N)"
          onClick={() => set({ newSessionOpen: true })}
          className="inline-flex h-7 items-center gap-1 rounded bg-accent px-2 text-[12px] font-medium text-accent-fg hover:opacity-90"
        >
          <Plus size={13} /> New
        </button>
      </div>
      <div className="flex gap-1 px-2 py-2 text-[11px]">
        {(['attention', 'project', 'host'] as GroupBy[]).map(mode => (
          <button
            key={mode}
            type="button"
            aria-pressed={groupBy === mode}
            onClick={() => set({ groupBy: mode })}
            className={`rounded px-2 py-0.5 capitalize ${groupBy === mode ? 'bg-raised text-fg' : 'text-muted hover:text-fg'}`}
          >
            {mode === 'attention' ? 'Inbox' : 'By ' + mode}
          </button>
        ))}
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto pb-2">
        {groups.map(group => {
          const key = 'group:' + group.key;
          const count = group.sessions.length;
          return (
            <section key={group.key}>
              <button
                type="button"
                onClick={() => toggleCollapsed(key)}
                className="sticky top-0 z-10 flex w-full items-center gap-1 bg-surface px-2 py-1 text-left text-[11px] font-semibold uppercase tracking-wide text-muted hover:text-fg"
              >
                {collapsed[key] ? <ChevronRight size={11} /> : <ChevronDown size={11} />}
                <span className={group.key === 'you' ? 'text-warn' : ''}>{group.label}</span>
                <span className="font-normal">{count}</span>
                {group.note && <span className={`ml-auto font-normal normal-case tracking-normal ${group.note === 'reconnecting' ? 'text-warn' : ''}`}>{group.note}</span>}
              </button>
              {!collapsed[key] && group.sessions.map(session => <Row key={session.id} session={session} />)}
            </section>
          );
        })}
        {groups.length === 0 && <p className="px-3 py-6 text-center text-muted">No session matches “{filter}”.</p>}
      </div>
    </aside>
  );
}
