// The daemon image is built by publish-daemon-image.yml and by
// scripts/build-daemon-image.sh from containers/Containerfile.daemon. No
// check-in job builds it, so these checks are the only guard short of the
// publish workflow going red.
import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import test from 'node:test';
import { runStep } from './lib/workflow-step.mjs';
import { packageVersion } from './package-version.mjs';

const root = resolve(import.meta.dirname, '..');
const containerfile = readFileSync(join(root, 'containers/Containerfile.daemon'), 'utf8');
const publishImage = readFileSync(join(root, '.github/workflows/publish-daemon-image.yml'), 'utf8');
const buildStage = containerfile.split(/^FROM .* AS build$/m)[1].split(/^FROM /m)[0];

// BuildKit scopes an ARG declared before the first FROM to FROM lines only;
// a stage that uses the variable later must redeclare it with a bare
// `ARG NAME` or every reference expands empty and the image build fails at
// run time.
// Hard-won: 93cd85792: a global ARG used in a RUN expanded empty because no
// stage redeclared it, so the go.dev tarball URL 404'd and the former
// image build failed before Go was installed.
test('every global ARG used inside a build stage is redeclared in that stage', () => {
  const lines = containerfile.split('\n');
  const globalArgs = new Set();
  for (const line of lines) {
    if (line.startsWith('FROM ')) break;
    const match = line.match(/^ARG\s+([A-Z][A-Z0-9_]*)/);
    if (match) globalArgs.add(match[1]);
  }

  const violations = [];
  const declared = new Set();
  let stage = 'global scope';
  for (const [index, line] of lines.entries()) {
    if (line.startsWith('FROM ')) {
      stage = line;
      declared.clear();
      continue;
    }
    if (line.startsWith('#')) continue;
    const arg = line.match(/^ARG\s+([A-Z][A-Z0-9_]*)/);
    if (arg) {
      declared.add(arg[1]);
      continue;
    }
    for (const match of line.matchAll(/\$\{([A-Z][A-Z0-9_]*)\}|\$([A-Z][A-Z0-9_]*)/g)) {
      const name = match[1] ?? match[2];
      if (globalArgs.has(name) && !declared.has(name)) {
        violations.push(`line ${index + 1}: ${stage} uses \${${name}} with no in-stage ARG`);
      }
    }
  }
  assert.deepEqual(violations, []);
});

// The official Go images never download another toolchain, so the image's
// must be the one go.mod names, and the stage must be handed the module.
test("the image's build stage has the Go module and the toolchain it names", () => {
  const toolchain = readFileSync(join(root, 'go/go.mod'), 'utf8').match(/^go (\d+\.\d+\.\d+)$/m)[1];
  assert.match(containerfile, new RegExp(`^ARG GO_IMAGE=docker\\.io/library/golang:${toolchain.replaceAll('.', '\\.')}-`, 'm'));
  const dockerignore = readFileSync(join(root, '.dockerignore'), 'utf8').split('\n');
  assert.equal(dockerignore[0], '**');
  assert.ok(dockerignore.includes('!go/'), '.dockerignore excludes the Go module');
  assert.ok(dockerignore.indexOf('go/bin/') > dockerignore.indexOf('!go/'), '.dockerignore admits build output');
  assert.match(buildStage, /^COPY go\/ \.\/$/m);
  assert.match(buildStage, /^WORKDIR \/src\/go$/m);
  // Both images come from the Go build alone.
  for (const file of [
    'containers/Containerfile.daemon', 'scripts/build-daemon-image.sh', 'scripts/build-session-base-image.sh',
    '.github/workflows/publish-daemon-image.yml', '.github/workflows/publish-session-base-image.yml',
  ]) {
    assert.doesNotMatch(readFileSync(join(root, file), 'utf8'), /\bcargo\b|rust-toolchain|Cargo\.(toml|lock)|\.rs\b/i, file);
  }
});

