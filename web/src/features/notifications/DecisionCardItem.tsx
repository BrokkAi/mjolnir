import { ActionCardAbandonButton, ActionCardBadge, ActionCardOption, ActionCardShell, CARD_BUTTON_CLASS, CARD_PRIMARY_BUTTON_CLASS } from '../../components/ActionCard';
import { newCommandId } from '../conversation/Composer';
import { useLayoutEffect, useRef, useState } from 'react';
import type { DecisionCard, DecisionImageRef, DecisionResponseKind, SessionRow } from '../../api/types';
import { InlineMarkdown, MarkdownContent } from '../../components/MarkdownContent';
import { t, tf } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { liveSessionStatusLabel, relativeTime } from './notificationsLogic';
import { runDecisionRequest, submitDecision } from './submitDecision';

export function DecisionCardItem({ card, row, workspaceName, now, active, onSkip, conversation, showSession = !conversation, showHeadline = true }: {
  card: DecisionCard; row: SessionRow; workspaceName?: string; now: number; active?: boolean; onSkip?: () => void; conversation?: boolean; showSession?: boolean; showHeadline?: boolean;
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
  const pending = Boolean(stored?.pending);
  const error = stored?.error ?? '';
  // The card may be gone or scrolled away; the toast still reaches the person.
  const reportFailure = (message: string) => {
    useUiStore.getState().pushToast('error', tf('Could not update the decision in %s: %s', row.title || row.id, message));
  };
  const ask = () => {
    const requestId = stored?.askId ?? newCommandId();
    return runDecisionRequest(card.decision_id, () => {
      setDecisionDraft(card.decision_id, { askId: requestId });
      return dispatch({ action: 'ask-decision-question', session_id: card.session_id,
        decision_id: card.decision_id, request_id: requestId, question: draft });
    }, () => {
      const current = useUiStore.getState().decisionDrafts[card.decision_id];
      setDecisionDraft(card.decision_id, { pending: null, askId: undefined,
        ...(current?.draft === draft ? { draft: '' } : {}) });
    }, reportFailure);
  };
  const respond = async (kind: DecisionResponseKind | 'ask', optionId?: string) => {
    // The store, not this component, owns `pending`: a remounted card must not resubmit.
    await (kind === 'ask' ? ask() : submitDecision(card,
      kind === 'option' ? { kind: 'option', option_id: optionId ?? '' }
        : kind === 'note' ? { kind: 'note', note: draft } : { kind: 'dismiss' }, dispatch, reportFailure));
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
    if (option && !pending) { event.preventDefault(); setSelected(option.id); }
  }}>
    <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
      <ActionCardBadge tone="accent">{t('Decision')}</ActionCardBadge>
      {checkin && <ActionCardBadge tone="warn">
        {card.review_round != null ? tf('Review check-in · Round %d', card.review_round) : t('Review check-in')}{card.review_root_name ? ` · ${card.review_root_name}` : ''}
      </ActionCardBadge>}
      {showSession && <>{workspaceName && <span>{workspaceName}</span>} <span>{row.title || row.id}</span></>}
      <span>{relativeTime(card.created_at_ms, now)}</span>
      <span>{liveSessionStatusLabel(row)}</span>
    </div>
    {showHeadline && <h2 className="mt-3 text-lg font-semibold text-fg"><InlineMarkdown text={card.headline} /></h2>}
    {card.summary && <div className="mt-2"><MarkdownContent text={card.summary} compact /></div>}
    {card.recommendation && <section className={card.summary?.trim() ? 'mt-[1lh]' : 'mt-2'}><h3 className="font-semibold text-fg">{t('Recommendation')}</h3><MarkdownContent text={card.recommendation} compact /></section>}
    <div className="mt-3 space-y-2">{card.options.map((option, i) => <ActionCardOption key={option.id} index={i} label={option.label} recommended={option.recommended} markdownDescription description={option.consequence} selected={selected === option.id} disabled={pending} onSelect={() => setSelected(option.id)} />)}</div>
    {selected && <button type="button" className={`${CARD_PRIMARY_BUTTON_CLASS} mt-2`} disabled={pending} onClick={() => void respond('option', selected)}>{t('Confirm selection')}</button>}
    {card.evidence?.map((block, i) => <section key={i} className="mt-3 min-w-0">
      {block.title && <h3 className="font-semibold text-fg"><InlineMarkdown text={block.title} /></h3>}
      {block.type === 'markdown' ? <MarkdownContent text={block.text} compact /> : block.type === 'table' ? <>
        <div className="overflow-x-auto"><table className="w-full text-left text-sm"><thead><tr>{block.headers.map((h, j) => <th className="border-b border-line p-2" key={j}><InlineMarkdown text={h} /></th>)}</tr></thead><tbody>{block.rows.map((cells, j) => <tr key={j}>{cells.map((cell, k) => <td className="border-b border-line p-2" key={k}><InlineMarkdown text={cell} /></td>)}</tr>)}</tbody></table></div>
        {block.note && <MarkdownContent compact className="text-muted" text={block.note} />}
      </> : block.type === 'image' ? <EvidenceImage image={block} card={card} />
        : <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <EvidenceImage image={block.left} other={block.right} card={card} />
          <EvidenceImage image={block.right} other={block.left} card={card} />
        </div>}
    </section>)}
    <div className="mt-3 flex flex-wrap gap-2">{card.context_qa?.map((qa, i) => { const qaKey = qa.id && qaCounts.get(qa.id) === 1 ? `id:${qa.id}` : `idx:${i}`; return <div key={qaKey} className="w-full"><button type="button" className={`${button} w-full py-2 text-left`} aria-expanded={expanded.includes(qaKey)} onClick={() => setExpanded(old => old.includes(qaKey) ? old.filter(id => id !== qaKey) : [...old, qaKey])}>? {i + 1} <InlineMarkdown text={qa.question} /></button>{expanded.includes(qaKey) && <div className="p-2"><MarkdownContent text={qa.answer} compact />{qa.citation && <MarkdownContent compact className="text-muted" text={qa.citation} />}</div>}</div>; })}</div>
    {card.user_questions?.map((item, i) => <section key={i} className="mt-3">
      <h3 className="font-semibold">{t('You asked')}</h3>
      <MarkdownContent compact text={item.question} />
    </section>)}
    {!conversation && <form className="mt-3 flex flex-wrap gap-2" onSubmit={event => { event.preventDefault(); if (draft.trim()) void respond('note'); }}>
      <input aria-label={t('Quick Reply')} className="min-w-0 grow basis-40 rounded-lg border border-line bg-bg px-3 text-fg" value={draft} onChange={event => setDraft(event.target.value)} placeholder={t('Quick Reply')} disabled={pending} />
      {checkin && <button type="button" className={button} disabled={pending || !draft.trim()} onClick={() => void respond('ask')}>{t('Ask (keep paused)')}</button>}
      <button type="submit" className={CARD_PRIMARY_BUTTON_CLASS} disabled={pending || !draft.trim()}>{checkin ? t('Steer & resume') : t('Send')}</button>
      {checkin && <span className="w-full text-xs text-muted">{t('Enter sends your reply and resumes review.')}</span>}
    </form>}
    {error && <p role="alert" className="mt-2 text-sm text-danger">{error}</p>}
    {/* Dismiss abandons the decision, so it sits alone at the far end from the buttons people use to move on. */}
    <div className="mt-3 flex flex-wrap items-center gap-2">
      {!checkin && <ActionCardAbandonButton label={t('Dismiss')} discardLabel={t('Discard and dismiss')} guard={!conversation && draft.trim() !== ''} disabled={pending} onAbandon={() => void respond('dismiss')} />}
      {!conversation && <div className="ms-auto flex flex-wrap items-center gap-2">
        <button type="button" className={button} onClick={() => navigate({ name: 'conversation', sessionId: row.id, from: 'priority' })}>{t('Open Session ↗')}</button>
        {onSkip && <button type="button" className={button} onClick={onSkip}>{t('Skip')}</button>}
      </div>}
    </div>
  </ActionCardShell>;
}

