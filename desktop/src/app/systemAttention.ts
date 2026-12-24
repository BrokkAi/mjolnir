import { useEffect, useMemo, useRef, useState } from 'react';
import type { DecisionCard } from '@/api/types';
import { submitDecision } from '@/features/notifications/submitDecision';
import { followUpLabel, priorityTargetSessionId } from '@/features/notifications/notificationsLogic';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { t, tf } from '@/l10n';
import { useActivitySinceViewed } from '@/stores/activitySinceViewed';
import { visiblePriorityNotificationCount, visiblePriorityNotificationItems } from '@/stores/priorityNotifications';
import { useSessionStore } from '@/stores/useSessionStore';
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

async function performAction(event: NotificationAction, context: AttentionContext): Promise<void> {
  const state = useSessionStore.getState();
  const { intent } = event;
  const stale = (): void => {
    bridge?.notificationActionError(event.context, t('This notification is no longer current.'));
  };
  if (event.context.epoch !== context.epoch || event.context.connectionId !== context.connectionId ||
      state.auth !== 'signed_in' || state.streamStatus !== 'live' || !state.cursor ||
      state.cursor.incarnation !== event.incarnation) return stale();
  const row = state.sessionsById[intent.sessionId];
  if (!row) return stale();
  if (intent.kind === 'mute' && row.notifications_ignored) return;
  const item = visiblePriorityNotificationItems(state.meta?.priority_notifications, state.pendingPriorityActions).find(item =>
    item.id === intent.itemId && item.session_id === intent.sessionId);
  if (!item) return stale();
  const headers = { 'x-mj-desktop-action': context.epoch };
  // The notification was validated against this snapshot. A handoff can
  // change it before the replacement daemon is ready, so never replay it.
  const options = { headers, retryOnUpgrade: false };
  try {
    if (intent.kind === 'mute') {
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
  const pending = useSessionStore(state => state.pendingPriorityActions);
  const cards = useSessionStore(state => state.decisionCards);
  const cursor = useSessionStore(state => state.cursor);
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
      urgent: connected ? visiblePriorityNotificationItems(notifications, pending).flatMap(item => {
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
  // A disconnected stream may catch up: retain its baseline until it is live
  // again, but never compare snapshots from different daemon incarnations.
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seen.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !notifications || !cursor) return;
    const next = advanceAttention(seen.current, cursor.incarnation, notifications.items, byId);
    for (const { item, card } of next.changed) {
      const targetSessionId = priorityTargetSessionId(item);
      const shared = {
        context, incarnation: cursor.incarnation, itemId: item.id, sessionId: item.session_id, targetSessionId,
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
  }, [context, auth, stream, cursor, rows, notifications, byId]);
  useEffect(() => {
    if (!bridge || !context) return;
    return bridge.onNotificationAction(event => { void performAction(event, context); });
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
