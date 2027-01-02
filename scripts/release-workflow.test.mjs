import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { copyFileSync, cpSync, existsSync, mkdtempSync, mkdirSync, readFileSync, writeFileSync, rmSync, readdirSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import test from 'node:test';
import { runStep } from './lib/workflow-step.mjs';
import { BUILDS, TARGETS, archiveFiles, planRelease, releaseAssets } from './plan-release.mjs';

const root = resolve(import.meta.dirname, '..');
const TAG = 'v1.2.3';
const COMMIT = 'a'.repeat(40);
function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), 'mj-release-workflow-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}
function bash(script, options) {
  return spawnSync('bash', ['-euo', 'pipefail', '-c', script], { encoding: 'utf8', ...options });
}
function executable(path, text) {
  writeFileSync(path, `#!/bin/bash\nset -euo pipefail\n${text}\n`, { mode: 0o755 });
}
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
const workflowFile = name => readFileSync(join(root, '.github/workflows', name), 'utf8');

const release = workflowFile('release.yml');
function jobBlocks(workflow) {
  const blocks = {};
  for (const part of workflow.split(/\n  (?=[\w-]+:\n)/).slice(1)) {
    blocks[part.slice(0, part.indexOf(':'))] = part;
  }
  return blocks;
}
const jobs = jobBlocks(release.slice(release.indexOf('\njobs:\n')));
// Each upload-artifact step of a job: the artifact's name and the paths it names.
function uploads(block) {
  return [...block.matchAll(/uses: actions\/upload-artifact@v\d+\n(?: {8}if: .+\n)? {8}with:\n {10}name: (.+)\n {10}path: (\|\n(?: {12}.+\n)+|.+\n)/g)]
    .map(match => ({
      name: match[1].trim(),
      paths: match[2].startsWith('|') ? match[2].split('\n').slice(1).map(line => line.trim()).filter(Boolean) : [match[2].trim()],
    }));
}
const atTag = text => text.replaceAll('${{ env.RELEASE_TAG }}', TAG);

// release.yml runs a build job only when the plan names it, and the plan
// reuses artifacts by name, so both sides must name the same jobs, artifacts
// and files. Each job hands go/scripts/package-release.sh the tag, the commit
// and the notices it downloaded, and uploads what that script's interface
// says it writes for the runner's operating system.
const RUNNERS = { linux: 'ubuntu-latest', macos: 'macos-latest', windows: 'windows-latest' };
// The job of release.yml that runs each build. The macOS job calls go-macos.yml,
// which holds its runner and its steps, so those are read from that file.
const BUILD_JOB = { linux: 'build-linux', macos: 'macos', windows: 'build-windows' };
const macosWorkflow = workflowFile('go-macos.yml');
const macosLane = jobBlocks(macosWorkflow.slice(macosWorkflow.indexOf('\njobs:\n'))).macos;
for (const [build, artifacts] of Object.entries(BUILDS)) {
  test(`${BUILD_JOB[build]} packages on ${RUNNERS[build]} and uploads exactly the files the release plan names`, t => {
    const caller = jobs[BUILD_JOB[build]];
    assert.ok(caller, `release.yml has no ${BUILD_JOB[build]} job`);
    if (build === 'macos') assert.match(caller, /^    uses: \.\/\.github\/workflows\/go-macos\.yml$/m);
    const block = build === 'macos' ? macosLane : caller;
    assert.ok(block, 'go-macos.yml has no macos job');
    assert.match(block, new RegExp(`^    runs-on: ${RUNNERS[build]}$`, 'm'));
    // One runner each: the organisation's macOS runners are capped.
    assert.doesNotMatch(block, /^    strategy:/m);
    assert.ok(caller.includes(`contains(fromJSON(needs.verify-version.outputs.build), '${build}')`));

    const dir = fixture(t);
    const files = artifacts.flatMap(artifact => archiveFiles(artifact.slice('archive-'.length), TAG));
    mkdirSync(join(dir, 'go/scripts'), { recursive: true });
    executable(join(dir, 'go/scripts/package-release.sh'), `
printf '%s\\n' "$@" > "$FIXTURE/arguments"
out=""
while (($#)); do
  if [ "$1" = --out ]; then out="$2"; fi
  shift
done
mkdir -p "$out"
for file in $PACKAGED; do printf '%s' "$file" > "$out/$file"; done`);
    const notices = block.match(/uses: actions\/download-artifact@v\d+\n {8}with:\n {10}name: release-notices\n {10}path: (.+)\n/);
    assert.ok(notices, 'the job does not download the release notices');
    const result = bash(runStep(block, 'Package archives'), {
      cwd: dir, env: { ...process.env, FIXTURE: dir, PACKAGED: files.join(' '), RELEASE_TAG: TAG, RELEASE_COMMIT: COMMIT },
    });
    assert.equal(result.status, 0, result.stderr);
    const args = readFileSync(join(dir, 'arguments'), 'utf8').trim().split('\n');
    assert.equal(args.length, 8, args.join(' '));
    const options = Object.fromEntries([0, 2, 4, 6].map(index => [args[index], args[index + 1]]));
    assert.deepEqual(
      { tag: options['--tag'], commit: options['--commit'], notices: options['--notices'] },
      { tag: TAG, commit: COMMIT, notices: notices[1].trim() },
    );

    // The macOS job also uploads the desktop installers, which are not archives.
    const uploaded = uploads(block).filter(upload => upload.name.startsWith('archive-'));
    assert.deepEqual(uploaded.map(upload => upload.name), artifacts);
    for (const upload of uploaded) {
      const expected = archiveFiles(upload.name.slice('archive-'.length), TAG);
      assert.deepEqual(upload.paths.map(atTag), expected.map(file => `${options['--out']}/${file}`));
      for (const path of upload.paths.map(atTag)) assert.ok(existsSync(join(dir, path)), `${path} was not packaged`);
    }
    assert.deepEqual(readdirSync(join(dir, options['--out'])).sort(), files.toSorted());
  });
}

