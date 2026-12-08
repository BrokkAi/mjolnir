#!/usr/bin/env node
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const REPO = 'BrokkAi/mjolnir';
const HOST = 'github.com';
const TARGETS = [
  'x86_64-unknown-linux-gnu',
  'aarch64-unknown-linux-gnu',
  'x86_64-apple-darwin',
  'aarch64-apple-darwin',
  'x86_64-pc-windows-msvc',
];
const releaseWorkflow = readFileSync('.github/workflows/release.yml', 'utf8');
const publishImageWorkflow = readFileSync('.github/workflows/publish-daemon-image.yml', 'utf8');
const cratesWorkflow = readFileSync('.github/workflows/publish.yml', 'utf8');
const npmWorkflow = readFileSync('.github/workflows/publish-npm.yml', 'utf8');
const CRATES = [
  'brokk-mj-voice-worker', 'brokk-mj-core', 'brokk-mj-harness-install',
  'brokk-mj-build-id', 'brokk-mj-review', 'brokk-mj-transcript',
  'brokk-mj-checkpoint', 'brokk-mj-client', 'brokk-mj-microvm',
  'brokk-mj-worker-mcp', 'brokk-mj-worker-review', 'brokk-mj-worker-runtime',
  'brokk-mj-worker', 'brokk-mj-targets', 'brokk-mj-session-types',
  'brokk-mj-store', 'brokk-mj-accounts', 'brokk-mj-import',
  'brokk-mj-sessionwiki', 'brokk-mj-build-cache', 'brokk-mj-worker-staging',
  'brokk-mj-worker-launch', 'brokk-mj-session-runtime', 'brokk-mj-review-host',
  'brokk-mj-profile-catalog', 'brokk-mj-github-relevance',
  'brokk-mj-github-watch', 'brokk-mj-controller', 'brokk-mj-setup',
  'brokk-mj-server', 'brokk-mj-daemon', 'brokk-mj-chat', 'brokk-mj-tui',
  'brokk-mjolnir',
];
const NPM = [
  '@brokkai/mjolnir',
  '@brokkai/mjolnir-darwin-x64',
  '@brokkai/mjolnir-darwin-arm64',
  '@brokkai/mjolnir-linux-x64-gnu',
  '@brokkai/mjolnir-linux-arm64-gnu',
];

const mode = process.argv[2];
if (!['build', 'version', 'authorization', 'published'].includes(mode)) {
  throw new Error('usage: release-preflight.mjs build|version|authorization|published');
}
for (const name of ['RELEASE_COMMIT', 'RELEASE_TAG', 'RELEASE_DESTINATION', 'RELEASE_PLAN_JSON']) {
  assert.ok(process.env[name], `${name} is required`);
}
const commit = process.env.RELEASE_COMMIT;
const tag = process.env.RELEASE_TAG;
const version = tag.replace(/^v/, '');
const destination = process.env.RELEASE_DESTINATION;
const plan = JSON.parse(process.env.RELEASE_PLAN_JSON);
assert.equal(plan.commit, commit, 'plan commit does not match RELEASE_COMMIT');
assert.equal(plan.tag, tag, 'plan tag does not match RELEASE_TAG');
assert.ok(plan.destinations.some(item => item.name === destination), `destination is absent from plan: ${destination}`);

const run = (file, args, options = {}) => execFileSync(file, args, {
  cwd: process.cwd(),
  encoding: 'utf8',
  stdio: options.inherit ? 'inherit' : ['ignore', 'pipe', 'pipe'],
  ...options,
});
const gh = (args, options = {}) => run('gh', args, {
  ...options,
  env: { ...process.env, GH_HOST: HOST },
});
const ghJson = endpoint => JSON.parse(gh(['api', endpoint]));
const ghSucceeds = (endpoint) => {
  try {
    gh(['api', endpoint, '--silent']);
    return true;
  } catch (error) {
    const detail = String(error.stdout || '') + String(error.stderr || '');
    if (detail.includes('HTTP 404')) return false;
    throw error;
  }
}
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');

