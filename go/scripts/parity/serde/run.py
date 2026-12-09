#!/usr/bin/env python3
"""Run the serde wire-shape parity check: extract Rust shapes, extract Go
shapes, compare.

Usage: python3 -I go/scripts/parity/serde/run.py [--out DIR] [--check] [--selftest]

Needs python3 (stdlib only) and a Go toolchain (the extractor is a separate
module, go/scripts/parity/serde/gotypes, that only parses files; it never builds the
main module or Rust). Output goes to DIR (default: a new directory under the
system temp directory, printed at the end): rust_shapes.json, go_types.json,
results.json, summary.md. --check exits 2 when a finding has no verdict in
verdicts.json. --selftest also runs the mutation self-test.
"""
import os
import subprocess
import sys
import tempfile
import pathlib

here = os.path.dirname(os.path.abspath(__file__))
repo = os.path.abspath(os.path.join(here, "..", "..", "..", ".."))
sys.path.insert(0, os.path.join(here, ".."))  # scripts run with -I, which drops the script directory
from rust_source import rust_source  # noqa: E402
args = sys.argv[1:]
out = None
if "--out" in args:
    out = args[args.index("--out") + 1]
if out is None:
    out = tempfile.mkdtemp(prefix="serde-parity-")
os.makedirs(out, exist_ok=True)

rust_json = os.path.join(out, "rust_shapes.json")
go_json = os.path.join(out, "go_types.json")
rc = 0
# Rust is read from the commit go/RUST_TARGET names (in place when the
# checkout matches it, from an export otherwise); Go stays in the checkout.
with rust_source(pathlib.Path(repo)) as rust:
    with open(rust_json, "w") as f:
        subprocess.run([sys.executable, "-I", os.path.join(here, "rust_serde.py"), str(rust.root), rust.commit],
                       check=True, stdout=f)
    with open(go_json, "w") as f:
        subprocess.run(["go", "run", ".", os.path.join(repo, "go")], cwd=os.path.join(here, "gotypes"), check=True, stdout=f)
    cmd = [sys.executable, "-I", os.path.join(here, "compare.py"), rust_json, go_json, out]
    if "--check" in args:
        cmd.append("--check")
    rc = subprocess.run(cmd).returncode
    if "--selftest" in args:
        subprocess.run([sys.executable, "-I", os.path.join(here, "selftest.py"), rust_json, go_json, os.path.join(out, "selftest")], check=True)
print("output:", out)
sys.exit(rc)
