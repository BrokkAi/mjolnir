import assert from 'node:assert/strict';
import { copyFileSync, mkdtempSync, mkdirSync, readFileSync, writeFileSync, rmSync, readdirSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import test from 'node:test';
import { BUILDS, TARGETS, planRelease } from './plan-release.mjs';

const root = resolve(import.meta.dirname, '..');
// Exercise the shell shipped in the workflow, so fixtures verify its observable
// behavior rather than maintaining a second copy of the publication algorithm.
function runStep(workflow, name) {
  const rest = workflow.split(`      - name: ${name}\n`)[1];
  assert.ok(rest, `missing step ${name}`);
  const body = rest.split('        run: |\n')[1];
  assert.ok(body, `missing shell for ${name}`);
  const lines = [];
  for (const line of body.split('\n')) {
    if (line && !line.startsWith('          ')) break;
    lines.push(line.slice(10));
  }
  return lines.join('\n');
}
function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), 'mj-release-workflow-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, 'scripts'));
  copyFileSync(join(root, 'scripts/write-release-manifest.mjs'), join(dir, 'scripts/write-release-manifest.mjs'));
  return dir;
}

const release = readFileSync(join(root, '.github/workflows/release.yml'), 'utf8');
for (const target of ['x86_64-unknown-linux-gnu', 'aarch64-unknown-linux-gnu', 'x86_64-apple-darwin', 'aarch64-apple-darwin', 'x86_64-pc-windows-msvc']) {
  test(`archive assembly preserves binaries, modes, notices and checksum for ${target}`, t => {
    const dir = fixture(t);
    const mac = target.endsWith('-apple-darwin');
    const windows = target === 'x86_64-pc-windows-msvc';
    const binaries = windows ? ['mj.exe'] : ['mj', 'mj-voice-worker'];
    if (mac) binaries.push('mj-worker');
    const native = join(dir, 'native');
    mkdirSync(native, { recursive: true });
    for (const binary of binaries) writeFileSync(join(native, binary), binary);
    // A Windows controller drives Linux containers and SSH hosts only.
    const workerTriples = ['x86_64-unknown-linux-musl', 'aarch64-unknown-linux-musl'];
    if (!windows) workerTriples.push('x86_64-apple-darwin', 'aarch64-apple-darwin');
    for (const triple of workerTriples) {
      const worker = `mj-worker-${triple}`;
      mkdirSync(join(dir, 'workers', worker), { recursive: true });
      writeFileSync(join(dir, 'workers', worker, 'mj-worker'), worker);
      binaries.push(worker);
    }
    mkdirSync(join(dir, 'licenses/native'), { recursive: true });
    for (const file of ['README.md', 'LICENSE', 'licenses/SOURCE.md', 'licenses/OFL-1.1.md', 'licenses/native/notice']) {
      writeFileSync(join(dir, file), file);
    }
    mkdirSync(join(dir, 'release-notices'));
    for (const file of ['THIRD_PARTY_LICENSES.html', 'SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt']) {
      writeFileSync(join(dir, 'release-notices', file), `generated for this tag: ${file}`);
    }
    const job = `package-${target}`;
    const block = release.split(`  ${job}:\n`)[1].split(/\n  [\w-]+:\n/)[0];
    const result = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(block, 'Package archive')], {
      cwd: dir, encoding: 'utf8', env: { ...process.env, RELEASE_TAG: 'v1.2.3', RELEASE_COMMIT: 'a'.repeat(40) },
    });
    assert.equal(result.status, 0, result.stderr);
    const name = `brokk-mjolnir-v1.2.3-${target}`;
    for (const binary of binaries) {
      assert.equal(readFileSync(join(dir, name, binary), 'utf8'), binary);
      if (!windows) assert.equal(statSync(join(dir, name, binary)).mode & 0o777, 0o755);
    }
    if (windows) {
      // The updater and installer expect one top-level directory holding the binaries.
      const listing = spawnSync('unzip', ['-Z1', `${name}.zip`], { cwd: dir, encoding: 'utf8' });
      assert.equal(listing.status, 0, listing.stderr);
      const entries = listing.stdout.split('\n').filter(Boolean);
      assert.ok(entries.every(entry => entry.startsWith(`${name}/`)), listing.stdout);
      for (const binary of binaries) assert.ok(entries.includes(`${name}/${binary}`), binary);
    }
    assert.ok(readdirSync(join(dir, name, 'licenses/native')).includes('notice'));
    const releaseManifest = JSON.parse(readFileSync(join(dir, name, 'release-manifest.json'), 'utf8'));
    assert.deepEqual(
      { schema: releaseManifest.schema, tag: releaseManifest.tag, version: releaseManifest.version, commit: releaseManifest.commit, target: releaseManifest.target },
      { schema: 1, tag: 'v1.2.3', version: '1.2.3', commit: 'a'.repeat(40), target },
    );
    const manifestFiles = new Map(releaseManifest.files.map(file => [file.path, file]));
    for (const binary of binaries) {
      assert.equal(manifestFiles.get(binary)?.mode, windows ? '0644' : '0755');
    }
    for (const file of ['THIRD_PARTY_LICENSES.html', 'SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt']) {
      assert.equal(readFileSync(join(dir, name, 'licenses', file), 'utf8'), `generated for this tag: ${file}`);
    }
    const checksum = spawnSync('shasum', ['-a', '256', '-c', `${name}.${windows ? 'zip' : 'tar.gz'}.sha256`], { cwd: dir, encoding: 'utf8' });
    assert.equal(checksum.status, 0, checksum.stderr);
  });
}

