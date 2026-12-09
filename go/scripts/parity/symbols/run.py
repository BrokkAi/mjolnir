#!/usr/bin/env python3
"""Inventory Rust/Go symbols and check previously reviewed leads."""

import argparse
import collections
import hashlib
import json
import os
import pathlib
import re
import subprocess
import sys
import tomllib

SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
ROOT = SCRIPT_DIR.parents[3]
GO_ITEMS = SCRIPT_DIR / "goitems"
sys.path.insert(0, str(SCRIPT_DIR.parent))
from rust_source import rust_source  # noqa: E402

PLUMBING = set(
    (
        "Display Debug From Into TryFrom Default Clone PartialEq Eq Hash Ord PartialOrd "
        "Serialize Deserialize Drop Error FromStr Deref DerefMut AsRef AsMut"
    ).split()
)
KINDS = {
    "fn": ["fn"],
    "variant": ["const", "var", "type"],
    "struct": ["type"],
    "enum": ["type"],
    "trait": ["type"],
    "type": ["type"],
    "const": ["const", "var"],
    "static": ["const", "var"],
}
TEST_MODULE = re.compile(
    r"#\s*\[\s*cfg\s*\([^\]]*\btest\b[^\]]*\)\s*\]\s*"
    r"(?:pub(?:\([^)]*\))?\s+)?mod\s+(\w+)\s*;"
)
TEST_PATH = re.compile(r"(^tests?(?:\.rs)?$|_tests?(?:\.rs)?$|test_fixtures)")
MARKER = re.compile(
    r"unported|not ported|not implemented|unimplemented|(?:TODO|FIXME|XXX).*\b(?:port|rust)\b",
    re.I,
)
PLATFORM_ERROR = re.compile(r"unsupported|not supported|unavailable|not implemented|not yet", re.I)


def norm(value):
    """Normalize an identifier for case/underscore-insensitive matching."""
    return re.sub("[^a-z0-9]", "", value.lower())


def run_json_lines(command, cwd=None):
    """Run an extractor, forwarding diagnostics and decoding its records."""
    result = subprocess.run(command, cwd=cwd, text=True, capture_output=True, check=True)
    if result.stderr:
        print(result.stderr, file=sys.stderr)
    return [json.loads(line) for line in result.stdout.splitlines()]


def rust_files(crate, rust):
    """Find source files, excluding external test modules and obvious test paths."""
    source = pathlib.Path(crate) / "src"
    paths = [pathlib.Path(p) for p in sorted(rust.tracked)
             if p.endswith(".rs") and pathlib.Path(p).is_relative_to(source)]
    excluded = set()
    for parent in paths:
        text = (rust.root / parent).read_text(errors="replace")
        for match in TEST_MODULE.finditer(text):
            base = parent.parent if parent.stem in ("lib", "main", "mod") else parent.with_suffix("")
            excluded.add(base / match[1])
            excluded.add((base / match[1]).with_suffix(".rs"))
    return [
        path
        for path in paths
        if not any(path == item or path.is_relative_to(item) for item in excluded)
        and not any(TEST_PATH.search(part) for part in path.parts)
    ]


def go_files(crate):
    """Map a Rust crate to its Go package and binary entry points."""
    package = crate.removeprefix("mj-").replace("-", "")
    if crate == "mj-import":
        package = "mjimport"
    directories = [pathlib.Path("go/internal") / package]
    if crate == "mj-cli":
        directories.append(pathlib.Path("go/cmd/mj"))
    if crate == "mj-client":
        # The wire types the store shares with the client live in wiretypes.
        directories.append(pathlib.Path("go/internal/wiretypes"))
    if crate == "mj-worker-bin":
        directories.append(pathlib.Path("go/cmd/mj-worker"))
    if crate == "voice-worker":
        directories = [pathlib.Path("go/voice-worker")]
    return [
        path
        for directory in directories
        for path in sorted(directory.rglob("*.go"))
        if not path.name.endswith("_test.go")
    ]


