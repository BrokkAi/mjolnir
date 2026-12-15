// Priority asks one question: which sessions need this person, in what order?
// The daemon publishes the facts; this module only orders and addresses them.

import type {
  DecisionCard,
  NotificationDismissal,
  NotificationMessageSelector,
  NotificationStackEntry,
  SessionAttention,
  SessionRow,
} from '../../api/types';
import { activeLocale, t, tc, tn } from '../../l10n';
import { countsDecisionCard, visibleWorkComplete } from '../../stores/selectors';

export type InboxBadge = 'needs_input' | 'important' | 'failed' | 'unreachable' | 'attention';

export interface InboxItem {
  row: SessionRow;
  badge: InboxBadge;
  /** Server time the card or message was raised. */
  timestamp: number;
}

export interface AcceptedDismissal {
  target: string;
  card: boolean;
}

const BADGE_RANK: Record<InboxBadge, number> = {
  needs_input: 0,
  important: 1,
  failed: 2,
  unreachable: 2,
  attention: 3,
};

function isFailedAttention(attention: SessionAttention | undefined): boolean {
  return attention === 'failed' || attention === 'unreachable';
}

/** A session whose failure needs a person, not merely a status row. */
export function isFailedSession(row: SessionRow): boolean {
  return isFailedAttention(row.attention);
}

/**
 * The dismissal the daemon currently publishes. A card owns its own dismissal;
 * a failed session without a card falls back to the row's dismissal.
 */
export function publishedDismissal(row: SessionRow): NotificationDismissal | null {
  if (row.notification_card) return row.notification_card.dismissal;
  if (!isFailedSession(row)) return null;
  return row.notification_dismissal ?? null;
}

/** The target a Dismiss button would send right now. */
export function dismissalTarget(row: SessionRow): NotificationDismissal | null {
  return row.notification_card
    ? row.notification_card.dismissal
    : row.notification_dismissal ?? null;
}

export function acceptedMatches(
  row: SessionRow,
  accepted: Record<string, AcceptedDismissal>,
): boolean {
  const seen = accepted[row.id];
  if (!seen) return false;
  return (
    seen.card === Boolean(row.notification_card) &&
    seen.target === JSON.stringify(publishedDismissal(row))
  );
}

/** Whether this session's notifications are muted on the server. */
export function notificationsIgnored(row: SessionRow): boolean {
  return row.notifications_ignored === true;
}

/**
 * Whether the session has a live vanilla elicitation waiting for the person.
 * The daemon is the single owner of this fact: it publishes
 * `notification_card.has_decision_form` only for a person-owned
 * elicitation (on the holder, or on an unmuted ancestor when the holder is a
 * muted subagent). Pending-elicitation counts alone must not be trusted — a
 * subagent whose elicitation routes to its parent still carries them, with
 * no form published. A muted session's elicitation is not shown.
 */
export function hasLiveElicitation(row: SessionRow): boolean {
  return !notificationsIgnored(row) && row.notification_card?.has_decision_form === true;
}

/** When the live elicitation was raised; the key Decisions orders it by. */
export function elicitationTimestamp(row: SessionRow): number {
  const card = row.notification_card;
  if (card?.form?.raised_at_ms && card.form.raised_at_ms > 0) return card.form.raised_at_ms;
  if (card?.since_ms && card.since_ms > 0) return card.since_ms;
  return sessionTimestamp(row);
}

/** The Decisions entry id for a session's elicitation. */
export function elicitationEntryId(sessionId: string): string {
  return `elicitation:${sessionId}`;
}

export function sessionTimestamp(row: SessionRow): number {
  return row.last_activity_at_ms ?? row.last_message_at_ms ?? Date.parse(row.updated_at) ?? 0;
}