const npmWorkflow = readFileSync(join(root, '.github/workflows/publish-npm.yml'), 'utf8');

const publishImage = readFileSync(join(root, '.github/workflows/publish-daemon-image.yml'), 'utf8');

// The release's containerized daemon defaults to daemon:<version>, so the
// tagged workflow must publish that image and must not move the floating
// :latest tag that development builds use.
test('a release publishes its version image and leaves :latest to master', () => {
  const job = release.split('  publish-daemon-image:\n')[1].split(/\n  [\w-]+:\n/)[0];
  assert.match(job, /uses: \.\/\.github\/workflows\/publish-daemon-image\.yml/);
  assert.match(job, /extra_tags: \$\{\{ needs\.verify-version\.outputs\.version \}\}/);
  assert.match(job, /publish_latest: \$\{\{ 'false' \}\}/);
  const releaseJob = release.split('  release:\n')[1];
  assert.match(releaseJob, /needs: \[[^\]]*publish-daemon-image\]/);
  assert.match(releaseJob, /IMAGE_DIGEST: \$\{\{ needs\.verify-version\.outputs\.image_digest \|\| needs\.publish-daemon-image\.outputs\.digest \}\}/);
  assert.match(releaseJob, /ghcr\.io\/brokkai\/mjolnir\/daemon:%s@%s/);
  assert.match(releaseJob, /^            daemon-image\.txt$/m);
});

// A preflight must prove every public deliverable can be assembled while the
// publication steps remain unreachable from its dispatch input.
test('preflight packages every deliverable without dispatching publication', () => {
  assert.match(release, /preflight_tag:/);
  // Publishing is gated on the planner output, which is false for a preflight.
  assert.match(release, /- name: Publish release\n        if: needs\.verify-version\.outputs\.publish_release == 'true'/);
  assert.match(release, /publish: \$\{\{ inputs\.preflight_tag && 'false' \|\| 'true' \}\}/);
  assert.match(release, /name: Package crates preflight/);
  assert.match(release, /name: Package npm preflight/);
  const cratesDispatch = release.split('      - name: Dispatch crates.io publishing\n')[1].split('\n      - name:')[0];
  assert.match(cratesDispatch, /if: \$\{\{ !inputs\.preflight_tag \}\}/);
  const npmDispatch = release.split('      - name: Dispatch npm publishing\n')[1].split('\n      - name:')[0];
  assert.match(npmDispatch, /if: \$\{\{ !inputs\.preflight_tag && inputs\.backfill_tag \}\}/);
  assert.match(release, /name: release-preflight-\$\{\{ env\.RELEASE_TAG \}\}/);
});

