"""Rust production string-literal extractor (stdlib only).

Lexes Rust source, drops test-only items (#[cfg(test)], #[test], ...), and
returns every string literal with its enclosing fn, macro/call context and
whether it is a format string.  See run.py for the driver.
"""
import re

IDSTART = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
RAWSTR = re.compile(r'(?:br|cr|r)(#*)"')
PLAINSTR = re.compile(r'(?:b|c)?"')
NUM = re.compile(r"[0-9][A-Za-z0-9_]*")
WS = re.compile(r"\s+")

ESC = {"n": "\n", "r": "\r", "t": "\t", "\\": "\\", "0": "\0", "'": "'", '"': '"'}


def unescape(raw, byte=False):
    """Decode a (non-raw) Rust string body."""
    if "\\" not in raw:
        return raw
    out = []
    i, n = 0, len(raw)
    while i < n:
        c = raw[i]
        if c != "\\":
            out.append(c)
            i += 1
            continue
        i += 1
        e = raw[i] if i < n else ""
        if e in ESC:
            out.append(ESC[e])
            i += 1
        elif e == "x":
            out.append(chr(int(raw[i + 1:i + 3], 16)))
            i += 3
        elif e == "u":
            j = raw.index("}", i)
            out.append(chr(int(raw[i + 2:j].replace("_", ""), 16)))
            i = j + 1
        elif e in "\n\r":
            while i < n and raw[i] in " \t\r\n":
                i += 1
        else:
            out.append("\\" + e)
            i += 1
    return "".join(out)


def lex(src):
    """Return tokens: (kind, text, line). kind in id,p,str,num,lt."""
    toks = []
    i, n, line = 0, len(src), 1
    while i < n:
        c = src[i]
        if c == "\n":
            line += 1
            i += 1
            continue
        if c in " \t\r":
            i += 1
            continue
        if c == "/" and i + 1 < n:
            d = src[i + 1]
            if d == "/":
                j = src.find("\n", i)
                i = n if j < 0 else j
                continue
            if d == "*":
                depth, j = 1, i + 2
                while j < n and depth:
                    if src.startswith("/*", j):
                        depth += 1
                        j += 2
                    elif src.startswith("*/", j):
                        depth -= 1
                        j += 2
                    else:
                        j += 1
                line += src.count("\n", i, j)
                i = j
                continue
        if c == '"' or (c in "bcr" and i + 1 < n):
            m = RAWSTR.match(src, i)
            if m:
                close = '"' + m.group(1)
                j = src.find(close, m.end())
                body = src[m.end():j]
                toks.append(("str", body, line, "raw"))
                line += src.count("\n", i, j + len(close))
                i = j + len(close)
                continue
            m = PLAINSTR.match(src, i)
            if m:
                j = m.end()
                while src[j] != '"':
                    j += 2 if src[j] == "\\" else 1
                body = src[m.end():j]
                toks.append(("str", unescape(body), line, "plain"))
                line += src.count("\n", i, j + 1)
                i = j + 1
                continue
            if c == "b" and src.startswith("b'", i):
                # byte char literal
                j = i + 2
                while src[j] != "'":
                    j += 2 if src[j] == "\\" else 1
                toks.append(("num", "bchar", line))
                i = j + 1
                continue
            if c == "r" and src.startswith("r#", i):
                m = IDSTART.match(src, i + 2)
                if m:
                    toks.append(("id", m.group(0), line))
                    i = m.end()
                    continue
        if c == "'":
            # char literal or lifetime
            if i + 1 < n and src[i + 1] == "\\":
                j = i + 1
                while src[j] != "'":
                    j += 2 if src[j] == "\\" else 1
                toks.append(("num", "char", line))
                i = j + 1
                continue
            if i + 2 < n and src[i + 2] == "'":
                toks.append(("num", "char", line))
                i += 3
                continue
            m = IDSTART.match(src, i + 1)
            if m:
                toks.append(("lt", m.group(0), line))
                i = m.end()
                continue
            # multi-byte char literal like '日'
            j = src.find("'", i + 1)
            toks.append(("num", "char", line))
            i = i + 1 if j < 0 else j + 1
            continue
        m = IDSTART.match(src, i)
        if m:
            toks.append(("id", m.group(0), line))
            i = m.end()
            continue
        m = NUM.match(src, i)
        if m:
            toks.append(("num", m.group(0), line))
            i = m.end()
            continue
        toks.append(("p", c, line))
        i += 1
    return toks


