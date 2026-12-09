#!/usr/bin/env python3
"""String-literal parity inventory: Rust production literals vs the Go port.

Usage (from anywhere):
    python3 -I go/scripts/parity/strings/run.py [--repo ROOT] [--out DIR] [--no-fuzzy] [--check]

Reads Rust production code (all workspace crates, test-only items removed) and
Go production code under go/, normalises format placeholders, matches every
Rust literal against Go literals, and writes into --out:
    summary.md        per-crate table + class counts
    unmatched.tsv     the work list: Rust literals with no Go counterpart and no verdict yet
    triaged.tsv       literals with a hand-checked verdict from triage.tsv
    matched_elsewhere.tsv, partial.tsv, rust_literals.tsv.gz, go_literals.tsv.gz
Deterministic: no clock, sorted output.  Stdlib only.
"""
import argparse
import bisect
import difflib
import gzip
import hashlib
import io
import json
import os
import pathlib
import re
import sys
from collections import Counter, defaultdict

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))  # go/scripts/parity
import extras  # noqa: E402
import golex  # noqa: E402
import rustlex  # noqa: E402
from rust_source import rust_source  # noqa: E402

# ---- crate / package mapping -------------------------------------------------

def go_pkgs_for_crate(crate):
    if crate == "mj-cli":
        return ["internal/cli", "cmd/mj"]
    if crate == "mj-worker-bin":
        return ["internal/workerbin", "cmd/mj-worker"]
    if crate == "voice-worker":
        return ["voice-worker"]
    if crate == "mj-import":
        return ["internal/mjimport"]
    if crate == "mj-client":
        # internal/wiretypes holds the wire types the store shares with the client.
        return ["internal/client", "internal/wiretypes"]
    return ["internal/" + crate[3:].replace("-", "")]


def go_pkg_of(relpath):
    """relpath is relative to go/."""
    parts = relpath.split("/")
    if parts[0] == "internal" and len(parts) >= 3:
        return "internal/" + parts[1]
    if parts[0] == "cmd" and len(parts) >= 3:
        return "cmd/" + parts[1]
    if parts[0] == "voice-worker":
        return "voice-worker"
    return parts[0]


# ---- file collection -----------------------------------------------------------

def rust_crates(repo):
    out = []
    for d in sorted(os.listdir(repo)):
        if (d.startswith("mj-") or d == "voice-worker") and os.path.isfile(os.path.join(repo, d, "Cargo.toml")):
            out.append(d)
    return out


def rust_files(repo, crate, tracked):
    base = os.path.join(repo, crate)
    res = []
    for root, dirs, files in os.walk(base):
        dirs[:] = sorted(d for d in dirs if d not in ("tests", "benches", "examples", "target", "node_modules"))
        for f in sorted(files):
            if f.endswith(".rs") and f != "build.rs" and os.path.relpath(os.path.join(root, f), repo) in tracked:
                res.append(os.path.join(root, f))
    return res


def mod_candidates(path, name, path_attr):
    d = os.path.dirname(path)
    if path_attr:
        return [os.path.normpath(os.path.join(d, path_attr))]
    base = os.path.basename(path)
    if base in ("mod.rs", "lib.rs", "main.rs"):
        sub = d
    else:
        sub = os.path.join(d, base[:-3])
    return [os.path.join(sub, name + ".rs"), os.path.join(sub, name, "mod.rs")]


# Test infrastructure that is `pub` (so cfg(test) does not remove it) but only
# helps tests.  test_hooks.rs is kept: production code can reach its hooks.
NAME_TESTISH = re.compile(r"(^|_)tests?\.rs$|_tests\.rs$|test_support|test_fixtures|test_log\.rs|test_isolation|(^|_)mocks?(_|\.rs$)")


def collect_rust(repo, tracked):
    collect_rust.includes = []
    """Return (literals, excluded_files, name_flagged) honouring cfg(test) mods."""
    per_file = {}
    excluded = set()          # files or dirs excluded because of cfg(test) mod decl
    whole_file_test = set()
    for crate in rust_crates(repo):
        for p in rust_files(repo, crate, tracked):
            with open(p, encoding="utf-8") as fh:
                src = fh.read()
            lits, mods = rustlex.extract(src)
            if lits is None:
                whole_file_test.add(p)
                lits = []
            per_file[p] = (crate, lits)
            for name, pa in mods:
                for c in mod_candidates(p, name, pa):
                    excluded.add(c)
                    if c.endswith(".rs"):
                        excluded.add(c[:-3] + os.sep)       # submodule dir
    def is_excl(p):
        if p in whole_file_test or p in excluded:
            return True
        for e in excluded:
            if e.endswith(os.sep) and p.startswith(e):
                return True
        return False
    out = []
    includes = []
    excl_files = []
    name_flagged = []
    for p, (crate, lits) in sorted(per_file.items()):
        rel = os.path.relpath(p, repo)
        if is_excl(p):
            excl_files.append(rel)
            continue
        if NAME_TESTISH.search(os.path.basename(p)):
            name_flagged.append(rel)
            continue
        for l in lits:
            if l.ctx in ("include_str!", "include_bytes!", "include!"):
                includes.append((crate, rel, l.line, os.path.normpath(os.path.join(os.path.dirname(p), l.text))))
                continue
            out.append(dict(crate=crate, file=rel, line=l.line, fn=l.fn, ctx=l.ctx,
                            fmt=l.fmt, rawkind=l.rawkind, text=l.text))
    collect_rust.includes = includes
    return out, excl_files, name_flagged


