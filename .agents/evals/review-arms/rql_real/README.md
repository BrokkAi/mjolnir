# Real Bifrost pilot

The writer reaches a host-owned Bifrost process through the session-bound SSH
transport described in `../rql_mock/README.md`. Install this directory's
`client.py` and `protocol.py` beside the container's `ssh_config`, and install
`review_arms_bifrost.config.toml` as the private Codex profile overlay. Select
`review_arms_bifrost` in the instance profile. Use dedicated host transport
and authorized-keys files, and set `RQL_PILOT_CONFIG`,
`RQL_TRANSPORT_CONFIG`, `RQL_AUTHORIZED_KEYS` and `RQL_SSH_HOST_PUBLIC_KEY`
as in the mock transport setup. The host must support user `systemd-run`
scopes with `MemoryMax` and the sealed repositories and cache must not be
mounted into writer containers.

Prepare a template whose rows identify the intended corpus diffs. Supply a
JSON array of selected keys to `make_manifest.py --template TEMPLATE
--diff-list KEYS --binary BIFROST --version SOURCE_REVISION --catalog CATALOG
--output MANIFEST`. The catalog is an MCP `tools/list` JSON response from that
binary. The generator records hashes of its admitted tool schemas, the binary
and the R-real and G-real writer addenda. The manifest pairs R-real with the
G-real grep-and-file-reading control and the N reviewer baseline. It looks up
fix commits in the checked-in corpora if the template does not already contain
them. It does not select diffs itself.

Run `pilot_run.py` with that manifest and `--bifrost-hook` pointing to this
directory's `install-assignment.py`, `--bifrost-binary`, `--bifrost-version`,
and `--bifrost-catalog` matching the frozen inputs. The first writer seals and
prewarms a clone at intro under the run root; each subsequent admission checks
its tree and absence of the fix. Cache data is shared only by repository on
the host. The pilot still requires a named Mjolnir instance and a pinned image.
