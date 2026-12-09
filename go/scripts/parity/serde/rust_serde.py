#!/usr/bin/env python3
"""Extract the serde shape of every production Rust type that derives (or
hand-implements) Serialize/Deserialize.

Usage: python3 -I rust_serde.py <rust-root> [<commit>] > rust_shapes.json
(run.py passes the tree of the commit go/RUST_TARGET names)

Stdlib only. It is a purpose-built scanner, not a Rust parser: it strips
comments, walks items (recursing into inline `mod`, skipping `#[cfg(test)]`
modules and function/impl bodies), and reads struct/enum bodies and
`#[serde(...)]` attributes. Everything it cannot interpret is recorded
(`custom`, `unparsed`) rather than guessed.
"""
import json
import os
import re
import sys

KEYWORD_ITEMS = {
    "struct", "enum", "mod", "impl", "fn", "const", "static", "use", "type",
    "trait", "union", "extern", "unsafe", "async", "macro_rules", "pub",
}


# ----------------------------------------------------------------- lexing
def clean(src):
    """Blank out comments, keeping newlines and string contents."""
    out = []
    i, n = 0, len(src)
    while i < n:
        c = src[i]
        if c == "/" and i + 1 < n and src[i + 1] == "/":
            j = src.find("\n", i)
            j = n if j < 0 else j
            out.append(" " * (j - i))
            i = j
        elif c == "/" and i + 1 < n and src[i + 1] == "*":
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
            out.append(re.sub(r"[^\n]", " ", src[i:j]))
            i = j
        elif c == '"' or (c in "rb" and re.match(r'(b?r#*"|b")', src[i:i + 12]) and
                          (i == 0 or not (src[i - 1].isalnum() or src[i - 1] == "_"))):
            m = re.match(r'b?(r(#*))?"', src[i:i + 12])
            raw = m.group(1) is not None
            hashes = m.group(2) or ""
            j = i + m.end()
            if raw:
                end = src.find('"' + hashes, j)
                end = n if end < 0 else end + 1 + len(hashes)
                j = end
            else:
                while j < n and src[j] != '"':
                    j += 2 if src[j] == "\\" else 1
                j += 1
            out.append(src[i:j])
            i = j
        elif c == "'":
            if i + 1 < n and src[i + 1] == "\\":
                j = src.find("'", i + 3)
                j = n if j < 0 else j + 1
                out.append(src[i:j])
                i = j
            elif i + 2 < n and src[i + 2] == "'":
                out.append(src[i:i + 3])
                i += 3
            else:
                out.append(c)
                i += 1
        else:
            out.append(c)
            i += 1
    return "".join(out)


def skip_string(t, i):
    """t[i] starts a string literal; return index after it."""
    m = re.match(r'b?(r(#*))?"', t[i:i + 12])
    raw = m.group(1) is not None
    hashes = m.group(2) or ""
    j = i + m.end()
    if raw:
        end = t.find('"' + hashes, j)
        return len(t) if end < 0 else end + 1 + len(hashes)
    while j < len(t) and t[j] != '"':
        j += 2 if t[j] == "\\" else 1
    return j + 1


def string_start(t, i):
    c = t[i]
    if c == '"':
        return True
    if c in "rb" and (i == 0 or not (t[i - 1].isalnum() or t[i - 1] == "_")):
        return re.match(r'(b?r#*"|b")', t[i:i + 12]) is not None
    return False


def match_close(t, i):
    """t[i] is an opener; return index of its closer (strings skipped)."""
    pairs = {"(": ")", "[": "]", "{": "}"}
    stack = [pairs[t[i]]]
    j = i + 1
    n = len(t)
    while j < n and stack:
        c = t[j]
        if string_start(t, j):
            j = skip_string(t, j)
            continue
        if c == "'" and j + 2 < n and (t[j + 1] == "\\" or t[j + 2] == "'"):
            k = t.find("'", j + 2 if t[j + 1] != "\\" else j + 3)
            j = k + 1 if k > 0 else j + 1
            continue
        if c in pairs:
            stack.append(pairs[c])
        elif c == stack[-1]:
            stack.pop()
        j += 1
    return j - 1


