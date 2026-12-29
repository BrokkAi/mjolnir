import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { markConversationRead } from '../../../api/client';
import {
  BOTTOM_BAND_PX,
  READ_RECEIPT_DELAY_MS,
  useConversationScroll,
  type ConversationScroll,
  type ConversationScrollOptions,
} from '../useConversationScroll';

vi.mock('../../../api/client', () => ({
  markConversationRead: vi.fn(async () => undefined),
}));

/**
 * The scroll engine is deliberately measurable without a real browser: a fixed
 * fake scroller plus a hand-run animation-frame queue drives every transition.
 */

let frameCallbacks = new Map<number, FrameRequestCallback>();
let nextFrameId = 0;

function runFrames() {
  const pending = [...frameCallbacks.values()];
  frameCallbacks.clear();
  act(() => {
    for (const callback of pending) callback(0);
  });
}

interface HarnessProps extends Partial<ConversationScrollOptions> {
  toolList?: boolean;
  apiRef: { current: ConversationScroll | null };
}

function Harness({ apiRef, toolList, ...options }: HarnessProps) {
  const scroll = useConversationScroll({
    sessionId: 's1',
    hasLoaded: true,
    contentVersion: 'v1',
    prependVersion: 0,
    historyEpoch: 0,
    latestSeq: 0,
    streaming: null,
    canMarkRead: false,
    ...options,
  });
  apiRef.current = scroll;
  return (
    <div data-testid="conversation-scroll" ref={scroll.scrollerRef} onScroll={scroll.onScroll}>
      <div data-testid="conversation-content" ref={scroll.contentRef}>
        <div data-feed-rows>
          {toolList ? (
            <div>
              <button>Hide earlier</button>
              <article data-tool-card data-testid="head-row" />
            </div>
          ) : <div data-testid="head-row" />}
          <div data-testid="streaming-row" ref={scroll.streamingRef} />
        </div>
      </div>
    </div>
  );
}

function installGeometry(element: HTMLElement, geometry: { scrollHeight: number; clientHeight: number }) {
  Object.defineProperty(element, 'scrollHeight', {
    configurable: true,
    get: () => geometry.scrollHeight,
  });
  Object.defineProperty(element, 'clientHeight', {
    configurable: true,
    get: () => geometry.clientHeight,
  });
}

function resizeEntry(target: Element, height: number): ResizeObserverEntry {
  return { target, contentRect: new DOMRect(0, 0, 0, height), borderBoxSize: [], contentBoxSize: [], devicePixelContentBoxSize: [] };
}

function stubRect(element: HTMLElement, top: number) {
  element.getBoundingClientRect = () =>
    ({
      top,
      bottom: top + 100,
      left: 0,
      right: 100,
      width: 100,
      height: 100,
      x: 0,
      y: top,
      toJSON: () => ({}),
    }) as DOMRect;
}

/** Let a test move the first row within the content, as rows landing above it do. */
function installHeadRow(): { top: number } {
  const head = { top: 0 };
  screen.getByTestId('head-row').getBoundingClientRect = () => ({ top: head.top }) as DOMRect;
  return head;
}

function scrollTo(element: HTMLElement, top: number) {
  element.scrollTop = top;
  fireEvent.scroll(element);
}

