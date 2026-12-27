// Small display and navigation helpers for the daemon-owned Priority items.

import type {
  FailureIdentity,
  NotificationMessageSelector,
  PriorityItem,
  PriorityMessageRef,
  SessionRow,
} from '../../api/types';
import { activeLocale, t, tc, tn } from '../../l10n';
import { blockedByContainerUpgrade, containerUpgradeHoldText, containerUpgradeInProgress } from '../lifecycle/ContainerUpgradeHold';

// A question can appear under a different session from the one that holds it.
export function priorityTargetSessionId(item: PriorityItem): string {
  return item.target_session_id || item.form?.holder || item.session_id;
}

export function followUpLabel(item: PriorityItem) {
  if (item.form || item.kind === 'native') return { category: 'ready', label: t('Needs input') } as const;
  if (item.reasons?.includes('answer')) return { category: 'answer', label: t('Answer') } as const;
  return { category: 'completed', label: item.kind === 'update' ? t('Update') : t('Work complete') } as const;
}

export type InboxBadge = 'needs_input' | 'important' | 'failed' | 'unreachable' | 'attention';

export function failureDismissalTarget(row: SessionRow): { failure: FailureIdentity } | null {
  const target = row.notification_dismissal;
  return target && 'failure' in target ? { failure: target.failure } : null;
}

/** Whether this session's notifications are muted on the server. */
export function notificationsIgnored(row: SessionRow): boolean {
  return row.notifications_ignored === true;
}

export function elicitationTimestamp(row: SessionRow): number {
  const card = row.notification_card;
  if (card?.form?.raised_at_ms && card.form.raised_at_ms > 0) return card.form.raised_at_ms;
  if (card?.since_ms && card.since_ms > 0) return card.since_ms;
  return sessionTimestamp(row);
}

export function sessionTimestamp(row: SessionRow): number {
  return row.last_activity_at_ms ?? row.last_message_at_ms ?? Date.parse(row.updated_at) ?? 0;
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

/** Live status label for Decisions session headers and card metadata. */
export function decisionSessionStatusLabel(row: SessionRow, suspended: boolean | undefined, suspendedLabel: string): string {
  if (containerUpgradeInProgress(row)) return containerUpgradeHoldText(row)!;
  if (blockedByContainerUpgrade(row)) return t('Failed');
  return suspended ? suspendedLabel : liveSessionStatusLabel(row);
}

/** Status label for a session whose Decisions are open (suspended sessions hold none). */
export function liveSessionStatusLabel(row: SessionRow): string {
  if (row.verdict?.working) return t('● working');
  if (row.verdict?.subtree_idle ?? row.verdict?.idle ?? row.is_idle) return t('Idle');
  return tc('session state', 'Live');
}

/** A lazy message reference uses exactly one server selector. */
export function priorityMessageSelector(message: PriorityMessageRef): NotificationMessageSelector {
  if (message.message_id) return { message_id: message.message_id };
  return { through: message.through_ordinal ?? 0 };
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
 * Open live history or the resume screen for a stopped session. A session held
 * or committed by a container upgrade opens its read-only history when it has
 * one (the header menu offers Retry container upgrade and Destroy), and the
 * resume screen otherwise, which says why it cannot resume and offers the same
 * controls.
 */
export function openRouteFor(row: SessionRow): 'conversation' | 'resume' {
  if (row.capabilities.open) return 'conversation';
  if (row.capabilities.read_history && !row.capabilities.resume) return 'conversation';
  if (row.lifecycle === 'suspended') return 'resume';
  if (!row.capabilities.open && row.lifecycle !== 'live') return 'resume';
  return 'conversation';
}

/** The label of the button that opens the resume screen for `row`. */
export function resumeRouteLabel(row: SessionRow): string {
  if (containerUpgradeInProgress(row)) return t('Details');
  return blockedByContainerUpgrade(row) ? t('Recovery options') : t('Resume');
}

export function priorityDestination(row: SessionRow) {
  if (openRouteFor(row) === 'resume' && row.workspace_id) {
    return { name: 'resume', workspaceId: row.workspace_id, sessionId: row.id, from: 'priority' } as const;
  }
  return { name: 'conversation', sessionId: row.id, from: 'priority' } as const;
}
