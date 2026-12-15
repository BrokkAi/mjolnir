import { submitDecision } from '@/features/notifications/submitDecision';
import { useEffect, useRef, useState } from 'react';
import { useAttentionCount } from '@/components/shell/useSessionSelectors';
import { dismissalTarget } from '@/features/notifications/notificationsLogic';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { t, tf } from '@/l10n';
import { attentionSessions, countsDecisionCard } from '@/stores/selectors';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { badgeImage } from './badge';
import { advanceAttention, muteDisposition, sessionDismissalIsCurrent, type AttentionBaseline } from './attentionModel';
import { bridge, type AttentionContext, type NotificationAction } from './bridge';
import { openPriority, useDesktop } from './store';

function foregroundRelevant(sessionId: string): boolean {
  const route = useUiStore.getState().route;
  return route.name === 'priority' || (
    route.name === 'conversation' &&
    (route.sessionId === sessionId || useDesktop.getState().splitId === sessionId)
  );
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
  const headers = { 'x-mj-desktop-action': context.epoch };
  // The notification was validated against this snapshot. A handoff can
  // change it before the replacement daemon is ready, so never replay it.
  const options = { headers, retryOnUpgrade: false };
  try {
    if (intent.kind === 'mute') {
      const disposition = muteDisposition(row.notifications_ignored === true, attentionSessions([row]).length > 0);
      if (disposition === 'done') return;
      if (disposition === 'stale') return stale();
      await state.dispatchAction({ action: 'set-session-notifications-ignored', session_id: row.id, ignored: true }, options);
      return;
    }
    if (intent.kind === 'dismiss-session') {
      const target = dismissalTarget(row);
      if (!sessionDismissalIsCurrent(
        attentionSessions([row]).length > 0,
        target ? { target, card: Boolean(row.notification_card) } : null,
        intent.dismissal,
      ) || !target) return stale();
      await state.dispatchAction({ action: 'dismiss-notification', session_id: row.id, target }, options);
      return;
    }
    const cursor = state.decisionCardsCursor;
    if (!cursor || cursor.incarnation !== state.cursor.incarnation ||
        cursor.sequence !== state.cursor.sequence) return stale();
    const card = state.decisionCards.find(item =>
      item.decision_id === intent.decisionId && item.session_id === row.id);
    const ui = useUiStore.getState();
    if (!card || !countsDecisionCard(card, row) || card.suspended ||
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
  const cards = useSessionStore(state => state.decisionCards);
  const cursor = useSessionStore(state => state.cursor);
  const cardsCursor = useSessionStore(state => state.decisionCardsCursor);
  const auth = useSessionStore(state => state.auth);
  const stream = useSessionStore(state => state.streamStatus);
  const count = useAttentionCount();
  const { away } = useOperatorAway();
  const lastReport = useRef<string | null>(null);
  const seenSessions = useRef<AttentionBaseline | null>(null);
  const seenDecisions = useRef<AttentionBaseline | null>(null);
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
    const waiting = attentionSessions(Object.values(rows));
    const decisions = cards.filter(card => countsDecisionCard(card, rows[card.session_id]));
    const connected = auth === 'signed_in' && stream === 'live';
    const activeCount = connected ? count : 0;
    const report = {
      ...context,
      connected,
      count: activeCount,
      working: connected ? Object.values(rows).filter(row => row.verdict.working).length : 0,
      urgent: connected ? [
        ...decisions.map(card => ({ sessionId: card.session_id, decisionId: card.decision_id, label: card.headline })),
        ...waiting.map(row => ({ sessionId: row.id, label: row.title || row.id })),
      ] : [],
      away: connected && away,
    };
    const key = JSON.stringify(report);
    if (lastReport.current === key) return;
    lastReport.current = key;
    bridge.setSystemAttention({
      ...report,
      image: bridge.platform === 'win32' ? badgeImage(activeCount) : null,
    });
  }, [context, rows, cards, count, auth, stream, away]);
  // A disconnected stream may catch up: retain its baseline until it is live
  // again, but never compare snapshots from different daemon incarnations.
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seenSessions.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !cursor) return;
    const waiting = attentionSessions(Object.values(rows));
    const identity = (row: (typeof waiting)[number]) =>
      JSON.stringify([dismissalTarget(row), row.notification_card?.entries.at(-1)?.completed_ordinal]);
    const next = advanceAttention(
      seenSessions.current, cursor.incarnation, new Map(waiting.map(row => [row.id, identity(row)])),
    );
    const changed = new Set(next.changed);
    for (const row of waiting) {
      const dismissal = dismissalTarget(row);
      if (!changed.has(row.id)) continue;
      bridge.notify({
        context, incarnation: cursor.incarnation, sessionId: row.id,
        target: { kind: 'session', sessionId: row.id },
        category: row.notification_card && !row.notification_card.form &&
          row.attention !== 'failed' && row.attention !== 'unreachable' ? 'completed' : 'ready',
        title: row.title || 'Mjolnir',
        body: row.question_message || row.notification_card?.form?.message ||
          (row.attention === 'failed' ? t('The session failed.') : t('The session needs you.')),
        foregroundRelevant: foregroundRelevant(row.id),
        canMute: true,
        ...(dismissal ? { dismissal: { target: dismissal, card: Boolean(row.notification_card) } } : {}),
      });
    }
    seenSessions.current = next.baseline;
  }, [context, auth, stream, cursor, rows]);
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seenDecisions.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !cursor || !cardsCursor ||
        cursor.incarnation !== cardsCursor.incarnation || cursor.sequence !== cardsCursor.sequence) return;
    const decisions = cards.filter(card => countsDecisionCard(card, rows[card.session_id]));
    const next = advanceAttention(
      seenDecisions.current, cursor.incarnation, new Map(decisions.map(card => [card.decision_id, 'open'])),
    );
    const changed = new Set(next.changed);
    for (const card of decisions) {
      if (!changed.has(card.decision_id)) continue;
      const recommended = card.options.find(option => option.recommended);
      bridge.notify({
        context, incarnation: cursor.incarnation, sessionId: card.session_id,
        target: { kind: 'priority', tab: 'decisions', decisionId: card.decision_id },
        category: 'decision', title: rows[card.session_id]?.title || 'Mjolnir', body: card.headline,
        foregroundRelevant: foregroundRelevant(card.session_id),
        canMute: false,
        decision: {
          decisionId: card.decision_id,
          ...(!card.suspended && recommended ? { recommendedOptionId: recommended.id } : {}),
          canReply: !card.suspended,
          canDismiss: !card.suspended && card.kind !== 'review_checkin',
        },
      });
    }
    seenDecisions.current = next.baseline;
  }, [context, auth, stream, cursor, cardsCursor, rows, cards]);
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
