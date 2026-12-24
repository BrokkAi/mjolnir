import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, readdirSync, rmSync, statSync, existsSync } from 'node:fs';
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
const sha256 = path => createHash('sha256').update(readFileSync(path)).digest('hex');
const recordLines = (bin, companions) => [...companions, 'mj'].map(name => `${sha256(join(bin, name))}  ${name}`);
function script(path, text) { writeFileSync(path, `#!/bin/bash\n${text}\n`, { mode: 0o755 }); }

// One release, v9.9.9, and an installation to replace. The release lists
// first a copy under the name v3.1.0 carried its Go build in, which releases
// still carry for that build's updater. `onMove` is Bash that runs in front of
// every `mv` the installer makes, with the destination in $dest. `companions`
// is what the archive has beside `mj`: releases differ in that.
const COMPANIONS = ['mj-voice-worker', 'mj-worker-aarch64-apple-darwin', 'mj-worker-aarch64-unknown-linux-musl', 'mj-worker-x86_64-apple-darwin', 'mj-worker-x86_64-unknown-linux-musl'];
function installer(t, { broken = false, missing = false, corrupt = false, cached = false, cachedBroken = false, noSidecar = false, companions = COMPANIONS, implementation, pinned = true, onMove } = {}) {
  const dir = fixture(t);
  const bin = join(dir, 'bin');
  const bundle = join(dir, 'bundle');
  const tools = join(dir, 'tools');
  const cache = join(dir, '.cache/mjolnir-installer/checksums');
  for (const path of [bin, bundle, tools, cache]) mkdirSync(path, { recursive: true });
  const old = `#!/bin/bash\necho old\nexit ${cachedBroken ? 1 : 0}\n`;
  writeFileSync(join(bin, 'mj'), old, { mode: 0o755 });
  for (const name of companions) {
    script(join(bin, name), 'echo old-companion');
    script(join(bundle, name), 'echo new-companion');
  }
  if (!missing) script(join(bundle, 'mj'), broken ? 'echo "GLIBC_2.39 not found" >&2; exit 1' : 'echo "mj fixture"');
  const asset = 'brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz';
  assert.equal(spawnSync('tar', ['czf', join(dir, asset), '-C', bundle, '.']).status, 0);
  const checksum = sha256(join(dir, asset));
  writeFileSync(join(dir, `${asset}.sha256`), `${corrupt ? "0".repeat(64) : checksum}  ${asset}\n`);
  // As the installer records it: the archive, then each file it installed.
  const record = [checksum, ...recordLines(bin, companions)];
  writeFileSync(join(cache, 'mj.sha256'), cached ? `${record.join('\n')}\n` : 'old-checksum\n');
  // Listed first, so each test also shows that the installer takes only the
  // archive named for the platform.
  const goBundle = join(dir, 'go-bundle');
  mkdirSync(goBundle);
  script(join(goBundle, 'mj'), 'echo "mj go fixture"');
  for (const name of companions) script(join(goBundle, name), 'echo go-companion');
  const goAsset = 'brokk-mjolnir-go-v9.9.9-linux-amd64.tar.gz';
  assert.equal(spawnSync('tar', ['czf', join(dir, goAsset), '-C', goBundle, '.']).status, 0);
  const goChecksum = sha256(join(dir, goAsset));
  writeFileSync(join(dir, `${goAsset}.sha256`), `${goChecksum}  ${goAsset}\n`);
  const assets = [goAsset, `${goAsset}.sha256`, asset, ...(noSidecar ? [] : [`${asset}.sha256`])];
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
  if (onMove) script(join(tools, 'mv'), `dest="\${@: -1}"\n${onMove}\nPATH=/usr/bin:/bin exec mv "$@"`);
  const run = (env = {}) => spawnSync('bash', [join(root, 'install.sh')], { timeout: 30000, encoding: 'utf8', env: { ...process.env, HOME: dir, PROFILE: join(dir, 'profile'), PATH: `${tools}:${bin}:${process.env.PATH}`, MJOLNIR_INSTALL_DIR: bin, ...(pinned ? { MJOLNIR_VERSION: 'v9.9.9' } : {}), PREFIX: '', FIXTURE: dir, ...(implementation ? { MJOLNIR_IMPLEMENTATION: implementation } : {}), ...env } });
  const result = run();
  return { result, run, tools, dir, bin, cache, old, checksum, companions, asset };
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

test('installer installs the archive named for the platform', t => {
  // The copy under v3.1.0's Go name is listed first; the installer must
  // still take the platform's archive, and only that one. v3.1.0 offered a
  // choice of build through MJOLNIR_IMPLEMENTATION; a command line that still
  // sets it installs the same thing.
  for (const implementation of [undefined, 'go', 'rust']) {
    const f = installer(t, { implementation, pinned: false });
    assert.equal(f.result.status, 0, f.result.stderr);
    assert.match(readFileSync(join(f.bin, 'mj'), 'utf8'), /mj fixture/);
    for (const name of f.companions) assert.match(readFileSync(join(f.bin, name), 'utf8'), /new-companion/);
    assert.doesNotMatch(readFileSync(join(f.dir, 'downloads'), 'utf8'), /brokk-mjolnir-go-/);
  }
});

test('installer repairs an unusable executable despite a matching cached checksum', t => {
  const f = installer(t, { cached: true, cachedBroken: true });
  assert.equal(f.result.status, 0, f.result.stderr);
  assert.doesNotMatch(f.result.stdout, /skipping download/);
  assert.match(readFileSync(join(f.bin, 'mj'), 'utf8'), /mj fixture/);
});

// Which release each installed file is of. Anything the installer left beside
// them shows up as well.
function installed(f) {
  return Object.fromEntries(readdirSync(f.bin).map(name => [name, statSync(join(f.bin, name)).isDirectory() ? 'directory'
    : /new-companion|mj fixture/.test(readFileSync(join(f.bin, name), 'utf8')) ? 'new' : 'old']));
}
// The first line of the installer's record; the rest is about the single files.
const recordedArchive = f => readFileSync(join(f.cache, 'mj.sha256'), 'utf8').split('\n')[0];
const every = (f, release) => Object.fromEntries([...f.companions, 'mj'].map(name => [name, release]));

// Hard-won: #2455: an install that failed part way left new workers beside the old mj.
test('installer puts the old files back when mj cannot be replaced', t => {
  const f = installer(t, { onMove: '[[ "$*" == */new/mj\\ * ]] && { echo "mv: refused" >&2; exit 1; }' });
  assert.notEqual(f.result.status, 0, f.result.stdout + f.result.stderr);
  assert.match(f.result.stderr, /mv: refused[\s\S]*cannot replace .*\/mj\. The existing installation was put back/);
  assert.doesNotMatch(f.result.stdout, /installed mj|installer: done/);
  assert.deepEqual(installed(f), every(f, 'old'));
});

for (const signal of ['INT', 'TERM', 'HUP']) {
  test(`installer finishes replacing files when SIG${signal} arrives between two of them`, t => {
    // As Ctrl-C does, the signal reaches both the installer and its mv.
    const f = installer(t, { onMove: `[[ "$dest" == */mj-worker-x86_64-unknown-* ]] && { echo sent >>"$FIXTURE/signals"; kill -${signal} $PPID $$; }` });
    assert.equal(f.result.status, 0, f.result.stdout + f.result.stderr);
    assert.equal(readFileSync(join(f.dir, 'signals'), 'utf8'), 'sent\n');
    assert.deepEqual(installed(f), every(f, 'new'));
    assert.equal(recordedArchive(f), f.checksum);
  });
}

// Hard-won: #2455: the checksum of the last install made a partial one look complete.
test('installing again repairs an installation that was killed part way', t => {
  const f = installer(t, { onMove: '[[ "$dest" == */mj-worker-x86_64-unknown-* ]] && { kill -KILL $PPID; exit 1; }' });
  assert.equal(f.result.signal, 'SIGKILL');
  assert.equal(readFileSync(join(f.bin, 'mj-voice-worker'), 'utf8').includes('new-companion'), true);
  assert.equal(readFileSync(join(f.bin, 'mj'), 'utf8'), f.old);
  // Without a record, no release can be taken for the one installed.
  assert.ok(!existsSync(join(f.cache, 'mj.sha256')));

  rmSync(join(f.tools, 'mv'));
  const again = f.run();
  assert.equal(again.status, 0, again.stdout + again.stderr);
  // The staging directory of the killed run stays: this one cannot know that
  // its owner is gone.
  const files = Object.entries(installed(f)).filter(([name]) => !name.startsWith('.mj-install-'));
  assert.deepEqual(Object.fromEntries(files), every(f, 'new'));
  assert.equal(recordedArchive(f), f.checksum);
});

// Installing the same release again after `change` altered the installation.
function reinstall(t, change = () => {}) {
  const f = installer(t);
  assert.equal(f.result.status, 0, f.result.stdout + f.result.stderr);
  rmSync(join(f.dir, 'downloads'));
  change(f);
  const again = f.run();
  assert.equal(again.status, 0, again.stdout + again.stderr);
  assert.deepEqual(installed(f), every(f, 'new'));
  return { ...f, again };
}

test('installing the release that is installed downloads no archive', t => {
  const f = reinstall(t);
  assert.match(f.again.stdout, /mj v9\.9\.9 is already installed; skipping download/);
  assert.doesNotMatch(readFileSync(join(f.dir, 'downloads'), 'utf8'), /\.tar\.gz$/m);
  assert.equal(readFileSync(join(f.cache, 'mj.sha256'), 'utf8'), [f.checksum, ...recordLines(f.bin, f.companions), ''].join('\n'));
});

// #2473: v2.13.0 carries no Mac workers, v1.5.0 only the helper, and v0.4.5
// `mj` alone.
for (const companions of [COMPANIONS.filter(name => !name.includes('apple')), COMPANIONS.slice(0, 1), []]) {
  test(`installer takes the ${companions.length} companions that an older archive has, and recognizes them`, t => {
    const f = installer(t, { companions });
    assert.equal(f.result.status, 0, f.result.stdout + f.result.stderr);
    assert.deepEqual(installed(f), every(f, 'new'));
    assert.match(f.run().stdout, /already installed; skipping download/);
  });
}

// #2473: earlier installers left the Mac workers out, and their records name no
// file: at first the archive's checksum alone, then also one for each file.
for (const files of [[], [...COMPANIONS.filter(name => !name.includes('apple')), 'mj']]) {
  test(`an installation of an earlier installer that recorded ${files.length} files is completed`, t => {
    reinstall(t, f => {
      writeFileSync(join(f.cache, 'mj.sha256'), [f.checksum, ...files.map(name => sha256(join(f.bin, name))), ''].join('\n'));
      for (const name of COMPANIONS.filter(name => name.includes('apple'))) rmSync(join(f.bin, name));
    });
  });
}

test('a record that names anything but our programs does not count as installed', t => {
  // The record is right about the file it names, outside the installation.
  const f = reinstall(t, f => {
    script(join(f.dir, 'outside'), 'echo outside');
    const lines = readFileSync(join(f.cache, 'mj.sha256'), 'utf8').split('\n');
    lines.splice(1, 0, `${sha256(join(f.dir, 'outside'))}  ../outside`);
    writeFileSync(join(f.cache, 'mj.sha256'), lines.join('\n'));
  });
  assert.match(readFileSync(join(f.dir, 'downloads'), 'utf8'), /\.tar\.gz$/m);
});

// #2465: after `mj update` the record of the last install made its release look installed.
test('installing a release again replaces the files of the one mj update installed', t => {
  reinstall(t, f => { for (const name of [...f.companions, 'mj']) script(join(f.bin, name), 'echo "mj 9.9.10"'); });
});

// An update replaces `mj` last, so one that was killed leaves the old `mj`
// beside newer companions.
test('installing a release again repairs what a killed mj update left', t => {
  reinstall(t, f => script(join(f.bin, f.companions[0]), 'echo "of v9.9.10"'));
});

test('installing a release again replaces a companion that is not a regular file', t => {
  // Reading a named pipe that nothing writes to would never end.
  reinstall(t, f => {
    rmSync(join(f.bin, f.companions[0]));
    assert.equal(spawnSync('mkfifo', [join(f.bin, f.companions[0])]).status, 0);
  });
});

test('a file that cannot be hashed does not count as installed', t => {
  // Without the hashes, the record is that of an earlier installer: the
  // archive's checksum alone.
  const f = reinstall(t, f => {
    writeFileSync(join(f.cache, 'mj.sha256'), `${f.checksum}\n`);
    script(join(f.tools, 'sha256sum'), '[[ "$(readlink /proc/self/fd/0)" == "$MJOLNIR_INSTALL_DIR"/* ]] && exit 1\nPATH=/usr/bin:/bin exec sha256sum "$@"');
  });
  assert.match(readFileSync(join(f.dir, 'downloads'), 'utf8'), /\.tar\.gz$/m);
});

test('an installation in a directory with a backslash in its name is recognized', t => {
  const f = installer(t);
  const bin = join(f.dir, 'back\\slash');
  // On PATH, so that the installer does not ask on a terminal to add it.
  const env = { MJOLNIR_INSTALL_DIR: bin, PATH: `${f.tools}:${bin}:${process.env.PATH}` };
  const first = f.run(env);
  assert.equal(first.status, 0, first.stdout + first.stderr);
  assert.match(f.run(env).stdout, /already installed; skipping download/);
});

test('an installer leaves the files of another one that is still running alone', t => {
  // A second installer runs from start to end between two renames of the first.
  const f = installer(t, { onMove: `[[ "$dest" == */mj-worker-x86_64-unknown-* && ! -e "$FIXTURE/overlapped" ]] && { touch "$FIXTURE/overlapped"; bash '${join(root, 'install.sh')}'; echo "second: $?"; }` });
  assert.equal(f.result.status, 0, f.result.stdout + f.result.stderr);
  assert.match(f.result.stdout, /second: 0/);
  assert.equal(f.result.stdout.match(/installer: done/g).length, 2);
  assert.deepEqual(installed(f), every(f, 'new'));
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