def split_top(s, sep=","):
    """Split on top-level separators (outside (), [], {}, <> and strings)."""
    parts, depth, cur, i = [], 0, [], 0
    while i < len(s):
        c = s[i]
        if string_start(s, i):
            j = skip_string(s, i)
            cur.append(s[i:j])
            i = j
            continue
        if c in "([{<":
            depth += 1
        elif c in ")]}>":
            if c == ">" and i > 0 and s[i - 1] == "-":
                pass  # the arrow in `-> T`
            else:
                depth -= 1
        if c == sep and depth == 0:
            parts.append("".join(cur))
            cur = []
        else:
            cur.append(c)
        i += 1
    rest = "".join(cur)
    if rest.strip():
        parts.append(rest)
    return parts


# --------------------------------------------------------- serde attributes
def parse_meta(inner):
    """Parse the inside of serde(...): a list of (name, value) pairs. A value
    is a string, a dict for `name(a = "x", b = "y")`, or True."""
    items = []
    for part in split_top(inner):
        part = part.strip()
        if not part:
            continue
        m = re.match(r"([A-Za-z_][A-Za-z0-9_]*)\s*(.*)$", part, re.S)
        if not m:
            items.append((part, True))
            continue
        name, rest = m.group(1), m.group(2).strip()
        if rest.startswith("="):
            v = rest[1:].strip()
            if v.startswith('"') and v.endswith('"'):
                v = v[1:-1]
            items.append((name, v))
        elif rest.startswith("("):
            sub = {}
            for k, v in parse_meta(rest[1:-1]):
                sub[k] = v
            items.append((name, sub))
        else:
            items.append((name, True))
    return items


def serde_attrs(attrs):
    """Merge all #[serde(...)] (also inside cfg_attr) into one dict."""
    merged = {"_cfg_attr": False}
    for a in attrs:
        body = a.strip()
        mm = re.match(r"cfg_attr\((.*)\)$", body, re.S)
        if mm:
            parts = split_top(mm.group(1))
            for p in parts[1:]:
                p = p.strip()
                if p.startswith("serde("):
                    merged["_cfg_attr"] = True
                    body = p
                    break
            else:
                continue
        if not body.startswith("serde("):
            continue
        inner = body[len("serde("):-1]
        for k, v in parse_meta(inner):
            if k in ("rename", "rename_all", "rename_all_fields"):
                if isinstance(v, dict):
                    merged[k + "__ser"] = v.get("serialize")
                    merged[k + "__de"] = v.get("deserialize")
                else:
                    merged[k + "__ser"] = v
                    merged[k + "__de"] = v
            elif k == "alias":
                merged.setdefault("alias", []).append(v)
            else:
                merged[k] = v
    return merged


def apply_rename_rule(name, rule, is_variant):
    if not rule:
        return name
    if is_variant:
        words = re.findall(r"[A-Z][a-z0-9]*|[a-z0-9]+", name)
        # Rust variant names are PascalCase; split on capitals like serde.
        words = re.findall(r"[A-Z][^A-Z]*|^[^A-Z]+", name)
    else:
        words = name.split("_")
    words = [w for w in words if w]
    if rule == "lowercase":
        return "".join(words).lower() if not is_variant else name.lower()
    if rule == "UPPERCASE":
        return name.upper()
    if rule == "PascalCase":
        return "".join(w[:1].upper() + w[1:] for w in words) if not is_variant else name
    if rule == "camelCase":
        p = "".join(w[:1].upper() + w[1:] for w in words)
        return p[:1].lower() + p[1:]
    if rule == "snake_case":
        return "_".join(w.lower() for w in words) if is_variant else name
    if rule == "SCREAMING_SNAKE_CASE":
        return "_".join(w.upper() for w in words)
    if rule == "kebab-case":
        return "-".join(w.lower() for w in words)
    if rule == "SCREAMING-KEBAB-CASE":
        return "-".join(w.upper() for w in words)
    return name + "?unknown-rule:" + rule


def ident(s):
    return s[2:] if s.startswith("r#") else s


# ------------------------------------------------------------ item parsing
def read_attrs(t, i, n):
    """Read consecutive outer attributes starting at i."""
    attrs = []
    while True:
        while i < n and t[i].isspace():
            i += 1
        if t.startswith("#![", i):
            j = match_close(t, i + 2)
            i = j + 1
            continue
        if t.startswith("#[", i):
            j = match_close(t, i + 1)
            attrs.append(t[i + 2:j].strip())
            i = j + 1
            continue
        return attrs, i


def line_of(t, i):
    return t.count("\n", 0, i) + 1


