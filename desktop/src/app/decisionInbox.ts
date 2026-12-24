import type { PriorityNotifications, SessionRow, SnapshotMetadata } from '@/api/types';
import { priorityTargetSessionId, sessionTimestamp } from '@/features/notifications/notificationsLogic';
import { isLiveFailureSession } from '@/stores/selectors';
import { visiblePriorityNotificationCount, visiblePriorityNotificationItems, type PendingPriorityAction } from '@/stores/priorityNotifications';

type SendAndNextTarget =
  | { kind: 'decision'; decisionId: string; sessionId: string }
  | { kind: 'session'; row: SessionRow };

export function isPriorityProjectionMissing(auth: string, meta: Pick<SnapshotMetadata, 'priority_notifications'> | null): boolean {
  return auth === 'signed_in' && meta !== null && meta.priority_notifications === undefined;
}

export function resolveSendAndNext(
  auth: string,
  meta: Pick<SnapshotMetadata, 'priority_notifications'> | null,
  rows: Record<string, SessionRow>,
  pending: Readonly<Record<string, PendingPriorityAction>>,
  currentSessionId: string,
): { supported: boolean; targets: SendAndNextTarget[] } {
  if (isPriorityProjectionMissing(auth, meta)) return { supported: false, targets: [] };
  return { supported: true, targets: sendAndNextTargets(meta?.priority_notifications, rows, pending, currentSessionId) };
}

export function sendAndNextTargets(
  decisions: PriorityNotifications | undefined,
  rows: Record<string, SessionRow>,
  pending: Readonly<Record<string, PendingPriorityAction>>,
  currentSessionId: string,
): SendAndNextTarget[] {
  const targets: SendAndNextTarget[] = [];
  const seen = new Set<string>();
  for (const item of visiblePriorityNotificationItems(decisions, pending)) {
    const id = priorityTargetSessionId(item);
    if (id === currentSessionId) continue;
    if (item.kind === 'decision' && item.decision_id) {
      targets.push({ kind: 'decision', decisionId: item.decision_id, sessionId: id });
      seen.add(id);
    } else if (rows[id]) {
      targets.push({ kind: 'session', row: rows[id] });
      seen.add(id);
    }
  }
  const failures = Object.values(rows)
    .filter(row => row.id !== currentSessionId && !seen.has(row.id) && isLiveFailureSession(row))
    .sort((a, b) => (sessionTimestamp(b) || 0) - (sessionTimestamp(a) || 0));
  for (const row of failures) targets.push({ kind: 'session', row });
  return targets;
}

export function decisionInbox(
  decisions: PriorityNotifications | undefined,
  rows: Record<string, SessionRow>,
  pending: Readonly<Record<string, PendingPriorityAction>> = {},
) {
  const visible = visiblePriorityNotificationItems(decisions, pending);
  const waitingSessions = new Set(visible.map(item => item.session_id));
  const waiting = (decisions?.waiting_session_ids ?? [])
    .filter(id => waitingSessions.has(id))
    .map(id => rows[id])
    .filter((row): row is SessionRow => row !== undefined);
  return { waiting, count: visiblePriorityNotificationCount(decisions, pending) };
}
