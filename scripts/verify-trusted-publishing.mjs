#!/usr/bin/env node
// Exercises the same GitHub OIDC exchanges the crates.io and npm publishers
// use, without uploading or changing any registry state.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { writeFileSync } from 'node:fs';

const REPOSITORY = 'BrokkAi/mjolnir';
const CRATES_WORKFLOW = 'publish.yml';
const CRATES_ENVIRONMENT = 'crates-io';
const NPM_ENVIRONMENT = 'npm-publish';

const mode = process.argv[2];
const evidenceArgument = process.argv.indexOf('--evidence');
const evidencePath = evidenceArgument === -1 ? null : process.argv[evidenceArgument + 1];
if (!['crates', 'npm'].includes(mode) || (evidenceArgument !== -1 && !evidencePath)) {
  throw new Error('usage: verify-trusted-publishing.mjs crates|npm [--evidence FILE]');
}

const run = (file, args) => execFileSync(file, args, {
  cwd: process.cwd(),
  encoding: 'utf8',
  stdio: ['ignore', 'pipe', 'pipe'],
});
const cargoMetadata = () => JSON.parse(run('cargo', ['metadata', '--locked', '--no-deps', '--format-version', '1']));
const cargoPackages = () => cargoMetadata().packages
  .filter(pkg => pkg.publish == null || pkg.publish.length > 0)
  .map(pkg => pkg.name)
  .sort();

const writeEvidence = evidence => {
  if (!evidencePath) return;
  const commit = process.env.RELEASE_COMMIT;
  const tag = process.env.RELEASE_TAG;
  assert.match(commit || '', /^[0-9a-f]{40}$/);
  assert.match(tag || '', /^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/);
  writeFileSync(evidencePath, `${JSON.stringify({ commit, tag, publication: false, ...evidence }, null, 2)}\n`);
};

const verifyCrates = async () => {
  const token = process.env.CRATES_IO_TOKEN;
  assert.ok(token, 'CRATES_IO_TOKEN is required');
  const crates = cargoPackages();
  assert.ok(crates.length > 0, 'workspace has no publishable crates');
  for (const crate of crates) {
    const response = await fetch(`https://crates.io/api/v1/trusted_publishing/github_configs?crate=${encodeURIComponent(crate)}`, {
      headers: {
        authorization: `Bearer ${token}`,
        'user-agent': 'mjolnir-release-preflight',
      },
    });
    assert.equal(response.status, 200, `crates.io trusted-publisher lookup failed for ${crate}: HTTP ${response.status}`);
    const data = await response.json();
    const match = data.github_configs?.some(config =>
      config.repository_owner?.toLowerCase() === 'brokkai' &&
      config.repository_name?.toLowerCase() === 'mjolnir' &&
      config.workflow_filename === CRATES_WORKFLOW &&
      config.environment?.toLowerCase() === CRATES_ENVIRONMENT);
    assert.ok(match, `${crate} has no trusted publisher for ${REPOSITORY}/.github/workflows/${CRATES_WORKFLOW} in ${CRATES_ENVIRONMENT}`);
  }
  writeEvidence({ provider: 'crates.io', workflow: CRATES_WORKFLOW, environment: CRATES_ENVIRONMENT, packages: crates });
  console.log(`crates.io authorization: ${crates.length} publishable crates map to ${REPOSITORY}/.github/workflows/${CRATES_WORKFLOW} in the ${CRATES_ENVIRONMENT} environment`);
};

const requestGitHubOidc = async () => {
  assert.ok(process.env.ACTIONS_ID_TOKEN_REQUEST_URL, 'id-token: write is required');
  assert.ok(process.env.ACTIONS_ID_TOKEN_REQUEST_TOKEN, 'GitHub OIDC request token is missing');
  const url = new URL(process.env.ACTIONS_ID_TOKEN_REQUEST_URL);
  url.searchParams.set('audience', 'npm:registry.npmjs.org');
  const response = await fetch(url, {
    headers: { authorization: `Bearer ${process.env.ACTIONS_ID_TOKEN_REQUEST_TOKEN}` },
  });
  assert.equal(response.status, 200, `GitHub OIDC request failed: HTTP ${response.status}`);
  const data = await response.json();
  assert.ok(data.value, 'GitHub OIDC response has no token');
  return data.value;
};

const verifyNpm = async () => {
  const oidc = await requestGitHubOidc();
  const packages = [
    '@brokkai/mjolnir-darwin-x64',
    '@brokkai/mjolnir-darwin-arm64',
    '@brokkai/mjolnir-linux-x64-gnu',
    '@brokkai/mjolnir-linux-arm64-gnu',
    '@brokkai/mjolnir',
  ];
  for (const pkg of packages) {
    const response = await fetch(`https://registry.npmjs.org/-/npm/v1/oidc/token/exchange/package/${encodeURIComponent(pkg)}`, {
      method: 'POST',
      headers: {
        authorization: `Bearer ${oidc}`,
        'user-agent': 'mjolnir-release-preflight',
      },
    });
    assert.equal(response.status, 200, `npm trusted-publisher exchange failed for ${pkg}: HTTP ${response.status}`);
    const data = await response.json();
    assert.ok(data.token, `npm trusted-publisher exchange returned no token for ${pkg}`);
  }
  writeEvidence({ provider: 'npm', workflow: 'publish-npm.yml', environment: NPM_ENVIRONMENT, packages });
  console.log(`npm authorization: all ${packages.length} packages accept the configured GitHub trusted publisher for the ${NPM_ENVIRONMENT} environment`);
};

if (mode === 'crates') await verifyCrates();
else await verifyNpm();