beforeEach(() => {
  frameCallbacks = new Map();
  nextFrameId = 0;
  vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => {
    nextFrameId += 1;
    frameCallbacks.set(nextFrameId, callback);
    return nextFrameId;
  });
  vi.stubGlobal('cancelAnimationFrame', (handle: number) => {
    frameCallbacks.delete(handle);
  });
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('useConversationScroll', () => {
  it('starts following and snaps to the end once the transcript has loaded', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const { rerender } = render(<Harness apiRef={apiRef} hasLoaded={false} />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, { scrollHeight: 1000, clientHeight: 500 });
    scroller.scrollTop = 0;

    rerender(<Harness apiRef={apiRef} hasLoaded />);
    runFrames();

    expect(apiRef.current?.mode).toBe('following');
    expect(apiRef.current?.paused).toBe(false);
    expect(apiRef.current?.showJumpPill).toBe(false);
    expect(scroller.scrollTop).toBe(500);
  });

  it('detaches outside the 32px bottom band and re-attaches inside it', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    render(<Harness apiRef={apiRef} />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, { scrollHeight: 1000, clientHeight: 500 });
    scroller.scrollTop = 500;
    runFrames();
    expect(apiRef.current?.mode).toBe('following');

    act(() => scrollTo(scroller, 500 - BOTTOM_BAND_PX - 1));
    expect(apiRef.current?.mode).toBe('detached');
    expect(apiRef.current?.showJumpPill).toBe(true);

    act(() => scrollTo(scroller, 500 - BOTTOM_BAND_PX + 1));
    expect(apiRef.current?.mode).toBe('following');
    expect(apiRef.current?.showJumpPill).toBe(false);
  });

  it('releases follow immediately and never chases growth while detached', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const geometry = { scrollHeight: 1000, clientHeight: 500 };
    const { rerender } = render(<Harness apiRef={apiRef} contentVersion="v1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, geometry);
    scroller.scrollTop = 0;
    runFrames();
    expect(scroller.scrollTop).toBe(500);

    // A tap on a tool card header calls this before the card expands.
    act(() => apiRef.current?.releaseFollow());
    expect(apiRef.current?.mode).toBe('detached');

    geometry.scrollHeight = 1400;
    rerender(<Harness apiRef={apiRef} contentVersion="v2" />);
    runFrames();

    expect(scroller.scrollTop).toBe(500);
    expect(apiRef.current?.mode).toBe('detached');
    expect(apiRef.current?.hasNew).toBe(true);
    expect(apiRef.current?.showJumpPill).toBe(true);
  });

  it('pauses a selected hit even when detached, until follow is explicitly resumed', () => {
    let resizeCallback: ResizeObserverCallback | null = null;
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) { resizeCallback = cb; }
      observe() {}
      disconnect() {}
    }
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const geometry = { scrollHeight: 1000, clientHeight: 500 };
    const { rerender } = render(<Harness apiRef={apiRef} />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, geometry);
    runFrames();
    scrollTo(scroller, 100);
    expect(apiRef.current?.mode).toBe('detached');

    const pauseFollow = apiRef.current!.pauseFollow;
    act(() => {
      pauseFollow();
      // Selecting a hit can scroll into the bottom band before React renders.
      scrollTo(scroller, 490);
    });
    expect(apiRef.current?.pauseFollow).toBe(pauseFollow);
    expect(apiRef.current?.mode).toBe('following');
    expect(apiRef.current?.paused).toBe(true);
    expect(apiRef.current?.showJumpPill).toBe(true);

    // Expanding a row must not release the selected position either.
    act(() => apiRef.current?.releaseFollow());
    expect(apiRef.current?.paused).toBe(true);
    geometry.scrollHeight = 1400;
    rerender(<Harness apiRef={apiRef} contentVersion="v2" />);
    const content = screen.getByTestId('conversation-content');
    act(() => resizeCallback?.([resizeEntry(content, 1400)], {} as ResizeObserver));
    runFrames();
    expect(scroller.scrollTop).toBe(490);
    expect(apiRef.current?.hasNew).toBe(true);

    act(() => apiRef.current?.follow());
    expect(scroller.scrollTop).toBe(900);
    expect(apiRef.current?.paused).toBe(false);
    expect(apiRef.current?.hasNew).toBe(false);
    geometry.scrollHeight = 1500;
    rerender(<Harness apiRef={apiRef} contentVersion="v3" />);
    runFrames();
    expect(scroller.scrollTop).toBe(1000);
  });

  it('cancels a queued follow when selecting a hit', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    render(<Harness apiRef={apiRef} />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, { scrollHeight: 1000, clientHeight: 500 });
    act(() => apiRef.current?.pauseFollow());
    scroller.scrollTop = 100;
    runFrames();
    expect(scroller.scrollTop).toBe(100);
    expect(apiRef.current?.paused).toBe(true);
  });

  it('pauses follow for a streaming reply taller than the viewport, and the pill re-attaches it', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const geometry = { scrollHeight: 1000, clientHeight: 500 };
    const { rerender } = render(<Harness apiRef={apiRef} streaming="row-1" contentVersion="v1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    const row = screen.getByTestId('streaming-row');
    installGeometry(scroller, geometry);
    stubRect(scroller, 0);
    stubRect(row, -120);

    rerender(<Harness apiRef={apiRef} streaming="row-1" contentVersion="v2" />);
    runFrames();

    expect(apiRef.current?.mode).toBe('following');
    expect(apiRef.current?.paused).toBe(true);
    expect(apiRef.current?.showJumpPill).toBe(true);

    // While paused, growth must not pull the reader down.
    scroller.scrollTop = 200;
    geometry.scrollHeight = 1200;
    rerender(<Harness apiRef={apiRef} streaming="row-1" contentVersion="v3" />);
    runFrames();
    expect(scroller.scrollTop).toBe(200);

    // Tapping the pill is an explicit choice to follow this reply at the end.
    act(() => apiRef.current?.follow());
    expect(apiRef.current?.paused).toBe(false);
    expect(scroller.scrollTop).toBe(700);

    // The same reply keeps streaming: follow continues now that the reader asked.
    geometry.scrollHeight = 1400;
    rerender(<Harness apiRef={apiRef} streaming="row-1" contentVersion="v4" />);
    runFrames();
    expect(scroller.scrollTop).toBe(900);
    expect(apiRef.current?.paused).toBe(false);

    // A new reply is new information and gets the tall-reply pause again.
    rerender(<Harness apiRef={apiRef} streaming="row-2" contentVersion="v5" />);
    runFrames();
    expect(apiRef.current?.paused).toBe(true);
  });

  it('compensates the viewport synchronously when earlier history is prepended, not on appends, replacements (even batched with a prepend) or a recreated cache', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const geometry = { scrollHeight: 1000, clientHeight: 500 };
    const { rerender } = render(<Harness apiRef={apiRef} prependVersion={0} contentVersion="v1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, geometry);
    const head = installHeadRow();
    scroller.scrollTop = 0;
    fireEvent.scroll(scroller);
    runFrames();
    expect(apiRef.current?.mode).toBe('detached');

    geometry.scrollHeight = 1400;
    head.top = 400;
    rerender(<Harness apiRef={apiRef} prependVersion={1} contentVersion="v1" />);

    expect(scroller.scrollTop).toBe(400);
    expect(apiRef.current?.mode).toBe('detached');

    // A refreshed history appends rows below the reader or replaces the
    // window; neither is a prepend, so the viewport stays where it is.
    geometry.scrollHeight = 1700;
    rerender(<Harness apiRef={apiRef} prependVersion={1} contentVersion="v2" />);
    expect(scroller.scrollTop).toBe(400);

    // A recreated cache restarts the count at zero: not a prepend either.
    geometry.scrollHeight = 900;
    head.top = 0;
    rerender(<Harness apiRef={apiRef} prependVersion={0} contentVersion="v3" />);
    expect(scroller.scrollTop).toBe(400);

    // An earlier page and a window replacement landing in one render: the
    // replaced window is not a prepend.
    geometry.scrollHeight = 1200;
    head.top = 200;
    rerender(<Harness apiRef={apiRef} prependVersion={1} historyEpoch={1} contentVersion="v4" />);
    expect(scroller.scrollTop).toBe(400);

    // A later earlier page within that window anchors again.
    geometry.scrollHeight = 1400;
    head.top = 400;
    rerender(<Harness apiRef={apiRef} prependVersion={2} historyEpoch={1} contentVersion="v4" />);
    expect(scroller.scrollTop).toBe(600);

    // An earlier page and new output below landing in one render: only the
    // rows above the reader move them, not the 350px that grew below.
    geometry.scrollHeight = 2000;
    head.top = 650;
    rerender(<Harness apiRef={apiRef} prependVersion={3} historyEpoch={1} contentVersion="v5" />);
    expect(scroller.scrollTop).toBe(850);
  });

  it('anchors the first visible tool when a prepend grows its list in place', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const { rerender } = render(<Harness apiRef={apiRef} toolList />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, { scrollHeight: 1400, clientHeight: 500 });
    const head = installHeadRow();
    head.top = 400;
    rerender(<Harness apiRef={apiRef} toolList prependVersion={1} />);
    expect(scroller.scrollTop).toBe(400);
  });

  it('anchors a prepend to where the reader is now when they scrolled while earlier history loaded', () => {
    const apiRef: { current: ConversationScroll | null } = { current: null };
    const geometry = { scrollHeight: 1000, clientHeight: 500 };
    const { rerender } = render(<Harness apiRef={apiRef} prependVersion={0} contentVersion="v1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    installGeometry(scroller, geometry);
    const head = installHeadRow();
    scrollTo(scroller, 0);
    runFrames();

    // The request is in flight; the reader scrolls on before it lands.
    scrollTo(scroller, 300);
    geometry.scrollHeight = 1400;
    head.top = 400;
    rerender(<Harness apiRef={apiRef} prependVersion={1} contentVersion="v1" />);

    expect(scroller.scrollTop).toBe(700); // 300 live + 400 prepended, not 0 + 400
  });

  it('re-checks end-follow and tall-reply pause when throttled DOM growth arrives after the rAF', () => {
    let resizeCallback: ResizeObserverCallback | null = null;
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        resizeCallback = cb;
      }
      observe() {}
      disconnect() {}
      unobserve() {}
    }
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);

    const apiRef: { current: ConversationScroll | null } = { current: null };
    const geometry = { scrollHeight: 800, clientHeight: 500 };
    const { rerender } = render(<Harness apiRef={apiRef} streaming="row-1" contentVersion="v1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    const row = screen.getByTestId('streaming-row');
    installGeometry(scroller, geometry);
    stubRect(scroller, 0);
    // Initial short streaming reply: top is inside viewport, so follow stays unpaused.
    stubRect(row, 200);
    runFrames();
    expect(apiRef.current?.paused).toBe(false);

    // A pane takes space below an unchanged reply. Keep its end visible
    // even though the first line is now above the viewport.
    geometry.clientHeight = 200;
    stubRect(row, -100);
    act(() => resizeCallback?.([resizeEntry(scroller, 200)], {} as ResizeObserver));
    runFrames();
    expect(scroller.scrollTop).toBe(600);
    expect(apiRef.current?.paused).toBe(false);
    geometry.clientHeight = 500;
    stubRect(row, 200);
    act(() => resizeCallback?.([resizeEntry(scroller, 500)], {} as ResizeObserver));

    // Content version bumps before the 100ms Markdown throttle commits; rAF runs on the short DOM.
    rerender(<Harness apiRef={apiRef} streaming="row-1" contentVersion="v2" />);
    runFrames();
    expect(apiRef.current?.paused).toBe(false);

    // 100ms later, throttled Markdown renders tall content and ResizeObserver fires.
    geometry.scrollHeight = 2000;
    stubRect(row, -600);
    act(() => {
      resizeCallback?.(
        [resizeEntry(screen.getByTestId('conversation-content'), 2000)],
        {} as ResizeObserver,
      );
    });
    runFrames();

    expect(apiRef.current?.mode).toBe('following');
    expect(apiRef.current?.paused).toBe(true);
    expect(apiRef.current?.showJumpPill).toBe(true);
    expect(scroller.scrollTop).toBe(900);
  });

  it('waits for the scroller and follows viewport changes only while attached', () => {
    const observed: Element[] = [];
    let resizeCallback: ResizeObserverCallback;
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) { resizeCallback = cb; }
      observe(element: Element) {
        observed.push(element);
      }
      disconnect() {}
      unobserve() {}
    }
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);

    const apiRef: { current: ConversationScroll | null } = { current: null };
    function Gated({ mounted }: { mounted: boolean }) {
      const scroll = useConversationScroll({
        sessionId: 's1',
        enabled: mounted,
        hasLoaded: true,
        contentVersion: 'v1',
        prependVersion: 0,
    historyEpoch: 0,
        latestSeq: 0,
        streaming: null,
        canMarkRead: false,
      });
      apiRef.current = scroll;
      if (!mounted) return <p>Loading session details…</p>;
      return (
        <div data-testid="conversation-scroll" ref={scroll.scrollerRef} onScroll={scroll.onScroll}>
          <div data-testid="conversation-content" ref={scroll.contentRef} />
        </div>
      );
    }

    const { rerender } = render(<Gated mounted={false} />);
    runFrames();
    expect(observed).toHaveLength(0);

    rerender(<Gated mounted />);
    const scroller = screen.getByTestId('conversation-scroll');
    const geometry = { scrollHeight: 1000, clientHeight: 500 };
    installGeometry(scroller, geometry);
    scroller.scrollTop = 0;
    runFrames();

    expect(scroller.scrollTop).toBe(500);
    expect(observed).toEqual([screen.getByTestId('conversation-content'), scroller]);

    const resize = (height: number) => {
      geometry.clientHeight = height;
      act(() => resizeCallback([resizeEntry(scroller, height)], {} as ResizeObserver));
      runFrames();
    };
    resize(300);
    expect(scroller.scrollTop).toBe(700);
    scrollTo(scroller, 100);
    resize(250);
    expect(scroller.scrollTop).toBe(100);
  });

  describe('read receipts', () => {
    let visibility: DocumentVisibilityState;
    let focused: boolean;

    beforeEach(() => {
      vi.useFakeTimers();
      vi.mocked(markConversationRead).mockClear();
      visibility = 'visible';
      focused = true;
      Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility });
      vi.spyOn(document, 'hasFocus').mockImplementation(() => focused);
    });

    afterEach(() => {
      vi.useRealTimers();
      vi.restoreAllMocks();
      Reflect.deleteProperty(document, 'visibilityState');
    });

    const settle = () => act(() => void vi.advanceTimersByTime(READ_RECEIPT_DELAY_MS + 1));

    it('sends one receipt for the latest sequence while the page is visible and focused', () => {
      const apiRef: { current: ConversationScroll | null } = { current: null };
      render(<Harness apiRef={apiRef} canMarkRead latestSeq={5} />);
      settle();
      expect(markConversationRead).toHaveBeenCalledExactlyOnceWith('s1', 5);
    });

    it('holds receipts while paused and sends the latest after explicit follow', () => {
      const apiRef: { current: ConversationScroll | null } = { current: null };
      const { rerender } = render(<Harness apiRef={apiRef} canMarkRead latestSeq={5} />);
      act(() => apiRef.current?.pauseFollow());
      rerender(<Harness apiRef={apiRef} canMarkRead latestSeq={6} contentVersion="v2" />);
      settle();
      expect(markConversationRead).not.toHaveBeenCalled();
      act(() => apiRef.current?.follow());
      settle();
      expect(markConversationRead).toHaveBeenCalledExactlyOnceWith('s1', 6);
    });

    it('detaches a tall-reply pause on disclosure and resumes receipts on returning to the bottom', () => {
      const apiRef: { current: ConversationScroll | null } = { current: null };
      render(<Harness apiRef={apiRef} canMarkRead latestSeq={5} streaming="row-1" />);
      const scroller = screen.getByTestId('conversation-scroll');
      installGeometry(scroller, { scrollHeight: 1000, clientHeight: 500 });
      stubRect(scroller, 0);
      stubRect(screen.getByTestId('streaming-row'), -120);
      act(() => vi.advanceTimersByTime(16));
      expect(apiRef.current?.paused).toBe(true);
      settle();
      expect(markConversationRead).not.toHaveBeenCalled();

      act(() => apiRef.current?.releaseFollow());
      expect(apiRef.current?.mode).toBe('detached');
      expect(apiRef.current?.paused).toBe(false);
      settle();
      expect(markConversationRead).not.toHaveBeenCalled();

      scrollTo(scroller, 500);
      expect(apiRef.current?.mode).toBe('following');
      settle();
      expect(markConversationRead).toHaveBeenCalledExactlyOnceWith('s1', 5);
    });

    it('sends nothing while the page is hidden or unfocused, and sends when the person returns', () => {
      const apiRef: { current: ConversationScroll | null } = { current: null };
      visibility = 'hidden';
      render(<Harness apiRef={apiRef} canMarkRead latestSeq={5} />);
      settle();
      expect(markConversationRead).not.toHaveBeenCalled();

      // Visible again but the window is not focused.
      visibility = 'visible';
      focused = false;
      act(() => void document.dispatchEvent(new Event('visibilitychange')));
      settle();
      expect(markConversationRead).not.toHaveBeenCalled();

      focused = true;
      act(() => void window.dispatchEvent(new Event('focus')));
      settle();
      expect(markConversationRead).toHaveBeenCalledExactlyOnceWith('s1', 5);
    });

    it('drops a receipt whose page went inactive after it was scheduled', () => {
      const apiRef: { current: ConversationScroll | null } = { current: null };
      render(<Harness apiRef={apiRef} canMarkRead latestSeq={5} />);
      // The tab is hidden without an event reaching the hook before the timer fires.
      visibility = 'hidden';
      settle();
      expect(markConversationRead).not.toHaveBeenCalled();
    });

    it('retries the same sequence on the next return to the page after a failed receipt', async () => {
      const apiRef: { current: ConversationScroll | null } = { current: null };
      vi.mocked(markConversationRead).mockRejectedValueOnce(new Error('offline'));
      render(<Harness apiRef={apiRef} canMarkRead latestSeq={5} />);
      await act(async () => void vi.advanceTimersByTime(READ_RECEIPT_DELAY_MS + 1));
      expect(markConversationRead).toHaveBeenCalledExactlyOnceWith('s1', 5);

      visibility = 'hidden';
      act(() => void document.dispatchEvent(new Event('visibilitychange')));
      visibility = 'visible';
      act(() => void document.dispatchEvent(new Event('visibilitychange')));
      await act(async () => void vi.advanceTimersByTime(READ_RECEIPT_DELAY_MS + 1));

      expect(markConversationRead).toHaveBeenCalledTimes(2);
      expect(markConversationRead).toHaveBeenLastCalledWith('s1', 5);
    });
  });
});
