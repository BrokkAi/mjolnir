import type { DecisionCard, PriorityItem, SessionRow } from '../../../web/src/api/types.ts';

type Rows = Readonly<Record<string, Pick<SessionRow, 'attention' | 'notifications_ignored'> | undefined>>;

export interface AttentionBaseline {
  /** The items that were waiting, by ID. An ID is stored, so it survives a daemon restart. */
  items: ReadonlyMap<string, PriorityItem>;
  /** The newest event the daemon had recorded when the app opened. Whatever it recorded by then was already waiting. */
  opened: number;
  /** The group under which each item alerted or was already waiting, kept after the item leaves the list. */
  seen: Map<string, string>;
}

/** The sessions whose workers report an item. The daemon stores decisions and answers, and always lists them itself. */
function reporters(item: PriorityItem): string[] {
  return item.kind === 'decision' || item.reasons?.includes('answer') ? [] : [item.session_id, item.target_session_id || item.form?.holder || item.session_id];
}

/** The daemon stops listing a session's items while it cannot reach the worker or the session has failed. */
function reportsNothing(attention: SessionRow['attention'] | undefined): boolean {
  return attention === 'unknown' || attention === 'unreachable' || attention === 'failed';
}

function suppressibleByMute(item: PriorityItem): boolean {
  return item.kind === 'follow_up';
}

/** The items still waiting: those listed, and those whose session cannot report them now. */
export function waitingItems(previous: AttentionBaseline | null, items: readonly PriorityItem[], rows: Rows): PriorityItem[] {
  const listed = new Set(items.map(item => item.id));
  const held = [...previous?.items.values() ?? []].filter(item => !listed.has(item.id) &&
    !(suppressibleByMute(item) && rows[item.session_id]?.notifications_ignored === true) && reporters(item).some(id => reportsNothing(rows[id]?.attention)));
  return [...items, ...held];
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
  rows: Rows,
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
  const items = new Map(waitingItems(previous, listed, rows).map(item => [item.id, item]));
  return { baseline: { items, opened, seen }, changed };
}
