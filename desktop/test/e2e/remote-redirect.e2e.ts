// End to end: adding a remote whose address redirects, through Electron's own
// network stack, which reports redirects differently from Node's `fetch` that
// the unit tests use. It needs no `mj`: the window starts on a saved remote
// that nothing answers for, so it never looks for a local daemon.

import { once } from 'node:events';
import { createServer, type IncomingMessage, type RequestListener } from 'node:http';
import type { AddressInfo } from 'node:net';
import { test } from 'node:test';
import { startFakeDaemon } from '../fake-daemon.ts';
import { cleanupFor, launchApp, tempDir, waitFor } from './harness.ts';

async function serve(cleanup: AsyncDisposableStack, listener: RequestListener) {
  const server = createServer(listener);
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  cleanup.defer(() => { server.closeAllConnections(); server.close(); });
  return { origin: `http://127.0.0.1:${(server.address() as AddressInfo).port}` };
}

test('a remote whose address redirects is connected at the address that answered', async t => {
  const cleanup = cleanupFor(t);
  const daemon = await startFakeDaemon('246810');
  cleanup.defer(() => daemon.close());
  const redirect = await serve(cleanup, (request, response) => { response.writeHead(302, { location: daemon.origin + request.url }).end(); });
  let pending: IncomingMessage | null = null;
  const silent = await serve(cleanup, request => { pending = request; });
  const { page } = await launchApp(cleanup, {
    userData: await tempDir(cleanup, 'mj-redirect-e2e-'),
    remote: { name: 'Gone', origin: 'http://127.0.0.1:9', cookie: null },
  });
  const address = page.getByRole('textbox', { name: 'Address' });
  const connect = page.locator('form').getByRole('button', { name: 'Connect', exact: true });

  // Cancelling closes the request, not only the form's wait for it.
  await address.fill(silent.origin);
  await connect.click();
  await waitFor(() => pending !== null, 'the check never reached the silent server');
  await page.getByRole('button', { name: 'Cancel', exact: true }).click();
  await waitFor(() => pending!.socket.destroyed, 'the cancelled request stayed open');

  await address.fill(redirect.origin);
  await connect.click();
  // The window reloads onto the daemon, whose own answers ask for the code.
  const code = page.getByRole('textbox', { name: /code/i });
  await code.waitFor({ timeout: 30_000 });
  await code.fill('246810');
  await code.press('Enter');
  // The proxy follows no redirect, so this arrives only if the daemon's own address was selected.
  await waitFor(() => daemon.signIns === 1, 'the sign-in never reached the daemon');
});