test('release.yml has one job for each build of the release plan and no other', () => {
  const builds = Object.keys(jobs).filter(job => job.startsWith('build-') || job === 'macos');
  assert.deepEqual(builds.sort(), Object.values(BUILD_JOB).sort());
  assert.deepEqual(Object.values(BUILDS).flat().sort(), TARGETS.map(target => `archive-${target}`).sort());
  assert.deepEqual(uploads(jobs['release-notices']).map(upload => upload.name), ['release-notices']);
  // No other job may add to what the release job downloads as archive-*.
  for (const [job, block] of Object.entries(jobs)) {
    if (Object.values(BUILD_JOB).includes(job) || job === 'import') continue;
    for (const upload of uploads(block)) assert.doesNotMatch(upload.name, /^archive-/, job);
  }
});

// The archives a build job staged, as the release job downloads them.
function stagedArchives(dir) {
  const staged = join(dir, 'artifacts');
  mkdirSync(staged);
  for (const target of TARGETS) {
    const [archive, , copy] = archiveFiles(target, TAG);
    const bytes = Buffer.alloc(70 * 1024, target);
    for (const name of copy ? [archive, copy] : [archive]) {
      writeFileSync(join(staged, name), bytes);
      writeFileSync(join(staged, `${name}.sha256`), `${sha256(bytes)}  ${name}\n`);
    }
  }
  return staged;
}
const linux = archiveFiles('x86_64-unknown-linux-gnu', TAG);
const differentCopy = Buffer.alloc(70 * 1024, 'another build');
for (const { label, damage, passes = false } of [
  { label: 'accepts the fourteen files a release publishes', damage: () => {}, passes: true },
  { label: 'refuses a missing checksum sidecar', damage: staged => rmSync(join(staged, archiveFiles('x86_64-pc-windows-msvc', TAG)[1])) },
  { label: 'refuses a missing transitional Linux name', damage: staged => { rmSync(join(staged, linux[2])); rmSync(join(staged, linux[3])); } },
  { label: 'refuses a file a release does not publish', damage: staged => writeFileSync(join(staged, `brokk-mjolnir-${TAG}-riscv64-unknown-linux-gnu.tar.gz`), 'extra') },
  { label: 'refuses an archive that does not match its checksum', damage: staged => writeFileSync(join(staged, archiveFiles('aarch64-apple-darwin', TAG)[0]), 'damaged') },
  {
    label: 'refuses a transitional Linux name that is not a copy of its archive',
    damage: staged => {
      writeFileSync(join(staged, linux[2]), differentCopy);
      writeFileSync(join(staged, linux[3]), `${sha256(differentCopy)}  ${linux[2]}\n`);
    },
  },
]) {
  test(`the release job ${label}`, t => {
    const dir = fixture(t);
    const staged = stagedArchives(dir);
    assert.deepEqual(readdirSync(staged).sort(), releaseAssets(TAG).filter(name => name !== 'daemon-image.txt').sort());
    damage(staged);
    const result = bash(runStep(jobs.release, 'Check the staged archives'), {
      cwd: staged, env: { ...process.env, RELEASE_TAG: TAG },
    });
    if (passes) assert.equal(result.status, 0, result.stderr);
    else assert.notEqual(result.status, 0, result.stdout);
  });
}

