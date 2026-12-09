# Test-inventory parity check

`run.py` enumerates every Rust test (`#[test]`, `#[tokio::test]`,
macro_rules-generated) across all Cargo workspace members and every Go
`Test*` under `go/`, then matches Rust → Go by normalized name
(exact in mapped package, exact anywhere, `t.Run` subtest, fuzzy rename).
Rust is read from the tree `go/RUST_TARGET` names, via the shared
`../rust_source.py` helper (in place when the checkout matches, else a
`git archive` export; `MJ_PARITY_EXPORT_RUST=1` forces the export path —
output is byte-identical either way). The output records it as
`rust.commit`; Rust paths in output and verdict keys are relative to
that root, and only files in that commit's tree (`rust.tracked`) are
read. Subtest names come from a Go lexer (comments/strings/runes
tracked), so a commented-out or in-string `t.Run(...)` never counts.

## What it proves

Name-level presence only: a Rust test has a Go test with the expected
name (modulo the documented renames in `verdicts.json`). It does **not**
prove the Go test asserts the same things — body fidelity is a separate
review. Table-driven Go tests whose cases live in struct fields are
invisible to name matching (only literal `t.Run("…")` names count).

## Rerun

```
python3 -I go/scripts/parity/tests/run.py -o out.json   # full inventory JSON
python3 -I go/scripts/parity/tests/run.py --check       # verdict drift check
```

Deterministic (sorted JSON, no builds, stdlib only). `--check` exits 2
when an unmatched Rust test has no verdict in `verdicts.json`, or a
verdict is stale: a `missing` test that now has a Go port, a `rename`
whose Go name changed/disappeared, an `intentional` test now ported, or
a verdict for a Rust test that no longer exists. Only exact and
mechanically normalized matches count as ported without a verdict —
every fuzzy (rename-tier) match needs a `rename` verdict naming that
exact Go test, recorded only after reading both bodies. As tests get
ported, delete their `missing` verdicts (the list shrinks).

## Recording a verdict

Append one object to `verdicts.json` (`verdicts` list), keyed by
`crate` + `file` + `name` (the Rust test's):

- `"verdict": "missing"` — confirmed: no Go test covers it. Add
  `"reason"` with file:line evidence where read.
- `"verdict": "missing, #1852"` — known gap tracked by issue #1852.
- `"verdict": "rename", "go_name": "TestX"` — ported under a different
  name; verified by reading both bodies.
- `"verdict": "intentional", "reason": "…"` — deliberately unported
  (e.g. Rust `#[ignore]` timing measurement), citing the plan/code.

Then run `--check`; it must exit 0. Keep entries sorted by
(crate, file, name).
