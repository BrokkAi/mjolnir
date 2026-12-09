import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, rmSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import test from 'node:test';

const root = resolve(import.meta.dirname, '..');
function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), 'mj-linux-release-test-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}
function script(path, text) { writeFileSync(path, `#!/bin/bash\n${text}\n`, { mode: 0o755 }); }

// One release, v9.9.9, and an installation to replace. `build` is the build
// the platform's archive holds: go for every release after v3.1.0, rust for
// v3.1.0 and older. `legacyGo` says where the release lists the archive
// v3.1.0 carried the Go build in, and later releases keep a copy of.
function installer(t, { broken = false, missing = false, corrupt = false, cached = false, cachedBroken = false, noSidecar = false, implementation, pinned = true, build = 'go', legacyGo = 'first' } = {}) {
  const dir = fixture(t);
  const bin = join(dir, 'bin');
  const bundle = join(dir, 'bundle');
  const tools = join(dir, 'tools');
  const cache = join(dir, '.cache/mjolnir-installer/checksums');
  for (const path of [bin, bundle, tools, cache]) mkdirSync(path, { recursive: true });
  const companions = ['mj-voice-worker', 'mj-worker-x86_64-unknown-linux-musl', 'mj-worker-aarch64-unknown-linux-musl'];
  const old = `#!/bin/bash\necho old\nexit ${cachedBroken ? 1 : 0}\n`;
  writeFileSync(join(bin, 'mj'), old, { mode: 0o755 });
  for (const name of companions) {
    script(join(bin, name), 'echo old-companion');
    if (!missing || name !== companions.at(-1)) script(join(bundle, name), 'echo new-companion');
  }
  script(join(bundle, 'mj'), broken ? 'echo "GLIBC_2.39 not found" >&2; exit 1' : `echo "mj fixture (${build})"`);
  const asset = 'brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz';
  assert.equal(spawnSync('tar', ['czf', join(dir, asset), '-C', bundle, '.']).status, 0);
  const checksum = createHash('sha256').update(readFileSync(join(dir, asset))).digest('hex');
  writeFileSync(join(dir, `${asset}.sha256`), `${corrupt ? "0".repeat(64) : checksum}  ${asset}\n`);
  writeFileSync(join(cache, 'mj.sha256'), cached ? `${checksum}\n` : 'old-checksum\n');
  // Listed first unless a test says otherwise, so each test also shows that
  // the default installs only the archive named for the platform.
  const goBundle = join(dir, 'go-bundle');
  mkdirSync(goBundle);
  // As v3.1.0's Go build does, it does not say which build it is.
  script(join(goBundle, 'mj'), 'echo "mj go fixture"');
  for (const name of companions) script(join(goBundle, name), 'echo go-companion');
  const goAsset = 'brokk-mjolnir-go-v9.9.9-linux-amd64.tar.gz';
  assert.equal(spawnSync('tar', ['czf', join(dir, goAsset), '-C', goBundle, '.']).status, 0);
  const goChecksum = createHash('sha256').update(readFileSync(join(dir, goAsset))).digest('hex');
  writeFileSync(join(dir, `${goAsset}.sha256`), `${goChecksum}  ${goAsset}\n`);
  const assets = noSidecar ? [asset] : [asset, `${asset}.sha256`];
  if (legacyGo === 'first') assets.unshift(goAsset, `${goAsset}.sha256`);
  if (legacyGo === 'last') assets.push(goAsset, `${goAsset}.sha256`);
  const url = (tag, name) => ({ browser_download_url: `https://fixture.invalid/download/${tag}/${name}` });
  writeFileSync(join(dir, 'release.json'), JSON.stringify({ tag_name: 'v9.9.9', assets: assets.map(name => url('v9.9.9', name)) }));
  script(join(tools, 'uname'), 'case "$1" in -s) echo Linux;; -m) echo x86_64;; -o) echo GNU/Linux;; esac');
  script(join(tools, 'curl'), `while (( $# )); do
  case "$1" in -o) dest="$2"; shift 2;; *) url="$1"; shift;; esac
done
case "$url" in
  https://api.github.com/*/releases/tags/v9.9.9 | https://api.github.com/*/releases/latest) cp "$FIXTURE/release.json" "$dest";;
  https://fixture.invalid/*) echo "$url" >> "$FIXTURE/downloads"; cp "$FIXTURE/\${url##*/}" "$dest";;
  *) exit 2;;
esac`);
  const result = spawnSync('bash', [join(root, 'install.sh')], { timeout: 30000, encoding: 'utf8', env: { ...process.env, HOME: dir, PROFILE: join(dir, 'profile'), PATH: `${tools}:${bin}:${process.env.PATH}`, MJOLNIR_INSTALL_DIR: bin, ...(pinned ? { MJOLNIR_VERSION: 'v9.9.9' } : {}), PREFIX: '', FIXTURE: dir, ...(implementation ? { MJOLNIR_IMPLEMENTATION: implementation } : {}) } });
  return { result, dir, bin, cache, old, checksum, companions, asset };
}

