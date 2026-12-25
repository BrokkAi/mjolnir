import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MIN_BACKOFF_MS, ViewerEventStream } from './events';
import { UnknownInternedReferenceError, type RuntimeCursor } from './types';

class TestEventSource {
  static instances: TestEventSource[] = [];
  readonly url: string;
  closed = false;
  private listeners = new Map<string, EventListener[]>();

  constructor(url: string) {
    this.url = url;
    TestEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: EventListener): void {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener]);
  }

  removeEventListener(type: string, listener: EventListener): void {
    this.listeners.set(type, (this.listeners.get(type) ?? []).filter(existing => existing !== listener));
  }

  close(): void {
    this.closed = true;
  }

  emit(type: string, data?: string): void {
    const event = data === undefined ? new Event(type) : new MessageEvent(type, { data });
    for (const listener of this.listeners.get(type) ?? []) listener(event);
  }
}

describe('ViewerEventStream.reconnectNow', () => {
  let cursor: RuntimeCursor | null;
  let visible: boolean;
  let online: boolean;
  let stream: ViewerEventStream;

  beforeEach(() => {
    vi.useFakeTimers();
    TestEventSource.instances = [];
    cursor = { incarnation: 'inc', sequence: 1 };
    visible = true;
    online = true;
    stream = new ViewerEventStream(
      { getCursor: () => cursor, onFrame: () => {}, onStatus: () => {} },
      {
        EventSource: TestEventSource as unknown as typeof EventSource,
        isVisible: () => visible,
        isOnline: () => online,
      },
    );
  });

  afterEach(() => {
    stream.stop();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it('closes an open source and immediately resumes from the latest cursor', () => {
    stream.start();
    const previous = TestEventSource.instances[0];
    cursor = { incarnation: 'inc', sequence: 9 };

    stream.reconnectNow();

    expect(previous.closed).toBe(true);
    expect(TestEventSource.instances).toHaveLength(2);
    expect(TestEventSource.instances[1].url).toContain('since=inc%3A9');
    previous.emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS * 2);
    expect(TestEventSource.instances).toHaveLength(2);
  });

  it('cancels an error backoff, resets it, and reconnects immediately', () => {
    stream.start();
    TestEventSource.instances[0].emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS - 1);

    stream.reconnectNow();

    expect(TestEventSource.instances).toHaveLength(2);
    vi.advanceTimersByTime(MIN_BACKOFF_MS * 2);
    expect(TestEventSource.instances).toHaveLength(2);
    TestEventSource.instances[1].emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS - 1);
    expect(TestEventSource.instances).toHaveLength(2);
    vi.advanceTimersByTime(1);
    expect(TestEventSource.instances).toHaveLength(3);
  });

  it('does nothing after stop', () => {
    stream.start();
    const previous = TestEventSource.instances[0];
    stream.stop();

    stream.reconnectNow();

    expect(previous.closed).toBe(true);
    expect(TestEventSource.instances).toHaveLength(1);
  });

  it('reconnects immediately while hidden so minimized desktop windows keep receiving alerts', () => {
    stream.start();
    const previous = TestEventSource.instances[0];
    visible = false;
    cursor = { incarnation: 'inc', sequence: 4 };

    stream.reconnectNow();
    expect(previous.closed).toBe(true);
    expect(TestEventSource.instances).toHaveLength(2);
    expect(TestEventSource.instances[1].url).toContain('since=inc%3A4');
  });

  it('closes the stale source and waits when offline', () => {
    stream.start();
    const previous = TestEventSource.instances[0];
    online = false;

    stream.reconnectNow();
    expect(previous.closed).toBe(true);
    expect(TestEventSource.instances).toHaveLength(1);

    online = true;
    window.dispatchEvent(new Event('online'));

    expect(TestEventSource.instances).toHaveLength(2);
    expect(TestEventSource.instances[1].url).toContain('since=inc%3A1');
  });

  it('keeps a snapshot requested while offline owed until the browser is online', () => {
    stream.start();
    online = false;
    window.dispatchEvent(new Event('offline'));

    // An event source opened offline may never report an error, so none is opened.
    stream.restartFresh();
    expect(TestEventSource.instances).toHaveLength(1);

    online = true;
    window.dispatchEvent(new Event('online'));

    expect(TestEventSource.instances).toHaveLength(2);
    expect(TestEventSource.instances[1].url).not.toContain('since=');
  });

  it('honors a hidden wake reconnect when connectivity returns', () => {
    vi.stubGlobal('mjDesktop', {});
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    stream = new ViewerEventStream(
      { getCursor: () => cursor, onFrame: () => {}, onStatus: () => {} },
      { EventSource: TestEventSource as unknown as typeof EventSource, isOnline: () => online },
    );
    stream.start();
    const previous = TestEventSource.instances[0];
    online = false;

    stream.reconnectNow();
    expect(previous.closed).toBe(true);
    expect(TestEventSource.instances).toHaveLength(1);

    online = true;
    window.dispatchEvent(new Event('online'));

    expect(TestEventSource.instances).toHaveLength(2);
    expect(TestEventSource.instances[1].url).toContain('since=inc%3A1');
    TestEventSource.instances[1].emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS);
    expect(TestEventSource.instances).toHaveLength(3);
  });

  it('keeps ordinary hidden-tab retries paused until the tab is visible', () => {
    stream.start();
    visible = false;
    TestEventSource.instances[0].emit('error');

    online = false;
    window.dispatchEvent(new Event('offline'));
    online = true;
    window.dispatchEvent(new Event('online'));
    expect(TestEventSource.instances).toHaveLength(1);

    visible = true;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(TestEventSource.instances).toHaveLength(2);
  });

  it('preserves a pending fresh-snapshot reset across reconnectNow', () => {
    const warn = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    try {
      const freshStream = new ViewerEventStream(
        {
          getCursor: () => cursor,
          onFrame: frame => {
            if (frame.kind !== 'snapshot') throw new UnknownInternedReferenceError('missing');
          },
          onStatus: () => {},
        },
        {
          EventSource: TestEventSource as unknown as typeof EventSource,
          isVisible: () => visible,
          isOnline: () => online,
        },
      );
      freshStream.start();
      // The failed frame leaves a cursor that cannot be replayed.
      TestEventSource.instances[0].emit('runtime', '{}');
      freshStream.reconnectNow();
      expect(TestEventSource.instances).toHaveLength(2);
      expect(TestEventSource.instances[1].url).not.toContain('since=');
      TestEventSource.instances[1].emit('open');
      freshStream.reconnectNow();
      expect(TestEventSource.instances[2].url).not.toContain('since=');
      TestEventSource.instances[2].emit('error');
      vi.advanceTimersByTime(MIN_BACKOFF_MS);
      expect(TestEventSource.instances[3].url).not.toContain('since=');
      TestEventSource.instances[3].emit('runtime', '{"kind":"snapshot"}');
      freshStream.reconnectNow();
      expect(TestEventSource.instances[4].url).toContain('since=inc%3A1');
      freshStream.stop();
    } finally {
      warn.mockRestore();
    }
  });
});