function inboxBadge(row: SessionRow): InboxBadge {
  const card = row.notification_card;
  if (card?.badge === 'needs_input') return 'needs_input';
  if (card?.badge === 'important') return 'important';
  if (row.attention === 'needs_input') return 'needs_input';
  if (row.attention === 'important') return 'important';
  if (row.attention === 'failed') return 'failed';
  if (row.attention === 'unreachable') return 'unreachable';
  return 'attention';
}

export function badgeLabel(badge: InboxBadge): string {
  switch (badge) {
    case 'needs_input':
      return t('Needs input');
    case 'important':
      return t('Important');
    case 'failed':
      return tc('session state', 'Failed');
    case 'unreachable':
      return t('Unreachable');
    default:
      return t('Attention');
  }
}

export function badgeTone(badge: InboxBadge): string {
  switch (badge) {
    case 'needs_input':
      return 'border-warn/50 bg-warn/10 text-warn';
    case 'important':
      return 'border-accent/50 bg-accent/10 text-accent';
    case 'failed':
    case 'unreachable':
      return 'border-danger/50 bg-danger/10 text-danger';
    default:
      return 'border-line bg-raised text-muted';
  }
}

/**
 * Every session needing attention, newest first, with priority breaking ties.
 * Ignored and already-dismissed notifications do not appear.
 */
export function inboxItems(rows: Iterable<SessionRow>, accepted: Record<string, AcceptedDismissal> = {}): InboxItem[] {
  const items: InboxItem[] = [];
  for (const row of rows) {
    if (notificationsIgnored(row)) continue;
    const card = row.notification_card;
    const attention = row.attention;
    const include =
      Boolean(card) ||
      attention === 'important' ||
      isFailedAttention(attention);
    if (!include) continue;
    if (acceptedMatches(row, accepted)) continue;
    items.push({
      row,
      badge: inboxBadge(row),
      timestamp: card
        ? Math.max(
            card.since_ms ?? 0,
            card.form?.raised_at_ms ?? 0,
            ...card.entries.map(entry => entry.completed_at_ms ?? 0),
          ) || sessionTimestamp(row)
        : sessionTimestamp(row),
    });
  }
  return items.sort(
    (left, right) =>
      right.timestamp - left.timestamp ||
      BADGE_RANK[left.badge] - BADGE_RANK[right.badge] ||
      String(left.row.title || '').localeCompare(String(right.row.title || '')) ||
      left.row.id.localeCompare(right.row.id),
  );
}

/** When an ordinary notification was raised; the key Priority orders it by. */
export function inboxItemTimestamp(item: InboxItem): number {
  return item.timestamp;
}

/** Open Decision Cards whose session exists and is not muted; review check-ins ignore muting. */
export function visibleDecisionCards(
  cards: readonly DecisionCard[],
  rowById: ReadonlyMap<string, SessionRow>,
): DecisionCard[] {
  return cards.filter(card => {
    const row = rowById.get(card.session_id);
    // A check-in gate can only be answered here, so muting never hides it.
    return countsDecisionCard(card, row);
  });
}

export type PriorityEntry =
  | { kind: 'decision'; id: string; timestampMs: number; card: DecisionCard }
  | { kind: 'notification'; id: string; timestampMs: number; item: InboxItem }
  | { kind: 'work_complete'; id: string; key: string; timestampMs: number; row: SessionRow };

export function workCompleteEntryId(sessionId: string, episodeId: string): string {
  return `work_complete:${sessionId}:${episodeId}`;
}

const PRIORITY_KIND_RANK: Record<PriorityEntry['kind'], number> = {
  decision: 0,
  notification: 1,
  work_complete: 2,
};

