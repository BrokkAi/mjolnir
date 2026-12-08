#!/usr/bin/env python3
"""List the Rust commits still to replay into the Go build.

The replay walks a chain of Rust commits from go/RUST_TARGET's
`replayed-through` to its `target`, each one an ancestor of the next. Each
commit on the chain is a step. The Rust tree at a step's commit is a real
tree, so after the step the Go build can be checked against that one Rust
revision, and `replayed-through` (the step's commit) names exactly what is in
go/. At a merge the chain follows the parent that already holds the most
history, so each step adds as little as it can; what the merge brings in from
its other parents is replayed one Go commit per Rust commit, oldest first.

A commit is listed only when it touches something the Go build has: a Rust
file a Go file names in its `// Port of` header, any other file of a crate
that is ported as a whole, a fixture or asset the Go tree holds a copy of, or
the workspace version. Commits that touch only unported code are skipped.

    go/scripts/rust-replay.py                 one line per step and commit
    go/scripts/rust-replay.py --count         steps and commits that remain
    go/scripts/rust-replay.py --steps 3       the next three steps, with each
                                              commit's files and their Go files
    go/scripts/rust-replay.py --steps 2:5     steps 2 to 5 of those remaining
    go/scripts/rust-replay.py --json ...      the same, as JSON
"""

import argparse
import collections
import json
import os
import re
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
RUST_PATH = re.compile(r"((?:mj-[a-z-]+|voice-worker)/[A-Za-z0-9_/.\-]+\.rs)")
COPY_ROOTS = ("assets", "data", "testdata")
# Files outside the crates that Go tests read from the repository itself.
READ_IN_PLACE = {
    "scripts/jev-scenarios-extract.py",
    "licenses/native/OPENAI_CODEX_GUARDIAN_NOTICE.txt",
    "tests/e2e/muse_host.py",
}
# A crate counts as ported as a whole when Go files name at least this share
# of its Rust files. Below it (mj-daemon, mj-server, ...) only the named files
# count, because the Go package holds a few types the ported code needs.
WHOLE_CRATE_SHARE = 0.5


def git(*args):
    return subprocess.run(
        ["git", "-C", ROOT, *args], check=True, capture_output=True, text=True
    ).stdout


def read_target():
    fields = {}
    with open(os.path.join(ROOT, "go", "RUST_TARGET")) as handle:
        for line in handle:
            if line.startswith("#") or not line.strip():
                continue
            key, *values = line.split()
            fields[key] = values
    return (
        fields["target"][0],
        fields["replayed-through"][0],
        set(fields.get("already-applied", [])),
    )


def go_tree():
    """The Rust files Go files name, and the copies the Go tree holds."""
    ported = collections.defaultdict(list)
    copies = collections.defaultdict(list)
    for directory, _, names in os.walk(os.path.join(ROOT, "go")):
        relative = os.path.relpath(directory, ROOT)
        parts = relative.split(os.sep)
        copied = next((i for i, part in enumerate(parts) if part in COPY_ROOTS), None)
        for name in names:
            path = os.path.join(relative, name)
            if copied is not None:
                copies[name].append(path)
                continue
            if not name.endswith(".go"):
                continue
            header = []  # everything above the package clause
            with open(os.path.join(ROOT, path), errors="replace") as handle:
                for line in handle:
                    if line.startswith("package "):
                        break
                    header.append(line)
            for rust in set(RUST_PATH.findall("".join(header))):
                ported[rust].append(path)
    for paths in ported.values():
        paths.sort()
    return ported, copies


def whole_crates(ported, target):
    named = collections.Counter(path.split("/")[0] for path in ported)
    total = collections.Counter(
        path.split("/")[0]
        for path in git("ls-tree", "-r", "--name-only", target).splitlines()
        if RUST_PATH.fullmatch(path)
    )
    return {
        crate
        for crate, count in total.items()
        if named[crate] / count >= WHOLE_CRATE_SHARE
    }


def is_crate_path(path):
    return path.startswith("mj-") or path.startswith("voice-worker/")


def go_homes(crate):
    """The Go directories that hold a crate's port: its package under
    go/internal, its binary under go/cmd, or a standalone module under go/."""
    package = crate[3:] if crate.startswith("mj-") else crate
    package = {"import": "mjimport", "worker-bin": "workerbin"}.get(package, package)
    package = package.replace("-", "")
    return (f"go/internal/{package}/", f"go/cmd/{crate}/", f"go/{crate}/")


def copies_of(path, copies, added=False):
    """Go copies of a fixture or asset: same name, kept in the Go package of
    the crate the file belongs to, and in the same parent directory when one
    of the copies is. A crate whose package holds no copy of the file has
    none, however many other crates have a file of that name. A file the
    commit adds has a copy only in its own parent directory: a same-named
    file elsewhere (harnesses/claude/package.json for a new
    harnesses/dsh/package.json) is another file's copy."""
    found = copies.get(os.path.basename(path), [])
    if is_crate_path(path):
        homes = go_homes(path.split("/")[0])
        found = [copy for copy in found if copy.startswith(homes)]
    parent = os.path.basename(os.path.dirname(path))
    close = [copy for copy in found if os.path.basename(os.path.dirname(copy)) == parent]
    return sorted(close if added else close or found)