function imageName(image: DecisionImageRef) {
  return image.label || image.path.split(/[\\/]/).filter(Boolean).at(-1) || image.path;
}

function EvidenceImage({ image, other, card }: { image: DecisionImageRef; other?: DecisionImageRef; card: DecisionCard }) {
  const navigate = useUiStore(state => state.navigate);
  const selected = useUiStore(state => state.route.name === 'priority' ? state.route.image : undefined);
  const name = imageName(image);
  const artifact = card.artifacts?.find(a => a.artifact_id === image.artifact_id);
  const ready = artifact?.status === 'ready';
  const open = ready && selected?.decisionId === card.decision_id && selected.artifactId === artifact.artifact_id;
  const src = ready ? `/api/v1/sessions/${encodeURIComponent(card.session_id)}/decisions/${encodeURIComponent(card.decision_id)}/artifacts/${encodeURIComponent(artifact.artifact_id)}` : undefined;
  const show = (artifactId: string, natural: boolean, replace = false) =>
    navigate({ name: 'priority', image: { decisionId: card.decision_id, artifactId, natural } }, { replace });
  const close = () => navigate({ name: 'priority' }, { replace: true });
  const sibling = other && card.artifacts?.find(a => a.artifact_id === other.artifact_id && a.status === 'ready');
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const el = dialog.current;
    if (!el) return;
    if (!el.open) el.showModal();
    return () => { if (el.open) el.close(); };
  }, [open]);

  return <div className="min-w-0 break-words">
    {ready && <button type="button" className="block w-full cursor-zoom-in" onClick={() => show(artifact.artifact_id, false)}>
      <img className="mx-auto h-auto max-w-full" src={src} alt={name} width={artifact.width} height={artifact.height} />
    </button>}
    {open && <dialog ref={dialog} aria-label={name} className="m-auto rounded-lg bg-bg text-fg backdrop:bg-black/80"
      onCancel={event => { event.preventDefault(); close(); }}
      onKeyDown={event => event.stopPropagation()}
      onClick={event => { if (event.target === event.currentTarget) close(); }}>
      <div className="flex h-[90dvh] w-[92vw] flex-col">
        <div className="flex flex-wrap items-center gap-2 p-2">
          <span className="me-auto">{name}</span>
          {other && sibling && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => show(sibling.artifact_id, selected.natural, true)}>{imageName(other)}</button>}
          <button type="button" className={CARD_BUTTON_CLASS} onClick={() => show(artifact.artifact_id, !selected.natural, true)}>
            {selected.natural ? t('Fit to window') : t('Actual size')}
          </button>
          <button type="button" className={CARD_BUTTON_CLASS} onClick={close}>{t('Close')}</button>
        </div>
        <div className="min-h-0 grow overflow-auto overscroll-contain">
          <img className={selected.natural ? 'mx-auto max-w-none' : 'h-full w-full object-contain'} src={src} alt={name} />
        </div>
      </div>
    </dialog>}
    <p>{name}</p>
    {artifact?.status === 'pending' && <p className="text-sm text-muted">{t('Copying image…')}</p>}
    {artifact?.status === 'ready' && <p className="text-sm text-muted">{t('Image ready')}</p>}
    {artifact?.status === 'failed' && <p className="text-sm text-danger">
      {artifact.error ? tf('Image could not be copied: %s', artifact.error) : t('Image could not be copied')}
    </p>}
  </div>;
}
