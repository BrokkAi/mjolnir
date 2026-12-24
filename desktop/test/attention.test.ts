import assert from 'node:assert/strict';
import { test } from 'node:test';
import { build } from 'esbuild';
import { fileURLToPath } from 'node:url';

async function bundle(module: string) {
  const result = await build({
    entryPoints: [fileURLToPath(new URL('../src/app/' + module, import.meta.url))],
    tsconfig: fileURLToPath(new URL('../tsconfig.json', import.meta.url)),
    bundle: true, write: false, platform: 'node', format: 'esm',
    plugins: [{ name: 'renderer-boundaries', setup(build) {
      build.onResolve({ filter: /\/(l10n|SessionCard)$/ }, args => ({ path: args.path, namespace: 'stub' }));
      build.onLoad({ filter: /.*/, namespace: 'stub' }, args => ({
        contents: args.path.endsWith('/l10n')
          ? 'export const t = x => x; export const tc = (_, x) => x; export const tf = t, tn = tc, activeLocale = () => "en";'
          : 'export const sessionActivityLabel = () => "activity label";',
        loader: 'js',
      }));
    } }],
  });
  return import(`data:text/javascript;base64,${Buffer.from(result.outputFiles[0].contents).toString('base64')}`);
}

test('daemon needs-input attention stays a question and lifts the parent', async () => {
  const model = await bundle('model.ts');
  const parent = { verdict: {}, id: 'parent', attention: 'working', created_at: '2026-01-01T00:00:00Z' };
  const child = { verdict: {}, id: 'child', subagent_parent_id: 'parent', attention: 'needs_input', created_at: '2026-01-01T00:00:01Z' };
  const suspended = { verdict: {}, id: 'suspended', lifecycle: 'suspended', attention: 'needs_input', created_at: '2026-01-01T00:00:02Z' };
  assert.equal(model.effectiveAttention(child), 'needs_input');
  assert.equal(model.effectiveAttention(suspended), 'needs_input');
  assert.equal(model.buildTree({ parent, child }).treeAttention(parent), 'needs_input');

  const suspending = { lifecycle: 'suspending', attention: 'working', verdict: { transition: 'suspending' } };
  assert.equal(model.effectiveAttention(suspending), 'inactive');
  assert.deepEqual(model.displayAttention(suspending), { attention: 'inactive', label: 'Suspending' });
  const destroying = { ...suspending, verdict: { transition: 'destroying' } };
  assert.deepEqual(model.displayAttention(destroying), { attention: 'working' });
  const pendingSuspending = { ...suspending, attention: 'needs_input' };
  assert.equal(model.effectiveAttention(pendingSuspending), 'needs_input');
  assert.deepEqual(model.displayAttention(pendingSuspending), { attention: 'needs_input' });
  const quietParent = { verdict: {}, id: 'quiet', attention: 'idle', created_at: '2026-01-01T00:00:04Z' };
  assert.equal(model.snippet({
    ...quietParent, lifecycle: 'live', verdict: { waiting_for: 'CI results' }, preview: ['previous reply'],
    question_message: 'q1', notification_card: { entries: [{ message: { found: 'r1' } }] },
  }), 'activity label');
  const suspendingChild = { ...suspending, id: 'closing-child', subagent_parent_id: 'quiet' };
  assert.equal(model.buildTree({ quiet: quietParent, 'closing-child': suspendingChild }).treeAttention(quietParent), 'idle');
});

const inbox = bundle('decisionInbox.ts');

