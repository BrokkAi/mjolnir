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

## Verdicts are bound to the literals they were reviewed for

A `triage.tsv` row matches by regex, so a row written for one literal could
silently cover a new one. `triage.recorded.tsv` therefore lists, for every row
(keyed by a hash of its verdict, crate, context and text patterns, not its
note), the exact literals it covered when it was last read:
(crate, file relative to the Rust root, enclosing function, text).
`--check` exits 2 when a row matches a literal that is not recorded for it
(new, unreviewed text) or no longer matches a recorded one (changed or gone),
and when a recorded row key has no row any more. Line numbers are not part of
the key, so code motion does not trigger it.

After reading both sides for the literals a row names, run
`python3 -I go/scripts/parity/strings/run.py --out DIR --record N` (N is the
row's 1-based number among the non-comment rows, repeatable; `all` re-records
every row and should be used only on a tree you have just reviewed in full).
`--triage-dir DIR` points at another copy of both files, for experiments.