// A phase-boundary preparation merge can suppress the master-only image push,
// but the same reusable workflow must still build both architectures without
// pushing when release.yml calls it for preflight.
test('image preflight builds both architectures without publishing', () => {
  const buildOnly = publishImage.split('      - name: Build without publishing\n')[1].split('      - name: Build and push by digest\n')[0];
  assert.match(buildOnly, /if: inputs\.publish == 'false'/);
  assert.match(buildOnly, /outputs: type=cacheonly/);
  assert.doesNotMatch(buildOnly, /push=true/);
  assert.match(publishImage, /\[release-preflight\]/);
  const merge = publishImage.split('  merge:\n')[1];
  assert.match(merge, /if: inputs\.publish != 'false'/);
});

const nightly = readFileSync(join(root, '.github/workflows/nightly.yml'), 'utf8');
test('nightly leaves a preflight-only preparation merge unreleased', () => {
  assert.match(nightly, /git log -1 --format=%B HEAD \| grep -Fq '\[release-preflight\]'/);
  assert.match(nightly, /Not releasing: HEAD is a preflight-only preparation merge/);
});

const manifest = readFileSync(join(root, 'Cargo.toml'), 'utf8');
const workspaceMembers = [...manifest.match(/^members = \[([^\]]*)\]/m)[1].matchAll(/"([^"]+)"/g)].map(match => match[1]);

// Edits to either baked binary's build inputs must rebuild :latest.
test('worker and workspace inputs republish the daemon image', () => {
  const paths = publishImage.split('    paths:\n')[1].split(/\n  \w/)[0];
  const filters = [...paths.matchAll(/^      - '([^']+)'$/gm)].map(match => match[1]);
  const inputs = readFileSync(join(root, 'mj-core/worker-build-inputs.txt'), 'utf8')
    .split('\n')
    .map(line => line.trim())
    .filter(line => line && !line.startsWith('#'));
  assert.ok(inputs.length > 0);
  for (const input of new Set([...inputs, ...workspaceMembers])) {
    const directory = statSync(join(root, input)).isDirectory();
    assert.ok(filters.includes(directory ? `${input}/**` : input), `${input} is not in the publish path filter`);
  }
});

// Cargo resolves the whole workspace even to build one package, so the image's
// worker stage needs every member: admitted by .dockerignore and copied in.
test("the image's worker stage receives every workspace member", () => {
  const dockerignore = readFileSync(join(root, '.dockerignore'), 'utf8').split('\n');
  const containerfile = readFileSync(join(root, 'containers/Containerfile.daemon'), 'utf8');
  const stage = containerfile.split(/^FROM .* AS worker$/m)[1].split(/^FROM /m)[0];
  for (const file of ['Cargo.toml', 'Cargo.lock', 'rust-toolchain.toml']) {
    assert.ok(dockerignore.includes(`!${file}`), `.dockerignore excludes ${file}`);
    assert.match(stage, new RegExp(`^COPY .*\\b${file.replace('.', '\\.')}\\b`, 'm'), `the worker stage does not copy ${file}`);
  }
  for (const member of workspaceMembers) {
    assert.ok(dockerignore.includes(`!${member}/`), `.dockerignore excludes ${member}`);
    assert.ok(stage.includes(`COPY ${member}/ ${member}/`), `the worker stage does not copy ${member}`);
  }
});

for (const { label, publishLatest, extraTags, expectedTags, absentTags } of [
  {
    label: 'master keeps moving :latest',
    publishLatest: 'true',
    extraTags: '',
    expectedTags: ['latest', 'sha-abcdef1'],
    absentTags: [],
  },
  {
    label: 'a release tags its version and leaves :latest alone',
    publishLatest: 'false',
    extraTags: '2.37.0',
    expectedTags: ['sha-abcdef1', '2.37.0'],
    absentTags: ['latest'],
  },
]) {
  test(`daemon manifest tags when ${label}`, t => {
    const dir = fixture(t);
    // The per-arch jobs upload bare digest-file names; the merge step prefixes
    // each with `sha256:`.
    writeFileSync(join(dir, 'a1'.repeat(32)), '');
    writeFileSync(join(dir, 'b2'.repeat(32)), '');
    mkdirSync(join(dir, 'bin'));
    writeFileSync(join(dir, 'bin/docker'), `#!/bin/bash
set -euo pipefail
printf '%s\\n' "$*" >> "$FIXTURE/args"
case "$*" in
  *imagetools\\ inspect*) echo 'sha256:deadbeef' ;;
esac
`, { mode: 0o755 });
    const output = join(dir, 'github-output');
    writeFileSync(output, '');
    const result = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(publishImage, 'Create multi-arch manifest')], {
      cwd: dir,
      encoding: 'utf8',
      env: {
        ...process.env,
        PATH: `${join(dir, 'bin')}:${process.env.PATH}`,
        FIXTURE: dir,
        IMAGE: 'ghcr.io/test/mjolnir/daemon',
        EXTRA_TAGS: extraTags,
        PUBLISH_LATEST: publishLatest,
        REVISION: 'abcdef1234567890',
        GITHUB_OUTPUT: output,
      },
    });
    assert.equal(result.status, 0, result.stderr);
    const create = readFileSync(join(dir, 'args'), 'utf8')
      .split('\n')
      .find(line => line.includes('imagetools create'));
    for (const tag of expectedTags) {
      assert.ok(create.includes(`--tag ghcr.io/test/mjolnir/daemon:${tag}`), create);
    }
    for (const tag of absentTags) {
      assert.ok(!create.includes(`--tag ghcr.io/test/mjolnir/daemon:${tag}`), create);
    }
    assert.match(readFileSync(output, 'utf8'), /digest=sha256:deadbeef/);
  });
}