/** The Activity feed shared by the web view and desktop navigation. */
export function selectPriorityEntries(state: {
  sessionsById: Record<string, SessionRow>;
  decisionCards: readonly DecisionCard[];
  acceptedDismissals: Record<string, AcceptedDismissal>;
  acceptedWorkCompleteDismissals?: Record<string, string>;
}) {
  const rows = Object.values(state.sessionsById);
  const rowMap = new Map(rows.map(row => [row.id, row]));
  const visibleCards = visibleDecisionCards(state.decisionCards, rowMap);
  const items = inboxItems(rows, state.acceptedDismissals);
  const decisionSessions = new Set(visibleCards.map(card => card.session_id));
  const acceptedWork = state.acceptedWorkCompleteDismissals ?? {};
  const workCompleteRows = rows.filter(row => visibleWorkComplete(row, decisionSessions.has(row.id), acceptedWork));
  return { rows, rowMap, visibleCards, items, entries: priorityEntries(items, visibleCards, workCompleteRows) };
}

/**
 * The unified Priority feed, newest first. Ties put Decision Cards before
 * notifications and work-complete follow-ups, then order by id, matching the Go TUI.
 * Nothing is dropped: a session's prose question is not the same question as
 * its Decision Card, and the Decisions tab is how to focus.
 * `cards` must already be visible (see `visibleDecisionCards`).
 */
export function priorityEntries(
  items: readonly InboxItem[],
  cards: readonly DecisionCard[],
  workCompleteRows: readonly SessionRow[] = [],
): PriorityEntry[] {
  const entries: PriorityEntry[] = cards.map(card => ({
    kind: 'decision',
    id: card.decision_id,
    timestampMs: card.created_at_ms,
    card,
  }));
  for (const item of items) {
    entries.push({ kind: 'notification', id: item.row.id, timestampMs: inboxItemTimestamp(item), item });
  }
  for (const row of workCompleteRows) {
    const work = row.verdict?.work_complete;
    if (!work) continue;
    const key = workCompleteEntryId(row.id, work.episode_id);
    entries.push({ kind: 'work_complete', id: key, key, timestampMs: work.idle_since_ms, row });
  }
  return entries.sort(
    (left, right) =>
      right.timestampMs - left.timestampMs ||
      PRIORITY_KIND_RANK[left.kind] - PRIORITY_KIND_RANK[right.kind] ||
      (left.id < right.id ? -1 : left.id > right.id ? 1 : 0),
  );
}

/** One thing the Decisions tab asks the person to answer, newest first. */
export type DecisionEntry =
  | { kind: 'decision'; id: string; key: string; timestampMs: number; card: DecisionCard }
  | { kind: 'elicitation' | 'question' | 'work_complete'; id: string; key: string; timestampMs: number; row: SessionRow };

export interface DecisionSessionGroup {
  sessionId: string;
  /** Stable React key: sessionId for the unskipped group, unique per deferred card. */
  groupKey: string;
  row: SessionRow;
  /** Open Decision Cards for the session, newest first. */
  cards: DecisionCard[];
  /** The session's live vanilla elicitation row, when it has one. */
  elicitation: SessionRow | null;
  /** Cards plus the elicitation, in the order the Decisions tab shows them. */
  entries: DecisionEntry[];
  newestTimestampMs: number;
}

/**
 * Visible Decision Cards and live vanilla elicitations grouped by session:
 * groups newest first (by their newest entry, then session id), entries
 * within a group newest first (Decision Cards before the elicitation on a
 * tie, then id). A card whose session has no row is skipped; an elicitation
 * row carries its own session row. A session contributes at most one
 * elicitation entry, however many requests are pending: the elicitation
 * host walks them one at a time.
 */
