import type { FailureIdentity, SessionRow } from '../../../web/src/api/types.ts';

/** What an alert was raised for, and the session that asked when that is a sub-agent of the listed one. */
export interface AttentionEntry {
  value: string;
  holder?: string | null;
}

export type AttentionBaseline = ReadonlyMap<string, AttentionEntry>;

type AttentionRow = Pick<SessionRow, 'attention' | 'notifications_ignored'>;

/**
 * The listed sessions whose waiting item the daemon cannot confirm or clear
 * yet. A daemon that just started reports a session as `unknown`, with nothing
 * waiting, until the session's worker reconnects. A sub-agent's question is
 * listed on its parent, whose own worker can reconnect first; the parent's own
 * failure is still news. The daemon pauses its alerts by the same rule
 * (`store.CardEntries`).
 */
export function heldAttention(previous: AttentionBaseline | null, rows: Readonly<Record<string, AttentionRow | undefined>>): Set<string> {
  const held = new Set<string>();
  for (const [id, { holder }] of previous ?? []) {
    const row = rows[id];
    if (!row || row.notifications_ignored === true) continue;
    const failed = row.attention === 'failed' || row.attention === 'unreachable';
    if (row.attention === 'unknown' || (!failed && holder && rows[holder]?.attention === 'unknown')) held.add(id);
  }
  return held;
}

/**
 * Compare a list with the one before it, which may come from an earlier daemon
 * process: item identities are stored, so they survive a restart. A missing
 * baseline is the first list, not a set of new alerts. A held item keeps its
 * entry and is compared once the daemon can report on it again.
 */
export function advanceAttention(
  previous: AttentionBaseline | null,
  entries: AttentionBaseline,
  held: ReadonlySet<string> = new Set(),
): { baseline: AttentionBaseline; changed: string[] } {
  const baseline = new Map(entries);
  for (const id of held) {
    const entry = previous?.get(id);
    if (entry) baseline.set(id, entry);
  }
  return {
    baseline,
    changed: previous ? [...baseline].filter(([id, entry]) => previous.get(id)?.value !== entry.value).map(([id]) => id) : [],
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

/** The controls a decision alert offers; a change replaces its notification once. */
export function decisionAttentionIdentity(card: {
  kind?: string;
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
