import type { FailureIdentity, SessionRow } from '../../../web/src/api/types.ts';

/** What an alert was raised for. */
export interface AttentionEntry {
  /** The session's own failure or newest update; null when only a question waits. */
  own: string | null;
  /** The question shown, and the session that asked it: the listed one or a sub-agent of it. */
  question?: { value: string; holder: string | null };
}

export type AttentionBaseline = ReadonlyMap<string, AttentionEntry>;

type AttentionRow = Pick<SessionRow, 'attention' | 'notifications_ignored'>;

/**
 * The list to compare and show, given the one before it. A daemon that just
 * started reports a session as `unknown`, with nothing waiting, until the
 * session's worker reconnects, so that session keeps its entry. A sub-agent's
 * question is listed on its parent, whose own worker can reconnect first: the
 * parent keeps only that question, and whatever it reports itself is news. The
 * daemon pauses its alerts by the same rule (`store.CardEntries`).
 */
export function withHeldAttention(
  previous: AttentionBaseline | null,
  current: AttentionBaseline,
  rows: Readonly<Record<string, AttentionRow | undefined>>,
): AttentionBaseline {
  const entries = new Map(current);
  for (const [id, entry] of previous ?? []) {
    const row = rows[id];
    if (!row || row.notifications_ignored === true) continue;
    if (row.attention === 'unknown') {
      entries.set(id, entry);
      continue;
    }
    const failed = row.attention === 'failed' || row.attention === 'unreachable';
    const now = current.get(id);
    if (!failed && !now?.question && entry.question?.holder && rows[entry.question.holder]?.attention === 'unknown') {
      entries.set(id, { own: now?.own ?? null, question: entry.question });
    }
  }
  return entries;
}

/**
 * The entries that differ from the list before, which may come from an earlier
 * daemon process: item identities are stored, so they survive a restart. A
 * missing baseline is the first list, not a set of new alerts.
 */
export function changedAttention(previous: AttentionBaseline | null, entries: AttentionBaseline): string[] {
  if (!previous) return [];
  return [...entries].filter(([id, entry]) => {
    const before = previous.get(id);
    return !before || before.own !== entry.own || before.question?.value !== entry.question?.value;
  }).map(([id]) => id);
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
