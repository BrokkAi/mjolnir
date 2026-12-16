// Priority asks one question: which sessions need this person, in what order?
// The daemon publishes the facts; this module only orders and addresses them.

import type {
  DecisionCard,
  NotificationDismissal,
  NotificationMessageSelector,
  NotificationStackEntry,
  SessionAttention,
  SessionRow,
  ViewerLaunchFailure,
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

/** Sessions needing attention, excluding ignored and dismissed notifications. */
export function inboxItems(rows: Iterable<SessionRow>, accepted: Record<string, AcceptedDismissal> = {}): InboxItem[] {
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
  return items;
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

export function workCompleteEntryId(sessionId: string, episodeId: string): string {
  return `work_complete:${sessionId}:${episodeId}`;
}

/** A single event in the dashboard's Activity queue. */
export type ActivityEntry =
  | { kind: 'decision'; id: string; timestampMs: number; sessionId: string; card: DecisionCard }
  | {
      kind: 'notification'; id: string; timestampMs: number; sessionId: string;
      item: InboxItem; part: 'entry' | 'form' | 'fallback'; completion?: NotificationStackEntry;
    }
  | { kind: 'work_complete'; id: string; key: string; timestampMs: number; sessionId: string; row: SessionRow }
  | { kind: 'launch'; id: string; timestampMs: number; sessionId: string | null; failure: ViewerLaunchFailure };

function compareActivity(a: ActivityEntry, b: ActivityEntry): number {
  return a.timestampMs - b.timestampMs ||
    (a.kind === 'decision' ? 1 : 0) - (b.kind === 'decision' ? 1 : 0) ||
    (a.kind === 'decision' && b.kind === 'decision'
      ? b.id.localeCompare(a.id)
      : (b.sessionId ?? '').localeCompare(a.sessionId ?? '')) ||
    (a.kind === 'notification' && b.kind === 'notification' && a.completion && b.completion
      ? a.completion.completed_ordinal - b.completion.completed_ordinal
      : a.id.localeCompare(b.id));
}

export interface ActivityFallbackEpisode {
  id: string;
  attention: SessionAttention | undefined;
  generation: number | undefined;
}

export function fallbackActivityId(row: SessionRow, occurrence: number): string {
  if (!isFailedSession(row)) return occurrence ? `notification:${row.id}:observed:${occurrence}` : `notification:${row.id}`;
  const dismissal = row.notification_dismissal;
  const failure = dismissal && 'failure' in dismissal ? dismissal.failure : null;
  return failure
    ? `failure:${row.id}:${failure.generation}:${row.attention}:observed:${occurrence}`
    : `failure:${row.id}:observed:${occurrence}`;
}

export function hasFallbackActivity(row: SessionRow, hasVisibleDecision = false): boolean {
  const card = row.notification_card;
  return isFailedSession(row) || (card
    ? !card.entries.length && !card.form
    : (row.attention === 'needs_input' && !hasVisibleDecision) || row.attention === 'important');
}

export function activityDecisionId(decisionId: string): string {
  return `decision:${decisionId}`;
}

export function projectActivity(
  rows: Iterable<SessionRow>,
  cards: readonly DecisionCard[],
  failures: readonly ViewerLaunchFailure[],
  fallbackEpisodes: ReadonlyMap<string, ActivityFallbackEpisode> = new Map(),
): ActivityEntry[] {
  const allRows = Array.from(rows);
  const items = inboxItems(allRows);
  const rowById = new Map(allRows.map(row => [row.id, row]));
  const visible = visibleDecisionCards(cards, rowById).filter(card =>
    card.kind === 'review_checkin' || !notificationsIgnored(rowById.get(card.session_id)!),
  );
  const decisionSessions = new Set(visible.map(card => card.session_id));
  const result: ActivityEntry[] = visible.map(card => ({
    kind: 'decision', id: activityDecisionId(card.decision_id),
    timestampMs: card.created_at_ms, sessionId: card.session_id, card,
  }));
  for (const item of items) {
    const { row } = item;
    const card = row.notification_card;
    const failed = isFailedSession(row);
    for (const completion of card?.entries ?? []) {
      const eventTime = completion.completed_at_ms != null && completion.completed_at_ms > 0
        ? completion.completed_at_ms : 0;
      result.push({
        kind: 'notification', id: `completion:${row.id}:${completion.completed_ordinal}`,
        timestampMs: eventTime || item.timestamp, sessionId: row.id, item: { ...item, timestamp: eventTime }, part: 'entry', completion,
      });
    }
    if (card?.form) {
      const eventTime = card.form.raised_at_ms != null && card.form.raised_at_ms > 0 ? card.form.raised_at_ms : 0;
      result.push({
        kind: 'notification',
        id: `form:${row.id}:${card.holder ?? row.id}:${card.form.request_id}:${card.form.raised_at_ms ?? 0}`,
        timestampMs: elicitationTimestamp(row), sessionId: row.id, item: { ...item, timestamp: eventTime }, part: 'form',
      });
    }
    if (hasFallbackActivity(row, decisionSessions.has(row.id))) {
      const id = fallbackEpisodes.get(row.id)?.id ?? fallbackActivityId(row, 0);
      const timestamp = failed ? sessionTimestamp(row) : item.timestamp;
      result.push({
        kind: 'notification', id, timestampMs: timestamp, sessionId: row.id,
        item: failed
          ? { ...item, timestamp: 0, badge: row.attention === 'unreachable' ? 'unreachable' : 'failed' }
          : item,
        part: 'fallback',
      });
    }
  }
  for (const row of allRows) {
    const work = row.verdict?.work_complete;
    if (work && visibleWorkComplete(row, decisionSessions.has(row.id), {})) {
      const key = workCompleteEntryId(row.id, work.episode_id);
      result.push({ kind: 'work_complete', id: key, key, timestampMs: work.idle_since_ms, sessionId: row.id, row });
    }
  }
  for (const failure of failures) {
    const row = failure.session_id ? rowById.get(failure.session_id) : undefined;
    if (row && notificationsIgnored(row)) continue;
    result.push({
      kind: 'launch', id: `launch-failure:${failure.id}`,
      timestampMs: failure.created_at_ms ?? 0, sessionId: failure.session_id ?? null, failure,
    });
  }
  return result;
}

/** A failure alongside a card is a distinct event, not part of its dismissal. */
export function isSeparateCardFailure(entry: ActivityEntry): boolean {
  return entry.kind === 'notification' && entry.part === 'fallback' &&
    Boolean(entry.item.row.notification_card) && isFailedSession(entry.item.row);
}

/** Whether an accepted dismissal covers this event. */
export function isAcceptedActivity(entry: ActivityEntry, accepted: Record<string, AcceptedDismissal>, acceptedWork: Record<string, string> = {}): boolean {
  if (entry.kind === 'work_complete') return acceptedWork[entry.sessionId] === entry.row.verdict?.work_complete?.episode_id;
  if (entry.kind !== 'notification' || isSeparateCardFailure(entry)) return false;
  return acceptedMatches(entry.item.row, accepted);
}

export function filterAcceptedActivity(entries: readonly ActivityEntry[], accepted: Record<string, AcceptedDismissal>, acceptedWork: Record<string, string> = {}): ActivityEntry[] {
  return entries.filter(entry => !isAcceptedActivity(entry, accepted, acceptedWork));
}

/** All currently actionable Priority events, newest first for Send & Next. */
export function actionablePriorityEntries(
  rows: Iterable<SessionRow>,
  cards: readonly DecisionCard[],
  accepted: Record<string, AcceptedDismissal>,
  acceptedWork: Record<string, string> = {},
): ActivityEntry[] {
  return filterAcceptedActivity(projectActivity(rows, cards, []), accepted, acceptedWork)
    .sort((a, b) => compareActivity(b, a));
}

export interface ActivityQueue {
  entries: ActivityEntry[];
  discarded: Set<string>;
}

/** Refresh retained payloads in place and append newly observed events. */
export function retainActivity(
  published: readonly ActivityEntry[],
  previous?: ActivityQueue,
  hiddenIds: ReadonlySet<string> = new Set(),
  suppress: ReadonlySet<string> = new Set(),
): ActivityQueue {
  const byId = new Map(published.map(entry => [entry.id, entry]));
  const entries: ActivityEntry[] = [];
  const discarded = new Set<string>();
  for (const id of suppress) {
    if (byId.delete(id) || hiddenIds.has(id)) discarded.add(id);
  }
  if (previous) {
    for (const old of previous.entries) {
      const fresh = byId.get(old.id);
      if (fresh) entries.push(fresh);
      byId.delete(old.id);
    }
    for (const id of previous.discarded) {
      if (byId.delete(id) || hiddenIds.has(id)) discarded.add(id);
    }
  }
  const arrivals = Array.from(byId.values());
  arrivals.sort((a, b) =>
    (previous ? Number(isUndatedFailureActivity(a)) - Number(isUndatedFailureActivity(b)) : 0) || compareActivity(a, b),
  );
  entries.push(...arrivals);
  const overflow = Math.max(0, entries.length - 1000);
  for (let i = 0; i < overflow; i++) discarded.add(entries[i].id);
  return { entries: entries.slice(overflow), discarded };
}

function isUndatedFailureActivity(entry: ActivityEntry): boolean {
  return (entry.kind === 'launch' && entry.timestampMs <= 0) ||
    (entry.kind === 'notification' && entry.part === 'fallback' && isFailedSession(entry.item.row));
}

export function activityEntries(
  rows: Iterable<SessionRow>,
  cards: readonly DecisionCard[],
  failures: readonly ViewerLaunchFailure[],
): ActivityEntry[] {
  return retainActivity(projectActivity(rows, cards, failures)).entries;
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
