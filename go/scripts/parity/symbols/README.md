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
`DIR/symbols.json`; `--check` also writes `DIR/unreviewed.json`. The script
exits 2 if any current large unmatched function, tiny-body pair, unmapped
module, or module with a Rust/Go size ratio below the threshold lacks a verdict.
It exits 0 when each such lead has one; extractor failures exit nonzero.

`verdicts.json` records the audit's classifications and Go locations. To review
a new lead, compare the Rust and Go implementations, then add an entry with
the exact `key` from `unreviewed.json`, a `verdict`, a `go_location`, and a
short `reason` when useful. Keep the array in deterministic review order.
Keys identify the crate, Rust file, item name, owner, trait and cfg; repeated
identities include a Rust body fingerprint and zero-based occurrence; tiny-body
leads also identify the Go function and an occurrence. Module keys identify their lead class and file. Line numbers are
not keys, so unrelated line shifts do not invalidate verdicts. If repeated
identities change, the check can require review again.

This is a review queue, not a proof of parity. Name matches can refer to the
wrong item; Go bodies and behavior are not compared. Existing verdicts do not
revalidate changed bodies, and the check does not cover shorter unmatched
functions, unmatched types/constants/variants, or matched functions beyond the
tiny-body heuristic. Rust macros and conditional compilation are not expanded,
only recognized test blocks are excluded, and serde wire names and Go constant
expressions are handled incompletely. Module line ratios depend on filename
mapping and include comments. The script emits platform error and port-marker
censuses, but they do not independently establish platform parity.
