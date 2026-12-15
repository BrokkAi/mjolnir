import { test } from 'node:test';
import assert from 'node:assert/strict';
import { buildContextMenuTemplate, isSafeHttpUrl, type ContextMenuInput, type ContextMenuHandlers } from '../electron/contextMenu.ts';
const base: ContextMenuInput = { isEditable: false, misspelledWord: '', dictionarySuggestions: [], linkURL: '', mediaType: '', srcURL: '', x: 3, y: 4, selectionText: '', editFlags: { canUndo: false, canRedo: false, canCut: false, canCopy: true, canPaste: false, canSelectAll: true } };
const handlers: ContextMenuHandlers = { replaceMisspelling() {}, addToDictionary() {}, openLink() {}, copyText() {}, copyImageAt() {} };
test('only http and https links are safe', () => {
  for (const url of ['https://example.com/a', 'http://example.com']) assert.equal(isSafeHttpUrl(url), true);
  for (const url of ['', '/relative', 'javascript:alert(1)', 'file:///tmp/x']) assert.equal(isSafeHttpUrl(url), false);
});
test('empty, selection and editing flags', () => {
  assert.deepEqual(buildContextMenuTemplate(base, handlers), []);
  assert.equal(buildContextMenuTemplate({ ...base, selectionText: ' hi ' }, handlers)[0]?.role, 'copy');
  const menu = buildContextMenuTemplate({ ...base, isEditable: true }, handlers);
  assert.deepEqual(menu.map(item => item.role ?? item.type), ['undo', 'redo', 'separator', 'cut', 'copy', 'paste', 'selectAll']);
  assert.equal(menu[0]?.enabled, false);
  assert.equal(menu[4]?.enabled, true);
});
test('spelling, links and images form separated groups', () => {
  const menu = buildContextMenuTemplate({ ...base, isEditable: true, misspelledWord: 'wrod', dictionarySuggestions: ['one', 'two', 'three', 'four', 'five', 'six'], linkURL: 'https://example.com', mediaType: 'image', srcURL: 'data:image/png;base64,AA==' }, handlers);
  assert.deepEqual(menu.slice(0, 6).map(item => item.label), ['one', 'two', 'three', 'four', 'five', 'Add to dictionary']);
  assert.ok(menu.some(item => item.label === 'Open link'));
  assert.ok(menu.some(item => item.label === 'Copy image'));
  assert.notEqual(menu[0]?.type, 'separator');
  assert.notEqual(menu.at(-1)?.type, 'separator');
  assert.ok(menu.every((item, i) => item.type !== 'separator' || menu[i + 1]?.type !== 'separator'));
  const noSuggestions = buildContextMenuTemplate({ ...base, isEditable: true, misspelledWord: 'x' }, handlers);
  assert.equal(noSuggestions[0]?.enabled, false);
  assert.equal(noSuggestions[0]?.label, 'No spelling suggestions');
});
