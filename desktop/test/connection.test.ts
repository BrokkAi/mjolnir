import assert from 'node:assert/strict';
import { test } from 'node:test';
import { Connections, type Persisted } from '../electron/connections.ts';
import { parseApiInfo, parseViewerCode, DaemonError } from '../electron/daemon.ts';
import { forward } from '../electron/proxy.ts';
import { installMjolnir } from '../electron/installer.ts';
import { fakeMj, startFakeDaemon } from './fake-daemon.ts';

async function setup(code = '111111') {
  const daemon = await startFakeDaemon(code);
  const mj = await fakeMj();
  await mj.point(daemon);
  let saved: Persisted = { activeId: null, remotes: [] };
  const connections = new Connections({
    fetch: (url, init) => fetch(url, init),
    findLocal: async () => mj.command,
    env: process.env,
    load: async () => saved,
    save: async state => {
      saved = structuredClone(state);
    },
  });
  await connections.start();
  const call = (path: string, init?: RequestInit) =>
    forward(new Request('mj://app' + path, init), connections, (url, options) => fetch(url, options));
  return { daemon, mj, connections, call, saved: () => saved };
}

// The text both implementations print; captured from real builds of each at
// 3.0.0. The app reads the viewer code from this line and nothing else.
const STATUS_RUST =
  'Mjolnir daemon 46254 (version 3.0.0+551f7959, committed 2026-12-09 10:47:40 UTC, built 2026-12-09 10:53:46 UTC) started 2026-12-09T11:11:37Z; 0 attached clients; web viewer http://127.0.0.1:38527/; viewer code 576052; local only because Tailscale HTTPS is unavailable: tailscale CLI not found in PATH or the macOS app bundle\nThis daemon runs this build.\n';
const STATUS_GO =
  'Mjolnir daemon 30037 (version 3.0.0+551f7959, committed 2026-12-09 10:47:40 UTC, built 2026-12-09 10:52:07 UTC) started 2026-12-09T10:52:43Z; 0 attached clients; web viewer http://127.0.0.1:38739/; viewer code 756652; local only because Tailscale HTTPS is unavailable: tailscale CLI not found in PATH or the macOS app bundle\n';

test('reads the viewer code from the status line of the Rust and the Go daemon', () => {
  assert.equal(parseViewerCode(STATUS_RUST), '576052');
  assert.equal(parseViewerCode(STATUS_GO), '756652');
  assert.equal(parseApiInfo('{\n  "base_url": "http://127.0.0.1:42335/api/v1"\n}\n'), 'http://127.0.0.1:42335');
});

test('a daemon without a viewer is reported with what it printed, not as a missing code', () => {
  assert.throws(
    () => parseViewerCode('Mjolnir daemon 9 (version 3.0.0) started now; 0 attached clients; web viewer disabled\n'),
    (error: unknown) => error instanceof DaemonError && error.message.includes('web viewer disabled'),
  );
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