for (const failure of ['broken', 'missing', 'corrupt']) {
  test(`installer preserves existing bundle and checksum when candidate is ${failure}`, t => {
    const f = installer(t, { [failure]: true });
    assert.notEqual(f.result.status, 0, f.result.stdout + f.result.stderr);
    assert.equal(readFileSync(join(f.bin, 'mj'), 'utf8'), f.old);
    for (const name of f.companions) assert.match(readFileSync(join(f.bin, name), 'utf8'), /old-companion/);
    assert.equal(readFileSync(join(f.cache, 'mj.sha256'), 'utf8'), 'old-checksum\n');
    assert.ok(!existsSync(join(f.dir, 'profile')));
    assert.doesNotMatch(f.result.stdout, /installer: done/);
    assert.match(f.result.stderr, failure === 'broken' ? /GLIBC_2.39 not found[\s\S]*glibc 2.28/ : failure === 'missing' ? /expected binary/ : /checksum mismatch/);
  });
}

test('installer refuses a release without a checksum sidecar', t => {
  const f = installer(t, { noSidecar: true });
  assert.notEqual(f.result.status, 0, f.result.stdout + f.result.stderr);
  assert.match(f.result.stderr, /missing the checksum .*[.]sha256/);
  // The existing installation and the cached checksum survive, and the
  // unverified archive is never downloaded.
  assert.equal(readFileSync(join(f.bin, 'mj'), 'utf8'), f.old);
  for (const name of f.companions) assert.match(readFileSync(join(f.bin, name), 'utf8'), /old-companion/);
  assert.equal(readFileSync(join(f.cache, 'mj.sha256'), 'utf8'), 'old-checksum\n');
  assert.ok(!existsSync(join(f.dir, 'downloads')));
  assert.ok(!existsSync(join(f.dir, 'profile')));
  assert.doesNotMatch(f.result.stdout, /installer: done/);
});

