#!/usr/bin/env python3
"""Audit byte-level Rust/Go artifact and shared-constant parity (stdlib only)."""
from __future__ import annotations

import hashlib
import argparse
import json
import re
import sys
from collections import deque
from collections import defaultdict
from pathlib import Path
from pathlib import PurePosixPath


SCRIPT_DIR = Path(__file__).resolve().parent
ROOT = Path(__file__).resolve().parents[4]
GO = ROOT / "go"
sys.path.insert(0, str(SCRIPT_DIR.parent))
from rust_source import rust_source

RUST_ROOT = ROOT
RUST_TRACKED_PATHS = set()
VERDICTS_PATH = SCRIPT_DIR / "verdicts.json"
_WATCH_CACHE = {}
_RUST_SOURCE_LINES = None
_GO_SOURCE_LINES = None
_FIXTURE_READER_SNAPSHOTS = None


def files_under(base: Path):
    if not base.exists():
        return
    for path in base.rglob("*"):
        if not path.is_file() or ".git" in path.parts:
            continue
        if base.is_relative_to(RUST_ROOT) and not base.is_relative_to(RUST_ROOT / "go"):
            if path.is_relative_to(RUST_ROOT / "go") or not rust_tracked(path):
                continue
        yield path


def rust_tracked(path: Path) -> bool:
    try:
        return path.relative_to(RUST_ROOT).as_posix() in RUST_TRACKED_PATHS
    except ValueError:
        return False


def rust_exists(path: Path) -> bool:
    return path.is_file() and rust_tracked(path)


def source_lines(language):
    global _RUST_SOURCE_LINES, _GO_SOURCE_LINES
    if language == "rust":
        if _RUST_SOURCE_LINES is None:
            paths = [RUST_ROOT / name for name in sorted(RUST_TRACKED_PATHS)
                     if name.endswith(".rs") and not name.startswith(("go/", ".agents/"))]
            _RUST_SOURCE_LINES = _read_source_lines(paths)
        return _RUST_SOURCE_LINES
    if _GO_SOURCE_LINES is None:
        paths = [path for path in files_under(GO)
                 if path.suffix == ".go" and not rel(path).startswith("go/scripts/parity/")]
        _GO_SOURCE_LINES = _read_source_lines(paths)
    return _GO_SOURCE_LINES


def _read_source_lines(paths):
    result = []
    for path in sorted(paths, key=rel):
        try:
            text = path.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        result.append((rel(path), text))
    return result


def prepare_fixture_reader_snapshots(fixture_paths):
    """Index source files that mention each fixture name or its directory."""
    fixtures = sorted(set(fixture_paths))
    fixtures_by_token = defaultdict(set)
    for fixture_path in fixtures:
        fixture = PurePosixPath(fixture_path)
        parent = fixture.parent.as_posix()
        tokens = {parent, fixture.name}
        for token in tokens:
            if token:
                fixtures_by_token[token].add(fixture_path)

    # Aho-Corasick finds all fixture names and directory paths in one pass over
    # each source file, including overlapping path/name matches.
    transitions, failures, outputs = [{}], [0], [[]]
    for token in sorted(fixtures_by_token):
        state = 0
        for character in token:
            next_state = transitions[state].get(character)
            if next_state is None:
                next_state = len(transitions)
                transitions[state][character] = next_state
                transitions.append({})
                failures.append(0)
                outputs.append([])
            state = next_state
        outputs[state].append(token)
    queue = deque(transitions[0].values())
    while queue:
        state = queue.popleft()
        for character, next_state in transitions[state].items():
            queue.append(next_state)
            fallback = failures[state]
            while fallback and character not in transitions[fallback]:
                fallback = failures[fallback]
            failures[next_state] = transitions[fallback].get(character, 0)
            outputs[next_state].extend(outputs[failures[next_state]])

    result = {
        fixture: {"rust": set(), "go": set()}
        for fixture in fixtures
    }
    for language in ("rust", "go"):
        for path, text in source_lines(language):
            state = 0
            found = set()
            for character in text:
                while state and character not in transitions[state]:
                    state = failures[state]
                state = transitions[state].get(character, 0)
                for token in outputs[state]:
                    if token not in found:
                        found.add(token)
                        for fixture in fixtures_by_token[token]:
                            result[fixture][language].add(path)
    return {
        fixture: {language: sorted(paths) for language, paths in readers.items()}
        for fixture, readers in result.items()
    }


def fixture_reader_snapshot(fixture_path):
    if _FIXTURE_READER_SNAPSHOTS is None:
        return prepare_fixture_reader_snapshots([fixture_path]).get(
            fixture_path, {"rust": [], "go": []}
        )
    return _FIXTURE_READER_SNAPSHOTS.get(fixture_path, {"rust": [], "go": []})


