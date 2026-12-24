import type { DecisionCard, PriorityItem } from '../../../web/src/api/types.ts';

export interface AttentionBaseline {
  incarnation: string;
  groups: Map<string, string>;
}

export function advanceAttention(
  previous: AttentionBaseline | null,
  incarnation: string,
  items: readonly PriorityItem[],
  cards: ReadonlyMap<string, DecisionCard>,
) {
  const prior = previous?.incarnation === incarnation ? previous.groups : null;
  const groups = new Map<string, string>();
  const changed: { item: PriorityItem; card?: DecisionCard }[] = [];
  for (const item of items) {
    // Seed even unloaded decisions on the first snapshot. Later, wait for
    // a new decision's card without forgetting a previously seen decision.
    const group = prior?.get(item.id);
    if (prior && group !== item.session_id) {
      const card = item.decision_id ? cards.get(item.decision_id) : undefined;
      if (item.kind === 'decision' && !card) {
        if (group !== undefined) groups.set(item.id, group);
        continue;
      }
      changed.push({ item, card });
    }
    groups.set(item.id, item.session_id);
  }
  return { baseline: { incarnation, groups }, changed };
}
