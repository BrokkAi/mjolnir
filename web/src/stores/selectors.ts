// Derived facts shared by the shell and views. One owner per question: the
// views ask these functions instead of recomputing from rows.

import type { SessionAttention, SessionRow, ViewerLaunchFailure, ViewerWorkspace } from '../api/types';
import { visiblePriorityNotificationCount } from './priorityNotifications';
import type { SessionState } from './useSessionStore';
import type { Route } from './useUiStore';

/** A session that is itself an agent child of another session. */
export const isSubagentSession = (row: SessionRow): boolean => Boolean(row.subagent_parent_id);

/**
 * Whether a session reads as idle with nothing unread. The TUI's "not idle"
 * session filter (`SessionStateFilterNotIdle`) keeps everything else, and
 * the Sub-agents list opens with it; unknown activity is kept.
 */
export const isIdleAttention = (attention: SessionAttention | undefined): boolean =>
  attention === 'idle' || attention === 'inactive';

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

/** The visible launch failures Priority shows: muting a session keeps its failures out of Priority, not out of Workspaces. */
export function priorityLaunchFailures(
  { meta, dismissedLaunchFailureIds, sessionsById }: Pick<SessionState, 'meta' | 'dismissedLaunchFailureIds' | 'sessionsById'>,
): ViewerLaunchFailure[] {
  return visibleLaunchFailures(meta?.launch_failures, dismissedLaunchFailureIds)
    .filter(failure => !(failure.session_id && sessionsById[failure.session_id]?.notifications_ignored));
}

/** Whether Priority has something for the person, which makes it the first screen of a launch that names none. */
export function hasStartupAttention(
  state: Pick<SessionState, 'meta' | 'dismissedLaunchFailureIds' | 'sessionsById' | 'pendingPriorityActions'>,
): boolean {
  return visiblePriorityNotificationCount(state.meta?.priority_notifications, state.pendingPriorityActions) > 0 ||
    priorityLaunchFailures(state).length > 0 ||
    state.meta?.priority_activity?.items.some(item => item.kind === 'failure' && !item.historical) === true ||
    Object.values(state.sessionsById).some(isLiveFailureSession);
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

/** The workspace the person last chose, unless it no longer exists. */
export function rememberedWorkspaceId(
  workspaces: readonly ViewerWorkspace[] | undefined,
  remembered: string | null,
): string | null {
  return workspaces?.some(workspace => workspace.id === remembered) ? remembered : null;
}