def digest(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def evidence_snapshot(record):
    result = {}
    for item in record.get("watch", []):
        if item in _WATCH_CACHE:
            result[item] = _WATCH_CACHE[item]
            continue
        if item.startswith("@fixture_readers:"):
            value = fixture_reader_snapshot(item.removeprefix("@fixture_readers:"))
        elif item.startswith("@"):
            raise ValueError(f"unknown evidence watch {item!r}")
        else:
            path = ROOT / item if item.startswith("go/") else RUST_ROOT / item
            value = digest(path) if path.is_file() and (item.startswith("go/") or rust_tracked(path)) else None
        _WATCH_CACHE[item] = value
        result[item] = value
    return result


def assess_verdicts(observations, verdicts):
    records = verdicts.get("items", {})
    statuses = {}
    for key, observed in observations.items():
        record = records.get(key)
        if record is None or not record.get("verdict") or not record.get("evidence"):
            statuses[key] = "UNVERIFIED"
            continue
        # Verdicts are JSON data, so normalize in-memory tuples to JSON arrays
        # before comparing against the recorded snapshot.
        current = json.loads(json.dumps(observed["snapshot"], sort_keys=True))
        current["evidence_watch"] = evidence_snapshot(record)
        if record.get("snapshot") != current:
            statuses[key] = "STALE"
        else:
            statuses[key] = "VERIFIED"
    for key in records.keys() - observations.keys():
        statuses[key] = "STALE"
    return statuses


def json_bytes(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, indent=2) + "\n"


def rel(path: Path) -> str:
    try:
        return path.relative_to(RUST_ROOT).as_posix()
    except ValueError:
        return path.relative_to(ROOT).as_posix()


def rust_artifact(path: Path) -> bool:
    # The parity scope is Rust workspace crates, not agent plans/evals/docs.
    if not path.relative_to(RUST_ROOT).parts[0].startswith("mj-"):
        return False
    parts = path.parts
    name = path.name.lower()
    in_data_tree = any(x.lower() in {"testdata", "fixtures", "golden", "goldens"} for x in parts)
    in_tests = "tests" in parts
    ext = path.suffix.lower()
    descriptive = (name.endswith((".golden", ".snap")) or "expected-output" in name
                   or re.search(r"(?:^|[-_.])(macos|windows|linux|unix)(?:[-_.]|$)", name)
                   or any(x in name for x in ("transcript", "recorded", "frame")))
    if in_data_tree or descriptive:
        return True
    if in_tests and ext in {".txt", ".json", ".jsonl", ".yaml", ".yml", ".toml", ".html", ".svg", ".png", ".bin", ".db", ".sql", ".md", ".log", ".csv"}:
        return True
    return False


def rust_production_files():
    for base in RUST_ROOT.iterdir():
        if base.is_dir() and base.name.startswith("mj-"):
            for p in base.rglob("*.rs"):
                if rust_tracked(p) and "/tests/" not in p.as_posix() and not p.name.endswith(("_test.rs", "_tests.rs")) and p.name != "tests.rs":
                    yield p
            bp = base / "build.rs"
            if bp.exists():
                yield bp


def is_migration_sql_embed(embed):
    _, _, asset, _ = embed
    return rel(asset).startswith("mj-store/src/database/") and asset.suffix.lower() == ".sql"


def find_embeds():
    pattern = re.compile(r'include_(?:str|bytes)!\s*\(\s*"([^"\n]+)"|include_dir!\s*\(\s*"([^"\n]+)"')
    found = []
    test_found = []
    for src in rust_production_files():
        try:
            content = src.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        # Skip literal embeds in inline #[cfg(test)] modules as well as test files.
        test_ranges = []
        for cfg in re.finditer(r"#\s*\[cfg\s*\([^\]]*\btest\b[^\]]*\)\s*\]", content):
            tail = content[cfg.end():]
            # Only range over an inline module body. Searching for the next
            # brace after `#[cfg(test)] mod external;` can swallow unrelated
            # production code and hide its embeds.
            module = re.match(
                r"\s*(?:(?:pub(?:\([^)]*\))?)\s+)?mod\s+[A-Za-z_]\w*\s*\{",
                tail,
            )
            if module is not None:
                brace = cfg.end() + module.end() - 1
            else:
                # Test-only functions and constants also appear directly in
                # production modules (for example fixture loaders).
                item = re.match(
                    r"\s*(?:(?:pub(?:\([^)]*\))?)\s+)?(?:async\s+)?fn\b",
                    tail,
                )
                if item is not None:
                    brace = content.find("{", cfg.end() + item.end())
                    if brace < 0: continue
                elif re.match(r"\s*(?:(?:pub(?:\([^)]*\))?)\s+)?(?:const|static)\b", tail):
                    end = content.find(";", cfg.end())
                    if end >= 0: test_ranges.append((cfg.start(), end + 1))
                    continue
                else:
                    continue
            depth = 0
            for pos in range(brace, len(content)):
                if content[pos] == "{": depth += 1
                elif content[pos] == "}":
                    depth -= 1
                    if depth == 0:
                        test_ranges.append((cfg.start(), pos + 1)); break
        for m in pattern.finditer(content):
            literal = m.group(1) or m.group(2)
            path = (src.parent / literal).resolve()
            record = (src, literal, path, "include_dir" if m.group(2) else "include")
            if any(start <= m.start() < end for start, end in test_ranges):
                test_found.append(record)
            else:
                found.append(record)
    return found, test_found


def go_embed_files():
    # This includes the actual assets selected by //go:embed, not only directive text.
    found = []
    directive = re.compile(r"(?m)^\s*//go:embed\s+(.+)$")
    for src in files_under(GO):
        if src.suffix != ".go":
            continue
        try:
            text = src.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        for line in directive.findall(text):
            for pattern in re.findall(r"(?:[^\s\"]+|\"[^\"]+\")+", line):
                pattern = pattern.strip('"')
                pattern = pattern.removeprefix("all:")
                for path in src.parent.glob(pattern):
                    if path.is_file():
                        found.append(path.resolve())
                    elif path.is_dir():
                        found.extend(files_under(path))
    return set(found)


def go_embed_owners():
    owners = defaultdict(set)
    directive = re.compile(r"(?m)^\s*//go:embed\s+(.+)$")
    for src in files_under(GO):
        if src.suffix != ".go":
            continue
        try:
            text = src.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        for line in directive.findall(text):
            for pattern in re.findall(r'(?:[^\s"]+|"[^"]+")+', line):
                pattern = pattern.strip('"').removeprefix("all:")
                for path in src.parent.glob(pattern):
                    if path.is_file():
                        owners[path.resolve()].add(src)
                    elif path.is_dir():
                        for asset in files_under(path):
                            owners[asset.resolve()].add(src)
    return owners


def short_diff(a: Path, b: Path) -> str:
    aa, bb = a.read_bytes(), b.read_bytes()
    at = next((i for i, (x, y) in enumerate(zip(aa, bb)) if x != y), min(len(aa), len(bb)))
    return f"{len(aa)} vs {len(bb)} bytes; first difference at byte {at}"


def constant_report():
    # Match same-name declarations in the corresponding production source trees.
    rust = defaultdict(list)
    go = defaultdict(list)
    pat = re.compile(r"(?m)^\s*(?:pub(?:\([^)]*\))?\s+)?(?:const|static)\s+(\w+)\s*(?::[^=\n]+|\s+[A-Za-z_*][^=\n]*)?=\s*([^;\n]+);?")
    def canon(name):
        name = re.sub(r"([A-Z]+)([A-Z][a-z])", r"\1_\2", name)
        name = re.sub(r"([a-z0-9])([A-Z])", r"\1_\2", name)
        return name.upper()
    for p in rust_production_files():
        try: text = p.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError): continue
        for name, val in pat.findall(text):
            key = canon(name)
            if re.search(r"VERSION|PROTOCOL|REVISION|MINIMUM|MIN_COMPATIBLE|BUILD_STAMP|INSTALL_ID|CHECKSUM", key) and not val.lstrip().startswith(("include_str!", "include_bytes!")):
                rust[key].append((p, " ".join(val.split())))
    for p in files_under(GO):
        if p.suffix != ".go" or p.name.endswith("_test.go"): continue
        try: text = p.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError): continue
        declarations = list(pat.findall(text))
        in_block = False
        for line in text.splitlines():
            stripped = line.strip()
            if re.match(r"const\s*\(", stripped): in_block = True; continue
            if in_block and stripped == ")": in_block = False; continue
            if in_block:
                match = re.match(r"(\w+)\s+(?:[A-Za-z_*][\w.*\[\]]*\s+)?=\s*(.*?)(?:,)?$", stripped)
                if match: declarations.append(match.groups())
        for name, val in declarations:
            key = canon(name)
            if re.search(r"VERSION|PROTOCOL|REVISION|MINIMUM|MIN_COMPATIBLE|BUILD_STAMP|INSTALL_ID|CHECKSUM", key):
                go[key].append((p, " ".join(val.split())))
    mismatches, matched, rust_only, go_only = [], [], [], []
    for name in sorted(set(rust) | set(go)):
        # Require source-side suffix/name mapping by normalized identifier.
        rv, gv = rust.get(name, []), go.get(name, [])
        if rv and gv:
            rvals = sorted({v for _, v in rv}); gvals = sorted({v for _, v in gv})
            if rvals == gvals: matched.append((name, rv[0], gv[0]))
            else: mismatches.append((name, rv, gv))
        elif rv and re.search(r"VERSION|PROTOCOL|REVISION|BUILD_STAMP|INSTALL_ID|CHECKSUM", name):
            rust_only.append((name, rv))
        elif gv and re.search(r"VERSION|PROTOCOL|REVISION|BUILD_STAMP|INSTALL_ID|CHECKSUM", name):
            go_only.append((name, gv))
    return matched, mismatches, rust_only, go_only