test('installer installs the Go build from the archive named for the platform', t => {
  // The copy under v3.1.0's Go name is listed first; the default must still
  // take the platform's archive, and only that one.
  const plain = installer(t, { pinned: false });
  assert.equal(plain.result.status, 0, plain.result.stderr);
  assert.match(readFileSync(join(plain.bin, 'mj'), 'utf8'), /mj fixture \(go\)/);
  for (const name of plain.companions) assert.match(readFileSync(join(plain.bin, name), 'utf8'), /new-companion/);
  assert.doesNotMatch(readFileSync(join(plain.dir, 'downloads'), 'utf8'), /brokk-mjolnir-go-/);

  // MJOLNIR_IMPLEMENTATION=go is "the Go build or nothing". A release that
  // no longer carries the copy has it in the platform's archive.
  const go = installer(t, { implementation: 'go', pinned: false, legacyGo: 'absent' });
  assert.equal(go.result.status, 0, go.result.stderr);
  assert.match(readFileSync(join(go.bin, 'mj'), 'utf8'), /mj fixture \(go\)/);

  // v3.1.0 was the Rust build with the Go build beside it for Linux, under
  // its own name: go takes that one, wherever the release lists it.
  const beside = installer(t, { implementation: 'go', build: 'rust', legacyGo: 'last' });
  assert.equal(beside.result.status, 0, beside.result.stderr);
  assert.match(readFileSync(join(beside.bin, 'mj'), 'utf8'), /mj go fixture/);
  for (const name of beside.companions) assert.match(readFileSync(join(beside.bin, name), 'utf8'), /go-companion/);
  assert.doesNotMatch(readFileSync(join(beside.dir, 'downloads'), 'utf8'), /unknown-linux-gnu/);

  // An older release has only the Rust build: go refuses it and leaves the
  // installation alone, rather than installing the Rust build it was told
  // not to. That release being the one already installed does not make it
  // the Go build either.
  const older = installer(t, { implementation: 'go', build: 'rust', legacyGo: 'absent', cached: true });
  assert.notEqual(older.result.status, 0, older.result.stdout);
  assert.doesNotMatch(older.result.stdout, /skipping download/);
  assert.match(older.result.stderr, /release v9\.9\.9 is not the Go build for linux\/x86_64 \(its mj reports: mj fixture \(rust\)\)/);
  assert.equal(readFileSync(join(older.bin, 'mj'), 'utf8'), older.old);
  for (const name of older.companions) assert.match(readFileSync(join(older.bin, name), 'utf8'), /old-companion/);

  // The Rust build is no longer published, and nothing is downloaded for it.
  const rust = installer(t, { implementation: 'rust' });
  assert.notEqual(rust.result.status, 0);
  assert.match(rust.result.stderr, /Mjolnir is released as the Go build and the Rust build is no longer published/);
  assert.equal(readFileSync(join(rust.bin, 'mj'), 'utf8'), rust.old);
  assert.ok(!existsSync(join(rust.dir, 'downloads')));

  const unknown = installer(t, { implementation: 'java' });
  assert.notEqual(unknown.result.status, 0);
  assert.match(unknown.result.stderr, /MJOLNIR_IMPLEMENTATION must be go or unset, not java/);
  assert.equal(readFileSync(join(unknown.bin, 'mj'), 'utf8'), unknown.old);
});

test('installer repairs an unusable executable despite a matching cached checksum', t => {
  const f = installer(t, { cached: true, cachedBroken: true });
  assert.equal(f.result.status, 0, f.result.stderr);
  assert.doesNotMatch(f.result.stdout, /skipping download/);
  assert.match(readFileSync(join(f.bin, 'mj'), 'utf8'), /mj fixture/);
});

function verify(t, { arm = false, version = '2.28', library = 'libc.so.6', machine, interpreter } = {}) {
  const dir = fixture(t);
  writeFileSync(join(dir, 'mj'), 'fixture');
  script(join(dir, 'readelf'), `case "$1" in
  -hW) echo '  Machine: ${machine ?? (arm ? 'AArch64' : 'Advanced Micro Devices X86-64')}' ;;
  -lW) echo ' [Requesting program interpreter: ${interpreter ?? (arm ? '/lib/ld-linux-aarch64.so.1' : '/lib64/ld-linux-x86-64.so.2')}]' ;;
  --version-info) echo 'Name: GLIBC_${version}' ;;
  -dW) echo ' (NEEDED) Shared library: [${library}]' ;;
esac`);
  return spawnSync('bash', [join(root, 'scripts/verify-linux-release-elf.sh'), join(dir, 'mj'), `${arm ? 'aarch64' : 'x86_64'}-unknown-linux-gnu`], { timeout: 30000, encoding: 'utf8', env: { ...process.env, PATH: `${dir}:${process.env.PATH}` } });
}
for (const arm of [false, true]) test(`ELF verifier accepts glibc 2.28 for ${arm ? 'ARM64' : 'x86-64'}`, t => {
  const r = verify(t, { arm }); assert.equal(r.status, 0, r.stderr);
});
for (const [name, options, message] of [
  ['newer glibc', { version: '2.39' }, /maximum GLIBC/],
  ['wrong architecture', { machine: 'AArch64' }, /requires machine/],
  ['wrong loader', { interpreter: '/wrong/loader' }, /requires interpreter/],
  ['unexpected dependency', { library: 'libssl.so.3' }, /unexpected dynamic dependency/],
  ['missing libc', { library: 'libm.so.6' }, /libc.so.6 is missing/],
  ['missing GLIBC versions', { version: 'PRIVATE' }, /no GLIBC symbol versions/],
]) test(`ELF verifier rejects ${name}`, t => {
  const r = verify(t, options); assert.notEqual(r.status, 0); assert.match(r.stderr, message);
});
