import assert from 'node:assert/strict';
import { test, type TestContext } from 'node:test';
import { Connections, type ConnectionState, type Persisted } from '../electron/connections.ts';
import { applyConnectionSnapshot } from '../src/app/connectionState.ts';
import type { Fetch, Probe } from '../electron/daemon.ts';
import { forward } from '../electron/proxy.ts';
import { installMjolnir } from '../electron/installer.ts';
import { fakeMj, probeWith, startFakeDaemon } from './fake-daemon.ts';

/** For tests that add no remote. */
const unprobed: Probe = async url => { throw new Error(`unexpected probe of ${url}`); };

async function setup(t: TestContext, code = '111111', options: { notices?: string[]; predatesLocalSignIn?: boolean } = {}) {
  const daemon = await startFakeDaemon(code);
  t.after(() => daemon.close());
  daemon.predatesLocalSignIn = options.predatesLocalSignIn ?? false;
  const mj = await fakeMj(t);
  await mj.point(daemon, options.notices);
  let saved: Persisted = { activeId: null, remotes: [] };
  // Every state the window would be sent, in order.
  const seen: ConnectionState[] = [];
  const connections: Connections = new Connections({
    fetch: (url, init) => fetch(url, init),
    probe: probeWith((url, init) => fetch(url, init)),
    findLocal: async () => mj.command,
    env: process.env,
    load: async () => saved,
    save: async state => {
      saved = structuredClone(state);
    },
    onChange: () => seen.push(connections.state()),
  });
  const started = connections.start();
  if (!options.notices) await started;
  const call = (path: string, init?: RequestInit) =>
    forward(new Request('mj://app' + path, init), connections, (url, options) => fetch(url, options));
  return { daemon, mj, connections, call, saved: () => saved, seen, started };
}

// The app used to sign in with the code `mj daemon status` prints, which it
// prints only once the Web UI's own listener is up. It now waits only for
// `mj`, which waits for the daemon, and what `mj` reports meanwhile reaches
// the window as it is printed.
// Hard-won: 64dba26f1: a daemon whose Web UI was still starting or could not start left the app on "Not connected" for good.
test('while mj waits for the daemon the window hears what it reports, then the app is signed in', async t => {
  const notice = 'Mjolnir daemon 4242 has been starting for 30s; still waiting.';
  const { daemon, mj, connections, seen, started } = await setup(t, '222222', { notices: [notice] });
  try {
    const deadline = Date.now() + 10_000;
    while (!seen.some(state => state.local.status === 'discovering' && state.local.progress.detail === notice)) {
      assert.ok(Date.now() < deadline, `the notice never reached the window: ${JSON.stringify(seen)}`);
      await new Promise(resolve => setTimeout(resolve, 20));
    }
    // Still waiting: nothing is signed in yet, and no failure is shown.
    assert.equal(daemon.signIns, 0);
    assert.equal(connections.state().local.status, 'discovering');
    await mj.point(daemon);
    await started;
    await connections.settled();
    assert.equal(daemon.signIns, 1);
    const last = connections.state();
    assert.equal(last.local.status, 'ready');
    assert.equal(last.selectedId, 'local');
    assert.deepEqual(seen.map(state => state.revision), seen.map((_, i) => i + 1));
    assert.equal(applyConnectionSnapshot(null, last), last);
    assert.equal(applyConnectionSnapshot(last, seen[0]), last);
    assert.equal(applyConnectionSnapshot(last, { ...last }), last);
    assert.equal(applyConnectionSnapshot(seen[0], last), last);
    // The attempt's steps, in order, each once however often it was reported.
    const steps = seen.map(state => state.local.status === 'discovering' ? state.local.progress.step : 'done').filter((step, index, all) => step !== all[index - 1]);
    assert.deepEqual(steps.slice(steps.indexOf('finding')), ['finding', 'daemon', 'signing-in', 'done']);
  } finally {
    // A failed test leaves `mj` waiting; it has to exit before its directory is removed.
    await mj.point(daemon);
    await started;
    await daemon.close();
  }
});

// A desktop app that updated itself past the `mj` on the computer meets a
// daemon without the local sign-in. That is not a dead end: the window offers
// to update Mjolnir.
test('a daemon older than the app is reported as outdated, not as a failure to connect', async t => {
  const { daemon, connections } = await setup(t, '333333', { predatesLocalSignIn: true });
  try {
    const state = connections.state();
    assert.equal(state.local.status, 'unavailable');
    assert.equal(state.local.reason, 'outdated');
    assert.match(state.local.message, /older than this app/);
    assert.equal(daemon.signIns, 0);
  } finally {
    await daemon.close();
  }
});