OPEN = {"(": ")", "[": "]", "{": "}"}
CLOSE = {")", "]", "}"}


def match_close(toks, i):
    """toks[i] is an opener; return index of its matching closer."""
    depth = 0
    n = len(toks)
    while i < n:
        t = toks[i]
        if t[0] == "p":
            if t[1] in OPEN:
                depth += 1
            elif t[1] in CLOSE:
                depth -= 1
                if depth == 0:
                    return i
        i += 1
    return n - 1


# ---- cfg evaluation -------------------------------------------------------

def parse_cfg(toks, i, end):
    """Parse a cfg predicate starting at toks[i]; returns (expr, next_i)."""
    t = toks[i]
    if t[0] != "id":
        return ("?", i + 1)
    name = t[1]
    if i + 1 < end and toks[i + 1][:2] == ("p", "("):
        close = match_close(toks, i + 1)
        args = []
        j = i + 2
        while j < close:
            if toks[j][:2] == ("p", ","):
                j += 1
                continue
            e, j = parse_cfg(toks, j, close)
            args.append(e)
        return (name, args), close + 1
    if i + 2 < end and toks[i + 1][:2] == ("p", "="):
        return ("kv", name), i + 3
    return (name, None), i + 1


def eval_cfg(e):
    """Value with test=false: True, False, or None (unknown)."""
    name, args = e
    if name == "test" and args is None:
        return False
    if name == "all" and args is not None:
        vals = [eval_cfg(a) for a in args]
        if False in vals:
            return False
        return None if None in vals else True
    if name == "any" and args is not None:
        vals = [eval_cfg(a) for a in args]
        if True in vals:
            return True
        return None if None in vals else False
    if name == "not" and args is not None and len(args) == 1:
        v = eval_cfg(args[0])
        return None if v is None else (not v)
    return None


TEST_ATTRS = {"test", "bench", "rstest", "proptest", "tokio_test", "test_case"}


def attr_is_test_only(toks, i, close):
    """toks[i:close] is the content of #[...]."""
    first = toks[i][1] if toks[i][0] == "id" else ""
    # path attrs: tokio::test, rstest::rstest, proptest::proptest
    path = []
    j = i
    while j < close and (toks[j][0] == "id" or toks[j][1] == ":"):
        if toks[j][0] == "id":
            path.append(toks[j][1])
        j += 1
    if path and path[-1] in TEST_ATTRS and (j >= close or toks[j][1] != "("):
        return True
    if path and path[-1] in TEST_ATTRS and j < close:
        return True
    if first == "cfg" and i + 1 < close and toks[i + 1][:2] == ("p", "("):
        e, _ = parse_cfg(toks, i + 2, close)
        return eval_cfg(e) is False
    return False


TESTISH_MOD = re.compile(r"^(tests?|testing|test_[a-z_]+|[a-z_]+_tests?|fixtures?|mocks?)$")
ITEM_KW_BLOCK = {"fn", "mod", "impl", "struct", "enum", "trait", "union"}
ITEM_KW_SEMI = {"use", "const", "static", "type", "let"}


