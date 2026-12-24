// scripts/install.sh installs the Go build from a checkout. These tests run
// the real script in a checkout whose go/scripts/build.sh and `go` are
// stand-ins (scripts/lib/source-build-fixture.mjs), so they cover what the
// script decides: what lands where, in which order, and what a failure or a
// second build leaves behind. checks.yml also runs the script for real.
import assert from 'node:assert/strict';
import { existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fixture, until } from './lib/source-build-fixture.mjs';

const NAMES = ['mj-worker', 'mj-worker-x86_64-unknown-linux-musl', 'mj-worker-aarch64-unknown-linux-musl',
  'mj-worker-x86_64-apple-darwin', 'mj-worker-aarch64-apple-darwin', 'mj-worker-x86_64-pc-windows-msvc.exe', 'mj-voice-worker', 'mj'];

for (const failure of ['voice', 'host/host', 'linux/arm64', 'darwin/arm64', 'windows/amd64']) {
  test(`a failed ${failure} build preserves an existing installation`, () => {
    const f = fixture();
    try {
      mkdirSync(path.dirname(f.installed('mj')), { recursive: true });
      mkdirSync(path.dirname(f.earlier('mj')), { recursive: true });
      for (const name of NAMES) writeFileSync(f.installed(name), `previous ${name}`);
      // An install in Cargo's bin directory, where this script used to
      // install, is the one in use until a new one has replaced it.
      for (const name of NAMES) writeFileSync(f.earlier(name), `earlier ${name}`);
      const result = f.run('install', [], { FAIL_BUILD: failure });
      assert.notEqual(result.status, 0, result.stderr);
      assert.match(result.stderr, new RegExp(`${failure}-failed`));
      for (const name of NAMES) assert.equal(readFileSync(f.installed(name), 'utf8'), `previous ${name}`);
      for (const name of NAMES) assert.equal(readFileSync(f.earlier(name), 'utf8'), `earlier ${name}`);
      assert.deepEqual(readdirSync(path.dirname(f.installed('mj'))).sort(), [...NAMES].sort());
    } finally { rmSync(f.root, { recursive: true, force: true }); }
  });
}

for (const [os, arch, x86_64, aarch64, macX86, macArm] of [
  // A Linux machine's own worker is the static worker for its architecture.
  ['Linux', 'x86_64', 'worker host/host', 'worker linux/arm64', 'worker darwin/amd64', 'worker darwin/arm64'],
  ['Linux', 'aarch64', 'worker linux/amd64', 'worker host/host', 'worker darwin/amd64', 'worker darwin/arm64'],
  ['Darwin', 'arm64', 'worker linux/amd64', 'worker linux/arm64', 'worker darwin/amd64', 'worker host/host'],
  ['Darwin', 'x86_64', 'worker linux/amd64', 'worker linux/arm64', 'worker host/host', 'worker darwin/arm64'],
]) {
  test(`${os} ${arch} installs mj with its helper and workers, and not as a development build`, () => {
    const f = fixture(os, arch);
    try {
      // A previous release may have left remote Mac workers beside mj.
      mkdirSync(path.dirname(f.installed('mj')), { recursive: true });
      for (const name of ['mj-worker-x86_64-apple-darwin', 'mj-worker-aarch64-apple-darwin']) {
        writeFileSync(f.installed(name), 'stale worker');
      }
      const result = f.run('install');
      assert.equal(result.status, 0, result.stderr);
      assert.equal(result.stdout, 'mj test\n');

      // Companions land before `mj`, so nothing starts the new controller
      // beside an older worker.
      const order = result.stderr.split('\n').filter(line => line.startsWith('Installed '))
        .map(line => path.basename(line.slice('Installed '.length)));
      assert.deepEqual(order, NAMES);
      assert.deepEqual(readdirSync(path.dirname(f.installed('mj'))).sort(), [...NAMES].sort());
      assert.equal(readFileSync(f.installed('mj-worker'), 'utf8'), 'worker host/host\n');
      assert.equal(readFileSync(f.installed('mj-worker-x86_64-unknown-linux-musl'), 'utf8'), `${x86_64}\n`);
      assert.equal(readFileSync(f.installed('mj-worker-aarch64-unknown-linux-musl'), 'utf8'), `${aarch64}\n`);
      assert.equal(readFileSync(f.installed('mj-worker-x86_64-apple-darwin'), 'utf8'), `${macX86}\n`);
      assert.equal(readFileSync(f.installed('mj-worker-aarch64-apple-darwin'), 'utf8'), `${macArm}\n`);
      assert.equal(readFileSync(f.installed('mj-worker-x86_64-pc-windows-msvc.exe'), 'utf8'), 'worker windows/amd64\n');
      assert.equal(readFileSync(f.installed('mj-voice-worker'), 'utf8'), 'voice helper\n');

      // go/scripts/build.sh marked the directory it built in. The mark makes
      // `mj` refuse the default instance, and `mj` looks for it beside itself
      // and one directory up, so neither place of the installation has one.
      assert.equal(f.builds().filter(build => build.tool === 'build.sh').length > 0, true);
      assert.equal(existsSync(path.join(f.installRoot, 'bin/.mj-development-build')), false);
      assert.equal(existsSync(path.join(f.installRoot, '.mj-development-build')), false);
      // Nothing is left of the staging directory, and the developer's own
      // build in go/bin was not written.
      assert.deepEqual(readdirSync(path.join(f.root, 'go/bin')), ['.source-build.lock']);
    } finally { rmSync(f.root, { recursive: true, force: true }); }
  });
}

