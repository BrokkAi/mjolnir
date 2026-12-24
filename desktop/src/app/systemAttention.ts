import { submitDecision } from '@/features/notifications/submitDecision';
import { useEffect, useRef, useState } from 'react';
import type { PriorityItem, SessionRow } from '@/api/types';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { t, tf } from '@/l10n';
import { useActivitySinceViewed } from '@/stores/activitySinceViewed';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { badgeImage } from './badge';
import { advanceAttention, decisionOfferControls, muteDisposition, waitingNotifications, type AttentionBaseline } from './attentionModel';
import { isSuspending } from './model';
import { bridge, type AttentionContext, type DesktopNotification, type NotificationAction } from './bridge';
import { openPriority } from './sessionNavigation';
import { useDesktop } from './store';

function foregroundRelevant(sessionId: string): boolean {
  const route = useUiStore.getState().route;
  return route.name === 'priority' || (
    route.name === 'conversation' &&
    (route.sessionId === sessionId || useDesktop.getState().splitRoute?.sessionId === sessionId)
  );
}

/** Names the event as Priority's card does. */
function sessionAlert(item: PriorityItem, row: SessionRow | undefined): Pick<DesktopNotification, 'category' | 'body'> {
  if (item.form) return { category: 'ready', body: item.form.message || row?.question_message || t('The session needs you.') };
  if (item.reasons?.includes('answer')) return { category: 'answer', body: t('New answer') };
  return { category: 'completed', body: t('Work complete') };
}

export async function performAction(event: NotificationAction, context: AttentionContext): Promise<void> {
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
  const waiting = state.meta?.priority_notifications?.items.filter(item => item.session_id === row.id) ?? [];
  const headers = { 'x-mj-desktop-action': context.epoch };
  // The notification was validated against this snapshot. A handoff can
  // change it before the replacement daemon is ready, so never replay it.
  const options = { headers, retryOnUpgrade: false };
  try {
    if (intent.kind === 'mute') {
      const disposition = muteDisposition(row.notifications_ignored === true, waiting.length > 0);
      if (disposition === 'done') return;
      if (disposition === 'stale') return stale();
      await state.dispatchAction({ action: 'set-session-notifications-ignored', session_id: row.id, ignored: true }, options);
      return;
    }
    const cursor = state.decisionCardsCursor;
    if (!cursor || cursor.incarnation !== state.cursor.incarnation ||
        cursor.sequence !== state.cursor.sequence) return stale();
    const card = state.decisionCards.find(item =>
      item.decision_id === intent.decisionId && item.session_id === row.id);
    const ui = useUiStore.getState();
    if (!card || !waiting.some(item => item.decision_id === card.decision_id) ||
        ui.decisionDrafts[card.decision_id]?.pending) return stale();
    if (intent.kind === 'dismiss-decision' && card.kind === 'review_checkin') return stale();
    if (intent.kind === 'accept' && card.options.find(option => option.recommended)?.id !== intent.optionId) return stale();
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
  const items = useSessionStore(state => state.meta?.priority_notifications?.items);
  const cards = useSessionStore(state => state.decisionCards);
  const cursor = useSessionStore(state => state.cursor);
  const cardsCursor = useSessionStore(state => state.decisionCardsCursor);
  const auth = useSessionStore(state => state.auth);
  const stream = useSessionStore(state => state.streamStatus);
  const count = useActivitySinceViewed();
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
    const activeCount = connected ? count : 0;
    const report = {
      ...context,
      connected,
      count: activeCount,
      working: connected ? Object.values(rows).filter(row => row.verdict.working && !isSuspending(row)).length : 0,
      // One entry per decision, and one per session for everything else.
      urgent: connected ? [...new Map(waitingNotifications(items ?? [], cards).map(({ sessionId, card }) => [
        card?.decision_id ?? sessionId,
        card ? { sessionId, decisionId: card.decision_id, label: card.headline }
          : { sessionId, label: rows[sessionId]?.title || sessionId },
      ])).values()] : [],
      away: connected && away,
    };
    const key = JSON.stringify(report);
    if (lastReport.current === key) return;
    lastReport.current = key;
    bridge.setSystemAttention({
      ...report,
      image: bridge.platform === 'win32' ? badgeImage(activeCount) : null,
    });
  }, [context, rows, items, cards, count, auth, stream, away]);
  // A disconnected stream may catch up: retain its baseline until it is live
  // again, but never compare snapshots from different daemon incarnations.
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seen.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !items || !cursor || !cardsCursor ||
        cursor.incarnation !== cardsCursor.incarnation || cursor.sequence !== cardsCursor.sequence) return;
    const waiting = waitingNotifications(items, cards);
    const next = advanceAttention(
      seen.current, cursor.incarnation, new Map(waiting.map(({ item, identity }) => [item.id, identity])),
    );
    const changed = new Set(next.changed);
    // A session has one alert besides its decisions; the daemon lists its most urgent item first.
    const alerted = new Set<string>();
    for (const { item, sessionId, card } of waiting) {
      if (!changed.has(item.id)) continue;
      const row = rows[sessionId];
      const shared = {
        context, incarnation: cursor.incarnation, sessionId,
        title: row?.title || 'Mjolnir', foregroundRelevant: foregroundRelevant(sessionId),
      };
      if (card) {
        bridge.notify({
          ...shared,
          target: { kind: 'priority', tab: 'notifications', decisionId: card.decision_id },
          category: 'decision', body: card.headline,
          decision: { decisionId: card.decision_id, ...decisionOfferControls(card) },
        });
      } else if (!alerted.has(sessionId)) {
        alerted.add(sessionId);
        bridge.notify({
          ...shared,
          target: { kind: 'session', sessionId },
          ...sessionAlert(item, row),
          muteSessionId: item.session_id,
        });
      }
    }
    seen.current = next.baseline;
  }, [context, auth, stream, cursor, cardsCursor, rows, items, cards]);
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
