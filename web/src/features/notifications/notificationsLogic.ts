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
import { activeLocale } from '../../l10n';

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

/** `notifications_ignored` is a detail-only field; summary rows may omit it. */
export function notificationsIgnored(row: SessionRow): boolean {
  return (row as { notifications_ignored?: boolean }).notifications_ignored === true;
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
      return 'Needs input';
    case 'important':
      return 'Important';
    case 'failed':
      return 'Failed';
    case 'unreachable':
      return 'Unreachable';
    default:
      return 'Attention';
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
export function inboxItems(
  rows: Iterable<SessionRow>,
  accepted: Record<string, AcceptedDismissal> = {},
): InboxItem[] {
  const items: InboxItem[] = [];
  for (const row of rows) {
    if (notificationsIgnored(row)) continue;
    const card = row.notification_card;
    const attention = row.attention;
    const include =
      Boolean(card) ||
      attention === 'needs_input' ||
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
    return card.status === 'open' && row !== undefined && (card.kind === 'review_checkin' || !notificationsIgnored(row));
  });
}

export type PriorityEntry =
  | { kind: 'decision'; id: string; timestampMs: number; card: DecisionCard }
  | { kind: 'notification'; id: string; timestampMs: number; item: InboxItem };

/**
 * The unified Priority feed, newest first. Ties put Decision Cards before
 * notifications, then order by id, matching the Go TUI.
 * Nothing is dropped: a session's prose question is not the same question as
 * its Decision Card, and the Decisions tab is how to focus.
 * `cards` must already be visible (see `visibleDecisionCards`).
 */
export function priorityEntries(
  items: readonly InboxItem[],
  cards: readonly DecisionCard[],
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
  return entries.sort(
    (left, right) =>
      right.timestampMs - left.timestampMs ||
      (left.kind === right.kind ? 0 : left.kind === 'decision' ? -1 : 1) ||
      (left.id < right.id ? -1 : left.id > right.id ? 1 : 0),
  );
}

export interface DecisionSessionGroup {
  sessionId: string;
  row: SessionRow;
  /** Newest first. */
  cards: DecisionCard[];
  newestTimestampMs: number;
}

/**
 * Visible Decision Cards grouped by session: groups newest first (by their
 * newest card, then session id), cards within a group newest first (then id).
 * A card whose session has no row is skipped.
 */
export function decisionSessionGroups(
  cards: readonly DecisionCard[],
  rowById: ReadonlyMap<string, SessionRow>,
): DecisionSessionGroup[] {
  const bySession = new Map<string, DecisionSessionGroup>();
  for (const card of cards) {
    const row = rowById.get(card.session_id);
    if (!row) continue;
    const group = bySession.get(card.session_id);
    if (group) group.cards.push(card);
    else bySession.set(card.session_id, { sessionId: card.session_id, row, cards: [card], newestTimestampMs: 0 });
  }
  const groups = Array.from(bySession.values());
  for (const group of groups) {
    group.cards.sort(
      (left, right) =>
        right.created_at_ms - left.created_at_ms ||
        (left.decision_id < right.decision_id ? -1 : left.decision_id > right.decision_id ? 1 : 0),
    );
    group.newestTimestampMs = group.cards[0].created_at_ms;
  }
  return groups.sort(
    (left, right) =>
      right.newestTimestampMs - left.newestTimestampMs ||
      (left.sessionId < right.sessionId ? -1 : left.sessionId > right.sessionId ? 1 : 0),
  );
}

/** The cards in the order the Decisions tab shows them, for Previous and Next. */
export function flattenDecisionGroups(groups: readonly DecisionSessionGroup[]): DecisionCard[] {
  return groups.flatMap(group => group.cards);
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
  if (seconds < 45) return 'just now';
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.floor(hours / 24);
  if (days < 7) return `${days}d ago`;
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