def harness_pin_report():
    rust_path = RUST_ROOT / "mj-core/src/harness_runtime.rs"
    go_path = GO / "internal/core/harness_runtime.go"
    rust_text = rust_path.read_text(encoding="utf-8")
    go_text = go_path.read_text(encoding="utf-8")
    # Pin arms are deliberately compared as field/value records, not by textual
    # layout, since Go's struct literals are compact and Rust's are multiline.
    rust = {}
    for m in re.finditer(r"HarnessKind::(\w+)\s*=>\s*HarnessPin\s*\{([^}]+)\}", rust_text):
        fields = dict(re.findall(r"(install_id|display_version|entrypoint|cli_entrypoint):\s*([^,]+)", m.group(2)))
        rust[m.group(1).lower()] = fields
    go = {}
    go_arms = list(re.finditer(r"case HarnessKind(\w+)\s*:", go_text))
    for i, m in enumerate(go_arms):
        end = go_arms[i + 1].start() if i + 1 < len(go_arms) else go_text.find("\n\t}\n", m.end())
        if end < 0: end = len(go_text)
        body = go_text[m.end():end]
        literal = re.search(r"return HarnessPin\s*\{([^}]+)\}", body)
        if not literal: continue
        fields = dict(re.findall(r"(InstallID|DisplayVersion|Entrypoint|CLIEntrypoint):\s*([^,}]+)", literal.group(1)))
        go[m.group(1).lower()] = {"install_id": fields.get("InstallID", ""), "display_version": fields.get("DisplayVersion", ""),
                                  "entrypoint": fields.get("Entrypoint", ""), "cli_entrypoint": fields.get("CLIEntrypoint", "")}
    rust_consts = dict(re.findall(r"(?:pub\s+)?const\s+(\w+)\s*:\s*[^=]+?=\s*\"([^\"]*)\";", rust_text))
    go_consts = dict(re.findall(r"(?m)^\s*(\w+)\s*=\s*\"([^\"]*)\"", go_text))
    def resolve(value, constants):
        value = value.strip()
        return constants.get(value, value)
    rust = {key: {field: resolve(value, rust_consts) for field, value in fields.items()} for key, fields in rust.items()}
    go = {key: {field: resolve(value, go_consts) for field, value in fields.items()} for key, fields in go.items()}
    return rust_path, go_path, rust, go


