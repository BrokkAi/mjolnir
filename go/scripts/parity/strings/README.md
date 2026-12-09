# String-literal parity inventory

`python3 -I go/scripts/parity/strings/run.py --out DIR` compares every
production string literal in the Rust workspace with the Go port. Stdlib only,
no builds, deterministic (same tree gives byte-identical output).

| file | role |
|---|---|
| `run.py` | driver: collects, normalises, matches, triages, writes `DIR/*` |
| `rustlex.py` | Rust lexer: strings (raw, byte, concat!), cfg(test) removal, macro/fn context |
| `golex.py` | Go lexer: strings, raw strings, `+` chains, rune-list byte strings, enclosing func |
| `extras.py` | migration-revision and include_str!/include_bytes! byte-identity checks |
| `triage.tsv` | hand-checked verdicts for literals the matcher cannot place (first match wins) |

Run it after each Rust sync. Read `DIR/summary.md` first; `unmatched.tsv` is the
work list (anything with verdict `unverified` or no verdict). Add a row to
`triage.tsv` once a literal has been checked by reading both sides.
`--check` exits 2 (reasons on stderr) when a literal is unmatched and has no verdict in `triage.tsv` (or has verdict `unverified`), or when a `triage.tsv` row matches no current literal (stale, or shadowed by an earlier row); use it as the sync gate. `--no-fuzzy` skips the nearest-Go-literal column (about 5 s faster).