def parse_fields_named(body):
    fields = []
    for part in split_top(body):
        attrs, k = read_attrs(part, 0, len(part))
        rest = part[k:].strip()
        rest = re.sub(r"^pub(\([^)]*\))?\s+", "", rest)
        m = re.match(r"(r#)?([A-Za-z_][A-Za-z0-9_]*)\s*:\s*(.*)$", rest, re.S)
        if not m:
            if rest:
                fields.append({"unparsed": rest[:80]})
            continue
        fields.append({
            "rust": m.group(2),
            "type": re.sub(r"\s+", " ", m.group(3).strip()),
            "attrs": serde_attrs(attrs),
        })
    return fields


def parse_fields_tuple(body):
    fields = []
    for idx, part in enumerate(split_top(body)):
        attrs, k = read_attrs(part, 0, len(part))
        rest = part[k:].strip()
        rest = re.sub(r"^pub(\([^)]*\))?\s+", "", rest)
        fields.append({"rust": str(idx), "type": re.sub(r"\s+", " ", rest),
                       "attrs": serde_attrs(attrs)})
    return fields


def parse_variants(body):
    out = []
    for part in split_top(body):
        attrs, k = read_attrs(part, 0, len(part))
        rest = part[k:].strip()
        if not rest:
            continue
        m = re.match(r"(r#)?([A-Za-z_][A-Za-z0-9_]*)\s*(.*)$", rest, re.S)
        name, tail = m.group(2), m.group(3).strip()
        v = {"rust": name, "attrs": serde_attrs(attrs)}
        if tail.startswith("{"):
            v["kind"] = "struct"
            v["fields"] = parse_fields_named(tail[1:match_close(tail, 0)])
        elif tail.startswith("("):
            v["kind"] = "tuple"
            v["fields"] = parse_fields_tuple(tail[1:match_close(tail, 0)])
        else:
            v["kind"] = "unit"
            v["fields"] = []
        out.append(v)
    return out


def derives_of(attrs):
    names = []
    for a in attrs:
        m = re.match(r"derive\((.*)\)$", a, re.S)
        if m:
            names += [x.strip().split("::")[-1] for x in split_top(m.group(1))]
        m = re.match(r"cfg_attr\((.*)\)$", a, re.S)
        if m:
            for p in split_top(m.group(1))[1:]:
                p = p.strip()
                mm = re.match(r"derive\((.*)\)$", p, re.S)
                if mm:
                    names += ["cfg_attr:" + x.strip().split("::")[-1]
                              for x in split_top(mm.group(1))]
    return names


def cfg_is_test(attrs):
    for a in attrs:
        if re.match(r"cfg\(", a) and re.search(r"\btest\b", a) and "not(test" not in a.replace(" ", ""):
            return True
    return False


def item_end(t, i, n, brace_item):
    """Return index after the item starting at i."""
    depth = 0
    j = i
    while j < n:
        c = t[j]
        if string_start(t, j):
            j = skip_string(t, j)
            continue
        if c == "'" and j + 2 < n and (t[j + 1] == "\\" or t[j + 2] == "'"):
            k = t.find("'", j + 2 if t[j + 1] != "\\" else j + 3)
            j = k + 1 if k > 0 else j + 1
            continue
        if c in "([{":
            close = match_close(t, j)
            if c == "{" and depth == 0 and brace_item:
                return close + 1
            j = close + 1
            continue
        if c == ";" and depth == 0:
            return j + 1
        j += 1
    return n


