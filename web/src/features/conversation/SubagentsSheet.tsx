import { useViewerSessionsPage } from '../useViewerSessionsPage';
import { useEffect, useRef, useState } from 'react';
import {
  ChevronDown,
  ChevronRight,
  LoaderCircle,
  MessagesSquare,
  Users,
} from 'lucide-react';
import { getNativeAgentHistory, getToolDetail } from '../../api/client';
import type { NativeAgent, NativeHistoryItem, SessionRow, ToolCallDetailResponse } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { countsAsWorkingSubagent } from '../../stores/selectors';
import { OverlaySheet } from './OverlaySheet';
import { ToolDetailBody } from './ToolCard';
import { describeError } from './format';
import { t, tf, tn } from '../../l10n';

/**
 * The sub-agent and reviewer switcher. Mjolnir children are real sessions and
 * open as conversations; native sub-agents live inside their parent's
 * transcript, so their history is read lazily in place.
 */

export interface SubagentsSheetProps {
  sessionId: string;
  subagentSessionIds?: string[];
  reviewerSessionIds?: string[];
  nativeAgents?: NativeAgent[];
  onClose: () => void;
}

function StateDot({ className }: { className: string }) {
  return <span className={`size-1.5 shrink-0 rounded-full ${className}`} aria-hidden />;
}

function nativeStateDot(state: string): string {
  switch (state) {
    case 'running':
      return 'bg-ok animate-pulse';
    case 'completed':
      return 'bg-ok';
    case 'failed':
      return 'bg-danger';
    case 'cancelled':
      return 'bg-warn';
    default:
      return 'bg-muted';
  }
}

function NativeHistoryRow({ item, ownerSessionId, nativeChildId }: { item: NativeHistoryItem; ownerSessionId: string; nativeChildId: string }) {
  const [detail, setDetail] = useState<ToolCallDetailResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [open, setOpen] = useState(false);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  const load = async () => {
    if (open) {
      setOpen(false);
      return;
    }
    setOpen(true);
    if (detail || loading) return;
    setLoading(true);
    setError(null);
    try {
      const response = await getToolDetail(ownerSessionId, item.stable_id, nativeChildId);
      if (alive.current) setDetail(response);
    } catch (failure) {
      if (alive.current) setError(describeError(failure));
    } finally {
      if (alive.current) setLoading(false);
    }
  };

  return (
    <div className="rounded-md border border-line/70 bg-bg/40">
      <button
        type="button"
        onClick={() => void load()}
        aria-expanded={open}
        className="flex min-h-8 w-full items-center gap-2 px-2 py-1 text-left"
      >
        <ChevronRight
          aria-hidden
          className={`size-3.5 shrink-0 text-muted transition-transform ${open ? 'rotate-90' : ''}`}
        />
        <span className="shrink-0 font-mono text-[10px] uppercase tracking-wide text-muted">{item.role}</span>
        <span className="min-w-0 flex-1 truncate text-[12px] text-fg">{item.text.split('\n')[0] || item.stable_id}</span>
        {item.tool_detail_trimmed && (
          <span className="shrink-0 rounded bg-raised px-1 py-0.5 text-[9.5px] text-muted">{t('trimmed')}</span>
        )}
      </button>
      {open && (
        <div className="border-t border-line/70 px-2 py-1.5 [overflow-anchor:none]">
          {loading && (
            <p className="flex items-center gap-2 py-1 text-[12px] text-muted" role="status">
              <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
              {t('Loading…')}
            </p>
          )}
          {error && (
            <p role="alert" className="py-1 text-[12px] text-danger">
              {error}
            </p>
          )}
          {detail ? (
            <ToolDetailBody detail={detail} />
          ) : (
            !loading &&
            !error && (
              <pre className="overflow-x-auto whitespace-pre-wrap break-words font-mono text-[12px] leading-relaxed text-fg">
                {item.text}
              </pre>
            )
          )}
        </div>
      )}
    </div>
  );
}

