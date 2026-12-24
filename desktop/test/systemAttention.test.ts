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
const session = (id: string, attention: string, extra: Row = {}): Row => ({ id, title: id, attention, verdict: {}, ...extra });
const away = (...ids: string[]) => ids.map(id => session(id, 'unknown'));
/** A question, listed under `group` and answered in `holder`. */
const question = (group: string, request: string, holder = group): Row => ({
  id: `elicitation:${holder}:${request}`, session_id: group, target_session_id: holder, kind: 'elicitation',
  form: { holder, request_id: request, message: request }, actions: {},
});
const answer = (id: string, reply: string): Row => ({ id: `reply:${id}:${reply}`, session_id: id, kind: 'follow_up', reasons: ['answer'], actions: { dismiss: true } });
const complete = (id: string, reply: string): Row => ({ ...answer(id, reply), reasons: ['work_complete'] });
const decision = (id: string, sessionId: string): Row => ({ id: `decision:${id}`, session_id: sessionId, kind: 'decision', decision_id: id, actions: { dismiss: true } });
const card = (item: Row, recommended = 'yes'): Row => ({
  decision_id: item.decision_id, session_id: item.session_id, status: 'open', headline: item.id, options: [{ id: recommended, label: recommended, recommended: true }],
});
const ids = (...items: Row[]) => items.map(item => item.id);