// The draft must hold exactly what was staged before it can be published.
for (const { label, stage = () => {}, publish, passes = false } of [
  { label: 'accepts a draft holding the fifteen staged files', publish: () => {}, passes: true },
  {
    label: 'accepts a draft that also holds the staged desktop installers',
    stage: dir => {
      mkdirSync(join(dir, 'desktop-installers'));
      for (const name of ['Mjolnir-Desktop-1.2.3-linux-x86_64.AppImage', 'latest-linux.yml']) writeFileSync(join(dir, 'desktop-installers', name), name);
    },
    publish: (published, dir) => cpSync(join(dir, 'desktop-installers'), published, { recursive: true }),
    passes: true,
  },
  {
    label: 'refuses a draft that lost a desktop installer',
    stage: dir => {
      mkdirSync(join(dir, 'desktop-installers'));
      writeFileSync(join(dir, 'desktop-installers', 'latest.yml'), 'desktop');
    },
    publish: () => {},
  },
  { label: 'refuses a draft that lost an asset', publish: published => rmSync(join(published, linux[3])) },
  { label: 'refuses a draft with an asset nobody staged', publish: published => writeFileSync(join(published, 'latest.yml'), 'desktop') },
  { label: 'refuses a draft whose asset differs from the staged file', publish: published => writeFileSync(join(published, 'daemon-image.txt'), 'another image\n') },
]) {
  test(`the release job ${label}`, t => {
    const dir = fixture(t);
    stagedArchives(dir);
    writeFileSync(join(dir, 'daemon-image.txt'), 'ghcr.io/test/mjolnir/daemon:1.2.3@sha256:abc\n');
    const published = join(dir, 'published');
    cpSync(join(dir, 'artifacts'), published, { recursive: true });
    copyFileSync(join(dir, 'daemon-image.txt'), join(published, 'daemon-image.txt'));
    assert.deepEqual(readdirSync(published).sort(), releaseAssets(TAG).toSorted());
    stage(dir);
    publish(published, dir);
    mkdirSync(join(dir, 'bin'));
    executable(join(dir, 'bin/gh'), `
[ "$1 $2 $3" = "release download ${TAG}" ]
while (($#)); do
  if [ "$1" = --dir ]; then cp "$FIXTURE/published/"* "$2/"; fi
  shift
done`);
    const result = bash(runStep(jobs.release, 'Verify uploaded draft assets'), {
      cwd: dir,
      env: { ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, FIXTURE: dir, RELEASE_TAG: TAG, GITHUB_REPOSITORY: 'test/mjolnir' },
    });
    if (passes) assert.equal(result.status, 0, result.stderr);
    else assert.notEqual(result.status, 0, result.stdout);
  });
}

