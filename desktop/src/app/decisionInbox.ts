import type { DecisionCard, SessionRow } from '@/api/types';
import { decisionSessionGroups, flattenDecisionGroups, hasLiveElicitation, visibleDecisionCards } from '@/features/notifications/notificationsLogic';

export function decisionInbox(rows: Record<string, SessionRow>, cards: readonly DecisionCard[], acceptedWork: Record<string, string>, skipped: readonly string[]) {
  const all = Object.values(rows);
  const byId = new Map(all.map(row => [row.id, row]));
  const groups = decisionSessionGroups(visibleDecisionCards(cards, byId), byId, all.filter(hasLiveElicitation), acceptedWork, skipped);
  // Skipped cards can split one session across multiple groups.
  const waiting = [...new Set(groups.map(group => group.row))];
  return { waiting, count: flattenDecisionGroups(groups).length };
}
