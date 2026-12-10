import { useState } from 'react';
import type { DecisionCard, DecisionResponseKind, SessionRow } from '../../api/types';
import { MarkdownContent } from '../../components/MarkdownContent';
import { t, tc, tf } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { relativeTime } from './notificationsLogic';

export function DecisionCardItem({ card, row, workspaceName, now, active, embedded, onBeforeExpand }: {
  card: DecisionCard; row: SessionRow; workspaceName?: string; now: number; active?: boolean;
  /** Rendered inside its own session's transcript: no session identity or Open Session. */
  embedded?: boolean;
  /** Runs just before a Context Q&A answer opens, so the transcript releases follow first. */
  onBeforeExpand?: () => void;
}) {
  const dispatch = useSessionStore(state => state.dispatchAction);
  const navigate = useUiStore(state => state.navigate);
  // Held in the UI store so Open Session and Back keep the unsent answer.
  const stored = useUiStore(state => state.decisionDrafts[card.decision_id]);
  const setDecisionDraft = useUiStore(state => state.setDecisionDraft);
  const clearDecisionDraft = useUiStore(state => state.clearDecisionDraft);
  const selected = stored?.selected ?? undefined;
  const draft = stored?.draft ?? '';
  const setSelected = (optionId: string) => setDecisionDraft(card.decision_id, { selected: optionId });
  const setDraft = (text: string) => setDecisionDraft(card.decision_id, { draft: text });
  const [expanded, setExpanded] = useState<string[]>([]);
  const pending = stored?.pending ?? false;
  const error = stored?.error ?? '';
  const respond = async (kind: DecisionResponseKind, optionId?: string) => {
    // The store, not this component, owns `pending`: a remounted card must not resubmit.
    if (useUiStore.getState().decisionDrafts[card.decision_id]?.pending || card.suspended) return;
    setDecisionDraft(card.decision_id, { pending: true, error: null });
    try {
      await dispatch({ action: 'respond-decision', session_id: card.session_id, decision_id: card.decision_id,
        kind, ...(optionId ? { option_id: optionId } : {}), ...(kind === 'note' ? { note: draft } : {}) });
      clearDecisionDraft(card.decision_id);
    } catch (e) { setDecisionDraft(card.decision_id, { pending: false, error: e instanceof Error ? e.message : String(e) }); }
  };
  const qaCounts = new Map<string, number>();
  for (const qa of card.context_qa ?? []) {
    if (qa.id) qaCounts.set(qa.id, (qaCounts.get(qa.id) ?? 0) + 1);
  }
  const checkin = card.kind === 'review_checkin';
  const button = 'min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50';
  const frame = embedded
    ? checkin ? 'border-warn/60 bg-warn/5 border-l-4 border-l-warn' : 'border-accent/60 bg-accent/5 border-l-4 border-l-accent'
    : `bg-surface ${active ? 'border-accent/60 ring-1 ring-accent/40' : 'border-line'}`;
  return <article tabIndex={0} className={`rounded-2xl border p-4 ${frame}`} onKeyDown={event => {
    if (!(event.metaKey || event.ctrlKey) || event.altKey || event.key < '1' || event.key > '9') return;
    const option = card.options[Number(event.key) - 1];
    if (option && !card.suspended && !pending) { event.preventDefault(); setSelected(option.id); }
  }}>
    <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
      <span className="rounded-full border border-accent/50 px-2 py-1 font-semibold text-accent">{t('Decision')}</span>
      {checkin && <span className="rounded-full border border-warn/50 bg-warn/10 px-2 py-1 font-semibold text-warn">
        {card.review_round != null ? tf('Review check-in · Round %d', card.review_round) : t('Review check-in')}{card.review_root ? ` · ${card.review_root.split(/[\\/]/).filter(Boolean).pop()}` : ''}
      </span>}
      {!embedded && <>{workspaceName && <span>{workspaceName}</span>} <span>{row.title || row.id}</span></>}
      <span>{relativeTime(card.created_at_ms, now)}</span>
      <span>{card.suspended ? t('Suspended — resume to answer') : row.attention === 'working' ? t('● working') : t('Idle')}</span>
      {card.suspended && <button type="button" className={button} onClick={() => row.workspace_id && navigate({ name: 'resume', workspaceId: row.workspace_id, sessionId: row.id, ...(embedded ? {} : { from: 'priority' as const }) })}>{t('Resume')}</button>}
    </div>
    <h2 className="mt-3 text-lg font-semibold text-fg">{card.headline}</h2>
    {card.recommendation && <div className="mt-2"><MarkdownContent text={card.recommendation} compact /></div>}
    {card.summary && <div className="mt-2"><MarkdownContent text={card.summary} compact /></div>}
    {card.evidence?.map((block, i) => <section key={i} className="mt-3 min-w-0">
      {block.title && <h3 className="font-semibold text-fg">{block.title}</h3>}
      {block.type === 'markdown' ? <MarkdownContent text={block.text} compact /> : <>
        <div className="overflow-x-auto"><table className="w-full text-left text-sm"><thead><tr>{block.headers.map((h, j) => <th className="border-b border-line p-2" key={j}>{h}</th>)}</tr></thead><tbody>{block.rows.map((cells, j) => <tr key={j}>{cells.map((cell, k) => <td className="border-b border-line p-2" key={k}>{cell}</td>)}</tr>)}</tbody></table></div>
        {block.note && <p className="text-sm text-muted">{block.note}</p>}
      </>}
    </section>)}
    <div className="mt-3 space-y-2">{card.options.map((option, i) => <button key={option.id} type="button" disabled={card.suspended || pending} aria-pressed={selected === option.id} onClick={() => setSelected(option.id)} className={`block w-full rounded-lg border p-3 text-left disabled:opacity-50 ${selected === option.id ? 'border-accent bg-accent/10' : 'border-line'}`}>
      <span className="font-semibold">{i + 1}. {option.label}</span> {option.recommended && <span className="text-xs text-accent">{tc('decision option', 'Recommended')}</span>}
      {i < 9 && <span className="float-right text-xs text-muted">⌘{i + 1} / Ctrl+{i + 1}</span>}
      {option.consequence && <span className="block text-sm text-muted">{option.consequence}</span>}
    </button>)}</div>
    {selected && <button type="button" className={`${button} mt-2`} disabled={pending || card.suspended} onClick={() => void respond('option', selected)}>{t('Confirm selection')}</button>}
    <div className="mt-3 flex flex-wrap gap-2">{card.context_qa?.map((qa, i) => { const qaKey = qa.id && qaCounts.get(qa.id) === 1 ? `id:${qa.id}` : `idx:${i}`; return <div key={qaKey} className="w-full"><button type="button" className={button} aria-expanded={expanded.includes(qaKey)} onClick={() => { if (!expanded.includes(qaKey)) onBeforeExpand?.(); setExpanded(old => old.includes(qaKey) ? old.filter(id => id !== qaKey) : [...old, qaKey]); }}>? {i + 1} {qa.question}</button>{expanded.includes(qaKey) && <div className="p-2"><MarkdownContent text={qa.answer} compact />{qa.citation && <p className="text-sm text-muted">{qa.citation}</p>}</div>}</div>; })}</div>
    <form className="mt-3 flex gap-2" onSubmit={event => { event.preventDefault(); if (draft.trim()) void respond('note'); }}>
      <input aria-label={t('Quick Reply')} className="min-w-0 flex-1 rounded-lg border border-line bg-bg px-3 text-fg" value={draft} onChange={event => setDraft(event.target.value)} placeholder={t('Quick Reply')} disabled={card.suspended || pending} />
      <button className={button} disabled={card.suspended || pending || !draft.trim()}>{t('Send')}</button>
    </form>
    {error && <p role="alert" className="mt-2 text-sm text-danger">{error}</p>}
    <div className="mt-3 flex gap-2">{!checkin && <button type="button" className={button} disabled={card.suspended || pending} onClick={() => void respond('dismiss')}>{t('Dismiss')}</button>}
      {!embedded && <button type="button" className={button} onClick={() => navigate({ name: 'conversation', sessionId: row.id, from: 'priority' })}>{t('Open Session ↗')}</button>}</div>
  </article>;
}