// The gate: a release is published only if an install of the last Rust
// release moves to the new Linux archive. The Rust side is a published
// release, pinned, and is unpacked apart from the new archive because a
// preflight may carry the same tag as that release.
const gate = jobs['upgrade-from-3-1-0'];
const lastRustRelease = gate.match(/^      LAST_RUST_RELEASE: (v\d+\.\d+\.\d+)$/m)?.[1];
function archive(dir, name, marker) {
  mkdirSync(join(dir, 'build', name), { recursive: true });
  writeFileSync(join(dir, 'build', name, 'mj'), marker);
  const packed = spawnSync('tar', ['czf', join(dir, `${name}.tar.gz`), '-C', join(dir, 'build'), name]);
  assert.equal(packed.status, 0, String(packed.stderr));
  rmSync(join(dir, 'build'), { recursive: true });
  writeFileSync(join(dir, `${name}.tar.gz.sha256`), `${sha256(readFileSync(join(dir, `${name}.tar.gz`)))}  ${name}.tar.gz\n`);
}
for (const { label, tag, corrupt = false } of [
  { label: 'a new version', tag: 'v9.9.9' },
  { label: "a preflight of the last Rust release's own tag", tag: lastRustRelease },
  { label: 'a Rust archive that does not match its checksum', tag: 'v9.9.9', corrupt: true },
]) {
  test(`the gate hands the store from the last Rust release to ${label}`, t => {
    assert.equal(lastRustRelease, 'v3.1.0');
    const dir = fixture(t);
    const work = join(dir, 'switch');
    mkdirSync(join(dir, 'bin'));
    mkdirSync(join(dir, 'tests/e2e'), { recursive: true });
    executable(join(dir, 'bin/gh'), `
printf '%s\\n' "$*" > "$FIXTURE/gh-arguments"
while (($#)); do
  if [ "$1" = --dir ]; then cp "$FIXTURE/rust-release/"* "$2/"; fi
  shift
done`);
    executable(join(dir, 'bin/python3'), `
printf '%s\\n' "$@" > "$FIXTURE/python-arguments"
while (($#)); do
  case "$1" in --rust|--go) cat "$2/mj" >> "$FIXTURE/builds"; echo >> "$FIXTURE/builds" ;; esac
  shift
done`);
    const rust = `brokk-mjolnir-${lastRustRelease}-x86_64-unknown-linux-gnu`;
    const next = `brokk-mjolnir-${tag}-x86_64-unknown-linux-gnu`;
    mkdirSync(join(dir, 'rust-release'));
    archive(join(dir, 'rust-release'), rust, 'the Rust build');
    if (corrupt) writeFileSync(join(dir, 'rust-release', `${rust}.tar.gz.sha256`), `${'0'.repeat(64)}  ${rust}.tar.gz\n`);
    // The artifact download step puts the new archive where its `path` says.
    const download = gate.match(/name: archive-x86_64-unknown-linux-gnu\n {10}path: (.+)\n/);
    assert.equal(join(dir, download[1].trim()), work);
    mkdirSync(work);
    archive(work, next, 'the new build');
    const env = {
      ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, FIXTURE: dir,
      RELEASE_TAG: tag, LAST_RUST_RELEASE: lastRustRelease, MJ_RELIABILITY_ARTIFACTS: join(dir, 'evidence'),
    };
    const fetched = bash(runStep(gate, "Download the 3.1.0 x86_64 Linux archive"), { cwd: dir, env });
    assert.equal(fetched.status, 0, fetched.stderr);
    assert.equal(
      readFileSync(join(dir, 'gh-arguments'), 'utf8').trim(),
      `release download ${lastRustRelease} --repo BrokkAi/mjolnir --dir switch/rust --pattern ${rust}.tar.gz --pattern ${rust}.tar.gz.sha256`,
    );
    const step = gate.split('      - name: Upgrade a 3.1.0 install to this release\n')[1].split('\n      - ')[0];
    assert.match(step, /^        working-directory: switch$/m);
    const result = bash(runStep(gate, 'Upgrade a 3.1.0 install to this release'), { cwd: work, env });
    if (corrupt) {
      assert.notEqual(result.status, 0);
      assert.ok(!existsSync(join(dir, 'python-arguments')), 'the switch ran on an archive that failed its checksum');
      return;
    }
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(
      readFileSync(join(dir, 'python-arguments'), 'utf8').trim().split('\n'),
      ['../tests/e2e/implementation_switch.py', '--rust', `rust/${rust}`, '--go', next],
    );
    assert.equal(readFileSync(join(dir, 'builds'), 'utf8'), 'the Rust build\nthe new build\n');
  });
}

// Nothing may make the gate, or any other job, pass when it failed: the only
// step allowed to fail without failing the release is the announcement.
test('the gate decides the release', () => {
  const tolerant = [...release.matchAll(/^ *continue-on-error:.*$/gm)];
  assert.equal(tolerant.length, 1);
  const announcement = jobs.release.split('      - name: Announce release on Discord\n')[1];
  assert.match(announcement, /^        continue-on-error: true$/m);
  const needs = jobs.release.match(/^    needs: \[(.+)\]$/m)[1].split(', ');
  assert.ok(needs.includes('upgrade-from-3-1-0'));
  assert.ok(jobs.release.includes("(needs.upgrade-from-3-1-0.result == 'success' || needs.verify-version.outputs.gate != 'true') &&"));
  assert.ok(gate.includes("needs.verify-version.outputs.gate == 'true'"));
  assert.match(gate, /^    needs: \[verify-version, import, build-linux\]$/m);
});

// A job that reads needs.<job> without listing the job gets an empty string
// and no error, which is how the release once ran CI on the wrong commit.
test('every job of release.yml lists the jobs whose results and outputs it reads', () => {
  for (const [job, block] of Object.entries(jobs)) {
    const declared = block.match(/^    needs: (?:\[(.+)\]|(.+))$/m);
    const needs = new Set((declared?.[1] ?? declared?.[2] ?? '').split(', ').filter(Boolean));
    for (const reference of block.matchAll(/needs\.([\w-]+)\./g)) {
      assert.ok(needs.has(reference[1]), `${job} reads needs.${reference[1]} without needing it`);
    }
    for (const needed of needs) assert.ok(jobs[needed], `${job} needs ${needed}, which is not a job`);
  }
});

