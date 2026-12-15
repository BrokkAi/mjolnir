import { test } from 'node:test';
import assert from 'node:assert/strict';
import { CrashRecoveryTracker } from '../electron/crashRecovery.ts';
test('three recoverable crashes reload then prompt until the window rolls', () => {
  const tracker = new CrashRecoveryTracker();
  for (const reason of ['crashed', 'oom', 'killed']) assert.deepEqual(tracker.record(reason, 1000), { action: 'reload', delayMs: 500 });
  assert.deepEqual(tracker.record('abnormal-exit', 1001), { action: 'prompt' });
  assert.deepEqual(tracker.record('memory-eviction', 61000), { action: 'reload', delayMs: 500 });
});
test('clean exits do not consume attempts, unknown exits prompt, reset clears budget', () => {
  const tracker = new CrashRecoveryTracker({ maxAttempts: 1, windowMs: 100, reloadDelayMs: 7 });
  assert.deepEqual(tracker.record('clean-exit', 0), { action: 'ignore' });
  assert.deepEqual(tracker.record('launch-failed', 0), { action: 'prompt' });
  assert.deepEqual(tracker.record('crashed', 0), { action: 'reload', delayMs: 7 });
  assert.deepEqual(tracker.record('crashed', 1), { action: 'prompt' });
  tracker.reset();
  assert.deepEqual(tracker.record('crashed', 1), { action: 'reload', delayMs: 7 });
});
