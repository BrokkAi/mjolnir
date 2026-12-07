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
const version = (process.env.RELEASE_TAG || '').replace(/^v/, '');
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
    const metadata = Buffer.from(JSON.stringify({ name: crate, vers: version, readme: null, readme_file: null }));
    const metadataLength = Buffer.alloc(4);
    metadataLength.writeUInt32LE(metadata.length);
    // crates.io validates the trusted-publisher token and crate scope before it
    // reads the tarball. Omitting the tarball makes an authorized probe stop at
    // HTTP 400, while a crate outside the token scope stops at HTTP 403.
    const response = await fetch('https://crates.io/api/v1/crates/new', {
      method: 'PUT',
      headers: {
        authorization: `Bearer ${token}`,
        'content-type': 'application/octet-stream',
        'user-agent': 'mjolnir-release-preflight',
      },
      body: Buffer.concat([metadataLength, metadata]),
    });
    const detail = await response.text();
    assert.equal(response.status, 400, `${crate} trusted-publisher probe was rejected or did not stop at the missing tarball: HTTP ${response.status} ${detail}`);
    assert.match(detail, /invalid tarball length/, `${crate} trusted-publisher probe reached an unexpected branch: ${detail}`);
  }
  writeEvidence({ provider: 'crates.io', workflow: CRATES_WORKFLOW, environment: CRATES_ENVIRONMENT, packages: crates, method: 'metadata-only publish authorization probe' });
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
    assert.ok(response.ok, `npm trusted-publisher exchange failed for ${pkg}: HTTP ${response.status}`);
    const data = await response.json();
    assert.ok(data.token, `npm trusted-publisher exchange returned no token for ${pkg}`);
  }
  writeEvidence({ provider: 'npm', workflow: 'publish-npm.yml', environment: NPM_ENVIRONMENT, packages });
  console.log(`npm authorization: all ${packages.length} packages accept the configured GitHub trusted publisher for the ${NPM_ENVIRONMENT} environment`);
};

if (mode === 'crates') await verifyCrates();
else await verifyNpm();
