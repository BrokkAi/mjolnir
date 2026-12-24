import assert from 'node:assert/strict';
import { test } from 'node:test';
import type { DecisionCard, PriorityItem } from '../../web/src/api/types.ts';
import { advanceAttention, decisionOfferControls, muteDisposition, waitingNotifications } from '../src/app/attentionModel.ts';

test('first snapshot and a new incarnation establish baselines; catch-up reports changed entries', () => {
  const first = advanceAttention(null, 'a', new Map([['one', 'v1']]));
  assert.deepEqual(first.changed, []);
  const caughtUp = advanceAttention(first.baseline, 'a', new Map([['one', 'v2'], ['two', 'v1']]));
  assert.deepEqual(caughtUp.changed, ['one', 'two']);
  const restarted = advanceAttention(caughtUp.baseline, 'b', new Map([['one', 'v3']]));
  assert.deepEqual(restarted.changed, []);
});

test('mute acts only on alerts that remain visible', () => {
  assert.equal(muteDisposition(false, false), 'stale');
  assert.equal(muteDisposition(false, true), 'mute');
  assert.equal(muteDisposition(true, false), 'done');
});

test('a decision alerts once its card arrives and again only when its controls change', () => {
  const items = [{ id: 'reply:s1:m1', session_id: 's1', kind: 'follow_up' }, { id: 'decision:d1', session_id: 's1', kind: 'decision', decision_id: 'd1' }] as PriorityItem[];
  const card = { decision_id: 'd1', session_id: 's1', kind: 'decision', status: 'open', headline: 'Pick', options: [{ id: 'a' }] } as unknown as DecisionCard;
  const entries = (cards: DecisionCard[]) => new Map(waitingNotifications(items, cards).map(({ item, identity }) => [item.id, identity]));
  const first = advanceAttention(null, 'a', entries([]));
  const arrived = advanceAttention(first.baseline, 'a', entries([card]));
  assert.deepEqual(arrived.changed, ['decision:d1']);
  assert.deepEqual(advanceAttention(arrived.baseline, 'a', entries([{ ...card }])).changed, []);
  const recommended = { ...card, options: [{ id: 'a', recommended: true }] } as DecisionCard;
  const changed = advanceAttention(arrived.baseline, 'a', entries([recommended]));
  assert.deepEqual(changed.changed, ['decision:d1']);
});

test('review check-ins never offer Dismiss', () => {
  assert.deepEqual(decisionOfferControls({ kind: 'review_checkin', options: [{ id: 'b', recommended: true }] }), { recommendedOptionId: 'b', canReply: true, canDismiss: false });
});
