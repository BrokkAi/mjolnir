# Rust/Go parity checks

These scripts check the claim in `go/RUST_TARGET` that the Go port matches the
Rust workspace at the recorded commit. They read source only and never build
the main Rust workspace or the main Go module. They always read Rust at that
commit: in place when the checkout outside `go/` and `.agents/` matches it,
otherwise from an export (`rust_source.py`), so Rust master moving ahead of
the last sync never changes a result. Run each one from the repository root
after every Rust sync. Each `--check` exits 2 when it finds
something nobody has judged yet, or a recorded verdict the code no longer
matches.

| check | command | catches |
|---|---|---|
| tests | `python3 -I go/scripts/parity/tests/run.py --check` | Rust tests with no Go test of the same or a recorded name |
| strings | `python3 -I go/scripts/parity/strings/run.py --out DIR --check` | error, refusal and log text, SQL, file and variable names with no Go counterpart (a forgotten branch or reworded output) |
| symbols | `python3 -I go/scripts/parity/symbols/run.py --out DIR --check` | Rust modules, functions, types and variants with no Go counterpart, and Go functions far smaller than their Rust original |
| serde | `python3 -I go/scripts/parity/serde/run.py --out DIR --check` | JSON keys, emit policy, enum tags and variant names that differ between a Rust serde type and its Go type |
| artifacts | `python3 -I go/scripts/parity/artifacts/run.py --check` | goldens, fixtures and embedded files that are not byte-identical, and shared version, protocol and pin constants that differ |

Each directory has a README covering its method, its limits, and how to record
a verdict after reading both sides. Verdicts live in data files next to each
script, so a rerun reports only new or changed leads.

None of the checks proves behaviour is the same. A name, a string or a field
that matches only shows that the Go counterpart exists. Behaviour is covered
by the black-box comparison in `go/scripts/blackbox/` (see its README), which
runs the Rust and Go binaries built at the same commit on the same input (CLI
help and usage errors, commands that need no model, HTTP API responses, mixed
CLI/daemon pairs), and by the live scenario suite
(`tests/e2e/go_port_scenarios.py`). The first audit and its findings are in
issue #1885.

The Rust-to-Go switch is a flag day for the SQLite store. Migration SQL and
store-row compatibility between the two builds are therefore out of scope:
the artifacts check lists migration SQL without judging it, and the serde
check reports types stored only in SQLite only when Go fails to save or read a
field.

## Limits

These are one-off audit aids, expected to run at most once more, so their
gates were left simple rather than complete. `--check` surfaces new leads after
a sync; passing it does not prove nothing was missed. Known gaps:

- tests: an exact test name found in a different Go package counts as ported.
- serde: for a type with hand-written JSON methods, a Go struct field of the
  same name counts as the wire key, and the type of such a key is not
  compared. A Go file that fails to parse is skipped with a warning.
- strings: migration SQL literals still take part in the gate; under the
  flag-day decision a failure on a migration row can be ignored.