GO_SKIP_DIRS = {"testdata", "scripts", "vendor", "node_modules"}
# Go test infrastructure that lives in non-_test.go files (the Rust twins are excluded too).
GO_TESTISH = re.compile(r"(test_fixtures|test_support|_tests\.go$|test_log\.go$|test_isolation)")
GO_SKIP_PKG = {"cmd/jev_evidence_probe", "cmd/summary_probe"}


def collect_go(repo):
    gobase = os.path.join(repo, "go")
    out = []
    files = 0
    go_testish = []
    collect_go.testish = go_testish
    for root, dirs, fs in os.walk(gobase):
        dirs[:] = sorted(d for d in dirs if d not in GO_SKIP_DIRS and d != "bin")
        for f in sorted(fs):
            if not f.endswith(".go") or f.endswith("_test.go"):
                continue
            p = os.path.join(root, f)
            rel = os.path.relpath(p, gobase)
            pkg = go_pkg_of(rel)
            if pkg in GO_SKIP_PKG:
                continue
            if GO_TESTISH.search(f):
                go_testish.append(rel)
                continue
            with open(p, encoding="utf-8") as fh:
                src = fh.read()
            files += 1
            for text, line, fn, kind in golex.extract(src):
                out.append(dict(pkg=pkg, file=rel, line=line, fn=fn, kind=kind, text=text))
    return out, files


# ---- normalisation ----------------------------------------------------------------

RUST_PH = re.compile(r"\{\{|\}\}|\{(?:[A-Za-z_][A-Za-z0-9_.]*|\d+)?(?::[^{}]*)?\}")
GO_PH = re.compile(r"%%|%[#+\- 0]*(?:\*|\d+)?(?:\.(?:\*|\d+))?(?:\[\d+\])?[vTtbcdoOqxXUeEfFgGspw]")
WSRE = re.compile(r"\s+")
SQLRE = re.compile(r"^\s*(?:select|insert|update|delete|create|alter|drop|pragma|with|replace|begin|commit|rollback|savepoint|release|vacuum|analyze|reindex|attach|detach)\b", re.I)
SQL_STRONG = re.compile(r"\b(from|into|set|table|index|values|where|trigger|view)\b", re.I)


STRFTIME_MAP = [("%:z", "-07:00"), ("%.3f", ".000"), ("%.f", ".999999999"), ("%-d", "2"), ("%-m", "1"),
                ("%-H", "15"), ("%Y", "2006"), ("%y", "06"), ("%m", "01"), ("%d", "02"), ("%e", "_2"),
                ("%H", "15"), ("%I", "03"), ("%M", "04"), ("%S", "05"), ("%P", "pm"), ("%p", "PM"),
                ("%b", "Jan"), ("%B", "January"), ("%a", "Mon"), ("%A", "Monday"), ("%Z", "MST"), ("%z", "-0700")]


def strftime_to_go(fmt):
    """chrono/strftime format -> Go reference-time layout."""
    out, i = "", 0
    while i < len(fmt):
        for src, dst in STRFTIME_MAP:
            if fmt.startswith(src, i):
                out += dst
                i += len(src)
                break
        else:
            out += fmt[i]
            i += 1
    return out


def rust_norm(text, fmt):
    if not fmt:
        return text
    def sub(m):
        s = m.group(0)
        if s == "{{":
            return "{"
        if s == "}}":
            return "}"
        return "\0"
    return RUST_PH.sub(sub, text)


def go_norm(text):
    def sub(m):
        return "%" if m.group(0) == "%%" else "\0"
    return GO_PH.sub(sub, text)


def collapse(s):
    return WSRE.sub(" ", s).strip()


def is_sql(text):
    return bool(SQLRE.match(text)) and bool(SQL_STRONG.search(text)) or text.lstrip().upper().startswith("PRAGMA ")


def sqlkey(s):
    s = collapse(s).lower()
    s = re.sub(r"\s*([(),=<>])\s*", r"\1", s)
    return s.rstrip(";")


TRAIL = re.compile(r"(?:: ?|, | - | \()\0\)?$")


def variants(key):
    """key plus the form with a trailing wrapped-cause placeholder removed."""
    out = [key]
    k = TRAIL.sub("", key)
    if k != key and k:
        out.append(k)
    return out


