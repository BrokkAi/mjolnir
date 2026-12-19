import { MarkdownContent } from '../../components/MarkdownContent';
import type { PriorityItem, SessionRow } from '../../api/types';
import { ActionCardBadge, ActionCardShell, CARD_BUTTON_CLASS } from '../../components/ActionCard';
import { t, tc } from '../../l10n';
import { priorityActionKey, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { useLifecycleModal } from '../lifecycle/useLifecycleModal';
import { LazyMessage } from './NotificationItem';
import { priorityDestination, priorityMessageSelector, relativeTime } from './notificationsLogic';
import { newCommandId } from '../conversation/Composer';
import { useState } from 'react';

export function FollowUpCard({ item, row, now, onSkip, active, workspaceName, activity = false }: {
  item: PriorityItem;
  row: SessionRow;
  now: number;
  onSkip?: () => void;
  active?: boolean;
  workspaceName?: string;
  activity?: boolean;
}) {
  const targetSessionId = item.target_session_id || item.form?.holder || item.session_id;
  const draftKey = item.kind === 'native' ? `native:${targetSessionId}` : `follow_up:${targetSessionId}`;
  const actionKey = `priority_action:${item.id}`;
  const draft = useUiStore(state => state.replyDrafts[draftKey]);
  const actionState = useUiStore(state => state.replyDrafts[actionKey]);
  const pendingPriority = useSessionStore(state => state.pendingPriorityActions[priorityActionKey(item, 'dismiss')]);
  const setDraft = useUiStore(state => state.setReplyDraft);
  const navigate = useUiStore(state => state.navigate);
  const dispatch = useSessionStore(state => state.dispatchAction);
  const priorityAction = useSessionStore(state => state.priorityAction);
  const [keepEditor, setKeepEditor] = useState(false);
  const [expandedMessage, setExpandedMessage] = useState(false);
  const text = draft?.draft ?? '';
  const pending = Boolean(draft?.pending || actionState?.pending || pendingPriority);
  const error = draft?.error || actionState?.error;
  const answer = item.reasons?.includes('answer') === true;
  const label = item.kind === 'native' ? t('Needs input') : answer ? t('Answer') : item.kind === 'update' ? t('Update') : t('Work complete');
  const showEditor = item.actions.quick_reply === true || (activity && keepEditor);

  const send = async () => {
    const current = useUiStore.getState().replyDrafts[draftKey];
    if (!text.trim() || current?.pending) return;
    const submittedText = text;
    const submittedGen = current?.editGen ?? 0;
    const commandId = newCommandId();
    setDraft(draftKey, { pending: true, pendingCommandId: commandId, error: null });
    try {
      await dispatch({ action: 'prompt', session_id: targetSessionId, text: submittedText, command_id: commandId });
      const latest = useUiStore.getState().replyDrafts[draftKey];
      if (latest?.pendingCommandId !== commandId) return;
      const unchanged = (latest.editGen ?? 0) === submittedGen;
      setDraft(draftKey, {
        ...(unchanged ? { draft: '' } : {}),
        pending: false,
        pendingCommandId: null,
      });
      if (unchanged) setKeepEditor(false);
    } catch (error) {
      const latest = useUiStore.getState().replyDrafts[draftKey];
      if (latest?.pendingCommandId === commandId) {
        setDraft(draftKey, { pending: false, pendingCommandId: null, error: error instanceof Error ? error.message : String(error) });
      }
    }
  };

  const updateCard = async (action: 'dismiss' | 'ignore') => {
    if (useUiStore.getState().replyDrafts[actionKey]?.pending) return;
    setDraft(actionKey, { pending: true, error: null });
    try {
      if (action === 'ignore') {
        await dispatch({ action: 'set-session-notifications-ignored', session_id: item.session_id, work_complete_only: true, ignored: true });
      } else {
        await priorityAction(item, 'dismiss');
      }
    } catch (error) {
      setDraft(actionKey, { error: error instanceof Error ? error.message : String(error) });
    } finally {
      setDraft(actionKey, { pending: false });
    }
  };

  const acknowledgeAndOpen = () => {
    if (item.actions.ack_work_on_open && item.episode_id) {
      void priorityAction(item, 'acknowledge_work').catch(error => setDraft(actionKey, { error: error instanceof Error ? error.message : String(error) }));
    }
    navigate(priorityDestination(row));
  };

  return <ActionCardShell active={active} data-priority-kind={item.kind}>
    <div className="flex flex-wrap gap-2 text-xs text-muted">
      <ActionCardBadge tone="accent">{label}</ActionCardBadge>
      <span data-priority-session-name>{row.title || row.id}</span>
      {workspaceName && <span>{workspaceName}</span>}
      <span>{relativeTime(item.created_at_ms, now)}</span>
    </div>
    {item.kind === 'native' ? <>
      <h2 className="mt-3 font-semibold">{t('Waiting for your input')}</h2>
      {item.form?.message && <MarkdownContent compact text={item.form.message} />}
    </> : item.message ? <LazyMessage key={item.message.revision} sessionId={item.session_id} selector={priorityMessageSelector(item.message)} summary={!showEditor} expanded={showEditor || expandedMessage} /> :
      <h2 className="mt-3 font-semibold">{item.headline || t('Agent has finished its work')}</h2>}
    {activity && !showEditor && item.message && <button type="button" aria-expanded={expandedMessage} className="mt-1 text-xs font-semibold text-accent" onClick={() => setExpandedMessage(value => !value)}>
      {expandedMessage ? t('Hide') : tc('show message', 'Read')}
    </button>}
    {showEditor && <form className="mt-3 flex gap-2" onFocus={() => setKeepEditor(true)} onBlur={event => {
      if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setKeepEditor(false);
    }} onSubmit={event => { event.preventDefault(); void send(); }}>
      <input
        aria-label={t('Quick Reply')}
        placeholder={t('Quick Reply')}
        className="min-w-0 flex-1 rounded-lg border border-line bg-bg px-3 text-fg"
        value={text}
        onChange={event => setDraft(draftKey, { draft: event.target.value, error: null })}
      />
      <button className={CARD_BUTTON_CLASS} disabled={!text.trim() || pending}>{t('Send')}</button>
    </form>}
    {error && <p role="alert">{error}</p>}
    <div className="mt-3 flex flex-wrap gap-2">
      {item.actions.suspend && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => useLifecycleModal.getState().openModal({ kind: 'suspend', sessionId: item.session_id })}>{t('Suspend')}</button>}
      {item.actions.dismiss && <button type="button" className={CARD_BUTTON_CLASS} disabled={pending} onClick={() => void updateCard('dismiss')}>{t('Dismiss')}</button>}
      {item.actions.ignore_follow_ups && <button type="button" className={CARD_BUTTON_CLASS} disabled={pending} onClick={() => void updateCard('ignore')}>{t('Ignore')}</button>}
      {item.actions.open_session && <button type="button" className={CARD_BUTTON_CLASS} onClick={acknowledgeAndOpen}>{t('Open Session ↗')}</button>}
      {item.actions.skip && onSkip && <button type="button" className={CARD_BUTTON_CLASS} onClick={onSkip}>{t('Skip')}</button>}
    </div>
    {item.headline && item.message && <MarkdownContent compact className="mt-2 text-muted" text={item.headline} />}
  </ActionCardShell>;
}