class Scanner:
    def __init__(self, path, rel, crate):
        self.path, self.rel, self.crate = path, rel, crate
        self.types = []
        self.manual = []
        self.test_mods = []   # file-based test modules (names)
        self.file_mods = []   # (name, attrs) of `mod x;`
        self.local_derives = []

    def scan(self, t, i, n, modpath):
        while i < n:
            attrs, i = read_attrs(t, i, n)
            if i >= n:
                break
            start = i
            m = re.match(r"(pub(\s*\([^)]*\))?\s+)?", t[i:])
            j = i + m.end()
            kw = re.match(r"(unsafe\s+|async\s+|const\s+|extern\s+(\"[^\"]*\"\s+)?|default\s+)*"
                          r"(struct|enum|mod|impl|fn|const|static|use|type|trait|union|macro_rules|macro|extern)\b", t[j:])
            if not kw:
                # stray token: skip to next ; or }
                e = item_end(t, i, n, True)
                i = max(e, i + 1)
                continue
            word = kw.group(3)
            test = cfg_is_test(attrs)
            if word in ("struct", "enum"):
                end = item_end(t, j, n, True)
                header_start = j + kw.end()
                if not test:
                    self.parse_type(t, word, header_start, end, attrs, modpath, line_of(t, start))
                i = end
            elif word == "mod":
                mm = re.match(r"mod\s+(r#)?([A-Za-z_][A-Za-z0-9_]*)\s*([;{])", t[j + len(kw.group(0)) - 3:])
                mm = re.match(r"\s*mod\s+(r#)?([A-Za-z_][A-Za-z0-9_]*)\s*([;{])", t[j:])
                name, term = mm.group(2), mm.group(3)
                body_open = j + mm.end() - 1
                if term == ";":
                    self.file_mods.append((name, attrs, test))
                    i = body_open + 1
                else:
                    close = match_close(t, body_open)
                    if not test:
                        self.scan(t, body_open + 1, close, modpath + [name])
                    i = close + 1
            elif word == "impl":
                end = item_end(t, j, n, True)
                header = t[j:t.find("{", j)] if "{" in t[j:end] else t[j:end]
                mm = re.match(r"impl\s*(<.*?>)?\s*(?:::)?(?:serde::)?(?:ser::|de::)?(Serialize|Deserialize)\b(?:<[^>]*>)?\s+for\s+([A-Za-z_][A-Za-z0-9_:]*)", re.sub(r"\s+", " ", header))
                if mm and not test:
                    self.manual.append({"trait": mm.group(2), "type": mm.group(3).split("::")[-1],
                                        "line": line_of(t, start), "file": self.rel})
                if not test:
                    self.count_local(t[j:end], t, j)
                    self.scan_body(t, j, end, modpath)
                i = end
            elif word in ("fn", "trait", "macro_rules", "macro"):
                end = item_end(t, j, n, True)
                if not test:
                    self.count_local(t[j:end], t, j, in_macro=word.startswith("macro"))
                    if word == "fn":
                        self.scan_body(t, j, end, modpath)
                i = end
            else:
                i = item_end(t, j, n, word in ("extern",))
        return

    def scan_body(self, t, start, end, modpath):
        """Find serde types declared inside a fn or impl body."""
        o = start
        while o < end and t[o] != "{":
            if t[o] in "([":
                o = match_close(t, o)
            o += 1
        if o >= end:
            return
        close = match_close(t, o)
        before = len(self.types)
        self.scan(t, o + 1, close, modpath + ["<local>"])
        for rec in self.types[before:]:
            rec["local"] = True

    def count_local(self, body, t, offset, in_macro=False):
        for m in re.finditer(r"derive\([^)]*\b(Serialize|Deserialize)\b", body):
            ln = line_of(t, offset + m.start())
            rest = body[m.end():m.end() + 400]
            nm = re.search(r"\b(?:struct|enum)\s+([A-Za-z_][A-Za-z0-9_]*)", rest)
            self.local_derives.append({"file": self.rel, "line": ln,
                                       "name": nm.group(1) if nm else "?",
                                       "where": "macro" if in_macro else "fn/impl/trait body"})

    def parse_type(self, t, word, hs, end, attrs, modpath, line):
        ders = derives_of(attrs)
        has_ser = "Serialize" in ders or "cfg_attr:Serialize" in ders
        has_de = "Deserialize" in ders or "cfg_attr:Deserialize" in ders
        if not (has_ser or has_de):
            return
        mm = re.match(r"\s*(r#)?([A-Za-z_][A-Za-z0-9_]*)", t[hs:end])
        name = mm.group(2)
        p = hs + mm.end()
        # generics
        rest = t[p:end]
        generic = False
        if rest.lstrip().startswith("<"):
            generic = True
            q = p + (len(rest) - len(rest.lstrip()))
            depth = 0
            while q < end:
                if t[q] == "<":
                    depth += 1
                elif t[q] == ">" and t[q - 1] != "-":
                    depth -= 1
                    if depth == 0:
                        break
                q += 1
            p = q + 1
        # find body opener: first ( or { at depth 0 after p, or ;
        q = p
        while q < end and t[q] not in "({;":
            q += 1
        rec = {
            "name": name, "kind": word, "file": self.rel, "line": line,
            "mod": modpath, "generic": generic,
            "ser": has_ser, "de": has_de,
            "derives_cfg_attr": any(d.startswith("cfg_attr:") for d in ders),
            "attrs": serde_attrs(attrs),
            "crate": self.crate,
        }
        if q >= end or t[q] == ";":
            rec["shape"] = "unit"
            rec["fields"] = []
        elif t[q] == "(":
            close = match_close(t, q)
            rec["shape"] = "tuple"
            rec["fields"] = parse_fields_tuple(t[q + 1:close])
        else:
            close = match_close(t, q)
            body = t[q + 1:close]
            if word == "struct":
                rec["shape"] = "struct"
                rec["fields"] = parse_fields_named(body)
            else:
                rec["shape"] = "enum"
                rec["variants"] = parse_variants(body)
        self.types.append(rec)


