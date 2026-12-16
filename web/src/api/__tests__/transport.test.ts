import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, apiFetch, configureApi, dispatchAction, putOperatorAway, rawFetch } from '../client';
import { MAX_BACKOFF_MS, MIN_BACKOFF_MS, ViewerEventStream, eventsUrl, type StreamStatus } from '../events';
import { UnknownInternedReferenceError, type RuntimeCursor, type ViewerFrame } from '../types';
import { FakeEventSource, cursor, jsonResponse, snapshot } from '../../test-utils';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  configureApi({ signIn: () => 0, onUnauthorized: () => {}, onUpgrade: () => {}, presenceEpoch: undefined });
});

describe('apiFetch', () => {
  it('sends credentials, turns 401 into the auth callback, and extracts JSON errors', async () => {
    const unauthorized = vi.fn();
    configureApi({ onUnauthorized: unauthorized });
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response('', { status: 401 }))
      .mockResolvedValueOnce(jsonResponse({ error: 'session busy', code: 'busy' }, { status: 409 }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(apiFetch('/api/v1/snapshot')).rejects.toMatchObject({ status: 401 });
    expect(unauthorized).toHaveBeenCalledOnce();
    expect(fetchMock.mock.calls[0][1]).toMatchObject({ credentials: 'include' });

    const failure = await apiFetch('/api/v1/actions', { method: 'POST', json: {} }).catch(error => error);
    expect(failure).toBeInstanceOf(ApiError);
    expect(failure).toMatchObject({ message: 'session busy', status: 409, code: 'busy' });
  });

  it('leaves the viewer signed in when the owner cancels a 401 request while its body drains', async () => {
    const unauthorized = vi.fn();
    configureApi({ onUnauthorized: unauthorized });
    const owner = new AbortController();
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        owner.signal.addEventListener('abort', () => controller.error(owner.signal.reason));
      },
    });
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body, { status: 401 })));

    const request = apiFetch('/api/v1/viewer/sessions', { signal: owner.signal });
    await new Promise(resolve => setTimeout(resolve, 0));
    owner.abort();
    await expect(request).rejects.toMatchObject({ name: 'AbortError' });
    expect(unauthorized).not.toHaveBeenCalled();
  });

  it('never resends a request waiting out an upgrade once its sign-in has ended', async () => {
    let signIn = 1;
    const upgrade = vi.fn();
    configureApi({ signIn: () => signIn, onUpgrade: upgrade });
    const fetchMock = vi.fn(async (url: string) =>
      url === '/'
        ? new Response('<html>', { status: 200 })
        : new Response('', { status: 503, headers: { 'x-mj-upgrade': 'pending' } }),
    );
    vi.stubGlobal('fetch', fetchMock);

    const action = { action: 'prompt', command_id: 'c1', session_id: 's1', text: 'hi' } as const;
    const sent = dispatchAction(action).catch(error => error);
    await vi.waitFor(() => expect(upgrade).toHaveBeenCalledWith(true));
    signIn = 2;

    expect(await sent).toMatchObject({ status: 401 });
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual(['/api/v1/actions']);
    // The banner belongs to the next sign-in now; this request does not clear it.
    expect(upgrade.mock.calls).toEqual([[true]]);
  });

  it('clears the upgrade banner only when the last concurrent wait ends', async () => {
    const upgrade = vi.fn();
    configureApi({ onUpgrade: upgrade });
    vi.stubGlobal('fetch', vi.fn(async () =>
      new Response('', { status: 503, headers: { 'x-mj-upgrade': 'pending' } }),
    ));
    const first = new AbortController();
    const second = new AbortController();
    const firstResult = apiFetch('/first', { signal: first.signal }).catch(error => error);
    const secondResult = apiFetch('/second', { signal: second.signal }).catch(error => error);
    await vi.waitFor(() => expect(upgrade).toHaveBeenCalledTimes(1));
    await new Promise(resolve => setTimeout(resolve, 0));
    first.abort();
    expect(await firstResult).toMatchObject({ name: 'AbortError' });
    expect(upgrade.mock.calls).toEqual([[true]]);
    second.abort();
    expect(await secondResult).toMatchObject({ name: 'AbortError' });
    expect(upgrade.mock.calls).toEqual([[true], [false]]);
  });

  it('keeps the upgrade banner until the current sign-in’s last wait ends', async () => {
    let signIn = 1;
    const upgrade = vi.fn();
    configureApi({ signIn: () => signIn, onUpgrade: upgrade });
    const fetchMock = vi.fn(async () =>
      new Response('', { status: 503, headers: { 'x-mj-upgrade': 'pending' } }),
    );
    vi.stubGlobal('fetch', fetchMock);

    const first = new AbortController();
    const second = new AbortController();
    const firstResult = apiFetch('/first', { signal: first.signal }).catch(error => error);
    const secondResult = apiFetch('/second', { signal: second.signal }).catch(error => error);
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(upgrade).toHaveBeenCalledTimes(1));
    // Let both response bodies drain and enter the wait.
    await new Promise(resolve => setTimeout(resolve, 0));
    first.abort();
    expect(await firstResult).toMatchObject({ name: 'AbortError' });
    expect(upgrade.mock.calls).toEqual([[true]]);

    signIn = 2;
    const third = new AbortController();
    const thirdResult = apiFetch('/third', { signal: third.signal }).catch(error => error);
    await vi.waitFor(() => expect(upgrade).toHaveBeenCalledTimes(2));
    expect(upgrade.mock.calls).toEqual([[true], [true]]);
    second.abort();
    expect(await secondResult).toMatchObject({ name: 'AbortError' });
    expect(upgrade.mock.calls).toEqual([[true], [true]]);
    third.abort();
    expect(await thirdResult).toMatchObject({ name: 'AbortError' });
    expect(upgrade.mock.calls).toEqual([[true], [true], [false]]);
  });

  it('does not let waits from replaced hooks clear the new owner’s banner', async () => {
    const oldUpgrade = vi.fn();
    const newUpgrade = vi.fn();
    configureApi({ signIn: () => 1, onUpgrade: oldUpgrade });
    vi.stubGlobal('fetch', vi.fn(async () =>
      new Response('', { status: 503, headers: { 'x-mj-upgrade': 'pending' } }),
    ));
    const old = new AbortController();
    const oldResult = apiFetch('/old', { signal: old.signal }).catch(error => error);
    await vi.waitFor(() => expect(oldUpgrade).toHaveBeenCalledWith(true));
    configureApi({ signIn: () => 1, onUpgrade: newUpgrade });
    const next = new AbortController();
    const nextResult = apiFetch('/new', { signal: next.signal }).catch(error => error);
    await vi.waitFor(() => expect(newUpgrade).toHaveBeenCalledWith(true));
    old.abort();
    await oldResult;
    expect(newUpgrade.mock.calls).toEqual([[true]]);
    next.abort();
    await nextResult;
    expect(newUpgrade.mock.calls).toEqual([[true], [false]]);
  });

  it('captures the desktop presence epoch once across upgrade retries', async () => {
    const epoch = vi.fn(async () => 'daemon-1');
    configureApi({ presenceEpoch: epoch });
    let puts = 0;
    const fetchMock = vi.fn(async (url: string, _init?: RequestInit) => {
      if (url === '/') return new Response(null, { status: 200 });
      puts++;
      return new Response(null, puts === 1 ? { status: 503, headers: { 'x-mj-upgrade': 'pending' } } : { status: 204 });
    });
    vi.stubGlobal('fetch', fetchMock);
    await putOperatorAway(true, { headers: { 'x-mj-desktop-lock': 'lock' } });
    expect(epoch).toHaveBeenCalledOnce();
    const writes = fetchMock.mock.calls.filter(([url]) => url === '/api/v1/operator/away');
    expect(writes).toHaveLength(2);
    for (const [, init] of writes) {
      expect(new Headers(init?.headers).get('x-mj-desktop-action')).toBe('daemon-1');
      expect(new Headers(init?.headers).get('x-mj-desktop-lock')).toBe('lock');
    }
  });

  it('fails closed when no desktop epoch is available', async () => {
    configureApi({ presenceEpoch: async () => null });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    await expect(putOperatorAway(true)).rejects.toMatchObject({ status: 409, message: 'The selected daemon changed.' });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it.each(['abort', 'sign-in'])('does not send when %s changes during epoch lookup', async change => {
    let generation = 1;
    let finish!: (epoch: string) => void;
    configureApi({ signIn: () => generation, presenceEpoch: () => new Promise(resolve => { finish = resolve; }) });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    const lock = new AbortController();
    const result = putOperatorAway(true, { signal: lock.signal }).catch(error => error);
    if (change === 'abort') lock.abort();
    else generation++;
    finish('daemon-1');
    expect(await result).toMatchObject(change === 'abort' ? { name: 'AbortError' } : { status: 401 });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('cancels a refused presence retry without waiting for its stalled body', async () => {
    const lock = new AbortController();
    const cancel = vi.fn();
    const body = new ReadableStream<Uint8Array>({ cancel });
    const fetchMock = vi.fn(async () => new Response(body, { status: 503, headers: { 'x-mj-upgrade': 'pending' } }));
    const upgrade = vi.fn();
    configureApi({ onUpgrade: upgrade });
    vi.stubGlobal('fetch', fetchMock);
    const request = putOperatorAway(true, { signal: lock.signal }).catch(error => error);
    await vi.waitFor(() => expect(upgrade).toHaveBeenCalledWith(true));
    expect(cancel).toHaveBeenCalledOnce();
    lock.abort();
    expect(await request).toMatchObject({ name: 'AbortError' });
    expect(fetchMock).toHaveBeenCalledOnce();
  });

  it('does not retry a presence PUT if its lock ends while an upgrade probe is in flight', async () => {
    const lock = new AbortController();
    let finishProbe!: () => void;
    const fetchMock = vi.fn(async (url: string) => url === '/'
      ? new Promise<Response>(resolve => { finishProbe = () => resolve(new Response(null, { status: 200 })); })
      : new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } }));
    vi.stubGlobal('fetch', fetchMock);
    const request = putOperatorAway(true, { signal: lock.signal }).catch(error => error);
    await vi.waitFor(() => expect(finishProbe).toBeDefined());
    lock.abort();
    finishProbe();
    expect(await request).toMatchObject({ name: 'AbortError' });
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual(['/api/v1/operator/away', '/']);
  });

  it('marks an upgrade refusal while waiting and clears it when the retry is sent', async () => {
    let releaseProbe!: () => void;
    let retry!: (response: Response) => void;
    let posts = 0;
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      if (url === '/') {
        return new Promise<Response>((resolve, reject) => {
          init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
          releaseProbe = () => resolve(new Response(null, { status: 200 }));
        });
      }
      posts++;
      if (posts === 1) return new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
      return new Promise<Response>((resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
        retry = resolve;
      });
    });
    vi.stubGlobal('fetch', fetchMock);
    const controller = new AbortController();
    const attemptState = { refused: false };
    const pending = rawFetch('/api/v1/viewer/sessions/s/terminal/t/input', {
      method: 'POST', json: { Bytes: [120] }, signal: controller.signal, retrySignal: controller.signal, attemptState,
    }).catch(error => error);
    await vi.waitFor(() => expect(releaseProbe).toBeDefined());
    expect(attemptState.refused).toBe(true);
    releaseProbe();
    await vi.waitFor(() => expect(retry).toBeDefined());
    expect(posts).toBe(2);
    expect(attemptState.refused).toBe(false);
    controller.abort();
    expect(await pending).toMatchObject({ name: 'AbortError' });
    expect(attemptState.refused).toBe(false);
  });

  it('keeps the refusal mark when wake cancels an upgrade wait before any retry', async () => {
    let releaseProbe!: () => void;
    let posts = 0;
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      if (url === '/') {
        return new Promise<Response>((resolve, reject) => {
          init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
          releaseProbe = () => resolve(new Response(null, { status: 200 }));
        });
      }
      posts++;
      return new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
    });
    vi.stubGlobal('fetch', fetchMock);
    const controller = new AbortController();
    const attemptState = { refused: false };
    const pending = rawFetch('/api/v1/viewer/sessions/s/terminal/t/input', {
      method: 'POST', json: { Bytes: [120] }, signal: controller.signal, retrySignal: controller.signal, attemptState,
    }).catch(error => error);
    await vi.waitFor(() => expect(releaseProbe).toBeDefined());
    expect(attemptState.refused).toBe(true);
    controller.abort();
    expect(await pending).toMatchObject({ name: 'AbortError' });
    expect(posts).toBe(1);
    expect(attemptState.refused).toBe(true);
  });

  it('withholds a result whose sign-in ended while its body was read', async () => {
    let signIn = 1;
    configureApi({ signIn: () => signIn });
    let finish!: () => void;
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        finish = () => {
          controller.enqueue(new TextEncoder().encode('{"session_id":"s1"}'));
          controller.close();
        };
      },
    });
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body, { status: 200 })));

    const answer = apiFetch('/api/v1/sessions/s1/resume', { method: 'POST' }).catch(error => error);
    await new Promise(resolve => setTimeout(resolve, 0));
    signIn = 2;
    finish();
    expect(await answer).toMatchObject({ status: 401 });
  });

  it('reports an upgrade refusal without replaying snapshot-scoped actions', async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(
      JSON.stringify({ error: 'Mjolnir is completing an upgrade' }),
      { status: 503, headers: { 'x-mj-upgrade': 'pending', 'content-type': 'application/json' } },
    ));
    vi.stubGlobal('fetch', fetchMock);
    const action = { action: 'set-session-notifications-ignored', session_id: 's1', ignored: true } as const;

    await expect(dispatchAction(action, {
      headers: { 'x-mj-desktop-action': 'epoch' }, retryOnUpgrade: false,
    })).rejects.toMatchObject({ status: 503, message: 'Mjolnir is completing an upgrade' });
    expect(fetchMock).toHaveBeenCalledOnce();
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/actions');
  });

  it('waits out an upgrade 503 and sends the identical request body again', async () => {
    const upgrade = vi.fn();
    configureApi({ onUpgrade: upgrade });
    const pending = () => new Response('', { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      if (url === '/') return new Response('<html>', { status: 200 });
      if (fetchMock.mock.calls.filter(([u]) => u === '/api/v1/actions').length === 1) return pending();
      void init;
      return new Response(null, { status: 202 });
    });
    vi.stubGlobal('fetch', fetchMock);

    const action = { action: 'prompt', command_id: 'c1', session_id: 's1', text: 'hi' } as const;
    const result = await dispatchAction(action);

    expect(result).toEqual({ accepted: true });
    expect(fetchMock.mock.calls.find(([url]) => url === '/')?.[1]?.method).toBe('HEAD');
    const posts = fetchMock.mock.calls.filter(([url]) => url === '/api/v1/actions');
    expect(posts).toHaveLength(2);
    expect(posts[1][1]?.body).toBe(posts[0][1]?.body);
    expect(JSON.parse(posts[1][1]?.body as string)).toMatchObject({ command_id: 'c1' });
    expect(upgrade.mock.calls).toEqual([[true], [false]]);
  });

  it('answers an empty 202 and returns the set-container-settings preview body', async () => {
    const preview = { session_id: 's1', available: true };
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_url: string, init?: RequestInit) =>
        JSON.parse(init?.body as string).action === 'set-container-settings'
          ? jsonResponse(preview)
          : new Response(null, { status: 202 }),
      ),
    );
    expect(await dispatchAction({ action: 'cancel', session_id: 's1' })).toEqual({ accepted: true });
    expect(await dispatchAction({ action: 'set-container-settings', session_id: 's1' })).toEqual({
      accepted: true,
      preview,
    });
  });
});

