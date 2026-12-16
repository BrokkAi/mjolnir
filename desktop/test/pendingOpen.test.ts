import { test } from 'node:test';
import assert from 'node:assert/strict';
import { PendingOpen } from '../electron/pendingOpen.ts';

test('pending navigation is delivered once, even without a connected daemon', () => {
  const pending = new PendingOpen();
  const target = { kind: 'session', sessionId: 'abc' } as const;
  pending.set(target);
  pending.setIfEmpty({ kind: 'priority', tab: null, decisionId: null });
  assert.deepEqual(pending.take(null), target);
  assert.equal(pending.take(null), null);
});

test('a queued notification is bound to its daemon and replaced by newer navigation', () => {
  const pending = new PendingOpen();
  const target = { kind: 'session', sessionId: 'abc' } as const;
  pending.set(target, 'first');
  assert.equal(pending.take('second'), null);
  pending.set(target, 'first');
  const replacement = { kind: 'priority', tab: null, decisionId: null } as const;
  pending.set(replacement);
  assert.deepEqual(pending.take('second'), replacement);
  pending.set(target, 'first');
  pending.clear();
  assert.equal(pending.take('first'), null);
});