test('signs in to the local daemon and keeps the session away from the renderer', async t => {
  const { daemon, call } = await setup(t);
  try {
    const response = await call('/api/v1/echo', { method: 'POST', body: 'hello', headers: { origin: 'mj://app', cookie: 'mj_session=forged' } });
    assert.equal(response.status, 200);
    assert.equal(response.headers.get('set-cookie'), null);
    const body = (await response.json()) as { session: string; origin: string | null };
    // The app's own session is used, not a cookie the page supplied, and the
    // page's origin is not passed on.
    assert.equal(body.session, 's1-111111');
    assert.equal(body.origin, null);
    assert.equal(daemon.signIns, 1);
  } finally {
    await daemon.close();
  }
});

test('a restarted local daemon is found once and refused requests are sent again unchanged', async t => {
  const { daemon, mj, connections, call } = await setup(t);
  const restarted = await startFakeDaemon('222222');
  t.after(() => restarted.close());
  try {
    assert.equal((await call('/api/v1/echo', { method: 'POST', body: 'warm' })).status, 200);
    // The daemon restarts: another port, another viewer code. The old one is gone.
    await daemon.close();
    await mj.point(restarted);
    const before = await mj.runs();
    // Larger than a pipe buffer, so a body that was streamed once and lost shows up.
    const payload = Buffer.alloc(200 * 1024, 'p');
    const responses = await Promise.all(
      Array.from({ length: 8 }, () => call('/api/v1/echo', { method: 'POST', body: payload })),
    );
    for (const response of responses) {
      assert.equal(response.status, 200);
      assert.equal(((await response.json()) as { bytes: number }).bytes, payload.length);
    }
    assert.equal(restarted.received.length, 8);
    assert.ok(restarted.received.every(body => body.equals(payload)));
    // Eight failures, one discovery, one sign-in.
    assert.equal((await mj.runs()) - before, 1);
    assert.equal(restarted.signIns, 1);
    assert.equal(connections.state().connections[0]?.origin, restarted.origin);
  } finally {
    await restarted.close();
  }
});

test('a session the local daemon no longer accepts is replaced and the request retried', async t => {
  const { daemon, call } = await setup(t);
  try {
    assert.equal((await call('/api/v1/echo', { method: 'POST', body: 'one' })).status, 200);
    daemon.sessions.clear();
    // Several requests are refused at once; they share one new sign-in.
    const responses = await Promise.all(['two', 'three', 'four'].map(body => call('/api/v1/echo', { method: 'POST', body })));
    assert.deepEqual(responses.map(response => response.status), [200, 200, 200]);
    assert.equal(daemon.signIns, 2);
    assert.deepEqual(daemon.received.map(String).sort(), ['four', 'one', 'three', 'two']);
  } finally {
    await daemon.close();
  }
});

test('a renewed session cookie replaces the old one for the next request', async t => {
  const { daemon, call } = await setup(t);
  try {
    daemon.renewTo = 'renewed';
    const first = await call('/api/v1/echo', { method: 'POST', body: 'a' });
    assert.equal(first.headers.get('set-cookie'), null);
    await first.arrayBuffer();
    const second = (await (await call('/api/v1/echo', { method: 'POST', body: 'b' })).json()) as { session: string };
    assert.equal(second.session, 'renewed');
    assert.equal(daemon.signIns, 1);
  } finally {
    await daemon.close();
  }
});

test('an event stream is delivered as it arrives, not when it ends', async t => {
  const { daemon, call } = await setup(t);
  try {
    const abort = new AbortController();
    const response = await call('/api/v1/events', { signal: abort.signal });
    assert.equal(response.headers.get('content-type'), 'text/event-stream');
    const reader = response.body!.getReader();
    const { value } = await reader.read();
    assert.equal(new TextDecoder().decode(value), 'id: 1\ndata: first\n\n');
    abort.abort();
    await reader.cancel().catch(() => undefined);
  } finally {
    await daemon.close();
  }
});

test('a remote daemon is never rediscovered or signed in to behind the person\'s back', async t => {
  const { daemon, mj, connections, call, saved } = await setup(t);
  const remote = await startFakeDaemon('999999');
  try {
    const added = await connections.connectRemote({ name: 'forge', url: remote.origin, token: 'first' });
    assert.equal(added.status, 'connected');
    const runs = await mj.runs();
    // Not signed in yet: the refusal reaches the renderer, which asks for the code.
    assert.equal((await call('/api/v1/echo', { method: 'POST', body: 'x' })).status, 401);
    assert.equal(await mj.runs(), runs);
    // The renderer's own sign-in goes through; the cookie stays in the main process and is saved.
    const login = await call('/auth/session', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ code: '999999' }) });
    assert.equal(login.status, 204);
    assert.equal(login.headers.get('set-cookie'), null);
    assert.equal((await call('/api/v1/echo', { method: 'POST', body: 'y' })).status, 200);
    assert.equal(saved().remotes[0]?.cookie, 'mj_session=s1-999999');
    const duplicate = await connections.connectRemote({ name: 'again', url: remote.origin, token: 'second' });
    assert.deepEqual(duplicate, added);
    assert.equal(saved().remotes.length, 1);
    assert.equal(connections.target()?.cookie, 'mj_session=s1-999999');
    const failed = await connections.connectRemote({ name: 'nothing', url: 'http://127.0.0.1:9', token: 'third' });
    assert.equal(failed.status, 'error');
  } finally {
    await daemon.close();
    await remote.close();
  }
});

