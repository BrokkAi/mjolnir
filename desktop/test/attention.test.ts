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
});
