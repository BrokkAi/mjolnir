import { submitDecision } from '@/features/notifications/submitDecision';
import { useEffect, useRef, useState } from 'react';
import { failureDismissalTarget } from '@/features/notifications/notificationsLogic';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { t, tf } from '@/l10n';
import { useActivitySinceViewed } from '@/stores/activitySinceViewed';
import { attentionSessions, isLiveFailureSession } from '@/stores/selectors';
import { useSessionStore } from '@/stores/useSessionStore';
import { parseReviewerQuestionId, useUiStore } from '@/stores/useUiStore';
import type { SessionRow } from '@/api/types';
import { badgeImage } from './badge';
import { awaitingFirstReport, changedAttention, decisionAttentionIdentity, decisionOfferControls, muteDisposition, failureIsCurrent, withHeldAttention, type AttentionBaseline } from './attentionModel';
import { countsDecisionCard, isSuspending } from './model';
import { bridge, type AttentionContext, type NotificationAction } from './bridge';
import { openPriority } from './sessionNavigation';
import { useDesktop } from './store';

function foregroundRelevant(sessionId: string): boolean {
  const route = useUiStore.getState().route;
  return route.name === 'priority' || (
    route.name === 'conversation' &&
    (route.sessionId === sessionId || useDesktop.getState().splitRoute?.sessionId === sessionId)
  );
}

/** The sessions whose alerts are open, given those before, and what each alert shows. */
function openAttention(previous: AttentionBaseline | null, rows: Record<string, SessionRow>): AttentionBaseline {
  const current = new Map(attentionSessions(Object.values(rows)).map((row): [string, string] => {
    const card = row.notification_card;
    const form = card?.form;
    return [row.id, JSON.stringify([
      // A live failure, such as a lost worker, has no recorded identity.
      failureDismissalTarget(row) ?? (card ? null : row.attention),
      card?.dismissal, card?.entries.at(-1)?.completed_ordinal,
      // A reviewer's question is named through its parent while its own worker is away.
      form && [card.holder ?? row.id, parseReviewerQuestionId(form.request_id)?.inner ?? form.request_id, form.raised_at_ms],
    ])];
  }));
  return withHeldAttention(previous, current, rows);
}

