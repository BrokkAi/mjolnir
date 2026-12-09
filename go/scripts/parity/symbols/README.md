# Rust/Go symbol inventory

From the repository root, run:

```sh
python3 -I go/scripts/parity/symbols/run.py --out /path/to/output --check
```

The script reads Rust at the commit in `go/RUST_TARGET`, exporting that tree
when the checkout differs. Set `MJ_PARITY_EXPORT_RUST=1` to force an export.
The inventory records the commit as `rust_commit`; Rust paths stay relative to
that source tree. Go files and the helpers come from the checkout.

It builds its standalone `rustitems` Cargo workspace using the normal Cargo/mbx
configuration, and runs the `goitems` Go module using only the Go standard
library. It does not build the main Rust or Go workspace. Without
`--out`, it writes the inventory JSON to stdout. With `--out DIR`, it writes
`DIR/symbols.json`; `--check` also writes `DIR/unreviewed.json` and
`DIR/stale.json`. It exits 2 when a large unmatched function, tiny-body pair,
unmapped module, or module below the Rust/Go size threshold lacks a verdict,
or when any recorded evidence has changed. Extractor failures exit nonzero.

`verdicts.json` records the audit's classifications and Go locations. To review
a new lead, compare the Rust and Go implementations, then add an entry with
the exact `key` from `unreviewed.json`, a `verdict`, a `go_location`, and a
short `reason` when useful. For an unmatched function, `go_location` must
identify the relevant Go function's file and line.
Then record its evidence with:

```sh
python3 -I go/scripts/parity/symbols/run.py --out /path/to/output \
  --record '["unmatched_fn", ...]'
```

Use the complete JSON key from `unreviewed.json` or `stale.json`. For a stale
verdict, re-read both sides and update the classification or location as needed
before recording. If an unmatched function's old Go function disappeared,
pass `--go-location go/path/file.go:LINE` to identify its reviewed replacement.
The command only refreshes one existing verdict; it does not review the code.
Keep the array in deterministic review order.
Keys identify the crate, Rust file, item name, owner, trait and cfg; repeated
identities include a Rust body fingerprint and zero-based occurrence; tiny-body
leads also identify the Go function and an occurrence. Module keys identify their lead class and file. Line numbers are
not keys, so unrelated line shifts do not invalidate verdicts. A Rust body is
hashed as parsed tokens, and a Go body as formatted syntax without comments;
tiny-body evidence also records the Go body line count. For unmatched
functions the Go evidence identifies the enclosing function at the reviewed
location. Module evidence records both nonblank line counts. The check retains
these constraints even if a lead no longer meets the original size threshold.
Repeated Rust identities can require review again when their bodies change.

This is a review queue, not a proof of parity. Name matches can refer to the
wrong item; hashes detect edits but do not compare behavior. The check does not cover shorter unmatched
functions, unmatched types/constants/variants, or matched functions beyond the
tiny-body heuristic. Rust macros and conditional compilation are not expanded,
only recognized test blocks are excluded, and serde wire names and Go constant
expressions are handled incompletely. Module line ratios depend on filename
mapping and include comments. The script emits platform error and port-marker
censuses, but they do not independently establish platform parity.
