// Derived facts shared by the shell and views. One owner per question: the
// views ask these functions instead of recomputing from rows.

import type { DecisionCard, SessionRow, ViewerLaunchFailure, ViewerWorkspace } from '../api/types';
import type { Route } from './useUiStore';

/** A session that is itself an agent child of another session. */
export const isSubagentSession = (row: SessionRow): boolean => Boolean(row.subagent_parent_id);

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
    const failed = row.attention === 'failed' || row.attention === 'unreachable';
    if (failed && row.verdict.needs_person) result.push(row);
  }
  return result;
}

/** Count the daemon's visible open decisions whose session is in view. */
export function countsDecisionCard(card: DecisionCard, row: SessionRow | undefined): row is SessionRow {
  return row !== undefined && card.status === 'open' && card.hidden_in_priority !== true;
}

/** Answers and work completions share the Decisions-only Ignore preference. */
export function visibleFollowUps(row: SessionRow, tab: 'activity' | 'decisions'): boolean {
  return !row.notifications_ignored && (tab === 'activity' || !row.work_complete_ignored);
}

/** Work-complete is shown only while no higher-priority request owns the session. */
export function visibleWorkComplete(row: SessionRow, tab: 'activity' | 'decisions', hasDecision: boolean, accepted: Readonly<Record<string, string>> = {}): boolean {
  const episode = row.verdict?.work_complete?.episode_id;
  return Boolean(episode && visibleFollowUps(row, tab) && accepted[row.id] !== episode && !hasDecision &&
    row.attention !== 'needs_input' && row.attention !== 'failed' && row.attention !== 'unreachable' &&
    row.notification_card?.badge !== 'needs_input' && !row.notification_card?.has_decision_form);
}

/** Launch failures from the daemon that have not been dismissed in this client. */
export function visibleLaunchFailures(
  failures: readonly ViewerLaunchFailure[] | undefined,
  dismissed?: Readonly<Record<string, true>>,
): ViewerLaunchFailure[] {
  if (!failures?.length) return [];
  return dismissed ? failures.filter(failure => !dismissed[failure.id]) : [...failures];
}

export function attentionCount(
  rows: Iterable<SessionRow>,
  launchFailures: readonly ViewerLaunchFailure[] | undefined,
  cards?: readonly DecisionCard[],
  acceptedWork: Readonly<Record<string, string>> = {},
): number {
  const all = Array.from(rows);
  const ids = new Set(attentionSessions(all).map(row => row.id));
  const byId = new Map(all.map(row => [row.id, row]));
  for (const card of cards ?? []) {
    const row = byId.get(card.session_id);
    if (countsDecisionCard(card, row)) ids.add(row.id);
  }
  for (const row of all) if (visibleWorkComplete(row, 'decisions', (cards ?? []).some(card => card.session_id === row.id && countsDecisionCard(card, row)), acceptedWork)) ids.add(row.id);
  return ids.size + (launchFailures?.length ?? 0);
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