def core(s):
    return collapse(s.replace("\0", " "))


def fragments(s):
    return [collapse(f) for f in s.split("\0") if collapse(f)]


# ---- matching ---------------------------------------------------------------------

class GoIndex:
    def __init__(self, lits):
        self.lits = lits
        self.exact = defaultdict(list)          # key -> [idx]
        self.pkg_text = {}                      # pkg -> (bigtext, starts, idxs)
        self.pkg_idx = defaultdict(list)
        self.all_idx = list(range(len(lits)))
        for i, l in enumerate(lits):
            raw = collapse(l["text"])
            proc = collapse(go_norm(l["text"]))
            l["_raw"], l["_proc"] = raw, proc
            for v in variants(raw):
                self.exact[v].append(i)
            if proc != raw:
                for v in variants(proc):
                    self.exact[v].append(i)
            if l["text"].startswith(("json:", "toml:", "serde:", "yaml:")) or ':"' in l["text"] and "`" not in l["text"]:
                for m in TAGRE.finditer(l["text"]):
                    self.exact[m.group(1)].append(i)
            if is_sql(l["text"]):
                self.exact["SQL:" + sqlkey(go_norm(l["text"]))].append(i)
            self.pkg_idx[l["pkg"]].append(i)
        self.big_all = self._big(self.all_idx)
        for pkg, idxs in self.pkg_idx.items():
            self.pkg_text[pkg] = self._big(idxs)
        self.lines = set()
        for l in lits:
            for ln in l["text"].split("\n"):
                c = collapse(go_norm(ln))
                if len(c) >= 4:
                    self.lines.add(c)

    def _big(self, idxs):
        parts, starts, pos = [], [], 0
        for i in idxs:
            t = self.lits[i]["_proc"] + "\x01"
            starts.append(pos)
            parts.append(t)
            pos += len(t)
        return ("".join(parts), starts, idxs)

    def frag_match(self, frags, big):
        """All frags in order inside one literal of `big`; return literal idx or None."""
        text, starts, idxs = big
        longest = max(frags, key=len)
        pos = 0
        while True:
            p = text.find(longest, pos)
            if p < 0:
                return None
            k = bisect.bisect_right(starts, p) - 1
            end = text.find("\x01", p)
            lit = text[starts[k]:end]
            at = 0
            ok = True
            for f in frags:
                q = lit.find(f, at)
                if q < 0:
                    ok = False
                    break
                at = q + len(f)
            if ok:
                return idxs[k]
            pos = end + 1


TAGRE = re.compile(r'(?:json|toml|yaml|serde|mapstructure):"([^",]+)')


# Rust-only failure modes with no Go counterpart; counted, not verified one by one.
PLUMBING_CTX = {"context", "with_context", "anyhow!", "bail!", "ensure!", "format!", "warn!", "error!",
                "debug!", "info!", "other", "new", "Some", "Err", "expect_err"}
# spawn_blocking / thread join failures: Go goroutines have no JoinError.
JOIN_PLUMBING = re.compile(r"\b(task|panicked|panic|join|joined|thread|supervisor|reaper|runtime)\b.*\b(failed|panicked|stopped|ended|exited|disappeared|dropped)\b|\bthread\b|\btask\b$", re.I)
# .context("verb ...") wrappers around spawn/clone/build calls whose Go form cannot fail.
CONTEXT_PLUMBING = re.compile(r"^(join|spawn|start|build|clone|reap|wait for|duplicate|guess|read [a-z ]*(path|name|tar entries|link|entry type|orientation)|load [a-z_ ]*)\b", re.I)
# Option/Result plumbing Go cannot fail at: take() of a piped stdio, non-UTF-8 OsStr, Path::parent.
OPTION_PLUMBING = re.compile(r"(stdin|stdout|stderr|pipe)( is| was)? (missing|unavailable)|missing (captured |supervised |subprocess )?(stdin|stdout|stderr)|(is|are) not UTF-8|has no (parent|file name|process ID|directory)|\boverflow\b|exceeds (the )?(transfer|addressable)", re.I)
# Debug logs written when a oneshot/mpsc send finds the receiver gone.
CHANNEL_PLUMBING = re.compile(r"(responder|receiver|waiter|channel|consumer)( was already| was| is)? (already )?closed", re.I)
# chrono format strings: Go uses reference-time layouts, checked by hand.
STRFTIME = re.compile(r"^(?:%[-A-Za-z:.0-9]+[ :,/T()-]*)+(?:Z| UTC)?$")

# Callees whose string argument is Rust-only plumbing: Debug/serde derive
# helpers and thread names (Go has goroutines).
RUST_ONLY_CTX = {"debug_struct", "debug_tuple", "debug_list", "debug_map", "field", "serialize_field",
                 "serialize_struct", "serialize_struct_variant", "serialize_tuple_variant",
                 "serialize_unit_variant", "serialize_newtype_variant", "name", "finish_non_exhaustive",
                 "expecting", "invalid_value", "unknown_variant", "unknown_field", "missing_field",
                 "duplicate_field", "custom"}


