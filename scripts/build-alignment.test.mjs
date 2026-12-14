// scripts/run.sh and scripts/install.sh promise in their headers that they
// share Go's build cache. That holds only while every binary is built with the
// same settings: one script building optimized and the other not would make
// each compile every package again after the other ran. These tests compare
// the builds the two scripts actually start.
import assert from 'node:assert/strict';
import { rmSync } from 'node:fs';
import test from 'node:test';
import { fixture } from './lib/source-build-fixture.mjs';

// A build without the directory it writes to, which is the one thing the two
// scripts choose differently.
const settings = ({ output: _output, ...rest }) => rest;

for (const [name, environment, optimize] of [
  ['by default', {}, '1'],
  ['with MJ_GO_OPTIMIZE=0', { MJ_GO_OPTIMIZE: '0' }, '0'],
  ['with a release channel', { MJ_BUILD_CHANNEL: 'release' }, '1'],
]) {
  // Hard-won: 3038175: install and run built with different settings and each rebuilt everything after the other.
  test(`install.sh and run.sh start identical builds ${name}`, () => {
    const install = fixture();
    const run = fixture();
    try {
      // A GOOS left in the caller's shell must not turn this machine's build
      // into one for another machine.
      const caller = { ...environment, GOOS: 'plan9', GOARCH: 'mips' };
      const installed = install.run('install', [], caller);
      assert.equal(installed.status, 0, installed.stderr);
      const ran = run.run('run', ['--', '--version'], caller);
      assert.equal(ran.status, 0, ran.stderr);

      const channel = environment.MJ_BUILD_CHANNEL ?? '';
      assert.deepEqual(install.builds().map(settings), [
        { tool: 'go', target: 'host/host', module: 'voice-worker', cgo: '1' },
        { tool: 'build.sh', target: 'host/host', packages: './cmd/mj ./cmd/mj-worker', optimize, channel },
        { tool: 'build.sh', target: 'linux/arm64', packages: './cmd/mj-worker', optimize, channel },
        { tool: 'build.sh', target: 'darwin/amd64', packages: './cmd/mj-worker', optimize, channel },
        { tool: 'build.sh', target: 'darwin/arm64', packages: './cmd/mj-worker', optimize, channel },
        { tool: 'build.sh', target: 'windows/amd64', packages: './cmd/mj-worker', optimize, channel },
      ]);
      assert.deepEqual(run.builds().map(settings), install.builds().map(settings));
    } finally {
      rmSync(install.root, { recursive: true, force: true });
      rmSync(run.root, { recursive: true, force: true });
    }
  });
}
