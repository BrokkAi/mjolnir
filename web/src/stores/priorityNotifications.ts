import type { PriorityActionKind, PriorityNotifications, PriorityItem } from '../api/types';

export type PendingPriorityAction = {
  incarnation: string;
  status: 'in_flight';
} | {
  incarnation: string;
  status: 'settled';
  notifications_revision: number;
  activity_revision: number;
};

export const priorityActionKey = (item: Pick<PriorityItem, 'id' | 'episode_id'>, action: PriorityActionKind): string =>
  action === 'acknowledge_work' ? `${item.id}|${action}|${item.episode_id ?? ''}` : `${item.id}|${action}`;

export function visiblePriorityNotificationItems(
  decisions: PriorityNotifications | undefined,
  pending: Readonly<Record<string, PendingPriorityAction>>,
): PriorityItem[] {
  return (decisions?.items ?? []).filter(item => !pending[priorityActionKey(item, 'dismiss')]);
}

/** The daemon's count of waiting notifications, less those this client is dismissing. */
export function visiblePriorityNotificationCount(
  decisions: PriorityNotifications | undefined,
  pending: Readonly<Record<string, PendingPriorityAction>>,
): number {
  if (!decisions) return 0;
  const hidden = decisions.items.length - visiblePriorityNotificationItems(decisions, pending).length;
  return Math.max(0, decisions.count - hidden);
}