def classify_kind(r):
    t = r["text"]
    if r["ctx"] in ("error-attr",):
        return "error"
    c = r["ctx"]
    if is_sql(t):
        return "sql"
    if c in ("bail!", "anyhow!", "ensure!", "context", "with_context", "error-attr", "Err"):
        return "error"
    if c in ("println!", "eprintln!", "print!", "eprint!"):
        return "print"
    if c in ("info!", "warn!", "error!", "debug!", "trace!", "event!"):
        return "log"
    if c in ("panic!", "unreachable!", "todo!", "unimplemented!", "expect", "assert!", "assert_eq!",
             "assert_ne!", "debug_assert!", "debug_assert_eq!", "debug_assert_ne!"):
        return "panic"
    if c in ("write!", "writeln!"):
        return "display"
    if c in ("format!",):
        return "format"
    return "other"


def risk(r, klass):
    k = r["kind"]
    if k == "sql":
        return 0
    if k in ("error", "print", "log", "display", "format"):
        return 1
    if k == "other":
        return 2
    return 3     # panic / assertion text


def match_all(rust, gi):
    res = []
    for r in rust:
        norm = rust_norm(r["text"], r["fmt"])
        r["_norm"] = norm
        c = core(norm)
        r["kind"] = classify_kind(r)
        r["cls"] = None
        if not re.search(r"[A-Za-z0-9]", c) or len(c) < 2:
            r["cls"] = "trivial"
            res.append(r)
            continue
        key = collapse(norm)
        pkgs = r["_pkgs"]
        hits = []
        for v in variants(key):
            hits = gi.exact.get(v, [])
            if hits:
                break
        if r["kind"] == "sql":
            hits = hits + gi.exact.get("SQL:" + sqlkey(norm), [])
        if not hits and r["fmt"] is False and "{" in norm:
            hits = gi.exact.get(collapse(rust_norm(r["text"], True)), [])
        if hits:
            local = [h for h in hits if gi.lits[h]["pkg"] in pkgs]
            if local:
                r["cls"], r["go"] = "exact", gi.lits[local[0]]
            else:
                # An exact literal in another package is weak evidence; a substring
                # of a literal in the mapped package (KEY=value pairs, prefixes) is stronger.
                h = None
                frag = [collapse(f) for f in [key]]
                if len(key) >= 6:
                    for pkg in pkgs:
                        if pkg in gi.pkg_text:
                            h = gi.frag_match(frag, gi.pkg_text[pkg])
                            if h is not None:
                                break
                if h is not None:
                    r["cls"], r["go"] = "fragment", gi.lits[h]
                else:
                    r["cls"], r["go"] = "exact_elsewhere", gi.lits[hits[0]]
            res.append(r)
            continue
        frags = fragments(norm)
        total = sum(len(f) for f in frags)
        if frags and total >= 6:
            h = None
            for pkg in pkgs:
                if pkg in gi.pkg_text:
                    h = gi.frag_match(frags, gi.pkg_text[pkg])
                    if h is not None:
                        break
            if h is not None:
                r["cls"], r["go"] = "fragment", gi.lits[h]
                res.append(r)
                continue
            h = gi.frag_match(frags, gi.big_all) if total >= 12 else None
            if h is not None:
                r["cls"], r["go"] = "fragment_elsewhere", gi.lits[h]
                res.append(r)
                continue
        if "\n" in r["text"]:
            ls = [collapse(ln) for ln in norm.split("\n")]
            ls = [ln for ln in ls if len(ln) >= 6]
            if ls:
                found = sum(1 for ln in ls if ln in gi.lines)
                r["lines_found"] = (found, len(ls))
                if found == len(ls):
                    r["cls"] = "lines"
                    res.append(r)
                    continue
                if found / len(ls) >= 0.5:
                    r["cls"] = "partial"
                    res.append(r)
                    continue
        # Classes that need no per-literal verification (reported as counts).
        if (r["ctx"] in RUST_ONLY_CTX or "poisoned" in norm or r["fn"] == "expecting"):
            r["cls"] = "rust_specific"
        elif r["kind"] == "panic":
            r["cls"] = "invariant"
        elif STRFTIME.match(c):
            layout = strftime_to_go(c)
            h = gi.frag_match([layout], gi.big_all) if len(layout) >= 2 else None
            if h is not None:
                r["cls"], r["go"] = "strftime_present", gi.lits[h]
            else:
                r["cls"] = "strftime"
        elif r["ctx"] in PLUMBING_CTX and JOIN_PLUMBING.search(c):
            r["cls"] = "plumbing_join"
        elif r["ctx"] in ("context", "with_context") and CONTEXT_PLUMBING.search(c):
            r["cls"] = "plumbing_join"
        elif r["ctx"] in PLUMBING_CTX and OPTION_PLUMBING.search(c):
            r["cls"] = "plumbing_option"
        elif r["ctx"] in PLUMBING_CTX and CHANNEL_PLUMBING.search(c):
            r["cls"] = "plumbing_channel"
        elif " " not in c and len(c) <= 60:
            pieces = re.findall(r"[A-Za-z][A-Za-z0-9]{2,}", c)
            if pieces and all(gi.exact.get(pc) for pc in pieces):
                r["cls"] = "token_pieces"
            else:
                r["cls"] = "unmatched"
        else:
            r["cls"] = "unmatched"
        res.append(r)
    return res


