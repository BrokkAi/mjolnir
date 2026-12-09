#!/usr/bin/env python3
"""Test inventory parity: every Rust test vs every Go test.

Deterministic, stdlib only.
Run:  python3 -I go/scripts/parity/tests/run.py [-o out.json]
Check: python3 -I go/scripts/parity/tests/run.py --check
  --check (exit 2 on drift) verifies verdicts.json against the tree:
  every unmatched Rust test must have a recorded verdict; only exact
  and mechanically normalized matches count as ported without one —
  every fuzzy (rename-tier) match needs a `rename` verdict naming that
  exact Go test; and no verdict may be stale (a "missing" test that
  now has a Go port, or a rename/intentional verdict whose Go
  name/status changed).

Enumerates Rust #[test]/#[tokio::test] fns (incl. tests/ integration
files, macro_rules-generated tests, proptest! blocks) across all Cargo
workspace members — read from the go/RUST_TARGET tree via the shared
rust_source helper (`rust.commit` in the output names it; Rust paths in
output and verdict keys are relative to that root) — and Go func Test*
plus t.Run subtest names under the checkout's go/.
Matches Rust -> Go in tiers (exact in mapped package, exact anywhere,
via subtest name, renamed/fuzzy) and reports unmatched Rust tests,
Go-only tests, Go skips and empty/log-only Go tests.

Name matching tokenizes both sides (snake_case and CamelCase split,
acronym-aware: Http==HTTP, Id==ID, Url==URL, ...; digits are tokens),
so the tiers do not depend on one capitalization convention.

Known #1852 gaps (issue 1852 / plan Progress 2026-12-08) are tagged
from file patterns below; refresh KNOWN when that issue changes.
"""
import argparse
import collections
import json
import pathlib
import re
import sys
import tomllib

SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
ROOT = SCRIPT_DIR.parents[3]  # go/scripts/parity/tests/run.py -> repo root
VERDICTS_PATH = SCRIPT_DIR / 'verdicts.json'

# Scripts run with -I (isolated): put go/scripts/parity on sys.path so
# the shared rust_source helper is importable. Rust inputs are read
# from rust_source's root (the go/RUST_TARGET tree), never assumed to
# be the working tree; Go tests stay under the checkout's go/.
sys.path.insert(0, str(SCRIPT_DIR.parent))
import rust_source

# crate -> Go package dirs (relative to repo root). One Go package per
# crate under go/internal/<crate without mj- and dashes>, with the
# documented exceptions (core-brief.md, plan Decision Log 2026-11-20):
GO_DIRS = {
    "mj-core": ["go/internal/core"],
    "mj-client": ["go/internal/client", "go/internal/wiretypes"],
    "mj-import": ["go/internal/mjimport"],  # `import` is a Go keyword
    "mj-worker-bin": ["go/cmd/mj-worker", "go/internal/workerbin"],
    "mj-cli": ["go/internal/cli", "go/cmd/mj"],
    "voice-worker": ["go/voice-worker"],
}
def go_dirs(crate):
    if crate in GO_DIRS:
        return GO_DIRS[crate]
    pkg = crate.removeprefix("mj-").replace("-", "")
    return [f"go/internal/{pkg}"]

# Types moved between packages (core-brief 2026-11-20): daemonfeed holds
# mj-daemon pollers used by mj-cli; logfmt is an exception package.
# Tests for those live in those packages, so allow them as secondary
# mapped dirs for the source crates (anywhere-tier still applies).
SECONDARY_DIRS = {
    "mj-daemon": ["go/internal/daemonfeed", "go/internal/logfmt"],
    "mj-cli": ["go/internal/daemonfeed", "go/internal/logfmt"],
}

# Known gaps from #1852 (verified against the issue body and the plan's
# Progress notes at audit time). Patterns are (crate, path-substring).
KNOWN_GAPS = [
    ("mj-daemon", "src/server_runtime/api/tests.rs"),
    ("mj-daemon", "src/daemon/continuation/tests.rs"),
    ("mj-controller", "src/controller/resume/tests.rs"),
    ("mj-cli", "tests/termination_pty.rs"),
    ("mj-cli", "tests/migrate_e2e.rs"),
    ("mj-cli", "tests/pty_screen"),
    ("mj-cli", "tests/git_cache_podman.rs"),
]
KNOWN_CRATE_WIDE = {"mj-cli"}  # issue: 7 unported integration files in mj-cli/tests/

# ---------------------------------------------------------------- lexing

