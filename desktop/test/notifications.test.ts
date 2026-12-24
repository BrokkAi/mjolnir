import { EventEmitter } from 'node:events';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { NotificationManager, type NotificationIntent, type NotificationOffer, type AttentionContext } from '../electron/notifications.ts';
import type { DeepLinkTarget } from '../electron/deeplink.ts';
import type { NotificationConstructorOptions } from 'electron';

class FakeNotification extends EventEmitter {
  static instances: FakeNotification[] = [];
  static history: { id: string }[] = [];
  static removed: string[] = [];
  static isSupported() { return true; }
  static async getHistory() { return this.history; }
  static remove(ids: string | string[]) { this.removed.push(...(Array.isArray(ids) ? ids : [ids])); }
  closed = false;
  readonly options: NotificationConstructorOptions;
  constructor(options: NotificationConstructorOptions) {
    super();
    this.options = options;
    FakeNotification.instances.push(this);
  }
  show() {}
  close() { this.closed = true; this.emit('close', { reason: 'applicationHidden' }); }
}

const labels = () => ({ urgentDecisions: 'Urgent', readyForInput: 'Ready', completedSessions: 'Completed', acceptRecommendation: 'Accept', dismiss: 'Dismiss', dismissFailure: 'Dismiss failure', muteSession: 'Mute', reply: 'Reply' });
const offer: NotificationOffer = {
  context: { connectionId: 'daemon-a', epoch: 'epoch-a' }, target: { kind: 'priority', tab: 'notifications', decisionId: 'd1' }, category: 'decision',
  title: 'Title', body: 'Body', silent: true, sessionId: 's1', canMute: true,
  decision: { decisionId: 'd1', recommendedOptionId: 'o1', canReply: true, canDismiss: true },
};

async function setup(platform: NodeJS.Platform = 'win32') {
  FakeNotification.instances = [];
  FakeNotification.history = [];
  FakeNotification.removed = [];
  const opened: [string, DeepLinkTarget][] = [];
  const actions: [AttentionContext, NotificationIntent][] = [];
  const errors: string[] = [];
  const manager = await NotificationManager.create(FakeNotification as unknown as Parameters<typeof NotificationManager.create>[0], platform, labels, {
    onOpen: (connectionId, target) => opened.push([connectionId, target]),
    onAction: (context, intent) => actions.push([context, intent]),
    onError: error => errors.push(error),
  });
  return { manager, opened, actions, errors };
}

test('replacement invalidates old events while preserving the creation connection', async () => {
  const { manager, opened, actions } = await setup();
  manager.offer(offer);
  const first = FakeNotification.instances[0];
  manager.offer({ ...offer, body: 'new' });
  const second = FakeNotification.instances[1];
  assert.equal(first.closed, true);
  assert.notEqual(first.options.id, second.options.id);
  first.emit('click');
  first.emit('action', { actionIndex: 0 });
  second.emit('close', { reason: 'timedOut' });
  second.emit('click');
  second.emit('action', { actionIndex: 0 });
  second.emit('reply', { reply: 'Yes' });
  assert.deepEqual(opened, [['daemon-a', offer.target]]);
  assert.deepEqual(actions, [[offer.context, { kind: 'accept', sessionId: 's1', decisionId: 'd1', optionId: 'o1' }]]);
  second.emit('click');
  assert.equal(opened.length, 2);
  manager.clearConnection('daemon-a');
  second.emit('click');
  second.emit('reply', { reply: 'late' });
  assert.equal(opened.length, 2);
  assert.equal(actions.length, 1);
  assert.equal(second.closed, true);
});

test('a replacement that the focused app does not show still retires the outdated alert, and only that one', async () => {
  const { manager, opened, actions } = await setup();
  const session: NotificationOffer = { ...offer, target: { kind: 'session', sessionId: 's1' }, category: 'ready', decision: undefined };
  const elsewhere = { ...session, context: { connectionId: 'daemon-b', epoch: 'epoch-b' } };
  for (const shown of [session, offer, elsewhere]) manager.offer(shown);
  const [outdated, ...others] = FakeNotification.instances;
  manager.offer({ ...session, body: 'new' }, false);
  assert.equal(FakeNotification.instances.length, 3);
  assert.equal(outdated.closed, true);
  outdated.emit('click');
  outdated.emit('action', { actionIndex: 0 });
  assert.deepEqual([opened, actions], [[], []]);
  for (const other of others) {
    assert.equal(other.closed, false);
    other.emit('click');
  }
  assert.equal(opened.length, 2);
});