function NativeAgentRow({ agent, ownerSessionId }: { agent: NativeAgent; ownerSessionId: string }) {
  const [expanded, setExpanded] = useState(false);
  const [items, setItems] = useState<NativeHistoryItem[]>([]);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  const load = async (before?: NativeHistoryItem) => {
    setLoading(true);
    setError(null);
    try {
      const page = await getNativeAgentHistory(
        ownerSessionId,
        agent.session_id,
        before ? { beforePosition: before.position, beforeId: before.stable_id } : undefined,
      );
      if (!alive.current) return;
      setItems(current => (before ? [...page.items, ...current] : page.items));
      setHasMore(page.has_more);
    } catch (failure) {
      if (alive.current) setError(describeError(failure));
    } finally {
      if (alive.current) setLoading(false);
    }
  };

  const toggle = () => {
    if (!expanded && items.length === 0 && !loading) void load();
    setExpanded(value => !value);
  };

  return (
    <div className="overflow-hidden rounded-lg border border-line bg-surface">
      <button
        type="button"
        onClick={toggle}
        aria-expanded={expanded}
        className="flex min-h-10 w-full items-center gap-2 px-2.5 py-1.5 text-left"
      >
        <StateDot className={nativeStateDot(agent.state)} />
        <span className="min-w-0 flex-1 truncate text-[13px] font-medium text-fg">{agent.name || agent.session_id}</span>
        <span className="shrink-0 text-[11px] text-muted">{agent.state}</span>
        {agent.availability !== 'available' && (
          <span className="shrink-0 text-[10.5px] text-warn">
            {agent.availability_reason || agent.availability}
          </span>
        )}
        <ChevronDown
          aria-hidden
          className={`size-4 shrink-0 text-muted transition-transform ${expanded ? 'rotate-180' : ''}`}
        />
      </button>
      {expanded && (
        <div className="space-y-1.5 border-t border-line px-2.5 py-2 [overflow-anchor:none]">
          {loading && items.length === 0 && (
            <p className="flex items-center gap-2 text-[12px] text-muted" role="status">
              <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
              {t('Loading native agent history…')}
            </p>
          )}
          {error && (
            <div className="rounded border border-danger/40 bg-danger/10 p-2">
              <p role="alert" className="text-[12px] text-danger">
                {error}
              </p>
              <button
                type="button"
                onClick={() => void load()}
                className="mt-1 rounded border border-line bg-bg px-2 py-0.5 text-[11px] text-fg"
              >
                {t('Try again')}
              </button>
            </div>
          )}
          {hasMore && (
            <button
              type="button"
              onClick={() => void load(items[0])}
              disabled={loading || items.length === 0}
              className="w-full rounded border border-line px-2 py-1 text-[11px] text-muted hover:text-fg disabled:opacity-60"
            >
              {loading ? t('Loading…') : t('Load earlier')}
            </button>
          )}
          {items.map(item => (
            <NativeHistoryRow
              key={item.stable_id}
              item={item}
              ownerSessionId={ownerSessionId}
              nativeChildId={agent.session_id}
            />
          ))}
          {!loading && !error && items.length === 0 && (
            <p className="py-1 text-[12px] text-muted">{t('No history available yet.')}</p>
          )}
        </div>
      )}
    </div>
  );
}

/**
 * The native sub-agents counted in `working_children`: the daemon counts each
 * direct native sub-agent (no native parent) once while it or a native
 * sub-agent below it runs, even after the direct one has finished
 * (`daemon_verdicts.go`). Nested native sub-agents are not counted rows.
 */
function countedNativeAgents(agents: NativeAgent[]): NativeAgent[] {
  const children = new Map<string, NativeAgent[]>();
  for (const agent of agents) {
    if (agent.parent_session_id === null) continue;
    const siblings = children.get(agent.parent_session_id) ?? [];
    siblings.push(agent);
    children.set(agent.parent_session_id, siblings);
  }
  const branchWorking = (root: NativeAgent): boolean => {
    const seen = new Set<string>();
    const pending = [root];
    for (let next = pending.pop(); next; next = pending.pop()) {
      if (seen.has(next.session_id)) continue;
      seen.add(next.session_id);
      if (next.state === 'running') return true;
      pending.push(...(children.get(next.session_id) ?? []));
    }
    return false;
  };
  return agents.filter(agent => agent.parent_session_id === null && branchWorking(agent));
}