def extract_items(crates, rust, extra_go_location=None):
    """Run the independent parsers and group their records by crate and file."""
    subprocess.run(
        ["cargo", "build", "--locked", "--manifest-path", str(SCRIPT_DIR / "rustitems/Cargo.toml")],
        check=True,
        stdout=sys.stderr,
    )
    files = {crate: rust_files(crate, rust) for crate in crates}
    packages = {crate: go_files(crate) for crate in crates}
    rust_paths = [str(rust.root / path) for crate in crates for path in files[crate]]
    rust_items = run_json_lines([str(SCRIPT_DIR / "rustitems/target/debug/parity-rustitems"), *rust_paths])
    go_paths = sorted({str(path) for paths in packages.values() for path in paths})
    verdict_data = json.loads((SCRIPT_DIR / "verdicts.json").read_text())
    location_paths = {m.group(1) for verdict in verdict_data["verdicts"]
                      for m in re.finditer(r"(go/[^ :]+\.go):\d+", verdict["go_location"])}
    if extra_go_location:
        match = re.fullmatch(r"(go/[^ :]+\.go):\d+", extra_go_location)
        if not match:
            raise ValueError("--go-location must be a Go path followed by :line")
        location_paths.add(match.group(1))
    all_go_paths = sorted(set(go_paths) | {p for p in location_paths if (ROOT / p).is_file()})
    args = [os.path.relpath(ROOT / path, GO_ITEMS) for path in all_go_paths]
    go = run_json_lines(["go", "run", ".", "--", *args], cwd=GO_ITEMS)
    by_file = collections.defaultdict(list)
    go_evidence = {}
    for item in go:
        item["file"] = str((GO_ITEMS / item["file"]).resolve().relative_to(ROOT))
        body_hash = item.pop("body_hash", None)
        if body_hash:
            go_evidence[(item["file"], item["name"], item["owner"])] = {
                "hash": body_hash, "lines": item["body_lines"], "line": item["line"], "end": item["end"]
            }
        by_file[item["file"]].append(item)
    by_crate = collections.defaultdict(list)
    tests = collections.defaultdict(list)
    rust_evidence = collections.defaultdict(list)
    for item in rust_items:
        item["file"] = str(pathlib.Path(item["file"]).relative_to(rust.root))
        tokens = item.pop("body_tokens", None)
        if tokens is not None:
            identity = json.dumps(rust_item_key(item), separators=(",", ":"))
            rust_evidence[identity].append(
                {"line": item["line"], "hash": hashlib.sha256(tokens.encode()).hexdigest()}
            )
        if item["kind"] == "testblock":
            tests[item["file"]].append((item["line"], item["end"]))
        else:
            by_crate[item["file"].split("/")[0]].append(item)
    return files, packages, go_paths, by_file, by_crate, tests, rust_evidence, go_evidence


def modules_for(crate, files, go_paths, tests, rust_root):
    """Map filenames and count nonblank lines outside recognized test blocks."""
    modules = []
    for path in files:
        parts = path.relative_to(pathlib.Path(crate) / "src").with_suffix("").parts
        stem = "_".join(parts).removesuffix("_mod")
        candidates = [
            candidate
            for candidate in go_paths
            if candidate.stem == stem
            or candidate.stem.startswith(stem + "_")
            or (stem.endswith("_macos") and candidate.stem == stem[:-6] + "_darwin")
        ]
        rust_lines = sum(
            bool(line.strip()) and not any(start <= index <= end for start, end in tests[str(path)])
            for index, line in enumerate((rust_root / path).read_text(errors="replace").splitlines(), 1)
        )
        go_lines = sum(
            sum(bool(line.strip()) for line in candidate.read_text(errors="replace").splitlines())
            for candidate in candidates
        )
        modules.append(
            dict(
                file=str(path), rust_lines=rust_lines, go=[str(p) for p in candidates], go_lines=go_lines
            )
        )
    return modules


def index_go_items(items):
    """Index Go identifiers by every suffix and simple string literal."""
    suffixes = collections.defaultdict(list)
    values = collections.defaultdict(list)
    for item in items:
        name = norm(item["name"])
        for index in range(len(name)):
            suffixes[(item["kind"], name[index:])].append(item)
        if item.get("value"):
            values[(item["kind"], norm(item["value"]))].append(item)
    return suffixes, values


