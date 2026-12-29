import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { markConversationRead } from '../../api/client';

/**
 * The end-follow state machine.
 *
 * The browser's own scroll anchoring is disabled on the scroller
 * (`overflow-anchor: none`), so every correction happens here, synchronously,
 * in a layout effect. The conversation is either following the end or detached;
 * while following, auto-scroll can additionally be paused to keep a tall
 * streaming reply or a selected transcript hit readable.
 *
 * Nothing in this hook touches the transcript store: it only measures the
 * scroller and moves it, which is what makes the state transitions testable
 * with a plain fixed-size fake element.
 */

/** Inside this distance from the end the reader counts as following. */
export const BOTTOM_BAND_PX = 32;
/** A read receipt waits for scrolling to settle before it is sent. */
export const READ_RECEIPT_DELAY_MS = 500;
/** Streaming Markdown re-renders at most this often. */
export const STREAM_MARKDOWN_INTERVAL_MS = 100;

export type FollowMode = 'following' | 'detached';

/** Where `node` sits in `content`; scrolling does not change it. */
function offsetIn(content: Element, node: Element): number {
  return node.getBoundingClientRect().top - content.getBoundingClientRect().top;
}

export interface ConversationScrollOptions {
  sessionId: string;
  /** The transcript has loaded at least once, so the initial snap may happen. */
  hasLoaded: boolean;
  /** Changes whenever the rendered transcript may have grown. */
  contentVersion: string;
  /**
   * The transcript's `olderPrepends`: it increases only when loading earlier
   * messages adds rows above the rendered ones.
   */
  prependVersion: number;
  /**
   * The transcript's `historyEpoch`: it advances whenever the stored-history
   * window is replaced, which is never a prepend even if it lands together
   * with one.
   */
  historyEpoch: number;
  /** Newest transcript sequence, for the read receipt. */
  latestSeq: number;
  /** Key of the assistant reply still being written, or `null`. */
  streaming: string | null;
  /** A read receipt is allowed (`capabilities.open` and not transitioning). */
  canMarkRead: boolean;
  enabled?: boolean;
}

export interface ConversationScroll {
  scrollerRef: React.RefObject<HTMLDivElement | null>;
  /** Attached to the inner content wrapper so delayed layout growth (such as throttled streaming Markdown commits) triggers follow checks. */
  contentRef: React.RefObject<HTMLDivElement | null>;
  /** Attached to the streaming assistant row, for the viewport-height pause. */
  streamingRef: React.RefObject<HTMLDivElement | null>;
  mode: FollowMode;
  /** Auto-follow is paused to keep the current reading position. */
  paused: boolean;
  /** Whether a reply is currently streaming. */
  streaming: boolean;
  /** Content arrived while the reader was away from the end. */
  hasNew: boolean;
  showJumpPill: boolean;
  releaseFollow: () => void;
  pauseFollow: () => void;
  follow: () => void;
  onScroll: () => void;
}

interface ScrollState {
  mode: FollowMode;
  paused: false | 'tall' | 'reading';
  hasNew: boolean;
}

const INITIAL_STATE: ScrollState = { mode: 'following', paused: false, hasNew: false };

/** A read receipt means "the person saw this": the page must be visible and focused. */
function isPageActive(): boolean {
  return document.visibilityState === 'visible' && document.hasFocus();
}

function distanceFromEnd(element: HTMLElement): number {
  return element.scrollHeight - element.scrollTop - element.clientHeight;
}