/** `previous` is the list the hook below last compared. */
export async function performAction(event: NotificationAction, context: AttentionContext, previous: AttentionBaseline | null): Promise<void> {
  const state = useSessionStore.getState();
  const { intent } = event;
  const stale = (): void => {
    bridge?.notificationActionError(event.context, t('This notification is no longer current.'));
  };
  if (event.context.epoch !== context.epoch || event.context.connectionId !== context.connectionId ||
      state.auth !== 'signed_in' || state.streamStatus !== 'live' || !state.cursor) return stale();
  const row = state.sessionsById[intent.sessionId];
  if (!row) return stale();
  const headers = { 'x-mj-desktop-action': context.epoch };
  // The checks below use this snapshot, whichever daemon process raised the
  // alert: the item's stored identity says whether it still waits. A handoff can
  // change it before the replacement daemon is ready, so never replay it.
  const options = { headers, retryOnUpgrade: false };
  try {
    if (intent.kind === 'mute') {
      const disposition = muteDisposition(row.notifications_ignored === true, openAttention(previous, state.sessionsById).has(row.id));
      if (disposition === 'done') return;
      if (disposition === 'stale') return stale();
      await state.dispatchAction({ action: 'set-session-notifications-ignored', session_id: row.id, ignored: true }, options);
      return;
    }
    if (intent.kind === 'dismiss-failure') {
      const target = failureDismissalTarget(row);
      if (!target || !attentionSessions([row]).length || !failureIsCurrent(target.failure, intent.failure)) return stale();
      await state.dispatchAction({ action: 'dismiss-notification', session_id: row.id, target }, options);
      return;
    }
    const cursor = state.decisionCardsCursor;
    if (!cursor || cursor.incarnation !== state.cursor.incarnation ||
        cursor.sequence !== state.cursor.sequence) return stale();
    const card = state.decisionCards.find(item =>
      item.decision_id === intent.decisionId && item.session_id === row.id);
    const ui = useUiStore.getState();
    if (!card || !countsDecisionCard(card, row) ||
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
  const count = useActivitySinceViewed();
  const { away } = useOperatorAway();
  const lastReport = useRef<string | null>(null);
  const seenSessions = useRef<AttentionBaseline | null>(null);
  const awaiting = useRef<ReadonlySet<string> | null>(null);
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
    // Main closes the alert of a session that is not listed here.
    const listed = openAttention(seenSessions.current, rows);
    const decisions = cards.filter(card => countsDecisionCard(card, rows[card.session_id]));
    const connected = auth === 'signed_in' && stream === 'live';
    const activeCount = connected ? count : 0;
    const report = {
      ...context,
      connected,
      count: activeCount,
      working: connected ? Object.values(rows).filter(row => row.verdict.working && !isSuspending(row)).length : 0,
      urgent: connected ? [
        ...decisions.map(card => ({ sessionId: card.session_id, decisionId: card.decision_id, label: card.headline })),
        ...[...listed.keys()].map(id => rows[id]).map(row => ({ sessionId: row.id, label: row.title || row.id })),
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
  // A disconnected stream may catch up, and a restarted daemon may replace the
  // one that raised the last alerts: retain the baseline until the stream is
  // live again, so items raised in between still alert.
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seenSessions.current = awaiting.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !cursor) return;
    const next = openAttention(seenSessions.current, rows);
    const changed = new Set(changedAttention(seenSessions.current, next));
    for (const row of attentionSessions(Object.values(rows))) {
      const dismissal = failureDismissalTarget(row);
      if (!changed.has(row.id)) continue;
      // A first report lists what was already waiting when the app opened. A failure may be new.
      if (awaiting.current?.has(row.id) && !isLiveFailureSession(row)) continue;
      bridge.notify({
        context, sessionId: row.id,
        target: { kind: 'session', sessionId: row.id },
        category: row.notification_card && !row.notification_card.form &&
          row.attention !== 'failed' && row.attention !== 'unreachable' ? 'completed' : 'ready',
        title: row.title || 'Mjolnir',
        body: row.question_message || row.notification_card?.form?.message ||
          (row.attention === 'failed' ? t('The session failed.') : t('The session needs you.')),
        foregroundRelevant: foregroundRelevant(row.id),
        canMute: true,
        failure: dismissal?.failure,
      });
    }
    seenSessions.current = next;
    awaiting.current = awaitingFirstReport(awaiting.current, rows);
  }, [context, auth, stream, cursor, rows]);
  useEffect(() => {
    if (!bridge || !context) return;
    if (auth === 'signed_out') { seenDecisions.current = null; return; }
    if (auth !== 'signed_in' || stream !== 'live' || !cursor || !cardsCursor ||
        cursor.incarnation !== cardsCursor.incarnation || cursor.sequence !== cardsCursor.sequence) return;
    const decisions = cards.filter(card => countsDecisionCard(card, rows[card.session_id]));
    const next = new Map(decisions.map(card => [card.decision_id, decisionAttentionIdentity(card)]));
    const changed = new Set(changedAttention(seenDecisions.current, next));
    for (const card of decisions) {
      if (!changed.has(card.decision_id)) continue;
      bridge.notify({
        context, sessionId: card.session_id,
        target: { kind: 'priority', tab: 'notifications', decisionId: card.decision_id },
        category: 'decision', title: rows[card.session_id]?.title || 'Mjolnir', body: card.headline,
        foregroundRelevant: foregroundRelevant(card.session_id),
        canMute: false,
        decision: { decisionId: card.decision_id, ...decisionOfferControls(card) },
      });
    }
    seenDecisions.current = next;
  }, [context, auth, stream, cursor, cardsCursor, rows, cards]);
  useEffect(() => {
    if (!bridge || !context) return;
    return bridge.onNotificationAction(event => { void performAction(event, context, seenSessions.current); });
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