test('the installer script is fed on standard input while its output is read, and a failure carries its last lines', { skip: process.platform === 'win32' }, async () => {
  // Prints more than a pipe holds before it reads the rest of its own text,
  // which deadlocks a runner that writes the whole script before reading.
  const script = `head -c 200000 /dev/zero | tr '\\0' 'x' | fold -w 100\necho\necho "installed to $MJOLNIR_INSTALL_DIR"\n${'# padding\n'.repeat(20000)}echo done\n`;
  const lines: string[] = [];
  const served = async () => new Response(script);
  const command = { url: 'https://example.invalid/install.sh', program: 'bash', args: ['-s'] };
  assert.equal(await installMjolnir(served, command, { ...process.env, MJOLNIR_INSTALL_DIR: '/somewhere' }, line => lines.push(line)), null);
  // 2000 lines of 100, the line that ends them, and the two echoes.
  assert.equal(lines.filter(line => line.length === 100).length, 2000);
  assert.deepEqual(lines.slice(-2), ['installed to /somewhere', 'done']);

  const failing = async () => new Response('echo "release v9 is missing the checksum" >&2\nexit 3\n');
  const failure = await installMjolnir(failing, command, process.env, () => undefined);
  assert.match(failure ?? '', /exit 3\)\.\nrelease v9 is missing the checksum$/);
  assert.match((await installMjolnir(async () => new Response('gone', { status: 404 }), command, process.env, () => undefined)) ?? '', /HTTP 404/);
});

// Regression for #2047: wrapping `upstream.body` directly in `new Response(...)`
// leaves the upstream stream unlocked, so Undici's Response finalizer can cancel
// it before the caller reads the proxied response.
test('forwarded responses own their upstream body stream and propagate cancellation and errors', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }),
    env: process.env,
    load: async () => ({
      activeId: 'remote-1',
      remotes: [{ id: 'remote-1', name: 'forge', origin: 'http://daemon.invalid', cookie: 'mj_session=ok' }],
    }),
    save: async () => undefined,
    onChange: () => undefined,
  });
  await connections.start();

  // 1. Upstream body must be locked before forward() returns so a finalizer
  // that cancels unlocked streams cannot disturb it; stream >64 KiB across chunks.
  const chunkA = new Uint8Array(64 * 1024).fill(0x61);
  const chunkB = new Uint8Array(40 * 1024).fill(0x62);
  let upstreamCancelled = false;
  const upstreamStream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(chunkA);
      controller.enqueue(chunkB);
      controller.close();
    },
    cancel() {
      upstreamCancelled = true;
    },
  });
  const forwarded = await forward(
    new Request('mj://app/api/v1/echo'),
    connections,
    async () => new Response(upstreamStream, { status: 200 }),
  );
  // Simulate Undici's Response FinalizationRegistry cancelling unlocked bodies.
  assert.equal(upstreamStream.locked, true);
  if (!upstreamStream.locked) await upstreamStream.cancel('gc');
  assert.equal(upstreamCancelled, false);
  assert.equal(forwarded.bodyUsed, false);
  const received = new Uint8Array(await forwarded.arrayBuffer());
  assert.equal(received.length, chunkA.length + chunkB.length);
  assert.deepEqual(received.subarray(0, chunkA.length), chunkA);
  assert.deepEqual(received.subarray(chunkA.length), chunkB);

  // 2. Downstream cancellation while a pull is in flight reaches the upstream source.
  let cancelReason: unknown;
  let releasePendingRead!: () => void;
  const pendingReadStarted = new Promise<void>(resolve => {
    releasePendingRead = resolve;
  });
  const hangingStream = new ReadableStream<Uint8Array>({
    pull() {
      releasePendingRead();
      return new Promise(() => undefined);
    },
    cancel(reason) {
      cancelReason = reason;
    },
  });
  const streaming = await forward(
    new Request('mj://app/api/v1/events'),
    connections,
    async () => new Response(hangingStream, { status: 200 }),
  );
  const reader = streaming.body!.getReader();
  const readPromise = reader.read();
  await pendingReadStarted;
  await reader.cancel('client-closed');
  await readPromise;
  assert.equal(cancelReason, 'client-closed');

  // 3. Upstream stream errors propagate to the downstream reader.
  const boom = new Error('upstream reset');
  const failingStream = new ReadableStream<Uint8Array>({
    pull() {
      return Promise.reject(boom);
    },
  });
  const errored = await forward(
    new Request('mj://app/api/v1/echo'),
    connections,
    async () => new Response(failingStream, { status: 200 }),
  );
  await assert.rejects(errored.arrayBuffer(), /upstream reset/);

  // 4. 204/304 responses stay bodyless.
  const noContent = await forward(
    new Request('mj://app/api/v1/echo'),
    connections,
    async () => new Response(null, { status: 204 }),
  );
  assert.equal(noContent.status, 204);
  assert.equal(noContent.body, null);
});