def skip_item(toks, i):
    """Skip one item/statement starting at toks[i]; return index after it."""
    n = len(toks)
    j = i
    kind = None
    while j < n:
        t = toks[j]
        if kind is None and t[0] == "id":
            if t[1] in ITEM_KW_BLOCK or t[1] == "macro_rules":
                kind = "block"
            elif t[1] in ITEM_KW_SEMI:
                # `const fn` / `const unsafe fn` / `const async fn`
                if t[1] == "const" and j + 1 < n and toks[j + 1][1] in ("fn", "unsafe", "async", "extern"):
                    j += 1
                    continue
                kind = "semi"
        if t[0] == "p":
            c = t[1]
            if c in "([":
                j = match_close(toks, j) + 1
                continue
            if c == "{":
                k = match_close(toks, j)
                if kind == "semi":
                    j = k + 1
                    continue
                if kind is None and False:
                    pass
                return k + 1
            if c == ";":
                return j + 1
            if c == "," and kind is None:
                return j + 1
            if c == "}":
                return j
        j += 1
    return n


FORMAT_MACROS = {
    "format", "write", "writeln", "print", "println", "eprint", "eprintln",
    "panic", "bail", "anyhow", "ensure", "format_args", "unreachable", "todo",
    "unimplemented", "assert", "assert_eq", "assert_ne", "debug_assert",
    "debug_assert_eq", "debug_assert_ne", "trace", "debug", "info", "warn",
    "error", "event", "span", "trace_span", "debug_span", "info_span",
    "warn_span", "error_span", "log", "thiserror",
}
NONFORMAT_MACROS = {
    "concat", "json", "vec", "matches", "include_str", "include_bytes",
    "include", "stringify", "env", "option_env", "cfg", "cfg_attr", "line",
    "file", "column", "module_path", "compile_error", "assert_matches",
    "env_var", "static_assertions", "const_format", "lazy_static", "thread_local",
    "join", "select", "pin", "ready", "dbg", "hashmap", "btreemap", "map",
}
SKIP_CALLEE = {"cfg", "cfg_attr",
               "env", "option_env", "module_path", "file", "line", "column",
               "compile_error"}


class Lit:
    __slots__ = ("text", "line", "fn", "ctx", "fmt", "rawkind", "attr", "frame")

    def __init__(self, text, line, fn, ctx, fmt, rawkind, attr, frame):
        self.text, self.line, self.fn, self.ctx = text, line, fn, ctx
        self.fmt, self.rawkind, self.attr, self.frame = fmt, rawkind, attr, frame