def mask(text):
    """Blank strings/comments/raw strings/chars, preserving offsets.

    A scanner, not a regex alternation: Rust strings can contain
    quotes and apostrophes (`'"'`, `"don't"`, `printf '\\n'`), and a
    mispaired quote would blank everything to the next quote,
    including whole #[test] blocks. Lifetimes ('a, 'static) are not
    char literals and stay.
    """
    out = list(text)
    n = len(text)

    def blank(a, b):
        for i in range(a, min(b, n)):
            if out[i] != '\n':
                out[i] = ' '

    i = 0
    while i < n:
        c = text[i]
        two = text[i:i + 2]
        if two == '//':
            j = text.find('\n', i)
            j = n if j < 0 else j
            blank(i, j)
            i = j
        elif two == '/*':
            depth, j = 1, i + 2
            while j < n and depth:
                if text[j:j + 2] == '/*':
                    depth += 1
                    j += 2
                elif text[j:j + 2] == '*/':
                    depth -= 1
                    j += 2
                else:
                    j += 1
            blank(i, j)
            i = j
        elif c == '`':  # Go raw string (Rust has none outside comments)
            j = text.find('`', i + 1)
            j = n if j < 0 else j + 1
            blank(i, j)
            i = j
        elif c == '"' or (c in 'br' and _string_start(text, i)):
            j = _string_end(text, i)
            blank(i, j)
            i = j
        elif c == "'" and _char_literal_end(text, i):
            j = _char_literal_end(text, i)
            blank(i, j)
            i = j
        else:
            i += 1
    return ''.join(out)

def _string_start(text, i):
    """True if text[i] begins a Rust string context (b", br#", r#")."""
    j = i + 1
    if text[i] == 'b':
        if j < len(text) and text[j] == '"':
            return True
        if j < len(text) and text[j] == 'r':
            j += 1
        else:
            return False
    # r"..." / r#"..."# / br#"..."#
    hashes = 0
    while j < len(text) and text[j] == '#':
        hashes += 1
        j += 1
    return j < len(text) and text[j] == '"' and (hashes > 0 or text[i] == 'r')

def _string_end(text, i):
    n = len(text)
    raw = False
    hashes = 0
    if text[i] == '"':
        j = i + 1
    else:
        # j walks the prefix (b / r / br) and ends on the opening quote
        j = i + 1
        if text[i] == 'b' and j < n and text[j] == 'r':
            raw = True
            j += 1
        elif text[i] == 'r':
            raw = True
        while j < n and text[j] == '#':
            hashes += 1
            j += 1
        if j >= n or text[j] != '"':
            return i + 1
        j += 1
    if raw:
        close = '"' + '#' * hashes
        k = text.find(close, j)
        return n if k < 0 else k + len(close)
    if hashes == 0:  # ordinary string: backslash escapes
        while j < n:
            if text[j] == '\\':
                j += 2
                continue
            if text[j] == '"':
                return j + 1
            j += 1
        return n
    close = '"' + '#' * hashes
    k = text.find(close, j)
    return n if k < 0 else k + len(close)

def _char_literal_end(text, i):
    """End index if text[i] starts a char literal ('x', '\\n', '\\u{..}'),
    else None (lifetime)."""
    n = len(text)
    j = i + 1
    if j >= n:
        return None
    if text[j] == '\\':
        # escape sequence up to the closing quote, honoring \\ escapes
        k = j
        while k < n and text[k] != '\n' and k - j <= 12:
            if text[k] == '\\':
                k += 2
                continue
            if text[k] == "'":
                return k + 1
            k += 1
        return None
    # single character (possibly multibyte) then closing quote; a
    # lifetime like 'a followed by ,/)/space fails this unless the
    # next closing quote is exactly one char away AND the char is not
    # a lifetime start followed by ident chars. Require: char then '
    if j + 1 < n and text[j + 1] == "'":
        return j + 2
    return None

def block_end(s, pos):
    depth = 0
    for i in range(pos, len(s)):
        if s[i] == '{':
            depth += 1
        elif s[i] == '}':
            depth -= 1
            if depth == 0:
                return i + 1
    return len(s)

def line_of(s, pos):
    return s.count('\n', 0, pos) + 1

ATTR_RE = re.compile(r'#\[\s*([^\]]*?)\s*\]', re.S)
FN_RE = re.compile(r'\bfn\s+([A-Za-z_]\w*)')
MOD_RE = re.compile(r'\bmod\s+([A-Za-z_]\w*)\s*\{')