export function useConversationScroll(options: ConversationScrollOptions): ConversationScroll {
  const {
    sessionId,
    hasLoaded,
    contentVersion,
    prependVersion,
    historyEpoch,
    latestSeq,
    streaming,
    canMarkRead,
    enabled = true,
  } = options;

  const scrollerRef = useRef<HTMLDivElement | null>(null);
  const contentRef = useRef<HTMLDivElement | null>(null);
  const streamingRef = useRef<HTMLDivElement | null>(null);
  const [state, setState] = useState<ScrollState>(INITIAL_STATE);
  const stateRef = useRef(state);

  const update = useCallback((change: Partial<ScrollState>) => {
    const current = stateRef.current;
    const next = { ...current, ...change };
    if (next.mode === current.mode && next.paused === current.paused && next.hasNew === current.hasNew) return;
    stateRef.current = next;
    setState(next);
  }, []);

  const [pageActive, setPageActive] = useState(isPageActive);
  useEffect(() => {
    const sync = () => setPageActive(isPageActive());
    sync();
    document.addEventListener('visibilitychange', sync);
    window.addEventListener('focus', sync);
    window.addEventListener('blur', sync);
    return () => {
      document.removeEventListener('visibilitychange', sync);
      window.removeEventListener('focus', sync);
      window.removeEventListener('blur', sync);
    };
  }, []);

  const frame = useRef(0);
  const snappedSession = useRef<string | null>(null);
  const previousContent = useRef(contentVersion);
  const previousPrepends = useRef(prependVersion);
  const previousEpoch = useRef(historyEpoch);
  // The first rendered row and its offset in the content, for prepend anchoring.
  const headRow = useRef<{ node: Element; top: number } | null>(null);
  const lastMarkedSeq = useRef(0);
  /** The receipt request in flight; replaced on a session change so a stale answer is ignored. */
  const markingRef = useRef<{ seq: number } | null>(null);
  const streamingKeyRef = useRef(streaming);
  streamingKeyRef.current = streaming;
  /**
   * The reply for which the reader explicitly asked to follow the end again.
   * Choosing the pill must win over the tall-reply pause for that same reply,
   * or the pill could never be dismissed while text keeps arriving.
   */
  const tallPauseDismissedFor = useRef<string | null>(null);

  const scrollToEnd = useCallback(
    (skipTallPause: boolean) => {
      const element = scrollerRef.current;
      if (!element) return;
      element.scrollTop = Math.max(0, element.scrollHeight - element.clientHeight);
      if (skipTallPause) return;
      // A streaming reply taller than the viewport leaves its own top above the
      // scroller's top edge once the end is in view. Stop at the reply's top
      // edge and freeze auto-follow so the reply stays readable from line 1.
      const reply = streamingRef.current;
      if (!reply || typeof reply.getBoundingClientRect !== 'function') return;
      const replyTop = reply.getBoundingClientRect().top;
      const viewportTop = element.getBoundingClientRect().top;
      const overshoot = viewportTop - replyTop;
      if (overshoot >= 1) {
        element.scrollTop = Math.max(0, element.scrollTop - overshoot);
        update({ paused: 'tall', hasNew: false });
      }
    },
    [update],
  );

  /** At most one scroll-to-end per animation frame. */
  const scheduleFollow = useCallback(() => {
    if (frame.current) return;
    frame.current = requestAnimationFrame(() => {
      frame.current = 0;
      const current = stateRef.current;
      if (current.mode !== 'following' || current.paused) return;
      const key = streamingKeyRef.current;
      scrollToEnd(Boolean(key) && tallPauseDismissedFor.current === key);
    });
  }, [scrollToEnd]);

  const cancelScheduledFollow = useCallback(() => {
    if (!frame.current) return;
    cancelAnimationFrame(frame.current);
    frame.current = 0;
  }, []);

  /** Snap to the end and re-attach to it. */
  const follow = useCallback(() => {
    cancelScheduledFollow();
    tallPauseDismissedFor.current = streamingKeyRef.current;
    update({ mode: 'following', paused: false, hasNew: false });
    scrollToEnd(true);
  }, [cancelScheduledFollow, scrollToEnd, update]);

  /**
   * Detach immediately. Callers run this *before* a tapped disclosure expands,
   * so the growing card cannot pull the row the reader tapped off screen.
   */
  const releaseFollow = useCallback(() => {
    cancelScheduledFollow();
    if (stateRef.current.paused === 'reading') return;
    update({ mode: 'detached', paused: false });
  }, [cancelScheduledFollow, update]);

  /** Keep the selected transcript position until the reader explicitly follows again. */
  const pauseFollow = useCallback(() => {
    cancelScheduledFollow();
    update({ mode: 'following', paused: 'reading' });
  }, [cancelScheduledFollow, update]);

  const onScroll = useCallback(() => {
    const element = scrollerRef.current;
    if (!element) return;
    const distance = distanceFromEnd(element);
    const current = stateRef.current;
    if (distance > BOTTOM_BAND_PX) {
      if (current.paused) return;
      if (current.mode !== 'detached') update({ mode: 'detached', paused: false });
      return;
    }
    // Returning to the bottom band re-attaches a detached reader. A paused
    // follow stays paused until the pill is tapped: the engine's own scroll to
    // the end also lands in the band, so clearing the latch here would undo it.
    if (current.mode === 'detached') update({ mode: 'following', paused: false, hasNew: false });
  }, [update]);

  // A different reply means the old explicit choice no longer applies.
  useEffect(() => {
    if (tallPauseDismissedFor.current !== streaming) tallPauseDismissedFor.current = null;
  }, [streaming]);

  // A new conversation starts following, with a clean read-receipt frontier.
  useEffect(() => {
    snappedSession.current = null;
    previousContent.current = contentVersion;
    lastMarkedSeq.current = 0;
    markingRef.current = null;
    tallPauseDismissedFor.current = null;
    update({ ...INITIAL_STATE, hasNew: false });
    return cancelScheduledFollow;
    // `contentVersion` is only read to prime the growth comparison on switch.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId]);

  // Snap to the end exactly once, when the initial transcript arrives.
  useEffect(() => {
    if (!enabled || !hasLoaded || !scrollerRef.current || snappedSession.current === sessionId) return;
    snappedSession.current = sessionId;
    previousContent.current = contentVersion;
    scheduleFollow();
  }, [enabled, hasLoaded, sessionId, contentVersion, scheduleFollow]);

  // Growing content follows the end only while following and not paused.
  useEffect(() => {
    const grew = previousContent.current !== contentVersion;
    previousContent.current = contentVersion;
    if (!enabled || !hasLoaded || !grew) return;
    const current = stateRef.current;
    if (current.mode === 'following') {
      if (current.paused) {
        if (!current.hasNew) update({ hasNew: true });
      } else {
        scheduleFollow();
      }
    } else if (!current.hasNew) {
      update({ hasNew: true });
    }
  }, [enabled, hasLoaded, contentVersion, scheduleFollow, update]);

  // The end can move when delayed Markdown paints or when a pane takes
  // space from the transcript. Only content growth signals new messages.
  useEffect(() => {
    if (!enabled || !hasLoaded || typeof ResizeObserver === 'undefined') return;
    const content = contentRef.current;
    const scroller = scrollerRef.current;
    if (!content || !scroller) return;
    let contentHeight = content.getBoundingClientRect().height;
    const observer = new ResizeObserver(entries => {
      if (snappedSession.current !== sessionId) return;
      const nextHeight = entries.find(entry => entry.target === content)?.contentRect.height ?? contentHeight;
      const grew = nextHeight > contentHeight + 0.5;
      contentHeight = nextHeight;
      if (!grew && !entries.some(entry => entry.target === scroller)) return;
      const current = stateRef.current;
      if (current.mode !== 'following') return;
      if (current.paused) {
        if (grew && !current.hasNew) update({ hasNew: true });
      } else if (grew) {
        scheduleFollow();
      } else {
        // Resizing alone must not pause a reply that already fit.
        scrollToEnd(true);
      }
    });
    observer.observe(content);
    observer.observe(scroller);
    return () => observer.disconnect();
  }, [enabled, hasLoaded, sessionId, scheduleFollow, scrollToEnd, update]);

  // Prepend anchoring: the store reports earlier rows added above the
  // viewport. Only an increase within the same history window counts, so a
  // recreated cache (back at zero) or a replaced window never anchors. Earlier
  // rows land above the row that was first, and nothing else moves that row
  // (new output and refreshed stored pages land below it), so its shift is what
  // the reader is moved by, from wherever they have scrolled to, even when
  // other changes land in the same render. The layout effect runs synchronously
  // after the DOM commit and before paint, so the correction cannot be seen.
  useLayoutEffect(() => {
    const element = scrollerRef.current;
    const content = contentRef.current;
    // The first load of a session is snapped to the end, not anchored.
    const prepended =
      prependVersion > previousPrepends.current &&
      historyEpoch === previousEpoch.current &&
      snappedSession.current === sessionId;
    if (element && content) {
      const head = headRow.current;
      if (prepended && head?.node.isConnected) {
        element.scrollTop += offsetIn(content, head.node) - head.top;
      }
      const first = content.querySelector('[data-feed-rows] > *');
      // A prepend can grow the first tool list without moving its wrapper.
      const node = first?.querySelector(':scope > [data-tool-card]') ?? first;
      headRow.current = node ? { node, top: offsetIn(content, node) } : null;
    }
    previousPrepends.current = prependVersion;
    previousEpoch.current = historyEpoch;
  });

  // A read receipt is a courtesy, not a correctness path: debounce it while
  // following, and never send one for a session that cannot take one or while
  // the page is hidden or unfocused. Returning to the page re-runs this effect.
  useEffect(() => {
    if (!enabled || !canMarkRead || !hasLoaded || !pageActive) return;
    if (state.mode !== 'following' || state.paused) return;
    if (latestSeq <= lastMarkedSeq.current) return;
    const seq = latestSeq;
    const timer = setTimeout(() => {
      if (!isPageActive()) return;
      if (stateRef.current.mode !== 'following' || stateRef.current.paused) return;
      if (markingRef.current && markingRef.current.seq >= seq) return; // already on its way
      const attempt = { seq };
      markingRef.current = attempt;
      // The frontier moves only once the server has the receipt, so a failed
      // one is retried when the page is next active or the stream advances.
      markConversationRead(sessionId, seq)
        .then(() => {
          if (markingRef.current === attempt) lastMarkedSeq.current = Math.max(lastMarkedSeq.current, seq);
        })
        .catch(() => {
          // A receipt never blocks reading.
        })
        .finally(() => {
          if (markingRef.current === attempt) markingRef.current = null;
        });
    }, READ_RECEIPT_DELAY_MS);
    return () => clearTimeout(timer);
  }, [enabled, canMarkRead, hasLoaded, state.mode, state.paused, pageActive, latestSeq, sessionId]);

  return {
    scrollerRef,
    contentRef,
    streamingRef,
    mode: state.mode,
    paused: Boolean(state.paused),
    streaming: streaming !== null,
    hasNew: state.hasNew,
    showJumpPill: state.mode === 'detached' || Boolean(state.paused),
    releaseFollow,
    pauseFollow,
    follow,
    onScroll,
  };
}
