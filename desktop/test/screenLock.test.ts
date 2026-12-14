import assert from 'node:assert/strict';
import { test } from 'node:test';
import { screenLockHandler } from '../src/app/screenLock.ts';

test('only eligible locks send AFK and unlock aborts an in-flight request', async () => {
  let eligible = false;
  const sent: { id: string; signal: AbortSignal }[] = [];
  const handler = screenLockHandler({
    eligible: () => eligible, signedIn: () => true,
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

test('failures wait for unlock and signed-out or cancelled failures are silent', async () => {
  let signedIn = true;
  const errors: string[] = [];
  let resolve!: (result: string | null) => void;
  const handler = screenLockHandler({
    eligible: () => true, signedIn: () => signedIn,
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
