import assert from 'node:assert/strict';
import { test } from 'node:test';
import { Connections, type ConnectionState, type Persisted } from '../electron/connections.ts';
import { forward } from '../electron/proxy.ts';
import { installMjolnir } from '../electron/installer.ts';
import { fakeMj, startFakeDaemon } from './fake-daemon.ts';

async function setup(code = '111111', options: { notices?: string[]; predatesLocalSignIn?: boolean } = {}) {
  const daemon = await startFakeDaemon(code);
  daemon.predatesLocalSignIn = options.predatesLocalSignIn ?? false;
  const mj = await fakeMj();
  await mj.point(daemon, options.notices);
  let saved: Persisted = { activeId: null, remotes: [] };
  // Every state the window would be sent, in order.
  const seen: ConnectionState[] = [];
  const connections: Connections = new Connections({
    fetch: (url, init) => fetch(url, init),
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
test('while mj waits for the daemon the window hears what it reports, then the app is signed in', async () => {
  const notice = 'Mjolnir daemon 4242 has been starting for 30s; still waiting.';
  const { daemon, mj, connections, seen, started } = await setup('222222', { notices: [notice] });
  try {
    const deadline = Date.now() + 10_000;
    while (!seen.some(state => state.progress?.detail === notice)) {
      assert.ok(Date.now() < deadline, `the notice never reached the window: ${JSON.stringify(seen)}`);
      await new Promise(resolve => setTimeout(resolve, 20));
    }
    // Still waiting: nothing is signed in yet, and no failure is shown.
    assert.equal(daemon.signIns, 0);
    assert.equal(connections.state().error, null);
    await mj.point(daemon);
    await started;
    await connections.settled();
    assert.equal(daemon.signIns, 1);
    const last = connections.state();
    assert.equal(last.progress, null);
    assert.equal(last.error, null);
    // The attempt's steps, in order, each once however often it was reported.
    const steps = seen.map(state => state.progress?.step ?? 'done').filter((step, index, all) => step !== all[index - 1]);
    assert.deepEqual(steps.slice(steps.indexOf('finding')), ['finding', 'daemon', 'signing-in', 'done']);
  } finally {
    await daemon.close();
  }
});

// A desktop app that updated itself past the `mj` on the computer meets a
// daemon without the local sign-in. That is not a dead end: the window offers
// to update Mjolnir.
test('a daemon older than the app is reported as outdated, not as a failure to connect', async () => {
  const { daemon, connections } = await setup('333333', { predatesLocalSignIn: true });
  try {
    const state = connections.state();
    assert.equal(state.outdated, true);
    assert.equal(state.notInstalled, false);
    assert.match(state.error ?? '', /older than this app/);
    assert.equal(daemon.signIns, 0);
  } finally {
    await daemon.close();
  }
});

test('signs in to the local daemon and keeps the session away from the renderer', async () => {
  const { daemon, call } = await setup();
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

test('a restarted local daemon is found once and refused requests are sent again unchanged', async () => {
  const { daemon, mj, connections, call } = await setup();
  const restarted = await startFakeDaemon('222222');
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

test('a session the local daemon no longer accepts is replaced and the request retried', async () => {
  const { daemon, call } = await setup();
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

test('a renewed session cookie replaces the old one for the next request', async () => {
  const { daemon, call } = await setup();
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

test('an event stream is delivered as it arrives, not when it ends', async () => {
  const { daemon, call } = await setup();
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

test('a remote daemon is never rediscovered or signed in to behind the person\'s back', async () => {
  const { daemon, mj, connections, call, saved } = await setup();
  const remote = await startFakeDaemon('999999');
  try {
    assert.equal(await connections.add({ name: 'forge', url: remote.origin }), null);
    const id = connections.state().connections.find(item => !item.local)!.id;
    await connections.select(id);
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
    assert.equal(await connections.add({ name: 'nothing', url: 'http://127.0.0.1:9' }).then(Boolean), true);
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
    fetch: async () => new Response(null, { status: 204 }),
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
    fetch: async () => new Response(null, { status: 204 }),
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
    { current: () => connections.selectedId === 'remote-1' },
  );

  await started;
  await connections.select('remote-2');
  releaseAdmission();

  const refused = await response;
  assert.equal(refused.status, 409);
  assert.equal(sends, 0);
});

test('a lost AFK response cannot replay the lock after the operator has returned', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }),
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
    new Request('mj://app/api/v1/actions', { method: 'POST', body: JSON.stringify({ action: 'set-operator-away', away: true }) }),
    connections,
    async () => {
      sends++;
      throw new Error('connection reset after delivery');
    },
    { current: () => true },
  );
  assert.equal(response.status, 502);
  assert.equal(sends, 1);
});

test('lock AFK retries only a marked upgrade refusal while its connection remains selected', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }),
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [
      { id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null },
      { id: 'remote-2', name: 'second', origin: 'http://second.invalid', cookie: null },
    ] }),
    save: async () => undefined,
  });
  await connections.start();
  const { setOperatorAway } = await import('../electron/lockAfk.ts');
  const requests: string[] = [];
  const fetchImpl = async (url: string | URL | Request, init?: RequestInit) => {
    requests.push(`${init?.method} ${new URL(String(url)).pathname}`);
    if (requests.length === 1) return new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
    return new Response(null, { status: 204 });
  };
  const response = await setOperatorAway('mj://app', connections, fetchImpl, () => connections.selectedId === 'remote-1', async () => {});
  assert.equal(response?.status, 204);
  assert.deepEqual(requests, ['POST /api/v1/actions', 'GET /', 'POST /api/v1/actions']);

  requests.length = 0;
  const scope = connections.selectionScope();
  const stopped = await setOperatorAway('mj://app', connections, fetchImpl, scope, async () => { await connections.select('remote-2'); await connections.select('remote-1'); });
  assert.equal(stopped, null);
  assert.deepEqual(requests, ['POST /api/v1/actions']);
});

test('lock AFK never retries an ordinary refusal or an ambiguous transport failure', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }), findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [{ id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null }] }),
    save: async () => undefined,
  });
  await connections.start();
  const { setOperatorAway } = await import('../electron/lockAfk.ts');
  for (const lost of [false, true]) {
    let sends = 0;
    const response = await setOperatorAway('mj://app', connections, async () => {
      sends++;
      if (lost) throw new Error('response lost');
      return new Response(null, { status: 503 });
    }, () => true, async () => {});
    assert.equal(response?.status, lost ? 502 : 503);
    assert.equal(sends, 1);
  }
});

