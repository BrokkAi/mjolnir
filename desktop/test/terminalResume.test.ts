import { test } from 'node:test';
import assert from 'node:assert/strict';
import { terminalResumeAction } from '../src/terminal/resume.ts';

test('wake does not replay an initial terminal creation before the server id is known', () => {
  assert.equal(terminalResumeAction(false, false, true), 'defer');
  assert.equal(terminalResumeAction(false, true, false), 'defer');
});

test('wake reconnects an owned shell immediately or aborts its in-flight attach', () => {
  assert.equal(terminalResumeAction(true, true, false), 'reattach');
  assert.equal(terminalResumeAction(true, false, true), 'abort');
  assert.equal(terminalResumeAction(true, false, false), 'attach');
});
