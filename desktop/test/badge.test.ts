import { test } from 'node:test';
import assert from 'node:assert/strict';
import { parseBadgePayload } from '../electron/badge.ts';

test('accepts PNG data and rejects paths, malformed base64 and invalid counts', () => {
  const image = 'data:image/png;base64,iVBORw0KGgo=';
  assert.equal(parseBadgePayload(1, image)?.image?.toString('hex'), '89504e470d0a1a0a');
  assert.deepEqual(parseBadgePayload(0, null), { count: 0, image: null });
  for (const value of ['/tmp/icon.png', 'data:image/svg+xml;base64,AAAA', 'data:image/png;base64,AAAA', image + '!', 'data:image/png;base64,' + 'A'.repeat(16384)]) assert.equal(parseBadgePayload(1, value), null);
  for (const count of [-1, 1.5, NaN, Infinity, '1']) assert.equal(parseBadgePayload(count, image), null);
});