def matches_prefix(prefix, tokens):
    """Accept a prefix composed of module, crate or owner tokens."""
    possible = {0}
    for index in range(len(prefix) + 1):
        if index in possible:
            possible.update(index + len(token) for token in tokens if prefix.startswith(token, index))
    return len(prefix) in possible


def item_context(crate, item):
    """Derive identifier, wire spelling, owner and permitted prefix tokens."""
    name = norm(item["name"])
    wire = name
    if item["kind"] == "variant":
        renamed = re.search(r'rename\s*=\s*"([^"]+)"', " ".join(item["serde"]))
        if renamed:
            wire = norm(renamed.group(1))
    owner = norm(item["owner"].split("<")[0].split("::")[-1].strip())
    parts = pathlib.Path(item["file"]).relative_to(pathlib.Path(crate) / "src").with_suffix("").parts
    tokens = {
        norm(token) for part in parts for token in part.split("_") if token not in ("lib", "mod", "main")
    }
    tokens.update({owner, norm(crate.removeprefix("mj-")), norm("".join(parts)), norm("_".join(parts))})
    tokens.discard("")
    return name, wire, owner, parts, tokens


def candidate_matches(item, candidate, target, name, wire, owner, tokens):
    """Check name, module prefix and receiver constraints for one candidate."""
    go_name = norm(candidate["name"])
    exact = go_name == target or (
        item["kind"] == "fn" and name == "new" and owner and go_name == "new" + owner
    )
    prefixed = (
        go_name.endswith(target) and matches_prefix(go_name[: -len(target)], tokens) if target else False
    )
    if item["kind"] == "variant" and candidate.get("value") and norm(candidate["value"]) == wire:
        exact = True
    if not (exact or prefixed):
        return False
    if item["kind"] == "fn" and item.get("has_receiver") and not candidate["owner"] and go_name == name:
        return False
    if item["kind"] == "fn" and candidate["owner"]:
        if not owner:
            return False
        go_owner = norm(candidate["owner"])
        if go_owner != owner and not go_owner.endswith(owner) and not owner.endswith(go_owner):
            return False
    return True


def matching_items(crate, item, suffixes, values):
    """Return candidate Go records in the original inventory's preference order."""
    name, wire, owner, parts, tokens = item_context(crate, item)
    found = []
    for kind in KINDS[item["kind"]]:
        target = owner + name if item["kind"] == "variant" else name
        candidates = list(suffixes[(kind, target)])
        if item["kind"] == "fn" and name == "new" and owner:
            candidates += suffixes[(kind, "new" + owner)]
        if item["kind"] == "variant":
            candidates += values[(kind, wire)]
        for candidate in candidates:
            if candidate_matches(item, candidate, target, name, wire, owner, tokens):
                found.append(candidate)
    cfg = " ".join(item["cfg"])
    platform = ""
    if re.search(r"(?<!not \()\bwindows\b", cfg):
        platform = "windows"
    elif "linux" in cfg and "not" not in cfg:
        platform = "linux"
    elif "macos" in cfg and "not" not in cfg:
        platform = "darwin"
    expected_file = str(
        pathlib.Path("go/internal")
        / crate.removeprefix("mj-").replace("-", "")
        / ("_".join(parts) + ".go")
    )
    found.sort(
        key=lambda candidate: (
            platform and not candidate["file"].endswith("_" + platform + ".go"),
            candidate["file"] != expected_file,
            bool(candidate["owner"]) != bool(owner),
            len(candidate["name"]),
            candidate["file"],
            candidate["line"],
        )
    )
    return found


def inventory_crate(crate, files, go_paths, rust_items, by_file, tests, rust_root):
    """Build one crate's module, unmatched and small-body candidate inventory."""
    go_items = [item for path in go_paths for item in by_file[str(path)]]
    suffixes, values = index_go_items(go_items)
    unmatched = []
    matched = []
    hollow = []
    plumbing = []
    for item in rust_items:
        if item["trait"] and any(re.search(r"\b" + trait + r"\b", item["trait"]) for trait in PLUMBING):
            plumbing.append(item)
            continue
        found = matching_items(crate, item, suffixes, values)
        if not found:
            unmatched.append(item)
            continue
        candidate = found[0]
        pair = {"rust": item, "go": candidate}
        matched.append(pair)
        if (
            item["kind"] == "fn"
            and item["body_lines"] >= 10
            and 0 < candidate["body_lines"] <= 3
            and not candidate["delegate"]
        ):
            hollow.append(pair)
    return dict(
        modules=modules_for(crate, files, go_paths, tests, rust_root),
        items=len(rust_items),
        matched=len(matched),
        plumbing=plumbing,
        unmatched=unmatched,
        hollow=hollow,
    )