test('a scoped action is refused if the selected connection changes during admission', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }),
    env: process.env,
    load: async () => ({
      activeId: 'remote-1',
      remotes: [
        { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: 'mj_session=first' },
        { id: 'remote-2', name: 'second', origin: 'http://second.invalid', cookie: 'mj_session=second' },
      ],
    }),
    save: async () => undefined,
    onChange: () => undefined,
  });
  await connections.start();

  const accepted = await forward(
    new Request('mj://app/api/v1/actions', { method: 'POST', headers: { 'x-mj-desktop-action': 'first' } }),
    connections,
    async (_url, init) => new Response(new Headers(init?.headers).get('x-mj-desktop-action') ?? 'stripped'),
    { current: connections.selectionScope(), kind: 'presence' },
  );
  assert.equal(await accepted.text(), 'stripped');

  let releaseAdmission!: () => void;
  let admissionStarted!: () => void;
  const started = new Promise<void>(resolve => { admissionStarted = resolve; });
  const admission = new Promise<void>(resolve => { releaseAdmission = resolve; });
  connections.settled = async () => {
    admissionStarted();
    await admission;
  };
  let sends = 0;
  const response = forward(
    new Request('mj://app/api/v1/action', { method: 'POST', body: 'do it' }),
    connections,
    async () => {
      sends++;
      return new Response('sent');
    },
    { current: () => connections.selectedId === 'remote-1', kind: 'presence' },
  );

  await started;
  await connections.select('remote-2');
  releaseAdmission();

  const refused = await response;
  assert.equal(refused.status, 409);
  assert.equal(sends, 0);
});

for (const [method, path, payload] of [
  ['PUT', '/api/v1/operator/away', { away: true }],
] as const) {
  test(`a lost response cannot replay ${method} ${path}`, async () => {
    const connections = new Connections({
      fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
      findLocal: async () => { throw new Error('discovery unavailable'); },
      env: process.env,
      load: async () => ({ activeId: 'local', remotes: [] }),
      save: async () => undefined,
    });
    await connections.start();
    const local = { origin: 'http://localhost', cookie: null };
    connections.target = () => local;
    let sends = 0;
    const response = await forward(
      new Request('mj://app' + path, { method, body: JSON.stringify(payload) }),
      connections,
      async () => {
        sends++;
        throw new Error('connection reset after delivery');
      },
    );
    assert.equal(response.status, 502);
    assert.equal(sends, 1);
  });
}

test('unlock expires a scoped renderer lock while daemon admission waits', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [{ id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null }] }),
    save: async () => undefined,
  });
  await connections.start();
  let release!: () => void;
  let started!: () => void;
  const waiting = new Promise<void>(resolve => { release = resolve; });
  const entered = new Promise<void>(resolve => { started = resolve; });
  connections.settled = async () => { started(); await waiting; };
  let lockId: string | null = 'first-lock';
  const selected = connections.selectionScope();
  let sends = 0;
  const result = forward(new Request('mj://app/api/v1/operator/away', { method: 'PUT', body: JSON.stringify({ away: true }) }), connections,
    async () => { sends++; return new Response(null, { status: 204 }); },
    { current: () => lockId === 'first-lock' && selected(), kind: 'presence' });
  await entered;
  lockId = null;
  release();
  assert.equal((await result).status, 409);
  assert.equal(sends, 0);
});


test('notification destinations include local even when discovery fails', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => { throw new Error('daemon unavailable'); }, env: process.env,
    load: async () => ({ activeId: 'local', remotes: [
      { id: 'remote-1', name: 'forge', origin: 'http://first.invalid', cookie: null },
    ] }), save: async () => undefined,
  });
  await connections.start();
  assert.equal(connections.state().connections.some(item => item.id === 'local'), false);
  await connections.select('remote-1');
  assert.deepEqual(connections.destination('local'), { name: 'This computer', local: true });
  assert.deepEqual(connections.destination('remote-1'), { name: 'forge', local: false });
  await connections.remove('remote-1');
  assert.equal(connections.destination('remote-1'), null);
});

test('a queued presence request cannot adopt a new daemon after selection changes', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null },
      { id: 'remote-2', name: 'second', origin: 'http://second.invalid', cookie: null },
    ] }), save: async () => undefined,
  });
  await connections.start();
  const { actionScope, AttentionContexts } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  const original = contexts.capture();
  let release!: () => void;
  let entered!: () => void;
  const waiting = new Promise<void>(resolve => { release = resolve; });
  const started = new Promise<void>(resolve => { entered = resolve; });
  connections.settled = async () => { entered(); await waiting; };
  let sends = 0;
  const request = forward(new Request('mj://app/api/v1/operator/away', { method: 'PUT', body: '{}' }), connections,
    async () => { sends++; return new Response(null, { status: 204 }); },
    { current: actionScope(contexts, original, true), kind: 'presence' });
  await started;
  contexts.invalidate();
  await connections.select('remote-2');
  release();
  assert.equal((await request).status, 409);
  assert.equal(sends, 0);
});