test('lock AFK reports when local rediscovery cannot restore the target', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }),
    findLocal: async () => { throw new Error('discovery unavailable'); }, env: process.env,
    load: async () => ({ activeId: 'local', remotes: [] }), save: async () => undefined,
  });
  await connections.start();
  let target: { origin: string; cookie: string | null } | null = { origin: 'http://localhost', cookie: null };
  connections.target = () => target;
  connections.refreshLocal = async () => { target = null; };
  let sends = 0;
  const { setOperatorAway } = await import('../electron/lockAfk.ts');
  await assert.rejects(setOperatorAway('mj://app', connections, async (_url, init) => {
    sends++;
    if (init?.method === 'POST') return new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
    throw new Error('daemon stopped');
  }, connections.selectionScope(), async () => {}), /discovery unavailable/);
  assert.equal(sends, 2);
});

test('lock AFK safely rediscovers a local daemon while probing the upgrade', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }),
    findLocal: async () => { throw new Error('discovery unavailable'); }, env: process.env,
    load: async () => ({ activeId: 'local', remotes: [] }), save: async () => undefined,
  });
  await connections.start();
  let target = { origin: 'http://old.invalid', cookie: null as string | null };
  connections.target = () => target;
  connections.refreshLocal = async () => { target = { origin: 'http://new.invalid', cookie: null }; };
  const calls: string[] = [];
  const { setOperatorAway } = await import('../electron/lockAfk.ts');
  const response = await setOperatorAway('mj://app', connections, async (url, init) => {
    calls.push(`${init?.method} ${url}`);
    if (calls.length === 1) return new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
    if (calls.length === 2) throw new Error('old daemon stopped');
    return new Response(null, { status: 204 });
  }, connections.selectionScope(), async () => {});
  assert.equal(response?.status, 204);
  assert.deepEqual(calls, ['POST http://old.invalid/api/v1/actions', 'GET http://old.invalid/', 'GET http://new.invalid/', 'POST http://new.invalid/api/v1/actions']);
});

test('unlock during an upgrade probe prevents the refused lock from being resent', async () => {
  const connections = new Connections({
    fetch: async () => new Response(null, { status: 204 }),
    findLocal: async () => ({ path: 'mj', prefix: [] }), env: process.env,
    load: async () => ({ activeId: 'remote-1', remotes: [{ id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null }] }),
    save: async () => undefined,
  });
  await connections.start();
  const lock = new AbortController();
  const selection = connections.selectionScope();
  let releaseProbe!: () => void;
  let probeStarted!: () => void;
  const started = new Promise<void>(resolve => { probeStarted = resolve; });
  const blocked = new Promise<void>(resolve => { releaseProbe = resolve; });
  const calls: string[] = [];
  const { setOperatorAway } = await import('../electron/lockAfk.ts');
  const operation = setOperatorAway('mj://app', connections, async (_url, init) => {
    calls.push(String(init?.method));
    if (init?.method === 'POST') return new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } });
    probeStarted();
    await blocked;
    return new Response(null, { status: 204 });
  }, () => !lock.signal.aborted && selection(), async () => {});
  await started;
  lock.abort();
  releaseProbe();
  assert.equal(await operation, null);
  assert.deepEqual(calls, ['POST', 'GET']);
});

test('a lock before initial selection loads retains that selection and expires on a concurrent change', async () => {
  for (const change of [false, true]) {
    let release!: (state: Persisted) => void;
    const loading = new Promise<Persisted>(resolve => { release = resolve; });
    const connections = new Connections({
      fetch: async () => new Response(null, { status: 204 }),
      findLocal: async () => { throw new Error('no local daemon'); }, env: process.env,
      load: () => loading, save: async () => undefined,
    });
    const selected = connections.selectionScope();
    const { setOperatorAway } = await import('../electron/lockAfk.ts');
    const calls: string[] = [];
    const operation = setOperatorAway('mj://app', connections, async url => {
      calls.push(String(url));
      return new Response(null, { status: 204 });
    }, selected);
    if (change) await connections.select('local');
    release({ activeId: 'remote-1', remotes: [{ id: 'remote-1', name: 'first', origin: 'http://first.invalid', cookie: null }] });
    const response = await operation;
    assert.equal(response?.status ?? null, change ? null : 204);
    assert.deepEqual(calls, change ? [] : ['http://first.invalid/api/v1/actions']);
  }
});
