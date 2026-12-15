import { common, createLowlight } from 'lowlight';
import dockerfile from 'highlight.js/lib/languages/dockerfile';
import type { Root, RootContent } from 'hast';
import type { DiffFile, DiffHunk } from './diff';

export interface Token { text: string; classes: string[] }
export type HighlightedFile = Token[][][];

const lowlight = createLowlight({ ...common, dockerfile });
const extensions: Record<string, string> = {
  go: 'go', rs: 'rust', sh: 'bash', bash: 'bash', zsh: 'bash', sql: 'sql',
  ts: 'typescript', tsx: 'typescript', js: 'javascript', jsx: 'javascript', mjs: 'javascript', cjs: 'javascript',
  py: 'python', java: 'java', c: 'c', h: 'c', cc: 'cpp', cpp: 'cpp', cxx: 'cpp', hpp: 'cpp',
  json: 'json', jsonc: 'json', yaml: 'yaml', yml: 'yaml', toml: 'ini', ini: 'ini', conf: 'ini',
  css: 'css', scss: 'scss', html: 'xml', xml: 'xml', svg: 'xml', md: 'markdown',
  rb: 'ruby', php: 'php', kt: 'kotlin', swift: 'swift', cs: 'csharp', lua: 'lua', pl: 'perl',
};
const filenames: Record<string, string> = {
  makefile: 'makefile', dockerfile: 'dockerfile', '.bashrc': 'bash', '.zshrc': 'bash', '.gitconfig': 'ini',
};

export function languageForPath(path: string): string | undefined {
  const name = path.split(/[\\/]/).pop()?.toLowerCase() ?? '';
  if (name.startsWith('dockerfile.') || name.endsWith('.dockerfile')) return 'dockerfile';
  if (Object.hasOwn(filenames, name)) return filenames[name];
  const extension = name.includes('.') ? name.split('.').pop() ?? '' : '';
  return Object.hasOwn(extensions, extension) ? extensions[extension] : undefined;
}

// Keep source text as text nodes. Split the syntax tree at newlines while
// retaining each nested scope, so multiline tokens can be drawn per diff row.
function tokenize(code: string, language: string): Token[][] {
  const lines: Token[][] = [[]];
  const walk = (node: Root | RootContent, classes: string[]) => {
    if (node.type === 'text') {
      const parts: string[] = node.value.split('\n');
      parts.forEach((part, i) => {
        if (i) lines.push([]);
        if (part) lines[lines.length - 1]!.push({ text: part, classes });
      });
    } else if ('children' in node) {
      const scope = node.type === 'element' && Array.isArray(node.properties.className) ? node.properties.className.map(String) : [];
      const next = [...classes, ...scope];
      for (const child of node.children) walk(child, next);
    }
  };
  walk(lowlight.highlight(language, code), []);
  return lines;
}

function highlightHunk(hunk: DiffHunk, oldLanguage: string | undefined, newLanguage: string | undefined): Token[][] {
  const old = hunk.lines.filter(line => line.kind === 'context' || line.kind === 'del');
  const next = hunk.lines.filter(line => line.kind === 'context' || line.kind === 'add');
  const oldTokens = oldLanguage ? tokenize(old.map(line => line.text).join('\n'), oldLanguage) : old.map(line => [{ text: line.text, classes: [] }]);
  const newTokens = newLanguage ? tokenize(next.map(line => line.text).join('\n'), newLanguage) : next.map(line => [{ text: line.text, classes: [] }]);
  let oldIndex = 0;
  let newIndex = 0;
  return hunk.lines.map(line => {
    if (line.kind === 'del') return oldTokens[oldIndex++] ?? [];
    if (line.kind === 'add') return newTokens[newIndex++] ?? [];
    if (line.kind === 'context') { oldIndex++; return newTokens[newIndex++] ?? []; }
    return [];
  });
}

export function highlightFile(file: DiffFile): HighlightedFile | null {
  if (file.status === 'binary') return null;
  const oldLanguage = languageForPath(file.oldPath ?? file.path);
  const newLanguage = languageForPath(file.path);
  if (!oldLanguage && !newLanguage) return null;
  return file.hunks.map(hunk => highlightHunk(hunk, oldLanguage, newLanguage));
}
