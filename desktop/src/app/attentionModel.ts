import type { DecisionCard, PriorityItem } from '../../../web/src/api/types.ts';

/** A missing baseline is the first snapshot, not a set of new alerts. */
export interface AttentionBaseline {
  incarnation: string;
  entries: Map<string, string>;
}

export function advanceAttention(
  previous: AttentionBaseline | null,
  incarnation: string,
  entries: Map<string, string>,
): { baseline: AttentionBaseline; changed: string[] } {
  const prior = previous?.incarnation === incarnation ? previous.entries : null;
  return {
    baseline: { incarnation, entries },
    changed: prior ? [...entries].filter(([id, value]) => prior.get(id) !== value).map(([id]) => id) : [],
  };
}

export interface DecisionOfferControls {
  recommendedOptionId?: string;
  canReply: boolean;
  canDismiss: boolean;
}

/** The actions an alert may offer for a decision; Priority enforces the same rules on submit. */
export function decisionOfferControls(card: {
  kind?: string;
  options: readonly { recommended?: boolean; id: string }[];
}): DecisionOfferControls {
  const recommended = card.options.find(option => option.recommended);
  return {
    ...(recommended ? { recommendedOptionId: recommended.id } : {}),
    canReply: true,
    canDismiss: card.kind !== 'review_checkin',
  };
}

export interface WaitingNotification {
  item: PriorityItem;
  /** Where the person answers: a sub-agent's question is listed under its parent. */
  sessionId: string;
  card?: DecisionCard;
  /** A change replaces the item's alert once. */
  identity: string;
}

/**
 * The daemon's Notifications list, with the card of each decision. Cards
 * arrive on their own stream, so a decision waits here until its card has.
 */
export function waitingNotifications(items: readonly PriorityItem[], cards: readonly DecisionCard[]): WaitingNotification[] {
  const byId = new Map(cards.map(card => [card.decision_id, card]));
  return items.flatMap((item): WaitingNotification[] => {
    const sessionId = item.target_session_id || item.session_id;
    if (item.kind !== 'decision') return [{ item, sessionId, identity: '' }];
    const card = item.decision_id ? byId.get(item.decision_id) : undefined;
    return card ? [{ item, sessionId, card, identity: JSON.stringify(decisionOfferControls(card)) }] : [];
  });
}

export function muteDisposition(alreadyMuted: boolean, alertVisible: boolean): 'done' | 'mute' | 'stale' {
  if (alreadyMuted) return 'done';
  return alertVisible ? 'mute' : 'stale';
}
