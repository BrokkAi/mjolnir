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
  useSessionStore: 'export const useSessionStore = select => select(globalThis.attentionTest.state); useSessionStore.getState = () => globalThis.attentionTest.state; useSessionStore.subscribe = listener => { globalThis.attentionTest.listeners.add(listener); return () => globalThis.attentionTest.listeners.delete(listener); };',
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
/** The item, with the sequence the daemon recorded it at. */
const at = (seq: number, item: Row): Row => ({ ...item, seq });

const settle = () => new Promise(setImmediate);

let instances = 0;
/** `recorded` is the daemon's newest recorded event when the app opens. */
async function desktop(recorded = 0) {
  const alerts: Row[] = [];
  const errors: string[] = [];
  const sent: Row[] = [];
  let requested = 0;
  let open: string[] = [];
  let act: (event: Row) => void = () => {};
  const state: Row = {
    auth: 'signed_in', streamStatus: 'live', caughtUp: false, meta: null, sessionsById: {}, decisionCards: [], pendingPriorityActions: {},
    dispatchAction: async (action: Row) => { sent.push(action); },
    requestFreshSnapshot: () => { requested++; },
  };
  const listeners = new Set<(state: Row) => void>();
  const update = (change: Row) => { Object.assign(state, change); for (const listener of listeners) listener(state); };
  const page = {
    state, listeners, hooks: { slots: [], effects: [] as (() => void)[], next: 0, dirty: false },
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
  await settle();
  /** The daemon's next list arrives, and the page has not drawn it yet. */
  /** `unlisted` is what the daemon says still waits without a listing: its worker cannot report it now. */
  const arrive = (rows: Row[], items: Row[], cards = items.filter(item => item.decision_id).map(item => card(item)), unlisted: Row[] = []) => {
    recorded = Math.max(recorded, ...items.map(item => item.seq ?? 0));
    update({
      caughtUp: true, meta: { priority_notifications: { items, count: items.length, unlisted_items: unlisted }, priority_activity: { high_water_seq: recorded } }, decisionCards: cards,
      sessionsById: Object.fromEntries(rows.map(row => [row.id, row])),
    });
  };
  const lose = () => update({ streamStatus: 'reconnecting', caughtUp: false });
  return {
    errors, sent, arrive,
    /** The items whose alerts may stay on screen. */
    open: () => open,
    /** How many times the page asked for a whole new list. */
    requested: () => requested,
    /** Show one daemon list and return the items that alerted. */
    list(rows: Row[], items: Row[], cards?: Row[], unlisted?: Row[]): string[] {
      const before = alerts.length;
      arrive(rows, items, cards, unlisted);
      render();
      return alerts.slice(before).map(alert => alert.itemId);
    },
    /** The connection drops, and the last list stays on screen. */
    disconnect() { lose(); render(); },
    /** The connection returns, before any list arrives. */
    async reconnect() { update({ streamStatus: 'live' }); render(); await settle(); },
    /** The connection drops and returns before the page draws either. */
    reopen() { lose(); update({ streamStatus: 'live' }); },
    /** The daemon goes away, and the last list stays on screen until another one starts. */
    restart() { lose(); render(); update({ streamStatus: 'live' }); },
    /** The daemon has recorded events through `seq`, listed or not. */
    recorded(seq: number) { recorded = seq; },
    /** Sign out, which drops every list, and sign in again. */
    signInAgain(draw = true) {
      update({ auth: 'signed_out', streamStatus: 'idle', caughtUp: false, meta: null, sessionsById: {}, decisionCards: [] });
      if (draw) render();
      update({ auth: 'signed_in', streamStatus: 'live' });
    },
    /** Press a button on the newest alert for an item. */
    async press(item: Row, intent: Row) {
      const { itemId, sessionId } = alerts.findLast(alert => alert.itemId === item.id)!;
      act({ context, intent: { itemId, sessionId, ...intent } });
      await settle();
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
  // An item that moves to another group needs an alert that opens that group.
  assert.deepEqual(app.list(rows, [old, added, question('parent', 'q', 's')]), ids(form));
});

test('waiting items keep their alert and do not repeat it while workers reconnect after a restart', async () => {
  const app = await desktop();
  const live = [session('s', 'idle'), session('u', 'idle'), session('muted', 'idle')];
  app.list(live, []);
  const waiting = [question('s', 'q1'), complete('u', 'r1'), complete('muted', 'r1'), question('muted', 'q1'), decision('stored', 's'), decision('answered', 's'), answer('s', 'dismissed')];
  assert.deepEqual(app.list(live, waiting), ids(...waiting));
  app.restart();
  // No worker has reported yet. The daemon says which items still wait: not the
  // answered decision, the dismissed answer or the muted session's finished work.
  const muted = session('muted', 'unknown', { notifications_ignored: true });
  const unlisted = [question('s', 'q1'), complete('u', 'r1'), question('muted', 'q1')];
  assert.deepEqual(app.list([...away('s', 'u'), muted], [decision('stored', 's')], undefined, unlisted), []);
  assert.deepEqual(app.open(), ids(decision('stored', 's'), question('s', 'q1'), complete('u', 'r1'), question('muted', 'q1')));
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
    assert.deepEqual(app.list(away('parent', 'child'), [], [], waiting), []);
    const half = live.map(row => row.id === first ? row : session(row.id, 'unknown'));
    // The question is listed only once both its sessions report.
    const listed = first === 'parent' ? [complete('parent', 'r1')] : [];
    assert.deepEqual(app.list(half, listed, [], waiting.filter(item => !ids(...listed).includes(item.id))), []);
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
  const app = await desktop(9);
  const reconnecting = away('asked', 'parent', 'child', 'idle');
  assert.deepEqual(app.list(reconnecting, [decision('before', 'asked')]), []);
  // A session created later is not waiting for its first report, and a stored decision needs no worker.
  const rows = [...reconnecting, session('created', 'unknown')];
  const decisions = [decision('before', 'asked'), decision('new', 'asked')];
  assert.deepEqual(app.list(rows, decisions), ids(decision('new', 'asked')));
  app.restart();
  assert.deepEqual(app.list(rows, decisions), []);
  const half = [session('asked', 'needs_input'), session('parent', 'needs_input'), ...away('child'), session('idle', 'idle'), session('created', 'needs_input')];
  const [asked, waited] = [at(7, question('asked', 'q1')), at(8, question('parent', 'q1', 'child'))];
  const reported = [...decisions, asked, question('created', 'q1')];
  assert.deepEqual(app.list(half, reported), ids(question('created', 'q1')));
  const all = half.map(row => row.id === 'child' ? session('child', 'needs_input') : row);
  assert.deepEqual(app.list(all, [...reported, waited]), []);
  const news = [question('asked', 'q2'), question('parent', 'q2', 'child'), question('idle', 'q1')];
  assert.deepEqual(app.list(all, [...reported, waited, ...news]), ids(...news));
});

test('signing in again starts a new baseline', async () => {
  const app = await desktop();
  app.list([session('s', 'unknown'), session('t', 'idle')], []);
  app.signInAgain();
  const [waiting, other] = [at(1, question('s', 'q0')), at(2, question('t', 'q1'))];
  app.recorded(2);
  assert.deepEqual(app.list([session('s', 'needs_input'), session('t', 'unknown')], [waiting]), []);
  assert.deepEqual(app.list([session('s', 'needs_input'), session('t', 'needs_input')], [waiting, question('s', 'q1'), other]), ids(question('s', 'q1')));
});

test('buttons of an alert raised before a restart act on the item that still waits, once', async () => {
  const app = await desktop();
  const live = [session('d', 'idle'), session('m', 'idle')];
  app.list(live, []);
  const decisions = [decision('accept', 'd'), decision('note', 'd'), decision('drop', 'd')];
  app.list(live, [...decisions, complete('m', 'r1')]);
  app.restart();
  // The new daemon has the stored decisions, but no worker has reconnected.
  app.list(away('d', 'm'), decisions, undefined, [complete('m', 'r1')]);
  await app.press(decisions[0], { kind: 'accept', optionId: 'yes' });
  await app.press(decisions[1], { kind: 'reply', text: 'Later' });
  await app.press(decisions[2], { kind: 'dismiss-decision' });
  await app.press(complete('m', 'r1'), { kind: 'mute' });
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

test('a mute press on a current question is stale', async () => {
  const app = await desktop();
  const rows = [session('m', 'needs_input')];
  const form = question('m', 'q1');
  app.list(rows, []);
  app.list(rows, [form]);
  await app.press(form, { kind: 'mute' });
  assert.deepEqual(app.sent, []);
  assert.deepEqual(app.errors, ['This notification is no longer current.']);
});

test('buttons refuse an item that was answered or changed, even before the page draws the new list', async () => {
  const app = await desktop();
  const rows = [session('d', 'idle'), session('m', 'idle'), session('gone', 'idle')];
  app.list(rows, []);
  const [answered, changed] = [decision('answered', 'd'), decision('changed', 'd')];
  app.list(rows, [answered, changed, complete('m', 'r1'), complete('gone', 'r1')]);
  app.arrive(rows.slice(0, 2), [changed], [card(changed, 'no')]);
  await app.press(answered, { kind: 'accept', optionId: 'yes' });
  await app.press(changed, { kind: 'accept', optionId: 'yes' });
  await app.press(complete('m', 'r1'), { kind: 'mute' });
  await app.press(complete('gone', 'r1'), { kind: 'mute' });
  assert.deepEqual(app.sent, []);
  assert.deepEqual(app.errors, Array(4).fill('This notification is no longer current.'));
});

test('a waiting item keeps its one alert while its session is unreachable or failed', async () => {
  for (const attention of ['unreachable', 'failed']) {
    const app = await desktop();
    const live = [session('s', 'needs_input'), session('u', 'idle'), session('parent', 'needs_input'), session('child', 'needs_input', { notifications_ignored: true })];
    app.list(live, []);
    const waiting = [at(1, question('s', 'q1')), at(2, complete('u', 'r1')), at(3, question('parent', 'q1', 'child'))];
    assert.deepEqual(app.list(live, waiting), ids(...waiting));
    const lost = live.map(row => row.id === 'parent' ? row : session(row.id, attention));
    assert.deepEqual(app.list(lost, [], [], waiting), [], attention);
    assert.deepEqual(app.open(), ids(...waiting), attention);
    // The sessions return with the same items, and only a second question is new.
    const second = at(4, question('s', 'q2'));
    assert.deepEqual(app.list(live, [...waiting, second]), ids(second), attention);
  }
});

test('an item alerts after the app opens only if the daemon recorded it since', async () => {
  const app = await desktop(5);
  assert.deepEqual(app.list(away('s', 't', 'u'), []), []);
  // One question waited before the app opened; the other came before its session's first report.
  const [old, raised] = [at(4, question('s', 'old')), at(6, question('s', 'raised'))];
  assert.deepEqual(app.list([session('s', 'needs_input'), ...away('t', 'u')], [old, raised]), ids(raised));
  // A lifecycle operation reports the session, with nothing listed, before its worker returns.
  assert.deepEqual(app.list([session('s', 'needs_input'), session('t', 'working'), session('u', 'working')], [old, raised]), []);
  const finished = [at(3, question('t', 'q')), at(5, complete('u', 'r'))];
  const back = [session('s', 'needs_input'), session('t', 'needs_input'), session('u', 'idle')];
  assert.deepEqual(app.list(back, [old, raised, ...finished]), []);
  // The daemon lists an item before it records it.
  const unrecorded = question('t', 'q2');
  assert.deepEqual(app.list(back, [old, raised, ...finished, unrecorded]), ids(unrecorded));
  assert.deepEqual(app.list(back, [old, raised, ...finished, at(7, unrecorded)]), []);
});

test('a button pressed while the connection is down acts when it returns, on the item that still waits', async () => {
  const app = await desktop();
  const rows = [session('d', 'idle'), session('m', 'idle')];
  app.list(rows, []);
  const [accept, answered, remaining] = [decision('accept', 'd'), decision('answered', 'd'), complete('m', 'r1')];
  app.list(rows, [accept, answered, remaining]);
  app.disconnect();
  await app.press(accept, { kind: 'accept', optionId: 'yes' });
  await app.press(answered, { kind: 'dismiss-decision' });
  await app.press(remaining, { kind: 'mute' });
  assert.deepEqual([app.sent, app.errors], [[], []]);
  // The last list still shows the answered decision when the connection returns.
  await app.reconnect();
  assert.deepEqual([app.sent, app.errors, app.requested()], [[], [], 1]);
  app.list(rows, [accept, remaining]);
  await settle();
  assert.deepEqual(app.sent, [
    { action: 'respond-decision', session_id: 'd', decision_id: 'accept', kind: 'option', option_id: 'yes' },
    { action: 'set-session-notifications-ignored', session_id: 'm', ignored: true },
  ]);
  assert.deepEqual(app.errors, ['This notification is no longer current.']);
  app.disconnect();
  await app.reconnect();
  app.list(rows, [accept, remaining]);
  await settle();
  assert.deepEqual([app.sent.length, app.errors.length], [2, 1]);
});

test('an unlisted item this desktop never saw listed takes no place in the tray, and one it saw keeps its alert', async () => {
  // The app opens while six workers cannot be reached.
  const app = await desktop();
  const lost = ['a', 'b', 'c', 'd', 'e', 'f'].map(id => session(id, 'unreachable'));
  const forms = lost.map(row => question(row.id, 'q1'));
  assert.deepEqual(app.list(lost, [], [], forms), []);
  assert.deepEqual(app.open(), []);
  // A question this desktop alerted for stays open once its worker drops; the
  // ones it never saw still take no place.
  const shown = at(1, question('s', 'q1'));
  assert.deepEqual(app.list([...lost, session('s', 'needs_input')], [shown], [], forms), ids(shown));
  assert.deepEqual(app.list([...lost, session('s', 'unreachable')], [], [], [...forms, shown]), []);
  assert.deepEqual(app.open(), ids(shown));
});

test('a press made while away acts only on an item the daemon still says waits, though its worker cannot report it', async () => {
  const app = await desktop();
  const live = [session('u', 'idle'), session('w', 'idle')];
  app.list(live, []);
  const [settled, waiting] = [complete('u', 'r1'), complete('w', 'r1')];
  assert.deepEqual(app.list(live, [settled, waiting]), ids(settled, waiting));
  app.disconnect();
  await app.press(settled, { kind: 'mute' });
  await app.press(waiting, { kind: 'mute' });
  // Another client acknowledged one before both workers became unreachable.
  // The daemon lists neither, and says which one still waits.
  const lost = [session('u', 'unreachable'), session('w', 'unreachable')];
  await app.reconnect();
  app.list(lost, [], [], [waiting]);
  await settle();
  assert.deepEqual(app.sent, [{ action: 'set-session-notifications-ignored', session_id: 'w', ignored: true }]);
  assert.deepEqual(app.errors, ['This notification is no longer current.']);
  assert.deepEqual(app.open(), ids(waiting));
  // A press on the open alert of the settled item is stale too.
  await app.press(settled, { kind: 'mute' });
  assert.deepEqual([app.sent.length, app.errors.length], [1, 2]);
});

test('a button pressed after the connection returns waits for the first list, even one that changed nothing', async () => {
  const app = await desktop();
  const rows = [session('m', 'idle'), session('n', 'idle')];
  app.list(rows, []);
  const [cleared, remaining] = [complete('m', 'r1'), complete('n', 'r1')];
  app.list(rows, [cleared, remaining]);
  app.disconnect();
  await app.reconnect();
  // The first completion was cleared while disconnected, which the page has not heard yet.
  await app.press(cleared, { kind: 'mute' });
  await app.press(remaining, { kind: 'mute' });
  assert.deepEqual([app.sent, app.errors, app.requested()], [[], [], 1]);
  app.list(rows, [remaining]);
  await settle();
  const muted = { action: 'set-session-notifications-ignored', session_id: 'n', ignored: true };
  assert.deepEqual([app.sent, app.errors], [[muted], ['This notification is no longer current.']]);
  // Nothing changed this time, so only the list the press asks for arrives.
  app.disconnect();
  await app.reconnect();
  await app.press(remaining, { kind: 'mute' });
  assert.deepEqual([app.sent.length, app.requested()], [1, 2]);
  app.list(rows, [remaining]);
  await settle();
  // That list is current, so the next press needs no other.
  await app.press(remaining, { kind: 'mute' });
  assert.deepEqual([app.sent, app.errors.length, app.requested()], [[muted, muted, muted], 1, 2]);
});

test('a held button press does not depend on what the page has drawn', async () => {
  const app = await desktop();
  const rows = [session('m', 'idle'), session('n', 'idle')];
  app.list(rows, []);
  const [cleared, remaining] = [complete('m', 'r1'), complete('n', 'r1')];
  app.list(rows, [cleared, remaining]);
  app.reopen();
  await app.press(cleared, { kind: 'mute' });
  await app.press(remaining, { kind: 'mute' });
  assert.deepEqual([app.sent, app.errors, app.requested()], [[], [], 1]);
  // The list arrives, and the connection drops again at once and resumes with nothing new.
  app.arrive(rows, [remaining]);
  app.reopen();
  await settle();
  assert.deepEqual([app.sent, app.errors], [
    [{ action: 'set-session-notifications-ignored', session_id: 'n', ignored: true }], ['This notification is no longer current.'],
  ]);
});

test('signing out drops a held button press without a word', async () => {
  for (const drawn of [true, false]) {
    const app = await desktop();
    const rows = [session('d', 'idle')];
    app.list(rows, []);
    const late = decision('late', 'd');
    app.list(rows, [late]);
    app.disconnect();
    await app.press(late, { kind: 'accept', optionId: 'yes' });
    app.signInAgain(drawn);
    app.list(rows, [late]);
    await settle();
    assert.deepEqual([app.sent, app.errors], [[], []]);
  }
});
