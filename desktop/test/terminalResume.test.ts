import { test } from 'node:test';
import assert from 'node:assert/strict';
import { terminalResumeAction } from '../src/terminal/resume.ts';

test('wake retires a stalled initial attach and bypasses a pending retry', () => {
  assert.equal(terminalResumeAction(false, true), 'abort');
  assert.equal(terminalResumeAction(true, true), 'reattach');
  assert.equal(terminalResumeAction(false, false), 'attach');
});