const cargoMetadata = () => {
  return JSON.parse(run('cargo', ['metadata', '--locked', '--no-deps', '--format-version', '1']));
}
const metadataPackages = () => {
  return cargoMetadata().packages.filter(pkg => pkg.publish == null || pkg.publish.length > 0);
}
const assertPublishOrder = () => {
  const packages = metadataPackages();
  assert.deepEqual(packages.map(pkg => pkg.name).sort(), [...CRATES].sort(), 'publishable workspace packages differ from the release destination list');
  const positions = new Map(CRATES.map((crate, index) => [crate, index]));
  for (const pkg of packages) {
    for (const dependency of pkg.dependencies) {
      if (dependency.kind === 'dev' || !positions.has(dependency.name)) continue;
      assert.ok(positions.get(dependency.name) < positions.get(pkg.name), `${pkg.name} is published before its dependency ${dependency.name}`);
    }
  }
  const publishWorkflow = readFileSync('.github/workflows/publish.yml', 'utf8');
  const loop = /for crate in ([\s\S]*?); do\n/.exec(publishWorkflow);
  assert.ok(loop, 'publish.yml has no crate publication loop');
  assert.deepEqual(loop[1].trim().split(/\s+/), CRATES, 'publish.yml crate order differs from release preflight');
}
const cratePath = (crate) => {
  if (crate.length === 1) return `1/${crate}`;
  if (crate.length === 2) return `2/${crate}`;
  if (crate.length === 3) return `3/${crate[0]}/${crate}`;
  return `${crate.slice(0, 2)}/${crate.slice(2, 4)}/${crate}`;
}
const registryJson = async (response) => {
  const text = await response.text();
  return text ? JSON.parse(text) : null;
}
const cratesIndex = async (crate) => {
  const response = await fetch(`https://index.crates.io/${cratePath(crate)}`, {
    headers: { 'user-agent': 'mjolnir-release-preflight' },
  });
  assert.equal(response.status, 200, `crates.io index lookup failed for ${crate}`);
  return (await response.text()).split('\n').filter(Boolean).map(line => JSON.parse(line));
}
const npmVersion = async (pkg, wanted = version) => {
  return fetch(`https://registry.npmjs.org/${encodeURIComponent(pkg)}/${wanted}`, {
    headers: { 'user-agent': 'mjolnir-release-preflight' },
  });
}
const ghcrToken = async () => {
  const response = await fetch('https://ghcr.io/token?scope=repository:brokkai/mjolnir/daemon:pull');
  assert.equal(response.status, 200, 'could not obtain anonymous GHCR pull token');
  return (await response.json()).token;
}
const ghcrManifest = async (ref, token, accept = 'application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json') => {
  return fetch(`https://ghcr.io/v2/brokkai/mjolnir/daemon/manifests/${ref}`, {
    headers: { authorization: `Bearer ${token}`, accept },
  });
}
const ghcrManifestDigest = async (imageTag) => {
  const token = await ghcrToken();
  const response = await ghcrManifest(imageTag, token);
  assert.equal(response.status, 200, `GHCR image tag ${imageTag} is missing`);
  const digest = response.headers.get('docker-content-digest');
  assert.match(digest || '', /^sha256:[a-f0-9]{64}$/, `GHCR image tag ${imageTag} has no manifest digest`);
  return digest;
}
const ghcrRevisions = async (imageTag) => {
  const token = await ghcrToken();
  const indexResponse = await ghcrManifest(imageTag, token);
  assert.equal(indexResponse.status, 200, `GHCR image tag ${imageTag} is missing`);
  const index = await registryJson(indexResponse);
  assert.ok(Array.isArray(index.manifests) && index.manifests.length >= 2, `GHCR ${imageTag} is not a multi-arch image`);
  const revisions = [];
  for (const entry of index.manifests) {
    const manifestResponse = await ghcrManifest(entry.digest, token, 'application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json');
    assert.equal(manifestResponse.status, 200, `missing GHCR platform manifest ${entry.digest}`);
    const manifest = await registryJson(manifestResponse);
    const configResponse = await fetch(`https://ghcr.io/v2/brokkai/mjolnir/daemon/blobs/${manifest.config.digest}`, {
      headers: { authorization: `Bearer ${token}` },
    });
    assert.equal(configResponse.status, 200, `missing GHCR config ${manifest.config.digest}`);
    const config = await registryJson(configResponse);
    revisions.push(config.config?.Labels?.['org.brokk.mjolnir.revision'] ?? '');
  }
  return revisions;
}
const homebrewFormula = () => {
  const encoded = gh(['api', 'repos/BrokkAi/homebrew-tap/contents/Formula/mjolnir.rb', '--jq', '.content']).trim();
  return Buffer.from(encoded, 'base64').toString('utf8');
}
const destinationItem = () => {
  const item = plan.destinations.find(item => item.name === destination);
  assert.ok(item, `destination is absent from plan: ${destination}`);
  return item;
}
const destinationKind = () => destinationItem().kind;
const destinationCrate = () => {
  assert.equal(destinationKind(), 'crates.io');
  const prefix = 'crates.io/';
  assert.ok(destination.startsWith(prefix), `invalid crate destination: ${destination}`);
  const crate = destination.slice(prefix.length);
  assert.ok(CRATES.includes(crate), `unknown crate destination: ${destination}`);
  return crate;
}
const destinationNpm = () => {
  assert.equal(destinationKind(), 'npm');
  const prefix = 'npm/';
  assert.ok(destination.startsWith(prefix), `invalid npm destination: ${destination}`);
  const pkg = destination.slice(prefix.length);
  assert.ok(NPM.includes(pkg), `unknown npm destination: ${destination}`);
  return pkg;
}
const assertGitHubJob = (runId, jobName, runRepo = REPO) => {
  const jobs = ghJson(`repos/${runRepo}/actions/runs/${runId}/jobs?per_page=100`).jobs;
  const job = jobs.find(item => item.name === jobName);
  assert.ok(job, `run ${runId} has no job named ${jobName}`);
  assert.equal(job.status, 'completed', `${jobName} is not complete`);
  assert.equal(job.conclusion, 'success', `${jobName} did not succeed`);
}
const assertRunContext = (runId, expected, runRepo = REPO) => {
  const actual = ghJson(`repos/${runRepo}/actions/runs/${runId}`);
  for (const [field, value] of Object.entries(expected)) {
    assert.equal(actual[field], value, `run ${runId} has ${field}=${actual[field]}, expected ${value}`);
  }
}
const preflightRun = async () => {
  assert.ok(plan.preflight_run_id, 'plan is missing preflight_run_id');
  const runData = ghJson(`repos/${REPO}/actions/runs/${plan.preflight_run_id}`);
  assert.equal(runData.name, 'GitHub Release', 'preflight run is not GitHub Release');
  assert.equal(runData.event, 'workflow_dispatch', 'preflight run is not a workflow dispatch');
  assert.equal(runData.head_sha, commit, 'preflight run has the wrong commit');
  assert.equal(runData.status, 'completed', 'preflight run is not complete');
  assert.equal(runData.conclusion, 'success', 'preflight run did not succeed');
  const jobs = ghJson(`repos/${REPO}/actions/runs/${plan.preflight_run_id}/jobs?per_page=100`).jobs;
  const bad = jobs.filter(job => !['success', 'skipped'].includes(job.conclusion));
  assert.deepEqual(bad.map(job => `${job.name}:${job.conclusion}`), [], 'preflight has failed, cancelled, or incomplete jobs');
  const required = [
    'Verify release version', 'CI / Rust formatting', 'CI / Dependency licenses',
    'CI / Tests (libraries)', 'CI / macOS / macOS (aarch64-apple-darwin)',
    'CI / Windows / Windows (x86_64-pc-windows-msvc)',
    'Generate release notices', 'Build worker x86_64-unknown-linux-musl',
    'Build worker aarch64-unknown-linux-musl', 'Build x86_64-unknown-linux-gnu',
    'Build aarch64-unknown-linux-gnu', 'Build macOS (x86_64-apple-darwin)',
    'Build macOS (aarch64-apple-darwin)', 'Build x86_64-pc-windows-msvc',
    'Publish daemon image / Build amd64', 'Publish daemon image / Build arm64',
    'Package crates preflight', 'Package npm preflight', 'Create GitHub Release',
    ...TARGETS.map(target => `Package ${target}`),
  ];
  for (const name of required) {
    const job = jobs.find(item => item.name === name);
    assert.ok(job, `preflight is missing ${name}`);
    assert.equal(job.conclusion, 'success', `preflight job ${name} did not succeed`);
  }
  return runData;
}
const artifactNames = (runId) => {
  const response = ghJson(`repos/${REPO}/actions/runs/${runId}/artifacts?per_page=100`);
  assert.ok(!response.artifacts.some(item => item.expired), 'a required Actions artifact has expired');
  return new Set(response.artifacts.map(item => item.name));
}
const downloadArtifact = (runId, name, directory) => {
  gh(['run', 'download', String(runId), '--repo', REPO, '--name', name, '--dir', directory], { inherit: true });
}
const verifyTrustedPublisherArtifact = ({ runId, name, provider, environment, packages }) => {
  assert.ok(artifactNames(runId).has(name), `missing trusted-publisher artifact ${name}`);
  const temporary = mkdtempSync(join(tmpdir(), 'mj-trusted-publisher-'));
  try {
    downloadArtifact(runId, name, temporary);
    const evidence = JSON.parse(readFileSync(join(temporary, 'trusted-publishing-evidence.json'), 'utf8'));
    assert.deepEqual(
      { commit: evidence.commit, tag: evidence.tag, publication: evidence.publication, provider: evidence.provider, environment: evidence.environment },
      { commit, tag, publication: false, provider, environment },
      `${name} does not identify this non-publishing authorization check`,
    );
    assert.deepEqual(evidence.packages.toSorted(), packages.toSorted(), `${name} checked a different package set`);
  } finally {
    rmSync(temporary, { recursive: true, force: true });
  }
}

