import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { ArrowDown, ChevronDown, Clock, LoaderCircle, MessageCircleQuestion } from 'lucide-react';
import { MarkdownContent } from '../../components/MarkdownContent';
import type { DecisionCard, HistoryEntry, ViewerSession } from '../../api/types';
import { DecisionCardItem } from '../notifications/DecisionCardItem';
import {
  entryKey,
  visibleOlderItems,
  type CachedTranscript,
  type PendingLocalPrompt,
} from '../../stores/useTranscriptStore';
import { pendingLocalPrompts } from './conversationData';
import type { ConversationScroll } from './useConversationScroll';
import { ToolDetailBody, useToolDetail } from './ToolCard';
import { TranscriptRow } from './TranscriptRow';
import { TranscriptDayProvider, TranscriptTimestamp } from './TranscriptTimestamp';
import { t, tc, tf, tn } from '../../l10n';

/**
 * The single transcript scroller. Nothing here positions itself with inline
 * styles or `scrollIntoView`; the scroll engine owns every correction, so a
 * streamed packet, an expanding card, and a history prepend all take the same
 * deliberate path.
 */

export interface TranscriptFeedProps {
  sessionId: string;
  cached: CachedTranscript;
  scroll: ConversationScroll;
  /** Key of the assistant reply still being written, if any. */
  streamingKey: string | null;
  onLoadEarlier: () => void;
  /** The viewed session's detail row; the inline Decision Cards need it. */
  session?: ViewerSession;
  /** Open Decision Cards of this session, oldest first. */
  openDecisionCards?: readonly DecisionCard[];
}

const NO_CARDS: readonly DecisionCard[] = [];
const CARD_CLOCK_MS = 30_000;

const HISTORY_ROLE_LABEL: Record<string, () => string> = {
  User: () => t('You'),
  user: () => t('You'),
  Agent: () => t('Assistant'),
  agent: () => t('Assistant'),
  Message: () => t('Message'),
  message: () => t('Message'),
  Thought: () => t('Thinking'),
  thought: () => t('Thinking'),
  Tool: () => t('Tool'),
  tool: () => t('Tool'),
  Plan: () => t('Plan'),
  plan: () => t('Plan'),
  PlanProposal: () => t('Plan proposal'),
  plan_proposal: () => t('Plan proposal'),
  System: () => t('System'),
  system: () => t('System'),
};

function historyRoleLabel(item: HistoryEntry): string {
  return item.label || HISTORY_ROLE_LABEL[item.role]?.() || item.role;
}

interface HistoryRowProps {
  item: HistoryEntry;
  sessionId: string;
  /** Runs just before the full detail opens, so follow is released first. */
  onBeforeExpand: () => void;
}

function HistoryRow({ item, sessionId, onBeforeExpand }: HistoryRowProps) {
  const assistant = item.role === 'Agent' || item.role === 'agent';
  const message = item.role === 'Message' || item.role === 'message';
  const [detailOpen, setDetailOpen] = useState(false);
  // History entries carry no update sequence; their detail does not change.
  const { detail, loading, error, retry } = useToolDetail(
    sessionId,
    item.stable_id,
    '',
    !message && detailOpen && Boolean(item.tool_detail_trimmed),
  );
  if (message) {
    return (
      <article className="overflow-hidden rounded-lg border border-line/60 bg-surface/60 [overflow-anchor:none]" data-testid="message-receipt">
        <button
          type="button"
          aria-expanded={detailOpen}
          onClick={() => {
            if (!detailOpen) onBeforeExpand();
            setDetailOpen(!detailOpen);
          }}
          className="flex min-h-9 w-full items-center gap-2 px-2.5 py-1.5 text-left text-[12px] text-muted hover:text-fg"
        >
          <span aria-hidden className="shrink-0 text-accent">←</span>
          <span className={`min-w-0 flex-1 font-medium text-fg ${detailOpen ? 'whitespace-normal break-words' : 'truncate'}`}>
            {historyRoleLabel(item)}
          </span>
          <TranscriptTimestamp ms={item.recorded_at_ms} />
          <ChevronDown aria-hidden className={`size-3.5 shrink-0 transition-transform ${detailOpen ? 'rotate-180' : ''}`} />
        </button>
        {detailOpen && (
          <div className="border-t border-line/60 px-3 py-2 [overflow-anchor:none]">
            <MarkdownContent text={item.text} compact />
          </div>
        )}
      </article>
    );
  }
  return (
    <article className="rounded-lg border border-line/60 bg-surface/50 px-3 py-2">
      <header className="mb-1 flex items-center gap-2 text-[10.5px] text-muted">
        <span className="font-medium">{historyRoleLabel(item)}</span>
        {item.tool_detail_trimmed && (
          <button
            type="button"
            aria-expanded={detailOpen}
            onClick={() => {
              if (!detailOpen) onBeforeExpand();
              setDetailOpen(open => !open);
            }}
            className="min-h-6 rounded bg-raised px-1.5 py-0.5 text-fg hover:bg-line/60"
          >
            {detailOpen ? t('Hide detail') : t('Full detail')}
          </button>
        )}
        <TranscriptTimestamp ms={item.recorded_at_ms} className="ml-auto tabular-nums" />
      </header>
      {assistant ? (
        <MarkdownContent text={item.text} compact />
      ) : (
        <p className="whitespace-pre-wrap break-words text-[13px] leading-relaxed text-fg">{item.text}</p>
      )}
      {detailOpen && item.tool_detail_trimmed && (
        <div className="mt-2 space-y-2 border-t border-line pt-2 text-[13px] [overflow-anchor:none]" data-testid="history-detail">
          {loading && (
            <p className="flex items-center gap-2 text-xs text-muted" role="status">
              <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
              {t('Loading full tool output…')}
            </p>
          )}
          {error && (
            <div className="rounded-md border border-danger/40 bg-danger/10 p-2">
              <p role="alert" className="text-[12px] text-danger">
                {tf('Could not load the full tool output: %s', error)}
              </p>
              <button
                type="button"
                onClick={retry}
                className="mt-1 rounded border border-line bg-surface px-2 py-1 text-[12px] text-fg"
              >
                {t('Try again')}
              </button>
            </div>
          )}
          {detail && <ToolDetailBody detail={detail} />}
        </div>
      )}
    </article>
  );
}

