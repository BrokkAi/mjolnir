import { useEffect, useMemo, useReducer } from 'react';
import { ChevronDown, ChevronRight, Columns2, Plus, Search } from 'lucide-react';
import type { SessionRow, SnapshotMetadata } from '@/api/types';
import { selectSessionRow, serverNow, useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { t, tc, tf, tn } from '@/l10n';
import { shortcutKeys } from './Chrome';
import { buildTree, displayAttention, effectiveAttention, isSuspending, lastActivityMs, newestDecisionForSession, projectOf, rank, relativeAge, snippet, targetKind, visibleDecisionCounts, type Tree } from './model';
import { openNewSession } from './newSession';
import { WhereSessionsRun } from './Runtimes';
import { openSessionMenuAt, SessionMenuButton, useSessionMenuOpen } from './SessionMenu';
import { openPriority } from './sessionNavigation';
import { useDesktop, useFocusedSessionId, type GroupBy } from './store';
import { AttentionGlyph, TargetIcon } from './ui';
import { compareSessionCreation } from '../../../web/src/features/conversation/sessionOrder';
import { useViewerSessionsPage } from '@/features/useViewerSessionsPage';

let mountedStoppedRows: SessionRow[] = [];
let mountedStoppedQuery: string | undefined;

interface Group {
  key: string;
  label: string;
  note?: string;
  rows: SessionRow[];
}

function isStoppedCatalogRow(row: SessionRow): boolean {
  return (
    !row.subagent_parent_id &&
    (row.lifecycle === 'suspended' ||
      row.capabilities.resume === true ||
      row.state === 'lost' ||
      row.state === 'destroyed-with-data-loss')
  );
}

function inStoppedGroup(row: SessionRow, r: number): boolean {
  return isSuspending(row) || row.lifecycle === 'suspended' || (r >= 5 && isStoppedCatalogRow(row));
}

// The headings name groups of sessions, so they take the plural where a language has one.
const ATTENTION_GROUPS: { key: string; label: () => string; match: (row: SessionRow, r: number) => boolean }[] = [
  { key: 'you', label: () => tc('session group', 'Needs you'), match: (_, r) => r <= 2 },
  { key: 'unread', label: () => tc('session group', 'Unread'), match: (_, r) => r === 3 },
  { key: 'working', label: () => tc('session group', 'Working'), match: (_, r) => r === 4 },
  { key: 'quiet', label: () => tc('session group', 'Quiet'), match: (row, r) => r >= 5 && !inStoppedGroup(row, r) },
  { key: 'suspended', label: () => tc('session group', 'Suspended'), match: (row, r) => r >= 5 && inStoppedGroup(row, r) },
];

function matchesRow(tree: Tree, row: SessionRow, needle: string, serverMatched: ReadonlySet<string>): boolean {
  if (!needle) return true;
  if (isStoppedCatalogRow(row)) return serverMatched.has(row.id) || tree.childrenOf(row.id).some(child => matchesRow(tree, child, needle, serverMatched));
  if (serverMatched.has(row.id)) return true;
  return (
    [row.title, projectOf(row), snippet(row, serverNow()), row.target_id].some(text => text.toLowerCase().includes(needle)) ||
    tree.childrenOf(row.id).some(child => matchesRow(tree, child, needle, serverMatched))
  );
}

function buildGroups(tree: Tree, groupBy: GroupBy, filter: string, meta: SnapshotMetadata | null, serverMatched: ReadonlySet<string>): Group[] {
  const needle = filter.trim().toLowerCase();
  const roots = tree.roots
    .filter(row => matchesRow(tree, row, needle, serverMatched))
    .sort(compareSessionCreation);

  if (groupBy === 'attention') {
    return ATTENTION_GROUPS.map(group => ({
      key: group.key,
      label: group.label(),
      rows: roots.filter(row => group.match(row, rank(tree.treeAttention(row)))),
    }));
  }
  const keyOf = groupBy === 'project' ? projectOf : (row: SessionRow) => row.target_id;
  const groups = new Map<string, Group>();
  const stoppedRows: SessionRow[] = [];
  for (const row of roots) {
    if (inStoppedGroup(row, rank(tree.treeAttention(row)))) {
      stoppedRows.push(row);
      continue;
    }
    const rawKey = keyOf(row);
    const key = `${groupBy}:${rawKey}`;
    let group = groups.get(key);
    if (!group) {
      const note = groupBy === 'target' ? targetKind(meta, rawKey) : undefined;
      group = { key, label: rawKey, note, rows: [] };
      groups.set(key, group);
    }
    group.rows.push(row);
  }
  return [...[...groups.values()].sort((a, b) => a.label.localeCompare(b.label)), { key: 'suspended', label: tc('session group', 'Suspended'), rows: stoppedRows }];
}

function isForcedOpenByFilter(tree: Tree, row: SessionRow, filter: string, serverMatched: ReadonlySet<string>): boolean {
  const needle = filter.trim().toLowerCase();
  return Boolean(needle) && tree.childrenOf(row.id).some(child => matchesRow(tree, child, needle, serverMatched));
}

/** Whether a row's children are folded: the person's choice, else folded unless a child needs them. */
function isFolded(tree: Tree, collapsed: Record<string, boolean>, row: SessionRow, decisionCounts: ReadonlyMap<string, number>): boolean {
  const chosen = collapsed[row.id];
  if (chosen !== undefined) return chosen;
  return rank(tree.treeAttention(row)) > 2 || rank(effectiveAttention(row, decisionCounts)) <= 2;
}

function isGroupFolded(collapsed: Record<string, boolean>, key: string): boolean {
  return collapsed['group:' + key] ?? key === 'suspended';
}

/** The rows the sidebar shows, in order; keyboard navigation walks this list. */
export function visibleSessionIds(): string[] {
  const { sessionsById, decisionCards, meta } = useSessionStore.getState();
  const { groupBy, filter, collapsed } = useDesktop.getState();
  const suspendedQuery = filter.trim() || undefined;
  const matchedSuspended = mountedStoppedQuery === suspendedQuery ? mountedStoppedRows : [];
  const decisionCounts = visibleDecisionCounts(decisionCards, sessionsById);
  const tree = buildTree({ ...Object.fromEntries(matchedSuspended.map(row => [row.id, row])), ...sessionsById }, decisionCounts);
  const ids: string[] = [];
  const serverMatched = new Set(matchedSuspended.map(row => row.id));
  const walk = (row: SessionRow) => {
    ids.push(row.id);
    if (isForcedOpenByFilter(tree, row, filter, serverMatched) || !isFolded(tree, collapsed, row, decisionCounts)) {
      tree.childrenOf(row.id).forEach(walk);
    }
  };
  for (const group of buildGroups(tree, groupBy, filter, meta, serverMatched)) {
    if (!isGroupFolded(collapsed, group.key) || (group.key === 'suspended' && filter.trim())) group.rows.forEach(walk);
  }
  return ids;
}

interface RowProps {
  row: SessionRow;
  parentRow?: SessionRow;
  tree: Tree;
  depth: number;
  now: number;
  meta: SnapshotMetadata | null;
  serverMatched: ReadonlySet<string>;
  decisionCounts: ReadonlyMap<string, number>;
}

function Row({ row, parentRow, tree, depth, now, meta, serverMatched, decisionCounts }: RowProps) {
  const collapsed = useDesktop(state => state.collapsed);
  const filter = useDesktop(state => state.filter);
  const groupBy = useDesktop(state => state.groupBy);
  const splitId = useDesktop(state => state.splitRoute?.sessionId);
  const menuOpen = useSessionMenuOpen(row.id, 'row');
  const focusedId = useFocusedSessionId();
  const mainId = useUiStore(state => (state.route.name === 'conversation' ? state.route.sessionId : null));
  const { open, setCollapsed } = useDesktop.getState();
  const kids = tree.childrenOf(row.id);
  const forcedOpen = isForcedOpenByFilter(tree, row, filter, serverMatched);
  const folded = !forcedOpen && isFolded(tree, collapsed, row, decisionCounts);
  const selected = focusedId === row.id;
  const shown = row.id === mainId || row.id === splitId;
  const decisions = decisionCounts.get(row.id) ?? 0;
  const urgent = rank(effectiveAttention(row, decisionCounts)) <= 2;
  const waitingKids = kids.filter(kid => rank(tree.treeAttention(kid)) <= 2).length;
  const child = depth > 0;
  const isReviewer = child && Boolean(meta) && row.subagent_parent_id !== undefined &&
    Boolean((parentRow ?? selectSessionRow(useSessionStore.getState(), row.subagent_parent_id))?.reviewer_session_ids?.includes(row.id));
  const showProject = groupBy !== 'project';
  const showTarget = groupBy !== 'target';
  const showProfile = Boolean(row.profile_id);

  return (
    <>
      <div
        role="button"
        tabIndex={0}
        data-session={row.id}
        aria-current={selected ? 'true' : undefined}
        onClick={event => open(row.id, event.altKey)}
        onContextMenu={event => {
          event.preventDefault();
          openSessionMenuAt(event, row.id, row);
        }}
        onKeyDown={event => {
          // A key pressed on a control inside the row belongs to that control.
          if (event.key === 'Enter' && event.target === event.currentTarget) open(row.id);
        }}
        style={{ paddingLeft: 8 + depth * 18 }}
        className={`group relative flex cursor-pointer gap-2 border-l-2 py-1.5 pr-2 outline-none focus-visible:bg-raised/60 ${
          selected ? 'border-accent bg-raised' : shown ? 'border-line bg-raised/50' : menuOpen ? 'border-transparent bg-raised/60' : 'border-transparent hover:bg-raised/60'
        }`}
      >
        {kids.length > 0 ? (
          <button
            type="button"
            disabled={forcedOpen}
            aria-label={folded ? t('Show sub-agents') : t('Hide sub-agents')}
            aria-expanded={!folded}
            onClick={event => {
              event.stopPropagation();
              if (!forcedOpen) setCollapsed(row.id, !folded);
            }}
            className="mt-0.5 h-4 w-3 shrink-0 text-muted enabled:hover:text-fg disabled:opacity-40"
          >
            {folded ? <ChevronRight size={12} /> : <ChevronDown size={12} />}
          </button>
        ) : (
          <span className="w-3 shrink-0" aria-hidden />
        )}
        <span className="mt-0.5">
          <AttentionGlyph {...displayAttention(row)} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-baseline gap-2">
            <span className={`truncate ${urgent || row.attention === 'unread' ? 'font-semibold text-fg' : 'text-fg/90'}`}>
              {row.title || row.id}
            </span>
            <span data-find-ignore className={`ml-auto shrink-0 text-[11px] text-muted ${menuOpen ? 'invisible' : 'group-hover:invisible'}`}>
              {relativeAge(lastActivityMs(row), now)}
            </span>
          </div>
          <div className={`truncate text-[12px] ${urgent ? 'text-fg/80' : 'text-muted'}`}>{snippet(row, now)}</div>
          <div className="mt-0.5 flex items-center gap-1.5 overflow-hidden whitespace-nowrap text-[11px] text-muted">
            {child ? (
              <span className="min-w-0 truncate">{isReviewer ? t('reviewer') : t('sub-agent')}</span>
            ) : (
              <>
                {showProject && <span className="min-w-0 truncate">{projectOf(row)}</span>}
                {showProject && (showTarget || showProfile) && <span className="shrink-0">·</span>}
                {showTarget && (
                  <span className="inline-flex min-w-0 items-center gap-1">
                    <TargetIcon kind={targetKind(meta, row.target_id)} size={11} />
                    <span className="truncate">{row.target_id}</span>
                  </span>
                )}
                {showTarget && showProfile && <span className="shrink-0">·</span>}
              </>
            )}
            {child && showProfile && <span className="shrink-0">·</span>}
            {showProfile && (
              <span className="min-w-0 truncate" title={t('Profile (subscription)')}>
                {row.profile_id}
              </span>
            )}
            {decisions > 0 && (
              <button
                type="button"
                title={t('Open priority')}
                onClick={event => {
                  event.stopPropagation();
                  const state = useSessionStore.getState();
                  openPriority({
                    tab: 'notifications',
                    decisionId: newestDecisionForSession(state.decisionCards, state.sessionsById, row.id)?.decision_id ?? null,
                  });
                }}
                className="shrink-0 rounded text-accent hover:underline focus-visible:underline focus-visible:outline-none"
              >
                · {tn(decisions, '%d decision', '%d decisions', decisions)}
              </button>
            )}
            {kids.length > 0 && <span>· {tn(kids.length, '%d agent', '%d agents', kids.length)}</span>}
            {folded && waitingKids > 0 && <span className="text-warn">· {tn(waitingKids, '%d waiting', '%d waiting', waitingKids)}</span>}
            {row.verdict.review_working && <span>· {t('in review')}</span>}
          </div>
        </div>
        {/* The row's handles take the place of its age while the pointer is on it. They are not tab
            stops, because one that had the focus would vanish with it when the pointer left: the
            keyboard opens the same menu with the context-menu key on a focused row. */}
        <div className={`absolute right-1.5 top-1.5 items-center gap-0.5 rounded bg-surface ${menuOpen ? 'flex' : 'hidden group-hover:flex'}`}>
          <button
            type="button"
            tabIndex={-1}
            title={t('Open beside the current session (Alt-click)')}
            aria-label={t('Open in split view')}
            onClick={event => {
              event.stopPropagation();
              open(row.id, true);
            }}
            className="rounded p-0.5 text-muted hover:text-fg"
          >
            <Columns2 size={13} />
          </button>
          <SessionMenuButton sessionId={row.id} row={row} from="row" size={13} tabStop={false} className="rounded p-0.5 hover:text-fg" />
        </div>
      </div>
      {!folded && kids.map(kid => <Row key={kid.id} row={kid} parentRow={row} tree={tree} depth={depth + 1} now={now} meta={meta} serverMatched={serverMatched} decisionCounts={decisionCounts} />)}
    </>
  );
}

/** The daemon's time, redrawn at least every `intervalMs`. */
function useNow(intervalMs: number): number {
  const [, redraw] = useReducer((count: number) => count + 1, 0);
  useEffect(() => {
    const timer = window.setInterval(redraw, intervalMs);
    return () => window.clearInterval(timer);
  }, [intervalMs]);
  return serverNow();
}

export function Sidebar() {
  const rows = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const meta = useSessionStore(state => state.meta);
  const groupBy = useDesktop(state => state.groupBy);
  const filter = useDesktop(state => state.filter);
  const collapsed = useDesktop(state => state.collapsed);
  const width = useDesktop(state => state.sidebarWidth);
  const total = Object.keys(rows).length;
  const suspendedQuery = filter.trim() || undefined;
  const suspendedEnabled = !isGroupFolded(collapsed, 'suspended') || Boolean(suspendedQuery) || total === 0;
  const suspended = useViewerSessionsPage(
    { scope: 'stopped', q: suspendedQuery },
    { enabled: suspendedEnabled },
  );
  useEffect(() => {
    mountedStoppedRows = suspended.rows;
    mountedStoppedQuery = suspendedQuery;
    return () => {
      mountedStoppedRows = [];
      mountedStoppedQuery = undefined;
    };
  }, [suspended.rows, suspendedQuery]);
  const { set, setCollapsed } = useDesktop.getState();
  const now = useNow(30_000);
  const serverMatched = useMemo(() => new Set(suspended.rows.map(row => row.id)), [suspended.rows]);
  const decisionCounts = useMemo(() => visibleDecisionCounts(decisionCards, rows), [decisionCards, rows]);
  const tree = useMemo(() => buildTree({ ...Object.fromEntries(suspended.rows.map(row => [row.id, row])), ...rows }, decisionCounts), [rows, suspended.rows, decisionCounts]);
  const groups = useMemo(
    () => {
      const matched = buildGroups(tree, groupBy, filter, meta, serverMatched).filter(group => group.rows.length > 0);
      const showEmptySuspended = !suspendedQuery
        ? total > 0 || Boolean(suspended.error) || suspended.hasMore
        : Boolean(suspended.error) || suspended.hasMore;
      if (showEmptySuspended && !matched.some(group => group.key === 'suspended')) {
        matched.push({ key: 'suspended', label: tc('session group', 'Suspended'), rows: [] });
      }
      return matched;
    },
    [tree, groupBy, filter, meta, serverMatched, suspendedQuery, total, suspended.error, suspended.hasMore],
  );

  return (
    <aside style={{ width }} className="flex shrink-0 flex-col bg-surface" aria-label={t('Sessions')}>
      <div className="flex items-center gap-2 px-2 pt-2">
        <label className="flex h-7 flex-1 items-center gap-1.5 rounded border border-line bg-bg px-2 text-muted focus-within:border-accent">
          <Search size={13} aria-hidden />
          <input
            value={filter}
            onChange={event => set({ filter: event.target.value })}
            placeholder={t('Filter sessions')}
            aria-label={t('Filter sessions')}
            className="w-full bg-transparent text-[12px] text-fg outline-none placeholder:text-muted"
          />
        </label>
        <button
          type="button"
          title={tf('New session (%s)', shortcutKeys('new-session'))}
          onClick={() => openNewSession('new')}
          className="inline-flex h-7 items-center gap-1 rounded bg-accent px-2 text-[12px] font-medium text-accent-fg hover:opacity-90"
        >
          <Plus size={13} aria-hidden /> {t('New')}
        </button>
      </div>
      <div className="flex gap-1 px-2 py-2 text-[11px]" role="tablist" aria-label={t('Group sessions')}>
        {(
          [
            ['attention', t('Inbox')],
            ['project', t('By project')],
            ['target', t('By target')],
          ] as [GroupBy, string][]
        ).map(([mode, label]) => (
          <button
            key={mode}
            type="button"
            role="tab"
            aria-selected={groupBy === mode}
            onClick={() => set({ groupBy: mode })}
            className={`rounded px-2 py-0.5 ${groupBy === mode ? 'bg-raised text-fg' : 'text-muted hover:text-fg'}`}
          >
            {label}
          </button>
        ))}
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto pb-2">
        {groups.map(group => {
          const forcedOpen = group.key === 'suspended' && Boolean(filter.trim());
          const folded = !forcedOpen && isGroupFolded(collapsed, group.key);
          const countLabel =
            group.key !== 'suspended'
              ? String(group.rows.length)
              : !suspendedEnabled || (suspended.rows.length === 0 && (suspended.loading || Boolean(suspended.error)))
                ? null
                : suspended.hasMore
                  ? `${group.rows.length}+`
                  : String(group.rows.length);
          return (
            <section key={group.key}>
              <button
                type="button"
                disabled={forcedOpen}
                aria-expanded={!folded}
                onClick={() => {
                  if (!forcedOpen) setCollapsed('group:' + group.key, !folded);
                }}
                className="sticky top-0 z-10 flex w-full items-center gap-1 bg-surface px-2 py-1 text-left text-[11px] font-semibold uppercase tracking-wide text-muted enabled:hover:text-fg disabled:cursor-default"
              >
                {folded ? <ChevronRight size={11} /> : <ChevronDown size={11} />}
                <span className={`truncate ${group.key === 'you' && groupBy === 'attention' ? 'text-warn' : ''}`}>{group.label}</span>
                {countLabel !== null && <span className="font-normal">{countLabel}</span>}
                {group.note && <span className="ml-auto font-normal normal-case tracking-normal">{group.note}</span>}
              </button>
              {!folded && group.rows.map(row => <Row key={row.id} row={row} tree={tree} depth={0} now={now} meta={meta} serverMatched={serverMatched} decisionCounts={decisionCounts} />)}
              {group.key === 'suspended' && suspended.error && <button type="button" onClick={suspended.retry} className="px-3 text-danger" role="alert">{suspended.error}</button>}
              {group.key === 'suspended' && !folded && suspended.hasMore && <button type="button" disabled={suspended.loading} onClick={suspended.loadMore} className="px-3 py-2 text-accent">{t('Load more')}</button>}
            </section>
          );
        })}
        {groups.length === 0 && (
          <p className="px-3 py-6 text-center text-muted" role={suspended.loading ? 'status' : undefined}>
            {suspended.loading
              ? t('Loading…')
              : !suspendedQuery && total === 0 && suspended.total === 0
                ? t('No sessions yet. Start one with New.')
                : tf('No session matches “%s”.', filter)}
          </p>
        )}
      </div>
      <WhereSessionsRun />
    </aside>
  );
}
