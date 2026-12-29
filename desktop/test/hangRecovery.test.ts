import { test } from 'node:test';
import assert from 'node:assert/strict';
import { HangRecovery, type HangRecoveryPorts } from '../electron/hangRecovery.ts';

/** Records what the controller does and lets the test answer its questions and fire its timers. */
class FakeWindow implements HangRecoveryPorts {
  questions: { signal: AbortSignal; answer: (reload: boolean) => void; fail: (error: unknown) => void }[] = [];
  timers = new Map<number, () => void>();
  private nextTimer = 1;
  terminated = 0;
  reloaded = 0;
  errors: unknown[] = [];

  ask(signal: AbortSignal): Promise<boolean> {
    return new Promise((resolve, reject) => {
      this.questions.push({ signal, answer: resolve, fail: reject });
      // A message box closed by its signal answers its cancel button, Wait.
      signal.addEventListener('abort', () => resolve(false));
    });
  }
  terminate(): void { this.terminated++; }
  reload(): void { this.reloaded++; }
  setTimer(run: () => void): unknown { const id = this.nextTimer++; this.timers.set(id, run); return id; }
  clearTimer(timer: unknown): void { this.timers.delete(timer as number); }
  reportError(error: unknown): void { this.errors.push(error); }

  get open(): number { return this.questions.filter(question => !question.signal.aborted).length; }
  /** Answers the newest question and lets its continuation run. */
  async answer(reload: boolean): Promise<void> {
    this.questions.at(-1)!.answer(reload);
    await settle();
  }
  fireTimers(): void {
    const pending = [...this.timers.values()];
    this.timers.clear();
    for (const run of pending) run();
  }
}

const settle = () => new Promise(resolve => setImmediate(resolve));

function setup(askable = true) {
  const fake = new FakeWindow();
  return { fake, hang: new HangRecovery(fake, { askable }) };
}

test('a continuing hang asks again after Wait, and Reload ends the renderer as a requested exit', async () => {
  const { fake, hang } = setup();
  hang.unresponsive();
  hang.unresponsive();
  assert.equal(fake.questions.length, 1);
  await fake.answer(false);
  assert.equal(hang.state, 'waiting');
  assert.equal(fake.open, 0);
  assert.equal(fake.timers.size, 1);
  hang.unresponsive();
  assert.equal(fake.questions.length, 1, 'a repeated unresponsive event during Wait does not ask early');
  fake.fireTimers();
  assert.equal(fake.questions.length, 2);
  await fake.answer(true);
  assert.equal(hang.state, 'replacing');
  assert.equal(fake.terminated, 1);
  hang.reloadRequested();
  hang.unresponsive();
  assert.deepEqual([fake.questions.length, fake.terminated, fake.reloaded], [2, 1, 0]);
  assert.equal(hang.exited(), 'requested');
  assert.equal(hang.state, 'responsive');
  assert.equal(hang.exited(), 'unexpected', 'only the exit Reload asked for is requested');
});

test('recovering while asked or while waiting closes the question, clears the timer and ignores the late answer', async () => {
  const { fake, hang } = setup();
  hang.unresponsive();
  hang.responsive();
  assert.equal(fake.questions[0].signal.aborted, true);
  fake.questions[0].answer(true);
  await settle();
  assert.deepEqual([hang.state, fake.terminated, fake.timers.size], ['responsive', 0, 0]);

  hang.unresponsive();
  await fake.answer(false);
  assert.equal(fake.timers.size, 1);
  const [stale] = fake.timers.values();
  hang.responsive();
  assert.equal(fake.timers.size, 0);
  stale();
  assert.deepEqual([hang.state, fake.questions.length], ['responsive', 2]);
});

test('a crash while asked closes the question and is an unexpected exit', async () => {
  const { fake, hang } = setup();
  hang.unresponsive();
  assert.equal(hang.exited(), 'unexpected');
  assert.equal(fake.questions[0].signal.aborted, true);
  fake.questions[0].answer(true);
  await settle();
  assert.equal(fake.terminated, 0);
});

test('a hidden or quitting window is not asked until it may be again, and hiding closes the question and the timer', async () => {
  const { fake, hang } = setup(false);
  hang.unresponsive();
  assert.deepEqual([hang.state, fake.questions.length], ['hung', 0]);
  hang.setAskable(true);
  assert.equal(fake.open, 1);
  hang.setAskable(false);
  assert.deepEqual([hang.state, fake.open], ['hung', 0]);
  hang.reloadRequested();
  assert.deepEqual([fake.questions.length, fake.reloaded], [1, 0]);
  hang.setAskable(true);
  await fake.answer(false);
  hang.setAskable(false);
  assert.deepEqual([hang.state, fake.timers.size], ['hung', 0]);
  hang.responsive();
  hang.setAskable(true);
  assert.deepEqual([hang.state, fake.questions.length], ['responsive', 2]);
});

test('stopping for quit or close closes the question and ignores everything after', async () => {
  const { fake, hang } = setup();
  hang.unresponsive();
  hang.stop();
  assert.equal(fake.questions[0].signal.aborted, true);
  fake.questions[0].answer(true);
  await settle();
  hang.unresponsive();
  hang.setAskable(true);
  hang.reloadRequested();
  assert.equal(hang.exited(), null);
  assert.deepEqual([hang.state, fake.questions.length, fake.terminated, fake.reloaded, fake.timers.size], ['stopped', 1, 0, 0, 0]);

  const waited = setup();
  waited.hang.unresponsive();
  await waited.fake.answer(false);
  waited.hang.stop();
  assert.equal(waited.fake.timers.size, 0);
});

test('menu Reload reloads an answering window, but asks first when it hangs, so nothing is discarded unwarned', async () => {
  const { fake, hang } = setup();
  hang.reloadRequested();
  assert.deepEqual([fake.reloaded, fake.questions.length], [1, 0]);
  hang.unresponsive();
  await fake.answer(false);
  hang.reloadRequested();
  assert.deepEqual([fake.timers.size, fake.open, fake.terminated], [0, 1, 0]);
  hang.reloadRequested();
  assert.equal(fake.questions.length, 2, 'Reload while asked does not open a second question');
  await fake.answer(true);
  assert.deepEqual([fake.terminated, fake.reloaded], [1, 1]);
});

test('a question that fails is reported and asked again after the Wait delay', async () => {
  const { fake, hang } = setup();
  hang.unresponsive();
  fake.questions[0].fail(new Error('no dialog'));
  await settle();
  assert.equal(fake.errors.length, 1);
  assert.equal(hang.state, 'waiting');
  fake.fireTimers();
  assert.equal(fake.open, 1);
});