// Edits to what either baked binary is built from must rebuild :latest.
test('the worker inputs and the build context republish the daemon image', () => {
  const paths = publishImage.split('    paths:\n')[1].split(/\n  \w/)[0];
  const filters = [...paths.matchAll(/^      - '([^']+)'$/gm)].map(match => match[1]);
  const covered = path => filters.some(filter => filter === path || (filter.endsWith('/**') && path.startsWith(filter.slice(0, -2))));
  const inputs = readFileSync(join(root, 'go/worker-build-inputs.txt'), 'utf8')
    .split('\n')
    .map(line => line.trim())
    .filter(line => line && !line.startsWith('#'));
  assert.ok(inputs.length > 0);
  for (const input of [...inputs, 'go/cmd/mj/main.go', 'go/scripts/build.sh', 'containers/Containerfile.daemon', '.dockerignore']) {
    assert.ok(covered(input), `${input} is not in the publish path filter`);
  }
});

// The image's build stage cannot see Git, so its caller computes the build's
// identity. The publish workflow and scripts/build-daemon-image.sh each do,
// and both must hand the Containerfile every argument it requires, with the
// values the Go build would have read from this checkout.
test('the publish workflow and the build script give the image the same identity', t => {
  const dir = mkdtempSync(join(tmpdir(), 'mj-daemon-image-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const git = (...args) => {
    const result = spawnSync('git', args, { cwd: root, encoding: 'utf8' });
    assert.equal(result.status, 0, result.stderr);
    return result.stdout.trim();
  };
  const revision = git('rev-parse', 'HEAD');

  const engine = join(dir, 'engine');
  writeFileSync(engine, '#!/bin/bash\nprintf \'%s\\n\' "$@" > "$FIXTURE/arguments"\n', { mode: 0o755 });
  // A session's shell may export the identity of the build it runs.
  const env = { ...process.env, FIXTURE: dir };
  for (const name of ['MJ_BUILD_REVISION', 'MJ_BUILD_COMMIT_TIME', 'MJ_WORKER_INPUTS_ID']) delete env[name];
  const script = spawnSync('bash', [join(root, 'scripts/build-daemon-image.sh'), engine, 'localhost/test/daemon:test'], { cwd: dir, encoding: 'utf8', env });
  assert.equal(script.status, 0, script.stderr);
  const args = readFileSync(join(dir, 'arguments'), 'utf8').trim().split('\n');
  const fromScript = Object.fromEntries(
    args.flatMap((arg, index) => (arg === '--build-arg' ? [args[index + 1].split('=')] : [])),
  );
  assert.equal(args.at(-1), root);
  assert.equal(args[args.indexOf('--file') + 1], join(root, 'containers/Containerfile.daemon'));

  const output = join(dir, 'github-output');
  writeFileSync(output, '');
  const step = spawnSync('bash', ['-euo', 'pipefail', '-c', runStep(publishImage, 'Resolve build identity')], {
    cwd: root, encoding: 'utf8', env: { ...env, REVISION: revision, GITHUB_OUTPUT: output },
  });
  assert.equal(step.status, 0, step.stderr);
  const outputs = Object.fromEntries(readFileSync(output, 'utf8').trim().split('\n').map(line => line.split('=')));
  const builds = [...publishImage.matchAll(/ {10}build-args: \|\n((?: {12}.+\n)+)/g)].map(match => Object.fromEntries(
    match[1].trim().split('\n').map(line => line.trim()
      .replace('${{ env.REVISION }}', revision)
      .replace(/\$\{\{ steps\.identity\.outputs\.(\w+) \}\}/, (_, name) => outputs[name])
      .split('=')),
  ));
  // One step builds for a preflight and one publishes.
  assert.equal(builds.length, 2);
  for (const fromWorkflow of builds) assert.deepEqual(fromWorkflow, fromScript);

  const required = [...buildStage.matchAll(/^ARG (MJ_\w+)$/gm)].map(match => match[1]);
  assert.deepEqual(Object.keys(fromScript).sort(), required.toSorted());
  assert.equal(fromScript.MJ_BUILD_REVISION, revision);
  assert.equal(fromScript.MJ_BUILD_COMMIT_TIME, git('show', '-s', '--format=%ct', 'HEAD'));
  assert.match(fromScript.MJ_WORKER_INPUTS_ID, /^[0-9a-f]{40}$/);
  assert.notEqual(fromScript.MJ_WORKER_INPUTS_ID, revision);
  // The label the image carries, which the build stage compares with what the
  // compiled worker reports.
  assert.equal(fromScript.MJ_WORKER_BUILD_ID, `${packageVersion(root)}+${fromScript.MJ_WORKER_INPUTS_ID}`);
  assert.equal(script.stdout, `${fromScript.MJ_WORKER_BUILD_ID}\n`);
});