// The workflows a release runs. Each one release.yml calls must accept the
// inputs it is given, and each test workflow must check out the commit it is
// handed in every job, or the release would test another commit.
function workflowCallInputs(workflow) {
  const section = workflow.split('\n  workflow_call:\n')[1]?.split(/\n  \w/)[0];
  if (section === undefined) return null;
  return [...section.matchAll(/^      (\w+):$/gm)].map(match => match[1]);
}
test('release.yml calls only Go and script checks, each on the released commit', () => {
  const called = {};
  for (const [job, block] of Object.entries(jobs)) {
    const uses = block.match(/^    uses: \.\/\.github\/workflows\/(.+)$/m);
    if (!uses) continue;
    const inputs = block.split('\n    with:\n')[1]?.split(/\n    \w/)[0] ?? '';
    called[job] = { workflow: uses[1], inputs: [...inputs.matchAll(/^      (\w+):/gm)].map(match => match[1]), block };
  }
  assert.deepEqual(
    Object.fromEntries(Object.entries(called).map(([job, { workflow }]) => [job, workflow])),
    {
      'publish-daemon-image': 'publish-daemon-image.yml',
      ci: 'go.yml',
      macos: 'go-macos.yml',
      'ci-windows': 'go-windows.yml',
      checks: 'checks.yml',
      desktop: 'desktop.yml',
    },
  );
  for (const [job, { workflow, inputs, block }] of Object.entries(called)) {
    const accepted = workflowCallInputs(workflowFile(workflow));
    assert.ok(accepted, `${workflow} cannot be called`);
    for (const input of inputs) assert.ok(accepted.includes(input), `${job} passes ${input}, which ${workflow} does not accept`);
    assert.ok(block.includes('commit: ${{ needs.verify-version.outputs.commit }}'), `${job} is not given the released commit`);
  }
  for (const job of ['ci', 'macos', 'ci-windows', 'checks']) {
    const workflow = workflowFile(called[job].workflow);
    assert.match(workflow, /^  CI_COMMIT: \$\{\{ inputs\.commit \|\| github\.sha \}\}$/m);
    const checkouts = workflow.match(/uses: actions\/checkout@v\d+/g).length;
    assert.equal((workflow.match(/ref: \$\{\{ env\.CI_COMMIT \}\}/g) || []).length, checkouts, `${called[job].workflow} has a job that checks out another commit`);
    // The release publishes only when each of them passed.
    assert.ok(jobs.release.includes(`needs.${job}.result == 'success'`), `the release does not wait for ${job}`);
  }
  // The only workflow a release starts by dispatch is npm's.
  assert.deepEqual([...release.matchAll(/gh workflow run (\S+)/g)].map(match => match[1]), ['publish-npm.yml']);
  // The Rust toolchain builds nothing a release ships or checks.
  for (const workflow of [release, workflowFile('publish-npm.yml'), workflowFile('checks.yml')]) {
    assert.doesNotMatch(workflow, /\bcargo\b|rust-toolchain|Cargo\.(toml|lock)/);
  }
});

