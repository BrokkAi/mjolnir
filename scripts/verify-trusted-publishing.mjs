#!/usr/bin/env node
// Exercises the same GitHub OIDC exchanges the npm publisher uses, without
// uploading or changing any registry state.
import assert from 'node:assert/strict';
import { writeFileSync } from 'node:fs';

const NPM_ENVIRONMENT = 'npm-publish';

const mode = process.argv[2];
const evidenceArgument = process.argv.indexOf('--evidence');
const evidencePath = evidenceArgument === -1 ? null : process.argv[evidenceArgument + 1];
if (mode !== 'npm' || (evidenceArgument !== -1 && !evidencePath)) {
  throw new Error('usage: verify-trusted-publishing.mjs npm [--evidence FILE]');
}

const writeEvidence = evidence => {
  if (!evidencePath) return;
  const commit = process.env.RELEASE_COMMIT;
  const tag = process.env.RELEASE_TAG;
  assert.match(commit || '', /^[0-9a-f]{40}$/);
  assert.match(tag || '', /^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/);
  writeFileSync(evidencePath, `${JSON.stringify({ commit, tag, publication: false, ...evidence }, null, 2)}\n`);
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

await verifyNpm();