# ---- triage verdicts (checked in by hand: triage.tsv) -----------------------------

def load_triage(path):
    rules = []
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            if not line.strip() or line.startswith("#"):
                continue
            f = line.rstrip("\n").split("\t")
            f += [""] * (5 - len(f))
            rowkey = hashlib.sha256("\t".join(f[:4]).encode()).hexdigest()[:16]
            rules.append((f[0], re.compile(f[1]), re.compile(f[2]), re.compile(f[3]), f[4], rowkey))
    return rules


# triage.recorded.tsv binds every triage.tsv row to the literals it was reviewed for:
#   rowkey <TAB> crate <TAB> file (relative to the Rust root) <TAB> function <TAB> text
# rowkey hashes the row's verdict, crate, context and text patterns (not its note).
def literal_key(r):
    return (r["crate"], r["file"], r["fn"], collapse(r["text"]))


def load_recorded(path):
    recorded = defaultdict(set)
    if os.path.exists(path):
        with open(path, encoding="utf-8") as fh:
            for line in fh:
                if line.strip() and not line.startswith("#"):
                    rowkey, _, rest = line.rstrip("\n").partition("\t")
                    recorded[rowkey].add(tuple(json.loads(rest)))
    return recorded


def write_recorded(path, recorded):
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("# Literals each triage.tsv row was reviewed for; written by `run.py --record`. See README.md.\n")
        for rowkey in sorted(recorded):
            for key in sorted(recorded[rowkey]):
                fh.write(rowkey + "\t" + json.dumps(list(key), ensure_ascii=True) + "\n")


def rule_hits(rules):
    return [0] * len(rules)


def apply_triage(res, rules, hits, matched):
    for r in res:
        if r["cls"] not in ("unmatched", "partial", "strftime", "fragment_elsewhere", "exact_elsewhere"):
            continue
        text = collapse(r["text"])
        for i, (verdict, crate_re, ctx_re, text_re, note, rowkey) in enumerate(rules):
            if crate_re.fullmatch(r["crate"]) and ctx_re.search(r["ctx"]) and text_re.search(text):
                r["cls"], r["note"] = "t_" + verdict, note
                hits[i] += 1
                matched[rowkey].add(literal_key(r))
                break


# ---- fuzzy candidates ---------------------------------------------------------------

WORD = re.compile(r"[A-Za-z][A-Za-z0-9_]{3,}")


def build_word_index(gi):
    widx = defaultdict(set)
    for i, l in enumerate(gi.lits):
        for w in set(WORD.findall(l["text"])):
            widx[w].add(i)
    return widx


def best_candidates(r, gi, widx):
    text = collapse(r["_norm"])
    words = sorted(set(WORD.findall(r["_norm"])))
    if not words:
        return None
    score = Counter()
    for w in words:
        s = widx.get(w)
        if s and len(s) <= 400:
            for i in s:
                score[i] += 1
    if not score:
        return None
    pkgs = r["_pkgs"]
    top = [i for i, _ in sorted(score.items(), key=lambda kv: (-kv[1], kv[0]))[:40]]
    # prefer same package
    best = None
    for i in top:
        l = gi.lits[i]
        s = difflib.SequenceMatcher(None, text, l["_proc"], autojunk=False).ratio()
        if l["pkg"] in pkgs:
            s += 0.03
        if best is None or s > best[0] or (s == best[0] and i < best[1]):
            best = (s, i)
    if best is None:
        return None
    return best[0], gi.lits[best[1]]


# ---- output -------------------------------------------------------------------------