def census(go_paths):
    """Find port markers and platform error markers in production Go files."""
    markers = []
    platform_stubs = []
    for path in go_paths:
        for index, line in enumerate(pathlib.Path(path).read_text(errors="replace").splitlines(), 1):
            if MARKER.search(line):
                markers.append(dict(file=path, line=index, text=line.strip()))
            if re.search(r"_(windows|darwin)\.go$", path) and PLATFORM_ERROR.search(line):
                platform_stubs.append(dict(file=path, line=index, text=line.strip()))
    return markers, platform_stubs


def inventory(rust, extra_go_location=None):
    """Build the original JSON document without changing its shape or ordering."""
    crates = tomllib.loads((rust.root / "Cargo.toml").read_text())["workspace"]["members"]
    files, packages, go_paths, by_file, by_crate, tests, rust_evidence, go_evidence = extract_items(
        crates, rust, extra_go_location
    )
    output = {}
    for crate in crates:
        output[crate] = inventory_crate(
            crate, files[crate], packages[crate], by_crate[crate], by_file, tests, rust.root
        )
    markers, platform_stubs = census(go_paths)
    result = dict(rust_commit=rust.commit, crates=output, markers=markers, platform_stubs=platform_stubs)
    return result, rust_evidence, go_evidence


def rust_item_key(item):
    """Identify an item independently of line-number shifts."""
    return [
        item["file"].split("/")[0],
        item["file"],
        item["name"],
        item["owner"],
        item["trait"],
        item["cfg"],
    ]


def review_leads(result, rust_root):
    """Return deterministic identities for the four reviewed lead classes."""
    leads = []
    large = [
        item
        for inventory in result["crates"].values()
        for item in inventory["unmatched"]
        if item["kind"] == "fn" and item["body_lines"] >= 15
    ]
    identity_counts = collections.Counter(
        json.dumps(rust_item_key(item), separators=(",", ":")) for item in large
    )
    occurrences = collections.Counter()
    for crate, inventory in result["crates"].items():
        for item in inventory["unmatched"]:
            if item["kind"] != "fn" or item["body_lines"] < 15:
                continue
            key = rust_item_key(item)
            base = json.dumps(key, separators=(",", ":"))
            fingerprint = ""
            if identity_counts[base] > 1:
                lines = (rust_root / item["file"]).read_text(errors="replace").splitlines(keepends=True)
                body = "".join(lines[item["line"] - 1 : item["end"]])
                fingerprint = hashlib.sha256(body.encode()).hexdigest()
            occurrence_key = (base, fingerprint)
            occurrence = occurrences[occurrence_key]
            occurrences[occurrence_key] += 1
            leads.append({"key": ["unmatched_fn", *key, fingerprint, occurrence], "rust": item})
        for pair in inventory["hollow"]:
            go = pair["go"]
            key = ["hollow", *rust_item_key(pair["rust"]), go["file"], go["name"], go["owner"]]
            base = json.dumps(key, separators=(",", ":"))
            occurrence = occurrences[base]
            occurrences[base] += 1
            leads.append({"key": [*key, occurrence], "rust": pair["rust"], "go": go})
        for module in inventory["modules"]:
            if not module["go"]:
                leads.append({"key": ["module_missing", crate, module["file"]], "module": module})
            if module["rust_lines"] >= 100 and module["go_lines"] / module["rust_lines"] < 0.4:
                leads.append({"key": ["module_ratio", crate, module["file"]], "module": module})
    return leads


def key_text(key):
    """Serialize a review identity consistently."""
    return json.dumps(key, separators=(",", ":"))