export function SubagentsSheet({
  sessionId,
  subagentSessionIds = [],
  reviewerSessionIds = [],
  nativeAgents = [],
  onClose,
}: SubagentsSheetProps) {
  const rows = useSessionStore(state => state.sessionsById);
  // The sheet opens showing the sub-agents counted on the button that opens
  // it; reviewers are not in that count and are always listed.
  const [showAll, setShowAll] = useState(false);
  const page = useViewerSessionsPage({ scope: 'children', parent_id: sessionId });
  const navigating = useRef(false);
  const reviewerSet = new Set(reviewerSessionIds);
  const subagentIds = subagentSessionIds.filter(id => !reviewerSet.has(id));
  const subagentSet = new Set(subagentIds);
  const total = subagentIds.length + reviewerSessionIds.length + nativeAgents.length;

  const loadedSubagents: SessionRow[] = [];
  const loadedReviewers: SessionRow[] = [];
  const seen = new Set<string>();
  for (const id of subagentIds) {
    const row = rows[id];
    if (row && !seen.has(id)) {
      seen.add(id);
      loadedSubagents.push(row);
    }
  }
  for (const id of reviewerSessionIds) {
    const row = rows[id];
    if (row && !seen.has(id)) {
      seen.add(id);
      loadedReviewers.push(row);
    }
  }
  for (const pageRow of page.rows) {
    const row = rows[pageRow.id] ?? pageRow;
    if (seen.has(row.id)) continue;
    if (reviewerSet.has(row.id)) {
      seen.add(row.id);
      loadedReviewers.push(row);
    } else if (subagentSet.has(row.id)) {
      seen.add(row.id);
      loadedSubagents.push(row);
    }
  }

  const shownSubagents = showAll ? loadedSubagents : loadedSubagents.filter(countsAsWorkingSubagent);
  const shownNatives = showAll ? nativeAgents : countedNativeAgents(nativeAgents);
  const hiddenCount = loadedSubagents.length - shownSubagents.length + nativeAgents.length - shownNatives.length;
  const filterToggle = showAll ? (
    <button type="button" onClick={() => setShowAll(false)} className="mb-3 text-[12px] text-muted underline hover:text-fg">
      {t('Show working sub-agents only')}
    </button>
  ) : hiddenCount > 0 ? (
    <button type="button" onClick={() => setShowAll(true)} className="mb-3 text-[12px] text-muted underline hover:text-fg">
      {tn(hiddenCount, 'Show %d more sub-agent', 'Show %d more sub-agents', hiddenCount)}
    </button>
  ) : null;

  const openChild = (childId: string, kind: 'subagent' | 'reviewer') => {
    navigating.current = true;
    useUiStore.getState().navigate({
      name: 'conversation',
      sessionId: childId,
      subagentParentId: sessionId,
      ...(kind === 'reviewer' ? { childKind: 'reviewer' as const } : {}),
    });
  };

  const childMeta = (row: SessionRow) => (row.transitioning ? tf('%s · transitioning', row.lifecycle) : row.lifecycle);

  return (
    <OverlaySheet
      title={t('Sub-agents & reviewers')}
      subtitle={total > 0 ? tn(total, '%d linked', '%d linked', total) : undefined}
      onClose={onClose}
      navigatingRef={navigating}
      testId="subagents-sheet"
    >
      {total === 0 && <p className="py-6 text-center text-sm text-muted">{t('No sub-agents or reviewers.')}</p>}

      {page.loading && loadedSubagents.length === 0 && loadedReviewers.length === 0 && (subagentIds.length > 0 || reviewerSessionIds.length > 0) && (
        <p className="py-4 text-center text-sm text-muted" role="status">{t('Loading…')}</p>
      )}

      {filterToggle}

      {shownSubagents.length > 0 && (
        <section className="mb-4">
          <h3 className="mb-1 flex items-center gap-1.5 text-[11px] uppercase tracking-wide text-muted">
            <Users className="size-3.5" aria-hidden />
            {tf('Sub-agents (%d)', subagentIds.length)}
          </h3>
          <ul className="divide-y divide-line/60 overflow-hidden rounded-lg border border-line">
            {shownSubagents.map(row => (
              <li key={row.id}>
                <button
                  type="button"
                  onClick={() => openChild(row.id, 'subagent')}
                  className="flex min-h-10 w-full items-center gap-2 px-2.5 py-1.5 text-left hover:bg-raised/60"
                >
                  <span className="min-w-0 flex-1 truncate text-[13px] text-fg">{row.title || row.id}</span>
                  <span className="shrink-0 text-[11px] text-muted">{childMeta(row)}</span>
                  <ChevronRight className="size-4 shrink-0 text-muted" aria-hidden />
                </button>
              </li>
            ))}
          </ul>
        </section>
      )}

      {loadedReviewers.length > 0 && (
        <section className="mb-4">
          <h3 className="mb-1 flex items-center gap-1.5 text-[11px] uppercase tracking-wide text-muted">
            <MessagesSquare className="size-3.5" aria-hidden />
            {tf('Reviewers (%d)', reviewerSessionIds.length)}
          </h3>
          <ul className="divide-y divide-line/60 overflow-hidden rounded-lg border border-line">
            {loadedReviewers.map(row => (
              <li key={row.id}>
                <button
                  type="button"
                  onClick={() => openChild(row.id, 'reviewer')}
                  className="flex min-h-10 w-full items-center gap-2 px-2.5 py-1.5 text-left hover:bg-raised/60"
                >
                  <span className="min-w-0 flex-1 truncate text-[13px] text-fg">{row.title || row.id}</span>
                  <span className="shrink-0 text-[11px] text-muted">{childMeta(row)}</span>
                  <ChevronRight className="size-4 shrink-0 text-muted" aria-hidden />
                </button>
              </li>
            ))}
          </ul>
        </section>
      )}

      {page.error && <div role="alert" className="text-sm text-danger">{page.error} <button type="button" onClick={page.retry}>{t('Retry')}</button></div>}
      {page.hasMore && <button type="button" disabled={page.loading} onClick={page.loadMore}>{t('Load more')}</button>}
      {shownNatives.length > 0 && (
        <section>
          <h3 className="mb-1 text-[11px] uppercase tracking-wide text-muted">
            {tf('Native sub-agents (%d)', nativeAgents.length)}
          </h3>
          <div className="space-y-1.5">
            {shownNatives.map(agent => (
              <NativeAgentRow key={agent.session_id} agent={agent} ownerSessionId={sessionId} />
            ))}
          </div>
        </section>
      )}
    </OverlaySheet>
  );
}
