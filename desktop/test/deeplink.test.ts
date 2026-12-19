import assert from 'node:assert/strict';
import { test } from 'node:test';
import { parseDeepLink, type DeepLinkTarget } from '../electron/deeplink.ts';

const validLinks: [string, DeepLinkTarget][] = [
  ['mjolnir://session/session-123_ABC', { kind: 'session', sessionId: 'session-123_ABC' }],
  ['mjolnir://priority', { kind: 'priority', tab: null, decisionId: null }],
  ['mjolnir://notifications', { kind: 'priority', tab: null, decisionId: null }],
  ['mjolnir://priority/activity', { kind: 'priority', tab: 'activity', decisionId: null }],
  ['mjolnir://priority/decisions', { kind: 'priority', tab: 'notifications', decisionId: null }],
  ['mjolnir://decisions', { kind: 'priority', tab: 'notifications', decisionId: null }],
  ['mjolnir://priority/decisions/decision-123_ABC', { kind: 'priority', tab: 'notifications', decisionId: 'decision-123_ABC' }],
  ['mjolnir://decision/decision-123_ABC', { kind: 'priority', tab: 'notifications', decisionId: 'decision-123_ABC' }],
  ['mjolnir://session/session-1/', { kind: 'session', sessionId: 'session-1' }],
  ['mjolnir://priority/decisions/', { kind: 'priority', tab: 'notifications', decisionId: null }],
  ['mjolnir://priority/decisions/decision-1/?from=notification#details', { kind: 'priority', tab: 'notifications', decisionId: 'decision-1' }],
  ['mjolnir://priority/activity?from=menu#top', { kind: 'priority', tab: 'activity', decisionId: null }],
];

test('parses every supported deep link target', () => {
  for (const [link, expected] of validLinks) assert.deepEqual(parseDeepLink(link), expected, link);
});

const invalidLinks: (string | undefined)[] = [
  undefined,
  '',
  'not a URL',
  'https://session/session-1',
  'mjolnir://unknown/session-1',
  'mjolnir://session',
  'mjolnir://session/',
  'mjolnir://session/bad.id',
  'mjolnir://session/session-1/extra',
  'mjolnir://priority/unknown',
  'mjolnir://priority/activity/extra',
  'mjolnir://priority/decisions/bad.id',
  'mjolnir://priority/decisions/decision-1/extra',
  'mjolnir://decisions/extra',
  'mjolnir://decision',
  'mjolnir://decision/',
  'mjolnir://notifications/extra',
];

test('rejects unsupported deep links and invalid identifiers', () => {
  for (const link of invalidLinks) assert.equal(parseDeepLink(link), null, link);
});