def multiplicity(res, gi):
    """Rust literals used at N sites whose Go package has fewer than N sites."""
    sites = defaultdict(list)
    for r in res:
        if r["cls"] not in ("exact", "exact_elsewhere", "fragment", "fragment_elsewhere", "lines"):
            continue
        key = collapse(r["_norm"])
        c = core(r["_norm"])
        if len(c) < 20 or " " not in c or r["kind"] == "panic":
            continue
        sites[(r["crate"], key)].append(r)
    out = []
    for (crate, key), rs in sites.items():
        pkgs = rs[0]["_pkgs"]
        goset = set()
        for v in variants(key):
            for h in gi.exact.get(v, []):
                l = gi.lits[h]
                if l["pkg"] in pkgs:
                    goset.add((l["file"], l["line"]))
        # one Go site per distinct (file, fn): a helper may serve many callers
        rn = len({(r["file"], r["fn"]) for r in rs})
        gn = len({(gi.lits[h]["file"], gi.lits[h]["fn"]) for v in variants(key) for h in gi.exact.get(v, [])
                  if gi.lits[h]["pkg"] in pkgs})
        if rn > gn:
            out.append((rn - gn, rn, gn, crate, rs[0]["kind"], key, sorted({(r["file"], r["fn"]) for r in rs})))
    out.sort(key=lambda t: (-t[0], t[3], t[5]))
    return out


GENERIC_FNS = {"new", "run", "parse", "query", "drop", "start", "read", "write", "fmt", "spawn", "validate", "encode",
               "decode", "default", "from", "build", "open", "close", "stop", "get", "set", "send", "recv", "load", "save",
               "execute", "apply", "handle", "poll", "check", "join", "wait", "find", "create", "remove", "update", "finish",
               "next", "serve", "connect", "install", "login", "lease", "key", "relocate", "schedule", "deliver"}


def fnkey(name):
    return name.split(".")[-1].lower().replace("_", "")


def outside_counterpart(res, gi):
    """Rust literal matched exactly in the mapped Go package, but a Go function
    with the Rust function's name exists there and does not hold it."""
    byfn = defaultdict(set)         # (pkg, fnkey) -> {(file, fn)}
    lits_in = defaultdict(set)      # (file, fn) -> {keys}
    for l in gi.lits:
        k = fnkey(l["fn"])
        byfn[(l["pkg"], k)].add((l["file"], l["fn"]))
        lits_in[(l["file"], l["fn"])].update(variants(l["_raw"]) + variants(l["_proc"]))
    out = []
    for r in res:
        if r["cls"] != "exact" or r["kind"] == "panic" or not r["fn"]:
            continue
        c = core(r["_norm"])
        if len(c) < 25 or " " not in c:
            continue
        key = collapse(r["_norm"])
        wanted = set(variants(key))
        counterparts = set()
        for pkg in r["_pkgs"]:
            counterparts |= byfn.get((pkg, fnkey(r["fn"])), set())
        # Names shared by many functions (query, parse, run, drop...) say nothing.
        if not counterparts or len(counterparts) > 4 or fnkey(r["fn"]) in GENERIC_FNS:
            continue
        if any(wanted & lits_in[c2] for c2 in counterparts):
            continue
        # A helper split out of the counterpart in the same Go file is the normal
        # refactor; only a literal that lives in another file is worth a look.
        go = r.get("go")
        if go is not None and go["pkg"] in r["_pkgs"] and go["file"] in {f for f, _ in counterparts}:
            continue
        out.append((r, sorted(counterparts)))
    return out


def tsv(s):
    return s.replace("\\", "\\\\").replace("\t", "\\t").replace("\n", "\\n").replace("\r", "\\r").replace("\0", "<>")


def main():
    ap = argparse.ArgumentParser()
    here = os.path.dirname(os.path.abspath(__file__))
    ap.add_argument("--repo", default=os.path.abspath(os.path.join(here, "..", "..", "..", "..")))
    ap.add_argument("--out", default="parity-strings-out")
    ap.add_argument("--no-fuzzy", action="store_true")
    ap.add_argument("--check", action="store_true",
                    help="exit 2 when a literal is unmatched without a verdict (or has verdict `unverified`), "
                         "or a triage.tsv row matches no current literal")
    ap.add_argument("--record", action="append", metavar="ROW",
                    help="after re-reading the literals a triage.tsv row covers, record them as reviewed: ROW is its "
                         "1-based number among the non-comment rows, or `all`; repeatable")
    ap.add_argument("--triage-dir", default=os.path.dirname(os.path.abspath(__file__)),
                    help="directory holding triage.tsv and triage.recorded.tsv (default: next to run.py)")
    args = ap.parse_args()
    repo = os.path.abspath(args.repo)
    with rust_source(pathlib.Path(repo)) as rust:
        run(args, repo, str(rust.root), rust.commit, rust.tracked)


