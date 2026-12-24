import assert from 'node:assert/strict';
import { test } from 'node:test';
import type { DecisionCard, PriorityItem } from '../../web/src/api/types.ts';
import { advanceAttention, type AttentionBaseline } from '../src/app/attentionModel.ts';

test('a new decision waits for its card without delaying forms or replaying known items', () => {
  const decision = (id: string) => ({ id: 'decision:' + id, session_id: 's1', kind: 'decision', decision_id: id }) as PriorityItem;
  const existing = decision('old');
  const added = decision('new');
  const form = { id: 'elicitation:s1:q', session_id: 's1', kind: 'elicitation' } as PriorityItem;
  let baseline: AttentionBaseline | null = null;
  function update(items: PriorityItem[], cards: string[], incarnation = 'a') {
    const next = advanceAttention(baseline, incarnation, items,
      new Map(cards.map(id => [id, { decision_id: id } as DecisionCard])));
    baseline = next.baseline;
    return next.changed.map(({ item }) => item.id);
  }
  assert.deepEqual(update([existing], []), []);
  const items = [existing, added, form];
  assert.deepEqual(update(items, []), [form.id]);
  assert.deepEqual(update(items, ['old', 'new']), [added.id]);
  assert.deepEqual(update(items, []), []);
  assert.deepEqual(update(items, ['old', 'new']), []);
  assert.deepEqual(update([{ ...form, session_id: 'parent' }], []), [form.id]);
  assert.deepEqual(update([existing], ['old']), [existing.id]);
  assert.deepEqual(update(items, ['old', 'new'], 'b'), []);
});
