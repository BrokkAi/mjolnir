import assert from 'node:assert/strict';
import { test } from 'node:test';
import { screenLockHandler } from '../src/app/screenLock.ts';

test('only eligible locks send AFK and unlock aborts an in-flight request', async () => {
  let eligible = false;
  const sent: { id: string; signal: AbortSignal }[] = [];
  const handler = screenLockHandler({
    eligible: () => eligible, signedIn: () => true, currentSignIn: () => () => true,
    request: (id, signal) => { sent.push({ id, signal }); return new Promise(() => {}); },
    report: () => assert.fail('cancelled requests must not report'),
  });
  handler.onLock('startup');
  assert.equal(sent.length, 0);
  eligible = true;
  handler.onLock('lock-1');
  assert.equal(sent[0].id, 'lock-1');
  handler.onLock(null);
  assert.equal(sent[0].signal.aborted, true);
  handler.onLock('lock-2');
  handler.dispose();
  assert.equal(sent[1].signal.aborted, true);
});

test('failures wait for unlock and signed-out failures are silent', async () => {
  let signedIn = true;
  const errors: string[] = [];
  let resolve!: (result: string | null) => void;
  const handler = screenLockHandler({
    eligible: () => true, signedIn: () => signedIn, currentSignIn: () => () => true,
    request: () => new Promise(done => { resolve = done; }),
    report: error => errors.push(error),
  });
  handler.onLock('one');
  resolve('network failed');
  await Promise.resolve();
  assert.deepEqual(errors, []);
  handler.onLock(null);
  assert.deepEqual(errors, ['network failed']);
  handler.onLock('two');
  resolve('signed out');
  await Promise.resolve();
  signedIn = false;
  handler.onLock(null);
  handler.onLock('three');
  handler.onLock(null);
  resolve('cancelled');
  await Promise.resolve();
  assert.deepEqual(errors, ['network failed']);
  handler.dispose();
});


test('late failures report immediately after unlock and defer again after relock', async () => {
  const answers: ((value: string | null) => void)[] = [];
  const errors: string[] = [];
  const handler = screenLockHandler({
    eligible: () => true, signedIn: () => true, currentSignIn: () => () => true,
    request: () => new Promise(resolve => answers.push(resolve)), report: error => errors.push(error),
  });
  handler.onLock('a');
  handler.onLock(null);
  answers[0]('late failure');
  await Promise.resolve();
  assert.deepEqual(errors, ['late failure']);
  handler.onLock('b');
  handler.onLock(null);
  handler.onLock('c');
  answers[1]('late while relocked');
  await Promise.resolve();
  assert.deepEqual(errors, ['late failure']);
  handler.onLock(null);
  assert.deepEqual(errors, ['late failure', 'late while relocked']);
  answers[2](null);
  await Promise.resolve();
  handler.dispose();
});

test('drops cancelled probes, stale sign-ins and disposed results', async () => {
  let generation = 1;
  const answers: { resolve: (value: string | null) => void; reject: (reason: unknown) => void; signal: AbortSignal }[] = [];
  const errors: string[] = [];
  const handler = screenLockHandler({
    eligible: () => true, signedIn: () => true,
    currentSignIn: () => { const original = generation; return () => generation === original; },
    request: (_id, signal) => new Promise((resolve, reject) => answers.push({ resolve, reject, signal })),
    report: error => errors.push(error),
  });
  handler.onLock('a');
  handler.onLock(null);
  answers[0].reject(answers[0].signal.reason);
  await Promise.resolve();
  handler.onLock('b');
  answers[1].resolve('old account');
  await Promise.resolve();
  generation++;
  handler.onLock(null);
  handler.onLock('c');
  handler.onLock(null);
  handler.dispose();
  answers[2].resolve('closed window');
  await Promise.resolve();
  assert.deepEqual(errors, []);
});
