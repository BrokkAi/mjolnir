import assert from 'node:assert/strict';
import { test } from 'node:test';
import { parseUnifiedDiff } from '../src/app/diff.ts';

// Real `git diff` output: a modified file whose last line lost its newline,
// a new file, a deletion, a rename with a quoted non-ASCII path, and a binary.
const DIFF = `diff --git a/stats.py b/stats.py
index cbc9a4f..a8c1b3f 100644
--- a/stats.py
+++ b/stats.py
@@ -1,2 +1,4 @@
 def mean(xs):
-    return sum(xs) / len(xs)
+    total = sum(xs)
+    return total / len(xs)
+# --- not a header
\\ No newline at end of file
diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..ce01362
--- /dev/null
+++ b/new.txt
@@ -0,0 +1 @@
+hello
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index ce01362..0000000
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-hello
diff --git "a/caf\\303\\251 one.md" "b/caf\\303\\251 two.md"
similarity index 100%
rename from "caf\\303\\251 one.md"
rename to "caf\\303\\251 two.md"
diff --git a/logo.png b/logo.png
index 1111111..2222222 100644
Binary files a/logo.png and b/logo.png differ
`;

test('splits a git diff into files with numbered lines', () => {
  const files = parseUnifiedDiff(DIFF);
  assert.deepEqual(
    files.map(file => [file.path, file.status, file.additions, file.deletions]),
    [
      ['stats.py', 'modified', 3, 1],
      ['new.txt', 'added', 1, 0],
      ['gone.txt', 'deleted', 0, 1],
      ['café two.md', 'renamed', 0, 0],
      ['logo.png', 'binary', 0, 0],
    ],
  );
  assert.equal(files[3]!.oldPath, 'café one.md');
  const lines = files[0]!.hunks[0]!.lines;
  assert.deepEqual(
    lines.map(line => [line.kind, line.oldLine, line.newLine]),
    [
      ['context', 1, 1],
      ['del', 2, null],
      ['add', null, 2],
      ['add', null, 3],
      // An added line that begins "--- " inside a hunk is content, not a file header.
      ['add', null, 4],
      ['note', null, null],
    ],
  );
  assert.equal(lines[4]!.text, '# --- not a header');
});

test('keeps the entire change when git diff reports only a chmod', () => {
  const [file] = parseUnifiedDiff(`diff --git a/run b/run
old mode 100644
new mode 100755
`);
  assert.deepEqual(file?.modes, ['old mode 100644', 'new mode 100755']);
});
