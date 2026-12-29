import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import type { AddressInfo } from 'node:net';
import { join } from 'node:path';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { appRoot, cleanupFor, launchApp, tempDir, waitFor } from './harness.ts';

const fixtures = createRequire(import.meta.url)(join(appRoot, '..', 'tests', 'e2e', 'web', 'fixtures.js'));

interface Observations {
  prompts: (Omit<Electron.MessageBoxOptions, 'signal'> & { hasSignal: boolean })[];
  unresponsive: number[];
  responsive: number[];
  gone: number[];
  loaded: number[];
}

declare global {
  var hangEvents: Observations;
  var answerHangPrompt: (response: number) => void;
}

test('Wait keeps a hung renderer until menu Reload offers to replace it on the same route', async t => {
  const cleanup = cleanupFor(t);
  const initial = fixtures.snapshot({ sessions: [], meta: { language: 'en' } });
  const server = createServer((request, response) => {
    const path = new URL(request.url!, 'http://daemon').pathname;
    if (path === '/api/v1/viewer/events') return;
    response.setHeader('content-type', 'application/json');
    response.end(JSON.stringify(path === '/auth/session' ? { signed_in: true } : path === '/api/v1/snapshot' ? initial : {}));
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  cleanup.defer(() => {
    server.close();
    server.closeAllConnections();
  });
  const origin = 'http://127.0.0.1:' + (server.address() as AddressInfo).port;
  const { app, page } = await launchApp(cleanup, {
    userData: await tempDir(cleanup, 'mj-hang-'),
    remote: { name: 'Fake', origin, cookie: 'mj_session=fake-session' },
  });
  await page.getByTitle(/^Settings/).click();
  await page.locator('#desktop-language').waitFor();
  const url = page.url();
  assert.equal(new URL(url).hash, '#settings');
  await page.evaluate(() => { document.documentElement.dataset.hangMarker = '1'; });

  const pid = await app.evaluate(({ BrowserWindow, dialog }) => {
    const win = BrowserWindow.getAllWindows()[0];
    const events: Observations = { prompts: [], unresponsive: [], responsive: [], gone: [], loaded: [] };
    globalThis.hangEvents = events;
    const start = Date.now();
    win.on('unresponsive', () => events.unresponsive.push(Date.now() - start));
    win.on('responsive', () => events.responsive.push(Date.now() - start));
    win.webContents.on('render-process-gone', () => events.gone.push(Date.now() - start));
    win.webContents.on('did-finish-load', () => events.loaded.push(Date.now() - start));
    dialog.showMessageBox = (...args: [Electron.MessageBoxOptions] | [Electron.BaseWindow, Electron.MessageBoxOptions]) => {
      const { signal, ...options } = args.length === 1 ? args[0] : args[1];
      events.prompts.push({ ...options, hasSignal: signal instanceof AbortSignal });
      return new Promise(resolve => {
        globalThis.answerHangPrompt = response => resolve({ response, checkboxChecked: false });
      });
    };
    return win.webContents.getOSProcessId();
  });
  // Closing waits on a renderer that still spins after a failed assertion.
  cleanup.defer(() => app.evaluate(({ BrowserWindow }) => { BrowserWindow.getAllWindows()[0]?.destroy(); }));
  await page.evaluate(() => { setTimeout(() => { for (;;) {} }, 0); });
  // The renderer really spins, but under Playwright, which drives the app
  // through the debugger, Electron did not report it as unresponsive within
  // 60 seconds. The test raises the event Electron would raise.
  await delay(250);
  await app.evaluate(({ BrowserWindow }) => { BrowserWindow.getAllWindows()[0].emit('unresponsive'); });

  let events: Observations;
  const observe = async () => events = await app.evaluate(() => globalThis.hangEvents);
  const failure = (message: string) => () => message + '; events in ms: ' + JSON.stringify(events);
  await waitFor(async () => (await observe()).unresponsive.length, failure('no unresponsive event'));
  for (const response of [0, 1]) {
    if (response === 1) {
      await app.evaluate(({ Menu }) => {
        const items = [...Menu.getApplicationMenu()!.items];
        for (const item of items) {
          if (item.label === 'Reload') { item.click(); return; }
          if (item.submenu) items.push(...item.submenu.items);
        }
        throw new Error('Reload menu item missing');
      });
    }
    const prompt = await waitFor(async () => (await observe()).prompts[response],
      failure(response ? 'menu Reload did not prompt within 10s' : 'renderer became unresponsive but no recovery prompt appeared within 10s'));
    assert.deepEqual(prompt.buttons, ['Wait', 'Reload']);
    assert.equal(prompt.defaultId, 0);
    assert.equal(prompt.cancelId, 0);
    assert.ok(prompt.hasSignal);
    assert.match(prompt.detail ?? '', /Reloading discards anything that is not saved yet/);
    assert.equal(events!.gone.length, 0);
    await app.evaluate((_, choice) => globalThis.answerHangPrompt(choice), response);
  }

  // Playwright's page stays bound to the ended renderer, so the replacement is read through the main process.
  const replacement = await waitFor(() => app.evaluate(async ({ BrowserWindow }) => {
    const contents = BrowserWindow.getAllWindows()[0].webContents;
    const shown = await contents.executeJavaScript(
      `({ settings: !!document.querySelector('#desktop-language'), marker: document.documentElement.dataset.hangMarker ?? null })`);
    return shown.settings ? { pid: contents.getOSProcessId(), url: contents.getURL(), marker: shown.marker as string | null } : null;
  }).catch(() => null), failure('the replacement did not show Settings within 15s'), 15_000);
  assert.ok(replacement.pid > 0 && replacement.pid !== pid);
  assert.equal(replacement.url, url);
  assert.equal(replacement.marker, null);
  await delay(2000);
  const final = await observe();
  assert.equal(final.gone.length, 1);
  assert.equal(final.loaded.length, 1);
  assert.ok(final.loaded[0] >= final.gone[0]);
  assert.ok(final.prompts.every(prompt => prompt.title !== 'Mjolnir stopped unexpectedly'));
  assert.equal(final.prompts.length, 2);
});