test('a scoped lock request expires if unlocked during admission', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [{ id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null }] }),
    save: async () => undefined,
  });
  await connections.start();
  const { actionScope, AttentionContexts } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  let locked = true;
  let release!: () => void;
  let entered!: () => void;
  const waiting = new Promise<void>(resolve => { release = resolve; });
  const started = new Promise<void>(resolve => { entered = resolve; });
  connections.settled = async () => { entered(); await waiting; };
  let sends = 0;
  const request = forward(new Request('mj://app/api/v1/operator/away', { method: 'PUT', body: '{}' }), connections,
    async () => { sends++; return new Response(null, { status: 204 }); },
    { current: actionScope(contexts, contexts.capture(), true, () => locked), kind: 'presence' });
  await started;
  locked = false;
  release();
  assert.equal((await request).status, 409);
  assert.equal(sends, 0);
});

test('connection changes and local discovery continue after persistence failures', async () => {
  const errors: unknown[] = [];
  let discoveryAttempts = 0;
  const failure = new Error('disk is full');
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }),
    probe: probeWith(async () => viewer()),
    findLocal: async () => { discoveryAttempts++; throw new Error('local unavailable'); },
    env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null },
      { id: 'remote-2', name: 'second', origin: 'http://second.invalid', cookie: null },
    ] }),
    save: async () => { throw failure; },
    onSaveError: error => errors.push(error),
  });
  await connections.start();
  await connections.select('remote-2');
  assert.equal(connections.selectedId, 'remote-2');
  const result = await connections.connectRemote({ name: 'third', url: 'http://third.invalid', token: 'third' });
  assert.equal(result.status, 'connected');
  assert.ok(connections.state().connections.some(item => item.name === 'third'));
  await connections.noteCookies('http://third.invalid', new Response(null, { headers: { 'set-cookie': 'mj_session=new; Path=/' } }));
  assert.equal(connections.target()?.cookie, 'mj_session=new');
  await connections.remove(result.id);
  assert.equal(connections.selectedId, 'local');
  assert.equal(discoveryAttempts, 1);
  assert.deepEqual(errors, [failure, failure, failure, failure]);
});

test('document scope rejects queued old requests while permitting the new document to start', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null },
      { id: 'remote-2', name: 'second', origin: 'http://second.invalid', cookie: null },
    ] }), save: async () => undefined,
  });
  await connections.start();
  const { AttentionContexts, documentScope } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  let active = true;
  const old = documentScope(contexts, active);
  let release!: () => void;
  let entered!: () => void;
  const waiting = new Promise<void>(resolve => { release = resolve; });
  const started = new Promise<void>(resolve => { entered = resolve; });
  connections.settled = async () => { entered(); await waiting; };
  const calls: string[] = [];
  const fetch = async (url: string | URL | Request) => { calls.push(String(url)); return new Response(null, { status: 204 }); };
  const request = forward(new Request('mj://app/api/v1/config', { method: 'PUT', body: '{}' }), connections, fetch, { current: old, kind: 'ordinary' });
  await started;
  active = false;
  contexts.invalidate();
  await connections.select('remote-2');
  const inactive = documentScope(contexts, active);
  assert.equal((await forward(new Request('mj://app/api/v1/config'), connections, fetch, { current: inactive, kind: 'ordinary' })).status, 409);
  release();
  assert.equal((await request).status, 409);
  active = true;
  assert.equal(inactive(), false);
  const current = documentScope(contexts, active);
  assert.equal((await forward(new Request('mj://app/api/v1/config'), connections, fetch, { current, kind: 'ordinary' })).status, 204);
  assert.deepEqual(calls, ['http://second.invalid/api/v1/config']);
});

test('late same-origin response cannot replace the new selection cookie', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://shared.invalid', cookie: 'mj_session=first' },
      { id: 'remote-2', name: 'second', origin: 'http://shared.invalid', cookie: 'mj_session=second' },
    ] }), save: async () => undefined,
  });
  await connections.start();
  const { AttentionContexts, documentScope } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  const current = documentScope(contexts, true);
  let entered!: () => void;
  let release!: () => void;
  const started = new Promise<void>(resolve => { entered = resolve; });
  const waiting = new Promise<void>(resolve => { release = resolve; });
  const request = forward(new Request('mj://app/api/v1/config'), connections, async () => {
    entered(); await waiting;
    return new Response(null, { status: 204, headers: { 'set-cookie': 'mj_session=old; Path=/' } });
  }, { current, kind: 'ordinary' });
  await started;
  contexts.invalidate();
  await connections.select('remote-2');
  release();
  assert.equal((await request).status, 204);
  assert.equal(connections.target()?.cookie, 'mj_session=second');
});