def attrs_before(masked, pos, window=900):
    """Contiguous #[...] attributes (and doc comments, already masked)
    immediately preceding pos. Returns list of attr bodies + start."""
    start = pos
    out = []
    while True:
        seg = masked[max(0, start - window):start]
        matches = list(ATTR_RE.finditer(seg))
        if not matches:
            break
        m = matches[-1]
        # only whitespace (now blanked comments) and item qualifiers
        # (pub/async/const) between attr end and pos
        tail = re.sub(r'(\b(?:pub(?:\s*\([^)]*\))?|async|const|unsafe)\b\s*)+$', '', seg[m.end():])
        if tail.strip():
            break
        out.append(m.group(1).strip())
        start = start - window + m.start()
        # require the previous attr (if any) to be adjacent too; loop
        # re-scans the window ending at this attr's start.
        if start - window < 0:
            start = 0
            break
    out.reverse()
    return out, start

def is_test_attr(attr):
    a = re.sub(r'\s+', '', attr)
    return a == 'test' or a.startswith('test(') or a.startswith('tokio::test')

def enclosing_mod_cfgs(masked, pos):
    """cfg(...) attrs on enclosing mod blocks; returns list of strings."""
    cfgs = []
    for m in MOD_RE.finditer(masked[:pos]):
        brace = masked.find('{', m.start())
        if brace < 0 or brace >= pos:
            continue
        if block_end(masked, brace) <= pos:
            continue
        attrs, _ = attrs_before(masked, m.start())
        for a in attrs:
            if a.startswith('cfg(') or a.startswith('cfg_attr('):
                cfgs.append(a)
    return cfgs

def _has_depth0(s, ch):
    depth = 0
    for c in s:
        if c in '([{':
            depth += 1
        elif c in ')]}':
            depth -= 1
        elif c == ch and depth == 0:
            return True
    return False

def _split_depth0(s, ch):
    parts, depth, start = [], 0, 0
    for idx, c in enumerate(s):
        if c in '([{':
            depth += 1
        elif c in ')]}':
            depth -= 1
        elif c == ch and depth == 0:
            parts.append((start, s[start:idx]))
            start = idx + 1
    parts.append((start, s[start:]))
    return parts

def platform_gate(attrs):
    gates = []
    for a in list(attrs):
        if a.startswith('cfg(') or a.startswith('cfg_attr('):
            if re.search(r'windows|macos|unix|target_os|target_family|target_env|target_arch', a):
                gates.append(re.sub(r'\s+', ' ', a)[:120])
    return gates

# ------------------------------------------------------------ Rust tests

def rust_tests_in_file(path, rel):
    text = path.read_text(errors='replace')
    masked = mask(text)
    tests = []
    # --- macro_rules that generate #[test] fns: expand invocations ---
    macro_spans = []
    for m in re.finditer(r'macro_rules!\s*([A-Za-z_]\w*)\s*\{', masked):
        brace = masked.find('{', m.end() - 1)
        end = block_end(masked, brace)
        macro_spans.append((m.start(), end, m.group(1)))
        body = masked[brace:end]
        if not re.search(r'#\[\s*(tokio::test|test)\b', body):
            continue
        name_m = re.search(r'fn\s+\$([A-Za-z_]\w*)', body)
        if not name_m:
            continue
        matcher = body.split('=>', 1)[0]
        list_style = bool(re.search(r'\$\([^)]*\$' + re.escape(name_m.group(1)) + r'\b', matcher))
        for im in re.finditer(r'(?<![\w:])' + re.escape(m.group(1)) + r'!\s*[\(\{]', masked):
            if brace <= im.start() < end:
                continue  # recursive invocation inside its own body
            open_ch = masked[im.end() - 1]
            close_ch = ')' if open_ch == '(' else '}'
            depth, j = 0, im.end() - 1
            while j < len(masked):
                if masked[j] == open_ch:
                    depth += 1
                elif masked[j] == close_ch:
                    depth -= 1
                    if depth == 0:
                        break
                j += 1
            block = masked[im.end():j]
            names = []
            if list_style:
                # One invocation lists many tests; entries are split
                # by ';' when present at depth 0, else by ','. The
                # test name is each entry's first identifier.
                sep = ';' if _has_depth0(block, ';') else ','
                for chunk_off, chunk in _split_depth0(block, sep):
                    fm2 = re.search(r'([A-Za-z_]\w*)', chunk)
                    if fm2:
                        names.append((fm2.group(1), im.end() + chunk_off + fm2.start(1)))
            else:
                fm2 = re.search(r'([A-Za-z_]\w*)', block)
                if fm2:
                    names.append((fm2.group(1), im.end() + fm2.start(1)))
            for nm_text, nm_pos in names:
                tests.append(dict(
                    name=nm_text, file=rel, line=line_of(masked, nm_pos),
                    kind='macro_rules', macro=m.group(1),
                    macro_line=line_of(masked, m.start()),
                    ignore=False, gates=[]))
    def in_macro(pos):
        return any(a <= pos < b for a, b, _ in macro_spans)
    # --- plain #[test] / #[tokio::test] fns ---
    # Scan forward from each test attribute: the item may carry other
    # attributes and pub/async/const qualifiers before `fn name`.
    for am in ATTR_RE.finditer(masked):
        if not is_test_attr(am.group(1)):
            continue
        if in_macro(am.start()):
            continue
        block_attrs = [am.group(1).strip()]
        pos = am.end()
        name = None
        fn_pos = None
        while pos < len(masked):
            seg = masked[pos:pos + 400]
            stripped = seg.lstrip()
            lead = len(seg) - len(stripped)
            if stripped.startswith('#['):
                nm = ATTR_RE.match(masked, pos + lead)
                if nm:
                    block_attrs.append(nm.group(1).strip())
                    pos = nm.end()
                    continue
            qm = re.match(r'(pub(?:\s*\([^)]*\))?|async|const|unsafe|extern\s+"[^"]*"\s*)\s+', stripped)
            if qm:
                pos = pos + lead + qm.end()
                continue
            fm = FN_RE.match(masked, pos + lead)
            if fm:
                name = fm.group(1)
                fn_pos = pos + lead
            break
        if name is None:
            continue
        gates = platform_gate(block_attrs) + platform_gate(enclosing_mod_cfgs(masked, fn_pos))
        kind = 'tokio' if any(a.startswith('tokio::test') for a in block_attrs) else 'test'
        tests.append(dict(
            name=name, file=rel, line=line_of(masked, fn_pos),
            kind=kind, macro=None, macro_line=None,
            ignore=any(a.startswith('ignore') for a in block_attrs),
            gates=sorted(set(gates))))
    # --- proptest! blocks (none at audit time; kept for reruns) ---
    for pm in re.finditer(r'\bproptest!\s*\{', masked):
        brace = masked.find('{', pm.start())
        end = block_end(masked, brace)
        for fm in FN_RE.finditer(masked[brace:end]):
            tests.append(dict(
                name=fm.group(1), file=rel,
                line=line_of(masked, brace + fm.start()),
                kind='proptest', macro=None, macro_line=None,
                ignore=False, gates=[]))
    return tests