export function decisionSessionGroups(
  cards: readonly DecisionCard[],
  rowById: ReadonlyMap<string, SessionRow>,
  elicitationRows: readonly SessionRow[] = [],
  accepted: Record<string, AcceptedDismissal> = {},
  acceptedWork: Record<string, string> = {},
  skipped: readonly string[] = [],
): DecisionSessionGroup[] {
  const skipRank = (key: string) => skipped.indexOf(key);
  const bySession = new Map<string, DecisionSessionGroup>();
  const groupFor = (sessionId: string, row: SessionRow): DecisionSessionGroup => {
    const existing = bySession.get(sessionId);
    if (existing) return existing;
    const group: DecisionSessionGroup = {
      sessionId,
      groupKey: sessionId,
      row,
      cards: [],
      elicitation: null,
      entries: [],
      newestTimestampMs: 0,
    };
    bySession.set(sessionId, group);
    return group;
  };
  for (const card of cards) {
    const row = rowById.get(card.session_id);
    if (!row) continue;
    groupFor(card.session_id, row).cards.push(card);
  }
  for (const row of elicitationRows) {
    if (!hasLiveElicitation(row)) continue;
    const known = rowById.get(row.id) ?? row;
    groupFor(row.id, known).elicitation = known;
  }
  for (const row of rowById.values()) {
    if (notificationsIgnored(row)) continue;
    const question = row.notification_card?.badge === "needs_input" && !row.notification_card.has_decision_form && !acceptedMatches(row, accepted);
    const hasDecision = Boolean(bySession.get(row.id)?.cards.length);
    if (question || visibleWorkComplete(row, hasDecision, acceptedWork)) groupFor(row.id, row);
  }
  const groups = Array.from(bySession.values());
  for (const group of groups) {
    group.cards.sort(
      (left, right) =>
        right.created_at_ms - left.created_at_ms ||
        (left.decision_id < right.decision_id ? -1 : left.decision_id > right.decision_id ? 1 : 0),
    );
    const entries: DecisionEntry[] = group.cards.map(card => ({
      kind: 'decision',
      key: `decision:${card.decision_id}`,
      id: card.decision_id,
      timestampMs: card.created_at_ms,
      card,
    }));
    if (group.elicitation) {
      entries.push({
        kind: 'elicitation',
        id: elicitationEntryId(group.sessionId),
        key: `elicitation:${group.sessionId}:${group.elicitation.notification_card?.form?.request_id ?? ""}`,
        timestampMs: elicitationTimestamp(group.elicitation),
        row: group.elicitation,
      });
    }
    const row = group.row;
    const notification = row.notification_card;
    if (!notificationsIgnored(row) && notification?.badge === 'needs_input' && !notification.has_decision_form && !acceptedMatches(row, accepted)) {
      const latest = notification.entries[notification.entries.length - 1];
      const latestOrdinal = latest?.completed_ordinal ?? 0;
      const latestCompletedAt = latest?.completed_at_ms ?? 0;
      const identity =
        notification.dismissal != null
          ? JSON.stringify(notification.dismissal)
          : latestOrdinal > 0 || latestCompletedAt > 0
            ? `${notification.since_ms ?? 0}:${latestOrdinal}:${latestCompletedAt}`
            : `${notification.since_ms ?? 0}:${row.question_message ?? ''}`;
      const key = `question:${row.id}:${identity}`;
      entries.push({ kind: 'question', id: key, key, row, timestampMs: notification.since_ms ?? sessionTimestamp(row) });
    }
    const work = row.verdict?.work_complete;
    if (work && visibleWorkComplete(row, group.cards.length > 0, acceptedWork)) {
      const key = workCompleteEntryId(row.id, work.episode_id);
      entries.push({ kind: 'work_complete', id: key, key, row, timestampMs: work.idle_since_ms });
    }
    const rank = { decision: 0, elicitation: 1, question: 2, work_complete: 3 };
    entries.sort(
      (left, right) =>
        skipRank(left.key) - skipRank(right.key) ||
        right.timestampMs - left.timestampMs ||
        rank[left.kind] - rank[right.kind] ||
        (left.id < right.id ? -1 : left.id > right.id ? 1 : 0),
    );
    group.entries = entries;
    group.newestTimestampMs = entries[0]?.timestampMs ?? 0;
  }
  const orderedGroups = groups.flatMap(group => {
    const ready = group.entries.filter(entry => !skipped.includes(entry.key));
    const deferred = group.entries.filter(entry => skipped.includes(entry.key));
    return [
      ...(ready.length ? [{ ...group, groupKey: group.sessionId, entries: ready, newestTimestampMs: ready[0].timestampMs }] : []),
      ...deferred.map(entry => ({ ...group, groupKey: `${group.sessionId}:deferred:${entry.key}`, entries: [entry], newestTimestampMs: entry.timestampMs })),
    ];
  });
  const isWorkOnly = (group: DecisionSessionGroup) => group.entries.every(entry => entry.kind === 'work_complete');
  return orderedGroups.sort(
    (left, right) =>
      skipRank(left.entries[0].key) - skipRank(right.entries[0].key) ||
      (skipRank(left.entries[0].key) < 0 ? Number(isWorkOnly(left)) - Number(isWorkOnly(right)) : 0) ||
      right.newestTimestampMs - left.newestTimestampMs ||
      (left.sessionId < right.sessionId ? -1 : left.sessionId > right.sessionId ? 1 : 0),
  );
}

