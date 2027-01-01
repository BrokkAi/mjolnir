import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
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
import type { NativeAgent, NativeHistoryItem, SessionAttention, SessionRow, ToolCallDetailResponse } from '../../api/types';
import { selectSessionRow, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { isIdleAttention } from '../../stores/selectors';
import { OverlaySheet } from './OverlaySheet';
import { ToolDetailBody } from './ToolCard';
import { compareSessionCreation } from './sessionOrder';
import { describeError, roleLabel } from './format';
import { t, tc, tf, tn } from '../../l10n';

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
  /** The parent's `native_subagent_attention`, keyed by native agent id. */
  nativeAttention?: Record<string, SessionAttention>;
  onClose: () => void;
}

function StateDot({ className }: { className: string }) {
  return <span className={`size-1.5 shrink-0 rounded-full ${className}`} aria-hidden />;
}

const nativeState: Record<NativeAgent['state'], { dot: string; label: () => string }> = {
  running: { dot: 'bg-ok animate-pulse', label: () => tc('sub-agent state', 'running') },
  completed: { dot: 'bg-ok', label: () => tc('sub-agent state', 'completed') },
  failed: { dot: 'bg-danger', label: () => tc('sub-agent state', 'failed') },
  cancelled: { dot: 'bg-warn', label: () => tc('sub-agent state', 'cancelled') },
  disconnected: { dot: 'bg-muted', label: () => tc('sub-agent state', 'disconnected') },
};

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
        <span className="shrink-0 font-mono text-[10px] uppercase tracking-wide text-muted">{roleLabel(item)}</span>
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

export function NativeAgentRow({ agent, ownerSessionId }: { agent: NativeAgent; ownerSessionId: string }) {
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
        <StateDot className={nativeState[agent.state]?.dot ?? 'bg-muted'} />
        <span className="min-w-0 flex-1 truncate text-[13px] font-medium text-fg">{agent.name || agent.session_id}</span>
        <span className="shrink-0 text-[11px] text-muted">{nativeState[agent.state]?.label() ?? agent.state}</span>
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

export function useChildRows(sessionId: string, childKind?: 'reviewer') {
  const rows = useSessionStore(state => state.sessionsById);
  const page = useViewerSessionsPage({ scope: 'children', parent_id: sessionId, child_kind: childKind });
  const paged = new Map(page.rows.map(row => [row.id, row]));
  // The parent's IDs decide membership even while a page is stale.
  const loaded = (ids: string[]) => [...new Set(ids)]
    .map(id => rows[id] ?? paged.get(id))
    .filter((row): row is SessionRow => Boolean(row))
    .sort(compareSessionCreation);
  return { page, loaded };
}

export function useSessionChildren({
  sessionId,
  subagentSessionIds = [],
  reviewerSessionIds = [],
  nativeAgents = [],
  nativeAttention = {},
}: Omit<SubagentsSheetProps, 'onClose'>) {
  const detailsUnknown = useSessionStore(state => selectSessionRow(state, sessionId)?.detail === false);
  // Like the TUI's Sub-agents view, the list opens narrowed to sub-agents
  // that are not idle. Reviewers are not narrowed, as in the TUI.
  const [showIdle, setShowIdle] = useState(false);
  const { page, loaded } = useChildRows(sessionId);
  const reviewerSet = new Set(reviewerSessionIds);
  const subagentIds = subagentSessionIds.filter(id => !reviewerSet.has(id));
  const total = subagentIds.length + reviewerSessionIds.length + nativeAgents.length;
  const loadedSubagents = loaded(subagentIds);
  const loadedReviewers = loaded(reviewerSessionIds);
  const shownSubagents = showIdle ? loadedSubagents : loadedSubagents.filter(row => !isIdleAttention(row.attention));
  const shownNatives = showIdle ? nativeAgents : nativeAgents.filter(agent => !isIdleAttention(nativeAttention[agent.session_id]));
  const idleCount = loadedSubagents.length - shownSubagents.length + nativeAgents.length - shownNatives.length;
  const idleToggle = showIdle ? (
    <button type="button" onClick={() => setShowIdle(false)} className="mb-3 text-[12px] text-muted underline hover:text-fg">
      {t('Hide idle sub-agents')}
    </button>
  ) : idleCount > 0 ? (
    <button type="button" onClick={() => setShowIdle(true)} className="mb-3 text-[12px] text-muted underline hover:text-fg">
      {tn(idleCount, 'Show %d idle sub-agent', 'Show %d idle sub-agents', idleCount)}
    </button>
  ) : null;

  const empty = total === 0 && !detailsUnknown && !page.loading && !page.error && !page.hasMore;
  const loading = page.loading && loadedSubagents.length === 0 && loadedReviewers.length === 0 && nativeAgents.length === 0;
  return {
    page, total, empty, loading, loadedReviewers, shownSubagents, shownNatives, idleToggle,
    subagentCount: subagentIds.length,
    reviewerCount: reviewerSessionIds.length,
    nativeCount: nativeAgents.length,
  };
}

export function SubagentsSheet({ onClose, ...props }: SubagentsSheetProps) {
  const { sessionId } = props;
  const {
    page, total, empty, loading, loadedReviewers, shownSubagents, shownNatives, idleToggle,
    subagentCount, reviewerCount, nativeCount,
  } = useSessionChildren(props);
  const navigating = useRef(false);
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
      {empty && <p className="py-6 text-center text-sm text-muted">{t('No sub-agents or reviewers.')}</p>}

      {loading && (
        <p className="py-4 text-center text-sm text-muted" role="status">{t('Loading…')}</p>
      )}

      {idleToggle}

      {shownSubagents.length > 0 && (
        <section className="mb-4">
          <h3 className="mb-1 flex items-center gap-1.5 text-[11px] uppercase tracking-wide text-muted">
            <Users className="size-3.5" aria-hidden />
            {tf('Sub-agents (%d)', subagentCount)}
          </h3>
          <ul className="divide-y divide-line/60 overflow-hidden rounded-lg border border-line">
            {shownSubagents.map(row => (
              <li key={row.id}>
                <button
                  type="button"
                  onClick={() => openChild(row.id, 'subagent')}
                  className="flex min-h-10 w-full items-center gap-2 px-2.5 py-1.5 text-left hover:bg-raised/60"
                >
                  <span className="min-w-0 flex-1 truncate text-[13px] text-fg"><ClippedSessionTitle row={row} /></span>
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
            {tf('Reviewers (%d)', reviewerCount)}
          </h3>
          <ul className="divide-y divide-line/60 overflow-hidden rounded-lg border border-line">
            {loadedReviewers.map(row => (
              <li key={row.id}>
                <button
                  type="button"
                  onClick={() => openChild(row.id, 'reviewer')}
                  className="flex min-h-10 w-full items-center gap-2 px-2.5 py-1.5 text-left hover:bg-raised/60"
                >
                  <span className="min-w-0 flex-1 truncate text-[13px] text-fg"><ClippedSessionTitle row={row} /></span>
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
            {tf('Native sub-agents (%d)', nativeCount)}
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