// The tag must name the version the commit builds, whose one owner is the Go
// constant PackageVersion.
for (const { label, tag, passes } of [
  { label: 'accepts the tag of the committed PackageVersion', tag: 'v4.5.6', passes: true },
  { label: 'refuses a tag that names another version', tag: 'v4.5.7', passes: false },
]) {
  test(`verify-version ${label}`, t => {
    const dir = fixture(t);
    mkdirSync(join(dir, '.release-tooling/scripts'), { recursive: true });
    copyFileSync(join(root, 'scripts/package-version.mjs'), join(dir, '.release-tooling/scripts/package-version.mjs'));
    mkdirSync(join(dir, 'go/internal/core'), { recursive: true });
    writeFileSync(join(dir, 'go/internal/core/worker_build.go'), 'package core\n\nconst PackageVersion = "4.5.6"\n');
    const git = (...args) => {
      const result = spawnSync('git', ['-c', 'user.name=test', '-c', 'user.email=test@example.invalid', '-c', 'commit.gpgsign=false', ...args], { cwd: dir, encoding: 'utf8' });
      assert.equal(result.status, 0, result.stderr);
      return result.stdout.trim();
    };
    git('init', '--quiet');
    git('add', 'go');
    git('commit', '--quiet', '--message', 'Release 4.5.6');
    const output = join(dir, 'github-output');
    writeFileSync(output, '');
    const result = bash(runStep(jobs['verify-version'], 'Check the tag against the Go PackageVersion'), {
      cwd: dir, env: { ...process.env, RELEASE_TAG: tag, GITHUB_OUTPUT: output },
    });
    if (!passes) {
      assert.notEqual(result.status, 0);
      assert.match(result.stderr, /v4\.5\.7 does not name this commit's version, 4\.5\.6/);
      assert.equal(readFileSync(output, 'utf8'), '');
      return;
    }
    assert.equal(result.status, 0, result.stderr);
    assert.equal(readFileSync(output, 'utf8'), `version=4.5.6\ncommit=${git('rev-parse', 'HEAD')}\n`);
  });
}

// The plan step hands the planner its inputs in the order it reads them, and
// every job reads the plan through verify-version's outputs.
test('verify-version publishes every output of the release plan', t => {
  const dir = fixture(t);
  mkdirSync(join(dir, '.release-tooling/scripts'), { recursive: true });
  copyFileSync(join(root, 'scripts/plan-release.mjs'), join(dir, '.release-tooling/scripts/plan-release.mjs'));
  const output = join(dir, 'github-output');
  writeFileSync(output, '');
  const sources = { 'archive-x86_64-pc-windows-msvc': 7, 'release-notices': 9 };
  const result = bash(runStep(jobs['verify-version'], 'Plan the release'), {
    cwd: dir, env: { ...process.env, SOURCES: JSON.stringify(sources), RELEASE_PUBLISHED: 'false', PREFLIGHT: 'true', GITHUB_OUTPUT: output },
  });
  assert.equal(result.status, 0, result.stderr);
  const planned = Object.fromEntries(readFileSync(output, 'utf8').trim().split('\n').map(line => [line.slice(0, line.indexOf('=')), line.slice(line.indexOf('=') + 1)]));
  assert.deepEqual(planned, {
    import: JSON.stringify([{ artifact: 'archive-x86_64-pc-windows-msvc', run: 7 }, { artifact: 'release-notices', run: 9 }]),
    build: JSON.stringify(['linux', 'macos']),
    notices: 'false',
    gate: 'true',
    publish_release: 'false',
  });
  const outputs = jobs['verify-version'].split('\n    outputs:\n')[1].split('\n    steps:\n')[0];
  const fromPlan = [...outputs.matchAll(/^      (\w+): \$\{\{ steps\.plan\.outputs\.(\w+) \}\}$/gm)];
  assert.deepEqual(fromPlan.map(match => match[2]).sort(), Object.keys(planned).sort());
  for (const [, name, source] of fromPlan) assert.equal(name, source);
  for (const reference of release.matchAll(/needs\.verify-version\.outputs\.(\w+)/g)) {
    assert.match(outputs, new RegExp(`^      ${reference[1]}: `, 'm'), `verify-version has no output ${reference[1]}`);
  }
});

// The artifact listing of a release run that packaged everything, with the
// artifacts of the checks beside the archives.
const packagedRun = [...TARGETS.map(target => `archive-${target}`), 'release-notices', 'web-viewer-deterministic', 'npm-tarballs-v1.2.3'];
const without = (...names) => packagedRun.filter(name => !names.includes(name));
const archivesOf = (...builds) => builds.flatMap(build => BUILDS[build]);
for (const { label, available, releasePublished, preflight = false, expected } of [
  {
    label: 'a tag with no earlier run builds everything',
    available: [],
    releasePublished: false,
    expected: { import: [], build: ['linux', 'macos', 'windows'], notices: true, gate: true, publishRelease: true },
  },
  {
    label: 'a run that packaged every archive is only gated and published',
    available: packagedRun,
    releasePublished: false,
    expected: { import: TARGETS.map(target => `archive-${target}`), build: [], notices: false, gate: true, publishRelease: true },
  },
  {
    // A build uploads both of its archives, so the job runs again rather than
    // importing the one archive that survived.
    label: 'a missing archive rebuilds only its own operating system, with the notices it had',
    available: without('archive-aarch64-apple-darwin'),
    releasePublished: false,
    expected: { import: [...archivesOf('linux', 'windows'), 'release-notices'], build: ['macos'], notices: false, gate: true, publishRelease: true },
  },
  {
    label: 'a build without earlier notices generates them',
    available: without('archive-x86_64-pc-windows-msvc', 'release-notices'),
    releasePublished: false,
    expected: { import: archivesOf('linux', 'macos'), build: ['windows'], notices: true, gate: true, publishRelease: true },
  },
  {
    label: 'a published release produces nothing and has nothing to gate',
    available: packagedRun,
    releasePublished: true,
    expected: { import: [], build: [], notices: false, gate: false, publishRelease: false },
  },
  {
    label: 'a preflight builds and gates everything but never publishes',
    available: [],
    releasePublished: false,
    preflight: true,
    expected: { import: [], build: ['linux', 'macos', 'windows'], notices: true, gate: true, publishRelease: false },
  },
]) {
  test(`release plan: ${label}`, () => {
    const plan = planRelease({ available, releasePublished, preflight });
    assert.deepEqual({ ...plan, import: plan.import.toSorted() }, { ...expected, import: expected.import.toSorted() });
  });
}

const npmWorkflow = workflowFile('publish-npm.yml');
const publishImage = workflowFile('publish-daemon-image.yml');

// The release's containerized daemon defaults to daemon:<version>, so the
// tagged workflow must publish that image and must not move the floating
// :latest tag that development builds use.
test('a release publishes its version image and leaves :latest to master', () => {
  const job = jobs['publish-daemon-image'];
  assert.match(job, /uses: \.\/\.github\/workflows\/publish-daemon-image\.yml/);
  assert.match(job, /extra_tags: \$\{\{ needs\.verify-version\.outputs\.version \}\}/);
  assert.match(job, /publish_latest: \$\{\{ 'false' \}\}/);
  assert.match(jobs.release, /needs: \[[^\]]*publish-daemon-image\]/);
  assert.match(jobs.release, /IMAGE_DIGEST: \$\{\{ needs\.verify-version\.outputs\.image_digest \|\| needs\.publish-daemon-image\.outputs\.digest \}\}/);
  assert.match(jobs.release, /ghcr\.io\/brokkai\/mjolnir\/daemon:%s@%s/);
  assert.match(jobs.release, /^            daemon-image\.txt$/m);
});

