import { MarkdownContent } from '../../components/MarkdownContent';
import type { NotificationStackEntry, SessionRow } from '../../api/types';
import { ActionCardBadge, ActionCardShell, CARD_BUTTON_CLASS } from '../../components/ActionCard';
import { t } from '../../l10n';
import { acknowledgeWorkComplete, isStaleNotificationError, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { useLifecycleModal } from '../lifecycle/useLifecycleModal';
import { LazyMessage } from './NotificationItem';
import { entrySelector, elicitationTimestamp, priorityDestination, relativeTime } from './notificationsLogic';
import { newCommandId } from '../conversation/Composer';

export function FollowUpCard({ row, entryKey, kind, answer, now, onSkip, active, workspaceName }: { row: SessionRow; entryKey: string; kind: 'native' | 'work_complete' | 'answer'; answer?: NotificationStackEntry; now: number; onSkip?: () => void; active?: boolean; workspaceName?: string }) {
  // Work-complete follow-up drafts are keyed per session so a brief resume and
  // new episode ID cannot strand unsent text or edits made while sending.
  const draftKey = kind === 'work_complete' ? `work_complete:${row.id}` : entryKey;
  const draft = useUiStore(state => state.replyDrafts[draftKey]);
  const dismissState = useUiStore(state => state.replyDrafts[entryKey]);
  const setDraft = useUiStore(state => state.setReplyDraft);
  const navigate = useUiStore(state => state.navigate);
  const dispatch = useSessionStore(state => state.dispatchAction);
  const dismiss = useSessionStore(state => state.dismissWorkComplete);
  const text = draft?.draft ?? '';
  const pending = Boolean(draft?.pending || dismissState?.pending);
  const error = draft?.error || dismissState?.error;
  const canDismissWork = kind === 'work_complete' && Boolean(row.verdict?.work_complete?.episode_id);
  const send = async () => {
    if (!text.trim() || useUiStore.getState().replyDrafts[draftKey]?.pending || useUiStore.getState().replyDrafts[entryKey]?.pending) return;
    const sessionId = row.id;
    const answerOrdinal = answer?.completed_ordinal;
    const workEpisode = kind === 'work_complete' ? row.verdict?.work_complete?.episode_id : undefined;
    const workRow = row;
    setDraft(draftKey, { pending: true, error: null });
    if (entryKey !== draftKey) setDraft(entryKey, { error: null });
    try {
      await dispatch({ action: 'prompt', session_id: kind === 'native' ? row.notification_card?.holder ?? row.id : row.id, text, command_id: newCommandId() });
    } catch (error) {
      setDraft(draftKey, { pending: false, error: error instanceof Error ? error.message : String(error) });
      return;
    }
    const current = useUiStore.getState().replyDrafts[draftKey];
    setDraft(draftKey, { draft: current?.draft === text ? '' : current?.draft ?? '' });
    try {
      if (answerOrdinal !== undefined) {
        const answers = useSessionStore.getState().meta?.activity_feed?.answers;
        const stillPending = !answers || answers.some(item => item.session_id === sessionId && item.completion?.completed_ordinal === answerOrdinal);
        if (stillPending) await dispatch({ action: 'dismiss-notification', session_id: sessionId, target: { answer: { completed_ordinal: answerOrdinal } } });
      } else if (workEpisode) {
        if (useSessionStore.getState().sessionsById[sessionId]?.verdict?.work_complete?.episode_id === workEpisode) {
          await dismiss(workRow, { ignoreStale: true });
        }
      }
    } catch (error) {
      if (answerOrdinal !== undefined) {
        if (!isStaleNotificationError(error)) setDraft(entryKey, { error: error instanceof Error ? error.message : String(error) });
      } else if (workEpisode) setDraft(entryKey, { error: error instanceof Error ? error.message : String(error) });
    } finally {
      setDraft(draftKey, { pending: false });
    }
  };
  const updateCard = async (action: 'dismiss' | 'ignore') => {
    if ((!canDismissWork && !answer) || useUiStore.getState().replyDrafts[entryKey]?.pending || useUiStore.getState().replyDrafts[draftKey]?.pending) return;
    setDraft(entryKey, { pending: true, error: null });
    try {
      if (action === 'ignore') {
        await dispatch({ action: 'set-session-notifications-ignored', session_id: row.id, work_complete_only: true, ignored: true });
      } else if (answer) {
        await dispatch({ action: 'dismiss-notification', session_id: row.id, target: { answer: { completed_ordinal: answer.completed_ordinal } } });
      } else await dismiss(row);
    } catch (error) { setDraft(entryKey, { error: error instanceof Error ? error.message : String(error) }); }
    finally { setDraft(entryKey, { pending: false }); }
  };
  const timestamp = answer ? answer.completed_at_ms : kind === 'native' ? elicitationTimestamp(row) : row.verdict?.work_complete?.idle_since_ms;
  return <ActionCardShell active={active}>
    <div className="flex gap-2 text-xs text-muted"><ActionCardBadge tone="accent">{answer ? t('Answer') : kind === 'native' ? t('Needs input') : t('Work complete')}</ActionCardBadge><span>{row.title || row.id}</span>{workspaceName && <span>{workspaceName}</span>}{timestamp != null && <span>{relativeTime(timestamp, now)}</span>}</div>
    {answer ? <LazyMessage key={answer.message_revision} sessionId={row.id} selector={entrySelector(answer)} /> :
      <h2 className="mt-3 font-semibold">{kind === 'native' ? t('Waiting for your input') : t('Agent has finished its work')}</h2>}
    {kind === 'native' && <MarkdownContent compact text={row.notification_card?.form?.message ?? ''} />}
    <form className="mt-3 flex gap-2" onSubmit={event => { event.preventDefault(); void send(); }}><input aria-label={t('Quick Reply')} placeholder={t('Quick Reply')} className="min-w-0 flex-1 rounded-lg border border-line bg-bg px-3 text-fg" value={text} onChange={event => setDraft(draftKey, { draft: event.target.value, error: null })} /><button className={CARD_BUTTON_CLASS} disabled={!text.trim() || pending}>{t('Send')}</button></form>
    {error && <p role="alert">{error}</p>}
    <div className="mt-3 flex flex-wrap gap-2">
      {kind === 'work_complete' && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => useLifecycleModal.getState().openModal({ kind: 'suspend', sessionId: row.id })}>{t('Suspend')}</button>}
      {(canDismissWork || answer) && <button type="button" className={CARD_BUTTON_CLASS} disabled={pending} onClick={() => void updateCard('dismiss')}>{t('Dismiss')}</button>}
      {onSkip && (answer || (canDismissWork && row.verdict.work_complete?.can_ignore)) && <button type="button" className={CARD_BUTTON_CLASS} disabled={pending} onClick={() => void updateCard('ignore')}>{t('Ignore')}</button>}
      <button type="button" className={CARD_BUTTON_CLASS} onClick={() => {
        if (canDismissWork) acknowledgeWorkComplete(row);
        navigate(priorityDestination(row));
      }}>{t('Open Session ↗')}</button>
      {onSkip && <button type="button" className={CARD_BUTTON_CLASS} onClick={onSkip}>{t('Skip')}</button>}
    </div>
  </ActionCardShell>;
}