test('Priority inbox and AFK include pending Answers from the daemon projection', async () => {
  const { decisionInbox } = await inbox;
  const rows = {
    decision: { id: 'decision', title: 'Decision session' },
    answer: { id: 'answer', title: 'Answer session' },
  };
  const decisions = {
    incarnation: 'one', revision: 4, count: 2,
    waiting_session_ids: ['decision', 'answer'],
    items: [
      { id: 'decision:d', session_id: 'decision', kind: 'decision', decision_id: 'd', created_at_ms: 10, actions: { skip: true } },
      { id: 'reply:answer:r1', session_id: 'answer', kind: 'follow_up', reasons: ['answer'], created_at_ms: 20,
        message: { message_id: 'r1', revision: 1 }, actions: { quick_reply: true, dismiss: true } },
    ],
  };
  const { waiting, count } = decisionInbox(decisions, rows);
  assert.equal(count, 2);
  assert.deepEqual(waiting, [rows.decision, rows.answer]);
  assert.equal(decisions.items.filter(item => item.kind === 'follow_up' && item.reasons?.includes('answer')).length, 1);
  const pendingAnswer = decisionInbox(decisions, rows, { 'reply:answer:r1|dismiss': { incarnation: 'one', status: 'in_flight' } });
  assert.equal(pendingAnswer.count, 1);
  assert.deepEqual(pendingAnswer.waiting, [rows.decision]);
  const pendingBoth = decisionInbox(decisions, rows, {
    'decision:d|dismiss': { incarnation: 'one', status: 'settled', notifications_revision: 5, activity_revision: 5 },
    'reply:answer:r1|dismiss': { incarnation: 'one', status: 'in_flight' },
  });
  assert.equal(pendingBoth.count, 0);
  assert.deepEqual(pendingBoth.waiting, []);
});


test('Send and Next includes live failures only after visible Decisions', async () => {
  const { decisionInbox, sendAndNextTargets, resolveSendAndNext, isPriorityProjectionMissing } = await inbox;
  const empty = { incarnation: 'one', revision: 1, items: [], count: 0, waiting_session_ids: [] };
  const failure = (id: string, overrides: any = {}) => ({
    id, title: id, attention: 'failed', notifications_ignored: false,
    updated_at: '2026-01-01T00:00:00Z', last_activity_at_ms: 100,
    ...overrides,
    verdict: { needs_person: true, ...(overrides.verdict ?? {}) },
  });
  const b = failure('b');
  assert.equal(decisionInbox(empty, { b }, {}).count, 0);
  assert.deepEqual(sendAndNextTargets(empty, { b }, {}, 'a'), [{ kind: 'session', row: b }]);
  for (const excluded of [
    failure('b', { notifications_ignored: true }),
    failure('b', { archived: true }),
    failure('b', { attention: 'idle' }),
    failure('b', { verdict: { needs_person: false } }),
  ]) {
    assert.deepEqual(sendAndNextTargets(empty, { b: excluded }, {}, 'a'), []);
  }
  assert.deepEqual(sendAndNextTargets(empty, { a: failure('a') }, {}, 'a'), []);
  const older = failure('older', { last_activity_at_ms: 100 });
  const newer = failure('newer', { attention: 'unreachable', last_activity_at_ms: 200 });
  assert.deepEqual(sendAndNextTargets(empty, { older, newer }, {}, 'a').map((target: any) => target.kind === 'session' ? target.row.id : target.decisionId), ['newer', 'older']);
  const decision = failure('decision', { last_activity_at_ms: 50 });
  const failed = failure('failed', { last_activity_at_ms: 300 });
  const withDecision = {
    ...empty, count: 1, waiting_session_ids: ['decision'],
    items: [{ id: 'decision:d', session_id: 'decision', kind: 'decision', decision_id: 'd', created_at_ms: 1, actions: {} }],
  };
  const targets = sendAndNextTargets(withDecision, { decision, failed }, {}, 'a');
  assert.deepEqual(targets, [
    { kind: 'decision', decisionId: 'd', sessionId: 'decision' },
    { kind: 'session', row: failed },
  ]);
  // A question grouped under the current session still needs an answer in its holder.
  const question = { id: 'form', session_id: 'a', kind: 'form', form: { holder: 'b' } };
  const holder = { id: 'b', attention: 'needs_input' };
  assert.deepEqual(sendAndNextTargets({ ...empty, items: [question] }, { b: holder }, {}, 'a'), [{ kind: 'session', row: holder }]);
  assert.equal(isPriorityProjectionMissing('signed_in', {}), true);
  assert.equal(isPriorityProjectionMissing('signed_in', null), false);
  assert.equal(isPriorityProjectionMissing('checking', {}), false);
  assert.equal(isPriorityProjectionMissing('signed_in', { priority_notifications: empty }), false);
  assert.deepEqual(resolveSendAndNext('signed_in', {}, { b: failure('b') }, {}, 'a'), { supported: false, targets: [] });
  assert.deepEqual(resolveSendAndNext('signed_in', { priority_notifications: empty }, { b }, {}, 'a'), { supported: true, targets: [{ kind: 'session', row: b }] });
});