// A preflight must prove every public deliverable can be assembled while the
// publication steps remain unreachable from its dispatch input.
test('preflight packages every deliverable without dispatching publication', () => {
  assert.match(release, /preflight_tag:/);
  // Publishing is gated on the planner output, which is false for a preflight.
  for (const step of ['Stage the release image reference', 'Create release', 'Verify uploaded draft assets', 'Publish release']) {
    assert.ok(jobs.release.includes(`      - name: ${step}\n        if: github.repository == 'BrokkAi/mjolnir' && needs.verify-version.outputs.publish_release == 'true'\n`), step);
  }
  // The archives are checked whenever the run has them, so a preflight too.
  for (const step of ['Download all artifacts', 'Check the staged archives']) {
    assert.ok(jobs.release.includes(`      - name: ${step}\n        if: needs.verify-version.outputs.gate == 'true'\n`), step);
  }
  assert.match(release, /publish: \$\{\{ inputs\.preflight_tag && 'false' \|\| 'true' \}\}/);
  assert.match(release, /name: Package npm preflight/);
  assert.ok(jobs.release.includes("(inputs.preflight_tag == '' || needs.package-npm.result == 'success')"));
  const npmDispatch = release.split('      - name: Dispatch npm publishing\n')[1].split('\n      - name:')[0];
  assert.match(npmDispatch, /if: \$\{\{ github\.repository == 'BrokkAi\/mjolnir' && !inputs\.preflight_tag \}\}/);
  assert.match(release, /name: release-preflight-\$\{\{ env\.RELEASE_TAG \}\}/);
  assert.match(release, /inputs\.preflight_commit \|\| github\.sha/);
});

// A phase-boundary preparation merge can suppress the master-only image push,
// but the same reusable workflow must still build both architectures without
// pushing when release.yml calls it for preflight.
test('image preflight builds both architectures without publishing', () => {
  const buildOnly = publishImage.split('      - name: Build without publishing\n')[1].split('      - name: Build and push by digest\n')[0];
  assert.match(buildOnly, /if: inputs.publish == 'false'/);
  assert.match(buildOnly, /outputs: type=cacheonly/);
  assert.match(publishImage, /github\.repository == 'BrokkAi\/mjolnir' \|\| inputs\.publish == 'false'/);
  assert.doesNotMatch(jobs.release.split('    steps:')[0], /github\.repository/);
  assert.doesNotMatch(buildOnly, /push=true/);
  assert.match(publishImage, /\[release-preflight\]/);
  const merge = publishImage.split('  merge:\n')[1];
  assert.match(merge, /if: github\.repository == 'BrokkAi\/mjolnir' && inputs\.publish != 'false'/);
});

