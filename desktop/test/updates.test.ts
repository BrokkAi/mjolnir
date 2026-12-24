import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { test, type TestContext } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Connections, type ConnectionProgress, type Persisted } from '../electron/connections.ts';
import { parseUpdate } from '../electron/daemon.ts';
import { MjSync, type Notice } from '../electron/updates.ts';
import { fakeMj, probeWith, startFakeDaemon } from './fake-daemon.ts';

const ENDPOINT = 'daemon endpoint --json';
const UPDATE = 'update --to 3.5.0 --json';

/** An app of release 3.5.0 that has not connected yet, and the `mj` it finds. */
async function setup(t: TestContext, options: { release?: string | null; installersOwn?: boolean; update?: string; install?: () => Promise<string | null> } = {}) {
  const daemon = await startFakeDaemon('111111');
  t.after(() => daemon.close());
  const mj = await fakeMj(t);
  await mj.point(daemon);
  if (options.update) await mj.answerUpdate(options.update);
  const saved: Persisted = { activeId: null, remotes: [] };
  const notices: Notice[] = [];
  let installed = 0;
  const sync = new MjSync({
    release: options.release === undefined ? '3.5.0' : options.release,
    env: { ...process.env, MJ_BIN: undefined },
    installerDirectory: options.installersOwn ? dirname(mj.command.path) : null,
    install: async onLine => {
      installed += 1;
      onLine('installing for linux/x86_64');
      return (await options.install?.()) ?? null;
    },
    notify: notice => notices.push(notice),
  });
  const steps: Pick<ConnectionProgress, 'step' | 'detail'>[] = [];
  const connections: Connections = new Connections({
    fetch: (url, init) => fetch(url, init),
    probe: probeWith((url, init) => fetch(url, init)),
    findLocal: async () => mj.command,
    beforeDaemon: (command, onProgress) => sync.run(command, onProgress),
    env: process.env,
    load: async () => saved,
    save: async () => undefined,
    onChange: () => {
      const { local } = connections.state();
      if (local.status === 'discovering') steps.push({ step: local.progress.step, detail: local.progress.detail });
    },
  });
  return { daemon, mj, connections, steps, notices, installed: () => installed };
}

// `mj update --json` prints one of these lines. The Go test
// TestUpdateReportsAreTheLinesTheDesktopAppReads prints them from the command's
// own code and compares with the same file.
test('every report `mj update --json` prints is one the app reads', async () => {
  const fixture = join(dirname(fileURLToPath(import.meta.url)), 'fixtures', 'mj-update-reports.jsonl');
  const lines = (await readFile(fixture, 'utf8')).split('\n').filter(Boolean);
  assert.deepEqual(lines.map(parseUpdate), [
    { outcome: 'up_to_date', current: '3.4.0' },
    { outcome: 'updated', current: '3.4.0', latest: '3.5.0' },
    { outcome: 'manual', current: '3.4.0', latest: '3.5.0', command: 'npx -y @brokkai/mjolnir@latest' },
    { outcome: 'development_build', current: '3.4.0' },
  ]);
  assert.throws(() => parseUpdate('{"outcome":"updated","current":"3.4.0"}'), /cannot read/);
});

// Hard-won: 9646cc72ec: the app installed the latest `mj` every hour and replaced the running daemon under an open window.
test('`mj` is brought to the release of the app before the daemon is asked for, and never again while the app runs', async t => {
  const { daemon, mj, connections, steps, notices } = await setup(t, { update: '{"outcome":"updated","current":"3.4.0","latest":"3.5.0"}' });
  try {
    await connections.start();
    assert.deepEqual(await mj.calls(), [UPDATE, ENDPOINT]);
    assert.equal(connections.state().local.status, 'ready');
    assert.deepEqual(notices, [{ kind: 'info', text: 'Mjolnir was updated to 3.5.0.' }]);
    // The window shows what `mj` says it does, without the package manager's own output.
    assert.deepEqual(steps, [
      { step: 'finding', detail: null },
      { step: 'updating', detail: 'running the package manager' },
      { step: 'daemon', detail: null },
      { step: 'signing-in', detail: null },
    ]);

    // The daemon is found again each time it restarts or refuses a session.
    await connections.refreshLocal();
    await connections.refreshLocal();
    assert.deepEqual(await mj.calls(), [UPDATE, ENDPOINT, ENDPOINT, ENDPOINT]);
    assert.equal(notices.length, 1);
  } finally {
    await daemon.close();
  }
});

test('an app that no release made, or whose update checks are off, leaves `mj` as it is', async t => {
  const { daemon, mj, connections, notices } = await setup(t, { release: null, update: '{"outcome":"updated","current":"3.4.0","latest":"3.5.0"}' });
  try {
    await connections.start();
    assert.deepEqual(await mj.calls(), [ENDPOINT]);
    assert.deepEqual(notices, []);
  } finally {
    await daemon.close();
  }
});

test('an `mj` that could not be updated still connects, and the person is told why once', async t => {
  const { daemon, mj, connections, notices } = await setup(t, { update: 'not a report' });
  try {
    await connections.start();
    await connections.refreshLocal();
    assert.equal(connections.state().local.status, 'ready');
    assert.equal(daemon.signIns, 2);
    assert.deepEqual(await mj.calls(), [UPDATE, ENDPOINT, ENDPOINT]);
    assert.equal(notices.length, 1);
    assert.equal(notices[0]?.kind, 'error');
    assert.match(notices[0]?.text ?? '', /^Could not update Mjolnir to 3\.5\.0.*cannot read/s);
  } finally {
    await daemon.close();
  }
});

// An `mj` from before `mj update --to` exits with status 2. Outside the
// release installer's directory (npm, Homebrew, the `mj` that opened the app),
// running the installer would leave a second copy beside the one in use.
test('an `mj` that cannot update itself and is not the installer\'s is left alone, and the person told', async t => {
  const { daemon, connections, notices, installed } = await setup(t);
  try {
    await connections.start();
    assert.equal(installed(), 0);
    assert.equal(connections.state().local.status, 'ready');
    assert.equal(notices.length, 1);
    assert.match(notices[0]?.text ?? '', /too old to update itself/);
  } finally {
    await daemon.close();
  }
});

test('the installer replaces its own `mj` that cannot update itself, and its failure is reported without losing the connection', async t => {
  const { daemon, connections, steps, notices, installed } = await setup(t, { installersOwn: true });
  try {
    await connections.start();
    assert.equal(installed(), 1);
    assert.deepEqual(steps.filter(step => step.step === 'updating'), [{ step: 'updating', detail: 'installing for linux/x86_64' }]);
    assert.deepEqual(notices, [{ kind: 'info', text: 'Mjolnir was updated to 3.5.0.' }]);
    await connections.refreshLocal();
    assert.equal(installed(), 1);
  } finally {
    await daemon.close();
  }

  const failing = await setup(t, { installersOwn: true, install: async () => 'The Mjolnir installer failed (exit 3).' });
  try {
    await failing.connections.start();
    assert.equal(failing.connections.state().local.status, 'ready');
    assert.equal(failing.notices.length, 1);
    assert.equal(failing.notices[0]?.kind, 'error');
    assert.match(failing.notices[0]?.text ?? '', /The Mjolnir installer failed \(exit 3\)\.$/);
  } finally {
    await failing.daemon.close();
  }
});