test('separates connections and maps only offered actions', async () => {
  const { manager, actions } = await setup('linux');
  manager.offer({ ...offer, context: { connectionId: 'daemon-b', epoch: 'epoch-b' }, decision: { decisionId: 'd1', canReply: true, canDismiss: false } });
  manager.offer({ ...offer, decision: undefined, failure: { generation: 42, state: 'error' }, category: 'ready' });
  const [other, session] = FakeNotification.instances;
  assert.notEqual(other.options.id, session.options.id);
  assert.equal(other.options.hasReply, false);
  assert.deepEqual(other.options.actions, [{ type: 'button', text: 'Mute' }]);
  assert.equal(session.options.groupTitle, 'Ready');
  assert.deepEqual(session.options.actions, [{ type: 'button', text: 'Dismiss failure' }, { type: 'button', text: 'Mute' }]);
  session.emit('action', { actionIndex: 0 });
  session.emit('action', { actionIndex: 100 });
  other.emit('action', { actionIndex: 0 });
  assert.deepEqual(actions, [[offer.context, { kind: 'dismiss-failure', sessionId: 's1', failure: { generation: 42, state: 'error' } }], [{ connectionId: 'daemon-b', epoch: 'epoch-b' }, { kind: 'mute', sessionId: 's1' }]]);
  manager.clearConnection('daemon-a');
  assert.equal(other.closed, false);
  manager.dispose();
  assert.equal(other.closed, true);
});

test('macOS limits buttons with reply and cleans only owned history on startup', async () => {
  FakeNotification.instances = [];
  FakeNotification.history = [{ id: 'mj2-123456789abc' }, { id: 'other' }];
  FakeNotification.removed = [];
  const manager = await NotificationManager.create(FakeNotification as unknown as Parameters<typeof NotificationManager.create>[0], 'darwin', labels, { onOpen() {}, onAction() {}, onError() {} });
  assert.deepEqual(FakeNotification.removed, ['mj2-123456789abc']);
  manager.offer(offer);
  assert.equal(FakeNotification.instances[0].options.actions?.length, 1);
  assert.equal(FakeNotification.instances[0].options.hasReply, true);
});

test('failed notification reports failure and cannot deliver stale events', async () => {
  const { manager, opened, errors } = await setup();
  manager.offer(offer);
  const native = FakeNotification.instances[0];
  native.emit('failed', {}, 'delivery failed');
  native.emit('click');
  assert.deepEqual(errors, ['delivery failed']);
  assert.deepEqual(opened, []);
});


test('reply carries the offered epoch, and dispatch is one-shot', async () => {
  const { manager, actions, opened } = await setup();
  const context = { connectionId: 'daemon-a', epoch: 'epoch-1' };
  manager.offer({ ...offer, context });
  const native = FakeNotification.instances[0];
  context.epoch = 'changed';
  native.emit('reply', { reply: '   ' });
  native.emit('reply', { reply: 'Yes' });
  native.emit('reply', { reply: 'Again' });
  native.emit('action', { actionIndex: 0 });
  native.emit('click');
  assert.deepEqual(actions, [[{ connectionId: 'daemon-a', epoch: 'epoch-1' }, { kind: 'reply', sessionId: 's1', decisionId: 'd1', text: 'Yes' }]]);
  assert.deepEqual(opened, [['daemon-a', offer.target]]);
});

test('failure dismissal retains the identity offered when the toast was created', async () => {
  const { manager, actions } = await setup();
  const failure = { generation: 42, state: 'error' };
  manager.offer({ ...offer, decision: undefined, failure });
  failure.generation = 99;
  FakeNotification.instances[0].emit('action', { actionIndex: 0 });
  assert.deepEqual(actions, [[offer.context, { kind: 'dismiss-failure', sessionId: 's1', failure: { generation: 42, state: 'error' } }]]);
});

test('resolved notices retire only for the daemon whose attention changed', async () => {
  const { manager, opened } = await setup();
  manager.offer(offer);
  manager.offer({ ...offer, context: { connectionId: 'other', epoch: 'b' } });
  const [original, other] = FakeNotification.instances;
  manager.retain('daemon-a', [{ sessionId: 's1', decisionId: 'd1', label: 'still here' }]);
  assert.equal(original.closed, false);
  manager.retain('daemon-a', [{ sessionId: 's1', label: 'session only' }]);
  assert.equal(original.closed, true);
  original.emit('click');
  assert.equal(other.closed, false);
  other.emit('click');
  assert.deepEqual(opened, [['other', offer.target]]);
});
