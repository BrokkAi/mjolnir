import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdir, mkdtemp, readFile, readdir, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { DEFAULT_DESKTOP_PREFS, DesktopPrefsStore, normalizeDesktopPrefs, patchDesktopPrefs } from '../electron/prefs.ts';

test('preferences accept only known booleans and languages', () => {
  assert.deepEqual(normalizeDesktopPrefs({ showTray: false, afkOnLock: 'yes', extra: true }), { ...DEFAULT_DESKTOP_PREFS, showTray: false });
  assert.deepEqual(normalizeDesktopPrefs({ language: 'fr', showTray: false }), { ...DEFAULT_DESKTOP_PREFS, language: 'fr', showTray: false });
  assert.equal(normalizeDesktopPrefs({ language: 'de' }).language, 'daemon');
  assert.equal(normalizeDesktopPrefs({ language: 'daemon' }).language, 'daemon');
  assert.equal(normalizeDesktopPrefs({ language: 'auto' }).language, 'auto');
  assert.deepEqual(normalizeDesktopPrefs(null), DEFAULT_DESKTOP_PREFS);
  assert.deepEqual(patchDesktopPrefs({ ...DEFAULT_DESKTOP_PREFS, afkOnLock: true }, { showTray: 0 }), { ...DEFAULT_DESKTOP_PREFS, afkOnLock: true });
  assert.equal(patchDesktopPrefs({ ...DEFAULT_DESKTOP_PREFS, language: 'fr' }, { language: 'pt-BR' }).language, 'pt-BR');
  assert.equal(patchDesktopPrefs({ ...DEFAULT_DESKTOP_PREFS, language: 'fr' }, { language: 'tlh' }).language, 'fr');
});
test('store loads defaults for missing and malformed JSON', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'prefs-'));
  try {
    const path = join(dir, 'prefs.json');
    const store = new DesktopPrefsStore(path);
    assert.deepEqual(await store.load(), DEFAULT_DESKTOP_PREFS);
    await writeFile(path, '{');
    assert.deepEqual(await store.load(), DEFAULT_DESKTOP_PREFS);
    await writeFile(path, JSON.stringify({ showTray: false, globalShortcuts: 'bad' }));
    assert.deepEqual(await store.load(), { ...DEFAULT_DESKTOP_PREFS, showTray: false });
  } finally { await rm(dir, { recursive: true, force: true }); }
});
test('concurrent updates retain both values and persist privately', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'prefs-'));
  try {
    const path = join(dir, 'nested', 'prefs.json');
    const store = new DesktopPrefsStore(path);
    const first = store.update({ showTray: false });
    const second = store.update({ afkOnLock: true });
    assert.deepEqual(store.get(), DEFAULT_DESKTOP_PREFS);
    assert.equal((await first).afkOnLock, false);
    assert.deepEqual(await second, { ...DEFAULT_DESKTOP_PREFS, showTray: false, afkOnLock: true });
    assert.deepEqual(JSON.parse(await readFile(path, 'utf8')), store.get());
    assert.equal((await stat(path)).mode & 0o777, 0o600);
    const copy = store.get(); copy.showTray = true;
    assert.equal(store.get().showTray, false);
  } finally { await rm(dir, { recursive: true, force: true }); }
});

test('failed save leaves committed state unchanged and later updates recover', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'prefs-'));
  try {
    const path = join(dir, 'prefs.json');
    await mkdir(path);
    const store = new DesktopPrefsStore(path);
    await assert.rejects(store.update({ showTray: false }));
    assert.deepEqual(store.get(), DEFAULT_DESKTOP_PREFS);
    assert.deepEqual(await readdir(dir), ['prefs.json']);
    await rm(path, { recursive: true });
    await store.update({ afkOnLock: true });
    assert.deepEqual(JSON.parse(await readFile(path, 'utf8')), { ...DEFAULT_DESKTOP_PREFS, afkOnLock: true });
  } finally { await rm(dir, { recursive: true, force: true }); }
});
