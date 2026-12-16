import assert from 'node:assert/strict';
import { test } from 'node:test';
import { advanceAttention, decisionAttentionIdentity, decisionOfferControls, matchesOfferedDismissal, muteDisposition, sessionDismissalIsCurrent } from '../src/app/attentionModel.ts';

test('first snapshot and a new incarnation establish baselines; catch-up reports changed entries', () => {
  const first = advanceAttention(null, 'a', new Map([['one', 'v1']]));
  assert.deepEqual(first.changed, []);
  const caughtUp = advanceAttention(first.baseline, 'a', new Map([['one', 'v2'], ['two', 'v1']]));
  assert.deepEqual(caughtUp.changed, ['one', 'two']);
  const restarted = advanceAttention(caughtUp.baseline, 'b', new Map([['one', 'v3']]));
  assert.deepEqual(restarted.changed, []);
});

test('dismissals must match both the full target and card ownership', () => {
  const offered = { card: true, target: { stack: { revision: 2 } } };
  assert.equal(matchesOfferedDismissal(offered, offered), true);
  assert.equal(matchesOfferedDismissal({ ...offered, card: false }, offered), false);
  assert.equal(matchesOfferedDismissal({ card: true, target: { stack: { revision: 3 } } }, offered), false);
  assert.equal(matchesOfferedDismissal(null, offered), false);
});

test('dismiss and mute act only on alerts that remain visible', () => {
  const offered = { card: false, target: { read_through: 8 } };
  assert.equal(sessionDismissalIsCurrent(true, offered, offered), true);
  assert.equal(sessionDismissalIsCurrent(false, offered, offered), false);
  assert.equal(muteDisposition(false, false), 'stale');
  assert.equal(muteDisposition(false, true), 'mute');
  assert.equal(muteDisposition(true, false), 'done');
});

test('a resumed decision updates its alert controls once and review check-ins never offer Dismiss', () => {
  const card = { kind: 'decision', suspended: true, options: [{ id: 'a', recommended: true }] };
  assert.deepEqual(decisionOfferControls(card), { canReply: false, canDismiss: false });
  const first = advanceAttention(null, 'a', new Map([['d1', decisionAttentionIdentity(card)]]));
  assert.deepEqual(first.changed, []);
  const unchanged = advanceAttention(first.baseline, 'a', new Map([['d1', decisionAttentionIdentity(card)]]));
  assert.deepEqual(unchanged.changed, []);
  const resumed = { ...card, suspended: false };
  assert.deepEqual(decisionOfferControls(resumed), { recommendedOptionId: 'a', canReply: true, canDismiss: true });
  const changed = advanceAttention(unchanged.baseline, 'a', new Map([['d1', decisionAttentionIdentity(resumed)]]));
  assert.deepEqual(changed.changed, ['d1']);
  const again = advanceAttention(changed.baseline, 'a', new Map([['d1', decisionAttentionIdentity(resumed)]]));
  assert.deepEqual(again.changed, []);
  const checkin = { kind: 'review_checkin', suspended: false, options: [{ id: 'b', recommended: true }] };
  assert.deepEqual(decisionOfferControls(checkin), { recommendedOptionId: 'b', canReply: true, canDismiss: false });
});
