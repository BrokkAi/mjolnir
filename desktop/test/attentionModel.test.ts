import assert from 'node:assert/strict';
import { test } from 'node:test';
import { advanceAttention, decisionAttentionIdentity, decisionOfferControls, failureIsCurrent, muteDisposition } from '../src/app/attentionModel.ts';

test('first snapshot and a new incarnation establish baselines; catch-up reports changed entries', () => {
  const first = advanceAttention(null, 'a', new Map([['one', 'v1']]));
  assert.deepEqual(first.changed, []);
  const caughtUp = advanceAttention(first.baseline, 'a', new Map([['one', 'v2'], ['two', 'v1']]));
  assert.deepEqual(caughtUp.changed, ['one', 'two']);
  const restarted = advanceAttention(caughtUp.baseline, 'b', new Map([['one', 'v3']]));
  assert.deepEqual(restarted.changed, []);
});

test('an alert can only dismiss the same recorded failure', () => {
  const offered = { generation: 2, state: 'error', last_error: 'closed' };
  assert.equal(failureIsCurrent({ ...offered }, offered), true);
  assert.equal(failureIsCurrent({ ...offered, generation: 3 }, offered), false);
  assert.equal(failureIsCurrent({ ...offered, last_error: 'other' }, offered), false);
  assert.equal(failureIsCurrent({ ...offered, state: 'failed' }, offered), false);
});

test('mute acts only on alerts that remain visible', () => {
  assert.equal(muteDisposition(false, false), 'stale');
  assert.equal(muteDisposition(false, true), 'mute');
  assert.equal(muteDisposition(true, false), 'done');
});

test('a decision whose controls change updates its alert once and review check-ins never offer Dismiss', () => {
  const card = { kind: 'decision', options: [{ id: 'a' }] };
  assert.deepEqual(decisionOfferControls(card), { canReply: true, canDismiss: true });
  const first = advanceAttention(null, 'a', new Map([['d1', decisionAttentionIdentity(card)]]));
  assert.deepEqual(first.changed, []);
  const unchanged = advanceAttention(first.baseline, 'a', new Map([['d1', decisionAttentionIdentity(card)]]));
  assert.deepEqual(unchanged.changed, []);
  const recommended = { ...card, options: [{ id: 'a', recommended: true }] };
  assert.deepEqual(decisionOfferControls(recommended), { recommendedOptionId: 'a', canReply: true, canDismiss: true });
  const changed = advanceAttention(unchanged.baseline, 'a', new Map([['d1', decisionAttentionIdentity(recommended)]]));
  assert.deepEqual(changed.changed, ['d1']);
  const again = advanceAttention(changed.baseline, 'a', new Map([['d1', decisionAttentionIdentity(recommended)]]));
  assert.deepEqual(again.changed, []);
  const checkin = { kind: 'review_checkin', options: [{ id: 'b', recommended: true }] };
  assert.deepEqual(decisionOfferControls(checkin), { recommendedOptionId: 'b', canReply: true, canDismiss: false });
});
