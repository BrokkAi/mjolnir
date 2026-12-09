// scripts/bump-version.sh writes the version and every reader parses it back:
// scripts/package-version.mjs for the release and npm workflows, and
// go/scripts/build.sh for the binaries. These run the script on a copy of the
// real go/internal/core/worker_build.go, so a change to how that file declares
// the constant fails here and not in a release.
import assert from 'node:assert/strict';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import test from 'node:test';
import { VERSION_FILE, packageVersion } from './package-version.mjs';

const root = resolve(import.meta.dirname, '..');
const source = readFileSync(join(root, VERSION_FILE), 'utf8');
// The real file with only its version replaced.
const at = version => source.replace(
  `const PackageVersion = "${packageVersion(root)}"`, `const PackageVersion = "${version}"`,
);

// A checkout holding only the script and the file it rewrites, at `version`.
function checkout(t, version) {
  const dir = mkdtempSync(join(tmpdir(), 'mj-bump-version-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, 'scripts'));
  copyFileSync(join(root, 'scripts/bump-version.sh'), join(dir, 'scripts/bump-version.sh'));
  mkdirSync(dirname(join(dir, VERSION_FILE)), { recursive: true });
  writeFileSync(join(dir, VERSION_FILE), at(version));
  return dir;
}
const bump = (dir, argument) => spawnSync('bash', [join(dir, 'scripts/bump-version.sh'), argument], { encoding: 'utf8' });
// What go/scripts/build.sh's go_constant reads from the same file.
const buildScriptVersion = dir => spawnSync(
  'sed', ['-n', 's/^const PackageVersion = "\\(.*\\)"$/\\1/p', join(dir, VERSION_FILE)], { encoding: 'utf8' },
).stdout;

for (const { from, argument, to } of [
  { from: '3.1.0', argument: 'minor', to: '3.2.0' },
  { from: '3.9.4', argument: 'minor', to: '3.10.0' },
  { from: '3.1.9', argument: 'patch', to: '3.1.10' },
  { from: '3.1.0', argument: '4.0.0', to: '4.0.0' },
  { from: '3.1.0', argument: '4.0.0-rc.1', to: '4.0.0-rc.1' },
  { from: '4.0.0-rc.1', argument: '4.0.0', to: '4.0.0' },
]) {
  test(`bump-version.sh ${argument} takes ${from} to ${to} and changes nothing else`, t => {
    const dir = checkout(t, from);
    const result = bump(dir, argument);
    assert.equal(result.status, 0, result.stderr);
    // nightly.yml takes the version from standard output.
    assert.equal(result.stdout, `${to}\n`);
    assert.equal(readFileSync(join(dir, VERSION_FILE), 'utf8'), at(to));
    assert.equal(packageVersion(dir), to);
    assert.equal(buildScriptVersion(dir), `${to}\n`);
  });
}

for (const { from, argument, reason } of [
  { from: '4.0.0-rc.1', argument: 'minor', reason: /not X\.Y\.Z; pass the exact version/ },
  { from: '3.1.0', argument: 'major', reason: /not minor, patch or a version/ },
  { from: '3.1.0', argument: 'v3.2.0', reason: /not minor, patch or a version/ },
  { from: '3.1.0', argument: '3.2', reason: /not minor, patch or a version/ },
  { from: '3.1.0', argument: '3.1.0', reason: /already 3\.1\.0/ },
]) {
  test(`bump-version.sh ${argument} from ${from} refuses and leaves the version alone`, t => {
    const dir = checkout(t, from);
    const before = readFileSync(join(dir, VERSION_FILE), 'utf8');
    const result = bump(dir, argument);
    assert.notEqual(result.status, 0);
    assert.equal(result.stdout, '');
    assert.match(result.stderr, reason);
    assert.equal(readFileSync(join(dir, VERSION_FILE), 'utf8'), before);
  });
}
