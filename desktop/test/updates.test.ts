import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Connections, type Persisted } from '../electron/connections.ts';
import { parseUpdate } from '../electron/daemon.ts';
import { MjUpdater, type Notice } from '../electron/updates.ts';
import { fakeMj, startFakeDaemon } from './fake-daemon.ts';

async function setup(options: { installersOwn?: boolean } = {}) {
  const daemon = await startFakeDaemon('111111');
  const mj = await fakeMj();
  await mj.point(daemon);
  const saved: Persisted = { activeId: null, remotes: [] };
  const connections = new Connections({
    fetch: (url, init) => fetch(url, init),
    findLocal: async () => mj.command,
    env: process.env,
    load: async () => saved,
    save: async () => undefined,
  });
  await connections.start();
  const notices: Notice[] = [];
  const installs: (() => Promise<string | null>)[] = [];
  let installed = 0;
  const updater = new MjUpdater({
    findLocal: async () => mj.command,
    env: { ...process.env, MJ_BIN: undefined },
    installerDirectory: options.installersOwn ? dirname(mj.command.path) : null,
    install: async () => {
      installed += 1;
      return (await installs.shift()?.()) ?? null;
    },
    reconnect: () => connections.refreshLocal(),
    notify: notice => notices.push(notice),
  });
  return { daemon, mj, connections, updater, notices, installs, installed: () => installed };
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

test('an `mj` that updated itself has its daemon found again once, and a current one changes nothing', async () => {
  const { daemon, mj, updater, notices } = await setup();
  try {
    const before = await mj.runs();
    await mj.answerUpdate('{"outcome":"updated","current":"3.4.0","latest":"3.5.0"}');
    // Two checks asked for at once are one check.
    await Promise.all([updater.check(), updater.check()]);
    assert.equal((await mj.runs()) - before, 1);
    assert.equal(daemon.signIns, 2);
    assert.deepEqual(notices, [{ kind: 'info', text: 'Mjolnir was updated to 3.5.0.' }]);

    await mj.answerUpdate('{"outcome":"up_to_date","current":"3.5.0"}');
    await updater.check();
    assert.equal((await mj.runs()) - before, 1);
    assert.equal(notices.length, 1);
  } finally {
    await daemon.close();
  }
});

test('a check that fails the same way every hour is reported once, and again after it has worked', async () => {
  const { daemon, mj, updater, notices } = await setup();
  try {
    await mj.answerUpdate('not a report');
    await updater.check();
    await updater.check();
    assert.equal(notices.length, 1);
    assert.equal(notices[0]?.kind, 'error');
    assert.match(notices[0]?.text ?? '', /^Could not update Mjolnir: .*cannot read/s);
    await mj.answerUpdate('{"outcome":"up_to_date","current":"3.4.0"}');
    await updater.check();
    await mj.answerUpdate('not a report');
    await updater.check();
    assert.equal(notices.length, 2);
  } finally {
    await daemon.close();
  }
});

// An `mj` from before `mj update` exits with status 2. Outside the release
// installer's directory (npm, Homebrew, the `mj` that opened the app), running
// the installer would leave a second copy beside the one in use.
test('an `mj` that cannot update itself and is not the installer\'s is left alone, and the person told once', async () => {
  const { daemon, mj, updater, notices, installed } = await setup();
  try {
    const before = await mj.runs();
    await updater.check();
    await updater.check();
    assert.equal(installed(), 0);
    assert.equal(await mj.runs(), before);
    assert.equal(notices.length, 1);
    assert.match(notices[0]?.text ?? '', /too old to update itself/);
  } finally {
    await daemon.close();
  }
});

test('the installer replaces its own `mj` that cannot update itself, once, and its failure is reported', async () => {
  const { daemon, mj, updater, notices, installs, installed } = await setup({ installersOwn: true });
  try {
    const before = await mj.runs();
    // The release the installer found is no newer: `mj` still cannot update itself.
    installs.push(async () => null);
    await updater.check();
    assert.equal(installed(), 1);
    assert.equal((await mj.runs()) - before, 1);
    assert.deepEqual(notices, [{ kind: 'info', text: 'Mjolnir was updated to the latest release.' }]);
    // The next check does not run the installer again for the same release.
    await updater.check();
    await updater.check();
    assert.equal(installed(), 1);
    assert.equal(notices.length, 2);
    assert.match(notices[1]?.text ?? '', /too old to update itself/);
  } finally {
    await daemon.close();
  }

  const failing = await setup({ installersOwn: true });
  try {
    failing.installs.push(async () => 'The Mjolnir installer failed (exit 3).');
    const before = await failing.mj.runs();
    await failing.updater.check();
    assert.deepEqual(failing.notices, [{ kind: 'error', text: 'Could not update Mjolnir: The Mjolnir installer failed (exit 3).' }]);
    // Nothing was replaced, so the daemon is not looked for again.
    assert.equal(await failing.mj.runs(), before);
  } finally {
    await failing.daemon.close();
  }
});
