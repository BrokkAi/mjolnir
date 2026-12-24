import type { ActivityState, FailureIdentity, SessionRow } from '../../../web/src/api/types.ts';

/** What an alert was raised for. */
export interface AttentionEntry {
  /** The session's own failure or newest update; null when only a question waits. */
  own: string | null;
  /** The question shown, and the session that asked it: the listed one or a sub-agent of it. */
  question?: { value: string; holder: string | null };
}

export type AttentionBaseline = ReadonlyMap<string, AttentionEntry>;

type AttentionRow = Pick<SessionRow, 'attention' | 'notifications_ignored'> & { activity_state?: ActivityState };

/** Whether the daemon has not heard from this session's worker, as after a daemon restart. */
function workerAway(row: AttentionRow | undefined): boolean {
  // A sub-agent's question can set `attention` while the listed session's own worker is still away.
  return row?.attention === 'unknown' || row?.activity_state?.state === 'unknown';
}

/**
 * The list to compare and show, given the one before it. Each part of an entry
 * comes from one worker: the session's own, or the one that asked the question.
 * While that worker is away the daemon lists nothing for the part, so the part
 * is kept. What the daemon does list always replaces it.
 */
export function withHeldAttention(
  previous: AttentionBaseline | null,
  current: AttentionBaseline,
  rows: Readonly<Record<string, AttentionRow | undefined>>,
): AttentionBaseline {
  const entries = new Map(current);
  for (const [id, before] of previous ?? []) {
    const row = rows[id];
    if (!row || row.notifications_ignored === true || row.attention === 'failed' || row.attention === 'unreachable') continue;
    const now = current.get(id);
    const own = now?.own ?? (workerAway(row) ? before.own : null);
    const question = now?.question ??
      (before.question && workerAway(rows[before.question.holder ?? id]) ? before.question : undefined);
    if (own !== null || question) entries.set(id, { own, question });
  }
  return entries;
}

/**
 * The entries with something new since the list before, which may come from an
 * earlier daemon process: item identities are stored, so they survive a restart.
 * An item that cleared is not news about the others. A missing baseline is the
 * first list, not a set of new alerts.
 */
export function changedAttention(previous: AttentionBaseline | null, entries: AttentionBaseline): string[] {
  if (!previous) return [];
  return [...entries].filter(([id, entry]) => {
    const before = previous.get(id);
    return !before || (entry.own !== null && entry.own !== before.own) ||
      (entry.question !== undefined && entry.question.value !== before.question?.value);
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