def crate_rust_files(rust, crate):
    # Only files in the target commit's tree (rust.tracked), so an
    # untracked or newer working-tree .rs file is never read.
    out = []
    for sub in ('src', 'tests', 'benches', 'examples'):
        d = rust.root / crate / sub
        if d.is_dir():
            for p in sorted(d.rglob('*.rs')):
                if str(p.relative_to(rust.root)) in rust.tracked:
                    out.append(p)
    return out

# -------------------------------------------------------------- Go tests

GO_TEST_RE = re.compile(r'(?m)^func\s+(Test\w*)\s*\(')
SKIP_RE = re.compile(r'\bt\.(Skipf|SkipNow|Skip)\s*\(([^)]*)\)')

def _go_string_value(text, i):
    """(value, end) for the Go string literal at text[i] ('"' or '`')."""
    n = len(text)
    if text[i] == '`':
        j = text.find('`', i + 1)
        return (None, n) if j < 0 else (text[i + 1:j], j + 1)
    simple = {'n': '\n', 't': '\t', 'r': '\r', '\\': '\\', '"': '"',
              "'": "'", 'a': '\a', 'b': '\b', 'f': '\f', 'v': '\v'}
    out, j = [], i + 1
    while j < n:
        c = text[j]
        if c == '\\':
            if j + 1 >= n:
                break
            e = text[j + 1]
            if e in simple:
                out.append(simple[e]); j += 2
            elif e == 'x':
                out.append(chr(int(text[j + 2:j + 4], 16))); j += 4
            elif e == 'u':
                out.append(chr(int(text[j + 2:j + 6], 16))); j += 6
            elif e == 'U':
                out.append(chr(int(text[j + 2:j + 10], 16))); j += 10
            elif e.isdigit():
                out.append(chr(int(text[j + 1:j + 4], 8))); j += 4
            else:
                out.append(e); j += 2
        elif c == '"':
            return ''.join(out), j + 1
        elif c == '\n':
            return None, j
        else:
            out.append(c); j += 1
    return None, n

def _go_skip_ws_comments(text, i):
    n = len(text)
    while i < n:
        if text[i] in ' \t\r\n':
            i += 1
        elif text[i:i + 2] == '//':
            j = text.find('\n', i)
            i = n if j < 0 else j
        elif text[i:i + 2] == '/*':
            j = text.find('*/', i + 2)
            i = n if j < 0 else j + 2
        else:
            break
    return i