let instances = 0;
async function desktop() {
  const alerts: Row[] = [];
  const errors: string[] = [];
  const sent: Row[] = [];
  let open: string[] = [];
  let act: (event: Row) => void = () => {};
  const state: Row = {
    auth: 'signed_in', streamStatus: 'live', meta: null, sessionsById: {}, decisionCards: [], pendingPriorityActions: {},
    dispatchAction: async (action: Row) => { sent.push(action); },
  };
  const page = {
    state, hooks: { slots: [], effects: [] as (() => void)[], next: 0, dirty: false },
    bridge: {
      platform: 'linux',
      getAttentionContext: async () => context,
      setSystemAttention: (report: Row) => { if (report.connected) open = report.urgent.map((item: Row) => item.itemId); },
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
  render();
  await new Promise(setImmediate);
  /** The daemon's next list arrives, and the page has not drawn it yet. */
  const arrive = (rows: Row[], items: Row[], cards = items.filter(item => item.decision_id).map(item => card(item))) => {
    Object.assign(state, {
      meta: { priority_notifications: { items, count: items.length } }, decisionCards: cards,
      sessionsById: Object.fromEntries(rows.map(row => [row.id, row])),
    });
  };
  return {
    errors, sent, arrive,
    /** The items whose alerts may stay on screen. */
    open: () => open,
    /** Show one daemon list and return the items that alerted. */
    list(rows: Row[], items: Row[], cards?: Row[]): string[] {
      const before = alerts.length;
      arrive(rows, items, cards);
      render();
      return alerts.slice(before).map(alert => alert.itemId);
    },
    /** The daemon goes away, and the last list stays on screen until another one starts. */
    restart() { state.streamStatus = 'reconnecting'; render(); state.streamStatus = 'live'; },
    /** Sign out, which drops every list, and sign in again. */
    signInAgain() {
      Object.assign(state, { auth: 'signed_out', streamStatus: 'idle', meta: null, sessionsById: {}, decisionCards: [] });
      render();
      Object.assign(state, { auth: 'signed_in', streamStatus: 'live' });
    },
    /** Press a button on the newest alert for an item. */
    async press(item: Row, intent: Row) {
      const { itemId, sessionId } = alerts.findLast(alert => alert.itemId === item.id)!;
      act({ context, intent: { itemId, sessionId, ...intent } });
      await new Promise(setImmediate);
    },
  };
}

test('only Notifications items alert, once each, and one raised while the daemon restarts still does', async () => {
  const app = await desktop();
  const old = question('s', 'old');
  const idle = [session('s', 'needs_input'), session('d', 'idle')];
  assert.deepEqual(app.list(idle, [old, decision('before', 'd')]), []);
  // Activity marks these sessions, but Notifications does not list them.
  assert.deepEqual(app.list([...idle, session('failed', 'failed'), session('lost', 'unreachable'), session('read', 'important')],
    [old, decision('before', 'd')]), []);
  app.restart();
  const raised = [question('s', 'q1'), decision('during', 'd'), answer('d', 'r1')];
  const now = [old, decision('before', 'd'), ...raised];
  assert.deepEqual(app.list(idle, now), ids(...raised));
  assert.deepEqual(app.list(idle, now), []);
});

test('a new decision waits for its card without delaying other items or replaying known ones', async () => {
  const app = await desktop();
  const rows = [session('s', 'needs_input'), session('parent', 'idle')];
  const [old, added, form] = [decision('old', 's'), decision('new', 's'), question('s', 'q')];
  assert.deepEqual(app.list(rows, [old], []), []);
  const items = [old, added, form];
  assert.deepEqual(app.list(rows, items, []), ids(form));
  assert.deepEqual(app.list(rows, items), ids(added));
  assert.deepEqual(app.list(rows, items, []), []);
  assert.deepEqual(app.list(rows, items), []);
  // An item that moves to another group needs an alert that opens and mutes that group.
  assert.deepEqual(app.list(rows, [old, added, question('parent', 'q', 's')]), ids(form));
});

test('waiting items keep their alert and do not repeat it while workers reconnect after a restart', async () => {
  const app = await desktop();
  const live = [session('s', 'idle'), session('u', 'idle'), session('muted', 'idle')];
  app.list(live, []);
  const waiting = [question('s', 'q1'), complete('u', 'r1'), question('muted', 'q1'), decision('stored', 's'), decision('answered', 's'), answer('s', 'dismissed')];
  assert.deepEqual(app.list(live, waiting), ids(...waiting));
  app.restart();
  // Decisions and answers do not come from a worker, so a missing one was settled.
  const muted = session('muted', 'unknown', { notifications_ignored: true });
  assert.deepEqual(app.list([...away('s', 'u'), muted], [decision('stored', 's')]), []);
  assert.deepEqual(app.open(), ids(decision('stored', 's'), question('s', 'q1'), complete('u', 'r1')));
  // Each worker reports; the update was read elsewhere and a second question is new.
  const now = [question('s', 'q1'), question('s', 'q2'), decision('stored', 's')];
  assert.deepEqual(app.list(live, now), ids(question('s', 'q2')));
  assert.deepEqual(app.open(), ids(...now));
});

test("a sub-agent's question and its parent's finished work stay quiet whichever worker reconnects first", async () => {
  for (const first of ['parent', 'child']) {
    const app = await desktop();
    const live = [session('parent', 'needs_input'), session('child', 'needs_input', { notifications_ignored: true })];
    app.list(live, []);
    const waiting = [question('parent', 'q1', 'child'), complete('parent', 'r1')];
    assert.deepEqual(app.list(live, waiting), ids(...waiting));
    app.restart();
    assert.deepEqual(app.list(away('parent', 'child'), []), []);
    const half = live.map(row => row.id === first ? row : session(row.id, 'unknown'));
    assert.deepEqual(app.list(half, first === 'parent' ? [complete('parent', 'r1')] : []), []);
    assert.deepEqual(app.open().sort(), ids(...waiting).sort());
    assert.deepEqual(app.list(live, waiting), []);
  }
});

test('an item that clears closes only its own alert', async () => {
  const app = await desktop();
  const rows = [session('s', 'needs_input')];
  app.list(rows, []);
  app.list(rows, [question('s', 'q1'), question('s', 'q2'), answer('s', 'r1')]);
  assert.deepEqual(app.list(rows, [question('s', 'q2'), answer('s', 'r1')]), []);
  assert.deepEqual(app.open(), ids(question('s', 'q2'), answer('s', 'r1')));
});

test('items that waited when the app opened stay quiet as their workers reconnect, and news alerts', async () => {
  const app = await desktop();
  const reconnecting = away('asked', 'parent', 'child', 'idle');
  assert.deepEqual(app.list(reconnecting, [decision('before', 'asked')]), []);
  // A session created later is not waiting for its first report, and a stored decision needs no worker.
  const rows = [...reconnecting, session('created', 'unknown')];
  const decisions = [decision('before', 'asked'), decision('new', 'asked')];
  assert.deepEqual(app.list(rows, decisions), ids(decision('new', 'asked')));
  app.restart();
  assert.deepEqual(app.list(rows, decisions), []);
  const half = [session('asked', 'needs_input'), session('parent', 'needs_input'), ...away('child'), session('idle', 'idle'), session('created', 'needs_input')];
  const reported = [...decisions, question('asked', 'q1'), question('created', 'q1')];
  assert.deepEqual(app.list(half, reported), ids(question('created', 'q1')));
  const all = half.map(row => row.id === 'child' ? session('child', 'needs_input') : row);
  assert.deepEqual(app.list(all, [...reported, question('parent', 'q1', 'child')]), []);
  const news = [question('asked', 'q2'), question('parent', 'q2', 'child'), question('idle', 'q1')];
  assert.deepEqual(app.list(all, [...reported, question('parent', 'q1', 'child'), ...news]), ids(...news));
});

test('signing in again starts a new baseline', async () => {
  const app = await desktop();
  app.list([session('s', 'unknown'), session('t', 'idle')], []);
  app.signInAgain();
  const waiting = question('s', 'q0');
  assert.deepEqual(app.list([session('s', 'needs_input'), session('t', 'unknown')], [waiting]), []);
  assert.deepEqual(app.list([session('s', 'needs_input'), session('t', 'needs_input')], [waiting, question('s', 'q1'), question('t', 'q1')]), ids(question('s', 'q1')));
});

test('buttons of an alert raised before a restart act on the item that still waits, once', async () => {
  const app = await desktop();
  const live = [session('d', 'idle'), session('m', 'idle')];
  app.list(live, []);
  const decisions = [decision('accept', 'd'), decision('note', 'd'), decision('drop', 'd')];
  app.list(live, [...decisions, question('m', 'q1')]);
  app.restart();
  // The new daemon has the stored decisions, but no worker has reconnected.
  app.list(away('d', 'm'), decisions);
  await app.press(decisions[0], { kind: 'accept', optionId: 'yes' });
  await app.press(decisions[1], { kind: 'reply', text: 'Later' });
  await app.press(decisions[2], { kind: 'dismiss-decision' });
  await app.press(question('m', 'q1'), { kind: 'mute' });
  assert.deepEqual(app.errors, []);
  assert.deepEqual(app.sent, [
    { action: 'respond-decision', session_id: 'd', decision_id: 'accept', kind: 'option', option_id: 'yes' },
    { action: 'respond-decision', session_id: 'd', decision_id: 'note', kind: 'note', note: 'Later' },
    { action: 'respond-decision', session_id: 'd', decision_id: 'drop', kind: 'dismiss' },
    { action: 'set-session-notifications-ignored', session_id: 'm', ignored: true },
  ]);
  // The daemon took the answer, but its list still names the decision.
  await app.press(decisions[0], { kind: 'dismiss-decision' });
  assert.equal(app.sent.length, 4);
  assert.deepEqual(app.errors, ['This notification is no longer current.']);
});

test('buttons refuse an item that was answered or changed, even before the page draws the new list', async () => {
  const app = await desktop();
  const rows = [session('d', 'idle'), session('m', 'idle'), session('gone', 'idle')];
  app.list(rows, []);
  const [answered, changed] = [decision('answered', 'd'), decision('changed', 'd')];
  app.list(rows, [answered, changed, question('m', 'q1'), question('gone', 'q1')]);
  app.arrive(rows.slice(0, 2), [changed], [card(changed, 'no')]);
  await app.press(answered, { kind: 'accept', optionId: 'yes' });
  await app.press(changed, { kind: 'accept', optionId: 'yes' });
  await app.press(question('m', 'q1'), { kind: 'mute' });
  await app.press(question('gone', 'q1'), { kind: 'mute' });
  assert.deepEqual(app.sent, []);
  assert.deepEqual(app.errors, Array(4).fill('This notification is no longer current.'));
});