// Publishing makes a release latest by default. A backfill publishes an older
// tag after newer releases and must leave the latest release where it is.
for (const { label, backfillTag, expected } of [
  { label: 'a release', backfillTag: '', expected: 'release edit v1.2.3 --draft=false' },
  { label: 'a backfill', backfillTag: 'v1.2.3', expected: 'release edit v1.2.3 --draft=false --latest=false' },
]) {
  test(`publishing ${label} runs gh ${expected}`, t => {
    const dir = fixture(t);
    mkdirSync(join(dir, 'bin'));
    writeFileSync(join(dir, 'bin/gh'), '#!/bin/bash\nprintf \'%s\\n\' "$*" >> "$FIXTURE/args"\n', { mode: 0o755 });
    const job = release.split('  release:\n')[1];
    const result = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(job, 'Publish release')], {
      cwd: dir,
      encoding: 'utf8',
      env: {
        ...process.env,
        PATH: `${join(dir, 'bin')}:${process.env.PATH}`,
        FIXTURE: dir,
        RELEASE_TAG: 'v1.2.3',
        BACKFILL_TAG: backfillTag,
      },
    });
    assert.equal(result.status, 0, result.stderr);
    assert.equal(readFileSync(join(dir, 'args'), 'utf8'), `${expected}\n`);
  });
}

// release.yml runs a build or packaging job only when the plan names it, and
// the plan reuses artifacts by name, so both sides must name the same jobs and
// artifacts.
function jobBlocks(workflow) {
  const blocks = {};
  for (const part of workflow.split(/\n  (?=[\w-]+:\n)/).slice(1)) {
    blocks[part.slice(0, part.indexOf(':'))] = part;
  }
  return blocks;
}
function uploads(block) {
  return [...block.matchAll(/uses: actions\/upload-artifact@v\d+\n\s+with:\n\s+name: (.+)/g)].map(match => match[1].trim());
}
test('release.yml builds and packages exactly what the release plan names', () => {
  const planned = {};
  for (const block of Object.values(jobBlocks(release))) {
    const build = block.match(/if: contains\(fromJSON\(needs\.verify-version\.outputs\.build\), '([^']+)'\)/);
    if (build) planned[build[1]] = uploads(block);
    const pack = block.match(/contains\(fromJSON\(needs\.verify-version\.outputs\.package\), '([^']+)'\)/);
    if (pack && !block.startsWith('release:')) assert.deepEqual(uploads(block), [`archive-${pack[1]}`]);
  }
  const macos = jobBlocks(release)['build-macos'];
  assert.match(macos, /target: \$\{\{ fromJSON\(needs\.verify-version\.outputs\.macos\) \}\}/);
  for (const target of ['x86_64-apple-darwin', 'aarch64-apple-darwin']) {
    planned[`macos-${target}`] = uploads(macos).map(name => name.replace('${{ matrix.target }}', target));
  }
  assert.deepEqual(planned, BUILDS);
  const packaged = Object.keys(jobBlocks(release))
    .filter(job => job.startsWith('package-') && !['package-crates', 'package-npm'].includes(job))
    .map(job => job.slice('package-'.length));
  assert.deepEqual(packaged.sort(), [...TARGETS].sort());
  assert.deepEqual(uploads(jobBlocks(release)['release-notices']), ['release-notices']);
});

