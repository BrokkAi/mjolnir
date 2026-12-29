import { test } from 'node:test';
import assert from 'node:assert/strict';
import { CrashRecoveryTracker } from '../electron/crashRecovery.ts';
test('three recoverable crashes reload then prompt until the window rolls', () => {
  const tracker = new CrashRecoveryTracker();
  for (const reason of ['crashed', 'oom', 'killed']) assert.deepEqual(tracker.record(reason, 'unexpected', 1000), { action: 'reload', delayMs: 500 });
  assert.deepEqual(tracker.record('abnormal-exit', 'unexpected', 1001), { action: 'prompt' });
  assert.deepEqual(tracker.record('memory-eviction', 'unexpected', 61000), { action: 'reload', delayMs: 500 });
});
test('clean exits do not consume attempts, unknown exits prompt, reset clears budget', () => {
  const tracker = new CrashRecoveryTracker({ maxAttempts: 1, windowMs: 100, reloadDelayMs: 7 });
  assert.deepEqual(tracker.record('clean-exit', 'unexpected', 0), { action: 'ignore' });
  assert.deepEqual(tracker.record('launch-failed', 'unexpected', 0), { action: 'prompt' });
  assert.deepEqual(tracker.record('crashed', 'unexpected', 0), { action: 'reload', delayMs: 7 });
  assert.deepEqual(tracker.record('crashed', 'unexpected', 1), { action: 'prompt' });
  tracker.reset();
  assert.deepEqual(tracker.record('crashed', 'unexpected', 1), { action: 'reload', delayMs: 7 });
});
test('a replacement the person asked for starts at once and spends none of the budget', () => {
  const tracker = new CrashRecoveryTracker({ maxAttempts: 1, windowMs: 100, reloadDelayMs: 7 });
  for (const reason of ['killed', 'crashed', 'clean-exit']) assert.deepEqual(tracker.record(reason, 'requested', 0), { action: 'reload', delayMs: 0 });
  assert.deepEqual(tracker.record('crashed', 'unexpected', 1), { action: 'reload', delayMs: 7 });
  assert.deepEqual(tracker.record('killed', 'requested', 2), { action: 'reload', delayMs: 0 });
  assert.deepEqual(tracker.record('crashed', 'unexpected', 3), { action: 'prompt' });
});