def find_subtests(text):
    """(name, line) for each `.Run("name", ...)` call in Go *code*.

    A lexer, not a regex over raw source: comments, interpreted and
    raw strings and runes are tracked, so a commented-out or
    in-string `t.Run(...)` never counts. The name is decoded from
    the string literal following a code-state `.Run(`.
    """
    out, i, n = [], 0, len(text)
    while i < n:
        two = text[i:i + 2]
        if two == '//':
            j = text.find('\n', i)
            i = n if j < 0 else j
            continue
        if two == '/*':
            j = text.find('*/', i + 2)
            i = n if j < 0 else j + 2
            continue
        c = text[i]
        if c in '"`':
            _, i = _go_string_value(text, i)
            continue
        if c == "'":
            i += 1
            while i < n:
                if text[i] == '\\':
                    i += 2
                    continue
                if text[i] == "'":
                    i += 1
                    break
                i += 1
            continue
        if text.startswith('.Run', i):
            j = i + 4
            if j < n and (text[j].isalnum() or text[j] == '_'):
                i += 1
                continue
            j = _go_skip_ws_comments(text, j)
            if j < n and text[j] == '(':
                j = _go_skip_ws_comments(text, j + 1)
                if j < n and text[j] in '"`':
                    val, end = _go_string_value(text, j)
                    if val is not None:
                        out.append((val, line_of(text, i)))
                    i = end
                    continue
            i += 1
            continue
        i += 1
    return out

LOG_CALL = re.compile(r'(?:t\.Log\w*|log\.\w+|fmt\.Print\w*)\s*\((?:[^()]|\([^()]*\))*\)')
SKIP_CALL = re.compile(r't\.Skip\w*\s*\((?:[^()]|\([^()]*\))*\)')

def go_body_kind(masked, func_start):
    brace = masked.find('{', func_start)
    if brace < 0:
        return 'unknown', 0
    end = block_end(masked, brace)
    body = masked[brace:end]
    nlines = line_of(masked, end) - line_of(masked, brace) + 1
    if not re.search(r'[A-Za-z_]', body):
        return 'empty', nlines
    # Remove log/skip calls (balanced one level; masked strings have
    # no parens left in them) and see whether any call remains. A
    # multi-line chain like t.Logf(...).Foo() keeps Foo(), correctly
    # classifying as body.
    rest = LOG_CALL.sub('', body)
    has_skip = bool(SKIP_CALL.search(body))
    rest = SKIP_CALL.sub('', rest)
    if not re.search(r'[A-Za-z_]\w*\s*\(', rest) and not re.search(r'\breturn\b', rest):
        if has_skip:
            return 'skip_only', nlines
        return 'log_only', nlines
    return 'body', nlines

def enumerate_go():
    tests = []   # func Test*
    subtests = []  # t.Run literals
    skips = []
    for p in sorted((ROOT / 'go').rglob('*_test.go')):
        rel = str(p.relative_to(ROOT))
        if 'go/scripts/' in rel or '/scripts/' in rel:
            continue
        text = p.read_text(errors='replace')
        masked = mask(text)
        for m in GO_TEST_RE.finditer(masked):
            kind, nlines = go_body_kind(masked, m.start())
            tests.append(dict(name=m.group(1),
                              dir=str(p.parent.relative_to(ROOT)),
                              file=rel, line=line_of(masked, m.start()),
                              body=kind, body_lines=nlines))
        for sub_name, sub_line in find_subtests(text):
            subtests.append(dict(name=sub_name, file=rel, line=sub_line,
                                 dir=str(p.parent.relative_to(ROOT))))
        # skips attributed to nearest preceding Test func in same file
        funcs = [(m.start(), m.group(1)) for m in GO_TEST_RE.finditer(masked)]
        for m in SKIP_RE.finditer(masked):
            owner = None
            for fs, fn in funcs:
                if fs <= m.start():
                    owner = fn
                else:
                    break
            # reason/context from the ORIGINAL text (masked strings
            # would blank the very reason we classify)
            ln = line_of(text, m.start())
            srcline = text.splitlines()[ln - 1].strip()[:200] if ln <= len(text.splitlines()) else ''
            rm = re.search(r'"((?:\\.|[^"\\])*)"', text[m.start():m.end() + 4])
            skips.append(dict(file=rel, line=ln, test=owner, kind=m.group(1),
                              reason=(rm.group(1)[:160] if rm else ''),
                              line_text=srcline))
    return tests, subtests, skips

# ------------------------------------------------------------- matching

