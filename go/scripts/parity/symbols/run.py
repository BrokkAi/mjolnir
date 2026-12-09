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


def rust_files(crate, rust_root):
    """Find source files, excluding external test modules and obvious test paths."""
    source = rust_root / crate / "src"
    excluded = set()
    for parent in source.rglob("*.rs"):
        text = parent.read_text(errors="replace")
        for match in TEST_MODULE.finditer(text):
            base = parent.parent if parent.stem in ("lib", "main", "mod") else parent.with_suffix("")
            excluded.add(base / match[1])
            excluded.add((base / match[1]).with_suffix(".rs"))
    return [
        path.relative_to(rust_root)
        for path in sorted(source.rglob("*.rs"))
        if not any(path == item or path.is_relative_to(item) for item in excluded)
        and not any(TEST_PATH.search(part) for part in path.relative_to(rust_root).parts)
    ]


def go_files(crate):
    """Map a Rust crate to its Go package and binary entry points."""
    package = crate.removeprefix("mj-").replace("-", "")
    if crate == "mj-import":
        package = "mjimport"
    directories = [pathlib.Path("go/internal") / package]
    if crate == "mj-cli":
        directories.append(pathlib.Path("go/cmd/mj"))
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


def extract_items(crates, rust_root):
    """Run the independent parsers and group their records by crate and file."""
    subprocess.run(
        ["cargo", "build", "--locked", "--manifest-path", str(SCRIPT_DIR / "rustitems/Cargo.toml")],
        check=True,
        stdout=sys.stderr,
    )
    files = {crate: rust_files(crate, rust_root) for crate in crates}
    packages = {crate: go_files(crate) for crate in crates}
    rust_paths = [str(rust_root / path) for crate in crates for path in files[crate]]
    rust = run_json_lines([str(SCRIPT_DIR / "rustitems/target/debug/parity-rustitems"), *rust_paths])
    go_paths = sorted({str(path) for paths in packages.values() for path in paths})
    args = [os.path.relpath(ROOT / path, GO_ITEMS) for path in go_paths]
    go = run_json_lines(["go", "run", ".", "--", *args], cwd=GO_ITEMS)
    by_file = collections.defaultdict(list)
    for item in go:
        item["file"] = str((GO_ITEMS / item["file"]).resolve().relative_to(ROOT))
        by_file[item["file"]].append(item)
    by_crate = collections.defaultdict(list)
    tests = collections.defaultdict(list)
    for item in rust:
        item["file"] = str(pathlib.Path(item["file"]).relative_to(rust_root))
        if item["kind"] == "testblock":
            tests[item["file"]].append((item["line"], item["end"]))
        else:
            by_crate[item["file"].split("/")[0]].append(item)
    return files, packages, go_paths, by_file, by_crate, tests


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


def inventory(rust):
    """Build the original JSON document without changing its shape or ordering."""
    crates = tomllib.loads((rust.root / "Cargo.toml").read_text())["workspace"]["members"]
    files, packages, go_paths, by_file, by_crate, tests = extract_items(crates, rust.root)
    output = {}
    for crate in crates:
        output[crate] = inventory_crate(
            crate, files[crate], packages[crate], by_crate[crate], by_file, tests, rust.root
        )
    markers, platform_stubs = census(go_paths)
    return dict(rust_commit=rust.commit, crates=output, markers=markers, platform_stubs=platform_stubs)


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


def check_verdicts(result, rust_root, output_dir=None):
    """Report review leads with no corresponding recorded verdict."""
    data = json.loads((SCRIPT_DIR / "verdicts.json").read_text())
    verdicts = {}
    for verdict in data["verdicts"]:
        key = json.dumps(verdict["key"], separators=(",", ":"))
        if key in verdicts:
            raise ValueError(f"duplicate verdict key: {key}")
        if not verdict.get("verdict") or not verdict.get("go_location"):
            raise ValueError(f"verdict lacks classification or Go location: {key}")
        verdicts[key] = verdict
    leads = review_leads(result, rust_root)
    missing = [lead for lead in leads if json.dumps(lead["key"], separators=(",", ":")) not in verdicts]
    if output_dir:
        (output_dir / "unreviewed.json").write_text(json.dumps(missing, indent=2) + "\n")
    for lead in missing:
        print("unreviewed: " + json.dumps(lead["key"], separators=(",", ":")), file=sys.stderr)
    print(f"checked {len(leads)} leads; {len(missing)} unreviewed", file=sys.stderr)
    return 2 if missing else 0


def main():
    """Emit the inventory and, when requested, check reviewed lead coverage."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=pathlib.Path, help="write symbols.json under this directory")
    parser.add_argument("--check", action="store_true", help="exit 2 for leads without a verdict")
    args = parser.parse_args()
    if args.out:
        args.out = args.out.resolve()
    os.chdir(ROOT)
    with rust_source(ROOT) as rust:
        result = inventory(rust)
        rendered = json.dumps(result, indent=2) + "\n"
        if args.out:
            args.out.mkdir(parents=True, exist_ok=True)
            (args.out / "symbols.json").write_text(rendered)
        else:
            sys.stdout.write(rendered)
        if args.check:
            return check_verdicts(result, rust.root, args.out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