def classify(commit, status, path, ported, copies, whole):
    """Why a touched path matters to the Go build, with its Go files; or None."""
    if path in ported:
        return "ported", ported[path]
    if path == "Cargo.toml":
        diff = git("show", "--format=", commit, "--", "Cargo.toml")
        if re.search(r"^[+-]version = ", diff, re.M):
            return "version", ["go/internal/core/worker_build.go"]
        return None
    if path in READ_IN_PLACE:
        return "read-in-place", []
    crate = path.split("/")[0]
    if is_crate_path(path):
        name = os.path.basename(path)
        if name in ("Cargo.toml", "README.md", "CHANGELOG.md"):
            return None
        if path.endswith(".rs"):
            return ("unnamed", []) if crate in whole else None
        found = copies_of(path, copies, added=status.startswith("A"))
        if found:
            return "copy", found
        return ("new-file", []) if crate in whole and status.startswith("A") else None
    # A file outside the crates is copied whole under a copy root
    # (go/internal/targets/data/docs/PODMAN.md for docs/PODMAN.md); a fixture
    # that merely shares the name (testdata/.../README.md) is not its copy.
    found = [
        copy
        for copy in copies.get(os.path.basename(path), [])
        if copy.endswith("/" + path)
        and os.path.basename(copy[: -len(path) - 1]) in COPY_ROOTS
    ]
    return ("copy", sorted(found)) if found else None


def touched(commit):
    """(status, path) for each path a commit changes; a rename is a delete and an add."""
    out = git("diff-tree", "--no-commit-id", "-r", "--name-status", "-M", commit)
    rows = []
    for line in out.splitlines():
        fields = line.split("\t")
        if fields[0].startswith("R"):
            rows.append(("D", fields[1]))
            rows.append(("A", fields[2]))
        else:
            rows.append((fields[0], fields[1]))
    return rows


def chain(start, target):
    """Commits from just after start to target, each an ancestor of the next.

    Walking back from target, a merge is left through the parent that holds
    the most commits of the range, among the parents that descend from start.
    """
    parents = {}
    for line in git("rev-list", "--parents", f"{start}..{target}").splitlines():
        commit, *rest = line.split()
        parents[commit] = rest
    descends = set(git("rev-list", "--ancestry-path", f"{start}..{target}").split())
    descends.add(start)
    held = {}

    def holds(commit):  # the commits of the range that commit holds, as a bit set
        todo = [commit]
        while todo:
            at = todo[-1]
            if at in held or at not in parents:
                held.setdefault(at, 0)
                todo.pop()
                continue
            missing = [p for p in parents[at] if p not in held and p in parents]
            if missing:
                todo.extend(missing)
                continue
            bits = 1 << index[at]
            for p in parents[at]:
                bits |= held.get(p, 0)
            held[at] = bits
            todo.pop()
        return held[commit]

    index = {commit: i for i, commit in enumerate(parents)}
    path = []
    at = target
    while at != start:
        path.append(at)
        candidates = [p for p in parents[at] if p in descends]
        at = max(candidates, key=lambda p: bin(holds(p)).count("1"))
    path.reverse()
    return path


def steps(target, start, applied, ported, copies, whole):
    previous = start
    for number, tip in enumerate(chain(start, target), 1):
        commits = []
        listing = git(
            "log", "--reverse", "--topo-order", "--no-merges", "--format=%H%x09%s",
            f"{previous}..{tip}",
        )
        for line in listing.splitlines():
            sha, subject = line.split("\t", 1)
            if sha[:9] in applied or sha in applied:
                continue
            files = []
            for status, path in touched(sha):
                kind = classify(sha, status, path, ported, copies, whole)
                if kind:
                    files.append({"status": status, "path": path, "why": kind[0], "go": kind[1]})
            if files:
                commits.append({"sha": sha, "subject": subject, "files": files})
        parents = git("rev-list", "--parents", "-n", "1", tip).split()[1:]
        yield {
            "step": number,
            "tip": tip,
            "previous": previous,
            "merge": len(parents) > 1,
            "subject": git("log", "-1", "--format=%s", tip).strip(),
            "commits": commits,
        }
        previous = tip


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--count", action="store_true")
    parser.add_argument("--steps", metavar="N or A:B")
    parser.add_argument("--json", action="store_true")
    options = parser.parse_args()

    target, start, applied = read_target()
    ported, copies = go_tree()
    remaining = list(steps(target, start, applied, ported, copies, whole_crates(ported, target)))
    if options.count:
        commits = sum(len(step["commits"]) for step in remaining)
        print(f"{len(remaining)} steps, {commits} commits")
        return
    detail = options.steps is not None
    if detail:
        first, _, last = options.steps.partition(":")
        low, high = (int(first), int(last)) if last else (1, int(first))
        remaining = remaining[low - 1 : high]
    if options.json:
        json.dump(remaining, sys.stdout, indent=1)
        print()
        return
    for step in remaining:
        kind = "merge" if step["merge"] else "commit"
        print(
            f"step {step['step']}: {step['previous'][:9]}..{step['tip'][:9]} "
            f"({kind}, {len(step['commits'])} to replay) {step['subject']}"
        )
        for commit in step["commits"]:
            print(f"  {commit['sha'][:9]} {commit['subject']}")
            if not detail:
                continue
            for entry in commit["files"]:
                where = ", ".join(entry["go"]) if entry["go"] else "(no Go file yet)"
                print(f"      {entry['status']} {entry['path']} [{entry['why']}] -> {where}")


if __name__ == "__main__":
    main()
