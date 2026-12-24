import type { FailureIdentity, SessionRow } from '../../../web/src/api/types.ts';

/** What each open alert shows, by session or decision. */
export type AttentionBaseline = ReadonlyMap<string, string>;

/**
 * The list to compare and show, given the one before it. After a daemon restart
 * a session is `unknown`, with nothing listed, until its worker reconnects, so
 * it keeps its entry. Whatever the daemon lists for any other session is final.
 */
export function withHeldAttention(
  previous: AttentionBaseline | null,
  current: AttentionBaseline,
  rows: Readonly<Record<string, Pick<SessionRow, 'attention' | 'notifications_ignored'> | undefined>>,
): AttentionBaseline {
  const entries = new Map(current);
  for (const [id, entry] of previous ?? []) {
    if (rows[id]?.attention === 'unknown' && rows[id].notifications_ignored !== true) entries.set(id, entry);
  }
  return entries;
}

/**
 * The sessions the first list could not describe, because their workers had not
 * reconnected, and that no list has described since. `previous` is null for that
 * first list. A session that appears later never joins, so its first item alerts.
 */
export function awaitingFirstReport(
  previous: ReadonlySet<string> | null,
  rows: Readonly<Record<string, Pick<SessionRow, 'attention'> | undefined>>,
): ReadonlySet<string> {
  return new Set([...previous ?? Object.keys(rows)].filter(id => rows[id]?.attention === 'unknown'));
}

/**
 * The entries that differ from the list before, which may come from an earlier
 * daemon process: item identities are stored, so they survive a restart. A
 * missing baseline is the first list, not a set of new alerts.
 */
export function changedAttention(previous: AttentionBaseline | null, entries: AttentionBaseline): string[] {
  return previous ? [...entries].filter(([id, value]) => previous.get(id) !== value).map(([id]) => id) : [];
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