test('notification action 401 reports stale without replaying or renewing cookies', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => { throw new Error('discovery unavailable'); }, env: process.env,
    load: async () => ({ activeId: 'local', remotes: [] }), save: async () => undefined,
  });
  await connections.start();
  connections.target = () => ({ origin: 'http://localhost', cookie: 'mj_session=original' });
  let recoveries = 0;
  connections.refreshLocal = async () => { recoveries++; };
  let cookieUpdates = 0;
  connections.noteCookies = async () => { cookieUpdates++; };
  let sends = 0;
  const response = await forward(new Request('mj://app/api/v1/actions', { method: 'POST', body: '{}' }), connections, async () => {
    sends++;
    return new Response(null, { status: 401, headers: { 'set-cookie': 'mj_session=; Path=/' } });
  }, { current: () => true, kind: 'notification' });
  assert.equal(response.status, 409);
  assert.match(await response.text(), /notification is no longer current/i);
  assert.equal(sends, 1);
  assert.equal(recoveries, 0);
  assert.equal(cookieUpdates, 0);
});

test('new document requests can wait for the initial saved selection', async () => {
  let load!: (value: Persisted) => void;
  const pending = new Promise<Persisted>(resolve => { load = resolve; });
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed, findLocal: async () => ({ path: 'mj', prefix: [] }),
    env: process.env, load: () => pending, save: async () => undefined,
  });
  const { AttentionContexts, documentScope } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  const calls: string[] = [];
  const request = forward(new Request('mj://app/api/v1/config'), connections, async url => {
    calls.push(String(url));
    return new Response(null, { status: 204 });
  }, { current: documentScope(contexts, true), kind: 'ordinary' });
  load({ activeId: 'remote-1', remotes: [{ id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null }] });
  assert.equal((await request).status, 204);
  assert.deepEqual(calls, ['http://first.invalid/api/v1/config']);
});

test('ordinary local transport recovery keeps its document guard through retry', async () => {
  for (const invalidate of [false, true]) {
    const connections = new Connections({
      fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
      findLocal: async () => { throw new Error('discovery unavailable'); }, env: process.env,
      load: async () => ({ activeId: 'local', remotes: [] }), save: async () => undefined,
    });
    await connections.start();
    let target = { origin: 'http://old.invalid', cookie: null as string | null };
    connections.target = () => target;
    const { AttentionContexts, documentScope } = await import('../electron/attentionContext.ts');
    const contexts = new AttentionContexts();
    const current = documentScope(contexts, true);
    let recoveries = 0;
    connections.refreshLocal = async () => {
      recoveries++;
      target = { origin: 'http://new.invalid', cookie: null };
      if (invalidate) contexts.invalidate();
    };
    const calls: string[] = [];
    const response = await forward(new Request('mj://app/api/v1/config', { method: 'PUT', body: '{}' }), connections, async url => {
      calls.push(String(url));
      if (calls.length === 1) throw new Error('connection refused');
      return new Response(null, { status: 204 });
    }, { current, kind: 'ordinary' });
    assert.equal(recoveries, 1);
    assert.equal(response.status, invalidate ? 409 : 204);
    assert.deepEqual(calls, invalidate ? ['http://old.invalid/api/v1/config'] : ['http://old.invalid/api/v1/config', 'http://new.invalid/api/v1/config']);
  }
});

test('remote notification action 401 keeps the ordinary signed-out response', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: 'mj_session=old' },
    ] }), save: async () => undefined,
  });
  await connections.start();
  const response = await forward(new Request('mj://app/api/v1/actions', { method: 'POST', body: '{}' }), connections,
    async () => new Response(null, { status: 401 }),
    { current: () => true, kind: 'notification' });
  assert.equal(response.status, 401);
});

test('a lost response cannot replay terminal input', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => { throw new Error('discovery unavailable'); },
    env: process.env,
    load: async () => ({ activeId: 'local', remotes: [] }),
    save: async () => undefined,
  });
  await connections.start();
  connections.target = () => ({ origin: 'http://localhost', cookie: null });
  let sends = 0;
  const response = await forward(
    new Request('mj://app/api/v1/viewer/sessions/session-1/terminal/shell-1/input', { method: 'POST', body: JSON.stringify({ Bytes: [120, 13] }) }),
    connections,
    async () => { sends++; throw new Error('connection reset after delivery'); },
  );
  assert.equal(response.status, 502);
  assert.equal(sends, 1);
});

