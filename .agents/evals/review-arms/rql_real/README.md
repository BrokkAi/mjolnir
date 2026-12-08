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
mounted into writer containers. Enable the serving user's user manager before
starting the dedicated no-PAM SSH daemon:

```sh
loginctl enable-linger "$(id -un)"
```

Before Experiment #1, run this one-time host smoke check as that same user. It
starts with the two variables unset, reconstructs the forced command's default
bus environment, and verifies that the required scoped process can start:

```sh
env -u XDG_RUNTIME_DIR -u DBUS_SESSION_BUS_ADDRESS sh -c '
  XDG_RUNTIME_DIR="/run/user/$(id -u)"
  DBUS_SESSION_BUS_ADDRESS="unix:path=${XDG_RUNTIME_DIR}/bus"
  export XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS
  systemd-run --user --scope -p MemoryMax=48G -p MemorySwapMax=0 true
'
```

Then test the registered session's actual forced command with its key, for
example `ssh -F <ssh_config> -i <session_key> <endpoint> <session_id>`. Send
an MCP `initialize` request, `notifications/initialized`, and `tools/list`
over its stdin and check that the replies arrive. This tests the same
session-bound path used by the writer; close stdin to stop the proxy.

On mj >= 2.83.0, when restarting the isolated pilot daemon inside a Mjolnir
session, pass explicit `MJ_INSTANCE`, `MJ_CONFIG_DIR` and `MJ_DATA_DIR` together
with `CONTAINERS_CONF_OVERRIDE` so `host_daemon_login_environment` preserves
`CONTAINERS_CONF_OVERRIDE`.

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

## Host pack settings and budgets

Set these variables in the host environment that launches `pilot_run.py` if
local packs are available. The pilot records their exact values in the writer's
`inputs.json` and host-owned assignment; the proxy records them in telemetry and
passes the same settings to Bifrost. Paths are host paths, not writer mounts.
Prewarming and the live proxy use the same explicit settings. The assignment
captures every host `BIFROST_*` variable, along with `PATH`, `HOME`, `LANG`,
`LC_*`, `TMPDIR`, `RUSTUP_HOME`, and `CARGO_HOME` when set. Other ambient
variables do not reach Bifrost. Every Bifrost process runs in its own user
systemd scope with `MemoryMax=48G` and `MemorySwapMax=0`.

- `BIFROST_OPEN_SEMANTIC_PACK_BUNDLE` names an extracted native semantic-pack
  release bundle directory. Its root contains `index.json`, `rejects.json`,
  `measurements.json`, `SHA256SUMS`, and the indexed pack assets. It is not a
  path to an individual pack or to an installed catalog. Bifrost verifies and
  installs compatible packs; an empty, malformed, or incompatible bundle fails
  activation. The binary itself embeds no semantic packs.
- `BIFROST_POLICY_PACK_ROOT` names an extracted policy rules tree, or an
  OS-separated list of such trees (`:` on Unix). It replaces the embedded
  policy catalog; invalid roots or duplicate IDs are errors.
- `BIFROST_OPEN_PACKS_DISABLE=1` (or `true`) disables open-pack acquisition;
  explicitly provided bundle and policy roots still apply. Without explicit
  content, no semantic packs activate. The pilot always sets
  `BIFROST_OPEN_PACKS_OFFLINE=1` and `BIFROST_SEMANTIC_PACK_DOWNLOAD=off`.

`BIFROST_MCP_REQUEST_BUDGET_SECS` can override the default per-call budget. The
proxy defaults to 300 seconds; index and semantic prewarming default to 600.
The checked-in Codex overlay allows 960 seconds (600 for readiness, 300 for a
call, and 60 for transport). If the host raises the budget, set the installed
overlay's `tool_timeout_sec` above that budget plus the readiness allowance.
