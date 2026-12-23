// End to end: adding a remote whose address redirects, through Electron's own
// network stack, which reports redirects differently from Node's `fetch` that
// the unit tests use. It needs no `mj`: the window starts on a saved remote
// that nothing answers for, so it never looks for a local daemon.

import assert from 'node:assert/strict';
import { once } from 'node:events';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { createServer, type IncomingMessage, type RequestListener } from 'node:http';
import type { AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test, type TestContext } from 'node:test';
import { fileURLToPath } from 'node:url';
import { _electron as electron, type ElectronApplication } from 'playwright';
import { startFakeDaemon } from '../fake-daemon.ts';

const appRoot = join(dirname(fileURLToPath(import.meta.url)), '..', '..');

async function serve(t: TestContext, listener: RequestListener) {
  const server = createServer(listener);
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => { server.closeAllConnections(); server.close(); });
  return { origin: `http://127.0.0.1:${(server.address() as AddressInfo).port}` };
}

async function eventually(check: () => boolean | Promise<boolean>, failure: string): Promise<void> {
  const deadline = Date.now() + 10_000;
  while (!(await check())) {
    assert.ok(Date.now() < deadline, failure);
    await new Promise(resolve => setTimeout(resolve, 50));
  }
}

test('a remote whose address redirects is connected at the address that answered', async t => {
  // Each resource is released however the test ends, a failed launch included.
  const daemon = await startFakeDaemon('246810');
  t.after(() => daemon.close());
  const redirect = await serve(t, (request, response) => { response.writeHead(302, { location: daemon.origin + request.url }).end(); });
  let pending: IncomingMessage | null = null;
  const silent = await serve(t, request => { pending = request; });
  const root = await mkdtemp(join(tmpdir(), 'mj-redirect-e2e-'));
  let app: ElectronApplication | undefined;
  t.after(async () => { await app?.close(); await rm(root, { recursive: true, force: true }); });
  await writeFile(join(root, 'connections.json'), JSON.stringify({
    activeId: 'remote-1',
    remotes: [{ id: 'remote-1', name: 'Gone', origin: 'http://127.0.0.1:9', cookie: null, encrypted: false }],
  }));
  const env: Record<string, string> = {};
  for (const [key, value] of Object.entries(process.env)) if (value !== undefined) env[key] = value;
  app = await electron.launch({
    args: ['--no-sandbox', '--lang=en', ...(process.env.MJ_DESKTOP_HEADLESS ? ['--ozone-platform=headless'] : []), appRoot, `--user-data-dir=${root}`],
    env,
  });

  const page = await app.firstWindow();
  const address = page.getByRole('textbox', { name: 'Address' });
  const connect = page.locator('form').getByRole('button', { name: 'Connect', exact: true });

  // Cancelling closes the request, not only the form's wait for it.
  await address.fill(silent.origin);
  await connect.click();
  await eventually(() => pending !== null, 'the check never reached the silent server');
  await page.getByRole('button', { name: 'Cancel', exact: true }).click();
  await eventually(() => pending!.socket.destroyed, 'the cancelled request stayed open');

  await address.fill(redirect.origin);
  await connect.click();
  // The window reloads onto the daemon, whose own answers ask for the code.
  const code = page.getByRole('textbox', { name: /code/i });
  await code.waitFor({ timeout: 30_000 });
  await code.fill('246810');
  await code.press('Enter');
  // The proxy follows no redirect, so this arrives only if the daemon's own address was selected.
  await eventually(() => daemon.signIns === 1, 'the sign-in never reached the daemon');
});