def tokens(name):
    out = []
    for chunk in re.split(r'[^A-Za-z0-9]+', name):
        if not chunk:
            continue
        out += re.findall(r'[A-Z]+(?![a-z])|[A-Z][a-z]*|[a-z]+|[0-9]+', chunk)
    toks = [t.lower() for t in out]
    # Merge a trailing single letter into the previous alpha token:
    # 128KiB tokenizes as 128, ki, b but rust 128kib is one token.
    merged = []
    for t in toks:
        if len(t) == 1 and t.isalpha() and merged and merged[-1].isalpha():
            merged[-1] += t
        else:
            merged.append(t)
    return merged

def name_tokens(name, strip_test=True):
    toks = tokens(name)
    if strip_test and toks and toks[0] == 'test':
        toks = toks[1:]
    return toks

def name_norm(name, strip_test=True):
    """Lowercase alphanumeric-only form: the exact-match key. Handles
    acronym/digit spelling (Http==HTTP, Id==ID, 128kib==128KiB,
    schema_152==Schema152) that token lists miss."""
    s = re.sub(r'[^A-Za-z0-9]', '', name).lower()
    if strip_test and s.startswith('test'):
        s = s[4:]
    return s

def jaccard(a, b):
    sa, sb = set(a), set(b)
    if not sa or not sb:
        return 0.0
    return round(len(sa & sb) / len(sa | sb), 3)

def match_rust(rust, crate, go_by_dir, go_all_by_norm, sub_by_dir, sub_all):
    dirs = go_dirs(crate) + SECONDARY_DIRS.get(crate, [])
    rtoks = name_tokens(rust['name'])
    rnorm = name_norm(rust['name'])
    # tier 1: exact (normalized string) in mapped package
    for d in dirs:
        for g in go_by_dir.get(d, []):
            if name_norm(g['name']) == rnorm:
                return dict(tier='exact_mapped', go=g, score=1.0)
    # tier 2: exact anywhere
    if rnorm in go_all_by_norm:
        return dict(tier='exact_anywhere', go=go_all_by_norm[rnorm][0], score=1.0)
    # tier 3: via t.Run subtest name (exact norm in mapped, then anywhere)
    for d in dirs:
        for s in sub_by_dir.get(d, []):
            if name_norm(s['name'], strip_test=False) == rnorm:
                return dict(tier='subtest_mapped', go=s, score=1.0)
    for s in sub_all:
        if name_norm(s['name'], strip_test=False) == rnorm:
            return dict(tier='subtest_anywhere', go=s, score=1.0)
    # tier 4: fuzzy renamed — best Jaccard in mapped dirs, then anywhere
    best = None
    for d in dirs:
        for g in go_by_dir.get(d, []):
            gt = name_tokens(g['name'])
            sc = jaccard(rtoks, gt)
            if name_norm(g['name']).endswith(rnorm) and len(rnorm) >= 8:
                sc = max(sc, 0.9)
            if best is None or sc > best[0]:
                best = (sc, 'renamed_mapped', g)
    if best and best[0] >= 0.6:
        return dict(tier=best[1], go=best[2], score=best[0])
    for gs in go_all_by_norm.values():
        g0 = gs[0]
        sc = jaccard(rtoks, name_tokens(g0['name']))
        # module-prefix renames: Go name ends with the Rust norm
        if name_norm(g0['name']).endswith(rnorm) and len(rnorm) >= 8:
            sc = max(sc, 0.9)
        if best is None or sc > best[0]:
            best = (sc, 'renamed_anywhere', g0)
    if best and best[0] >= 0.6:
        return dict(tier=best[1], go=best[2], score=best[0])
    return dict(tier='missing', go=None, score=(best[0] if best else 0.0),
                nearest=(best[2]['name'] if best else None))

def known_tag(crate, rel):
    for c, pat in KNOWN_GAPS:
        if crate == c and pat in rel:
            return 'known #1852'
    if crate in KNOWN_CRATE_WIDE and '/tests/' in rel:
        # integration files under <crate>/tests/ (issue: 7 files)
        top = rel.split('/')[1] if '/' in rel else ''
        if top == 'tests':
            fname = rel.rsplit('/', 1)[-1]
            if fname.endswith('.rs') and not rel.startswith(crate + '/tests/common'):
                return 'known #1852'
    return None

def load_verdicts(path):
    if not pathlib.Path(path).exists():
        return {}
    data = json.loads(pathlib.Path(path).read_text())
    out = {}
    for e in data.get('verdicts', []):
        out[(e['crate'], e['file'], e['name'])] = e
    return out

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('-o', '--output', default='-', help='JSON out path (default stdout)')
    ap.add_argument('--check', action='store_true',
                    help='verify verdicts.json against the tree; exit 2 on drift')
    ap.add_argument('--verdicts', default=str(VERDICTS_PATH),
                    help='verdicts JSON path (default: verdicts.json beside this script)')
    args = ap.parse_args()
    verdicts = load_verdicts(args.verdicts)
    with rust_source.rust_source(ROOT) as rust:
        _run(rust, args, verdicts)