// Artifact listings of the failed v2.77.0 and v2.78.0 release runs.
const packagedRun = ['archive-aarch64-apple-darwin', 'archive-aarch64-unknown-linux-gnu', 'archive-x86_64-apple-darwin', 'archive-x86_64-pc-windows-msvc', 'archive-x86_64-unknown-linux-gnu', 'mj-worker-aarch64-apple-darwin', 'mj-worker-aarch64-unknown-linux-musl', 'mj-worker-x86_64-apple-darwin', 'mj-worker-x86_64-unknown-linux-musl', 'native-aarch64-apple-darwin', 'native-aarch64-unknown-linux-gnu', 'native-x86_64-apple-darwin', 'native-x86_64-pc-windows-msvc', 'native-x86_64-unknown-linux-gnu', 'pull-request-reliability-smoke', 'release-notices', 'web-viewer-deterministic'];
const builtRun = packagedRun.filter(name => !name.startsWith('archive-') && name !== 'release-notices' && name !== 'web-viewer-deterministic');
const binaries = builtRun.filter(name => name !== 'pull-request-reliability-smoke');
for (const { label, available, releasePublished, freshNotices = false, preflight = false, expected } of [
  {
    label: 'a tag with no earlier run builds and packages everything',
    available: [],
    releasePublished: false,
    expected: { import: [], build: Object.keys(BUILDS), macos: ['x86_64-apple-darwin', 'aarch64-apple-darwin'], notices: true, package: TARGETS, publishRelease: true },
  },
  {
    label: 'a run that built but never packaged is packaged from its builds',
    available: builtRun,
    releasePublished: false,
    expected: { import: binaries.toSorted(), build: [], macos: [], notices: true, package: TARGETS, publishRelease: true },
  },
  {
    // A build uploads both of its outputs, so the leg builds again rather than
    // importing the one output that survived.
    label: 'a missing output rebuilds only its own macOS leg',
    available: builtRun.filter(name => name !== 'mj-worker-aarch64-apple-darwin'),
    releasePublished: false,
    expected: { import: binaries.filter(name => !name.endsWith('aarch64-apple-darwin')).toSorted(), build: ['macos-aarch64-apple-darwin'], macos: ['aarch64-apple-darwin'], notices: true, package: TARGETS, publishRelease: true },
  },
  {
    label: 'notices from another script are generated rather than reused',
    available: [...builtRun, 'release-notices'],
    releasePublished: false,
    freshNotices: true,
    expected: { import: binaries.toSorted(), build: [], macos: [], notices: true, package: TARGETS, publishRelease: true },
  },
  {
    label: 'a run that packaged every archive is only published',
    available: packagedRun,
    releasePublished: false,
    expected: { import: TARGETS.map(target => `archive-${target}`), build: [], macos: [], notices: false, package: [], publishRelease: true },
  },
  {
    label: 'a published release produces nothing',
    available: builtRun,
    releasePublished: true,
    expected: { import: [], build: [], macos: [], notices: false, package: [], publishRelease: false },
  },
  {
    label: 'a preflight builds everything but never publishes',
    available: [],
    releasePublished: false,
    preflight: true,
    expected: { import: [], build: Object.keys(BUILDS), macos: ['x86_64-apple-darwin', 'aarch64-apple-darwin'], notices: true, package: TARGETS, publishRelease: false },
  },
]) {
  test(`release plan: ${label}`, () => {
    const plan = planRelease({ available, releasePublished, freshNotices, preflight });
    assert.deepEqual({ ...plan, import: plan.import.toSorted() }, { ...expected, import: expected.import.toSorted() });
  });
}

