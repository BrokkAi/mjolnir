import type { SessionRow } from '../../api/types';
import { ActionCardBadge, ActionCardShell, CARD_BUTTON_CLASS } from '../../components/ActionCard';
import { t } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { useLifecycleModal } from '../lifecycle/useLifecycleModal';
import { dismissalTarget, entrySelector, priorityDestination, relativeTime, sessionTimestamp } from './notificationsLogic';
import { LazyMessage } from './NotificationItem';
import { newCommandId } from '../conversation/Composer';

export function FollowUpCard({ row, entryKey, kind, now, onSkip, active, workspaceName }: { row: SessionRow; entryKey: string; kind: 'question' | 'work_complete'; now: number; onSkip?: () => void; active?: boolean; workspaceName?: string }) {
  // Work-complete follow-up drafts are keyed per session so a brief resume and
  // new episode ID cannot strand unsent text or edits made while sending.
  const draftKey = kind === 'work_complete' ? `work_complete:${row.id}` : entryKey;
  const draft = useUiStore(state => state.replyDrafts[draftKey]);
  const dismissState = useUiStore(state => state.replyDrafts[entryKey]);
  const setDraft = useUiStore(state => state.setReplyDraft);
  const navigate = useUiStore(state => state.navigate);
  const dispatch = useSessionStore(state => state.dispatchAction);
  const dismiss = useSessionStore(state => kind === 'question' ? state.dismissNotification : state.dismissWorkComplete);
  const text = draft?.draft ?? '';
  const pending = Boolean(draft?.pending || dismissState?.pending);
  const error = draft?.error || dismissState?.error;
  const canDismiss = kind === 'work_complete' ? Boolean(row.verdict?.work_complete?.episode_id) : Boolean(dismissalTarget(row));
  const send = async () => {
    if (!text.trim() || useUiStore.getState().replyDrafts[draftKey]?.pending || useUiStore.getState().replyDrafts[entryKey]?.pending) return;
    setDraft(draftKey, { pending: true, error: null });
    try {
      await dispatch({ action: 'prompt', session_id: row.id, text, command_id: newCommandId() });
      const current = useUiStore.getState().replyDrafts[draftKey];
      setDraft(draftKey, { draft: current?.draft === text ? '' : current?.draft ?? '', pending: false });
    } catch (error) { setDraft(draftKey, { pending: false, error: error instanceof Error ? error.message : String(error) }); }
  };
  const doDismiss = async () => {
    if (!canDismiss || useUiStore.getState().replyDrafts[entryKey]?.pending || useUiStore.getState().replyDrafts[draftKey]?.pending) return;
    setDraft(entryKey, { pending: true, error: null });
    try { await dismiss(row); } catch (error) { setDraft(entryKey, { error: error instanceof Error ? error.message : String(error) }); }
    finally { setDraft(entryKey, { pending: false }); }
  };
  const timestamp = kind === 'question' ? (row.notification_card?.since_ms ?? sessionTimestamp(row)) : row.verdict?.work_complete?.idle_since_ms;
  const entries = row.notification_card?.entries ?? [];
  const hasImportant = entries.some(entry => entry.kind === 'important');
  return <ActionCardShell active={active}>
    <div className="flex gap-2 text-xs text-muted"><ActionCardBadge tone="accent">{kind === 'question' ? t('Needs input') : t('Work complete')}</ActionCardBadge><span>{row.title || row.id}</span>{workspaceName && <span>{workspaceName}</span>}{timestamp != null && <span>{relativeTime(timestamp, now)}</span>}</div>
    <h2 className="mt-3 font-semibold">{kind === 'question' ? t('Waiting for your input') : t('Agent has finished its work')}</h2>
    {kind === 'question' && <>{entries.length === 0 && row.question_message && <p>{row.question_message}</p>}{entries.map(entry => <div key={entry.completed_ordinal}>{entries.length > 1 && <p className="mt-3 text-sm font-medium">{entry.kind === 'needs_input' ? t('Waiting for your input') : t('Important update')}</p>}<LazyMessage sessionId={row.id} selector={entrySelector(entry)} /></div>)}</>}
    <form className="mt-3 flex gap-2" onSubmit={event => { event.preventDefault(); void send(); }}><input aria-label={t('Quick Reply')} placeholder={t('Quick Reply')} className="min-w-0 flex-1 rounded-lg border border-line bg-bg px-3 text-fg" value={text} onChange={event => setDraft(draftKey, { draft: event.target.value, error: null })} /><button className={CARD_BUTTON_CLASS} disabled={!text.trim() || pending}>{t('Send')}</button></form>
    {error && <p role="alert">{error}</p>}
    <div className="mt-3 flex gap-2">{kind === 'work_complete' && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => useLifecycleModal.getState().openModal({ kind: 'suspend', sessionId: row.id })}>{t('Suspend')}</button>}{canDismiss && <button type="button" className={CARD_BUTTON_CLASS} disabled={pending} onClick={() => void doDismiss()}>{hasImportant && kind === 'question' ? t('Dismiss all') : t('Dismiss')}</button>}<button type="button" className={CARD_BUTTON_CLASS} onClick={() => navigate(priorityDestination(row))}>{t('Open Session ↗')}</button>{onSkip && <button type="button" className={CARD_BUTTON_CLASS} onClick={onSkip}>{t('Skip')}</button>}</div>
  </ActionCardShell>;
}
