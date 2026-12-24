import assert from 'node:assert/strict';
import { test } from 'node:test';
import { build } from 'esbuild';
import { fileURLToPath } from 'node:url';

// Runs the renderer's real alert hook and alert actions over a sequence of
// daemon lists. Only React's hooks, the session store and Electron are replaced.
const web = (path: string) => fileURLToPath(new URL(`../../web/src/${path}.ts`, import.meta.url));
const STUBS: Record<string, string> = {
  react: `
    const h = () => globalThis.attentionTest.hooks;
    const slot = make => { const s = h(); const i = s.next++; return s.slots[i] ??= make(); };
    export const useRef = current => slot(() => ({ current }));
    export const useState = initial => {
      const s = h(); const own = slot(() => ({ value: initial }));
      return [own.value, value => { own.value = value; s.dirty = true; }];
    };
    export const useEffect = (run, deps) => {
      const s = h(); const own = slot(() => ({}));
      if (!own.deps || deps.some((dep, i) => !Object.is(dep, own.deps[i]))) s.effects.push(() => { own.stop?.(); own.stop = run(); });
      own.deps = deps;
    };
    export const useCallback = fn => fn, useMemo = fn => fn(), useDebugValue = () => {}, useSyncExternalStore = (_s, get) => get();
    export default { useRef, useState, useEffect, useCallback, useMemo, useDebugValue, useSyncExternalStore };`,
  l10n: 'export const activeLocale = () => "en"; export const t = x => x; export const tc = (_c, x) => x; export const tf = (x, ...v) => [x, ...v].join(" "); export const tn = (_n, x) => x;',
  useSessionStore: 'export const useSessionStore = select => select(globalThis.attentionTest.state); useSessionStore.getState = () => globalThis.attentionTest.state;',
  bridge: 'export const bridge = globalThis.attentionTest.bridge;',
  other: `export const useOperatorAway = () => ({ away: false }), useActivitySinceViewed = () => 0, badgeImage = () => null, openPriority = () => {}, sessionActivityLabel = () => "";
    export const useDesktop = { getState: () => ({}) };`,
};