def extract(src):
    """Return (literals, test_mods) for one file.

    test_mods: list of (modname, path_attr) for `#[cfg(test)] mod x;`.
    A file-level #![cfg(test)] returns literals=None.
    """
    toks = lex(src)
    n = len(toks)
    lits = []
    test_mods = []
    fn_stack = []          # (name, brace_depth_at_open)
    frames = []            # stack of (opener, callee, is_macro, frame_id)
    brace_depth = 0
    pending_fn = None
    frame_seq = 0
    i = 0
    pending_skip = False
    pending_path = None
    while i < n:
        t = toks[i]
        k = t[0]
        if k == "p" and t[1] == "#":
            # attribute
            j = i + 1
            inner = False
            if j < n and toks[j][:2] == ("p", "!"):
                inner = True
                j += 1
            if j < n and toks[j][:2] == ("p", "["):
                close = match_close(toks, j)
                if attr_is_test_only(toks, j + 1, close):
                    if inner:
                        return None, test_mods
                    pending_skip = True
                else:
                    # keep strings only of thiserror's #[error("..")] / strum
                    a = toks[j + 1] if j + 1 < close else None
                    if a is not None and a[0] == "id" and a[1] == "path" and j + 3 < close and toks[j + 3][0] == "str":
                        pending_path = toks[j + 3][1]
                    if a is not None and a[0] == "id" and a[1] in ("error", "strum"):
                        fnn = fn_stack[-1][0] if fn_stack else ""
                        for q in range(j + 1, close):
                            if toks[q][0] == "str":
                                lits.append(Lit(toks[q][1], toks[q][2], fnn,
                                                a[1] + "-attr", a[1] == "error", toks[q][3], True, -1))
                i = close + 1
                continue
        if pending_skip and not (k == "p" and t[1] == "#"):
            pending_skip = False
            # `#[cfg(test)] mod name;`
            j = i
            while j < n and toks[j][0] == "id" and toks[j][1] in ("pub", "crate", "super", "self", "in"):
                j += 1
                if j < n and toks[j][:2] == ("p", "("):
                    j = match_close(toks, j) + 1
            if j + 2 < n and toks[j][:2] == ("id", "mod") and toks[j + 2][:2] == ("p", ";"):
                test_mods.append((toks[j + 1][1], pending_path))
            pending_path = None
            i = skip_item(toks, i)
            continue
        if k == "id":
            if (t[1] == "mod" and i + 2 < n and toks[i + 1][0] == "id" and toks[i + 2][:2] == ("p", "{")
                    and TESTISH_MOD.match(toks[i + 1][1])):
                # inline `pub mod test_fixtures { .. }`: test infrastructure that cfg(test) does not remove
                i = match_close(toks, i + 2) + 1
                continue
            if t[1] == "fn" and i + 1 < n and toks[i + 1][0] == "id":
                pending_fn = toks[i + 1][1]
            i += 1
            continue
        if k == "p":
            c = t[1]
            if c in OPEN:
                callee, is_macro = "", False
                if c in "([":
                    # identify callee: `name!(`, `.name(`, `name(`, `Path::name(`
                    p = i - 1
                    if p >= 0 and toks[p][:2] == ("p", "!") and p - 1 >= 0 and toks[p - 1][0] == "id":
                        callee, is_macro = toks[p - 1][1], True
                    elif p >= 0 and toks[p][0] == "id":
                        callee = toks[p][1]
                    elif p >= 0 and toks[p][:2] == ("p", ">"):
                        # turbofish name::<T>(
                        q = p
                        depth = 0
                        lim = max(-1, p - 40)
                        while q > lim:
                            if toks[q][:2] == ("p", ">"):
                                depth += 1
                            elif toks[q][:2] == ("p", "<"):
                                depth -= 1
                                if depth == 0:
                                    break
                            q -= 1
                        if q > lim and q >= 3 and toks[q - 1][:2] == ("p", ":") and toks[q - 2][:2] == ("p", ":") and toks[q - 3][0] == "id":
                            callee = toks[q - 3][1]
                elif c == "{":
                    p = i - 1
                    if p >= 1 and toks[p][:2] == ("p", "!") and toks[p - 1][0] == "id":
                        callee, is_macro = toks[p - 1][1], True
                frame_seq += 1
                frames.append((c, callee, is_macro, frame_seq))
                if c == "{":
                    brace_depth += 1
                    if pending_fn is not None:
                        fn_stack.append((pending_fn, brace_depth))
                        pending_fn = None
            elif c in CLOSE:
                if frames:
                    frames.pop()
                if c == "}":
                    if fn_stack and fn_stack[-1][1] == brace_depth:
                        fn_stack.pop()
                    brace_depth -= 1
            elif c == ";" and pending_fn is not None and (not frames or frames[-1][0] != "("):
                pending_fn = None   # trait method without body
            i += 1
            continue
        if k == "str":
            callee, is_macro, fid = "", False, -1
            if frames:
                top = frames[-1]
                callee, is_macro, fid = top[1], top[2], top[3]
            if callee not in SKIP_CALLEE:
                fnn = fn_stack[-1][0] if fn_stack else ""
                fmt = is_macro and (callee not in NONFORMAT_MACROS or callee == "concat")
                lits.append(Lit(t[1], t[2], fnn, callee + ("!" if is_macro else ""), fmt, t[3], False, fid))
            i += 1
            continue
        i += 1
    # fold concat!(...) groups
    out = []
    concat = {}
    for l in lits:
        if l.ctx == "concat!":
            if l.frame in concat:
                concat[l.frame].text += l.text
                continue
            concat[l.frame] = l
        out.append(l)
    return out, test_mods
