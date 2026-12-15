import { strict as assert } from 'node:assert';
import { test } from 'node:test';
import { RecentSessions } from '../src/app/sessionNavigationState.ts';

test('held Ctrl cycles a stable recent order and release promotes selection', () => {
  const recent = new RecentSessions();
  for (const id of ['a', 'b', 'c']) recent.visit(id);
  assert.equal(recent.next('c', false, () => true), 'b');
  recent.visit('b'); // focus changes during a cycle must not reorder it
  assert.equal(recent.next('b', false, () => true), 'a');
  assert.equal(recent.next('a', true, () => true), 'b');
  recent.finish('b');
  assert.equal(recent.next('b', false, () => true), 'c');
});

test('reverse wraps and confirmed missing sessions leave the cycle', () => {
  const recent = new RecentSessions();
  for (const id of ['a', 'b', 'c']) recent.visit(id);
  const missing = new Set<string>();
  const available = (id: string) => !missing.has(id);
  assert.equal(recent.next('c', true, available), 'a');
  missing.add('b');
  assert.equal(recent.next('a', false, available), 'c');
  recent.finish('c');
  assert.equal(recent.next('c', false, available), 'a');
  missing.add('a');
  assert.equal(recent.next('a', false, available), 'c');
  recent.finish('a');
});

test('an empty or single-session history does not switch', () => {
  const recent = new RecentSessions();
  assert.equal(recent.next(null, false, () => true), null);
  assert.equal(recent.next('a', false, () => true), null);
  assert.equal(recent.next(null, false, () => true), 'a');
  recent.finish('a');
  recent.clear();
  assert.equal(recent.next(null, false, () => true), null);
});
