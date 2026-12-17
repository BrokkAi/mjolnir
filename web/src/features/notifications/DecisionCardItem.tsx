import { ActionCardAbandonButton, ActionCardBadge, ActionCardOption, ActionCardShell, CARD_BUTTON_CLASS, CARD_PRIMARY_BUTTON_CLASS } from '../../components/ActionCard';
import { newCommandId } from '../conversation/Composer';
import { useState } from 'react';
import type { DecisionCard, DecisionResponseKind, SessionRow } from '../../api/types';
import { InlineMarkdown, MarkdownContent } from '../../components/MarkdownContent';
import { t, tf } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { decisionSessionStatusLabel, relativeTime } from './notificationsLogic';
import { submitDecision } from './submitDecision';

export function DecisionCardItem({ card, row, workspaceName, now, active, onSkip, conversation, showSession = !conversation, showHeadline = true }: {
  card: DecisionCard; row: SessionRow; workspaceName?: string; now: number; active?: boolean; onSkip?: () => void; conversation?: { resume: (session: SessionRow) => void }; showSession?: boolean; showHeadline?: boolean;
}) {
  const dispatch = useSessionStore(state => state.dispatchAction);
  const navigate = useUiStore(state => state.navigate);
  // Held in the UI store so Open Session and Back keep the unsent answer.
  const stored = useUiStore(state => state.decisionDrafts[card.decision_id]);
  const setDecisionDraft = useUiStore(state => state.setDecisionDraft);
  const selected = stored?.selected ?? undefined;
  const draft = stored?.draft ?? '';
  const setSelected = (optionId: string) => setDecisionDraft(card.decision_id, { selected: optionId });
  const setDraft = (text: string) => setDecisionDraft(card.decision_id, { draft: text, askId: undefined });
  const [expanded, setExpanded] = useState<string[]>([]);
  const pending = stored?.pending ?? false;
  const error = stored?.error ?? '';
  const respond = async (kind: DecisionResponseKind | 'ask', optionId?: string) => {
    // The store, not this component, owns `pending`: a remounted card must not resubmit.
    if (kind !== 'ask') {
      await submitDecision(card,
        kind === 'option' ? { kind: 'option', option_id: optionId ?? '' }
          : kind === 'note' ? { kind: 'note', note: draft } : { kind: 'dismiss' });
      return;
    }
    if (useUiStore.getState().decisionDrafts[card.decision_id]?.pending || card.suspended) return;
    setDecisionDraft(card.decision_id, { pending: true, error: null });
    try {
      const requestId = stored?.askId ?? newCommandId();
      setDecisionDraft(card.decision_id, { askId: requestId });
      await dispatch({ action: 'ask-decision-question', session_id: card.session_id,
        decision_id: card.decision_id, request_id: requestId, question: draft });
      const current = useUiStore.getState().decisionDrafts[card.decision_id];
      if (current) setDecisionDraft(card.decision_id, { pending: false, askId: undefined,
        ...(current.draft === draft ? { draft: '' } : {}) });
    } catch (e) { setDecisionDraft(card.decision_id, { pending: false, error: e instanceof Error ? e.message : String(e) }); }
  };
  const qaCounts = new Map<string, number>();
  for (const qa of card.context_qa ?? []) {
    if (qa.id) qaCounts.set(qa.id, (qaCounts.get(qa.id) ?? 0) + 1);
  }
  const checkin = card.kind === 'review_checkin';
  const button = CARD_BUTTON_CLASS;
  return <ActionCardShell active={active} onKeyDown={event => {
    if (!(event.metaKey || event.ctrlKey) || event.altKey || event.key < '1' || event.key > '9') return;
    const option = card.options[Number(event.key) - 1];
    if (option && !card.suspended && !pending) { event.preventDefault(); setSelected(option.id); }
  }}>
    <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
      <ActionCardBadge tone="accent">{t('Decision')}</ActionCardBadge>
      {checkin && <ActionCardBadge tone="warn">
        {card.review_round != null ? tf('Review check-in · Round %d', card.review_round) : t('Review check-in')}{card.review_root ? ` · ${card.review_root.split(/[\\/]/).filter(Boolean).pop()}` : ''}
      </ActionCardBadge>}
      {showSession && <>{workspaceName && <span>{workspaceName}</span>} <span>{row.title || row.id}</span></>}
      <span>{relativeTime(card.created_at_ms, now)}</span>
      <span>{decisionSessionStatusLabel(row, card.suspended, t('Suspended — resume to answer'))}</span>
      {card.suspended && <button type="button" className={button} onClick={() => {
        if (conversation) conversation.resume(row);
        else if (row.workspace_id) navigate({ name: 'resume', workspaceId: row.workspace_id, sessionId: row.id, from: 'priority' });
      }}>{t('Resume')}</button>}
    </div>
    {showHeadline && <h2 className="mt-3 text-lg font-semibold text-fg"><InlineMarkdown text={card.headline} /></h2>}
    {card.summary && <div className="mt-2"><MarkdownContent text={card.summary} compact /></div>}
    {card.recommendation && <section className={card.summary?.trim() ? 'mt-[1lh]' : 'mt-2'}><h3 className="font-semibold text-fg">{t('Recommendation')}</h3><MarkdownContent text={card.recommendation} compact /></section>}
    <div className="mt-3 space-y-2">{card.options.map((option, i) => <ActionCardOption key={option.id} index={i} label={option.label} recommended={option.recommended} markdownDescription description={option.consequence} selected={selected === option.id} disabled={card.suspended || pending} onSelect={() => setSelected(option.id)} />)}</div>
    {selected && <button type="button" className={`${CARD_PRIMARY_BUTTON_CLASS} mt-2`} disabled={pending || card.suspended} onClick={() => void respond('option', selected)}>{t('Confirm selection')}</button>}
    {card.evidence?.map((block, i) => <section key={i} className="mt-3 min-w-0">
      {block.title && <h3 className="font-semibold text-fg"><InlineMarkdown text={block.title} /></h3>}
      {block.type === 'markdown' ? <MarkdownContent text={block.text} compact /> : <>
        <div className="overflow-x-auto"><table className="w-full text-left text-sm"><thead><tr>{block.headers.map((h, j) => <th className="border-b border-line p-2" key={j}><InlineMarkdown text={h} /></th>)}</tr></thead><tbody>{block.rows.map((cells, j) => <tr key={j}>{cells.map((cell, k) => <td className="border-b border-line p-2" key={k}><InlineMarkdown text={cell} /></td>)}</tr>)}</tbody></table></div>
        {block.note && <MarkdownContent compact className="text-muted" text={block.note} />}
      </>}
    </section>)}
    <div className="mt-3 flex flex-wrap gap-2">{card.context_qa?.map((qa, i) => { const qaKey = qa.id && qaCounts.get(qa.id) === 1 ? `id:${qa.id}` : `idx:${i}`; return <div key={qaKey} className="w-full"><button type="button" className={`${button} w-full py-2 text-left`} aria-expanded={expanded.includes(qaKey)} onClick={() => setExpanded(old => old.includes(qaKey) ? old.filter(id => id !== qaKey) : [...old, qaKey])}>? {i + 1} <InlineMarkdown text={qa.question} /></button>{expanded.includes(qaKey) && <div className="p-2"><MarkdownContent text={qa.answer} compact />{qa.citation && <MarkdownContent compact className="text-muted" text={qa.citation} />}</div>}</div>; })}</div>
    {card.user_questions?.map((item, i) => <section key={i} className="mt-3">
      <h3 className="font-semibold">{t('You asked')}</h3>
      <MarkdownContent compact text={item.question} />
    </section>)}
    {!conversation && <form className="mt-3 flex flex-wrap gap-2" onSubmit={event => { event.preventDefault(); if (draft.trim()) void respond('note'); }}>
      <input aria-label={t('Quick Reply')} className="min-w-0 grow basis-40 rounded-lg border border-line bg-bg px-3 text-fg" value={draft} onChange={event => setDraft(event.target.value)} placeholder={t('Quick Reply')} disabled={card.suspended || pending} />
      {checkin && <button type="button" className={button} disabled={card.suspended || pending || !draft.trim()} onClick={() => void respond('ask')}>{t('Ask (keep paused)')}</button>}
      <button type="submit" className={CARD_PRIMARY_BUTTON_CLASS} disabled={card.suspended || pending || !draft.trim()}>{checkin ? t('Steer & resume') : t('Send')}</button>
      {checkin && <span className="w-full text-xs text-muted">{t('Enter sends your reply and resumes review.')}</span>}
    </form>}
    {error && <p role="alert" className="mt-2 text-sm text-danger">{error}</p>}
    {/* Dismiss abandons the decision, so it sits alone at the far end from the buttons people use to move on. */}
    <div className="mt-3 flex flex-wrap items-center gap-2">
      {!checkin && <ActionCardAbandonButton label={t('Dismiss')} discardLabel={t('Discard and dismiss')} guard={!conversation && draft.trim() !== ''} disabled={card.suspended || pending} onAbandon={() => void respond('dismiss')} />}
      {!conversation && <div className="ms-auto flex flex-wrap items-center gap-2">
        <button type="button" className={button} onClick={() => navigate({ name: 'conversation', sessionId: row.id, from: 'priority' })}>{t('Open Session ↗')}</button>
        {onSkip && <button type="button" className={button} onClick={onSkip}>{t('Skip')}</button>}
      </div>}
    </div>
  </ActionCardShell>;
}