def mask_code(text: str) -> str:
    """Blank comments and strings while retaining brace offsets/newlines."""
    chars = list(text)
    i, n = 0, len(text)
    def blank(a, b):
        for k in range(a, b):
            if chars[k] != "\n": chars[k] = " "
    while i < n:
        if text.startswith("//", i):
            end = text.find("\n", i)
            if end < 0: end = n
            blank(i, end); i = end; continue
        if text.startswith("/*", i):
            end = text.find("*/", i + 2)
            end = n if end < 0 else end + 2
            blank(i, end); i = end; continue
        raw = re.match(r'r(#+)?"', text[i:])
        if raw:
            close = '"' + (raw.group(1) or "")
            end = text.find(close, i + raw.end())
            end = n if end < 0 else end + len(close)
            blank(i, end); i = end; continue
        if text[i] == '`':
            end = text.find('`', i + 1)
            end = n if end < 0 else end + 1
            blank(i, end); i = end; continue
        if text[i] == '"':
            j = i + 1
            while j < n:
                if text[j] == "\\": j += 2; continue
                if text[j] == '"': j += 1; break
                j += 1
            blank(i, j); i = j; continue
        i += 1
    return "".join(chars)


def migration_sql_report():
    rust_path = RUST_ROOT / "mj-store/src/database/schema.rs"
    go_path = GO / "internal/store/database_schema.go"
    rust_full, go_full = rust_path.read_text(encoding="utf-8"), go_path.read_text(encoding="utf-8")
    def function_body(text, signature):
        start = text.index(signature)
        masked = mask_code(text)
        brace = masked.index("{", start)
        depth = 0
        for pos in range(brace, len(masked)):
            if masked[pos] == "{": depth += 1
            elif masked[pos] == "}":
                depth -= 1
                if depth == 0: return text[brace + 1:pos]
        return text[brace + 1:]
    rust = function_body(rust_full, "pub(super) fn migrate_schema(")
    go = function_body(go_full, "func migrateSchema(")
    header = re.compile(r"if\s+version\s*<\s*(\d+)\s*\{")
    def blocks(text):
        masked = mask_code(text)
        result = {}
        for m in header.finditer(masked):
            open_at = masked.find("{", m.start())
            depth = 0
            for end in range(open_at, len(masked)):
                if masked[end] == "{": depth += 1
                elif masked[end] == "}":
                    depth -= 1
                    if depth == 0:
                        result[int(m.group(1))] = text[open_at + 1:end]
                        break
        return result
    literal = re.compile(r'r\#*"[\s\S]*?"\#*|`[\s\S]*?`|"(?:\\.|[^"\\])*"')
    sql_start = re.compile(r"^\s*(?:CREATE|ALTER|INSERT|UPDATE|DELETE|DROP|PRAGMA|SELECT|WITH|REPLACE)\b", re.I)
    def const_strings(text, rust_side):
        values = {}
        if rust_side:
            decl = re.compile(r"const\s+(\w+)\s*:[^=]+?=\s*(r\#*\"[\s\S]*?\"\#*|\"(?:\\.|[^\"\\])*\")\s*;", re.S)
        else:
            decl = re.compile(r"(?m)^const\s+(\w+)(?:\s+[\w*]+)?\s*=\s*(`[^`]*`|\"(?:\\.|[^\"\\])*\")")
        for name, token in decl.findall(text):
            if token.startswith('r'):
                mark = re.match(r'r(\#*)"', token).group(1)
                body = token[2 + len(mark):-1 - len(mark)]
            elif token.startswith('`'): body = token[1:-1]
            else: body = token[1:-1]
            key = re.sub(r"([a-z0-9])([A-Z])", r"\1_\2", name).upper()
            values[key] = body
        return values
    rust_consts, go_consts = const_strings(rust_full, True), const_strings(go_full, False)
    def sqls(block, consts):
        found = []
        bodies = []
        for m in literal.finditer(block):
            bodies.append(m.group(0))
        masked = mask_code(block)
        for ident in re.findall(r"\b[A-Za-z_]\w*\b", masked):
            key = re.sub(r"([a-z0-9])([A-Z])", r"\1_\2", ident).upper()
            if key in consts: bodies.append('`' + consts[key] + '`')
        for token in bodies:
            if token.startswith('r'):
                mark = re.match(r'r(\#*)"', token).group(1)
                body = token[2 + len(mark):-1 - len(mark)]
            elif token.startswith('`'): body = token[1:-1]
            else: body = token[1:-1]
            body = re.sub(r"(?m)^\s*--[^\n]*", "", body).strip()
            if not sql_start.match(body): continue
            # Exclude the common migration ledger/floor markers so differing
            # Rust/Go transaction wrappers do not masquerade as schema drift.
            body = re.sub(r"(?is)UPDATE\s+schema_compatibility\s+SET\s+minimum_compatible_version\s*=\s*[^;]+;", "", body)
            body = re.sub(r"(?is)INSERT\s+INTO\s+schema_migrations\s*\([^;]+;", "", body)
            body = re.sub(r"(?is)PRAGMA\s+user_version\s*=\s*[^;]+;|\bCOMMIT\s*;", "", body)
            body = body.strip()
            if not body: continue
            body = re.sub(r"\{[A-Za-z_]\w*\}|%\[\d+\][a-z]|%[sd]", "<FORMAT>", body)
            found.append(re.sub(r"\s+", " ", body))
        return found
    rb, gb = blocks(rust), blocks(go)
    result = []
    for rev in sorted(set(rb) | set(gb)):
        rs, gs = sqls(rb[rev], rust_consts) if rev in rb else [], sqls(gb[rev], go_consts) if rev in gb else []
        result.append((rev, rev in rb, rev in gb, " ".join(rs) == " ".join(gs), len(rs), len(gs), rs, gs))
    return rust_path, go_path, result


