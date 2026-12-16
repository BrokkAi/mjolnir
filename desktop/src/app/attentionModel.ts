import type { FailureIdentity } from '../../../web/src/api/types.ts';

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
  suspended?: boolean;
  options: readonly { recommended?: boolean; id: string }[];
}): DecisionOfferControls {
  const suspended = Boolean(card.suspended);
  const recommended = suspended ? undefined : card.options.find(option => option.recommended);
  return {
    ...(recommended ? { recommendedOptionId: recommended.id } : {}),
    canReply: !suspended,
    canDismiss: !suspended && card.kind !== 'review_checkin',
  };
}

/** The controls a decision alert offers; a change replaces its notification once. */
export function decisionAttentionIdentity(card: {
  kind?: string;
  suspended?: boolean;
  options: readonly { recommended?: boolean; id: string }[];
}): string {
  return JSON.stringify(decisionOfferControls(card));
}

export function failureIsCurrent(current: FailureIdentity, offered: FailureIdentity): boolean {
  return current.generation === offered.generation && current.state === offered.state &&
    current.last_error === offered.last_error;
}

export function muteDisposition(alreadyMuted: boolean, alertVisible: boolean): 'done' | 'mute' | 'stale' {
  if (alreadyMuted) return 'done';
  return alertVisible ? 'mute' : 'stale';
}
