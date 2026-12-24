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

test("a sub-agent's question does not alert again when its parent reconnects first", async () => {
  const app = await desktop();
  app.list('a', [session('parent', 'working'), session('child', 'working')]);
  assert.deepEqual(app.list('a', [question('parent', 'q1', 'child'), session('child', 'needs_input', { notifications_ignored: true })]), ['parent']);
  assert.deepEqual(app.list('b', [session('parent', 'unknown'), session('child', 'unknown')]), []);
  assert.deepEqual(app.list('b', [session('parent', 'working'), session('child', 'unknown')]), []);
  assert.deepEqual(app.urgent(), ['parent']);
  // The daemon names a reviewer's question through its parent until the reviewer reconnects.
  assert.deepEqual(app.list('b', [question('parent', 'review.child.q1', 'child'), session('child', 'needs_input', { notifications_ignored: true })]), []);
  assert.deepEqual(app.list('b', [question('parent', 'q2', 'child'), session('child', 'needs_input', { notifications_ignored: true })]), ['parent']);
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

test("a parent's own failure alerts while the sub-agent that asked is still reconnecting", async () => {
  const app = await desktop();
  app.list('a', [session('parent', 'working'), session('child', 'working')]);
  app.list('a', [question('parent', 'q1', 'child'), session('child', 'needs_input', { notifications_ignored: true })]);
  assert.deepEqual(app.list('b', [failed('parent', 1), session('child', 'unknown')]), ['parent']);
});

test("a parent's own news alerts at once while the sub-agent that asked is still reconnecting, and its older items stay quiet", async () => {
  const app = await desktop();
  const asked = (id: string, ordinal: number) => {
    const row = question(id, 'q1', 'child');
    row.notification_card.entries = [{ completed_ordinal: ordinal }];
    return row;
  };
  const away = session('child', 'unknown');
  const child = session('child', 'needs_input', { notifications_ignored: true });
  const ids = ['news', 'asks', 'same'];
  app.list('a', [...ids.map(id => session(id, 'working')), child]);
  assert.deepEqual(app.list('a', [...ids.map(id => asked(id, 4)), child]), ids);
  app.list('b', [...ids.map(id => session(id, 'unknown')), away]);
  const reconnected = [update('news', 5), question('asks', 'own'), update('same', 4), away];
  assert.deepEqual(app.list('b', reconnected), ['news', 'asks']);
  assert.deepEqual(app.list('b', reconnected), []);
  assert.deepEqual(app.urgent(), ids);
  // Every alert left open offers Mute, though only the sub-agent's question keeps this one.
  app.list('b', [...reconnected.filter(row => row.id !== 'same'), session('same', 'working')]);
  assert.deepEqual(app.urgent(), ids);
  await app.press('same', { kind: 'mute' });
  assert.deepEqual(app.errors, []);
  assert.deepEqual(app.sent, [{ action: 'set-session-notifications-ignored', session_id: 'same', ignored: true }]);
  assert.deepEqual(app.list('b', [asked('news', 5), question('asks', 'own'), question('same', 'q1', 'child'), child]), []);
});

test('a sub-agent that reconnects before its parent does not repeat the older update, and a newer one alerts', async () => {
  const app = await desktop();
  const away = { activity_state: { state: 'unknown', last_known: { state: 'idle' } } };
  const both = (id: string, holder: string, ordinal: number) => {
    const row = question(id, 'q1', holder);
    row.notification_card.entries = [{ completed_ordinal: ordinal }];
    return row;
  };
  const muted = session('muted', 'needs_input', { notifications_ignored: true });
  const child = question('child', 'q2');
  const ids = ['p', 'newer', 'plain', 'child'];
  app.list('a', [...ids.map(id => session(id, 'working')), muted]);
  assert.deepEqual(app.list('a', [both('p', 'muted', 4), both('newer', 'muted', 4), update('plain', 4), child, muted]), ids);
  app.list('b', [...ids, 'muted'].map(id => session(id, 'unknown')));
  assert.deepEqual(app.list('b', [
    { ...question('p', 'q1', 'muted'), ...away }, { ...question('newer', 'q1', 'muted'), ...away },
    session('plain', 'needs_input', away), child, muted,
  ]), []);
  assert.deepEqual(app.urgent().sort(), [...ids].sort());
  assert.deepEqual(app.list('b', [both('p', 'muted', 4), both('newer', 'muted', 5), update('plain', 4), child, muted]), ['newer']);
  // Answering the question leaves the update that already alerted.
  assert.deepEqual(app.list('b', [update('p', 4), update('newer', 5), update('plain', 4), session('child', 'working'), muted]), []);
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
