import { useViewerSessionsPage } from '../useViewerSessionsPage';
// Workspaces: the default all-workspaces dashboard, one workspace, or the
// virtual workspace of a parent's sub-agents / reviewers.

import { ArrowLeft, FolderKanban, Plus, RotateCw, TriangleAlert, X } from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import { useShallow } from 'zustand/react/shallow';
import type { SessionRow, ViewerSession } from '../../api/types';
import { selectedWorkspaceId } from '../../stores/selectors';
import { selectSessionGone, selectDetailLoading, selectDetailError, selectSessionRow, useRetainedSessionDetail, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { t, tf, tn } from '../../l10n';
import { SessionCard } from './SessionCard';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export type DashboardViewProps = {
  workspaceId?: string;
  subagentParentId?: string;
  childKind?: 'reviewer';
};

const FLAGGED_ATTENTION = new Set(['needs_input', 'important', 'failed', 'unreachable', 'unread']);

function sessionTime(row: SessionRow): number {
  const timestamp = row.last_agent_text_at_ms ?? Date.parse(row.created_at);
  return Number.isFinite(timestamp) ? timestamp : 0;
}

function sortSessions(rows: SessionRow[]): SessionRow[] {
  return [...rows].sort(
    (left, right) =>
      Number(FLAGGED_ATTENTION.has(right.attention)) - Number(FLAGGED_ATTENTION.has(left.attention)) ||
      sessionTime(right) - sessionTime(left) ||
      String(left.title || '').localeCompare(String(right.title || '')) ||
      left.id.localeCompare(right.id),
  );
}

function childIds(parent: ViewerSession | SessionRow | undefined, reviewer: boolean): string[] {
  if (!parent) return [];
  const reviewers = new Set(parent.reviewer_session_ids ?? []);
  return (parent.subagent_session_ids ?? []).filter(id => reviewers.has(id) === reviewer);
}

function workspaceChain(
  parentId: string,
  rowById: (id: string) => SessionRow | undefined,
): { id: string; row?: SessionRow }[] {
  const chain: { id: string; row?: SessionRow }[] = [];
  const seen = new Set<string>();
  let current: string | undefined = parentId;
  while (current && !seen.has(current)) {
    seen.add(current);
    const row: SessionRow | undefined = rowById(current);
    chain.push({ id: current, row });
    current = row?.subagent_parent_id;
  }
  return chain.reverse();
}

export default function DashboardView({ workspaceId, subagentParentId, childKind }: DashboardViewProps) {
  const workspacesValue = useSessionStore(state => state.meta?.workspaces);
  const noticesValue = useSessionStore(state => state.meta?.notices);
  const failuresValue = useSessionStore(state => state.meta?.launch_failures);
  const page = useViewerSessionsPage(subagentParentId ? { scope: 'children', parent_id: subagentParentId, child_kind: childKind ?? 'subagent' } : null, { enabled: Boolean(subagentParentId) });
  const children = useMemo(() => Object.fromEntries(page.rows.map(row => [row.id, row])), [page.rows]);
  const rows = useSessionStore(state => state.sessionsById);
  const navigate = useUiStore(state => state.navigate);
  const setSelectedWorkspaceId = useUiStore(state => state.setSelectedWorkspaceId);
  const [dismissedNotices, setDismissedNotices] = useState<ReadonlySet<number>>(() => new Set());
  const [dismissedFailures, setDismissedFailures] = useState<ReadonlySet<string>>(() => new Set());

  const parent = useSessionStore(state => subagentParentId ? selectSessionRow(state, subagentParentId) : undefined);
  const parentGone = useSessionStore(state => subagentParentId ? selectSessionGone(state, subagentParentId) : false);
  const reviewer = childKind === 'reviewer';
  const detailLoading = useSessionStore(state =>
    subagentParentId ? selectDetailLoading(state, subagentParentId) : false,
  );
  const detailError = useSessionStore(state =>
    subagentParentId ? selectDetailError(state, subagentParentId) : undefined,
  );

  useRetainedSessionDetail(subagentParentId);

  const workspaces = workspacesValue ?? [];
  const workspaceNames = useMemo(() => {
    const names: Record<string, string> = {};
    for (const workspace of workspaces) names[workspace.id] = workspace.name;
    return names;
  }, [workspaces]);

  const actionWorkspace =
    workspaceId ??
    selectedWorkspaceId({ name: 'workspace', workspaceId }, workspaces, id => rows[id]);

  const visibleSessions = useMemo(() => {
    if (subagentParentId) {
      return sortSessions(
        (parent ? childIds(parent, reviewer) : Object.keys(children))
          .map(id => rows[id] ?? children[id])
          .filter((row): row is SessionRow => Boolean(row)),
      );
    }
    return sortSessions(
      Object.values(rows).filter(row => {
        if (row.subagent_parent_id || !row.verdict.live_dashboard) return false;
        return workspaceId ? row.workspace_id === workspaceId : true;
      }),
    );
  }, [parent, reviewer, rows, children, subagentParentId, workspaceId]);

  const parentPending = Boolean(subagentParentId && !parent && (detailLoading || (!detailError && !parentGone)));
  const parentFailed = Boolean(subagentParentId && !parent && !detailLoading && detailError);
  const notices = (noticesValue ?? []).filter(notice => !dismissedNotices.has(notice.id));
  const launchFailures = (failuresValue ?? []).filter(
    failure => !dismissedFailures.has(failure.id),
  );

  // Subscribed to the chain's rows only: each entry is the held row, or the id where none is held.
  const chainEntries = useSessionStore(useShallow(state => subagentParentId
    ? workspaceChain(subagentParentId, id => selectSessionRow(state, id)).map(segment => segment.row ?? segment.id)
    : []));
  const chain = chainEntries.map(entry => (typeof entry === 'string' ? { id: entry } : { id: entry.id, row: entry }));
  const missingAncestor = chain.find(segment => !segment.row || segment.row.detail === false)?.id;
  useEffect(() => {
    if (missingAncestor) void useSessionStore.getState().ensureSessionDetail(missingAncestor).catch(() => {});
  }, [missingAncestor]);
  const heading = subagentParentId
    ? reviewer
      ? t('Reviewers')
      : t('Sub-agents')
    : workspaceId
      ? workspaceNames[workspaceId] || t('Workspace')
      : t('Workspaces');

  return (
    <div className="mx-auto flex w-full max-w-6xl min-w-0 flex-col gap-4 p-4 pb-8">
      <header className="flex min-w-0 flex-col gap-3">
        {subagentParentId ? (
          <nav aria-label={t('Breadcrumb')} className="flex min-w-0 flex-wrap items-center gap-1 text-[13px]">
            {chain.map((segment, index) => (
              <span key={segment.id} className="flex min-w-0 items-center gap-1">
                {index > 0 && (
                  <span className="text-muted" aria-hidden>
                    /
                  </span>
                )}
                <button
                  type="button"
                  aria-label={
                    segment.id === subagentParentId
                      ? tf('Back to %s', segment.row?.title || segment.id)
                      : undefined
                  }
                  onClick={() => navigate({ name: 'conversation', sessionId: segment.id })}
                  className="inline-flex min-h-11 max-w-full items-center gap-1 break-words rounded px-1 text-accent hover:underline"
                >
                  {index === 0 && <ArrowLeft className="size-3.5 shrink-0" aria-hidden />}
                  {segment.row?.title || segment.id}
                </button>
              </span>
            ))}
            <span className="text-muted" aria-hidden>
              /
            </span>
            <span aria-current="page" className="break-words font-medium text-fg">
              {reviewer ? t('Reviewers') : t('Sub-agents')}
            </span>
          </nav>
        ) : (
          <>
            <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
              <div className="min-w-0">
                <h1 className="break-words text-xl font-semibold text-fg">{heading}</h1>
                <p className="mt-0.5 text-sm text-muted">
                  {tn(visibleSessions.length, '%d session', '%d sessions', visibleSessions.length)}
                </p>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <a
                  href={actionWorkspace ? `#workspace/${actionWorkspace}/new` : undefined}
                  aria-disabled={!actionWorkspace}
                  onClick={event => {
                    event.preventDefault();
                    if (actionWorkspace) navigate({ name: 'new', workspaceId: actionWorkspace });
                  }}
                  className={`inline-flex min-h-11 items-center gap-1.5 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg ${
                    actionWorkspace ? '' : 'pointer-events-none opacity-50'
                  }`}
                >
                  <Plus className="size-4" aria-hidden />
                  {t('New session')}
                </a>
                <a
                  href={actionWorkspace ? `#workspace/${actionWorkspace}/resume` : undefined}
                  aria-disabled={!actionWorkspace}
                  onClick={event => {
                    event.preventDefault();
                    if (actionWorkspace) navigate({ name: 'resume', workspaceId: actionWorkspace });
                  }}
                  className={`inline-flex min-h-11 items-center gap-1.5 rounded-lg border border-line bg-raised px-4 text-sm font-semibold text-fg ${
                    actionWorkspace ? '' : 'pointer-events-none opacity-50'
                  }`}
                >
                  <RotateCw className="size-4" aria-hidden />
                  {t('Resume')}
                </a>
              </div>
            </div>
            <nav aria-label={t('Workspaces')} className="flex min-w-0 flex-wrap items-center gap-2">
              <button
                type="button"
                aria-pressed={!workspaceId}
                onClick={() => { setSelectedWorkspaceId(null); navigate({ name: 'workspace' }); }}
                className={`min-h-11 rounded-lg border px-3 text-sm font-medium ${
                  !workspaceId
                    ? 'border-accent bg-accent/15 text-accent'
                    : 'border-line bg-raised text-fg'
                }`}
              >
                {t('All workspaces')}
              </button>
              {workspaces.map(workspace => (
                <button
                  key={workspace.id}
                  type="button"
                  aria-pressed={workspaceId === workspace.id}
                  onClick={() => { setSelectedWorkspaceId(workspace.id); navigate({ name: 'workspace', workspaceId: workspace.id }); }}
                  className={`min-h-11 max-w-full break-words rounded-lg border px-3 text-sm font-medium ${
                    workspaceId === workspace.id
                      ? 'border-accent bg-accent/15 text-accent'
                      : 'border-line bg-raised text-fg'
                  }`}
                >
                  {workspace.name}
                </button>
              ))}
            </nav>
          </>
        )}
      </header>

      {notices.length > 0 && (
        <section aria-label={t('Notices')} className="flex min-w-0 flex-col gap-2">
          {notices.map(notice => (
            <div
              key={notice.id}
              role="status"
              className="flex min-w-0 items-start gap-2 rounded-xl border border-warn/50 bg-warn/10 p-3"
            >
              <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warn" aria-hidden />
              <p className="min-w-0 flex-1 break-words text-[13px] text-fg">{notice.text}</p>
              <button
                type="button"
                aria-label={t('Dismiss notice')}
                onClick={() =>
                  setDismissedNotices(current => new Set([...current, notice.id]))
                }
                className="inline-flex size-11 shrink-0 items-center justify-center rounded text-muted hover:text-fg"
              >
                <X className="size-4" aria-hidden />
              </button>
            </div>
          ))}
        </section>
      )}

      {launchFailures.length > 0 && (
        <section aria-label={t('Launch failures')} className="flex min-w-0 flex-col gap-2">
          {launchFailures.map(failure => (
            <div
              key={failure.id}
              role="alert"
              className="flex min-w-0 items-start gap-2 rounded-xl border border-danger/50 bg-danger/10 p-3"
            >
              <TriangleAlert className="mt-0.5 size-4 shrink-0 text-danger" aria-hidden />
              <div className="min-w-0 flex-1">
                <p className="break-words text-[13px] font-semibold text-fg">
                  {t('A session could not be started')}
                </p>
                <p className="mt-0.5 break-words text-[13px] text-fg">
                  {failure.error ||
                    t('Check the project and target, then retry. Details are in the daemon logs.')}
                </p>
              </div>
              {failure.session_id && rows[failure.session_id] && (
                <button
                  type="button"
                  onClick={() =>
                    navigate({ name: 'conversation', sessionId: failure.session_id! })
                  }
                  className="min-h-11 shrink-0 rounded-lg border border-line bg-surface px-3 text-xs font-semibold text-fg"
                >
                  {t('Open')}
                </button>
              )}
              <button
                type="button"
                aria-label={t('Dismiss launch failure')}
                onClick={() =>
                  setDismissedFailures(current => new Set([...current, failure.id]))
                }
                className="inline-flex size-11 shrink-0 items-center justify-center rounded text-muted hover:text-fg"
              >
                <X className="size-4" aria-hidden />
              </button>
            </div>
          ))}
        </section>
      )}

      {parentGone ? <p role="status">{t('This session no longer exists.')}</p> : parentFailed ? (
        <div role="alert" className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-danger/50 bg-danger/10 p-3 text-sm text-danger">
          <p>{tf('Could not load the parent session: %s', detailError ?? '')}</p>
          <button
            type="button"
            onClick={() => void useSessionStore.getState().ensureSessionDetail(subagentParentId!, { force: true }).catch(() => {})}
            className="rounded-md border border-danger/40 px-2.5 py-1 text-xs font-medium text-danger hover:bg-danger/10"
          >
            {t('Retry')}
          </button>
        </div>
      ) : subagentParentId && parent && detailError && !detailLoading && visibleSessions.length === 0 ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm text-danger">
          <p>{tf('Could not load the parent session: %s', detailError)}</p>
          <button
            type="button"
            onClick={() => void useSessionStore.getState().ensureSessionDetail(subagentParentId, { force: true }).catch(() => {})}
            className="rounded-md border border-danger/40 px-2.5 py-1 text-xs font-medium text-danger hover:bg-danger/10"
          >
            {t('Retry')}
          </button>
        </div>
      ) : (parentPending || (subagentParentId && visibleSessions.length === 0 && (detailLoading || page.loading))) && (
        <p role="status" className="text-sm text-muted">
          {t('Loading sessions…')}
        </p>
      )}

      {page.error && <div role="alert">{page.error} <button type="button" disabled={page.loading} onClick={page.retry}>{t('Retry')}</button></div>}
      {visibleSessions.length === 0 ? (
        !page.error && !page.loading && !parentPending && !parentFailed && !parentGone && (
          <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
            <FolderKanban className="size-9 text-muted" aria-hidden />
            <h2 className="text-lg font-semibold text-fg">
              {subagentParentId ? (reviewer ? t('No reviewers yet') : t('No sub-agents yet')) : t('No sessions here yet')}
            </h2>
            <p className="max-w-sm text-sm text-muted">
              {subagentParentId
                ? t('When this session delegates work, its children appear here.')
                : t('Start a new session in this workspace to see it here.')}
            </p>
          </section>
        )
      ) : (
        <div className="grid min-w-0 grid-cols-1 gap-3 lg:grid-cols-2 xl:grid-cols-3">
          {visibleSessions.map(session => (
            <SessionCard
              key={session.id}
              session={session}
              workspaceName={
                session.workspace_id ? workspaceNames[session.workspace_id] : undefined
              }
            />
          ))}
        </div>
      )}
      {page.hasMore && <button type="button" disabled={page.loading} onClick={page.loadMore}>{page.loading ? t('Loading…') : t('Load more')}</button>}
    </div>
  );
}