test('an install replaces the one this script used to put in Cargo\'s bin directory', () => {
  const f = fixture();
  try {
    // Cargo's bin directory usually comes earlier on PATH, so a copy left
    // there would go on running as `mj`. Only Mjolnir's files are removed.
    mkdirSync(path.dirname(f.earlier('mj')), { recursive: true });
    for (const name of [...NAMES, 'rustc']) writeFileSync(f.earlier(name), `earlier ${name}`, { mode: 0o755 });
    const record = path.join(f.root, 'home/.cache/mjolnir-installer/checksums/mj.sha256');
    mkdirSync(path.dirname(record), { recursive: true });
    writeFileSync(record, 'the release this replaces\n');
    const earlierBin = path.dirname(f.earlier('mj'));
    const result = f.run('install', [], { PATH: `${f.tools}:${earlierBin}:/usr/bin:/bin` });
    assert.equal(result.status, 0, result.stderr);
    assert.equal(result.stdout, 'mj test\n');
    assert.deepEqual(readdirSync(earlierBin), ['rustc']);
    assert.deepEqual(readdirSync(path.dirname(f.installed('mj'))).sort(), [...NAMES].sort());
    for (const name of NAMES) assert.match(result.stderr, new RegExp(`Removed ${f.earlier(name)}, `));
    // The release installer would otherwise take its last install to be
    // what is still there, and skip.
    assert.equal(existsSync(record), false);
    // Nothing on PATH is `mj` now, and the script says how to change that.
    assert.match(result.stderr, new RegExp(`${path.dirname(f.installed('mj'))} is not on PATH`));

    // An installation directory that is Cargo's own keeps what was installed.
    const same = f.run('install', [], { MJOLNIR_INSTALL_DIR: earlierBin, PATH: `${f.tools}:${earlierBin}:/usr/bin:/bin` });
    assert.equal(same.status, 0, same.stderr);
    assert.doesNotMatch(same.stderr, /Removed|on PATH/);
    assert.deepEqual(readdirSync(earlierBin).sort(), [...NAMES, 'rustc'].sort());
  } finally { rmSync(f.root, { recursive: true, force: true }); }
});

// The release installer skips its download while this record matches, so it must
// not outlive the first file that is replaced (#2455).
test('an install that stops part way leaves no record of the release it replaced', () => {
  const f = fixture();
  try {
    mkdirSync(path.dirname(f.installed('mj')), { recursive: true });
    for (const name of NAMES) writeFileSync(f.installed(name), `previous ${name}`);
    const record = path.join(f.root, 'home/.cache/mjolnir-installer/checksums/mj.sha256');
    mkdirSync(path.dirname(record), { recursive: true });
    writeFileSync(record, 'the release this replaces\n');
    // A directory where the new `mj` is copied to makes its rename fail.
    mkdirSync(`${f.installed('mj')}.next`);
    const result = f.run('install');
    assert.notEqual(result.status, 0, result.stderr);
    assert.equal(readFileSync(f.installed('mj-worker'), 'utf8'), 'worker host/host\n');
    assert.equal(readFileSync(f.installed('mj'), 'utf8'), 'previous mj');
    assert.equal(existsSync(record), false);
  } finally { rmSync(f.root, { recursive: true, force: true }); }
});

test('an option of the Cargo scripts is refused by name and nothing is built or installed', () => {
  const f = fixture();
  try {
    mkdirSync(path.dirname(f.installed('mj')), { recursive: true });
    writeFileSync(f.installed('mj'), 'previous mj');
    for (const [args, said] of [
      [['--profile', 'dev'], /--profile was a Cargo option.*MJ_GO_OPTIMIZE=0/],
      [['--release'], /--release was a Cargo option/],
      [['--target-dir', 'elsewhere'], /--target-dir was a Cargo option.*GOCACHE/],
      [['--features', 'test-hooks'], /unexpected argument --features/],
    ]) {
      const result = f.run('install', args);
      assert.equal(result.status, 2, result.stderr);
      assert.match(result.stderr, said);
    }
    assert.deepEqual(f.builds(), []);
    assert.equal(readFileSync(f.installed('mj'), 'utf8'), 'previous mj');
  } finally { rmSync(f.root, { recursive: true, force: true }); }
});

// Two builds of one checkout share go/scripts/build.sh's worker stamp and the
// staging directory, so the second must not start until the first is done.
test('a second install waits for the one that is building and then installs', async () => {
  const f = fixture();
  try {
    const gate = path.join(f.root, 'hold-the-first-build');
    writeFileSync(gate, '');
    const first = f.start('install', [], { BLOCK_BUILD: gate });
    await until(() => f.builds().some(build => build.tool === 'build.sh'), 'the first install to reach its build');
    const reached = f.builds().length;
    const second = f.start('install');
    await until(() => /waiting for it to finish/.test(second.stderr), 'the second install to report the wait');
    // The second install has started nothing while the first holds the lock.
    assert.equal(f.builds().length, reached);
    assert.equal(existsSync(f.installed('mj')), false);

    rmSync(gate);
    assert.equal((await first.finished).status, 0, first.stderr);
    assert.equal((await second.finished).status, 0, second.stderr);
    // Each install ran its helper and worker builds, one install
    // after the other.
    const tools = f.builds().map(build => build.tool);
    assert.deepEqual(tools, [...Array(2)].flatMap(() => ['go', 'build.sh', 'build.sh', 'build.sh', 'build.sh', 'build.sh']));
    assert.deepEqual(readdirSync(path.dirname(f.installed('mj'))).sort(), [...NAMES].sort());
  } finally { rmSync(f.root, { recursive: true, force: true }); }
});