// Hard-won: #1903: npm refused v3.1.0, the first release that also carried the Go build's archives.
test('npm downloads assets when the release lookup omits its embedded asset list', t => {
  const dir = fixture(t);
  const work = join(dir, 'work');
  mkdirSync(work);
  mkdirSync(join(dir, 'bin'));
  const assets = [];
  for (const target of ['x86_64-unknown-linux-gnu', 'aarch64-unknown-linux-gnu', 'x86_64-apple-darwin', 'aarch64-apple-darwin', 'x86_64-pc-windows-msvc']) {
    const archive = target.endsWith('-windows-msvc') ? 'zip' : 'tar.gz';
    for (const suffix of [archive, `${archive}.sha256`]) {
      const name = `brokk-mjolnir-v1.2.3-${target}.${suffix}`;
      const id = assets.length + 1;
      const data = suffix === archive ? Buffer.alloc(70 * 1024, id) : Buffer.from(`${id}  ${name}\n`);
      writeFileSync(join(dir, String(id)), data);
      assets.push({ id, name, size: data.length });
    }
  }
  // The release also carries the daemon image pointer and the Go build's
  // Linux archives alongside the archives npm ships.
  const pointerData = Buffer.from('ghcr.io/test/mjolnir/daemon:v1.2.3\n');
  const pointerId = assets.length + 1;
  writeFileSync(join(dir, String(pointerId)), pointerData);
  assets.push({ id: pointerId, name: 'daemon-image.txt', size: pointerData.length });
  for (const arch of ['amd64', 'arm64']) {
    for (const name of [`brokk-mjolnir-go-v1.2.3-linux-${arch}.tar.gz`, `brokk-mjolnir-go-v1.2.3-linux-${arch}.tar.gz.sha256`]) {
      const id = assets.length + 1;
      writeFileSync(join(dir, String(id)), Buffer.from(name));
      assets.push({ id, name, size: name.length });
    }
  }
  writeFileSync(join(dir, 'assets.json'), JSON.stringify(assets));
  writeFileSync(join(dir, 'bin/gh'), `#!/bin/bash
set -euo pipefail
case "$*" in
  *'/tags/'*) echo 123 ;;
  *'assets?per_page=100'*) cat "$FIXTURE/assets.json" ;;
  *'/releases/assets/'*) asset="\${@: -1}"; cat "$FIXTURE/\${asset##*/}" ;;
  *) exit 99 ;;
esac
`, { mode: 0o755 });
  const run = () => spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(npmWorkflow, 'Download GitHub release assets and checksums')], {
    cwd: work, encoding: 'utf8',
    env: { ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, FIXTURE: dir, RELEASE_TAG: 'v1.2.3' },
  });
  const result = run();
  assert.equal(result.status, 0, result.stderr);
  // npm ships no Windows package or Go build and needs no image pointer, so it leaves them behind.
  const npmAssets = assets.filter(asset => !asset.name.includes('-windows-msvc.') && asset.name !== 'daemon-image.txt'
    && !asset.name.startsWith('brokk-mjolnir-go-'));
  assert.deepEqual(readdirSync(join(work, 'release-assets')).sort(), npmAssets.map(asset => asset.name).sort());
  for (const asset of npmAssets) {
    assert.deepEqual(readFileSync(join(work, 'release-assets', asset.name)), readFileSync(join(dir, String(asset.id))));
  }
  rmSync(join(work, 'release-assets'), { recursive: true });
  writeFileSync(join(dir, 'assets.json'), JSON.stringify(assets.slice(1)));
  const missing = run();
  assert.notEqual(missing.status, 0);
});
for (const { fail = '', neverReadable = false } of [{}, { fail: 'linux-x64-gnu' }, { neverReadable: true }]) {
  const outcome = fail
    ? 'a failure blocks the wrapper'
    : neverReadable
      ? 'the wrapper publishes while the registry still 404s the platform versions'
      : 'all platforms precede the wrapper';
  // Hard-won: 99a2e52: registry reads lagged successful publishes, leaving prior releases behind.
  test(`npm uploads run concurrently and ${outcome}`, t => {
    const dir = fixture(t);
    mkdirSync(join(dir, 'bin'));
    writeFileSync(join(dir, 'Cargo.toml'), '[workspace.package]\nversion = "1.2.3"\n');
    writeFileSync(join(dir, 'bin/npm'), `#!/bin/bash
set -eu
name="$(basename "$2" .tgz)"
touch "$FIXTURE/$name.started"
if [[ "$name" != brokkai-mjolnir-1.2.3 ]]; then
  # A sequential upload loop cannot pass this barrier.
  for ((attempt=0; attempt<100; attempt++)); do
    count=$(find "$FIXTURE" -name '*.started' | wc -l)
    ((count >= 4)) && break
    sleep 0.02
  done
  ((count >= 4)) || exit 22
  [[ -z "$FAIL_PLATFORM" || "$name" != *"$FAIL_PLATFORM"* ]] || exit 23
else
  for platform in darwin-x64 darwin-arm64 linux-x64-gnu linux-arm64-gnu; do
    test -f "$FIXTURE/brokkai-mjolnir-$platform-1.2.3.ready"
  done
fi
touch "$FIXTURE/$name.ready"
`, { mode: 0o755 });
    const curlBody = neverReadable
      // The registry's read path lags its write path, so a just-published
      // version can keep returning 404 long after npm publish succeeded.
      ? 'exit 1\n'
      : `url="\${@: -1}"
package="\${url#*%2F}"
package="\${package%/*}"
test -f "$FIXTURE/brokkai-$package-1.2.3.ready"
`;
    writeFileSync(join(dir, 'bin/curl'), `#!/bin/bash
${curlBody}`, { mode: 0o755 });
    const result = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(npmWorkflow, 'Publish missing platform packages before the root wrapper')], {
      cwd: dir, encoding: 'utf8', timeout: 10000,
      env: { ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, FIXTURE: dir, FAIL_PLATFORM: fail },
    });
    assert.equal(result.error, undefined, result.error?.message);
    if (fail) assert.notEqual(result.status, 0, result.stdout + result.stderr);
    else assert.equal(result.status, 0, result.stdout + result.stderr);
    const files = readdirSync(dir);
    assert.equal(files.includes('brokkai-mjolnir-1.2.3.started'), !fail);
    // Both other uploads complete even when a sibling fails.
    assert.ok(files.includes('brokkai-mjolnir-darwin-arm64-1.2.3.ready'));
    assert.ok(files.includes('brokkai-mjolnir-linux-arm64-gnu-1.2.3.ready'));
  });
}

