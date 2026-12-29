import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import type { AddressInfo } from 'node:net';
import { join } from 'node:path';
import { test, type TestContext } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import type { ElectronApplication } from 'playwright';
import { appRoot, cleanupFor, launchApp, tempDir, waitFor } from './harness.ts';

const fixtures = createRequire(import.meta.url)(join(appRoot, '..', 'tests', 'e2e', 'web', 'fixtures.js'));

interface Observations {
  prompts: (Omit<Electron.MessageBoxOptions, 'signal'> & { hasSignal: boolean })[];
  /** The renderer's own hang reports (webContents). */
  unresponsive: number[];
  /** BrowserWindow's unresponsive event, which a cancelled close also raises. */
  windowUnresponsive: number[];
  gone: number[];
  loaded: number[];
}

declare global {
  var hangEvents: Observations;
  var answerHangPrompt: (response: number) => void;
}

/**
 * Opens Settings against a fake daemon, records the window's events, and
 * answers message boxes only when the test says so.
 */
async function openSettings(t: TestContext) {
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
    const events: Observations = { prompts: [], unresponsive: [], windowUnresponsive: [], gone: [], loaded: [] };
    globalThis.hangEvents = events;
    const start = Date.now();
    win.webContents.on('unresponsive', () => events.unresponsive.push(Date.now() - start));
    win.on('unresponsive', () => events.windowUnresponsive.push(Date.now() - start));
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
  // Closing waits on a renderer that still spins, or keeps unsaved changes, after a failed assertion.
  cleanup.defer(() => app.evaluate(({ BrowserWindow }) => { BrowserWindow.getAllWindows()[0]?.destroy(); }));

  let events: Observations | undefined;
  const observe = async () => events = await app.evaluate(() => globalThis.hangEvents);
  const failure = (message: string) => () => message + '; events in ms: ' + JSON.stringify(events);
  return { app, url, pid, observe, failure };
}

/**
 * Raises the renderer's hang report. Under Playwright, which drives the app
 * through the debugger, Electron did not report a spinning renderer as
 * unresponsive within 60 seconds, so the test raises the event Electron would.
 */
function reportHang(app: ElectronApplication): Promise<void> {
  return app.evaluate(({ BrowserWindow }) => { BrowserWindow.getAllWindows()[0].webContents.emit('unresponsive'); });
}

function answer(app: ElectronApplication, response: number): Promise<void> {
  return app.evaluate((_, choice) => globalThis.answerHangPrompt(choice), response);
}

/** Waits for a replacement renderer that shows Settings, reading it through the main process: Playwright's page stays bound to the ended renderer. */
function replacementShowingSettings(app: ElectronApplication, failure: () => string) {
  return waitFor(() => app.evaluate(async ({ BrowserWindow }) => {
    const contents = BrowserWindow.getAllWindows()[0].webContents;
    // A renderer that still spins never answers; give up on this attempt so waitFor can check its deadline.
    let timer: ReturnType<typeof setTimeout> | undefined;
    const shown = await Promise.race([
      contents.executeJavaScript(`({ settings: !!document.querySelector('#desktop-language'), marker: document.documentElement.dataset.hangMarker ?? null })`),
      new Promise<null>(resolve => { timer = setTimeout(() => resolve(null), 1000); }),
    ]).finally(() => clearTimeout(timer));
    return shown?.settings ? { pid: contents.getOSProcessId(), url: contents.getURL(), marker: shown.marker as string | null } : null;
  }).catch(() => null), failure, 15_000);
}

test('Wait keeps a hung renderer until menu Reload offers to replace it on the same route', async t => {
  const { app, url, pid, observe, failure } = await openSettings(t);
  await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0].webContents.executeJavaScript('setTimeout(() => { for (;;) {} }, 0); 0'));
  await delay(250);
  await reportHang(app);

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
    assert.equal((await observe()).gone.length, 0);
    await answer(app, response);
  }

  const replacement = await replacementShowingSettings(app, failure('the replacement did not show Settings within 15s'));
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

test('a close or quit that unsaved changes cancel is no hang, and a later hang is still recovered', async t => {
  const { app, url, pid, observe, failure } = await openSettings(t);
  // What Settings does while it has unsaved changes.
  await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0].webContents.executeJavaScript(
    `window.addEventListener('beforeunload', event => { event.preventDefault(); event.returnValue = ''; }); 0`));

  await app.evaluate(({ BrowserWindow }) => { BrowserWindow.getAllWindows()[0].close(); });
  // Electron raises BrowserWindow's unresponsive event five seconds after the close.
  await waitFor(async () => (await observe()).windowUnresponsive.length, failure('the cancelled close raised no BrowserWindow unresponsive event'), 10_000);
  await delay(500);
  let seen = await observe();
  assert.deepEqual([seen.unresponsive.length, seen.prompts.length], [0, 0], failure('a cancelled close was taken for a hang')());

  await app.evaluate(({ app }) => { app.quit(); });
  await delay(2000);
  assert.equal(await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows().length), 1, 'the quit was not cancelled');
  seen = await observe();
  assert.equal(seen.prompts.length, 0, failure('a cancelled quit was taken for a hang')());

  // After the cancelled quit, a hang is asked about and Reload replaces the renderer.
  await reportHang(app);
  await waitFor(async () => (await observe()).prompts[0], failure('a hang after a cancelled quit was not asked about'));
  await answer(app, 1);
  const replacement = await replacementShowingSettings(app, failure('the replacement after a cancelled quit did not show Settings within 15s'));
  assert.ok(replacement.pid > 0 && replacement.pid !== pid);
  assert.equal(replacement.url, url);
  assert.equal(replacement.marker, null);
});