def go_reference(item, go_evidence):
    """Identify the enclosing Go function at a reviewed location."""
    match = re.search(r"(go/[^ :]+\.go):(\d+)", item["go_location"])
    if not match:
        raise ValueError(f"no Go file and line in {item['go_location']!r}")
    path, line = match.group(1), int(match.group(2))
    found = [(key, body) for key, body in go_evidence.items()
             if key[0] == path and body["line"] <= line <= body["end"]]
    if len(found) != 1:
        raise ValueError(f"location {path}:{line} has {len(found)} enclosing functions")
    key, body = found[0]
    return {"file": key[0], "name": key[1], "owner": key[2],
            "hash": body["hash"], "lines": body["lines"]}


def current_evidence(verdict, lead, rust_evidence, go_evidence):
    """Capture evidence for a reviewed lead after an explicit human review."""
    kind = verdict["key"][0]
    if kind.startswith("module_"):
        module = lead["module"]
        return {"rust_lines": module["rust_lines"], "go_lines": module["go_lines"]}
    rust = lead["rust"]
    identity = key_text(rust_item_key(rust))
    bodies = [body["hash"] for body in rust_evidence.get(identity, []) if body["line"] == rust["line"]]
    if len(bodies) != 1:
        raise ValueError(f"Rust body is ambiguous or missing: {identity}")
    if kind == "hollow":
        go = lead["go"]
        key = (go["file"], go["name"], go["owner"])
        body = go_evidence[key]
        reference = {"file": key[0], "name": key[1], "owner": key[2],
                     "hash": body["hash"], "lines": body["lines"]}
    else:
        reference = go_reference(verdict, go_evidence)
    return {"rust_hash": bodies[0], "rust_count": sum(body["hash"] == bodies[0]
                                                       for body in rust_evidence[identity]),
            "go": reference}


def stale_reason(verdict, result, rust_evidence, go_evidence):
    """Revalidate evidence even when the original lead no longer qualifies."""
    evidence = verdict.get("evidence")
    if not evidence:
        return "evidence missing"
    key = verdict["key"]
    if key[0].startswith("module_"):
        modules = result["crates"].get(key[1], {}).get("modules", [])
        module = next((m for m in modules if m["file"] == key[2]), None)
        if not module:
            return "Rust module missing"
        if evidence != {"rust_lines": module["rust_lines"], "go_lines": module["go_lines"]}:
            return "module line counts changed"
        return None
    identity = key_text(key[1:7])
    bodies = rust_evidence.get(identity, [])
    count = sum(body["hash"] == evidence.get("rust_hash") for body in bodies)
    if not count or count != evidence.get("rust_count"):
        return "Rust body changed or disappeared"
    go = evidence.get("go", {})
    body = go_evidence.get((go.get("file"), go.get("name"), go.get("owner")))
    if not body:
        return "Go function disappeared"
    if go.get("hash") != body["hash"]:
        return "Go body changed"
    if key[0] == "hollow" and go.get("lines") != body["lines"]:
        return "Go body line count changed"
    return None


def check_verdicts(result, rust_root, rust_evidence, go_evidence, output_dir=None):
    """Report new leads and previously reviewed evidence that became stale."""
    data = json.loads((SCRIPT_DIR / "verdicts.json").read_text())
    verdicts = {}
    for verdict in data["verdicts"]:
        key = key_text(verdict["key"])
        if key in verdicts:
            raise ValueError(f"duplicate verdict key: {key}")
        if not verdict.get("verdict") or not verdict.get("go_location"):
            raise ValueError(f"verdict lacks classification or Go location: {key}")
        verdicts[key] = verdict
    leads = review_leads(result, rust_root)
    missing = [lead for lead in leads if key_text(lead["key"]) not in verdicts]
    stale = [{"key": verdict["key"], "reason": reason} for verdict in verdicts.values()
             if (reason := stale_reason(verdict, result, rust_evidence, go_evidence))]
    if output_dir:
        (output_dir / "unreviewed.json").write_text(json.dumps(missing, indent=2) + "\n")
        (output_dir / "stale.json").write_text(json.dumps(stale, indent=2) + "\n")
    for lead in missing:
        print("unreviewed: " + key_text(lead["key"]), file=sys.stderr)
    for item in stale:
        print("STALE: " + key_text(item["key"]) + ": " + item["reason"], file=sys.stderr)
    print(f"checked {len(leads)} leads; {len(missing)} unreviewed; {len(stale)} stale", file=sys.stderr)
    return 2 if missing or stale else 0