function PendingPromptRow({ prompt }: { prompt: PendingLocalPrompt }) {
  return (
    <div className="flex justify-end py-1" data-testid="pending-prompt">
      <article className="max-w-[85%] min-w-0 rounded-2xl rounded-br-sm border border-line border-r-2 border-r-accent/40 bg-raised/70 px-3 py-2 opacity-90">
        <header className="mb-0.5 flex items-center justify-end gap-1.5 text-[10.5px] text-muted">
          <Clock className="size-3" aria-hidden />
          <span className="font-medium">{t('Sending…')}</span>
        </header>
        <p className="whitespace-pre-wrap break-words text-[13.5px] leading-relaxed text-fg">{prompt.text}</p>
      </article>
    </div>
  );
}

function EmptyFeed() {
  return (
    <div className="flex flex-col items-center gap-2 px-4 py-16 text-center text-sm text-muted">
      <p>{t('No messages yet. The first message will appear here.')}</p>
    </div>
  );
}

export function TranscriptFeed(props: TranscriptFeedProps) {
  return <TranscriptDayProvider><TranscriptFeedContent {...props} /></TranscriptDayProvider>;
}

/**
 * Which open cards are inside the scroller's viewport. `key` names the card
 * set the report is for, so nothing is claimed (and no jump pill flashes)
 * until the observer has reported for the cards now on screen.
 */
interface CardVisibility {
  key: string;
  visible: ReadonlySet<string>;
}

