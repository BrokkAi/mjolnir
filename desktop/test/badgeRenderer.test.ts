import assert from 'node:assert/strict';
import { test } from 'node:test';
import { badgeImage } from '../src/app/badge.ts';

test('taskbar badge clears at zero and renders bounded labels on a 64px canvas', () => {
  const labels: string[] = [];
  const context = { beginPath() {}, arc() {}, fill() {}, fillText(label: string) { labels.push(label); } };
  const canvas = { width: 0, height: 0, getContext: () => context, toDataURL: () => 'data:image/png;base64,AA==' };
  const old = globalThis.document;
  Object.defineProperty(globalThis, 'document', { value: { createElement: () => canvas }, configurable: true });
  try {
    assert.equal(badgeImage(0), null);
    assert.equal(badgeImage(1), 'data:image/png;base64,AA==');
    badgeImage(10);
    assert.deepEqual(labels, ['1', '9+']);
    assert.equal(canvas.width, 64);
    assert.equal(canvas.height, 64);
  } finally { Object.defineProperty(globalThis, 'document', { value: old, configurable: true }); }
});
