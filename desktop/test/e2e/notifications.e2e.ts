import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer, type ServerResponse } from 'node:http';
import { createRequire } from 'node:module';
import type { AddressInfo } from 'node:net';
import { join } from 'node:path';
import { test } from 'node:test';
import { appRoot, cleanupFor, launchApp, tempDir, waitFor } from './harness.ts';

const fixtures = createRequire(import.meta.url)(join(appRoot, '..', 'tests', 'e2e', 'web', 'fixtures.js'));

test('native alerts follow individual Notifications items before decision cards sync', async t => {
  const cleanup = cleanupFor(t);
  const session = fixtures.liveSession('s1', { title: 'Build' });
  const initial = fixtures.snapshot({ sessions: [session], meta: { language: 'en' } });
  let events: ServerResponse | undefined;
  const server = createServer((request, response) => {
    const path = new URL(request.url!, 'http://daemon').pathname;
    if (path === '/api/v1/viewer/events') {
      events = response;
      return;
    }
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
  const { app, page, failures } = await launchApp(cleanup, {
    userData: await tempDir(cleanup, 'mj-alerts-'),
    remote: { name: 'Fake', origin, cookie: 'mj_session=fake-session' },
  });
  const stream = await waitFor(() => events);
  const log = await app.evaluateHandle(({ BrowserWindow, Notification, ipcMain }) => {
    BrowserWindow.getAllWindows()[0].hide();
    const state = { connected: false, shown: [] as string[], closed: [] as string[] };
    ipcMain.on('mj:system-attention', (_, report) => { state.connected = report.connected; });
    Notification.isSupported = () => true;
    Notification.prototype.show = function () { state.shown.push(this.body); };
    Notification.prototype.close = function () { state.closed.push(this.body); };
    return state;
  });
  stream.writeHead(200, { 'content-type': 'text/event-stream' });
  stream.write(': connected\n\n');
  await waitFor(() => log.evaluate(state => state.connected), 'empty Notifications list did not reach main');
  assert.deepEqual(await log.jsonValue(), { connected: true, shown: [], closed: [] });

  function publish(sequence: number, items: unknown[], sessions = [session], activity: unknown[] = []) {
    const snapshot = fixtures.snapshot({ sessions, sequence, meta: {
      language: 'en',
      priority_notifications: fixtures.priorityNotifications(items, { revision: sequence }),
      priority_activity: fixtures.priorityActivity(activity, { revision: sequence }),
    } });
    const frame = { kind: 'snapshot', cursor: snapshot.cursor, snapshot };
    stream.write('event: runtime\ndata: ' + JSON.stringify(frame) + '\n\n');
  }
  const failed = fixtures.liveSession('s2', { title: 'Failed build', attention: 'failed', verdict: fixtures.verdict({ needs_person: true }) });
  const update = fixtures.priorityItem({ id: 'update:s1', kind: 'update', seq: 1, unread_seq: 1 });
  publish(2, [], [session, failed], [update]);
  await page.getByText('Failed build').first().waitFor({ state: 'attached' });
  assert.deepEqual(await log.jsonValue(), { connected: true, shown: [], closed: [] });
  const form = fixtures.priorityItem({
    id: 'elicitation:s1:q', kind: 'elicitation',
    form: { holder: 's1', request_id: 'q', raised_at_ms: 1, message: 'Continue?' },
  });
  const answer = fixtures.priorityItem({ reasons: ['answer'] });
  publish(3, [form, answer]);
  await waitFor(() => log.evaluate(state => state.shown.length >= 2), 'missing form or answer alert');
  const shown = ['Continue?', 'Answer'];
  assert.deepEqual(await log.jsonValue(), { connected: true, shown, closed: [] });
  publish(4, [answer]);
  await waitFor(() => log.evaluate(state => state.closed.length > 0), 'form alert remained open');
  assert.deepEqual(await log.jsonValue(), { connected: true, shown, closed: ['Continue?'] });
  assert.deepEqual(failures, []);
});