def run_audit(args, rust):
    global RUST_ROOT, _RUST_SOURCE_LINES, _GO_SOURCE_LINES, _FIXTURE_READER_SNAPSHOTS
    RUST_ROOT = rust.root
    _WATCH_CACHE.clear()
    _RUST_SOURCE_LINES = None
    _GO_SOURCE_LINES = None
    _FIXTURE_READER_SNAPSHOTS = None
    try:
        verdict_data = json.loads(VERDICTS_PATH.read_text(encoding="utf-8"))
    except FileNotFoundError:
        verdict_data = {"schema": 1, "items": {}}

    rust_files = sorted(p for p in files_under(RUST_ROOT) if rust_artifact(p) and p.suffix != ".rs")
    all_embeds, test_embeds = find_embeds()
    migration_embeds = [embed for embed in all_embeds if is_migration_sql_embed(embed)]
    embeds = [embed for embed in all_embeds if embed not in migration_embeds]
    test_fixture_name = re.compile(r"(?:fixture|sample|example|baseline|golden|recorded|corpus)", re.I)
    test_embed_artifacts = []
    for _, _, asset, _ in test_embeds:
        if asset.is_file() and (rust_artifact(asset) or test_fixture_name.search(asset.name)) and asset not in rust_files:
            rust_files.append(asset)
            test_embed_artifacts.append(asset)
    rust_files.sort()
    go_files = list(files_under(GO))
    by_hash, by_name = defaultdict(list), defaultdict(list)
    for p in go_files:
        by_hash[digest(p)].append(p)
        by_name[p.name].append(p)
    missing, different, copies = [], [], []
    for src in rust_files:
        hs = digest(src)
        if by_hash[hs]:
            copies.append((src, by_hash[hs][0]))
        elif by_name[src.name]:
            different.append((src, by_name[src.name]))
        else:
            missing.append(src)

    embed_owners = go_embed_owners()
    embedded_go = set(embed_owners)
    embed_missing, embed_different, embed_unhandled = [], [], []
    go_hashes = defaultdict(list)
    for p in go_files:
        go_hashes[digest(p)].append(p)
    for source, literal, asset, kind in embeds:
        if not rust_exists(asset):
            embed_unhandled.append((source, literal, "Rust asset path missing")); continue
        if go_hashes[digest(asset)]:
            # A matching ordinary file may be generated or copied, but require it to be
            # explicitly embedded or be inside a source tree referenced by a generator.
            matches = go_hashes[digest(asset)]
            if any(x in embedded_go for x in matches):
                continue
            embed_unhandled.append((source, literal, "byte copy found but no //go:embed target identified"))
        else:
            same = [p for p in go_files if p.name == asset.name]
            if same: embed_different.append((source, literal, asset, same))
            else: embed_missing.append((source, literal, asset))

    matched, cmis, conly, gonly = constant_report()
    pin_rust_path, pin_go_path, rust_pins, go_pins = harness_pin_report()
    migration_rust_path, migration_go_path, migration_results = migration_sql_report()
    sync = (GO / "scripts/sync-assets.sh").read_text(encoding="utf-8")
    sync_dirs = re.findall(r'^copy\s+(\S+)\s+(\S+)', sync, re.M)
    sync_results = []
    for source_root, go_root in sync_dirs:
        source_path, go_path = RUST_ROOT / source_root, GO / go_root
        source_files = {
            p.relative_to(source_path).as_posix(): digest(p)
            for p in files_under(source_path)
        }
        go_root_files = {
            p.relative_to(go_path).as_posix(): digest(p)
            for p in files_under(go_path)
        }
        missing_go = sorted(source_files.keys() - go_root_files.keys())
        extra_go = sorted(go_root_files.keys() - source_files.keys())
        content_diffs = sorted(
            name for name in source_files.keys() & go_root_files.keys()
            if source_files[name] != go_root_files[name]
        )
        sync_results.append((source_root, go_root, len(source_files), len(go_root_files),
                             sum((go_path / name).resolve() in embedded_go for name in go_root_files),
                             missing_go, extra_go, content_diffs))
    # The static embed inventory exposes path families not covered by explicit copy rules.
    embed_files = [p for _, _, p, kind in embeds if kind == "include" and rust_exists(p)]
    uncopied = set()
    for p in embed_files:
        if not any(rel(p).startswith(src.rstrip("/") + "/") or rel(p) == src for src, _ in sync_dirs):
            uncopied.add(p)
    uncopied = sorted(uncopied)
    uncopied_test_assets = [p for p in uncopied if "tests" in p.parts]
    uncopied_runtime_assets = [p for p in uncopied if p not in uncopied_test_assets]

    observations = {}
    for src in rust_files:
        exact = sorted(rel(p) for p in by_hash[digest(src)])
        # Filename fallback is relevant only when SHA-256 found no exact copy;
        # unrelated same-name files must not stale a confirmed exact match.
        same_name = [] if exact else sorted((rel(p), digest(p)) for p in by_name[src.name])
        state = "byte-identical" if exact else "same-name-different" if same_name else "missing"
        observations[f"fixture:{rel(src)}"] = {"kind": "artifact", "state": state, "snapshot": {
            "rust_sha256": digest(src), "exact_go_copies": exact, "same_name_go_candidates": same_name,
        }}
    for source, literal, asset, kind in embeds:
        exact_files = []
        link_sources = {}
        asset_hash = digest(asset) if rust_exists(asset) else None
        if asset_hash:
            exact_files = sorted(p for p in go_hashes[asset_hash] if p in embedded_go)
            link_sources = {rel(go_src): digest(go_src) for go_src in sorted({
                owner for path in exact_files for owner in embed_owners.get(path, set())
            })}
        state = "byte-identical-go-embed" if exact_files else "no-byte-identical-go-embed"
        key = f"embed:{rel(source)}::{literal}"
        observations[key] = {"kind": "embed", "state": state, "snapshot": {
            "source": rel(source), "source_sha256": digest(source), "literal": literal,
            "asset": rel(asset), "asset_sha256": asset_hash, "go_embedded_copies": [rel(p) for p in exact_files],
            "go_embed_sources": link_sources,
        }}
    def declaration_snapshot(entries):
        return [{"path": rel(path), "expression": expression, "file_sha256": digest(path)}
                for path, expression in sorted(entries, key=lambda x: (rel(x[0]), x[1]))]
    observations["constant-inventory"] = {"kind": "constant-inventory", "state": "measured", "snapshot": {
        "equal": [(name, declaration_snapshot([rv]), declaration_snapshot([gv])) for name, rv, gv in matched],
        "different": [(name, declaration_snapshot(rv), declaration_snapshot(gv)) for name, rv, gv in cmis],
        "rust_only": [(name, declaration_snapshot(rv)) for name, rv in conly],
        "go_only": [(name, declaration_snapshot(gv)) for name, gv in gonly],
    }}
    for name, rv, gv in cmis:
        observations[f"constant:{name}"] = {"kind": "constant-pair", "state": "source-expressions-differ", "snapshot": {
            "rust": declaration_snapshot(rv), "go": declaration_snapshot(gv),
        }}
    for name, rv in conly:
        observations[f"constant-rust-only:{name}"] = {"kind": "constant-candidate", "state": "no-same-name-go-declaration", "snapshot": {"declarations": declaration_snapshot(rv)}}
    for name, gv in gonly:
        observations[f"constant-go-only:{name}"] = {"kind": "constant-candidate", "state": "no-same-name-rust-declaration", "snapshot": {"declarations": declaration_snapshot(gv)}}
    for harness in sorted(set(rust_pins) | set(go_pins)):
        observations[f"pin:{harness}"] = {"kind": "harness-pin", "state": "equal" if rust_pins.get(harness) == go_pins.get(harness) else "different",
            "snapshot": {"rust": rust_pins.get(harness), "go": go_pins.get(harness),
                         "rust_file_sha256": digest(pin_rust_path), "go_file_sha256": digest(pin_go_path)}}
    sync_snapshot_by_key = {}
    for source_root, go_root, rust_count, go_count, embed_count, missing_go, extra_go, content_diffs in sync_results:
        source_path, go_path = RUST_ROOT / source_root, GO / go_root
        source_map = {p.relative_to(source_path).as_posix(): digest(p) for p in files_under(source_path)}
        go_map = {p.relative_to(go_path).as_posix(): digest(p) for p in files_under(go_path)}
        owner_sources = sorted({owner for name in go_map for owner in embed_owners.get((go_path / name).resolve(), set())})
        snapshot = {"rust_files": source_map, "go_files": go_map,
                    "go_embed_sources": {rel(p): digest(p) for p in owner_sources},
                    "sync_script_sha256": digest(GO / "scripts/sync-assets.sh")}
        key = f"sync-root:{source_root}"
        observations[key] = {"kind": "sync-root", "state": "all-exact-and-embedded" if source_map == go_map and embed_count == go_count else "different", "snapshot": snapshot}
        sync_snapshot_by_key[source_root] = snapshot
    for manifest in sorted((RUST_ROOT / "mj-harness-install/assets").rglob("runtime.json")):
        go_copy = GO / "internal/harnessinstall/assets" / manifest.relative_to(RUST_ROOT / "mj-harness-install/assets")
        observations[f"runtime-manifest:{rel(manifest)}"] = {"kind": "runtime-manifest",
            "state": "byte-identical" if go_copy.is_file() and digest(manifest) == digest(go_copy) else "different-or-missing",
            "snapshot": {"rust_sha256": digest(manifest), "go_path": rel(go_copy),
                         "go_sha256": digest(go_copy) if go_copy.is_file() else None}}
    for key, record in verdict_data.get("items", {}).items():
        if record.get("kind") == "manual":
            observations[key] = {"kind": "manual", "state": "measured", "snapshot": {}}
    fixture_paths = [key.removeprefix("fixture:") for key, observation in observations.items()
                     if observation["kind"] == "artifact"]
    _FIXTURE_READER_SNAPSHOTS = prepare_fixture_reader_snapshots(fixture_paths)
    if args.observations:
        Path(args.observations).write_text(json_bytes(observations), encoding="utf-8")

    if args.record:
        if args.record not in observations:
            print(f"cannot record unknown item {args.record!r}", file=sys.stderr)
            return 2
        record = verdict_data.get("items", {}).get(args.record)
        if not record or not record.get("verdict") or not record.get("evidence"):
            print(f"add a reviewed verdict and evidence for {args.record!r} before recording its snapshot", file=sys.stderr)
            return 2
        snapshot = dict(observations[args.record]["snapshot"])
        snapshot["evidence_watch"] = evidence_snapshot(record)
        record["snapshot"] = snapshot
        VERDICTS_PATH.write_text(json_bytes(verdict_data), encoding="utf-8")

    statuses = assess_verdicts(observations, verdict_data)
    migration_record = verdict_data.get("items", {}).get("scope:migration-sql", {})
    lines = ["# Rust/Go artifact and shared-constant parity", "",
             f"Run: `python3 -I {rel(Path(__file__))}`. `--check` exits 2 for UNVERIFIED or STALE in-scope items. Rust commit read: `{rust.commit}`.", "",
             "## Summary", "", "| Area | Count | Status counts |", "|---|---:|---|"]
    groups = defaultdict(list)
    for key, observation in observations.items():
        if verdict_data.get("items", {}).get(key, {}).get("scope") == "out-of-scope":
            continue
        groups[observation["kind"]].append(statuses.get(key, "UNVERIFIED"))
    for kind in sorted(groups):
        counts = defaultdict(int)
        states = defaultdict(int)
        for status in groups[kind]:
            counts[status] += 1
        for item_key, observation in observations.items():
            if (observation["kind"] == kind and "state" in observation
                    and verdict_data.get("items", {}).get(item_key, {}).get("scope") != "out-of-scope"):
                states[observation["state"]] += 1
        detail = ", ".join(f"{name}: {counts[name]}" for name in ("VERIFIED", "UNVERIFIED", "STALE") if counts[name])
        if states:
            detail += "; measured: " + ", ".join(f"{name}: {states[name]}" for name in sorted(states))
        lines.append(f"| {kind} | {len(groups[kind])} | {detail} |")
    external_assets = defaultdict(list)
    for key, observation in observations.items():
        record = verdict_data.get("items", {}).get(key, {})
        if observation["kind"] == "embed" and record.get("sync_roots") == []:
            external_assets[observation["snapshot"]["asset"]].append(statuses.get(key, "UNVERIFIED"))
        if record.get("external_embed_asset"):
            external_assets[record["external_embed_asset"]].append(statuses.get(key, "UNVERIFIED"))
    external_counts = defaultdict(int)
    for item_statuses in external_assets.values():
        item_status = "VERIFIED" if all(value == "VERIFIED" for value in item_statuses) else "STALE" if "STALE" in item_statuses else "UNVERIFIED"
        external_counts[item_status] += 1
    lines.append(f"| unique embedded assets outside sync-assets roots | {len(external_assets)} | " + ", ".join(f"{name}: {external_counts[name]}" for name in ("VERIFIED", "UNVERIFIED", "STALE") if external_counts[name]) + " |")
    in_scope = [status for key, status in statuses.items()
                if verdict_data.get("items", {}).get(key, {}).get("scope") != "out-of-scope"]
    lines += ["", f"Total in-scope items: **{len(in_scope)}**; verified **{in_scope.count('VERIFIED')}**; unverified **{in_scope.count('UNVERIFIED')}**; stale **{in_scope.count('STALE')}**.", "",
              "## Item verdicts", "", "Each conclusion below comes from `verdicts.json`; measured snapshots are regenerated on every run. `UNVERIFIED` means no verdict and evidence were recorded. `STALE` means a watched source or measured item changed since the verdict was recorded.", ""]
    for key in sorted(observations):
        observation = observations[key]
        status = statuses.get(key, "UNVERIFIED")
        record = verdict_data.get("items", {}).get(key, {})
        if record.get("scope") == "out-of-scope":
            continue
        lines.append(f"### {key}")
        lines.append("")
        lines.append(f"- Status: **{status}**; measured state: `{observation.get('state', 'n/a')}`.")
        if record.get("verdict"):
            lines.append(f"- Verdict: {record['verdict']}")
        if record.get("evidence"):
            lines.append(f"- Evidence: {record['evidence']}")
        if record.get("consequence"):
            lines.append(f"- Consequence: {record['consequence']}")
        if "sync_roots" in record:
            roots = record["sync_roots"]
            lines.append("- sync-assets coverage: " + (", ".join(f"`{root}`" for root in roots) if roots else "outside all copy roots") + ".")
        if record.get("external_embed_asset"):
            lines.append(f"- Additional test-only embedded asset outside sync-assets roots: `{record['external_embed_asset']}`.")
        if observation["kind"] == "artifact":
            snap = observation["snapshot"]
            rust_path = RUST_ROOT / key.removeprefix("fixture:")
            different_names = [(p, h) for p, h in snap["same_name_go_candidates"] if h != snap["rust_sha256"]]
            differences = ", ".join(f"`{peer}` ({short_diff(rust_path, ROOT / peer)})" for peer, _ in different_names) or "none"
            lines.append(f"- Rust: `{rel(rust_path)}` ({snap['rust_sha256']}); Go exact copies: {', '.join(f'`{p}`' for p in snap['exact_go_copies']) or 'none'}; same-name different-content candidates: {differences}.")
        elif observation["kind"] == "embed":
            snap = observation["snapshot"]
            lines.append(f"- Rust embed: `{snap['source']}` `{snap['literal']}` → `{snap['asset']}` ({snap['asset_sha256'] or 'missing'}); Go embedded copies: {', '.join(f'`{p}`' for p in snap['go_embedded_copies']) or 'none'}.")
        elif observation["kind"] == "constant-pair":
            lines.append(f"- Rust declarations: `{json.dumps(observation['snapshot']['rust'], sort_keys=True)}`; Go declarations: `{json.dumps(observation['snapshot']['go'], sort_keys=True)}`.")
        elif observation["kind"] in {"constant-candidate", "harness-pin", "runtime-manifest", "sync-root"}:
            lines.append(f"- Measured data: `{json.dumps(observation['snapshot'], sort_keys=True, ensure_ascii=False)}`.")
        elif observation["kind"] == "constant-inventory":
            snap = observation["snapshot"]
            lines.append(f"- Same-name lexical inventory: equal {len(snap['equal'])}, expression-different {len(snap['different'])}, Rust-only {len(snap['rust_only'])}, Go-only {len(snap['go_only'])}.")
        lines.append("")

    lines += ["## Store migration SQL inventory (out of scope)", "",
              f"Owner decision: {migration_record.get('verdict', 'UNVERIFIED')}. {migration_record.get('evidence', '')} {migration_record.get('consequence', '')}", "",
              f"Mechanical extraction found {len(migration_results)} numbered blocks in `{rel(migration_rust_path)}` and `{rel(migration_go_path)}`. It is informational and excluded from `--check`.", "",
              "| Revision | Rust SQL snippets | Go SQL snippets | Extracted text equal |", "|---:|---:|---:|---|"]
    for rev, has_r, has_g, same, rc, gc, _, _ in migration_results:
        lines.append(f"| {rev} | {rc if has_r else 'missing'} | {gc if has_g else 'missing'} | {'yes' if same else 'no/incomplete'} |")
    lines += ["", f"Embedded SQL files excluded from gated embed checks: {len(migration_embeds)} references across {len({rel(asset) for _, _, asset, _ in migration_embeds})} unique assets. Their byte comparisons are informational only.", ""]
    for source, literal, asset, _ in sorted(migration_embeds, key=lambda row: (rel(row[0]), row[1])):
        peers = sorted(rel(path) for path in go_hashes.get(digest(asset), [])) if rust_exists(asset) else []
        lines.append(f"- Rust `{rel(source)}` embeds `{literal}` → `{rel(asset)}`; Go byte matches: {', '.join(f'`{peer}`' for peer in peers) or 'none'}.")
    lines += ["", "## Coverage limits", "",
              "Rust embed discovery recognizes literal `include_str!`, `include_bytes!`, and `include_dir!` paths in production Rust sources. It does not resolve assets loaded dynamically by build scripts or macros such as `rust-embed`; those mechanisms need a separate source audit.",
              "Fixture discovery uses conventional fixture/testdata/golden directories, test-data extensions, and names indicating expected output, transcripts, or recorded frames. Files outside those conventions may not be discovered.", ""]
    report = "\n".join(lines) + "\n"
    if args.out:
        output_dir = Path(args.out)
        output_dir.mkdir(parents=True, exist_ok=True)
        (output_dir / "findings.md").write_text(report, encoding="utf-8")
    else:
        print(report, end="")
    if args.observations:
        print(f"wrote observations: {args.observations}", file=sys.stderr)
    failures = [key for key, status in statuses.items()
                if status in {"UNVERIFIED", "STALE"}
                and verdict_data.get("items", {}).get(key, {}).get("scope") != "out-of-scope"]
    if args.check and failures:
        print(f"--check failed: {len(failures)} UNVERIFIED/STALE item(s)", file=sys.stderr)
        return 2
    return 0


def main():
    parser = argparse.ArgumentParser(description="Check Rust/Go artifact and shared-constant parity.")
    parser.add_argument("--out", metavar="DIR", help="write findings.md into DIR (default: stdout)")
    parser.add_argument("--check", action="store_true", help="exit 2 if any item is unverified or stale")
    parser.add_argument("--observations", metavar="PATH", help="write current measured snapshots as JSON")
    parser.add_argument("--record", metavar="ITEM", help="refresh one reviewed item's snapshot in verdicts.json")
    args = parser.parse_args()
    global RUST_TRACKED_PATHS
    with rust_source(ROOT) as rust:
        RUST_TRACKED_PATHS = rust.tracked
        return run_audit(args, rust)


if __name__ == "__main__":
    raise SystemExit(main())