function TranscriptFeedContent({
  sessionId, cached, scroll, streamingKey, onLoadEarlier, session, openDecisionCards = NO_CARDS,
}: TranscriptFeedProps) {
  const entries = cached.orderedIds
    .map(id => cached.entriesById[id])
    .filter((entry): entry is NonNullable<typeof entry> => Boolean(entry));
  const older = visibleOlderItems(cached);
  const pending = pendingLocalPrompts(cached);
  const earlierSlot = cached.hasMoreHistory || cached.loadingOlder;

  // Each open card renders exactly once: under the first row that names it, or
  // at the bottom when no rendered row does (collapsed streak, older history,
  // a legacy check-in). A repeated `decision_id` never duplicates a card.
  const cards = session ? openDecisionCards : NO_CARDS;
  const { cardsAfterRow, bottomCards } = useMemo(() => {
    const byId = new Map(cards.map(card => [card.decision_id, card]));
    const after = new Map<string, DecisionCard>();
    const claimed = new Set<string>();
    for (const entry of entries) {
      const id = entry.decision_id;
      const card = id ? byId.get(id) : undefined;
      if (!id || !card || claimed.has(id)) continue;
      claimed.add(id);
      after.set(entryKey(entry), card);
    }
    return { cardsAfterRow: after, bottomCards: cards.filter(card => !claimed.has(card.decision_id)) };
    // `entries` is rebuilt each render; `cached` is what changes it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cards, cached.orderedIds, cached.entriesById]);

  const placementKey = useMemo(() => {
    const anchored = [...cardsAfterRow].map(([key, card]) => `${card.decision_id}@${key}`);
    return [sessionId, ...anchored, ...bottomCards.map(card => `${card.decision_id}@end`)].join('|');
  }, [sessionId, cardsAfterRow, bottomCards]);

  // Moving a live card from the bottom fallback to its newly arrived
  // `propose_decision` anchor reorders its existing DOM node via `insertBefore`,
  // which blurs focused descendants in real browsers. Capture the focused
  // descendant before commit and restore focus synchronously before paint.
  const prevPlacementRef = useRef({ sessionId, key: placementKey });
  const restoreFocusRef = useRef<HTMLElement | null>(null);
  if (
    prevPlacementRef.current.sessionId === sessionId &&
    prevPlacementRef.current.key !== placementKey &&
    typeof document !== 'undefined'
  ) {
    const active = document.activeElement;
    const wrapper = active instanceof HTMLElement
      ? active.closest<HTMLElement>('[data-testid="inline-decision-card"]')
      : null;
    const focusedCardId = wrapper?.dataset.decisionId;
    if (active instanceof HTMLElement && focusedCardId && cards.some(card => card.decision_id === focusedCardId)) {
      restoreFocusRef.current = active;
    }
  }
  useLayoutEffect(() => {
    prevPlacementRef.current = { sessionId, key: placementKey };
    const target = restoreFocusRef.current;
    restoreFocusRef.current = null;
    if (!target || !target.isConnected) return;
    // If anchoring moved the focused control outside the scroller's viewport,
    // bring it back into view through the scroll engine (never scrollIntoView).
    const scroller = scroll.scrollerRef.current;
    if (scroller) {
      const targetRect = target.getBoundingClientRect();
      const scrollerRect = scroller.getBoundingClientRect();
      if (
        scrollerRect.height > 0 &&
        (targetRect.bottom <= scrollerRect.top || targetRect.top >= scrollerRect.bottom)
      ) {
        scroll.scrollToElement(target);
      }
    }
    if (document.activeElement !== target) {
      target.focus({ preventScroll: true });
    }
  }, [sessionId, placementKey, scroll.scrollerRef, scroll.scrollToElement]);

  // Relative ages stay fresh only while a card is on screen.
  const [now, setNow] = useState(() => Date.now());
  const hasCards = cards.length > 0;
  useEffect(() => {
    if (!hasCards) return;
    setNow(Date.now());
    const timer = setInterval(() => setNow(Date.now()), CARD_CLOCK_MS);
    return () => clearInterval(timer);
  }, [hasCards]);

  const [visibility, setVisibility] = useState<CardVisibility>({ key: '', visible: new Set() });
  useEffect(() => {
    const scroller = scroll.scrollerRef.current;
    if (!hasCards || !scroller || typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(records => {
      setVisibility(current => {
        const visible = new Set(current.key === placementKey ? current.visible : []);
        for (const record of records) {
          const id = (record.target as HTMLElement).dataset.decisionId;
          if (!id) continue;
          if (record.isIntersecting) visible.add(id);
          else visible.delete(id);
        }
        return { key: placementKey, visible };
      });
    }, { root: scroller });
    for (const element of scroller.querySelectorAll('[data-testid="inline-decision-card"]')) observer.observe(element);
    return () => observer.disconnect();
  }, [hasCards, placementKey, scroll.scrollerRef]);

  const hasObserved = visibility.key === placementKey;
  const anyVisible = cards.some(card => visibility.visible.has(card.decision_id));
  const showDecisionPill = hasCards && hasObserved && !anyVisible;

  const jumpToDecision = () => {
    const scroller = scroll.scrollerRef.current;
    const first = cards[0];
    if (!scroller || !first) return;
    const wrapper = [...scroller.querySelectorAll<HTMLElement>('[data-testid="inline-decision-card"]')]
      .find(element => element.dataset.decisionId === first.decision_id);
    if (!wrapper) return;
    scroll.scrollToElement(wrapper);
    wrapper.querySelector('article')?.focus({ preventScroll: true });
  };

  const renderCard = (card: DecisionCard) => session && (
    <div key={`decision:${card.decision_id}`} data-testid="inline-decision-card" data-decision-id={card.decision_id}>
      <DecisionCardItem card={card} row={session} now={now} embedded onBeforeExpand={scroll.releaseFollow} />
    </div>
  );

  // Build one flat sibling array so a card moving from the bottom fallback to
  // its arriving `propose_decision` row reconciles by key instead of unmounting
  // (keeping local Q&A disclosures and DOM focus intact).
  const transcriptItems: ReactNode[] = [];
  for (const entry of entries) {
    const key = entryKey(entry);
    const isStreaming = key === streamingKey;
    transcriptItems.push(
      <TranscriptRow
        key={key}
        entry={entry}
        sessionId={sessionId}
        isStreaming={isStreaming}
        onBeforeExpand={scroll.releaseFollow}
        streamingRef={isStreaming ? scroll.streamingRef : undefined}
      />,
    );
    const anchored = cardsAfterRow.get(key);
    if (anchored) {
      const node = renderCard(anchored);
      if (node) transcriptItems.push(node);
    }
  }
  for (const card of bottomCards) {
    const node = renderCard(card);
    if (node) transcriptItems.push(node);
  }
  for (const prompt of pending) {
    transcriptItems.push(<PendingPromptRow key={`pending:${prompt.commandId}`} prompt={prompt} />);
  }

  return (
    <div className="relative flex min-h-0 flex-1 flex-col">
      <div
        ref={scroll.scrollerRef}
        onScroll={scroll.onScroll}
        className="flex-1 min-h-0 min-w-px overflow-y-auto overscroll-contain [overflow-anchor:none]"
        data-testid="conversation-scroll"
      >
        <div ref={scroll.contentRef} className="mx-auto w-full max-w-3xl px-3 pb-6 pt-1 md:px-5">
          {earlierSlot && (
            <div
              className="flex h-12 min-h-12 shrink-0 items-center justify-center"
              data-testid="load-earlier-slot"
            >
              <button
                type="button"
                onClick={() => {
                  // Reading earlier messages is not following the end.
                  scroll.releaseFollow();
                  onLoadEarlier();
                }}
                disabled={cached.loadingOlder}
                className="inline-flex min-h-8 items-center gap-2 rounded-full border border-line bg-surface px-3 py-1 text-xs font-medium text-muted hover:text-fg disabled:opacity-60"
              >
                {cached.loadingOlder && <LoaderCircle className="size-3 animate-spin" aria-hidden />}
                {cached.loadingOlder ? t('Loading earlier messages…') : t('Load earlier messages')}
              </button>
            </div>
          )}
          {older.length > 0 && (
            <section aria-label={t('Earlier messages')} className="mb-2 flex flex-col gap-2 border-b border-line/60 pb-2">
              {older.map(item => (
                <HistoryRow
                  key={item.stable_id}
                  item={item}
                  sessionId={sessionId}
                  onBeforeExpand={scroll.releaseFollow}
                />
              ))}
            </section>
          )}
          <div className="flex flex-col gap-2" data-testid="transcript-rows">
            {transcriptItems}
          </div>
          {entries.length === 0 && pending.length === 0 && older.length === 0 && !hasCards && !cached.loading && <EmptyFeed />}
        </div>
      </div>
      {(scroll.showJumpPill || showDecisionPill) && (
        <div className="pointer-events-none absolute inset-x-0 bottom-3 z-10 flex flex-wrap items-center justify-center gap-2 px-3">
          {showDecisionPill && (
            <button
              type="button"
              onClick={jumpToDecision}
              className={`pointer-events-auto inline-flex min-h-9 items-center gap-2 rounded-full border px-3 py-1.5 text-xs font-semibold shadow-lg ${cards.some(card => card.kind === 'review_checkin') ? 'border-warn bg-warn text-bg' : 'border-accent bg-accent text-accent-fg'}`}
              data-testid="jump-to-decision"
            >
              <MessageCircleQuestion className="size-3.5" aria-hidden />
              <span>{tn(cards.length, '%d decision waiting · Jump', '%d decisions waiting · Jump', cards.length)}</span>
            </button>
          )}
          {scroll.showJumpPill && <button
            type="button"
            onClick={scroll.follow}
            className="pointer-events-auto inline-flex min-h-9 items-center gap-2 rounded-full border border-line bg-raised/95 px-3 py-1.5 text-xs font-medium text-fg shadow-lg backdrop-blur"
            data-testid="jump-to-bottom"
          >
            {scroll.streaming ? (
              <LoaderCircle className="size-3.5 animate-spin text-accent" aria-hidden />
            ) : (
              <ArrowDown className="size-3.5 text-accent" aria-hidden />
            )}
            <span>{t('Jump to bottom')}</span>
            {scroll.streaming ? (
              <span className="rounded-full bg-accent/15 px-1.5 py-0.5 text-[10px] text-accent">{t('Streaming')}</span>
            ) : scroll.hasNew ? (
              <span className="rounded-full bg-accent px-1.5 py-0.5 text-[10px] font-semibold text-accent-fg">{tc('new messages', 'New')}</span>
            ) : scroll.paused ? (
              <span className="rounded-full bg-raised px-1.5 py-0.5 text-[10px] text-muted">{t('Reading')}</span>
            ) : null}
          </button>}
        </div>
      )}
    </div>
  );
}
