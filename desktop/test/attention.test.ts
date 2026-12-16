import assert from 'node:assert/strict';
import { test } from 'node:test';
import { build } from 'esbuild';
import { fileURLToPath } from 'node:url';

// Bundle the desktop model with the same aliases as the renderer, so the test
// exercises the real attention and tree projection used by the sidebar.
test('daemon needs-input attention stays a question and lifts the parent', async () => {
  const result = await build({
    entryPoints: [fileURLToPath(new URL('../src/app/model.ts', import.meta.url))],
    tsconfig: fileURLToPath(new URL('../tsconfig.json', import.meta.url)),
    bundle: true, write: false, platform: 'node', format: 'esm',
    plugins: [{ name: 'renderer-boundaries', setup(build) {
      build.onResolve({ filter: /^@\// }, args => ({ path: args.path, namespace: 'stub' }));
      build.onLoad({ filter: /.*/, namespace: 'stub' }, args => ({
        contents: args.path.endsWith('/selectors')
          ? 'export const countsDecisionCard = (card, row) => !!row && card.status === "open" && !card.hidden_in_priority;'
          : args.path.endsWith('/l10n')
            ? 'export const t = x => x; export const tf = x => x;'
            : 'export const sessionActivityLabel = () => "";',
        loader: 'js',
      }));
    } }],
  });
  const model = await import(`data:text/javascript;base64,${Buffer.from(result.outputFiles[0].contents).toString('base64')}`);
  const parent = { id: 'parent', attention: 'working', created_at: '2026-01-01T00:00:00Z' };
  const child = { id: 'child', subagent_parent_id: 'parent', attention: 'needs_input', created_at: '2026-01-01T00:00:01Z' };
  const suspended = { id: 'suspended', lifecycle: 'suspended', attention: 'needs_input', created_at: '2026-01-01T00:00:02Z' };
  assert.equal(model.effectiveAttention(child, new Map([['child', 1]])), 'needs_input');
  assert.equal(model.effectiveAttention(suspended, new Map([['suspended', 1]])), 'needs_input');
  assert.equal(model.buildTree({ parent, child }).treeAttention(parent), 'needs_input');

  for (const suspending of [
    { id: 'closing', lifecycle: 'suspending', attention: 'working', created_at: '2026-01-01T00:00:03Z' },
    { id: 'operation', lifecycle: 'live', attention: 'working', operation: { kind: 'suspend' }, created_at: '2026-01-01T00:00:03Z' },
    { id: 'transition', lifecycle: 'live', attention: 'working', verdict: { transition: 'suspending' }, created_at: '2026-01-01T00:00:03Z' },
  ]) {
    assert.equal(model.isSuspending(suspending), true);
    assert.equal(model.effectiveAttention(suspending), 'inactive');
    assert.deepEqual(model.displayAttention(suspending), { attention: 'inactive', label: 'Suspending' });
  }
  const pendingSuspending = { id: 'pending-suspending', lifecycle: 'suspending', attention: 'needs_input', created_at: '2026-01-01T00:00:04Z' };
  assert.equal(model.effectiveAttention(pendingSuspending), 'needs_input');
  assert.deepEqual(model.displayAttention(pendingSuspending), { attention: 'needs_input' });
  const quietParent = { id: 'quiet', attention: 'idle', created_at: '2026-01-01T00:00:04Z' };
  const suspendingChild = { id: 'closing-child', subagent_parent_id: 'quiet', lifecycle: 'suspending', attention: 'working', created_at: '2026-01-01T00:00:05Z' };
  assert.equal(model.buildTree({ quiet: quietParent, 'closing-child': suspendingChild }).treeAttention(quietParent), 'idle');
});

test('AFK lists the Decisions sessions once in inbox order, including skipped cards', async () => {
  const result = await build({
    entryPoints: [fileURLToPath(new URL('../src/app/decisionInbox.ts', import.meta.url))],
    tsconfig: fileURLToPath(new URL('../tsconfig.json', import.meta.url)),
    bundle: true, write: false, platform: 'node', format: 'esm',
    plugins: [{ name: "catalog", setup(build) {
      build.onResolve({ filter: /\/l10n$/ }, () => ({ path: "catalog", namespace: "stub" }));
      build.onLoad({ filter: /.*/, namespace: "stub" }, () => ({ contents: "export let activeLocale, t, tc, tn;" }));
    } }],
  });
  const { decisionInbox } = await import(`data:text/javascript;base64,${Buffer.from(result.outputFiles[0].contents).toString('base64')}`);
  const rows = {
    work: { id: 'work', verdict: { work_complete: { episode_id: 'ep', idle_since_ms: 100 } } },
    parent: { id: 'parent', attention: 'needs_input' },
    important: { id: 'important', attention: 'important' },
    review: { id: 'review', notifications_ignored: true },
    muted: { id: 'muted', notifications_ignored: true },
    paused: { id: 'paused', lifecycle: 'suspended' },
    live: { id: 'live', notification_card: { has_decision_form: true, since_ms: 2 } },
    native: { id: 'native', notification_card: { badge: 'needs_input', form: { source: 'native', raised_at_ms: 3 } } },
  };
  const cards = ['review', 'paused', 'muted', 'review'].map((session_id, i) => ({
    session_id, decision_id: String(i), status: 'open', created_at_ms: 5 + i,
    kind: session_id === 'review' ? 'review_checkin' : 'standard', hidden_in_priority: session_id === 'muted',
  }));
  const { waiting, count } = decisionInbox(rows, cards, {}, ['decision:1', 'decision:3']);
  assert.equal(count, 6);
  assert.deepEqual(waiting, [rows.review, rows.native, rows.live, rows.work, rows.paused]);
});