def crate_of(rel):
    return rel.split("/")[0]


def collect_files(root):
    files = []
    for crate in sorted(os.listdir(root)):
        if not (crate.startswith("mj-") or crate == "voice-worker"):
            continue
        src = os.path.join(root, crate, "src")
        if not os.path.isdir(src):
            continue
        for dp, dns, fns in os.walk(src):
            dns.sort()
            for f in sorted(fns):
                if f.endswith(".rs"):
                    files.append(os.path.join(dp, f))
    return files


def main():
    root = os.path.abspath(sys.argv[1])
    commit = sys.argv[2] if len(sys.argv) > 2 else "unknown"
    files = collect_files(root)
    test_files = set()
    scanners = {}
    for path in files:
        rel = os.path.relpath(path, root)
        src = open(path, encoding="utf-8").read()
        if not re.search(r"Serialize|Deserialize|macro_rules", src):
            scanners[path] = None
            continue
        t = clean(src)
        sc = Scanner(path, rel, crate_of(rel))
        sc.scan(t, 0, len(t), [])
        scanners[path] = sc
    # file-based modules gated by cfg(test): mark whole files
    # (needs a pass over every file, including ones without serde)
    for path in files:
        src = open(path, encoding="utf-8").read()
        t = clean(src)
        base = os.path.basename(path)
        d = os.path.dirname(path)
        subdir = d if base in ("mod.rs", "lib.rs", "main.rs") else os.path.join(d, base[:-3])
        for m in re.finditer(r"((?:#\[[^\]]*\]\s*)+)(?:pub(?:\([^)]*\))?\s+)?mod\s+([A-Za-z_][A-Za-z0-9_]*)\s*;", t):
            attrs = re.findall(r"#\[([^\]]*)\]", m.group(1))
            pathattr = [a for a in attrs if a.startswith("path")]
            if not cfg_is_test(attrs):
                continue
            name = m.group(2)
            for cand in (os.path.join(subdir, name + ".rs"), os.path.join(subdir, name, "mod.rs")):
                if os.path.exists(cand):
                    test_files.add(cand)
    types, manual, local = [], [], []
    # Types a macro generates cannot be read from the macro definition; the
    # one serde type that is (`key_actions!` in config/keys.rs) is rebuilt
    # from its invocation.
    keys_path = os.path.join(root, "mj-core", "src", "config", "keys.rs")
    if os.path.exists(keys_path):
        kt = clean(open(keys_path, encoding="utf-8").read())
        m = re.search(r"\nkey_actions!\s*\{(.*?)\n\}", kt, re.S)
        if m:
            fields = [{"rust": "prefix", "type": "String", "attrs": {"_cfg_attr": False}}]
            for fm in re.finditer(r"(\w+)\s*/\s*(\w+)\s*=", m.group(1)):
                fields.append({"rust": fm.group(2), "type": "BindingConfig", "attrs": {"_cfg_attr": False}})
            types.append({"name": "KeysConfig", "kind": "struct", "file": "mj-core/src/config/keys.rs",
                          "line": line_of(kt, kt.index("key_actions!")), "mod": [], "generic": False, "ser": True, "de": True,
                          "derives_cfg_attr": False, "attrs": {"_cfg_attr": False, "default": True}, "crate": "mj-core",
                          "shape": "struct", "fields": fields, "macro": True})
    skipped_test_files = []
    for path, sc in scanners.items():
        if sc is None:
            continue
        # a file below a test module directory is a test file too
        if path in test_files or any(path.startswith(os.path.splitext(tf)[0] + os.sep) for tf in test_files):
            skipped_test_files.append(os.path.relpath(path, root))
            continue
        types += sc.types
        manual += sc.manual
        local += sc.local_derives
    json.dump({"rust_commit": commit, "types": types, "manual_impls": manual, "local_or_macro_derives": local,
               "test_files_skipped": sorted(skipped_test_files)}, sys.stdout, indent=1)


if __name__ == "__main__":
    main()
