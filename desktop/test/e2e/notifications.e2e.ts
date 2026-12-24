import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer, type ServerResponse } from 'node:http';
import { createRequire } from 'node:module';
import type { AddressInfo } from 'node:net';
import { join } from 'node:path';
import { test, type TestContext } from 'node:test';
import { appRoot, cleanupFor, launchApp, tempDir, waitFor } from './harness.ts';

const fixtures = createRequire(import.meta.url)(join(appRoot, '..', 'tests', 'e2e', 'web', 'fixtures.js'));

const session = fixtures.liveSession('s1', { title: 'Build' });

/** The app on a fake daemon, with an empty Notifications list and its native alerts recorded. */
async function launchWithRecordedAlerts(t: TestContext) {
  const cleanup = cleanupFor(t);
  const actions: Record<string, unknown>[] = [];
  const initial = fixtures.snapshot({ sessions: [session], meta: { language: 'en' } });
  let events: ServerResponse | undefined;
  const server = createServer((request, response) => {
    const path = new URL(request.url!, 'http://daemon').pathname;
    if (path === '/api/v1/viewer/events') {
      events = response;
      return;
    }
    response.setHeader('content-type', 'application/json');
    if (path === '/api/v1/actions') {
      let body = '';
      request.on('data', chunk => { body += chunk; }).on('end', () => {
        actions.push(JSON.parse(body));
        response.writeHead(202).end('{}');
      });
      return;
    }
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
    const natives: Electron.Notification[] = [];
    const state = { connected: false, natives, shown: [] as string[], closed: [] as string[] };
    ipcMain.on('mj:system-attention', (_, report) => { state.connected = report.connected; });
    Notification.isSupported = () => true;
    Notification.prototype.show = function () { state.natives.push(this); state.shown.push(this.body); };
    Notification.prototype.close = function () { state.closed.push(this.body); };
    return state;
  });
  stream.writeHead(200, { 'content-type': 'text/event-stream' });
  stream.write(': connected\n\n');
  await waitFor(() => log.evaluate(state => state.connected), 'empty Notifications list did not reach main');
  const alerts = () => log.evaluate(({ shown, closed }) => ({ shown, closed }));
  assert.deepEqual(await alerts(), { shown: [], closed: [] });

  function publish(sequence: number, items: unknown[], sessions = [session], activity: unknown[] = [], cards?: unknown[]) {
    const snapshot = fixtures.snapshot({ sessions, sequence, meta: {
      language: 'en',
      priority_notifications: fixtures.priorityNotifications(items, { revision: sequence }),
      priority_activity: fixtures.priorityActivity(activity, { revision: sequence }),
    } });
    if (cards) snapshot.decision_cards = cards;
    const frame = { kind: 'snapshot', cursor: snapshot.cursor, snapshot };
    stream.write('event: runtime\ndata: ' + JSON.stringify(frame) + '\n\n');
  }
  /** Press the first button of the nth alert shown. */
  const press = (index: number) => log.evaluate((state, index) => { state.natives[index].emit('action', { actionIndex: 0 }); }, index);
  return { page, failures, actions, alerts, publish, press };
}

test('native alerts follow individual Notifications items before decision cards sync', async t => {
  const { page, failures, alerts, publish } = await launchWithRecordedAlerts(t);
  const failed = fixtures.liveSession('s2', { title: 'Failed build', attention: 'failed', verdict: fixtures.verdict({ needs_person: true }) });
  const update = fixtures.priorityItem({ id: 'update:s1', kind: 'update', seq: 1, unread_seq: 1 });
  publish(2, [], [session, failed], [update]);
  await page.getByText('Failed build').first().waitFor({ state: 'attached' });
  assert.deepEqual(await alerts(), { shown: [], closed: [] });
  const form = fixtures.priorityItem({
    id: 'elicitation:s1:q', kind: 'elicitation',
    form: { holder: 's1', request_id: 'q', raised_at_ms: 1, message: 'Continue?' },
  });
  const answer = fixtures.priorityItem({ reasons: ['answer'] });
  publish(3, [form, answer]);
  await waitFor(async () => (await alerts()).shown.length >= 2, 'missing form or answer alert');
  const shown = ['Continue?', 'Answer'];
  assert.deepEqual(await alerts(), { shown, closed: [] });
  publish(4, [answer]);
  await waitFor(async () => (await alerts()).closed.length > 0, 'form alert remained open');
  assert.deepEqual(await alerts(), { shown, closed: ['Continue?'] });
  assert.deepEqual(failures, []);
});

test("a decision alert's button works while cards sync and does nothing once the decision is gone", async t => {
  const { failures, actions, alerts, publish, press } = await launchWithRecordedAlerts(t);
  const decision = (id: string, headline: string) => ({
    card: {
      decision_id: id, session_id: 's1', status: 'open', headline, created_at_ms: 1,
      options: [{ id: 'keep', label: 'Keep' }, { id: 'ship', label: 'Ship', recommended: true }],
    },
    item: fixtures.priorityItem({ id: `decision:${id}`, kind: 'decision', decision_id: id, actions: { open_session: true, dismiss: true } }),
  });
  const first = decision('dec_1', 'Ship it?');
  const second = decision('dec_2', 'Ship the other?');
  // The app holds both cards while their session is muted.
  publish(2, [], [session], [], [first.card, second.card]);
  // Unmuting lists the decisions before the card stream catches up.
  publish(3, [first.item, second.item]);
  await waitFor(async () => (await alerts()).shown.length === 2, 'decision alerts did not show');
  await press(0);
  await waitFor(() => actions.length > 0, 'the button sent nothing');
  await press(0);
  publish(4, [first.item]);
  await waitFor(async () => (await alerts()).closed.includes('Ship the other?'), 'the settled decision kept its alert');
  await press(1);
  // A later alert's action arrives after anything the presses above could have sent.
  publish(5, [first.item, fixtures.priorityItem({ reasons: ['answer'] })]);
  await waitFor(async () => (await alerts()).shown.length === 3, 'the answer alert did not show');
  await press(2);
  await waitFor(() => actions.some(action => action.action === 'set-session-notifications-ignored'), 'Mute sent nothing');
  assert.deepEqual(actions, [
    { action: 'respond-decision', session_id: 's1', decision_id: 'dec_1', kind: 'option', option_id: 'ship' },
    { action: 'set-session-notifications-ignored', session_id: 's1', ignored: true },
  ]);
  assert.deepEqual(failures, []);
});
