import type { DecisionCard, PriorityItem } from '../../../web/src/api/types.ts';

export interface AttentionBaseline {
  /** The newest event the daemon had recorded when the app opened. Whatever it recorded by then was already waiting. */
  opened: number;
  /** The group under which each item alerted or was already waiting, kept after the item leaves the list. */
  seen: Map<string, string>;
}

/**
 * Compare a list with the one before, which may come from an earlier daemon
 * process. The first list alerts for nothing. `recorded` is the daemon's
 * newest recorded event. The result takes over `previous.seen` and updates it
 * in place, because it holds every item since sign-in: do not use `previous`
 * again.
 */
export function advanceAttention(
  previous: AttentionBaseline | null,
  listed: readonly PriorityItem[],
  cards: ReadonlyMap<string, DecisionCard>,
  recorded: number,
) {
  const opened = previous?.opened ?? recorded;
  const seen = previous?.seen ?? new Map<string, string>();
  const changed: { item: PriorityItem; card?: DecisionCard }[] = [];
  for (const item of listed) {
    const group = seen.get(item.id);
    // An item with no sequence is newer than any the daemon has recorded. One
    // that moves to another group needs an alert that opens that group.
    if (previous && group !== item.session_id && (group !== undefined || item.seq === undefined || item.seq > opened)) {
      const card = item.decision_id ? cards.get(item.decision_id) : undefined;
      // Wait for a new decision's card.
      if (item.kind === 'decision' && !card) continue;
      changed.push({ item, card });
    }
    seen.set(item.id, item.session_id);
  }
  return { baseline: { opened, seen }, changed };
}
