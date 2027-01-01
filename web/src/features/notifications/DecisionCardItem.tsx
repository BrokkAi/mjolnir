import { ActionCardAbandonButton, ActionCardBadge, ActionCardOption, ActionCardShell, CARD_BUTTON_CLASS, CARD_PRIMARY_BUTTON_CLASS } from '../../components/ActionCard';
import { newCommandId } from '../conversation/Composer';
import { useLayoutEffect, useRef, useState } from 'react';
import { sessionTitle } from '../../api/types';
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
  // An image opened from the card is local to it, so the route and history
  // stay as they are on every surface. Only a link to an image on Priority
  // (`#priority/decision:…`) opens it from the route.
  const [lightbox, setLightbox] = useState<ImageView | null>(null);
  const routeImage = useUiStore(state => !conversation && state.route.name === 'priority' ? state.route.image : undefined);
  const deepLinked = routeImage?.decisionId === card.decision_id ? routeImage : undefined;
  const view = lightbox ?? deepLinked ?? null;
  const viewed = view && readyArtifact(card, view.artifactId) ? imagePlace(card, view.artifactId) : undefined;
  const showView = (next: ImageView) => {
    if (lightbox || !deepLinked) setLightbox(next);
    else navigate({ name: 'priority', image: { decisionId: card.decision_id, ...next } }, { replace: true });
  };
  const closeView = () => {
    setLightbox(null);
    if (deepLinked) navigate({ name: 'priority' }, { replace: true });
  };
  const pending = Boolean(stored?.pending);
  const error = stored?.error ?? '';
  // The card may be gone or scrolled away; the toast still reaches the person.
  const reportFailure = (message: string) => {
    useUiStore.getState().pushToast('error', tf('Could not update the decision in %s: %s', sessionTitle(row), message));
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
      {showSession && <>{workspaceName && <span>{workspaceName}</span>} <span>{sessionTitle(row)}</span></>}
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
      </> : block.type === 'image' ? <EvidenceImage image={block} card={card} onOpen={setLightbox} />
        : <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <EvidenceImage image={block.left} card={card} onOpen={setLightbox} />
          <EvidenceImage image={block.right} card={card} onOpen={setLightbox} />
        </div>}
    </section>)}
    {view && viewed && <ImageLightbox card={card} view={view} {...viewed} onView={showView} onClose={closeView} />}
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

type ImageView = { artifactId: string; natural: boolean };

function readyArtifact(card: DecisionCard, artifactId: string | undefined) {
  return card.artifacts?.find(a => a.artifact_id === artifactId && a.status === 'ready');
}

function artifactSrc(card: DecisionCard, artifactId: string) {
  return `/api/v1/sessions/${encodeURIComponent(card.session_id)}/decisions/${encodeURIComponent(card.decision_id)}/artifacts/${encodeURIComponent(artifactId)}`;
}

/** The evidence image an artifact belongs to, and the other image of its pair. */
function imagePlace(card: DecisionCard, artifactId: string): { image: DecisionImageRef; other?: DecisionImageRef } | undefined {
  for (const block of card.evidence ?? []) {
    if (block.type === 'image' && block.artifact_id === artifactId) return { image: block };
    if (block.type !== 'image_pair') continue;
    if (block.left.artifact_id === artifactId) return { image: block.left, other: block.right };
    if (block.right.artifact_id === artifactId) return { image: block.right, other: block.left };
  }
  return undefined;
}

/**
 * The load state of one image source. It belongs to that source, so moving
 * to another image never shows the last one's failure. Retry mounts a new
 * element; the artifact route answers `no-store`, so the browser asks again.
 */
function useImageLoad(src: string) {
  const [state, setState] = useState({ src, attempt: 0, failed: false });
  const current = state.src === src ? state : { src, attempt: 0, failed: false };
  return {
    failed: current.failed,
    attempt: current.attempt,
    onError: () => setState({ ...current, failed: true }),
    retry: () => setState({ ...current, attempt: current.attempt + 1, failed: false }),
  };
}

