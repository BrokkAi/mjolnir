import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DiffHighlightRequests } from '../src/app/diffHighlightRequests.ts';
import type { DiffFile } from '../src/app/diff';

class FakeWorker extends EventTarget {
  sent: { id: number; file: DiffFile }[] = [];
  messageListeners = 0;
  terminated = false;
  throwOnPost = false;
  override addEventListener(type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | AddEventListenerOptions) {
    if (type === 'message') this.messageListeners++;
    super.addEventListener(type, listener, options);
  }
  override removeEventListener(type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | EventListenerOptions) {
    if (type === 'message') this.messageListeners--;
    super.removeEventListener(type, listener, options);
  }
  postMessage(value: { id: number; file: DiffFile }) {
    if (this.throwOnPost) throw new Error('closed');
    this.sent.push(value);
  }
  terminate() { this.terminated = true; }
  reply(id: number) { this.dispatchEvent(new MessageEvent('message', { data: { id, lines: [] } })); }
}
const file = {} as DiffFile;

test('one listener dispatches only live requests and ignores stale or repeated replies', () => {
  const worker = new FakeWorker();
  const requests = new DiffHighlightRequests(worker as unknown as Worker);
  const calls: number[] = [];
  const cancellations = Array.from({ length: 1000 }, (_, i) => requests.request(file, () => calls.push(i)));
  assert.equal(worker.messageListeners, 1);
  cancellations[500]!();
  worker.reply(worker.sent[500]!.id);
  worker.reply(worker.sent[1]!.id);
  worker.reply(worker.sent[1]!.id);
  assert.deepEqual(calls, [1]);
  cancellations[1]!();
  requests.dispose();
  worker.reply(worker.sent[2]!.id);
  assert.deepEqual(calls, [1]);
  assert.equal(worker.messageListeners, 0);
  assert.equal(worker.terminated, true);
});

test('worker failure clears pending requests and refuses later ones', () => {
  const worker = new FakeWorker();
  const requests = new DiffHighlightRequests(worker as unknown as Worker);
  let calls = 0;
  requests.request(file, () => calls++);
  const original = console.error;
  console.error = () => {};
  try { worker.dispatchEvent(new Event('error')); } finally { console.error = original; }
  requests.request(file, () => calls++);
  worker.reply(worker.sent[0]!.id);
  assert.equal(worker.sent.length, 1);
  assert.equal(calls, 0);
  requests.dispose();
});

test('postMessage failure removes its request', () => {
  const worker = new FakeWorker();
  const requests = new DiffHighlightRequests(worker as unknown as Worker);
  let calls = 0;
  worker.throwOnPost = true;
  const original = console.error;
  console.error = () => {};
  try { requests.request(file, () => calls++); } finally { console.error = original; }
  worker.reply(1);
  assert.equal(calls, 0);
  requests.dispose();
});
