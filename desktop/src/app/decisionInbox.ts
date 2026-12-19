import type { PriorityDecisions, SessionRow } from '@/api/types';
import { visiblePriorityDecisionItems, type PendingPriorityAction } from '@/stores/useSessionStore';

export function decisionInbox(
  decisions: PriorityDecisions | undefined,
  rows: Record<string, SessionRow>,
  pending: Readonly<Record<string, PendingPriorityAction>> = {},
) {
  const visible = visiblePriorityDecisionItems(decisions, pending);
  const hidden = (decisions?.items.length ?? 0) - visible.length;
  const waitingSessions = new Set(visible.map(item => item.session_id));
  const waiting = (decisions?.waiting_session_ids ?? [])
    .filter(id => waitingSessions.has(id))
    .map(id => rows[id])
    .filter((row): row is SessionRow => row !== undefined);
  return { waiting, count: Math.max(0, (decisions?.count ?? 0) - hidden) };
}
