// For the tests of workflows: the shell of one named step, as the workflow
// ships it. Running that shell against a fixture verifies what the step does
// rather than maintaining a second copy of it in the test.
import assert from 'node:assert/strict';

export function runStep(workflow, name) {
  const rest = workflow.split(`      - name: ${name}\n`)[1];
  assert.ok(rest, `missing step ${name}`);
  const body = rest.split('        run: |\n')[1];
  assert.ok(body, `missing shell for ${name}`);
  const lines = [];
  for (const line of body.split('\n')) {
    if (line && !line.startsWith('          ')) break;
    lines.push(line.slice(10));
  }
  return lines.join('\n');
}