const walkFiles = (directory, prefix = '') => {
  const files = [];
  for (const entry of readdirSync(directory, { withFileTypes: true })) {
    const path = prefix ? `${prefix}/${entry.name}` : entry.name;
    if (entry.isDirectory()) files.push(...walkFiles(join(directory, entry.name), path));
    else if (entry.isFile()) files.push(path);
    else throw new Error(`release archive contains a non-file payload: ${path}`);
  }
  return files.sort();
}
const verifyArchive = (archive, target) => {
  const name = `brokk-mjolnir-${tag}-${target}`;
  const extension = target.endsWith('windows-msvc') ? 'zip' : 'tar.gz';
  const entries = extension === 'zip'
    ? run('unzip', ['-Z1', archive]).split('\n').filter(Boolean)
    : run('tar', ['-tzf', archive]).split('\n').filter(Boolean);
  assert.ok(entries.every(entry => entry.startsWith(`${name}/`)), `${name} has files outside its top-level directory`);
  const extracted = mkdtempSync(join(tmpdir(), 'mj-release-archive-'));
  try {
    if (extension === 'zip') run('unzip', ['-q', archive, '-d', extracted]);
    else run('tar', ['-xzf', archive, '-C', extracted]);
    const directory = join(extracted, name);
    const manifest = JSON.parse(readFileSync(join(directory, 'release-manifest.json'), 'utf8'));
    assert.deepEqual(
      { schema: manifest.schema, tag: manifest.tag, version: manifest.version, commit: manifest.commit, target: manifest.target },
      { schema: 1, tag, version, commit, target },
      `${name} does not identify the proposed release`,
    );
    const actual = walkFiles(directory).filter(path => path !== 'release-manifest.json');
    const listed = manifest.files.map(file => file.path);
    assert.equal(new Set(listed).size, listed.length, `${name} manifest lists a file more than once`);
    assert.deepEqual(listed.toSorted(), actual, `${name} payload differs from its manifest`);
    const files = new Map(manifest.files.map(file => [file.path, file]));
    for (const file of manifest.files) {
      assert.ok(file.path && !file.path.startsWith('/') && !file.path.split('/').includes('..'), `${name} manifest has an unsafe path: ${file.path}`);
      const absolute = join(directory, ...file.path.split('/'));
      assert.equal(sha256(readFileSync(absolute)), file.sha256, `${name} hash mismatch for ${file.path}`);
      const mode = (statSync(absolute).mode & 0o777).toString(8).padStart(4, '0');
      assert.equal(mode, file.mode, `${name} mode mismatch for ${file.path}`);
    }

    const required = [
      'README.md', 'LICENSE', 'licenses/SOURCE.md', 'licenses/OFL-1.1.md',
      'licenses/THIRD_PARTY_LICENSES.html', 'licenses/SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt',
    ];
    const executable = [];
    if (target.endsWith('windows-msvc')) required.push('mj.exe');
    else {
      required.push('mj', 'mj-voice-worker');
      executable.push('mj', 'mj-voice-worker');
    }
    if (target.endsWith('apple-darwin')) {
      required.push('mj-worker');
      executable.push('mj-worker');
    }
    const workers = target.endsWith('windows-msvc')
      ? ['x86_64-unknown-linux-musl', 'aarch64-unknown-linux-musl']
      : ['x86_64-unknown-linux-musl', 'aarch64-unknown-linux-musl', 'x86_64-apple-darwin', 'aarch64-apple-darwin'];
    for (const worker of workers) {
      const path = `mj-worker-${worker}`;
      required.push(path);
      if (!target.endsWith('windows-msvc')) executable.push(path);
    }
    for (const path of required) assert.ok(files.has(path), `${name} is missing ${path}`);
    for (const path of executable) assert.equal(files.get(path).mode, '0755', `${name} does not mark ${path} executable`);
    return manifest;
  } finally {
    rmSync(extracted, { recursive: true, force: true });
  }
}
const verifyArchives = async (root, names = null) => {
  for (const target of TARGETS) {
    const name = `brokk-mjolnir-${tag}-${target}`;
    const extension = target.endsWith('windows-msvc') ? 'zip' : 'tar.gz';
    const archive = join(root, `${name}.${extension}`);
    const sidecar = `${archive}.sha256`;
    if (names) assert.ok(names.has(`archive-${target}`), `missing archive-${target}`);
    const expected = readFileSync(sidecar, 'utf8').trim().split(/\s+/)[0].toLowerCase();
    assert.match(expected, /^[a-f0-9]{64}$/);
    assert.equal(sha256(readFileSync(archive)), expected, `checksum mismatch for ${name}`);
    verifyArchive(archive, target);
  }
}
const verifyBuild = async () => {
  await preflightRun();
  assert.equal(run('git', ['rev-parse', 'HEAD']).trim(), commit, 'checkout is not RELEASE_COMMIT');
  assertPublishOrder();
  const packages = metadataPackages();
  assert.deepEqual(packages.map(pkg => pkg.name).sort(), [...CRATES].sort());
  assert.ok(packages.every(pkg => pkg.version === version), 'a workspace package has the wrong version');
  const names = artifactNames(plan.preflight_run_id);
  for (const required of [
    ...TARGETS.map(target => `archive-${target}`),
    `crate-packages-${tag}`, `npm-tarballs-${tag}`, `release-preflight-${tag}`,
  ]) assert.ok(names.has(required), `preflight artifact is missing: ${required}`);
  const temp = mkdtempSync(join(tmpdir(), 'mj-preflight-build-'));
  try {
    downloadArtifact(plan.preflight_run_id, `release-preflight-${tag}`, join(temp, 'metadata'));
    const metadata = JSON.parse(readFileSync(join(temp, 'metadata', 'release-preflight.json'), 'utf8'));
    assert.deepEqual(metadata, { commit, tag, publication: false });
    downloadArtifact(plan.preflight_run_id, `crate-packages-${tag}`, join(temp, 'crates'));
    const crateFiles = new Set(readdirSync(join(temp, 'crates')));
    for (const crate of CRATES) assert.ok(crateFiles.has(`${crate}-${version}.crate`), `missing crate package ${crate}`);
    downloadArtifact(plan.preflight_run_id, `npm-tarballs-${tag}`, join(temp, 'npm'));
    const npmFiles = new Set(readdirSync(join(temp, 'npm')));
    for (const file of [
      `brokkai-mjolnir-${version}.tgz`,
      `brokkai-mjolnir-darwin-x64-${version}.tgz`,
      `brokkai-mjolnir-darwin-arm64-${version}.tgz`,
      `brokkai-mjolnir-linux-x64-gnu-${version}.tgz`,
      `brokkai-mjolnir-linux-arm64-gnu-${version}.tgz`,
    ]) assert.ok(npmFiles.has(file), `missing npm tarball ${file}`);
    for (const target of TARGETS) downloadArtifact(plan.preflight_run_id, `archive-${target}`, join(temp, 'archives'));
    await verifyArchives(join(temp, 'archives'), names);
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
  console.log(`build: exact preflight ${plan.preflight_run_id} at ${commit} (${tag}) contains CI/build/package evidence and validated archives, crates, npm tarballs, and a non-publication marker`);
}

const verifyVersion = async () => {
  assertPublishOrder();
  const kind = destinationKind();
  if (kind === 'github-release' || kind === 'github-update-feed') {
    assert.equal(run('git', ['ls-remote', '--tags', 'origin', `refs/tags/${tag}`]).trim(), '', `remote tag ${tag} already exists`);
    assert.equal(ghSucceeds(`repos/${REPO}/releases/tags/${tag}`), false, `GitHub release ${tag} already exists`);
    const latest = JSON.parse(gh(['api', `repos/${REPO}/releases/latest`]));
    assert.equal(latest.tag_name, plan.previous_release_tag, 'GitHub latest-release feed is not the configured previous release');
    console.log(`version: GitHub release/tag ${tag} is unused and the latest-release feed still names ${plan.previous_release_tag}`);
  } else if (kind === 'crates.io') {
    const crate = destinationCrate();
    const records = await cratesIndex(crate);
    assert.equal(records.some(record => record.vers === version), false, `${crate} ${version} already exists on crates.io`);
    console.log(`version: ${crate} ${version} is unused on crates.io`);
  } else if (kind === 'npm') {
    const pkg = destinationNpm();
    const response = await npmVersion(pkg);
    assert.equal(response.status, 404, `${pkg}@${version} already exists on npm`);
    await response.body?.cancel();
    console.log(`version: ${pkg}@${version} is unused on npm`);
  } else if (kind === 'container-image') {
    const token = await ghcrToken();
    const commitTag = `sha-${commit.slice(0, 7)}`;
    for (const imageTag of [version, commitTag]) {
      const imageResponse = await ghcrManifest(imageTag, token);
      assert.equal(imageResponse.status, 404, `ghcr.io/brokkai/mjolnir/daemon:${imageTag} already exists`);
      await imageResponse.body?.cancel();
    }
    console.log(`version: ghcr.io/brokkai/mjolnir/daemon:${version} and :${commitTag} are unused`);
  } else if (kind === 'homebrew') {
    assert.doesNotMatch(homebrewFormula(), new RegExp(`^  version "${version.replaceAll('.', '\\.')}"$`, 'm'), `Homebrew formula already contains ${version}`);
    console.log(`version: Homebrew formula does not contain ${version}`);
  } else {
    throw new Error(`unsupported destination kind: ${kind}`);
  }
}

const verifyAuthorization = async () => {
  assert.equal(plan.previous_release_commit, '9ff3f88f459e45c4900b6ce2fc518a8f941c9ecb');
  assert.equal(plan.previous_release_tag, 'v2.81.1');
  const evidence = plan.publisher_evidence;
  assert.ok(evidence, 'plan is missing publisher_evidence');
  const authorizationRuns = plan.authorization_runs || {};
  const kind = destinationKind();
  await preflightRun();
  if (kind === 'github-release' || kind === 'github-update-feed' || kind === 'container-image') {
    assertRunContext(evidence.github_release_run_id, {
      name: 'GitHub Release', event: 'push', head_branch: plan.previous_release_tag,
      head_sha: plan.previous_release_commit, conclusion: 'success',
    });
    assertGitHubJob(evidence.github_release_run_id, 'Create GitHub Release');
    assert.match(releaseWorkflow, /permissions:\n      actions: write\n      contents: write/);
    assertGitHubJob(plan.preflight_run_id, 'Create GitHub Release');
    if (kind === 'github-release' || kind === 'github-update-feed') {
      console.log('authorization: the configured GitHub token published v2.81.1 through Create GitHub Release, and the current release job has contents:write');
      return;
    }
    assertGitHubJob(evidence.github_release_run_id, 'Publish daemon image / Build amd64');
    assertGitHubJob(plan.preflight_run_id, 'Publish daemon image / Build amd64');
    assertGitHubJob(plan.preflight_run_id, 'Publish daemon image / Build arm64');
    assertGitHubJob(evidence.github_release_run_id, 'Publish daemon image / Build arm64');
    for (const imageTag of ['2.81.1', `sha-${plan.previous_release_commit.slice(0, 7)}`]) {
      const revisions = await ghcrRevisions(imageTag);
      assert.ok(revisions.length >= 2 && revisions.every(revision => revision === plan.previous_release_commit), `GHCR ${imageTag} was not published from the previous release commit`);
    }
    assert.match(publishImageWorkflow, /permissions:\n  contents: read\n  packages: write/);
    console.log('authorization: the configured GitHub token built and published both GHCR v2.81.1 architectures from the previous release commit, and the current image workflow has packages:write');
  } else if (kind === 'crates.io') {
    const runId = authorizationRuns.crates_run_id;
    assert.ok(runId, 'plan is missing authorization_runs.crates_run_id');
    assertRunContext(runId, {
      name: 'Publish to crates.io', event: 'workflow_dispatch',
      head_sha: commit, conclusion: 'success',
    });
    assertGitHubJob(runId, 'Verify crates.io trusted publishing');
    const deployments = ghJson(`repos/${REPO}/deployments?per_page=100`);
    assert.ok(deployments.some(item => item.environment === 'crates-io' && item.sha === commit), 'no current crates-io environment deployment is recorded for the release commit');
    verifyTrustedPublisherArtifact({ runId, name: `crates-trusted-publishing-preflight-${tag}`, provider: 'crates.io', environment: 'crates-io', packages: CRATES });
    assert.match(cratesWorkflow, /environment: crates-io\n[\s\S]*id-token: write/);
    console.log(`authorization: the current ${runId} run exchanged GitHub OIDC for a crates.io token and verified all ${CRATES.length} crate trust configurations`);
  } else if (kind === 'npm') {
    const runId = authorizationRuns.npm_run_id;
    assert.ok(runId, 'plan is missing authorization_runs.npm_run_id');
    assertRunContext(runId, {
      name: 'Package and publish npm', event: 'workflow_dispatch',
      head_sha: commit, conclusion: 'success',
    });
    assertGitHubJob(runId, 'Verify npm trusted publishing');
    verifyTrustedPublisherArtifact({ runId, name: `npm-trusted-publishing-preflight-${tag}`, provider: 'npm', environment: 'npm-publish', packages: NPM });
    assert.match(npmWorkflow, /environment: npm-publish\n[\s\S]*id-token: write/);
    console.log(`authorization: the current ${runId} run exchanged GitHub OIDC for npm tokens and verified all ${NPM.length} package trust configurations`);
  } else if (kind === 'homebrew') {
    assertRunContext(evidence.homebrew_run_id, {
      name: 'Update formulae', event: 'schedule', head_branch: 'main', conclusion: 'success',
    }, 'BrokkAi/homebrew-tap');
    assertGitHubJob(evidence.homebrew_run_id, 'update', 'BrokkAi/homebrew-tap');
    const formula = homebrewFormula();
    assert.match(formula, /^  version "2\.81\.1"$/m, 'Homebrew formula is not the previous successful release');
    assert.match(formula, /releases\/download\/v2\.81\.1/, 'Homebrew formula does not consume GitHub release assets');
    console.log('authorization: the configured tap workflow updated the Homebrew formula to consume v2.81.1');
  } else {
    throw new Error(`unsupported destination kind: ${kind}`);
  }
}

const githubReleasePublished = async () => {
  const release = JSON.parse(gh(['release', 'view', tag, '--repo', REPO, '--json', 'tagName,isDraft,publishedAt,assets,url']));
  assert.equal(release.tagName, tag);
  assert.equal(release.isDraft, false);
  assert.ok(release.publishedAt, 'GitHub release has no publication timestamp');
  const expected = new Set(['daemon-image.txt']);
  for (const target of TARGETS) {
    const suffix = target.endsWith('windows-msvc') ? 'zip' : 'tar.gz';
    expected.add(`brokk-mjolnir-${tag}-${target}.${suffix}`);
    expected.add(`brokk-mjolnir-${tag}-${target}.${suffix}.sha256`);
  }
  const assets = new Map(release.assets.map(asset => [asset.name, asset]));
  for (const name of expected) {
    assert.ok(assets.has(name), `GitHub release is missing ${name}`);
    assert.ok(assets.get(name).size > 0, `GitHub release asset is empty: ${name}`);
  }
  assert.equal(assets.size, expected.size, 'GitHub release has an unexpected asset set');

  const refs = run('git', ['ls-remote', '--tags', 'origin', `refs/tags/${tag}`, `refs/tags/${tag}^{}`])
    .trim().split('\n').filter(Boolean);
  const direct = refs.find(line => line.endsWith(`refs/tags/${tag}`))?.split(/\s+/)[0];
  const peeled = refs.find(line => line.endsWith(`refs/tags/${tag}^{}`))?.split(/\s+/)[0];
  assert.equal(peeled || direct, commit, `published tag ${tag} does not resolve to RELEASE_COMMIT`);

  const downloaded = mkdtempSync(join(tmpdir(), 'mj-release-published-'));
  try {
    gh(['release', 'download', tag, '--repo', REPO, '--dir', downloaded, '--pattern', '*']);
    assert.deepEqual(readdirSync(downloaded).sort(), [...expected].sort(), 'downloaded GitHub release asset set differs from the release');
    await verifyArchives(downloaded);
    const pointer = readFileSync(join(downloaded, 'daemon-image.txt'), 'utf8').trim();
    assert.match(pointer, new RegExp(`^ghcr\\.io/brokkai/mjolnir/daemon:${version.replaceAll('.', '\\.')}@sha256:[a-f0-9]{64}$`), 'release daemon-image pointer does not name this version');
  } finally {
    rmSync(downloaded, { recursive: true, force: true });
  }

  const latest = JSON.parse(gh(['api', `repos/${REPO}/releases/latest`]));
  assert.equal(latest.tag_name, tag, 'GitHub latest update feed does not point at this release');
  console.log(`github/BrokkAi/mjolnir-release: ${release.url} is published with all 11 verified assets, tag ${tag} resolves to ${commit}, and it is the latest update feed`);
}
const githubUpdateFeedPublished = async () => {
  const release = JSON.parse(gh(["release", "view", tag, "--repo", REPO, "--json", "tagName,isDraft,publishedAt,url"]));
  assert.equal(release.tagName, tag);
  assert.equal(release.isDraft, false);
  assert.ok(release.publishedAt, "GitHub release has no publication timestamp");

  const refs = run("git", ["ls-remote", "--tags", "origin", "refs/tags/" + tag, "refs/tags/" + tag + "^{}"])
    .trim().split("\n").filter(Boolean);
  const direct = refs.find(line => line.endsWith("refs/tags/" + tag))?.split(/\s+/)[0];
  const peeled = refs.find(line => line.endsWith("refs/tags/" + tag + "^{}"))?.split(/\s+/)[0];
  assert.equal(peeled || direct, commit, "published tag " + tag + " does not resolve to RELEASE_COMMIT");

  const latest = JSON.parse(gh(["api", "repos/" + REPO + "/releases/latest"]));
  assert.equal(latest.tag_name, tag, "GitHub latest update feed does not point at this release");
  console.log("github/BrokkAi/mjolnir-latest-feed: " + release.url + " is published and the GitHub latest-release feed names " + tag + " at " + commit);
}
const cratesPublished = async () => {
  for (const crate of [destinationCrate()]) {
    const records = await cratesIndex(crate);
    const record = records.find(item => item.vers === version);
    assert.ok(record, `${crate} ${version} is missing from crates.io`);
    assert.equal(record.yanked, false, `${crate} ${version} is unexpectedly yanked`);
    const response = await fetch(`https://static.crates.io/crates/${crate}/${crate}-${version}.crate`, {
      headers: { 'user-agent': 'mjolnir-release-preflight' },
    });
    assert.equal(response.status, 200, `download failed for ${crate} ${version}`);
    const bytes = Buffer.from(await response.arrayBuffer());
    assert.equal(sha256(bytes), record.cksum, `downloaded checksum mismatch for ${crate} ${version}`);
    assert.ok(bytes.length > 0);
  }
  console.log(`crates.io/${destinationCrate()}: ${version} is published, unyanked, downloadable, and matches the registry checksum`);
}

const npmPublished = async () => {
  for (const pkg of NPM) {
    const response = await npmVersion(pkg);
    assert.equal(response.status, 200, `${pkg}@${version} is missing from npm`);
    const data = await response.json();
    assert.equal(data.version, version);
    assert.equal(data._npmUser?.name, 'GitHub Actions', `${pkg}@${version} lacks the trusted publisher`);
    assert.equal(data._npmUser?.trustedPublisher?.id, 'github', `${pkg}@${version} lacks GitHub trusted publishing`);
    assert.ok(data.dist?.attestations?.url, `${pkg}@${version} lacks provenance`);
    const tarball = await fetch(data.dist.tarball, { headers: { 'user-agent': 'mjolnir-release-preflight' } });
    assert.equal(tarball.status, 200, `npm tarball download failed for ${pkg}`);
    const bytes = Buffer.from(await tarball.arrayBuffer());
    const match = /^sha512-([A-Za-z0-9+/=]+)$/.exec(data.dist.integrity || '');
    assert.ok(match, `${pkg}@${version} has no sha512 integrity`);
    assert.equal(createHash('sha512').update(bytes).digest('base64'), match[1], `npm integrity mismatch for ${pkg}`);
    const distTagsResponse = await fetch(`https://registry.npmjs.org/-/package/${encodeURIComponent(pkg)}/dist-tags`, {
      headers: { 'user-agent': 'mjolnir-release-preflight' },
    });
    assert.equal(distTagsResponse.status, 200, `npm dist-tags lookup failed for ${pkg}`);
    const distTags = await distTagsResponse.json();
    const channel = version.includes('-') ? 'next' : 'latest';
    assert.equal(distTags[channel], version, `${pkg} ${channel} dist-tag does not point at ${version}`);
  }
  if (destination === 'npm/@brokkai/mjolnir') {
    const root = await (await npmVersion('@brokkai/mjolnir')).json();
    assert.deepEqual(Object.keys(root.optionalDependencies).sort(), NPM.slice(1).sort());
    assert.ok(Object.values(root.optionalDependencies).every(value => value === version));
  }
  console.log(`npm: all ${NPM.length} packages at ${version} are present with GitHub trusted-publisher identity, provenance, downloadable tarballs, and valid integrity`);
}

const imagePublished = async () => {
  const commitTag = `sha-${commit.slice(0, 7)}`;
  const versionDigest = await ghcrManifestDigest(version);
  const commitDigest = await ghcrManifestDigest(commitTag);
  assert.equal(commitDigest, versionDigest, 'version and commit image tags resolve to different manifests');
  const revisions = await ghcrRevisions(version);
  assert.ok(revisions.length >= 2, 'release image has fewer than two architectures');
  assert.ok(revisions.every(revision => revision === commit), 'release image labels do not identify RELEASE_COMMIT');
  const pointerResponse = await fetch(`https://github.com/${REPO}/releases/download/${tag}/daemon-image.txt`);
  assert.equal(pointerResponse.status, 200, 'release daemon-image pointer download failed');
  const pointer = (await pointerResponse.text()).trim();
  assert.match(pointer, new RegExp(`^ghcr\\.io/brokkai/mjolnir/daemon:${version.replaceAll('.', '\\.')}@sha256:[a-f0-9]{64}$`));
  console.log(`ghcr.io/brokkai/mjolnir/daemon:${version}: multi-arch manifest exists, every platform records revision ${commit}, and the release pointer is present`);
}

const homebrewPublished = async () => {
  const formula = homebrewFormula();
  assert.match(formula, new RegExp("^  version \"" + version.replaceAll(".", "\\.") + "\"$", "m"), "Homebrew formula has not advanced to " + version);
  const release = JSON.parse(gh(["release", "view", tag, "--repo", REPO, "--json", "assets"]));
  const expected = [];
  for (const target of TARGETS.filter(item => !item.includes("windows"))) {
    const assetName = "brokk-mjolnir-" + tag + "-" + target + ".tar.gz";
    assert.ok(formula.includes(assetName), "Homebrew formula is missing " + target);
    const asset = release.assets.find(item => item.name === assetName);
    assert.ok(asset, "published GitHub release is missing " + assetName);
    const digest = String(asset.digest || "").replace(/^sha256:/, "");
    assert.match(digest, /^[a-f0-9]{64}$/, assetName + " has no published SHA-256 digest");
    expected.push(digest);
  }
  const actual = [...formula.matchAll(/^\s*sha256 "([a-f0-9]{64})"$/gm)].map(match => match[1]);
  assert.deepEqual(actual.toSorted(), expected.toSorted(), "Homebrew formula checksums differ from published release assets");
  console.log("homebrew/BrokkAi/tap/mjolnir: formula advertises " + version + " and all four archive checksums match the GitHub release");
}

if (mode === 'build') await verifyBuild();
else if (mode === 'version') await verifyVersion();
else if (mode === 'authorization') await verifyAuthorization();
else {
  const kind = destinationKind();
  if (kind === 'github-release') await githubReleasePublished();
  else if (kind === 'github-update-feed') await githubUpdateFeedPublished();
  else if (kind === 'crates.io') await cratesPublished();
  else if (kind === 'npm') await npmPublished();
  else if (kind === 'container-image') await imagePublished();
  else if (kind === 'homebrew') await homebrewPublished();
  else throw new Error(`unsupported destination kind: ${kind}`);
}