test('terminal input is not sent after its daemon selection changes away and back', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), probe: unprobed,
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null },
      { id: 'remote-2', name: 'second', origin: 'http://second.invalid', cookie: null },
    ] }), save: async () => undefined,
  });
  await connections.start();
  let release!: () => void;
  let entered!: () => void;
  const waiting = new Promise<void>(resolve => { release = resolve; });
  const started = new Promise<void>(resolve => { entered = resolve; });
  connections.settled = async () => { entered(); await waiting; };
  let sends = 0;
  const response = forward(
    new Request('mj://app/api/v1/viewer/sessions/session-1/terminal/shell-1/input', { method: 'POST', body: '{}' }),
    connections, async () => { sends++; return new Response(null, { status: 204 }); },
  );
  await started;
  await connections.select('remote-2');
  await connections.select('remote-1');
  release();
  assert.equal((await response).status, 409);
  assert.equal(sends, 0);
});

function deferred<T = void>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { promise, resolve };
}

const input = { name: ' forge ', url: 'forge.invalid:3765', token: 'probe' };
const viewer = () => Response.json({ signed_in: false });

function controlledConnections({ fetch = async () => viewer(), ...options }: Partial<ConstructorParameters<typeof Connections>[0]> = {}) {
  const saves: Persisted[] = [];
  const changes: ConnectionState[] = [];
  const connections: Connections = new Connections({
    env: process.env,
    fetch,
    probe: probeWith(fetch),
    load: async () => ({
      activeId: 'one',
      remotes: ['one', 'two'].map(id => ({ id, name: id, origin: `https://${id}.invalid`, cookie: null })),
    }),
    findLocal: async () => { throw new Error('local unavailable'); },
    save: async state => { saves.push(structuredClone(state)); },
    onChange: () => changes.push(connections.state()),
    ...options,
  });
  return { connections, saves, changes };
}

test('a remote request settles while local discovery is still waiting', async () => {
  const finding = deferred();
  const release = deferred();
  const { connections } = controlledConnections({
    findLocal: async () => { finding.resolve(); await release.promise; throw new Error('local unavailable'); },
  });
  const local = connections.select('local');
  await finding.promise;
  await connections.select('two');
  await connections.settled();
  assert.equal(connections.state().local.status, 'discovering');
  assert.equal(connections.target()?.origin, 'https://two.invalid');
  release.resolve();
  assert.equal(await local, false);
  assert.equal(connections.state().activeId, 'two');
});

test('the remote commit selects before notification and saves serialize across a later selection', async () => {
  const writing = deferred();
  const release = deferred();
  const saves: Persisted[] = [];
  const { connections, changes } = controlledConnections({
    save: async state => {
      saves.push(structuredClone(state));
      writing.resolve();
      await release.promise;
    },
  });
  assert.equal(connections.state().loaded, false);
  await connections.start();
  let committed: string | undefined;
  const probe = connections.connectRemote(input, id => {
    committed = id;
    assert.equal(connections.selectedId, id);
    assert.equal(connections.target()?.origin, 'https://forge.invalid:3765');
    assert.equal(changes.length, 1);
    assert.equal(saves.length, 0);
  });
  await writing.promise;
  assert.ok(committed);
  assert.equal(connections.hasPendingSave(), true);
  assert.equal(changes.at(-1)?.activeId, committed);
  assert.equal(saves[0].activeId, committed);
  assert.equal(saves[0].remotes.at(-1)?.name, 'forge');
  const later = connections.select('two');
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(saves.length, 1);
  release.resolve();
  assert.deepEqual(await probe, { status: 'connected', id: committed, name: 'forge' });
  assert.equal(await later, true);
  await connections.flush();
  assert.equal(connections.hasPendingSave(), false);
  assert.deepEqual(saves.map(state => state.activeId), [committed, 'two']);
});

test('invalid and failed probes leave the saved list and selection untouched', async () => {
  const { connections, saves } = controlledConnections({ fetch: async () => Response.json({ signed_in: 'no' }) });
  await connections.start();
  const before = connections.state();
  for (const url of ['ftp://host', 'http://', input.url]) {
    assert.equal((await connections.connectRemote({ ...input, url })).status, 'error');
  }
  assert.deepEqual(connections.state(), before);
  assert.deepEqual(saves, []);
});

/** Redirects each listed address; every other one answers as a daemon. */
const redirecting = (redirects: Record<string, string>): Fetch => async url =>
  redirects[url] ? new Response(null, { status: 302, headers: { location: redirects[url] } }) : viewer();

test('a redirected address is saved as the origin that answered, once', async () => {
  const { connections, saves } = controlledConnections({
    fetch: redirecting({
      'http://forge.invalid/auth/session': 'https://forge.invalid/auth/session',
      'https://forge.invalid/auth/session': 'https://canonical.invalid/auth/session',
      'http://two.invalid/auth/session': 'https://two.invalid/auth/session',
    }),
  });
  await connections.start();
  const added = await connections.connectRemote({ ...input, name: '', url: 'http://forge.invalid' });
  assert.deepEqual(added, { status: 'connected', id: connections.selectedId, name: 'canonical.invalid' });
  assert.equal(connections.target()?.origin, 'https://canonical.invalid');
  // It ends at a daemon already saved: that one is selected, not a second.
  assert.deepEqual(await connections.connectRemote({ ...input, url: 'http://two.invalid' }), { status: 'connected', id: 'two', name: 'two' });
  assert.deepEqual(saves.at(-1)?.remotes.map(remote => remote.origin), ['https://one.invalid', 'https://two.invalid', 'https://canonical.invalid']);
});

