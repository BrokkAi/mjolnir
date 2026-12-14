// scripts/run.sh rebuilds the Go build into go/bin and runs `mj` from there.
// These tests run the real script in a checkout whose go/scripts/build.sh and
// `go` are stand-ins (scripts/lib/source-build-fixture.mjs).
import assert from 'node:assert/strict';
import { existsSync, readFileSync, rmSync } from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fixture } from './lib/source-build-fixture.mjs';

for (const failure of ['voice', 'host/host', 'linux/arm64', 'darwin/arm64']) {
  test(`a ${failure} build failure is visible and prevents launching the client`, () => {
    const f = fixture();
    try {
      const result = f.run('run', ['--', '--version'], { FAIL_BUILD: failure });
      assert.notEqual(result.status, 0);
      assert.match(result.stderr, new RegExp(`${failure}-failed`));
      assert.equal(existsSync(f.ranClient), false);
    } finally { rmSync(f.root, { recursive: true, force: true }); }
  });
}

test('the client runs from go/bin beside every helper, with its arguments and without the build lock', () => {
  const f = fixture();
  try {
    const result = f.run('run', ['--', '--instance', 'two words', 'daemon', 'status']);
    // The stand-in `mj` exits 44 if it was started holding the lock's
    // descriptor: it and the daemon it starts outlive the build, and the next
    // build would wait for them.
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(readFileSync(f.ranClient, 'utf8').trimEnd().split('\n'), [
      'voice=voice helper',
      'restart=1',
      'setting=preserved',
      `directory=${path.join(f.root, 'go/bin')}`,
      'argument=--instance',
      'argument=two words',
      'argument=daemon',
      'argument=status',
    ]);
    // A development build directory, so this `mj` refuses the default
    // instance, with the workers where `mj` looks for them.
    for (const name of ['.mj-development-build', 'mj-worker', 'mj-worker-x86_64-unknown-linux-musl',
      'mj-worker-aarch64-unknown-linux-musl', 'mj-worker-x86_64-apple-darwin',
      'mj-worker-aarch64-apple-darwin', 'mj-worker-x86_64-pc-windows-msvc.exe', 'mj-voice-worker']) {
      assert.ok(existsSync(f.built(name)), `missing go/bin/${name}`);
    }
    assert.equal(readFileSync(f.built('mj-worker-aarch64-unknown-linux-musl'), 'utf8'), 'worker linux/arm64\n');
    assert.equal(readFileSync(f.built('mj-worker-aarch64-apple-darwin'), 'utf8'), 'worker darwin/arm64\n');
    assert.equal(readFileSync(f.built('mj-worker-x86_64-apple-darwin'), 'utf8'), 'worker darwin/amd64\n');
    assert.equal(existsSync(f.built('.cross-worker')), false);
  } finally { rmSync(f.root, { recursive: true, force: true }); }
});

test('an argument before -- is refused and the client is not launched', () => {
  const f = fixture();
  try {
    for (const [args, said] of [
      [['--profile', 'dev', '--', '--version'], /--profile was a Cargo option.*MJ_GO_OPTIMIZE=0/],
      [['--target-dir=elsewhere', '--', '--version'], /--target-dir=elsewhere was a Cargo option/],
      [['--version'], /unexpected argument --version.*follows `--`/],
    ]) {
      const result = f.run('run', args);
      assert.equal(result.status, 2, result.stderr);
      assert.match(result.stderr, said);
    }
    assert.deepEqual(f.builds(), []);
    assert.equal(existsSync(f.ranClient), false);
  } finally { rmSync(f.root, { recursive: true, force: true }); }
});