/** Live status label for Decisions session headers and card metadata. */
export function decisionSessionStatusLabel(row: SessionRow, suspended: boolean | undefined, suspendedLabel: string): string {
  if (suspended) return suspendedLabel;
  if (row.verdict?.working) return t('● working');
  if (row.verdict?.subtree_idle ?? row.verdict?.idle ?? row.is_idle) return t('Idle');
  return tc('session state', 'Live');
}

/**
 * The entries in the order the Decisions tab shows them, for Previous and
 * Next and for the tab badge count.
 */
export function flattenDecisionGroups(groups: readonly DecisionSessionGroup[]): DecisionEntry[] {
  return groups.flatMap(group => group.entries);
}

/** The lazy full-message selector for one stack entry. */
export function entrySelector(entry: NotificationStackEntry): NotificationMessageSelector {
  return typeof entry.message === 'object' && 'found' in entry.message
    ? { message_id: entry.message.found }
    : { through: entry.completed_ordinal };
}

/** The lazy selector for a card's live form, when the daemon published its identity. */
export function formSelector(row: SessionRow): NotificationMessageSelector | null {
  const card = row.notification_card;
  const form = card?.form;
  if (!card || !form || form.raised_at_ms == null) return null;
  return {
    holder: card.holder ?? row.id,
    request_id: form.request_id,
    raised_at_ms: form.raised_at_ms,
  };
}

export function relativeTime(timestamp: number | undefined | null, now: number): string {
  if (!timestamp) return '';
  const elapsed = Math.max(0, now - timestamp);
  const seconds = Math.floor(elapsed / 1000);
  if (seconds < 45) return t('just now');
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return tn(minutes, '%dm ago', '%dm ago', minutes);
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return tn(hours, '%dh ago', '%dh ago', hours);
  const days = Math.floor(hours / 24);
  if (days < 7) return tn(days, '%dd ago', '%dd ago', days);
  return new Date(timestamp).toLocaleDateString(activeLocale());
}

/**
 * The destination for Open: its conversation when the daemon serves one live
 * (`open`) or serves stored history only (`read_history` without `resume`, a
 * stopped sub-agent or reviewer); otherwise Resume a suspended session.
 */
export function openRouteFor(row: SessionRow): 'conversation' | 'resume' {
  if (row.capabilities.open) return 'conversation';
  if (row.capabilities.read_history && !row.capabilities.resume) return 'conversation';
  if (row.lifecycle === 'suspended') return 'resume';
  if (!row.capabilities.open && row.lifecycle !== 'live') return 'resume';
  return 'conversation';
}

/** The Activity card and desktop Send & Next open the same destination. */
export function priorityDestination(row: SessionRow) {
  if (openRouteFor(row) === 'resume' && row.workspace_id) {
    return { name: 'resume', workspaceId: row.workspace_id, sessionId: row.id, from: 'priority' } as const;
  }
  return { name: 'conversation', sessionId: row.id, from: 'priority' } as const;
}
