# Serde wire-shape parity check

Compares the serde shape of every production Rust type that derives or
implements `Serialize`/`Deserialize` with its Go counterpart, so a field, variant,
tag or emit policy the Go port forgot shows up after each Rust sync.

    python3 -I go/scripts/parity/serde/run.py --out /tmp/serde-parity --check [--selftest]

Rust is read from the commit `go/RUST_TARGET` names, through `../rust_source.py` (in place when the checkout matches it, from a `git archive` export otherwise; `MJ_PARITY_EXPORT_RUST=1` forces the export). Go is read from the checkout. The commit is in `summary.md` and `results.json` (`rust_commit`; `types` holds the records).

Needs Python 3 (stdlib only) and a Go toolchain. It never builds the main Go
module or Rust. `--check` exits 2 when a finding has no verdict in
`verdicts.json` or a verdict matches no finding. Output: `summary.md` (per-crate table, findings, verdicts),
`results.json` (one record per Rust type), plus the two intermediate extracts.

## Parts

- `rust_serde.py` scans `*/src/**/*.rs` of every `mj-*` crate and `voice-worker`
  (skips `#[cfg(test)]` modules and files, reads fn/impl bodies for local types,
  rebuilds the macro-generated `KeysConfig`). It records container, field and
  variant attributes (`rename`, `rename_all`, `alias`, `skip*`, `default`,
  `flatten`, `with`, `tag`, `content`, `untagged`, `from`/`into`/`try_from`,
  `deny_unknown_fields`) and lists hand-written `impl Serialize/Deserialize`.
- `gotypes/` is a separate Go module (own `go.mod`, stdlib only) that parses
  `go/**/*.go` with `go/parser` and lists types, struct tags, methods, constants,
  string literals in marshalling code, members a hand-written `MarshalJSON`
  writes (serdeObject, `jsonvalue.Member`, `transcriptMember`, conditional or not),
  mirror structs it builds, and struct types anywhere (for function-local Rust types).
- `compare.py` pairs types (same name in the crate's package, module-prefixed name,
  case-insensitive, other package with similar keys, renamed by key coverage,
  function-local by key set), then compares keys, emit policy, optionality, coarse
  type class, flatten, enum representation, variant names, aliases and variant fields.
- `verdicts.json` holds a verdict (`false-positive`, `intentional`, `confirmed`) and
  a reason for each finding someone verified by reading both sides. A verdict is keyed
  by `file::Type::class::discriminator`, where the discriminator names the field, variant
  or key and the observed Rust and Go values, so it covers exactly that discrepancy.
  `--check` also exits 2 on a stale verdict (its discrepancy is gone). Add an entry only
  after reading both sides. `hand_read` lists custom (de)serializers read by hand.
- `selftest.py` deletes one tagged field from a sample of Go structs and checks that
  `compare.py` notices; it prints the detection rate.

## Rules the comparison applies

- Wire name = field `rename`, else the container `rename_all`, else the Rust name.
  Go key = `json` tag, else `toml` tag, else the field name. Go `omitempty`/`omitzero`
  counts as "skipped when empty"; a Rust `skip_serializing_if` is the same.
- A hand-written `MarshalJSON` is read through its members and mirror structs, not
  the struct tags: members under `if`, `switch` or a loop count as conditional.
- `Option<T>` vs a non-pointer Go field, integer width and sign, and list/map/string
  class are compared; `usize`/`isize`/`u128` to Go `int`/`int64` are the port's convention.
- Rust `into = X` proxies are skipped (X is compared); `from`/`try_from` only
  concern the decode side.
- Types only the SQLite store persists (group store/state, not reachable from relay,
  checkpoint, HTTP or config types) keep only "Go does not persist this" findings:
  missing key, variant, variant type. The store starts empty in Go (flag day).
- Decode strictness (required/null/duplicate fields, `deny_unknown_fields`) is a known
  deferred category. The table counts `deny_unknown_fields` types with no sign of a
  strict decoder in Go, but does not report them as gaps.

## Blind spots

- Key presence in a custom marshaller is by literal, not by data flow.
- A custom decoder can accept or refuse input the tags do not describe.
- Types are paired by name and keys; a wrong pairing with matching keys is not seen.
- Wire values, for example the strings inside an enum, are compared by presence in
  the Go type's code or file, not by which variant uses which string.
