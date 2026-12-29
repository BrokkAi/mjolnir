import { useEffect, useMemo, useRef, useState } from 'react';
import type { DecisionCard, PriorityItem, PriorityNotifications } from '@/api/types';
import { submitDecision } from '@/features/notifications/submitDecision';
import { followUpLabel, priorityTargetSessionId } from '@/features/notifications/notificationsLogic';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { t, tf } from '@/l10n';
import { useActivitySinceViewed } from '@/stores/activitySinceViewed';
import { visiblePriorityNotificationCount, visiblePriorityNotificationItems } from '@/stores/priorityNotifications';
import { useSessionStore, type SessionState } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { badgeImage } from './badge';
import { advanceAttention, type AttentionBaseline } from './attentionModel';
import { isSuspending } from './model';
import { bridge, type AttentionContext, type NotificationAction } from './bridge';
import { openPriority } from './sessionNavigation';
import { useDesktop } from './store';

function recommendedOptionId(card: DecisionCard): string | undefined {
  return card.options.find(option => option.recommended)?.id;
}

function foregroundRelevant(sessionId: string): boolean {
  const route = useUiStore.getState().route;
  return route.name === 'priority' || (
    route.name === 'conversation' &&
    (route.sessionId === sessionId || useDesktop.getState().splitRoute?.sessionId === sessionId)
  );
}

/**
 * The items whose alerts may stay open, less those this client is dismissing:
 * those listed, and those the daemon says still wait while their session
 * cannot show them.
 */
function openItems(
  notifications: PriorityNotifications | undefined,
  pending: SessionState['pendingPriorityActions'],
): PriorityItem[] {
  return notifications
    ? visiblePriorityNotificationItems({ ...notifications, items: [...notifications.items, ...notifications.unlisted_items ?? []] }, pending)
    : [];
}

/**
 * The items whose alerts may stay on screen: those listed, and those still
 * waiting unlisted that this desktop saw listed. An unlisted item it never saw
 * has no alert to keep.
 */
function alertedItems(
  notifications: PriorityNotifications | undefined,
  pending: SessionState['pendingPriorityActions'],
  baseline: AttentionBaseline | null,
): PriorityItem[] {
  const listed = new Set(notifications?.items.map(item => item.id));
  return openItems(notifications, pending).filter(item => listed.has(item.id) || baseline?.seen.has(item.id));
}

async function performAction(event: NotificationAction, context: AttentionContext): Promise<void> {
  const state = useSessionStore.getState();
  const { intent } = event;
  const stale = (): void => {
    bridge?.notificationActionError(event.context, t('This notification is no longer current.'));
  };
  if (event.context.epoch !== context.epoch || event.context.connectionId !== context.connectionId ||
      state.auth !== 'signed_in' || state.streamStatus !== 'live') return stale();
  const row = state.sessionsById[intent.sessionId];
  if (!row) return stale();
  if (intent.kind === 'mute' && row.notifications_ignored) return;
  const item = openItems(state.meta?.priority_notifications, state.pendingPriorityActions).find(item =>
    item.id === intent.itemId && item.session_id === intent.sessionId);
  if (!item) return stale();
  const headers = { 'x-mj-desktop-action': context.epoch };
  // The checks here use this snapshot, whichever daemon process raised the
  // alert: the item's stored ID says whether it still waits. A handoff can
  // change it before the replacement daemon is ready, so never replay it.
  const options = { headers, retryOnUpgrade: false };
  try {
    if (intent.kind === 'mute') {
      if (item.kind !== 'follow_up') return stale();
      await state.dispatchAction({ action: 'set-session-notifications-ignored', session_id: row.id, ignored: true }, options);
      return;
    }
    // The list above says the decision is still open, and a card's options never
    // change, so the card does not have to come from the same snapshot.
    const card = item.decision_id && state.decisionCards.find(card => card.decision_id === item.decision_id);
    if (!card || useUiStore.getState().decisionDrafts[card.decision_id]?.pending) return stale();
    if (intent.kind === 'dismiss-decision' && !item.actions.dismiss) return stale();
    if (intent.kind === 'accept' && recommendedOptionId(card) !== intent.optionId) return stale();
    if (intent.kind === 'reply' && !intent.text.trim()) return stale();
    const error = await submitDecision(card,
      intent.kind === 'accept' ? { kind: 'option', option_id: intent.optionId } :
        intent.kind === 'reply' ? { kind: 'note', note: intent.text } : { kind: 'dismiss' },
      action => state.dispatchAction(action, options));
    if (error) throw new Error(error);
  } catch (error) {
    bridge?.notificationActionError(event.context, tf(
      'Could not apply notification action: %s', error instanceof Error ? error.message : String(error),
    ));
  }
}

