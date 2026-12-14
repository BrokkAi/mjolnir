import assert from 'node:assert/strict';
import { test } from 'node:test';
import { common } from 'lowlight';
import { parseUnifiedDiff } from '../src/app/diff.ts';
import { highlightFile, languageForPath } from '../src/app/diffHighlight.ts';

test('detects languages from decoded names, with a plain fallback', () => {
  for (const [name, expected] of [['a/b.go', 'go'], ['s/app.TSX', 'typescript'], ['s/x.jsx', 'javascript'], ['Dockerfile', 'dockerfile'], ['Dockerfile.dev', 'dockerfile'], ['build.Dockerfile', 'dockerfile'], ['résumé.toml', 'ini'], ['path/z.unknown', undefined], ['go', undefined], ['constructor', undefined], ['file.constructor', undefined], ['toString', undefined], ['file.__proto__', undefined]]) {
    assert.equal(languageForPath(name!), expected);
  }
});

test('preserves original text and separate multiline state for old and new sides', () => {
  const [file] = parseUnifiedDiff(`diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -1,3 +1,3 @@
-/* old
+const s = "<script>"
 context
-*/
+return 42
`);
  const tokens = highlightFile(file!)!;
  const lines = file!.hunks[0]!.lines;
  assert.deepEqual(tokens[0]!.map(row => row.map(token => token.text).join('')), lines.map(line => line.text));
  assert.ok(tokens[0]![0]!.some(token => token.classes.includes('hljs-comment')));
  assert.ok(tokens[0]![2]!.every(token => !token.classes.includes('hljs-comment')));
  assert.ok(tokens[0]![3]!.some(token => token.classes.includes('hljs-comment')));
  assert.ok(tokens[0]![4]!.some(token => token.classes.includes('hljs-keyword')));
});

test('unknown and binary files fall back to plain text', () => {
  const [unknown] = parseUnifiedDiff('diff --git a/x.odd b/x.odd\n--- a/x.odd\n+++ b/x.odd\n@@ -1 +1 @@\n-a\n+b\n');
  assert.equal(highlightFile(unknown!), null);
  const [binary] = parseUnifiedDiff('diff --git a/x.go b/x.go\nBinary files a/x.go and b/x.go differ\n');
  assert.equal(highlightFile(binary!), null);
});

test('rename chooses each side language and preserves decoded path text', () => {
  const [file] = parseUnifiedDiff(`diff --git "a/caf\\303\\251.go" "b/caf\\303\\251.py"
similarity index 50%
rename from "caf\\303\\251.go"
rename to "caf\\303\\251.py"
--- "a/caf\\303\\251.go"
+++ "b/caf\\303\\251.py"
@@ -1 +1 @@
-func main() {}
+def main():
`);
  assert.equal(file!.oldPath, 'café.go');
  assert.equal(file!.path, 'café.py');
  const tokens = highlightFile(file!)![0]!;
  assert.ok(tokens[0]!.some(token => token.text === 'func' && token.classes.includes('hljs-keyword')));
  assert.ok(tokens[1]!.some(token => token.text === 'def' && token.classes.includes('hljs-keyword')));
});


test('every mapped language has a registered grammar', () => {
  const names = [
    'a.go', 'a.rs', 'a.sh', 'a.bash', 'a.zsh', 'a.sql', 'a.ts', 'a.tsx', 'a.js', 'a.jsx', 'a.mjs', 'a.cjs',
    'a.py', 'a.java', 'a.c', 'a.h', 'a.cc', 'a.cpp', 'a.cxx', 'a.hpp', 'a.json', 'a.jsonc', 'a.yaml', 'a.yml',
    'a.toml', 'a.ini', 'a.conf', 'a.css', 'a.scss', 'a.html', 'a.xml', 'a.svg', 'a.md', 'a.rb', 'a.php',
    'a.kt', 'a.swift', 'a.cs', 'a.lua', 'a.pl', 'Makefile', 'Dockerfile', '.bashrc', '.zshrc', '.gitconfig',
  ];
  for (const name of names) {
    const language = languageForPath(name);
    assert.ok(language && (language === 'dockerfile' || Object.hasOwn(common, language)), `${name}: ${language}`);
  }
});

test('Dockerfile instructions use Dockerfile grammar', () => {
  const [file] = parseUnifiedDiff(`diff --git a/Dockerfile b/Dockerfile
--- a/Dockerfile
+++ b/Dockerfile
@@ -0,0 +1,3 @@
+FROM alpine
+COPY src /app
+RUN echo hello
`);
  const rows = highlightFile(file!)![0]!;
  for (const [index, instruction] of ['FROM', 'COPY', 'RUN'].entries()) {
    assert.ok(rows[index]!.some(token => token.text === instruction && token.classes.includes('hljs-keyword')), instruction);
  }
});