const bundle = build({
  entryPoints: [fileURLToPath(new URL('../src/app/systemAttention.ts', import.meta.url))],
  tsconfig: fileURLToPath(new URL('../tsconfig.json', import.meta.url)),
  bundle: true, write: false, platform: 'node', format: 'esm',
  plugins: [{ name: 'renderer-boundaries', setup(build) {
    build.onResolve({ filter: /^react$/ }, () => ({ path: 'react', namespace: 'stub' }));
    build.onResolve({ filter: /\/(l10n|useSessionStore|bridge)$/ }, args => ({ path: args.path.split('/').at(-1)!, namespace: 'stub' }));
    build.onResolve({ filter: /\/(operatorPresence|activitySinceViewed|badge|sessionNavigation|store|SessionCard)$/ }, () => ({ path: 'other', namespace: 'stub' }));
    build.onResolve({ filter: /^@\/(stores|features\/notifications)\// }, args => ({ path: web(args.path.slice(2)) }));
    build.onLoad({ filter: /.*/, namespace: 'stub' }, args => ({ contents: STUBS[args.path], loader: 'js' }));
  } }],
});

const context = { connectionId: 'local', epoch: 'page' };
type Row = Record<string, any>;
const session = (id: string, attention: string, extra: Row = {}): Row => ({
  id, title: id, attention, verdict: { needs_person: ['needs_input', 'important', 'failed', 'unreachable'].includes(attention) }, ...extra,
});
const question = (id: string, request: string, holder = id) => session(id, 'needs_input', {
  notification_card: { badge: 'needs_input', entries: [], dismissal: null, holder, form: { request_id: request, raised_at_ms: 7, message: request } },
});
const update = (id: string, ordinal: number) => session(id, 'important', {
  notification_card: { badge: 'important', entries: [{ completed_ordinal: ordinal }], dismissal: null, holder: null, form: null },
});
/** A session with an update of its own and a question its sub-agent asked. */
const asked = (id: string, ordinal: number) => {
  const row = question(id, 'q1', 'child');
  row.notification_card.entries = [{ completed_ordinal: ordinal }];
  return row;
};
const failed = (id: string, generation: number) => session(id, 'failed', {
  notification_dismissal: { failure: { generation, state: 'error', last_error: 'stopped' } },
});
const decision = (id: string, sessionId: string, extra: Row = {}): Row => ({
  decision_id: id, session_id: sessionId, status: 'open', headline: id, options: [{ id: 'yes', label: 'Yes', recommended: true }], ...extra,
});

let instances = 0;
async function desktop() {
  const alerts: Row[] = [];
  const errors: string[] = [];
  const sent: Row[] = [];
  let urgent: string[] = [];
  let act: (event: Row) => void = () => {};
  const state: Row = {
    auth: 'signed_in', streamStatus: 'live', cursor: null, decisionCardsCursor: null, sessionsById: {}, decisionCards: [],
    dispatchAction: async (action: Row) => { sent.push(action); },
  };
  const page = {
    state, hooks: { slots: [], effects: [] as (() => void)[], next: 0, dirty: false },
    bridge: {
      platform: 'linux',
      getAttentionContext: async () => context,
      setSystemAttention: (report: Row) => { if (report.connected) urgent = report.urgent.map((item: Row) => item.decisionId ?? item.sessionId); },
      notify: (offer: Row) => alerts.push(offer),
      notificationActionError: (_context: unknown, text: string) => errors.push(text),
      onNotificationAction: (listener: (event: Row) => void) => { act = listener; return () => {}; }, onOpenSession: () => () => {}, onOpenPriority: () => () => {},
      takePendingTarget: async () => null,
    },
  };
  (globalThis as Row).attentionTest = page;
  const code = `${(await bundle).outputFiles[0].text}\n//${instances++}`;
  const { useSystemAttention } = await import(`data:text/javascript;base64,${Buffer.from(code).toString('base64')}`);
  const render = () => {
    do {
      Object.assign(page.hooks, { next: 0, dirty: false, effects: [] });
      useSystemAttention();
      for (const effect of page.hooks.effects) effect();
    } while (page.hooks.dirty);
  };
  let sequence = 0;
  render();
  await new Promise(setImmediate);
  return {
    errors, sent,
    urgent: () => urgent,
    /** What the newest alert for a session says. */
    shown(id: string) { const { category, body } = alerts.findLast(item => item.sessionId === id)!; return { category, body }; },
    /** Show one daemon list and return what alerted. */
    list(incarnation: string, rows: Row[], cards: Row[] = []): string[] {
      const before = alerts.length;
      const cursor = { incarnation, sequence: ++sequence };
      Object.assign(state, { cursor, decisionCardsCursor: cursor, sessionsById: Object.fromEntries(rows.map(row => [row.id, row])), decisionCards: cards });
      render();
      return alerts.slice(before).map(alert => alert.decision?.decisionId ?? alert.sessionId);
    },
    /** The daemon goes away: the last list stays on screen. */
    disconnect() { state.streamStatus = 'reconnecting'; render(); state.streamStatus = 'live'; },
    /** Sign out, which drops every list, and sign in again. */
    signInAgain() {
      Object.assign(state, { auth: 'signed_out', streamStatus: 'idle', cursor: null, decisionCardsCursor: null, sessionsById: {}, decisionCards: [] });
      render();
      Object.assign(state, { auth: 'signed_in', streamStatus: 'live' });
    },
    /** The daemon's next list arrives, and the page has not drawn it yet. */
    arrive(rows: Row[]) { state.sessionsById = Object.fromEntries(rows.map(row => [row.id, row])); },
    /** Press a button on the newest alert for a session or decision. */
    async press(id: string, intent: Row) {
      const alert = alerts.findLast(item => (item.decision?.decisionId ?? item.sessionId) === id)!;
      act({ ...alert, intent: { sessionId: alert.sessionId, ...intent } });
      await new Promise(setImmediate);
    },
  };
}

test('the first list is a baseline, and items raised while the daemon restarts alert once', async () => {
  const app = await desktop();
  assert.deepEqual(app.list('a', [session('s', 'idle'), session('d', 'idle'), question('old', 'q')], [decision('before', 'd')]), []);
  app.disconnect();
  const now = [question('s', 'q1'), session('d', 'idle'), question('old', 'q')];
  const cards = [decision('before', 'd'), decision('during', 'd')];
  assert.deepEqual(app.list('b', now, cards), ['s', 'during']);
  assert.deepEqual(app.list('b', now, cards), []);
});

test('items still waiting do not alert again, or lose their alert, while workers reconnect after a restart', async () => {
  const app = await desktop();
  app.list('a', [session('s', 'idle'), session('u', 'idle'), session('lost', 'idle')]);
  const waiting = [question('s', 'q1'), update('u', 4), session('lost', 'unreachable')];
  assert.deepEqual(app.list('a', waiting), ['s', 'u', 'lost']);
  app.disconnect();
  assert.deepEqual(app.list('b', ['s', 'u', 'lost'].map(id => session(id, 'unknown'))), []);
  assert.deepEqual(app.urgent(), ['s', 'u', 'lost']);
  assert.deepEqual(app.list('b', waiting), []);
  assert.deepEqual(app.list('b', [session('s', 'idle'), update('u', 5), session('lost', 'idle')]), ['u']);
  assert.deepEqual(app.urgent(), ['u']);
  assert.deepEqual(app.list('b', [question('s', 'q2'), update('u', 5), session('lost', 'unreachable')]), ['s', 'lost']);
});

test("a sub-agent's question stays quiet across a restart, by either of its names, and another sub-agent's alerts", async () => {
  const app = await desktop();
  const child = session('child', 'needs_input', { notifications_ignored: true });
  app.list('a', [session('parent', 'working'), child]);
  assert.deepEqual(app.list('a', [question('parent', 'q1', 'child'), child]), ['parent']);
  assert.deepEqual(app.list('b', [session('parent', 'unknown'), session('child', 'unknown')]), []);
  assert.deepEqual(app.urgent(), ['parent']);
  // The daemon names a reviewer's question through its parent until the reviewer reconnects.
  assert.deepEqual(app.list('b', [question('parent', 'review.child.q1', 'child'), child]), []);
  assert.deepEqual(app.list('b', [question('parent', 'q1', 'child'), child]), []);
  // Request IDs are unique only within the session that asked.
  assert.deepEqual(app.list('b', [question('parent', 'q1', 'other')]), ['parent']);
  assert.deepEqual(app.list('b', [question('parent', 'review.third.q1', 'third')]), ['parent']);
});

test("a reconnected parent keeps no alert for a sub-agent's question the daemon does not list", async () => {
  const app = await desktop();
  const child = session('child', 'needs_input', { notifications_ignored: true });
  app.list('a', [session('parent', 'working'), child]);
  assert.deepEqual(app.list('a', [question('parent', 'q1', 'child'), child]), ['parent']);
  app.list('b', [session('parent', 'unknown'), session('child', 'unknown')]);
  const away = { notifications_ignored: true, activity_state: { state: 'unknown', last_known: { state: 'idle' } } };
  for (const attention of ['unknown', 'unreachable']) {
    assert.deepEqual(app.list('b', [session('parent', 'working'), session('child', attention, away)]), []);
    assert.deepEqual(app.urgent(), []);
  }
  await app.press('parent', { kind: 'mute' });
  assert.deepEqual(app.sent, []);
  assert.equal(app.errors.length, 1);
  // The alert closed, so the question raises it again (#2464).
  assert.deepEqual(app.list('b', [question('parent', 'q1', 'child'), child]), ['parent']);
});

test('news raised while a session reconnects is never swallowed', async () => {
  const app = await desktop();
  const asked = ['q', 'gone', 'failing', 'answered', 'muted', 'removed'];
  const others = [session('fresh', 'idle'), session('condition', 'unreachable')];
  app.list('a', [...asked.map(id => session(id, 'idle')), ...others]);
  assert.deepEqual(app.list('a', [...asked.map(id => question(id, 'q1')), ...others]), asked);
  // A stored decision and a recorded failure are in the first list, before any worker reconnects.
  const rows = [
    ...['q', 'gone', 'answered', 'fresh', 'condition'].map(id => session(id, 'unknown')),
    failed('failing', 3), session('muted', 'unknown', { notifications_ignored: true }),
  ];
  assert.deepEqual(app.list('b', rows, [decision('new', 'q')]), ['failing', 'new']);
  assert.deepEqual(app.urgent().sort(), ['answered', 'condition', 'failing', 'gone', 'new', 'q'].sort());
  // Each session settles differently from how it was; only what is new alerts.
  assert.deepEqual(app.list('b', [
    question('q', 'q1'), session('gone', 'unreachable'), failed('failing', 3), session('condition', 'failed'),
    question('answered', 'q2'), question('fresh', 'q1'),
  ], [decision('new', 'q')]), ['gone', 'condition', 'answered', 'fresh']);
});

test('items that waited when the app opened stay quiet as their workers reconnect, and news alerts', async () => {
  const app = await desktop();
  const ids = ['asked', 'read', 'idle', 'removed'];
  const away = ids.map(id => session(id, 'unknown'));
  assert.deepEqual(app.list('b', away, [decision('before', 'asked')]), []);
  // A session created later is not waiting for its first report, and a stored decision needs no worker.
  const rows = [...away, session('created', 'unknown')];
  const cards = [decision('before', 'asked'), decision('new', 'asked')];
  assert.deepEqual(app.list('b', rows, cards), ['new']);
  app.disconnect();
  assert.deepEqual(app.list('c', rows, cards), []);
  assert.deepEqual(app.urgent(), ['before', 'new']);
  const reported = [question('asked', 'q1'), update('read', 4), session('idle', 'idle'), question('created', 'q1')];
  assert.deepEqual(app.list('c', reported, cards), ['created']);
  assert.deepEqual(app.urgent(), ['before', 'new', 'asked', 'read', 'created']);
  assert.deepEqual(app.list('c', reported, cards), []);
  const next = [question('asked', 'q2'), update('read', 5), question('idle', 'q1'), question('created', 'q1'), question('removed', 'q1')];
  assert.deepEqual(app.list('c', next, cards), ['asked', 'read', 'idle', 'removed']);
});

test('a failure found while the app waits for a first report always alerts', async () => {
  const app = await desktop();
  const ids = ['lost', 'recorded', 'condition'];
  assert.deepEqual(app.list('b', ids.map(id => session(id, 'unknown'))), []);
  const failures = [session('lost', 'unreachable'), failed('recorded', 1), session('condition', 'failed')];
  assert.deepEqual(app.list('b', failures), ids);
  // The failure was the first report, so an older question alerts after it (#2464).
  assert.deepEqual(app.list('b', ids.map(id => question(id, 'q1'))), ids);
});

test('signing in again starts a new baseline', async () => {
  const app = await desktop();
  app.list('a', [session('s', 'unknown'), session('t', 'idle')]);
  app.signInAgain();
  assert.deepEqual(app.list('a', [session('s', 'idle'), session('t', 'unknown')]), []);
  assert.deepEqual(app.list('a', [question('s', 'q1'), question('t', 'q1')]), ['s']);
});

test("a parent's own failure alerts while the sub-agent that asked is still reconnecting", async () => {
  const app = await desktop();
  app.list('a', [session('parent', 'working'), session('child', 'working')]);
  app.list('a', [question('parent', 'q1', 'child'), session('child', 'needs_input', { notifications_ignored: true })]);
  assert.deepEqual(app.list('b', [failed('parent', 1), session('child', 'unknown')]), ['parent']);
});

test("a parent's own news alerts at once while the sub-agent that asked is still reconnecting", async () => {
  const app = await desktop();
  const child = session('child', 'needs_input', { notifications_ignored: true });
  const ids = ['news', 'asks'];
  app.list('a', [...ids.map(id => session(id, 'working')), child]);
  assert.deepEqual(app.list('a', [...ids.map(id => asked(id, 4)), child]), ids);
  app.list('b', [...ids, 'child'].map(id => session(id, 'unknown')));
  const reconnected = [update('news', 5), question('asks', 'own'), session('child', 'unknown')];
  assert.deepEqual(app.list('b', reconnected), ['news', 'asks']);
  assert.deepEqual(app.list('b', reconnected), []);
  assert.deepEqual(app.urgent(), ids);
});

test('an alert is replaced when one of the two items it covers clears', async () => {
  const app = await desktop();
  const child = session('child', 'needs_input', { notifications_ignored: true });
  app.list('a', [session('answered', 'working'), session('read', 'working'), child]);
  assert.deepEqual(app.list('a', [asked('answered', 4), asked('read', 4), child]), ['answered', 'read']);
  assert.deepEqual(app.shown('answered'), { category: 'ready', body: 'q1' });
  app.list('b', ['answered', 'read', 'child'].map(id => session(id, 'unknown')));
  // The session stays listed, so only a new alert takes the answered question off the screen.
  const now = [update('answered', 4), question('read', 'q1', 'child'), child];
  assert.deepEqual(app.list('b', now), ['answered', 'read']);
  assert.deepEqual(app.shown('answered'), { category: 'completed', body: 'The session needs you.' });
  assert.deepEqual(app.shown('read'), { category: 'ready', body: 'q1' });
  assert.deepEqual(app.list('b', now), []);
});

test('Mute is refused once its item has cleared, even before the page draws the new list', async () => {
  const app = await desktop();
  app.list('a', [session('s', 'idle')]);
  assert.deepEqual(app.list('a', [question('s', 'q1')]), ['s']);
  app.arrive([session('s', 'idle')]);
  await app.press('s', { kind: 'mute' });
  assert.deepEqual(app.sent, []);
  assert.equal(app.errors.length, 1);
});

test('buttons of an alert raised before a restart act on the item that still waits, once', async () => {
  const app = await desktop();
  app.list('a', [session('d', 'idle'), session('f', 'idle'), session('m', 'idle')]);
  assert.deepEqual(app.list('a', [session('d', 'needs_input'), failed('f', 3), question('m', 'q1')],
    [decision('open', 'd'), decision('note', 'd'), decision('drop', 'd')]), ['f', 'm', 'open', 'note', 'drop']);
  // The new daemon has the stored items, but no worker has reconnected.
  app.list('b', [session('d', 'unknown'), failed('f', 3), session('m', 'unknown')], [decision('open', 'd'), decision('note', 'd'), decision('drop', 'd')]);
  await app.press('open', { kind: 'accept', decisionId: 'open', optionId: 'yes' });
  await app.press('note', { kind: 'reply', decisionId: 'note', text: 'Later' });
  await app.press('drop', { kind: 'dismiss-decision', decisionId: 'drop' });
  await app.press('f', { kind: 'dismiss-failure', failure: { generation: 3, state: 'error', last_error: 'stopped' } });
  await app.press('m', { kind: 'mute' });
  assert.deepEqual(app.errors, []);
  assert.deepEqual(app.sent, [
    { action: 'respond-decision', session_id: 'd', decision_id: 'open', kind: 'option', option_id: 'yes' },
    { action: 'respond-decision', session_id: 'd', decision_id: 'note', kind: 'note', note: 'Later' },
    { action: 'respond-decision', session_id: 'd', decision_id: 'drop', kind: 'dismiss' },
    { action: 'dismiss-notification', session_id: 'f', target: { failure: { generation: 3, state: 'error', last_error: 'stopped' } } },
    { action: 'set-session-notifications-ignored', session_id: 'm', ignored: true },
  ]);
  // The daemon took the answer, but its list still names the decision.
  await app.press('open', { kind: 'dismiss-decision', decisionId: 'open' });
  assert.equal(app.sent.length, 5);
  assert.deepEqual(app.errors, ['This notification is no longer current.']);
});

test('buttons of an alert raised before a restart refuse an item that was answered or changed', async () => {
  const app = await desktop();
  app.list('a', [session('d', 'idle'), session('f', 'idle'), session('m', 'idle'), session('gone', 'idle')]);
  app.list('a', [session('d', 'needs_input'), failed('f', 3), question('m', 'q1'), question('gone', 'q1')], [decision('answered', 'd'), decision('changed', 'd')]);
  app.list('b', [session('d', 'idle'), failed('f', 4), session('m', 'idle')],
    [decision('answered', 'd', { status: 'answered' }), decision('changed', 'd', { options: [{ id: 'no', label: 'No', recommended: true }] })]);
  await app.press('answered', { kind: 'accept', decisionId: 'answered', optionId: 'yes' });
  await app.press('changed', { kind: 'accept', decisionId: 'changed', optionId: 'yes' });
  await app.press('f', { kind: 'dismiss-failure', failure: { generation: 3, state: 'error', last_error: 'stopped' } });
  await app.press('m', { kind: 'mute' });
  await app.press('gone', { kind: 'mute' });
  assert.deepEqual(app.sent, []);
  assert.deepEqual(app.errors, Array(5).fill('This notification is no longer current.'));
});