describe('ViewerEventStream', () => {
  let applied: RuntimeCursor | null;
  let statuses: StreamStatus[];
  let frames: ViewerFrame[];
  let visible: boolean;
  let stream: ViewerEventStream;

  beforeEach(() => {
    vi.useFakeTimers();
    FakeEventSource.reset();
    applied = null;
    statuses = [];
    frames = [];
    visible = true;
    stream = new ViewerEventStream(
      {
        getCursor: () => applied,
        onStatus: status => statuses.push(status),
        onFrame: frame => {
          frames.push(frame);
          if (frame.kind === 'snapshot') applied = frame.cursor;
          if (frame.kind === 'delta') applied = frame.cursor;
        },
      },
      {
        EventSource: FakeEventSource as unknown as typeof EventSource,
        isVisible: () => visible,
        isOnline: () => true,
      },
    );
  });

  afterEach(() => stream.stop());

  it('uses the completed cards cursor on reconnect and omits cursors for fresh streams', () => {
    expect(eventsUrl(cursor(5), cursor(4))).toContain('cards_since=inc%3A4');
    expect(eventsUrl(cursor(5), null)).not.toContain('cards_since');
    expect(eventsUrl(null, cursor(4))).not.toContain('cards_since');
    const local = new ViewerEventStream({
      getCursor: () => cursor(5), getDecisionCardsCursor: () => cursor(4),
      onStatus: () => {}, onFrame: () => {},
    }, { EventSource: FakeEventSource as unknown as typeof EventSource, isVisible: () => true, isOnline: () => true });
    try {
      local.start();
      expect(FakeEventSource.last.url).toContain('since=inc%3A5');
      expect(FakeEventSource.last.url).toContain('cards_since=inc%3A4');
      FakeEventSource.last.emit('error');
      vi.advanceTimersByTime(MIN_BACKOFF_MS);
      expect(FakeEventSource.last.url).toContain('cards_since=inc%3A4');
      local.restartFresh();
      expect(FakeEventSource.last.url).toBe('/api/v1/viewer/events?format=changes&language=en');
    } finally { local.stop(); }
  });

  it('parses snapshot, delta and reset_required frames, including conversation_versions', () => {
    stream.start();
    const source = FakeEventSource.last;
    expect(source.url).toBe('/api/v1/viewer/events?format=changes&language=en');
    source.emit('open');
    const delta: ViewerFrame = {
      kind: 'delta',
      from: cursor(1),
      cursor: cursor(2),
      metadata: { revision: 2, server_time_ms: 2, generated_at: 'x' },
      sessions: [],
      detail_changed: [],
      interned: {},
      conversation_versions: { s1: { latest_seq: 7, presentation_key: 'k' } },
    };
    source.emit('runtime', { kind: 'snapshot', cursor: cursor(1), snapshot: snapshot([]) });
    source.emit('runtime', delta);
    source.emit('runtime', { kind: 'reset_required' });
    expect(frames.map(frame => frame.kind)).toEqual(['snapshot', 'delta', 'reset_required']);
    expect((frames[1] as Extract<ViewerFrame, { kind: 'delta' }>).conversation_versions).toEqual({
      s1: { latest_seq: 7, presentation_key: 'k' },
    });
    expect(statuses).toContain('live');
  });

  it('reconnects with exponential backoff from the applied cursor and resets after a good frame', () => {
    stream.start();
    const first = FakeEventSource.last;
    first.emit('runtime', { kind: 'snapshot', cursor: cursor(5), snapshot: snapshot([], { sequence: 5 }) });
    // Two failures before any new frame: 250 ms, then 500 ms.
    first.emit('error');
    expect(first.closed).toBe(true);
    vi.advanceTimersByTime(MIN_BACKOFF_MS - 1);
    expect(FakeEventSource.instances).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.last.url).toContain('since=inc%3A5');

    FakeEventSource.last.emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS * 2 - 1);
    expect(FakeEventSource.instances).toHaveLength(2);
    vi.advanceTimersByTime(1);
    expect(FakeEventSource.instances).toHaveLength(3);

    // A frame resets the delay.
    FakeEventSource.last.emit('runtime', { kind: 'reset_required' });
    FakeEventSource.last.emit('error');
    vi.advanceTimersByTime(MIN_BACKOFF_MS);
    expect(FakeEventSource.instances).toHaveLength(4);
  });

  it('caps the backoff at 30 s', () => {
    stream.start();
    for (let i = 0; i < 12; i += 1) {
      FakeEventSource.last.emit('error');
      vi.advanceTimersByTime(MAX_BACKOFF_MS);
    }
    const count = FakeEventSource.instances.length;
    FakeEventSource.last.emit('error');
    vi.advanceTimersByTime(MAX_BACKOFF_MS - 1);
    expect(FakeEventSource.instances).toHaveLength(count);
    vi.advanceTimersByTime(1);
    expect(FakeEventSource.instances).toHaveLength(count + 1);
  });

  it('holds reconnects while the tab is hidden and resumes at once when it is visible', () => {
    stream.start();
    visible = false;
    FakeEventSource.last.emit('error');
    vi.advanceTimersByTime(MAX_BACKOFF_MS * 2);
    expect(FakeEventSource.instances).toHaveLength(1);
    expect(statuses.at(-1)).toBe('paused');

    visible = true;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(FakeEventSource.instances).toHaveLength(2);
  });

  it('cancels a pending backoff when the tab hides, then connects immediately on return', () => {
    stream.start();
    FakeEventSource.last.emit('error'); // schedules a 250 ms timer
    visible = false;
    document.dispatchEvent(new Event('visibilitychange'));
    vi.advanceTimersByTime(MAX_BACKOFF_MS);
    expect(FakeEventSource.instances).toHaveLength(1);
    visible = true;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(FakeEventSource.instances).toHaveLength(2);
  });

  it('reconnects from the applied cursor after offline even if the open stream never errors', () => {
    stream.start();
    const first = FakeEventSource.last;
    first.emit('runtime', { kind: 'snapshot', cursor: cursor(5), snapshot: snapshot([], { sequence: 5 }) });
    window.dispatchEvent(new Event('offline'));
    expect(first.closed).toBe(true);
    expect(statuses.at(-1)).toBe('offline');
    window.dispatchEvent(new Event('online'));
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.last.url).toContain('since=inc%3A5');
  });

  it('asks for a fresh snapshot when a frame throws an unknown-reference error', () => {
    let throwNext = true;
    const local = new ViewerEventStream(
      {
        getCursor: () => cursor(9),
        onStatus: () => {},
        onFrame: () => {
          if (throwNext) {
            throwNext = false;
            throw new UnknownInternedReferenceError('capabilities');
          }
        },
      },
      { EventSource: FakeEventSource as unknown as typeof EventSource, isVisible: () => true, isOnline: () => true },
    );
    vi.spyOn(console, 'error').mockImplementation(() => {});
    local.start();
    expect(FakeEventSource.last.url).toContain('since=inc%3A9');
    FakeEventSource.last.emit('runtime', { kind: 'reset_required' });
    vi.advanceTimersByTime(MIN_BACKOFF_MS);
    expect(FakeEventSource.last.url).toBe('/api/v1/viewer/events?format=changes&language=en');
    local.stop();
  });
});
