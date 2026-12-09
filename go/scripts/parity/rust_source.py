"""The Rust source the parity checks compare the Go build against.

go/RUST_TARGET names the Rust commit the Go build claims to match. When the
checkout outside go/ and .agents/ (agent notes no check reads) is that
commit's tree, the checks read it in place.
Otherwise Rust master has moved on since the last sync, and the checks read
the target's tree, exported with `git archive` into a temporary directory, so
a report never labels newer Rust with the old target. An untracked file
outside go/ and .agents/ (a scratch .rs file, say) also takes the export, so
both paths read exactly the commit's tree. Setting MJ_PARITY_EXPORT_RUST=1 takes
the export path even when the checkout matches, to check that a script reads
every Rust input from `root`.

Use it as a context manager and keep every reported Rust path relative to
`root`, so verdict keys stay the same in both cases:

    with rust_source(repo) as rust:
        scan(rust.root)
"""

from __future__ import annotations

import contextlib
import dataclasses
import os
import pathlib
import subprocess
import sys
import tarfile
import tempfile
from collections.abc import Iterator


@dataclasses.dataclass(frozen=True)
class RustSource:
    root: pathlib.Path
    commit: str
    in_place: bool
    # Every file path in the commit's tree, relative to the repository root.
    # Use it instead of the checkout's index, which may already have moved on.
    tracked: frozenset[str]


def target_commit(repo: pathlib.Path) -> str:
    """The `target` commit recorded in go/RUST_TARGET."""
    for line in (repo / "go" / "RUST_TARGET").read_text().splitlines():
        fields = line.split()
        if len(fields) == 2 and fields[0] == "target":
            return fields[1]
    raise SystemExit("go/RUST_TARGET has no `target <commit>` line")


def _git(repo: pathlib.Path, *args: str) -> subprocess.CompletedProcess[bytes]:
    return subprocess.run(["git", "-C", str(repo), *args], capture_output=True)


def _tracked(repo: pathlib.Path, commit: str) -> frozenset[str]:
    listing = _git(repo, "ls-tree", "-r", "-z", "--name-only", commit)
    if listing.returncode != 0:
        raise SystemExit(f"git ls-tree {commit} failed: {listing.stderr.decode().strip()}")
    return frozenset(os.fsdecode(path) for path in listing.stdout.split(b"\0") if path)


@contextlib.contextmanager
def rust_source(repo: pathlib.Path) -> Iterator[RustSource]:
    commit = target_commit(repo)
    if _git(repo, "cat-file", "-e", f"{commit}^{{commit}}").returncode != 0:
        raise SystemExit(
            f"go/RUST_TARGET names {commit}, which this clone does not have; run `git fetch` first"
        )
    outside = ("--", ".", ":(exclude)go", ":(exclude).agents")
    diff = _git(repo, "diff", "--quiet", commit, *outside)
    if diff.returncode not in (0, 1):
        raise SystemExit(f"git diff against {commit} failed: {diff.stderr.decode().strip()}")
    untracked = _git(repo, "ls-files", "--others", "--exclude-standard", "-z", *outside)
    if untracked.returncode != 0:
        raise SystemExit(f"git ls-files failed: {untracked.stderr.decode().strip()}")
    matches = diff.returncode == 0 and not untracked.stdout
    if matches and os.environ.get("MJ_PARITY_EXPORT_RUST") != "1":
        yield RustSource(root=repo, commit=commit, in_place=True, tracked=_tracked(repo, commit))
        return
    with tempfile.TemporaryDirectory(prefix="parity-rust-") as scratch:
        root = pathlib.Path(scratch) / "rust"
        archive = pathlib.Path(scratch) / "rust.tar"
        export = _git(repo, "archive", "--format=tar", "-o", str(archive), commit)
        if export.returncode != 0:
            raise SystemExit(f"git archive {commit} failed: {export.stderr.decode().strip()}")
        with tarfile.open(archive) as tar:
            tar.extractall(root, filter="data")
        archive.unlink()
        print(
            f"parity: the checkout outside go/ is not exactly go/RUST_TARGET's tree; reading {commit[:12]} from an export",
            file=sys.stderr,
        )
        yield RustSource(root=root, commit=commit, in_place=False, tracked=_tracked(repo, commit))
