import type { DecisionCard, PriorityItem, SessionRow } from '../../../web/src/api/types.ts';

type Rows = Readonly<Record<string, Pick<SessionRow, 'attention' | 'notifications_ignored'> | undefined>>;

export interface AttentionBaseline {
  /** The items that were waiting, by ID. An ID is stored, so it survives a daemon restart. */
  items: ReadonlyMap<string, PriorityItem>;
  /**
   * Sessions the first list could not describe, because their workers had not
   * reconnected, and that no list has described since. What they turn out to
   * hold was already waiting. A session that appears later never joins.
   */
  awaiting: ReadonlySet<string>;
}

/** The sessions whose workers report an item. The daemon stores decisions and answers, and always lists them itself. */
function reporters(item: PriorityItem): string[] {
  return item.kind === 'decision' || item.reasons?.includes('answer') ? [] : [item.session_id, item.target_session_id || item.form?.holder || item.session_id];
}

/**
 * The items still waiting. After a daemon restart a session is `unknown`, with
 * nothing listed, until its worker reconnects, so its items stay until then.
 */
export function waitingItems(previous: AttentionBaseline | null, items: readonly PriorityItem[], rows: Rows): PriorityItem[] {
  const listed = new Set(items.map(item => item.id));
  const held = [...previous?.items.values() ?? []].filter(item => !listed.has(item.id) &&
    rows[item.session_id]?.notifications_ignored !== true && reporters(item).some(id => rows[id]?.attention === 'unknown'));
  return [...items, ...held];
}

/** Compare a list with the one before, which may come from an earlier daemon process. The first list alerts for nothing. */
export function advanceAttention(
  previous: AttentionBaseline | null,
  listed: readonly PriorityItem[],
  cards: ReadonlyMap<string, DecisionCard>,
  rows: Rows,
) {
  const items = new Map<string, PriorityItem>();
  const changed: { item: PriorityItem; card?: DecisionCard }[] = [];
  for (const item of waitingItems(previous, listed, rows)) {
    const known = previous?.items.get(item.id);
    if (previous && known?.session_id !== item.session_id && !reporters(item).some(id => previous.awaiting.has(id))) {
      // Wait for a new decision's card, without forgetting a decision seen before.
      const card = item.decision_id ? cards.get(item.decision_id) : undefined;
      if (item.kind === 'decision' && !card) {
        if (known) items.set(item.id, known);
        continue;
      }
      changed.push({ item, card });
    }
    items.set(item.id, item);
  }
  const awaiting = new Set([...previous?.awaiting ?? Object.keys(rows)].filter(id => rows[id]?.attention === 'unknown'));
  return { baseline: { items, awaiting }, changed };
}