function ImageLoadFailed({ onRetry }: { onRetry: () => void }) {
  return <div className="flex flex-wrap items-center gap-2">
    <p className="text-sm text-danger">{t('Image could not be loaded')}</p>
    <button type="button" className={CARD_BUTTON_CLASS} onClick={onRetry}>{t('Retry')}</button>
  </div>;
}

function ImageLightbox({ card, view, image, other, onView, onClose }: {
  card: DecisionCard; view: ImageView; image: DecisionImageRef; other?: DecisionImageRef; onView: (view: ImageView) => void; onClose: () => void;
}) {
  const name = imageName(image);
  const sibling = other && readyArtifact(card, other.artifact_id);
  const src = artifactSrc(card, view.artifactId);
  const load = useImageLoad(src);
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const el = dialog.current;
    if (!el) return;
    if (!el.open) el.showModal();
    return () => { if (el.open) el.close(); };
  }, []);
  return <dialog ref={dialog} aria-label={name} className="m-auto rounded-lg bg-bg text-fg backdrop:bg-black/80"
    onCancel={event => { event.preventDefault(); onClose(); }}
    onKeyDown={event => event.stopPropagation()}
    onClick={event => { if (event.target === event.currentTarget) onClose(); }}>
    <div className="flex h-[90dvh] w-[92vw] flex-col">
      <div className="flex flex-wrap items-center gap-2 p-2">
        <span className="me-auto">{name}</span>
        {other && sibling && <button type="button" className={CARD_BUTTON_CLASS} onClick={() => onView({ artifactId: sibling.artifact_id, natural: view.natural })}>{imageName(other)}</button>}
        <button type="button" className={CARD_BUTTON_CLASS} onClick={() => onView({ ...view, natural: !view.natural })}>
          {view.natural ? t('Fit to window') : t('Actual size')}
        </button>
        <button type="button" className={CARD_BUTTON_CLASS} onClick={onClose}>{t('Close')}</button>
      </div>
      <div tabIndex={0} className="min-h-0 grow overflow-auto overscroll-contain">
        {load.failed ? <div className="p-2"><ImageLoadFailed onRetry={load.retry} /></div>
          : <img key={load.attempt} className={view.natural ? 'mx-auto max-w-none' : 'h-full w-full object-contain'} src={src} alt={name} onError={load.onError} />}
      </div>
    </div>
  </dialog>;
}

function EvidenceImage({ image, card, onOpen }: { image: DecisionImageRef; card: DecisionCard; onOpen: (view: ImageView) => void }) {
  const name = imageName(image);
  const artifact = card.artifacts?.find(a => a.artifact_id === image.artifact_id);
  const ready = artifact?.status === 'ready';
  const load = useImageLoad(ready ? artifactSrc(card, artifact.artifact_id) : '');
  return <div className="min-w-0 break-words">
    {ready && !load.failed && <button type="button" className="block w-full cursor-zoom-in" onClick={() => onOpen({ artifactId: artifact.artifact_id, natural: false })}>
      <img key={load.attempt} loading="lazy" className="mx-auto h-auto max-w-full" src={artifactSrc(card, artifact.artifact_id)} alt={name} width={artifact.width} height={artifact.height} onError={load.onError} />
    </button>}
    <p>{name}</p>
    {artifact?.status === 'pending' && <p className="text-sm text-muted">{t('Copying image…')}</p>}
    {ready && !load.failed && <p className="text-sm text-muted">{t('Image ready')}</p>}
    {ready && load.failed && <ImageLoadFailed onRetry={load.retry} />}
    {artifact?.status === 'failed' && <p className="text-sm text-danger">
      {artifact.error ? tf('Image could not be copied: %s', artifact.error) : t('Image could not be copied')}
    </p>}
  </div>;
}