/** The renderer holds one immutable connection epoch; main rejects reports from older renderers. */
export function useSystemAttention(): void {
  const [context, setContext] = useState<AttentionContext | null>(null);
  const rows = useSessionStore(state => state.sessionsById);
  const notifications = useSessionStore(state => state.meta?.priority_notifications);
  const recorded = useSessionStore(state => state.meta?.priority_activity?.high_water_seq ?? 0);
  const pending = useSessionStore(state => state.pendingPriorityActions);
  const cards = useSessionStore(state => state.decisionCards);
  const byId = useMemo(() => new Map(cards.map(card => [card.decision_id, card])), [cards]);
  const auth = useSessionStore(state => state.auth);
  const stream = useSessionStore(state => state.streamStatus);
  const activityCount = useActivitySinceViewed();
  const { away } = useOperatorAway();
  const lastReport = useRef<string | null>(null);
  const seen = useRef<AttentionBaseline | null>(null);
  useEffect(() => {
    let active = true;
    void bridge?.getAttentionContext().then(value => {
      if (active) setContext(value);
    }).catch(error => {
      if (active) useUiStore.getState().pushToast('error', tf('Could not initialize desktop notifications: %s', String(error)));
    });
    return () => { active = false; };
  }, []);
  useEffect(() => {
    if (!bridge || !context) return;
    const connected = auth === 'signed_in' && stream === 'live';
    const badgeCount = connected ? activityCount : 0;
    const report = {
      ...context,
      connected,
      notificationCount: connected ? visiblePriorityNotificationCount(notifications, pending) : 0,
      badgeCount,
      working: connected ? Object.values(rows).filter(row => row.verdict.working && !isSuspending(row)).length : 0,
      urgent: connected ? alertedItems(notifications, pending, seen.current).flatMap(item => {
        const sessionId = item.session_id;
        const target = { itemId: item.id, sessionId, targetSessionId: priorityTargetSessionId(item) };
        if (item.kind === 'decision') {
          const card = item.decision_id && byId.get(item.decision_id);
          return card ? [{ ...target, decisionId: card.decision_id, label: card.headline }] : [];
        }
        return [{ ...target, label: (rows[sessionId]?.title || sessionId) + ' · ' + followUpLabel(item).label }];
      }) : [],
      away: connected && away,
    };
    const key = JSON.stringify(report);
    if (lastReport.current === key) return;
    lastReport.current = key;
    bridge.setSystemAttention({
      ...report,
      image: bridge.platform === 'win32' ? badgeImage(badgeCount) : null,
    });
  }, [context, rows, notifications, pending, byId, activityCount, auth, stream, away]);
  // A disconnected stream may catch up, and a restarted daemon may replace the
  // one that raised the last alerts: retain the baseline until the stream is
  // live again, so items raised in between still alert.
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seen.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !notifications) return;
    const next = advanceAttention(seen.current, notifications.items, byId, recorded);
    for (const { item, card } of next.changed) {
      const targetSessionId = priorityTargetSessionId(item);
      const shared = {
        context, itemId: item.id, sessionId: item.session_id, targetSessionId,
        title: rows[item.session_id]?.title || item.session_id, foregroundRelevant: foregroundRelevant(targetSessionId),
      };
      if (card) {
        bridge.notify({
          ...shared, category: 'decision', body: card.headline,
          decision: {
            decisionId: card.decision_id, canDismiss: item.actions.dismiss === true,
            recommendedOptionId: recommendedOptionId(card),
          },
        });
      } else {
        const { category, label } = followUpLabel(item);
        bridge.notify({ ...shared, category, body: item.form?.message || label });
      }
    }
    seen.current = next.baseline;
  }, [context, auth, stream, rows, notifications, byId, recorded]);
  // The system removes an alert when its button is pressed, so a press made
  // while the store is out of date is held here instead of asking for another
  // one. The store says when it has caught up, in the update that catches it up.
  useEffect(() => {
    if (!bridge || !context) return;
    let held: NotificationAction[] = [];
    // performAction refuses an item the daemon no longer lists or says still waits.
    const act = (event: NotificationAction): void => { void performAction(event, context); };
    const current = (state: SessionState): boolean => state.streamStatus === 'live' && state.caughtUp;
    const offStore = useSessionStore.subscribe(state => {
      if (state.auth !== 'signed_in') held = [];
      else if (current(state)) for (const event of held.splice(0)) act(event);
    });
    const offAction = bridge.onNotificationAction(event => {
      const state = useSessionStore.getState();
      if (state.auth !== 'signed_in' || current(state)) return act(event);
      held.push(event);
      if (state.streamStatus !== 'live') useUiStore.getState().pushToast('info', t('Mjolnir is not connected. Your notification action will apply when the connection returns.'));
      // The stream owes this snapshot until it arrives, so one request serves every press held.
      if (held.length === 1) state.requestFreshSnapshot();
    });
    return () => { offStore(); offAction(); };
  }, [context]);
  // Opening links also works before an attention context is available.
  useEffect(() => {
    if (!bridge) return;
    const offSession = bridge.onOpenSession(id => useDesktop.getState().open(id));
    const offPriority = bridge.onOpenPriority(openPriority);
    void bridge.takePendingTarget().then(target => {
      if (!target) return;
      if (target.kind === 'session') useDesktop.getState().open(target.sessionId);
      else openPriority(target);
    }).catch(error => {
      useUiStore.getState().pushToast('error', tf('Could not open notification: %s', String(error)));
    });
    return () => { offSession(); offPriority(); };
  }, []);
}
