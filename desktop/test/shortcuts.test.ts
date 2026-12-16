import { test } from 'node:test';
import assert from 'node:assert/strict';
import { GlobalShortcutManager, SHORTCUT_ACCELERATORS, type ShortcutStatus } from '../electron/shortcuts.ts';

test('registers individually, reports failures and only releases owned shortcuts', () => {
  const removed: string[] = []; const callbacks = new Map<string, () => void>();
  const shortcut = { register: (chord: string, cb: () => void) => { if (chord === SHORTCUT_ACCELERATORS.dictate) return false; callbacks.set(chord, cb); return true; }, isRegistered: (chord: string) => callbacks.has(chord), unregister: (chord: string) => { removed.push(chord); callbacks.delete(chord); } };
  let status: ShortcutStatus | undefined; const commands: string[] = [];
  const manager = new GlobalShortcutManager({ shortcut, onCommand: command => commands.push(command), onStatus: value => { status = value; } });
  manager.setEnabled(true);
  assert.deepEqual(status, { priority: 'registered', dictate: 'unavailable' });
  callbacks.get(SHORTCUT_ACCELERATORS.priority)?.(); assert.deepEqual(commands, ['priority']);
  manager.dispose(); assert.deepEqual(removed, [SHORTCUT_ACCELERATORS.priority]);
});