def _run(rust, args, verdicts):
    outcomes = []  # (key, tier, go_name) for every Rust test, for --check
    crates = tomllib.loads((rust.root / 'Cargo.toml').read_text())['workspace']['members']
    go_tests, go_subs, go_skips = enumerate_go()
    go_by_dir = collections.defaultdict(list)
    for g in go_tests:
        go_by_dir[g['dir']].append(g)
    go_all_by_norm = collections.defaultdict(list)
    for g in go_tests:
        go_all_by_norm[name_norm(g['name'])].append(g)
    sub_by_dir = collections.defaultdict(list)
    for s in go_subs:
        sub_by_dir[s['dir']].append(s)

    skip_counts = collections.Counter((s['file'], s['test']) for s in go_skips if s['test'])
    ignore_report = []
    per_crate = {}
    all_unmatched = []
    macro_groups = []
    for crate in crates:
        rtests = []
        for p in crate_rust_files(rust, crate):
            rel = str(p.relative_to(rust.root))
            rtests += rust_tests_in_file(p, rel)
        for t in rtests:
            if t['kind'] == 'macro_rules':
                macro_groups.append(dict(crate=crate, macro=t['macro'],
                                         file=t['file'], macro_line=t['macro_line']))
        counts = collections.Counter()
        unmatched = []
        for t in rtests:
            m = match_rust(t, crate, go_by_dir, go_all_by_norm, sub_by_dir, go_subs)
            counts[m['tier']] += 1
            outcomes.append(((crate, t['file'], t['name']), m['tier'],
                             m['go']['name'] if m['go'] else None))
            if m['go'] and m['tier'].startswith('exact'):
                g = m['go']
                nskip = skip_counts.get((g['file'], g['name']), 0)
                if t['ignore'] != (nskip > 0):
                    ignore_report.append(dict(
                        rust=t['name'], rust_file=t['file'], rust_line=t['line'],
                        rust_ignore=t['ignore'], go=g['name'], go_file=g['file'],
                        go_line=g['line'], go_skips=nskip, tier=m['tier']))
            if m['tier'] == 'missing':
                tag = known_tag(crate, t['file'])
                v = verdicts.get((crate, t['file'], t['name']))
                rec = dict(crate=crate, name=t['name'], file=t['file'],
                           line=t['line'], kind=t['kind'], ignore=t['ignore'],
                           gates=t['gates'], known=tag,
                           verdict=(v.get('verdict') if v else None),
                           nearest=m.get('nearest'), nearest_score=m.get('score'))
                unmatched.append(rec)
                all_unmatched.append(rec)
        crate_dirs = set(go_dirs(crate) + SECONDARY_DIRS.get(crate, []))
        per_crate[crate] = dict(
            rust_total=len(rtests),
            rust_kinds=dict(collections.Counter(t['kind'] for t in rtests)),
            rust_ignored=sum(1 for t in rtests if t['ignore']),
            rust_gated=sum(1 for t in rtests if t['gates']),
            tiers=dict(counts),
            missing_known=sum(1 for u in unmatched if u['known']),
            missing_new=sum(1 for u in unmatched if not u['known']),
            unmatched=sorted(unmatched, key=lambda u: (u['file'], u['line'])),
            go_tests=sum(len(go_by_dir.get(d, [])) for d in crate_dirs),
            go_dirs=sorted(crate_dirs),
        )
    # Go-only tests: not the exact/renamed match of any Rust test is
    # expensive to prove; report Go tests whose normalized name matches
    # no Rust test tokens exactly (candidates for Go-only or renames).
    rust_norms = set()
    for crate in crates:
        for p in crate_rust_files(rust, crate):
            for t in rust_tests_in_file(p, str(p.relative_to(rust.root))):
                rust_norms.add(name_norm(t['name']))
    go_only = [g for g in go_tests
               if name_norm(g['name']) not in rust_norms]
    weak = [g for g in go_tests if g['body'] != 'body']
    result = dict(
        rust=dict(commit=rust.commit),
        crates=per_crate,
        totals=dict(
            rust_tests=sum(c['rust_total'] for c in per_crate.values()),
            go_tests=len(go_tests), go_subtests=len(go_subs),
            go_only_exact=len(go_only),
            missing_known=sum(c['missing_known'] for c in per_crate.values()),
            missing_new=sum(c['missing_new'] for c in per_crate.values()),
            macro_groups=sorted({(m['crate'], m['file'], m['macro'], m['macro_line'])
                                 for m in macro_groups}),
        ),
        go_skips=go_skips,
        ignore_report=sorted(ignore_report, key=lambda r: (r['rust_file'], r['rust_line'])),
        go_weak=weak,
        go_only_sample=sorted(go_only, key=lambda g: (g['dir'], g['name']))[:400],
    )
    if args.check:
        errors = []
        seen = set()
        for key, tier, go_name in outcomes:
            seen.add(key)
            v = verdicts.get(key)
            if tier == 'missing' and v is None:
                errors.append(f"no verdict: {key[0]} {key[1]}:{key[2]}")
                continue
            if tier.startswith('renamed'):
                # Fuzzy (token-overlap) matches never count as ported
                # on their own: a rename verdict naming this exact Go
                # test (body-reviewed) is required.
                if v is None or v.get('verdict') != 'rename' \
                        or v.get('go_name') != go_name:
                    errors.append(f"fuzzy match without rename verdict: "
                                  f"{key[0]} {key[1]}:{key[2]} -> {go_name}")
                    continue
            if v is None:
                continue
            verdict = v.get('verdict', '')
            if verdict.startswith('missing') and tier != 'missing':
                errors.append(f"stale verdict (now ported as {go_name}): "
                              f"{key[0]} {key[1]}:{key[2]} verdict={verdict}")
            elif verdict == 'rename':
                recorded = v.get('go_name') or ''
                # A rename may sit below the fuzzy threshold (tier
                # 'missing' with a manual verdict): then the recorded
                # Go name merely has to exist. Above the threshold the
                # matched Go name must be the recorded one.
                if name_norm(recorded) not in go_all_by_norm:
                    errors.append(f"stale rename verdict (Go name gone): "
                                  f"{key[0]} {key[1]}:{key[2]} recorded={recorded}")
                elif tier != 'missing' and go_name != recorded:
                    # Matched (exact/fuzzy/subtest) to a different Go
                    # test than the verdict names: no longer matches.
                    errors.append(f"stale rename verdict (go={go_name}): "
                                  f"{key[0]} {key[1]}:{key[2]} recorded={recorded}")
            elif verdict == 'intentional' and tier != 'missing':
                errors.append(f"stale intentional verdict (now ported as {go_name}): "
                              f"{key[0]} {key[1]}:{key[2]}")
        for key in sorted(set(verdicts) - seen):
            errors.append(f"stale verdict (Rust test gone): {key[0]} {key[1]}:{key[2]}")
        for e in errors:
            print(f"CHECK FAIL: {e}", file=sys.stderr)
        if errors:
            print(f"check: {len(errors)} drift(s) vs {args.verdicts}", file=sys.stderr)
            sys.exit(2)
        print(f"check: OK ({len(verdicts)} verdicts, "
              f"{sum(1 for _, t_, _ in outcomes if t_ == 'missing')} unmatched all verdicted)",
              file=sys.stderr)
        sys.exit(0)
    out = json.dumps(result, indent=1, sort_keys=True)
    if args.output == '-':
        sys.stdout.write(out + '\n')
    else:
        pathlib.Path(args.output).write_text(out + '\n')
        print(f"wrote {args.output}", file=sys.stderr)
    # human summary to stderr (stdout stays machine-readable)
    print(f"{'crate':22} {'rust':>6} {'exact':>6} {'sub':>4} {'renam':>6} "
          f"{'known':>6} {'new':>5} {'go':>6}", file=sys.stderr)
    for crate in sorted(per_crate):
        c = per_crate[crate]
        t = c['tiers']
        print(f"{crate:22} {c['rust_total']:>6} "
              f"{t.get('exact_mapped',0)+t.get('exact_anywhere',0):>6} "
              f"{t.get('subtest_mapped',0)+t.get('subtest_anywhere',0):>4} "
              f"{t.get('renamed_mapped',0)+t.get('renamed_anywhere',0):>6} "
              f"{c['missing_known']:>6} {c['missing_new']:>5} {c['go_tests']:>6}",
              file=sys.stderr)
    print(f"TOTALS rust={result['totals']['rust_tests']} go={len(go_tests)} "
          f"subtests={len(go_subs)} missing_known={result['totals']['missing_known']} "
          f"missing_new={result['totals']['missing_new']} "
          f"go_skips={len(go_skips)} go_weak={len(weak)} "
          f"go_only_exact={len(go_only)}", file=sys.stderr)

if __name__ == '__main__':
    main()
