import assert from 'node:assert/strict';
import { test } from 'node:test';
import { advanceAttention, decisionAttentionIdentity, decisionOfferControls, failureIsCurrent, muteDisposition } from '../src/app/attentionModel.ts';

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
  const first = advanceAttention(null, new Map([['d1', { value: decisionAttentionIdentity(card) }]]));
  assert.deepEqual(first.changed, []);
  const unchanged = advanceAttention(first.baseline, new Map([['d1', { value: decisionAttentionIdentity(card) }]]));
  assert.deepEqual(unchanged.changed, []);
  const recommended = { ...card, options: [{ id: 'a', recommended: true }] };
  assert.deepEqual(decisionOfferControls(recommended), { recommendedOptionId: 'a', canReply: true, canDismiss: true });
  const changed = advanceAttention(unchanged.baseline, new Map([['d1', { value: decisionAttentionIdentity(recommended) }]]));
  assert.deepEqual(changed.changed, ['d1']);
  const again = advanceAttention(changed.baseline, new Map([['d1', { value: decisionAttentionIdentity(recommended) }]]));
  assert.deepEqual(again.changed, []);
  const checkin = { kind: 'review_checkin', options: [{ id: 'b', recommended: true }] };
  assert.deepEqual(decisionOfferControls(checkin), { recommendedOptionId: 'b', canReply: true, canDismiss: false });
});
