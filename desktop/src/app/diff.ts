// A unified diff, as `git diff` prints it, split into files, hunks and
// numbered lines so the panel can show line numbers and fold files.

interface DiffLine {
  kind: 'context' | 'add' | 'del' | 'note';
  text: string;
  oldLine: number | null;
  newLine: number | null;
}

export interface DiffHunk {
  header: string;
  lines: DiffLine[];
}

export interface DiffFile {
  path: string;
  /** Set when the file was renamed. */
  oldPath: string | null;
  status: 'modified' | 'added' | 'deleted' | 'renamed' | 'binary';
  additions: number;
  deletions: number;
  modes: string[];
  hunks: DiffHunk[];
}

const HUNK = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/;

/**
 * Git quotes a path that has spaces, quotes or non-ASCII bytes, writing the
 * bytes as C escapes ("caf\303\251.md"). Decode those back to the real name.
 */
function unquote(path: string): string {
  if (!(path.startsWith('"') && path.endsWith('"') && path.length >= 2)) return path;
  const bytes: number[] = [];
  const inner = path.slice(1, -1);
  const simple: Record<string, number> = { n: 10, t: 9, r: 13, '"': 34, '\\': 92, a: 7, b: 8, f: 12, v: 11 };
  for (let i = 0; i < inner.length; i++) {
    const char = inner[i]!;
    if (char !== '\\') {
      bytes.push(...new TextEncoder().encode(char));
      continue;
    }
    const octal = /^[0-7]{1,3}/.exec(inner.slice(i + 1));
    if (octal) {
      bytes.push(parseInt(octal[0], 8));
      i += octal[0].length;
    } else {
      const next = inner[++i] ?? '\\';
      bytes.push(simple[next] ?? next.charCodeAt(0));
    }
  }
  return new TextDecoder().decode(new Uint8Array(bytes));
}

function stripSide(path: string): string | null {
  const clean = unquote(path.trim());
  if (clean === '/dev/null') return null;
  return clean.replace(/^[ab]\//, '');
}

/** The new path named by a "diff --git" line, whose two paths may each be quoted. */
function headerPath(rest: string): string {
  if (rest.startsWith('"')) {
    const second = rest.indexOf('" "');
    if (second >= 0) return stripSide(rest.slice(second + 2)) ?? '';
    const bare = rest.lastIndexOf(' b/');
    return bare >= 0 ? rest.slice(bare + 3) : unquote(rest);
  }
  const quoted = rest.indexOf(' "b/');
  if (quoted >= 0) return stripSide(rest.slice(quoted + 1)) ?? '';
  const middle = rest.indexOf(' b/');
  return middle >= 0 ? rest.slice(middle + 3) : rest;
}

export function parseUnifiedDiff(text: string): DiffFile[] {
  const files: DiffFile[] = [];
  let file: DiffFile | null = null;
  let hunk: DiffHunk | null = null;
  let oldLine = 0;
  let newLine = 0;

  const begin = (path: string): DiffFile => {
    const next: DiffFile = { path, oldPath: null, status: 'modified', additions: 0, deletions: 0, modes: [], hunks: [] };
    files.push(next);
    hunk = null;
    return next;
  };

  for (const line of text.split('\n')) {
    if (line.startsWith('diff --git ')) {
      file = begin(headerPath(line.slice('diff --git '.length)));
      continue;
    }
    if (!hunk || !file) {
      if (line.startsWith('--- ')) {
        const from = stripSide(line.slice(4));
        if (!file) file = begin(from ?? '');
        if (from === null) file.status = 'added';
        continue;
      }
      if (line.startsWith('+++ ') && file) {
        const to = stripSide(line.slice(4));
        if (to === null) file.status = 'deleted';
        else file.path = to;
        continue;
      }
      if (file && line.startsWith('rename from ')) {
        file.oldPath = unquote(line.slice('rename from '.length));
        file.status = 'renamed';
        continue;
      }
      if (file && line.startsWith('rename to ')) {
        file.path = unquote(line.slice('rename to '.length));
        continue;
      }
      if (file && /^(old|new|new file|deleted file) mode /.test(line)) {
        file.modes.push(line);
        if (line.startsWith('new file ')) file.status = 'added';
        if (line.startsWith('deleted file ')) file.status = 'deleted';
        continue;
      }
      if (file && (line.startsWith('Binary files ') || line.startsWith('GIT binary patch'))) {
        file.status = 'binary';
        continue;
      }
    }
    const header = HUNK.exec(line);
    if (header && file) {
      oldLine = Number(header[1]);
      newLine = Number(header[2]);
      hunk = { header: line, lines: [] };
      file.hunks.push(hunk);
      continue;
    }
    if (!hunk || !file) continue;
    if (line.startsWith('+')) {
      hunk.lines.push({ kind: 'add', text: line.slice(1), oldLine: null, newLine: newLine++ });
      file.additions++;
    } else if (line.startsWith('-')) {
      hunk.lines.push({ kind: 'del', text: line.slice(1), oldLine: oldLine++, newLine: null });
      file.deletions++;
    } else if (line.startsWith('\\')) {
      hunk.lines.push({ kind: 'note', text: line.slice(2), oldLine: null, newLine: null });
    } else if (line.startsWith(' ')) {
      hunk.lines.push({ kind: 'context', text: line.slice(1), oldLine: oldLine++, newLine: newLine++ });
    }
    // Anything else between hunks (the trailing empty string of the split,
    // or git's "index" line of the next file) is not part of the hunk.
  }
  return files;
}