const docsWorkflow = readFileSync(join(root, '.github/workflows/docs.yml'), 'utf8');
const sessionBaseWorkflow = readFileSync(join(root, '.github/workflows/publish-session-base-image.yml'), 'utf8');
test('a preparation merge cannot deploy docs or publish the session-base image', () => {
  for (const workflow of [docsWorkflow, sessionBaseWorkflow]) {
    assert.match(workflow, /!contains\(github\.event\.head_commit\.message \|\| '', '\[release-preflight\]'\)/);
  }
});

test('release preflight pins every CI consumer to the exact merged commit', () => {
  assert.match(release, /preflight_commit:/);
  assert.match(release, /inputs\.preflight_commit \|\| github\.sha/);
  assert.match(release, /commit: \$\{\{ needs\.verify-version\.outputs\.commit \}\}/);
  const ci = readFileSync(join(root, '.github/workflows/ci.yml'), 'utf8');
  assert.match(ci, /commit:\n[\s\S]*type: string/);
  assert.equal((ci.match(/ref: \$\{\{ env\.CI_COMMIT \}\}/g) || []).length, 10);
});

test('trusted-publisher preflight uses the production identities without publishing', () => {
  const crates = readFileSync(join(root, '.github/workflows/publish.yml'), 'utf8');
  const npm = readFileSync(join(root, '.github/workflows/publish-npm.yml'), 'utf8');
  const cratesAuthorize = crates.split('  authorize:\n')[1].split(/\n  [\w-]+:\n/)[0];
  const npmAuthorize = npm.split('  authorize:\n')[1].split(/\n  [\w-]+:\n/)[0];
  assert.match(crates, /if: \$\{\{ !inputs\.authorization_only \}\}/);
  assert.match(cratesAuthorize, /environment: crates-io/);
  assert.match(cratesAuthorize, /id-token: write/);
  assert.match(cratesAuthorize, /verify-trusted-publishing\.mjs crates/);
  assert.doesNotMatch(cratesAuthorize, /cargo publish/);
  assert.match(npm, /!inputs\.authorization_only &&/);
  assert.match(npmAuthorize, /environment: npm-publish/);
  assert.match(npmAuthorize, /id-token: write/);
  assert.match(npmAuthorize, /verify-trusted-publishing\.mjs npm/);
  assert.doesNotMatch(npmAuthorize, /npm publish/);
});