const nightly = workflowFile('nightly.yml');
test('nightly leaves a preflight-only preparation merge unreleased', () => {
  assert.match(nightly, /git log -1 --format=%B HEAD \| grep -Fq '\[release-preflight\]'/);
  assert.match(nightly, /Not releasing: HEAD is a preflight-only preparation merge/);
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
  // Hard-won: d1432308fd: the registry answered "not found" for an image and a
  // tag it had just accepted, and the job failed although both were published.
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
if [ ! -e "$RUNNER_TEMP/seen-$3" ]; then
  touch "$RUNNER_TEMP/seen-$3"
  echo 'ERROR: ghcr.io/test/mjolnir/daemon: not found' >&2
  exit 1
fi
case "$*" in
  *imagetools\\ inspect*) echo 'sha256:deadbeef' ;;
esac
`, { mode: 0o755 });
    writeFileSync(join(dir, 'bin/sleep'), '#!/bin/bash\n', { mode: 0o755 });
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
        RUNNER_TEMP: join(dir, 'bin'),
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
    const result = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(jobs.release, 'Publish release')], {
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

// Hard-won: #1903: npm refused v3.1.0, the first release that also carried the Go build's archives.
test('npm downloads assets when the release lookup omits its embedded asset list', t => {
  const dir = fixture(t);
  const work = join(dir, 'work');
  mkdirSync(work);
  mkdirSync(join(dir, 'bin'));
  // Everything a release publishes: the archives npm ships, and beside them
  // the Windows zip, the daemon image pointer and the Linux archives under
  // their transitional names.
  const assets = releaseAssets(TAG).map((name, index) => {
    const id = index + 1;
    const data = name.endsWith('.sha256') || name === 'daemon-image.txt' ? Buffer.from(`${id}  ${name}\n`) : Buffer.alloc(70 * 1024, id);
    writeFileSync(join(dir, String(id)), data);
    return { id, name, size: data.length };
  });
  assert.equal(assets.length, 15);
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
    env: { ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, FIXTURE: dir, RELEASE_TAG: TAG },
  });
  const result = run();
  assert.equal(result.status, 0, result.stderr);
  // npm ships no Windows package and needs neither the image pointer nor a second copy of the Linux archives.
  const npmAssets = assets.filter(asset => !asset.name.includes('-windows-msvc.') && asset.name !== 'daemon-image.txt'
    && !asset.name.startsWith('brokk-mjolnir-go-'));
  assert.deepEqual(readdirSync(join(work, 'release-assets')).sort(), npmAssets.map(asset => asset.name).sort());
  for (const asset of npmAssets) {
    assert.deepEqual(readFileSync(join(work, 'release-assets', asset.name)), readFileSync(join(dir, String(asset.id))));
  }
  rmSync(join(work, 'release-assets'), { recursive: true });
  writeFileSync(join(dir, 'assets.json'), JSON.stringify(assets.filter(asset => asset.name !== `brokk-mjolnir-${TAG}-x86_64-unknown-linux-gnu.tar.gz`)));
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
    // The version comes from the tag the package job confirmed.
    const result = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(npmWorkflow, 'Publish missing platform packages before the root wrapper')], {
      cwd: dir, encoding: 'utf8', timeout: 10000,
      env: { ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, FIXTURE: dir, FAIL_PLATFORM: fail, RELEASE_TAG: TAG },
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

const docsWorkflow = workflowFile('docs.yml');
const sessionBaseWorkflow = workflowFile('publish-session-base-image.yml');
test('a preparation merge cannot deploy docs or publish the session-base image', () => {
  for (const workflow of [docsWorkflow, sessionBaseWorkflow]) {
    assert.match(workflow, /!contains\(github\.event\.head_commit\.message \|\| '', '\[release-preflight\]'\)/);
  }
});

test('trusted-publisher preflight uses the production identity without publishing', () => {
  const npmAuthorize = npmWorkflow.split('  authorize:\n')[1].split(/\n  [\w-]+:\n/)[0];
  assert.match(npmWorkflow, /^    if: \$\{\{ !inputs\.authorization_only \}\}$/m);
  assert.match(npmAuthorize, /environment: npm-publish/);
  assert.match(npmAuthorize, /id-token: write/);
  assert.match(npmAuthorize, /verify-trusted-publishing\.mjs npm/);
  assert.doesNotMatch(npmAuthorize, /npm publish/);
});