def run(args, repo, rust_root, rust_commit, tracked):
    os.makedirs(args.out, exist_ok=True)

    rust, excl_files, name_flagged = collect_rust(rust_root, tracked)
    extras.run(rust_root, repo, collect_rust.includes, args.out, tracked)
    go, gofiles = collect_go(repo)
    for r in rust:
        r["_pkgs"] = go_pkgs_for_crate(r["crate"])
    gi = GoIndex(go)
    res = match_all(rust, gi)
    triage_path = os.path.join(args.triage_dir, "triage.tsv")
    recorded_path = os.path.join(args.triage_dir, "triage.recorded.tsv")
    rules = load_triage(triage_path)
    hits = rule_hits(rules)
    matched = defaultdict(set)
    apply_triage(res, rules, hits, matched)
    recorded = load_recorded(recorded_path)
    if args.record:
        rows = list(range(len(rules))) if "all" in args.record else sorted(int(x) - 1 for x in args.record)
        for i in rows:
            if not 0 <= i < len(rules):
                sys.exit(f"--record: no triage.tsv row {i + 1}")
            recorded[rules[i][5]] = set(matched[rules[i][5]])
        live = {rule[5] for rule in rules}
        for rowkey in [k for k in recorded if k not in live]:
            del recorded[rowkey]
        write_recorded(recorded_path, recorded)
        print(f"recorded {len(rows)} triage row(s) in {recorded_path}", file=sys.stderr)

    # fuzzy for unmatched / partial
    if not args.no_fuzzy:
        widx = build_word_index(gi)
        for r in res:
            if r["cls"] in ("unmatched", "partial"):
                b = best_candidates(r, gi, widx)
                r["fuzzy"] = b
    crates = sorted(set(r["crate"] for r in res))
    classes = ["trivial", "exact", "exact_elsewhere", "fragment", "fragment_elsewhere", "lines", "partial",
               "token_pieces", "rust_specific", "plumbing_join", "plumbing_option", "plumbing_channel",
               "strftime_present", "strftime", "invariant", "t_equivalent", "t_rust_specific",
               "t_known_plan", "t_dead_rust", "t_reworded", "t_gap", "t_unverified", "unmatched"]
    table = {c: Counter() for c in crates}
    for r in res:
        table[r["crate"]][r["cls"]] += 1
        table[r["crate"]]["total"] += 1

    groups = [
        ("trivial", ("trivial",)),
        ("exact (same pkg)", ("exact",)),
        ("exact (other pkg)", ("exact_elsewhere",)),
        ("fragment/lines", ("fragment", "fragment_elsewhere", "lines", "partial", "token_pieces", "strftime_present")),
        ("auto Rust-only", ("rust_specific", "invariant", "plumbing_join", "plumbing_option", "plumbing_channel")),
        ("triaged equivalent", ("t_equivalent",)),
        ("triaged Rust-only/known/dead", ("t_rust_specific", "t_known_plan", "t_dead_rust")),
        ("reworded", ("t_reworded", "strftime")),
        ("gap", ("t_gap",)),
        ("unverified", ("unmatched", "t_unverified")),
    ]
    with open(os.path.join(args.out, "summary.md"), "w") as fh:
        fh.write("# String-literal inventory\n\n")
        fh.write(f"Rust source: commit {rust_commit} (go/RUST_TARGET target)\n\n")
        fh.write(f"Rust production literals: {len(res)} in {len(set(r['file'] for r in res))} files "
                 f"({len(excl_files)} test-only files excluded by cfg(test) module resolution, "
                 f"{len(name_flagged)} more by test-infrastructure file name)\n\n")
        fh.write(f"Go production literals: {len(go)} (single literals, folded `+` chains and rune-list byte strings) "
                 f"in {gofiles} files ({len(collect_go.testish)} Go test-support files excluded)\n\n")
        fh.write("| crate | extracted | " + " | ".join(g for g, _ in groups) + " |\n|" + "---|" * (len(groups) + 2) + "\n")
        tot = Counter()
        for c in crates:
            row_ = [sum(table[c][k] for k in ks) for _, ks in groups]
            fh.write(f"| {c} | {table[c]['total']} | " + " | ".join(map(str, row_)) + " |\n")
            tot["total"] += table[c]["total"]
            for (g, _), v in zip(groups, row_):
                tot[g] += v
        fh.write(f"| **all** | {tot['total']} | " + " | ".join(str(tot[g]) for g, _ in groups) + " |\n\n")
        fh.write("## Raw class counts\n\n")
        allc = Counter()
        for c in crates:
            allc.update(table[c])
        for k in classes:
            fh.write(f"- {k}: {allc[k]}\n")
        fh.write("\n## Unverified by Rust call context\n\n")
        kc = Counter(r["ctx"] for r in res if r["cls"] in ("unmatched", "t_unverified"))
        for k, v in sorted(kc.items()):
            fh.write(f"- {k}: {v}\n")
        fh.write("\n## Excluded test-only files (cfg(test) mod resolution)\n\n")
        for f in excl_files:
            fh.write(f"- {f}\n")
        fh.write("\n## Files excluded by test-infrastructure file name (pub test helpers)\n\n")
        for f in name_flagged:
            fh.write(f"- {f}\n")
        fh.write("\n## Go files excluded as test support\n\n")
        for f in collect_go.testish:
            fh.write(f"- go/{f}\n")

    def row(r):
        fz = r.get("fuzzy")
        if fz is None and r.get("go"):
            fz = (1.0, r["go"])
        return "\t".join([
            r["crate"], r["file"], str(r["line"]), r["fn"], r["ctx"], r["kind"], r["cls"],
            tsv(r["text"][:400]),
            "%.2f" % fz[0] if fz else "",
            (fz[1]["file"] + ":" + str(fz[1]["line"])) if fz else "",
            tsv(fz[1]["text"][:400]) if fz else "",
        ])
    hdr = "crate\tfile\tline\tfn\tctx\tkind\tclass\trust_text\tfuzzy\tgo_loc\tgo_text\n"
    for name, sel in (("unmatched.tsv", ("unmatched", "t_unverified")), ("triaged.tsv", ("t_equivalent", "t_rust_specific", "t_known_plan", "t_dead_rust", "t_reworded", "t_gap")), ("partial.tsv", ("partial",)),
                      ("matched_elsewhere.tsv", ("exact_elsewhere", "fragment_elsewhere"))):
        rows = [r for r in res if r["cls"] in sel]
        rows.sort(key=lambda r: (risk(r, None), r["crate"], r["file"], r["line"]))
        with open(os.path.join(args.out, name), "w") as fh:
            fh.write(hdr)
            for r in rows:
                fh.write(row(r) + "\n")
    with open(os.path.join(args.out, "outside_counterpart.tsv"), "w") as fh:
        fh.write("crate\tkind\trust_loc\trust_fn\ttext\tgo_counterparts\tgo_literal_elsewhere\n")
        for r, cps in outside_counterpart(res, gi):
            where = r["go"]["file"] + ":" + str(r["go"]["line"]) + ":" + r["go"]["fn"] if r.get("go") else ""
            fh.write("\t".join([r["crate"], r["kind"], f"{r['file'].split('/src/')[-1]}:{r['line']}", r["fn"],
                                 tsv(collapse(r["_norm"])[:200]), "; ".join(f"{f.split('/')[-1]}:{fn}" for f, fn in cps[:3]),
                                 where]) + "\n")
    with open(os.path.join(args.out, "multiplicity.tsv"), "w") as fh:
        fh.write("deficit\trust_fns\tgo_fns\tcrate\tkind\ttext\trust_sites\n")
        for d, rn, gn, crate, kind, key, sts in multiplicity(res, gi):
            fh.write("\t".join([str(d), str(rn), str(gn), crate, kind, tsv(key[:300]),
                                 "; ".join(f.split("/src/")[-1] + ":" + fn for f, fn in sts[:6])]) + "\n")
    def gz(name):
        # mtime=0 keeps the archive byte-identical between runs.
        return io.TextIOWrapper(gzip.GzipFile(os.path.join(args.out, name), "wb", mtime=0), encoding="utf-8")
    with gz("rust_literals.tsv.gz") as fh:
        fh.write(hdr)
        for r in res:
            fh.write(row(r) + "\n")
    with gz("go_literals.tsv.gz") as fh:
        for l in go:
            fh.write("\t".join([l["pkg"], l["file"], str(l["line"]), l["fn"], l["kind"], tsv(l["text"][:400])]) + "\n")
    print(open(os.path.join(args.out, "summary.md")).read().split("## Raw class counts")[0])
    if args.check:
        pending = [r for r in res if r["cls"] in ("unmatched", "t_unverified")]
        raw = [l for l in open(triage_path, encoding="utf-8").read().split("\n") if l.strip() and not l.startswith("#")]
        problems = len(pending)
        for r in pending:
            print(f"check: no verdict: {r['file']}:{r['line']} [{r['ctx']}] {collapse(r['text'])[:100]!r}", file=sys.stderr)
        for i, rule in enumerate(rules):
            rowkey, now, then = rule[5], matched[rule[5]], recorded.get(rule[5], set())
            label = f"triage row {i + 1} ({raw[i][:60]!r})"
            if hits[i] == 0:
                print(f"check: {label} matches no literal (stale, or shadowed by an earlier row)", file=sys.stderr)
                problems += 1
            for key in sorted(now - then):
                print(f"check: {label} matches a literal it was not reviewed for: {key[1]} {key[2]} {key[3][:80]!r}"
                      f"; re-read it, then `--record {i + 1}`", file=sys.stderr)
                problems += 1
            for key in sorted(then - now):
                print(f"check: {label} no longer matches a recorded literal: {key[1]} {key[2]} {key[3][:80]!r}"
                      f"; re-read the row, then `--record {i + 1}`", file=sys.stderr)
                problems += 1
        live = {rule[5] for rule in rules}
        for rowkey in sorted(k for k in recorded if k not in live):
            print(f"check: recorded literals for a triage row that no longer exists or changed (key {rowkey}); "
                  f"`--record all` after re-reading", file=sys.stderr)
            problems += 1
        print(f"check: {problems} problem(s)", file=sys.stderr)
        if problems:
            sys.exit(2)


if __name__ == "__main__":
    main()
