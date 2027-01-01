import { MarkdownContent } from '../../components/MarkdownContent';
import { sessionTitle } from '../../api/types';
import type { PriorityItem, SessionRow } from '../../api/types';
import { ActionCardBadge, ActionCardShell, CARD_BUTTON_CLASS } from '../../components/ActionCard';
import { t, tc, tf } from '../../l10n';
import { acknowledgeWorkOnOpen, priorityActionKey, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { useLifecycleModal } from '../lifecycle/useLifecycleModal';
import { LazyMessage } from './NotificationItem';
import { followUpLabel, priorityDestination, priorityMessageSelector, priorityTargetSessionId, relativeTime } from './notificationsLogic';
import { newCommandId } from '../conversation/Composer';
import { useRef, useState } from 'react';

function followUpDismissItemId(item: PriorityItem, targetSessionId: string): string | undefined {
  if (item.kind !== 'follow_up' || targetSessionId !== item.session_id) return undefined;
  if (['reply', 'turn', 'answer'].some(prefix => item.id.startsWith(`${prefix}:${targetSessionId}:`))) return item.id;
  return undefined;
}

export function FollowUpCard({ item, row, now, onSkip, active, workspaceName, reply, activity = false }: {
  item: PriorityItem;
  row: SessionRow;
  now: number;
  onSkip?: () => void;
  active?: boolean;
  workspaceName?: string;
  reply?: { selected: boolean; select: () => void };
  activity?: boolean;
}) {
  const targetSessionId = priorityTargetSessionId(item);
  const draftKey = item.kind === 'native' ? item.id : `follow_up:${targetSessionId}`;
  const draft = useUiStore(state => state.replyDrafts[draftKey]);
  const pendingPriority = useSessionStore(state => Boolean(state.pendingPriorityActions[priorityActionKey(item, 'dismiss')]));
  const setDraft = useUiStore(state => state.setReplyDraft);
  const navigate = useUiStore(state => state.navigate);
  const dispatch = useSessionStore(state => state.dispatchAction);
  const priorityAction = useSessionStore(state => state.priorityAction);
  const [keepEditor, setKeepEditor] = useState(false);
  const [expandedMessage, setExpandedMessage] = useState(false);
  const [ignoring, setIgnoring] = useState(false);
  const text = draft?.draft ?? '';
  const error = draft?.error;
  const replyPending = Boolean(draft?.pending);
  const sessionName = sessionTitle(row);
  const { label } = followUpLabel(item);
  const canReply = item.actions.quick_reply === true || (activity && keepEditor);
  const showEditor = canReply && (!reply || reply.selected);
  const focusReply = useRef(false);
  const reportError = (error: unknown) => useUiStore.getState().pushToast('error',
    tf('Could not update notifications: %s', error instanceof Error ? error.message : String(error)));

  const send = async () => {
    const current = useUiStore.getState().replyDrafts[draftKey];
    if (!text.trim() || current?.pending) return;
    const dismissPriorityItem = followUpDismissItemId(item, targetSessionId);
    const submittedText = text;
    const submittedGen = current?.editGen ?? 0;
    const commandId = newCommandId();
    setDraft(draftKey, { pending: true, pendingCommandId: commandId, error: null });
    try {
      await dispatch({ action: 'prompt', session_id: targetSessionId, text: submittedText, command_id: commandId, ...(dismissPriorityItem ? { dismiss_priority_item: dismissPriorityItem } : {}) });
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
        const message = error instanceof Error ? error.message : String(error);
        setDraft(draftKey, { pending: false, pendingCommandId: null, error: message });
        // The card may be gone, scrolled away or closed; the toast still reaches the person.
        // It names the session as this card did when Send was pressed, not the child a native prompt goes to:
        // the draft and its error are on this card.
        useUiStore.getState().pushToast('error', tf('Could not send your Quick Reply in %s: %s', sessionName, message));
      }
    }
  };

  const dismiss = async () => {
    if (pendingPriority || replyPending) return;
    try {
      await priorityAction(item, 'dismiss');
    } catch (error) {
      reportError(error);
    }
  };

  const ignore = async () => {
    if (ignoring || pendingPriority || replyPending) return;
    setIgnoring(true);
    try {
      await dispatch({ action: 'set-session-notifications-ignored', session_id: item.session_id, work_complete_only: true, ignored: true });
    } catch (error) {
      reportError(error);
    } finally {
      setIgnoring(false);
    }
  };

  return <ActionCardShell active={active} data-priority-kind={item.kind}>
    <div className="flex flex-wrap gap-2 text-xs text-muted">
      <ActionCardBadge tone="accent">{label}</ActionCardBadge>
      <span data-priority-session-name>{sessionName}</span>
      {workspaceName && <span>{workspaceName}</span>}
      <span>{relativeTime(item.created_at_ms, now)}</span>
    </div>
    {item.kind === 'native' ? <>
      <h2 className="mt-3 font-semibold">{t('Waiting for your input')}</h2>
      {item.form?.message && <MarkdownContent compact text={item.form.message} />}
    </> : item.message ? <LazyMessage key={item.message.revision} sessionId={item.session_id} selector={priorityMessageSelector(item.message)} summary={!canReply} expanded={expandedMessage} /> :
      <h2 className="mt-3 font-semibold">{item.headline || t('Agent has finished its work')}</h2>}
    {activity && !showEditor && item.message && <button type="button" aria-expanded={expandedMessage} className="mt-1 text-xs font-semibold text-accent" onClick={() => setExpandedMessage(value => !value)}>
      {expandedMessage ? t('Hide') : tc('show message', 'Read')}
    </button>}
    {showEditor && <form className="mt-3 flex gap-2" onFocus={() => { setKeepEditor(true); reply?.select(); }} onBlur={event => {
      if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setKeepEditor(false);
    }} onSubmit={event => { event.preventDefault(); void send(); }}>
      <input
        ref={input => {
          if (input && focusReply.current) {
            focusReply.current = false;
            input.focus();
          }
        }}
        aria-label={t('Quick Reply')}
        placeholder={t('Quick Reply')}
        className="min-w-0 flex-1 rounded-lg border border-line bg-bg px-3 text-fg"
        value={text}
        onChange={event => setDraft(draftKey, { draft: event.target.value, error: null })}
      />
      <button className={CARD_BUTTON_CLASS} disabled={!text.trim() || replyPending}>{t('Send')}</button>
    </form>}
    {showEditor && error && <p role="alert">{error}</p>}
    <div className="mt-3 flex flex-wrap gap-2">
      {canReply && reply && !reply.selected && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => {
        focusReply.current = true;
        reply.select();
      }}>{t('Quick Reply')}</button>}
      {item.actions.suspend && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => useLifecycleModal.getState().openModal({ kind: 'suspend', sessionId: item.session_id })}>{t('Suspend')}</button>}
      {item.actions.dismiss && <button type="button" className={CARD_BUTTON_CLASS} disabled={pendingPriority || replyPending} onClick={() => void dismiss()}>{t('Dismiss')}</button>}
      {item.actions.ignore_follow_ups && <button type="button" className={CARD_BUTTON_CLASS} disabled={ignoring || pendingPriority || replyPending} onClick={() => void ignore()}>{t('Ignore')}</button>}
      {item.actions.open_session && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => {
        acknowledgeWorkOnOpen(item);
        navigate(priorityDestination(row));
      }}>{t('Open Session ↗')}</button>}
      {item.actions.skip && onSkip && <button type="button" className={CARD_BUTTON_CLASS} onClick={onSkip}>{t('Skip')}</button>}
    </div>
    {item.headline && item.message && <MarkdownContent compact className="mt-2 text-muted" text={item.headline} />}
  </ActionCardShell>;
}
