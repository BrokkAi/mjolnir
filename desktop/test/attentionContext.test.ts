import assert from 'node:assert/strict';
import { test } from 'node:test';
import { AttentionContexts } from '../electron/attentionContext.ts';

test('attention context expires on document or selection change, including switching back', () => {
  const contexts = new AttentionContexts();
  const context = { epoch: contexts.capture(), connectionId: 'one' };
  assert.equal(contexts.matches(context, 'one'), true);
  assert.equal(contexts.matches(context, 'two'), false);
  contexts.invalidate();
  assert.equal(contexts.matches(context, 'one'), false);
  assert.equal(contexts.current(context.epoch), false);
  assert.equal(contexts.matches({ connectionId: 'one', epoch: contexts.capture() }, 'one'), true);
});

test('presence needs a document epoch and lock requests need both live guards', async () => {
  const { actionScope } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  const epoch = contexts.capture();
  let locked = true;
  const unlocked = actionScope(contexts, epoch, true, () => locked);
  assert.equal(actionScope(contexts, null, true)(), false);
  assert.equal(actionScope(contexts, null, false)(), true);
  assert.equal(unlocked(), true);
  locked = false;
  assert.equal(unlocked(), false);
  locked = true;
  contexts.invalidate();
  assert.equal(unlocked(), false);
  assert.equal(actionScope(contexts, epoch, true)(), false);
});

test('document admission cannot become valid after activation or a new navigation', async () => {
  const { documentScope } = await import('../electron/attentionContext.ts');
  const contexts = new AttentionContexts();
  let active = false;
  const beforeLoad = documentScope(contexts, active);
  active = true;
  assert.equal(beforeLoad(), false);
  const first = documentScope(contexts, active);
  assert.equal(first(), true);
  active = false;
  contexts.invalidate();
  assert.equal(first(), false);
  active = true;
  assert.equal(first(), false);
  assert.equal(documentScope(contexts, active)(), true);
});