def record_verdict(key, result, rust_root, rust_evidence, go_evidence, go_location):
    """Refresh one reviewed lead; never infer a replacement Go location."""
    path = SCRIPT_DIR / "verdicts.json"
    data = json.loads(path.read_text())
    found = [v for v in data["verdicts"] if v["key"] == key]
    leads = [lead for lead in review_leads(result, rust_root) if lead["key"] == key]
    if len(found) != 1 or len(leads) > 1:
        raise ValueError("--record requires exactly one existing verdict and at most one current lead")
    verdict = found[0]
    if not leads:
        leads = [recover_lead(verdict, result, rust_evidence, go_evidence)]
    if go_location:
        if key[0] != "unmatched_fn":
            raise ValueError("--go-location applies only to an unmatched-function verdict")
        verdict["go_location"] = go_location
    elif key[0] == "unmatched_fn" and verdict.get("evidence"):
        old_go = verdict["evidence"]["go"]
        old_key = (old_go["file"], old_go["name"], old_go["owner"])
        if old_key not in go_evidence:
            raise ValueError("old Go function disappeared; review and supply --go-location PATH:LINE")
        body = go_evidence[old_key]
        verdict["go_location"] = re.sub(
            r"go/[^ :]+\.go:\d+", f"{old_go['file']}:{body['line']}", verdict["go_location"], count=1
        )
    verdict["evidence"] = current_evidence(verdict, leads[0], rust_evidence, go_evidence)
    path.write_text(json.dumps(data, indent=2) + "\n")
    print("recorded: " + key_text(key), file=sys.stderr)


def recover_lead(verdict, result, rust_evidence, go_evidence):
    """Locate a reviewed item that no longer meets the lead threshold."""
    key = verdict["key"]
    if key[0].startswith("module_"):
        modules = result["crates"].get(key[1], {}).get("modules", [])
        module = next((m for m in modules if m["file"] == key[2]), None)
        if module is None:
            raise ValueError("reviewed Rust module disappeared")
        return {"key": key, "module": module}
    bodies = rust_evidence.get(key_text(key[1:7]), [])
    if len(bodies) != 1:
        raise ValueError("reviewed Rust function is missing or ambiguous; review its identity")
    rust = dict(file=key[2], name=key[3], owner=key[4], trait=key[5], cfg=key[6], line=bodies[0]["line"])
    lead = {"key": key, "rust": rust}
    if key[0] == "hollow":
        go_key = tuple(key[7:10])
        if go_key not in go_evidence:
            raise ValueError("reviewed Go function disappeared")
        lead["go"] = dict(file=go_key[0], name=go_key[1], owner=go_key[2])
    return lead


def main():
    """Emit the inventory and, when requested, check reviewed lead coverage."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=pathlib.Path, help="write symbols.json under this directory")
    parser.add_argument("--check", action="store_true", help="exit 2 for new or stale leads")
    parser.add_argument("--record", help="refresh one reviewed verdict, identified by its JSON key")
    parser.add_argument("--go-location", help="reviewed replacement Go function as PATH:LINE")
    args = parser.parse_args()
    if args.out:
        args.out = args.out.resolve()
    os.chdir(ROOT)
    with rust_source(ROOT) as rust:
        result, rust_evidence, go_evidence = inventory(rust, args.go_location)
        if args.go_location and not args.record:
            parser.error("--go-location requires --record")
        if args.record:
            record_verdict(
                json.loads(args.record), result, rust.root, rust_evidence, go_evidence, args.go_location
            )
        rendered = json.dumps(result, indent=2) + "\n"
        if args.out:
            args.out.mkdir(parents=True, exist_ok=True)
            (args.out / "symbols.json").write_text(rendered)
        else:
            sys.stdout.write(rendered)
        if args.check:
            return check_verdicts(result, rust.root, rust_evidence, go_evidence, args.out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