test('a redirect to an address the app could not use, or that drops encryption, saves nothing', async () => {
  const asked: string[] = [];
  const network = redirecting({
    'https://plain.invalid/auth/session': 'http://plain.invalid/auth/session',
    'https://detour.invalid/auth/session': 'https://hop.invalid/auth/session',
    'https://hop.invalid/auth/session': 'http://detour.invalid/auth/session',
    'https://scheme.invalid/auth/session': 'ftp://scheme.invalid/auth/session',
    'https://path.invalid/auth/session': 'https://path.invalid/mjolnir/auth/session',
    'https://query.invalid/auth/session': 'https://query.invalid/auth/session?next=secret',
  });
  const { connections, saves } = controlledConnections({ fetch: (url, init) => { asked.push(url); return network(url, init); } });
  await connections.start();
  const before = connections.state();
  const refusal = async (url: string) => {
    const result = await connections.connectRemote({ ...input, url });
    assert.equal(result.status, 'error');
    return result.status === 'error' ? result.error : '';
  };
  const plaintext = (from: string, to: string) => `${from} redirects to ${to}, which is not encrypted. To connect without encryption, enter that address.`;
  const elsewhere = (from: string, to: string) => `${from} redirects to ${to}, which is not the address of a Mjolnir daemon.`;
  assert.equal(await refusal('plain.invalid'), plaintext('https://plain.invalid', 'http://plain.invalid'));
  assert.equal(await refusal('https://detour.invalid'), plaintext('https://detour.invalid', 'http://detour.invalid'));
  assert.equal(await refusal('https://scheme.invalid'), elsewhere('https://scheme.invalid', 'ftp://scheme.invalid/auth/session'));
  // Refused before the address is asked, not after.
  assert.deepEqual(asked.filter(url => !url.startsWith('https:')), []);
  assert.equal(await refusal('https://path.invalid'), elsewhere('https://path.invalid', 'https://path.invalid/mjolnir/auth/session'));
  assert.equal(await refusal('https://query.invalid'), elsewhere('https://query.invalid', 'https://query.invalid/auth/session'));
  assert.deepEqual(connections.state(), before);
  assert.deepEqual(saves, []);
});

for (const action of ['cancel', 'reselect', 'replace']) {
  test(`a late successful response cannot commit after ${action}`, async () => {
    const started = deferred<AbortSignal>();
    const late = deferred<Response>();
    const { connections, saves } = controlledConnections({
      fetch: async (url, init) => {
        if (url === 'https://two.invalid/auth/session') return viewer();
        started.resolve(init!.signal!);
        return late.promise;
      },
    });
    const probe = connections.connectRemote(input);
    const signal = await started.promise;
    const before = connections.state();
    const scope = connections.selectionScope();
    connections.cancelConnect('other');
    assert.equal(signal.aborted, false);
    if (action === 'cancel') connections.cancelConnect(input.token);
    if (action === 'reselect') await connections.select('one');
    if (action === 'replace') await connections.connectRemote({ ...input, url: 'two.invalid', token: 'new' });
    assert.equal(signal.aborted, true);
    late.resolve(viewer());
    assert.equal((await probe).status, 'cancelled');
    assert.equal(scope(), action === 'cancel');
    assert.equal(saves.length, action === 'cancel' ? 0 : 1);
    assert.deepEqual(connections.state().connections, before.connections);
    if (action === 'cancel') assert.deepEqual(connections.state(), before);
  });
}

for (const action of ['select', 'remove']) {
  test(`${action} arms local discovery before commit and lets a remote take over without waiting`, async () => {
    const finding = deferred();
    const release = deferred();
    const writing = deferred();
    const releaseSave = deferred();
    let committed = false;
    const { connections, changes } = controlledConnections({
      save: async () => { writing.resolve(); await releaseSave.promise; },
      findLocal: async () => { finding.resolve(); await release.promise; throw new Error('local unavailable'); },
    });
    const onCommit = () => {
      committed = true;
      const state = connections.state();
      assert.equal(state.selectedId, 'local');
      assert.equal(state.activeId, null);
      assert.equal(state.local.status, 'discovering');
      assert.equal(state.connections.some(item => item.id === 'one'), action === 'select');
    };
    const local = action === 'select' ? connections.select('local', onCommit) : connections.remove('one', onCommit);
    await Promise.all([finding.promise, writing.promise]);
    assert.equal(committed, true);
    assert.equal(changes.at(-1)?.local.status, 'discovering');
    const remote = connections.select('two');
    releaseSave.resolve();
    assert.equal(await remote, true);
    await connections.settled();
    assert.equal(connections.target()?.origin, 'https://two.invalid');
    release.resolve();
    assert.equal(await local, false);
  });
}
