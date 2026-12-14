import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, readFile, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { clampZoomLevel, normalizeWindowState, resolveInitialBounds, windowAppearanceFor, WindowStateStore } from '../electron/windowState.ts';
const displays = [{ x: 0, y: 0, width: 1920, height: 1080 }, { x: -1280, y: 0, width: 1280, height: 1024 }];
test('restore on connected, disconnected and small displays', () => {
  const saved = { x: -1200, y: 50, width: 1000, height: 700 };
  assert.deepEqual(resolveInitialBounds(saved, displays), { ...saved, minWidth: 900, minHeight: 600 });
  assert.deepEqual(resolveInitialBounds({ ...saved, x: 5000 }, displays), { x: 460, y: 190, width: 1000, height: 700, minWidth: 900, minHeight: 600 });
  assert.deepEqual(resolveInitialBounds(undefined, [{ x: 0, y: 0, width: 800, height: 500 }]), { width: 800, height: 500, minWidth: 800, minHeight: 500 });
  assert.deepEqual(resolveInitialBounds({ x: 1950, y: 0, width: 700, height: 400 }, [displays[0]!, { x: 1920, y: 0, width: 800, height: 500 }]), { x: 1950, y: 0, width: 800, height: 500, minWidth: 800, minHeight: 500 });
  assert.deepEqual(resolveInitialBounds(saved, []), { width: 1000, height: 700, minWidth: 900, minHeight: 600 });
  assert.deepEqual(resolveInitialBounds({ x: -880, y: -10, width: 1000, height: 700 }, [displays[0]!]), { x: -880, y: 0, width: 1000, height: 700, minWidth: 900, minHeight: 600 });
});
test('zoom, appearance and strict normalization', () => {
  assert.equal(clampZoomLevel(NaN), 0);
  assert.equal(clampZoomLevel(8), 4);
  assert.equal(clampZoomLevel(-8), -4);
  assert.equal(clampZoomLevel(1.234), 1.23);
  assert.deepEqual(windowAppearanceFor('dark'), { backgroundColor: '#0b0d12', symbolColor: '#e7eaf0' });
  assert.deepEqual(windowAppearanceFor('light'), { backgroundColor: '#f5f6f9', symbolColor: '#141821' });
  assert.deepEqual(normalizeWindowState({ bounds: { x: 0, y: 0, width: -1, height: 3 }, maximized: 'yes', zoomLevel: 10, resolvedTheme: 'blue' }), { zoomLevel: 4 });
});
test('state store debounces, flushes and returns copies', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'window-'));
  try {
    const path = join(dir, 'nested', 'state.json');
    const store = new WindowStateStore(path, 10);
    assert.deepEqual(await store.load(), {});
    store.update({ bounds: { x: 1, y: 2, width: 900, height: 600 } });
    store.update({ maximized: true, zoomLevel: 12 });
    const copy = store.get(); copy.bounds!.x = 999;
    assert.equal(store.get().bounds!.x, 1);
    assert.equal(store.hasPendingWork(), true);
    const flush = store.flush();
    assert.equal(store.hasPendingWork(), true);
    await flush;
    assert.equal(store.hasPendingWork(), false);
    assert.deepEqual(JSON.parse(await readFile(path, 'utf8')), store.get());
    assert.equal((await stat(path)).mode & 0o777, 0o600);
    store.update({ maximized: false });
    const firstWrite = store.flush();
    store.update({ maximized: true });
    const secondWrite = store.flush();
    await Promise.all([firstWrite, secondWrite]);
    assert.equal(JSON.parse(await readFile(path, 'utf8')).maximized, true);
    store.update({ resolvedTheme: 'light' });
    await new Promise(resolve => setTimeout(resolve, 40));
    await store.flush();
    assert.equal(store.hasPendingWork(), false);
    assert.equal(JSON.parse(await readFile(path, 'utf8')).resolvedTheme, 'light');
    store.dispose();
    await writeFile(path, 'oops');
    assert.deepEqual(await store.load(), {});
  } finally { await rm(dir, { recursive: true, force: true }); }
});
