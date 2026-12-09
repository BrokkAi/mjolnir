# Rust/Go parity audit

`run.py` scans Rust test artifacts, production compile-time embeds, cross-language constant declarations, harness pins, copied asset roots, and runtime checksum manifests. It writes a deterministic `findings.md` to stdout by default, or to `--out DIR`. Store migration SQL is listed for reference but excluded from parity decisions because the owner chose a flag-day store switch.

Run the report and gate with:

```sh
python3 -I go/scripts/parity/artifacts/run.py --out /tmp/artifact-parity
python3 -I go/scripts/parity/artifacts/run.py --check
```

`verdicts.json` stores the reviewed verdict and evidence for each measured item. A new scan item without a record is reported as `UNVERIFIED`; a recorded item whose measured snapshot or watched evidence has changed is `STALE`. Either makes `--check` exit 2. Removed items with old verdict records are also stale.

To record a new or re-reviewed verdict, add or edit its item in `verdicts.json` with `kind`, `verdict`, `evidence`, and `consequence`. Fixture verdicts use `@fixture_readers:<Rust path>` to snapshot only tracked Rust and Go source files that mention the fixture filename or its full Rust repository-relative directory. Go parity tooling is excluded from that scan. Fixture bytes are already part of the measured snapshot, so unrelated source edits do not stale a fixture verdict. For other manual conclusions, watch the specific supporting source paths. Then refresh that item's snapshot after checking the evidence:

```sh
python3 -I go/scripts/parity/artifacts/run.py --record 'fixture:path/from/repo/root'
```

The key must match the scanner's item key. `--record` only updates the snapshot; it does not create a verdict or evidence. Review the diff in `verdicts.json` and rerun `--check` after recording. Do not refresh a snapshot merely to clear `STALE`: first revisit the claim against both current sides and update its evidence and consequence as needed.

Embed discovery recognizes literal `include_str!`, `include_bytes!`, and `include_dir!` paths. It does not resolve assets loaded dynamically by build scripts or macros such as `rust-embed`; audit those mechanisms separately. Fixture discovery follows conventional fixture, testdata, and golden paths plus expected-output, transcript, and recorded-frame names, so unusual data-file layouts may be omitted.

Rust inputs are selected by `go/scripts/parity/rust_source.py` at the commit named by `go/RUST_TARGET`. The report prints that commit. Set `MJ_PARITY_EXPORT_RUST=1` to force a temporary `git archive` export; the report should match the in-place run byte for byte. Store migration SQL include files are listed in the informational migration section and are excluded from gated embed verdicts.
