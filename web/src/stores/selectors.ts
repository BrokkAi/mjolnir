// Derived facts shared by the shell and views. One owner per question: the
// views ask these functions instead of recomputing from rows.

import type { SessionRow, ViewerLaunchFailure, ViewerWorkspace } from '../api/types';
import type { Route } from './useUiStore';

/** A session that is itself an agent child of another session. */
export const isSubagentSession = (row: SessionRow): boolean => Boolean(row.subagent_parent_id);

/**
 * Whether a sub-agent counts toward its parent's `verdict.working_children`:
 * the daemon counts a child whose branch is working, the child itself or any
 * of its descendants (`daemon_verdicts.go`). The Sub-agents sheet opens
 * showing these, the members of the count its button displays.
 */
export const countsAsWorkingSubagent = (row: SessionRow): boolean =>
  row.verdict.working || (row.verdict.working_descendants ?? 0) > 0;

export function isLiveFailureSession(row: SessionRow): boolean {
  return (row as SessionRow & { archived?: boolean }).archived !== true &&
    row.notifications_ignored !== true &&
    (row.attention === 'failed' || row.attention === 'unreachable') &&
    row.verdict.needs_person === true;
}

/**
 * Sessions that need the person: a published notification card (a live
 * vanilla elicitation always publishes one), or a failed or unreachable
 * session that needs a person. Sessions the person muted are excluded.
 * This is what decides the default screen; the Priority view owns the
 * richer ordering.
 */
export function attentionSessions(rows: Iterable<SessionRow>): SessionRow[] {
  const result: SessionRow[] = [];
  for (const row of rows) {
    if (row.notifications_ignored === true) continue;
    if (row.notification_card) {
      result.push(row);
      continue;
    }
    if (isLiveFailureSession(row)) result.push(row);
  }
  return result;
}

/** Launch failures from the daemon that have not been dismissed in this client. */
export function visibleLaunchFailures(
  failures: readonly ViewerLaunchFailure[] | undefined,
  dismissed?: Readonly<Record<string, true>>,
): ViewerLaunchFailure[] {
  if (!failures?.length) return [];
  return dismissed ? failures.filter(failure => !dismissed[failure.id]) : [...failures];
}

/**
 * The workspace a route names, or the one to fall back to: the most recently
 * opened. Mirrors the previous viewer's selection rules.
 */
export function selectedWorkspaceId(
  route: Route,
  workspaces: readonly ViewerWorkspace[],
  rowById: (id: string) => SessionRow | undefined,
): string | undefined {
  if ('subagentParentId' in route && route.subagentParentId) {
    return rowById(route.subagentParentId)?.workspace_id;
  }
  if ('workspaceId' in route && route.workspaceId && workspaces.some(w => w.id === route.workspaceId)) {
    return route.workspaceId;
  }
  if (route.name === 'conversation') {
    const workspace = rowById(route.sessionId)?.workspace_id;
    if (workspace) return workspace;
  }
  return workspaces.reduce<ViewerWorkspace | undefined>(
    (recent, workspace) =>
      !recent || (workspace.last_opened_at || '') > (recent.last_opened_at || '') ? workspace : recent,
    undefined,
  )?.id;
}

/**
 * The route to render. A hash that names no screen opens Priority when something needs attention, else the active workspace.
 */
export function effectiveRoute(
  route: Route,
  implicit: boolean,
  hasAttention: boolean,
  rememberedWorkspaceId?: string | null,
): Route {
  if (implicit && route.name === 'workspace' && !route.workspaceId) {
    if (hasAttention) return { name: 'priority' };
    if (rememberedWorkspaceId) return { name: 'workspace', workspaceId: rememberedWorkspaceId };
  }
  return route;
}
