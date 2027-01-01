# Upgrade Grok Build to 2.0.31 (unified) and modernize Grok internals

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This document must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Mjolnir currently pins Grok Build `1.0.112` from xAI's legacy `https://x.ai/cli` feed, which is a standalone Rust binary (`grokShell: true`) with several limitations Mjolnir had to work around. xAI has moved Grok Build's official CLI installer (`https://grok.com/product/build/install.sh` and `https://docs.grok.com/build/overview`) and release notes (`https://grok.com/product/build/changelog`) to Grok Build 2.0 (`2.0.31` on `https://x.ai/cli/unified`), an `agent-host` binary that embeds Grok's unified Node/Deno background service (`grokShell: false`).

After this upgrade, Mjolnir installs and bakes Grok Build `2.0.31` with its embedded runtime unpacked inside the managed install directory (and pre-warmed on host installs where UID matches runtime UID) so sessions start quickly from read-only install roots without polluting `$HOME/.grok/runtime`, and removes the obsoleted Unix `bin/agent` symlink. Quota refreshes read Grok 2.0's `_x.ai/account/usage` ACP extension (with typed `-32601` fallback to `_x.ai/billing` for legacy host binaries) alongside `_x.ai/auth/info` in the same session, while scrubbing all nine empirically verified Grok/Cursor login and backend override variables. Per-turn usage observes `turn_completed` on `_x.ai/session_notification` as well as `_x.ai/session/update` and response `_meta.usage`. Plan mode uses Grok 2.0's newly advertised ACP `modes` (`default`, `plan`, `ask`) directly while keeping unadvertised fallback strictly for absent mode lists on legacy 1.0 binaries. Additional directories (`#1433`) flow to new Grok 2.0 sessions whenever directories satisfy Grok 2.0's non-overlap and non-single-parent geometry rules, while resumed sessions omit `additionalDirectories` so Grok 2.0 keeps their recorded folders cleanly (including migrated 1.0 sessions). Mjolnir's `mj-util` MCP server now exposes `web_fetch` for Grok (`GROK_WEB_FETCH` defaults to `0`, and `CallMcpTool` is verified end-to-end). Checkpointing (both suspend snapshots and live SQLite page sync), `mj import grok`, and SessionWiki history indexing support Grok 2.0's per-session `agent-host/sessions/<uuid>/` layout (`meta.json` plus `session.sqlite`) while preserving seamless restore and migration of legacy 1.0 `sessions/<encoded-cwd>/<uuid>/` archives.

A user or contributor can verify the finished change by inspecting `core.GrokVersion` (`2.0.31`), running focused uncached tests and cross-platform `go vet` (`darwin` and `windows`) plus `golangci-lint`, running `TestGrokRealInstallLaunchesFromFinalDirectory` against real `2.0.31`, and exercising a live `grok agent stdio` ACP session covering `initialize`, `session/new` with `additionalDirectories`, advertised `modes`, multi-step turn usage, `CallMcpTool`, checkpoint relocation, legacy `1.0.112` `session/resume` auto-migration, and clean daemon teardown.

## Progress

- [x] (2027-01-01 14:26Z) Mapped every Grok Build integration point, workaround, test fixture, and doc reference across the Go codebase.
- [x] (2027-01-01 14:47Z) Received user decision (`dec_9ce3687d15315e594a12e5d293fc47a1`) selecting `upgrade_2_0_unified` (upgrade to Grok Build `2.0.31` unified rather than legacy `1.0.122`).
- [x] (2027-01-01 14:55Z) Empirically probed real `grok 1.0.112`, `1.0.122`, and `2.0.31` binaries against local stand-in HTTP servers.
- [x] (2027-01-01 15:02Z) Authored ExecPlan and submitted it for oracle audit (`ask_oracle`).
- [x] (2027-01-01 15:18Z) Received Oracle 1 (`gpt-6.3-astra`) review, ran every blocking empirical falsifier against real `1.0.112` and `2.0.31` binaries (`session/resume` migration, unaltered vs rewritten relocation, `additionalDirectories` geometry & resume immutability, `CallMcpTool`, `Bash(...)` permissions, `acceptsUnlistedModelIds`, full 24-var login-env matrix with saved and empty `auth.json`, `unpack` vs `warm` UID cache diff, live process tree), and revised this ExecPlan.
- [x] (2027-01-01 15:35Z) Slice 1A: Implemented ACP protocol, per-turn usage (correlating output at `Collector.Complete` prompt-ID match), quota probe (`_x.ai/account/usage` + `-32601` fallback), 9-var `GrokLoginEnvironment`, `UtilMcpCapabilityWebFetch`, and `grok-5-beta` API list pricing; addressed Round 1 review findings.
- [ ] Slice 1B: Land dual-layout Grok 2.0 + 1.0 checkpointing (`agent-host/sessions/<uuid>/` SQLite snapshot + live page sync, `meta.json` `workspacePaths` preservation on same-workspace restore and destination translation on move, explicit distinction between confirmed unused threads and incomplete used archives, shadow suppression) AND read-only SessionWiki `nativeparser/adapters_grok.go` + `history/poll.go`; review and push.
- [ ] Slice 2: Bump `core.GrokVersion` to `2.0.31` (all 6 platform digests already downloaded & verified against upstream `.sha256`), update managed install (`unpack` + `warm`, remove `bin/agent`), `session_image.go` (`unpack`) + `locateInImage` baked `GROK_AGENT_HOST_RUNTIME_DIR` wiring, ambient version guard, fixtures, real-install smoke test, AND `mj import grok` 2.0 discovery/exact capture/`verifyCapturedTranscript` together; review and push.

## Surprises & Discoveries

- Observation: xAI publishes both `1.0.122` (`https://x.ai/cli/stable`) and `2.0.31` (`https://x.ai/cli/unified/latest`) from the exact same source commit (`6601fc1d2a9d`), where `2.0.31` reports `grok 2.0.31 (6601fc1d2a9d, public 1.0.122) [unified]` and is now the default installed by `https://grok.com/product/build/install.sh` and `https://docs.grok.com/build/overview`.
  Evidence: `web_fetch` of `https://grok.com/product/build/install.sh` returned the unified installer (`agent-host-<version>-<platform>.zst`), and both macOS arm64 binaries printed commit `6601fc1d2a9d`.

- Observation: Mjolnir reopens Grok sessions using `session/resume` (not `session/load`) because Grok advertises `sessionCapabilities.resume` (`worker/acp_session.go:730`). Live testing against a real `1.0.112` fixture proved `2.0.31` `session/resume` migrates non-empty `1.0.112` sessions (including trailing-slash and >255B long-key cwds) with zero duplicate replay notifications, carries prior turns into the next provider request, reloads current `$GROK_HOME/AGENTS.md` (no stale `AGENTS.md`), resolves relative `Write` to the relocated cwd, and connects stdio MCP servers via `CallMcpTool` (even with `x.ai/mcp/sdk: false`).
  Evidence: `probe_falsifiers_part2.py` (`task-386`) and `probe_falsifiers_part3.py` (`task-404`): `session/resume` returned OK with only `[_x.ai/models/update, _x.ai/mcp_initialized]`, `USER_MARKER_112`/`ASSISTANT_MARKER_112` and `AGENTS_B` appeared in the Turn 2 request (and not `AGENTS_A`), `rel_out.txt` landed in `cwdB`, and `CallMcpTool` returned `MCP_ECHO_OK:PING_2031`.

- Observation: Grok `2.0.31` freezes a session's `additionalDirectories` at creation time and rejects any non-matching non-empty `additionalDirectories` on `session/resume` with `-32602` (`this session has no additional directories; start a new session to work in other folders` on 0-extra and migrated 1.0 sessions; `this session's additional directories are ..., in that order; list them all to reopen it` on mismatched lists). Passing `additionalDirectories: []` on `session/resume` succeeds for every session and retains the session's recorded `workspacePaths`.
  Evidence: `probe_falsifiers_resume_and_storage.py` (`task-377`) and `probe_falsifiers_part3.py` (`task-404`) reproduced both `-32602` errors and proved `additionalDirectories: []` succeeds on both 0-extra migrated 1.0 sessions and multi-folder 2.0 sessions.

- Observation: On `session/new`, Grok `2.0.31` canonicalizes symlinks first and enforces TWO geometric rules on `[cwd, ...additionalDirectories]`: (1) no two folders may overlap (equal, parent, or child — rejected with `-32602 overlaps <folder>, already one of the session's folders`), and (2) not every folder may sit directly inside one immediate parent directory (`-32602 every folder of the session sits directly in <parent>`). A mix of siblings plus at least one folder in another parent (`[cwd, sib1, other]`) is accepted.
  Evidence: 8-case geometry matrix in `probe_falsifiers_resume_and_storage.py` (`task-377`): `1_sibling`, `2_siblings`, `child_subdir`, `parent_dir`, and `sym_in_other_parent_pointing_sib` failed with those exact errors; `1_sib_plus_1_other`, `sym_in_same_parent_pointing_other`, and `trailing_slash_cwd_plus_other` succeeded and stored canonicalized `workspacePaths`.

- Observation: Leaving `agent-host/sessions/<uuid>/meta.json` unaltered when relocating a `2.0.31` checkpoint to `cwd2` silently corrupts tool execution: `session/resume` succeeds, leaves `meta.json` `workspacePaths` pointing at `[cwd1, extra1]`, sends stale `cwd1`/`extra1` to the model, and writes relative files into `cwd1` instead of `cwd2`. Rewriting `meta.json` `workspacePaths` to `[cwd2]` makes relative writes land in `cwd2` and eliminates stale host-A paths.
  Evidence: `probe_falsifiers_part3.py` (`task-404`): unaltered resume wrote `where_am_i.txt` into `cwd1` (`in cwd2? False in cwd1? True`); `probe_falsifiers_part2.py` (`task-386`): rewritten `meta.json` wrote `rel_m2.txt` into `cwdM2` (`in cwdM2? True in cwdM1? False`).

- Observation: Both `agent-host/sessions/<uuid>/meta.json` AND `agent-host/sessions/<uuid>/session.sqlite` are required for Grok `2.0.31` to open a session (`only_sqlite` and `only_meta` both fail with `-32603 FS_NOT_FOUND`). When both exist, `session.sqlite` (`agentHost:sessionManifest`) is authoritative over a stale `meta.json` `latestRootBlobIdHex`. Both zero-turn `1.0.112` sessions (which lack `updates.jsonl`) and missing UUIDs return identical generic `-32603 FS_NOT_FOUND`.
  Evidence: `probe_falsifiers_part2.py` (`task-386`) and `probe_falsifiers_part3.py` (`task-404`).

- Observation: Grok `2.0.31` advertises `initialize._meta.modelState._meta.acceptsUnlistedModelIds: true`, yet `session/set_config_option` still rejects unlisted model IDs with `-32602 Cannot use this model: <id>. Available models: ...`.
  Evidence: `probe_falsifiers_resume_and_storage.py` (`task-377`).

- Observation: Grok `2.0.31` removes `_x.ai/billing` (`-32601`), replaces it with `_x.ai/account/usage` (and `1.0.112` returns exact `-32601` for `_x.ai/account/usage`), and keeps `_x.ai/auth/info`. In `xai-grok-agent-host.cjs` and the `2.0.31` binary, `AccountUsage` is internally tagged on `kind` (`planUsage`, `managedByTeam`, `spend`, `apiKey`, `modelEndpoint`, `noBillingData`); `PlanUsage` reports `period` (`weekly`/`monthly`), `usedPercent` (0..100), `resetsAtMs` (positive epoch ms), and `partialFailure`.
  Evidence: Live `1.0.112` + `2.0.31` probes (`task-367`) and direct inspection of `includedUsedPercent`/`includedResetsAtMs` in `xai-grok-agent-host.cjs` and `AccountUsage` strings in `agent-host-2.0.31`.

- Observation: Probing 24 candidate environment variables against `grok-2.0.31 agent stdio` with BOTH a valid `cursor::session` (`auth_mode: "oidc"`, `oidc_issuer: "https://cursor.com"`) saved login AND an empty `auth.json` proved that FIVE new variables affect Grok 2.0 auth/quota in addition to the four existing ones (`GROK_AUTH`, `GROK_AUTH_PATH`, `GROK_LOCAL_AUTH`, `GROK_CLI_CHAT_PROXY_BASE_URL`): `CURSOR_API_KEY` (overrides even a saved login to `{"kind": "apiKey"}`), `CURSOR_AUTH_TOKEN` (replaces empty login with ambient `cached_token`), `GROK_AUTH_PROVIDER_COMMAND` (turns empty login into `{"kind": "modelEndpoint"}`), `CURSOR_BACKEND_URL`, and `CURSOR_API_ENDPOINT` (both cause `grok agent stdio` to exit immediately). `XAI_API_KEY`, `GROK_AGENT_HOST_CREDENTIAL`, `CURSOR_ACCESS_TOKEN`, `CURSOR_*_FILE`, `CURSOR_SERVICE_ACCOUNT_KEY`, and `GROK_BUILD_*` did not affect `_x.ai/auth/info` or `_x.ai/account/usage`.
  Evidence: `probe_falsifiers_auth_and_usage.py` (`task-367`) and `probe_falsifiers_part2.py` (`task-386`).

- Observation: `grok agent-host unpack` alone takes ~2.1 s and produces a completely read-only usable runtime (no `bin/agent` symlink needed). Running `grok agent-host warm` afterward takes ~1.4 s and cuts cold `session/new` latency by a full second (`2.42 s -> 1.42 s`), writing a ~7 MB V8 compile cache under `<runtime>/<hash>/node-compile-cache/v22.24.0-<arch>-<hash>-<uid>/` keyed by the invoking user's UID!
  Evidence: `probe_falsifiers_part2.py` (`task-386`) and `probe_falsifiers_part3.py` (`task-404`).

- Observation: The entire `grok-2.0.31` daemon process tree (`grok` -> `/bin/sh` wrapper -> `node` + `/bin/sh` watchdog -> `cat`) is already alive BEFORE `session/new` returns (pre-readiness), and a `Shell` tool invocation leaves zero new persistent processes behind; immediate `SIGKILL` of the process group across 3 concurrent isolated homes left 0 survivors. Therefore `workFactsHarnessOwned`'s existing pre-readiness rule already owns the whole tree, and declaring `LazyHelper` pairs is unnecessary and would only widen the exemption surface.
  Evidence: `ps` process-tree capture in `probe_falsifiers_resume_and_storage.py` (`task-377`) and concurrent SIGKILL test in `probe_falsifiers_auth_and_usage.py` (`task-367`).

- Observation: Grok `2.0.31` continues to honor `[permission] allow = ["Bash(...)"]` in `config.toml` without prompting (`perm_requests count = 0` for `Bash(echo *)` without `--always-approve`), continues to emit `tool_call` and initial `tool_call_update` without `status`, continues to remove `ask_user_question` when `GROK_ASK_USER_QUESTION=false`, and leaves `web_fetch` off by default (`GROK_WEB_FETCH=0`).
  Evidence: `probe_falsifiers_part2.py` (`task-386`) and earlier tool probes.

- Observation: In `session.sqlite` `cursorDiskKV`, migrated `1.0.112` user messages store `content` as a plain string (`"<user_query>\n...\n</user_query>"`), whereas native `2.0.31` user messages store `content` as an array of parts (`[{"type": "text", "text": "<user_query>\n...\n</user_query>"}]`), and synthetic prelude messages use `<user_info>` and `<system-reminder>` (hyphenated).
  Evidence: Direct SQLite blob dump of a migrated + continued session in `probe_falsifiers_part2.py` (`task-386`).

## Decision Log

- Decision: Target Grok Build `2.0.31` (unified `agent-host` channel) rather than legacy `1.0.122` (`cli/stable`).
  Rationale: Approved by the user via decision card `dec_9ce3687d15315e594a12e5d293fc47a1`.
  Date/Author: 2027-01-01, User + Parent Agent.

- Decision: Sequence into three independently shippable, non-regressing slices on `master`:
  - **Slice 1A**: ACP (`_x.ai/session_notification` with prompt-ID-correlated output counting, advertised `modes` first, `additionalDirectories` negotiation for new/resumed 2.0 sessions), quota (`_x.ai/account/usage` + `-32601` fallback to `_x.ai/billing`), 9-var `GrokLoginEnvironment`, `UtilMcpCapabilityWebFetch`, and `grok-5-beta` standard API list pricing.
  - **Slice 1B**: Dual-layout Grok 2.0 + 1.0 checkpointing (`agent-host/sessions/<uuid>/` SQLite backup + live page sync, `meta.json` `workspacePaths` preservation on same-workspace restore and destination translation on move, explicit distinction between confirmed unused threads and incomplete used archives, shadow suppression) PLUS read-only SessionWiki `nativeparser/adapters_grok.go` + `history/poll.go` (single read-tx `mode=ro`, WAL token tracking, coherent root, legacy deduplication).
  - **Slice 2**: Pin upgrade to `2.0.31` (all 6 platforms verified), managed install (`unpack` + `warm`, remove `bin/agent`), `session_image.go` (`unpack`) + `locateInImage` baked `GROK_AGENT_HOST_RUNTIME_DIR` wiring, ambient Grok compatibility guard, refreshed fixtures, real-install ACP smoke test, AND `mj import grok` 2.0 discovery/exact capture/`verifyCapturedTranscript` landed together.
  Rationale: Per Oracle 1 Blocking #2 AND Slice 1A Round 1 Reviewer 2, enabling 2.0-only import BEFORE the `2.0.31` pin would let users import a 2.0 session that `1.0.112` cannot resume, while shipping the `2.0.31` pin BEFORE SessionWiki and `mj import grok` would hide newly created 2.0 sessions from history and import. Landing read-only SessionWiki parsing alongside checkpointing in Slice 1B and landing `mj import grok` together with the `2.0.31` pin in Slice 2 keeps every single pushed commit 100% safe and complete.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit and Slice 1A Round 1 review).

- Decision: Keep `ErrorReportsMissingNativeSession(HarnessKindGrok, ...)` returning `false`; gate unused vs incomplete archives explicitly across checkpointing and restore (`NativeArtifactsHoldConversation` + `controller` resume check) so a confirmed unused 0-turn session (`CurrentNativeSessionIsUnused`) cleanly starts fresh, whereas a used session whose archive is missing required 2.0 files (`meta.json` or `session.sqlite`) fails restore visibly instead of silently dropping native history via `nativeSessionToLoadOf`.
  Rationale: Per Oracle 1 Blocking #1 and Slice 1A Round 1 Reviewer 1, Grok 2.0 returns identical generic `-32603 FS_NOT_FOUND` for both a 0-turn 1.0 session and a damaged archive, and returning false from `ArchiveHoldsNativeConversation` alone would make `nativeSessionToLoadOf` silently drop the archived session ID even for a used session. Checking `CurrentNativeSessionIsUnused` separates confirmed unused threads from damaged used archives.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit and Slice 1A Round 1 review).

- Decision: On `session/resume` / `session/load` for Grok 2.0 (`grokShell == false` without advertised `sessionCapabilities.additionalDirectories`), pass `additionalDirectories: []` and warn only when `spec.AdditionalDirectories` includes paths not already recorded in the resumed session's `meta.json` `workspacePaths`. On `session/new`, pass only directories satisfying Grok 2.0's canonicalized non-overlap and non-single-parent rules, withholding incompatible ones with a specific notice.
  Rationale: Proved empirically (`task-377`, `task-404`): Grok 2.0 freezes a session's folders at creation time, rejects any mismatched non-empty `additionalDirectories` on resume with `-32602` (which would break EVERY migrated 1.0 session!), and preserves `meta.json` `workspacePaths` when `[]` is sent.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit).

- Decision: On checkpoint restore, preserve `agent-host/sessions/<uuid>/meta.json` `workspacePaths` when reopening the same workspace (`workspacePaths[0]` matches cleaned `targetCwd`), keeping recorded additional directories that remain valid; when relocating to a different workspace or target (`workspacePaths[0] != cleanTargetCwd`), set `workspacePaths[0] = cleanTargetCwd`, translate archived repository roots (`spec.WorkspaceRoot` + `archive.Manifest.Repositories`) and enabled `spec.DestinationMemory` root, drop untranslatable stale host-A paths, and fall back to `[cleanTargetCwd]` if any translated set violates Grok 2.0's non-overlap / non-single-parent geometry rules.
  Rationale: Proved empirically (`task-404`) that leaving `meta.json` unaltered on relocation writes relative files into stale `cwd1`, while Slice 1A Round 1 Reviewers 1 & 2 proved that unconditionally collapsing `workspacePaths` to `[targetCwd]` on same-workspace Suspend/Resume would permanently strip a Grok 2.0 session's additional repositories, project memory, and tool-cache directories because `session/resume` cannot re-add them.
  Date/Author: 2027-01-01, Parent Agent (revised after Slice 1A Round 1 review).

- Decision: Do NOT declare `LazyHelpers` on `core.Pin(HarnessKindGrok)`.
  Rationale: Per Oracle 1 Point #7 and live `ps` tree proof (`task-377`), `grok -> /bin/sh -> (node, /bin/sh -> cat)` is already running before `session/new` completes (covered by `workFactsHarnessOwned`'s existing pre-readiness rule), and shell turns leave zero persistent helpers.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit).

- Decision: Run `agent-host unpack` + `agent-host warm` on host managed installs (Unix and Windows), run `agent-host unpack` ONLY (no `warm`) in `session_image.go`, and remove the obsoleted Unix `bin/agent` symlink creation and validation.
  Rationale: Proved empirically (`task-386`, `task-404`): `warm` saves 1.0 s per cold start on host installs where UID matches, but keys its 7 MB `node-compile-cache` by UID (`...-501`), which is wasted in root-built container layers serving non-root users; standalone `bin/grok` launches cleanly without `bin/agent`.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit).

- Decision: Add `HarnessKindGrok` to `UtilMcpCapabilityWebFetch`; keep `resolveSelectorValue` unchanged for Grok (do NOT enable unlisted-model passthrough); add `grok-5-beta` at standard API list rates (`$2.00`/`$6.00`/`$0.20`/`$2.00`); leave `anvilclient/grok_auth.go` `grokDefaultVersion` unchanged.
  Rationale: Per Oracle 1 Points #5–6 and empirical probes: `GROK_WEB_FETCH` defaults to `0` and `CallMcpTool` works; `2.0.31` rejects unlisted models on `session/set_config_option`; `usage_pricing.go` uses `PricingBasisAPIList` (standard post-introductory list rates); `anvilclient/grok_client.go` talks directly to `cli-chat-proxy.grok.com/v1` and reads `version.json` first.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit).

- Decision: Use `mode=ro` in a single SQLite read transaction (NO `immutable=1` fallback on live DBs) for Grok 2.0 `nativeparser`, and use one coherent `GrokBuild` adapter inventory so removing legacy `sessions/` never triggers `incomplete native inventory` at `history/poll.go:295`.
  Rationale: Per Oracle 1 Point #4, `immutable=1` can miss WAL writes and shrink an already-indexed transcript, and removing a separate legacy root would trip `poll.go:295` when `len(previous) > 0`.
  Date/Author: 2027-01-01, Parent Agent (revised after Oracle 1 audit).

## Outcomes & Retrospective

Pending implementation.

## Context and Orientation

Mjolnir is a Go workspace under `go/` (`go/cmd/mj`, `go/cmd/mj-worker`). The daemon (`go/internal/daemon` over `go/internal/controller`) is the control plane; workers (`go/internal/worker`) are the data plane launching coding agents over ACP (JSON-RPC 2.0 over stdio).

Grok Build (`core.HarnessKindGrok`, home env `GROK_HOME`, default `~/.grok`) was previously pinned to `1.0.112` (legacy `grokShell: true` standalone Rust binary from `https://x.ai/cli`). Grok Build `2.0.31` (`grokShell: false`, unified `agent-host` binary from `https://x.ai/cli/unified` / GCS `cli/unified/agent-host-2.0.31-<target>.zst`) embeds Node.js, Deno, and the `agent-host` daemon. When `grok agent stdio` runs, it uses `$GROK_AGENT_HOST_RUNTIME_DIR` (defaulting to `$HOME/.grok/runtime` and ignoring `$GROK_HOME`), spawns its local Node `agent-host` daemon under a `/bin/sh` wrapper before `session/new` returns, and bridges ACP over stdio.

Key files across the three slices:

- Slice 1A (ACP, usage, quota, login env, util-MCP, pricing): `go/internal/worker/acp_air_tasks.go`, `go/internal/worker/acp_drive.go`, `go/internal/worker/acp_grok_usage.go`, `go/internal/core/acp_surface.go`, `go/internal/core/acp_dialect_grok.go`, `go/internal/worker/acp_session.go`, `go/internal/worker/acp_launch.go`, `go/internal/accounts/grok_usage.go`, `go/internal/accounts/harness_login.go`, `go/internal/core/credentials.go`, `go/internal/core/util_mcp.go`, `go/internal/core/usage_pricing.go`.
- Slice 1B (Checkpointing + SessionWiki history reader): `go/internal/core/config_harness.go`, `go/internal/checkpoint/checkpoint_harness_paths.go`, `go/internal/checkpoint/checkpoint_native_scan.go`, `go/internal/checkpoint/checkpoint_restore.go`, `go/internal/controller/controller_resume_select.go`, `go/internal/mjimport/nativeparser/adapters_grok.go`, `go/internal/history/poll.go`.
- Slice 2 (Pin, install, image, ambient guard, fixtures, and `mj import grok`): `go/internal/core/harness_runtime.go`, `go/internal/harnessinstall/assets/grok/runtime.json`, `go/internal/harnessinstall/runtime_manifests.go`, `go/internal/harnessinstall/harness_install.go`, `go/internal/harnessinstall/session_image.go`, `go/internal/worker/worker_runtime_harness_launch.go`, `go/internal/worker/testdata/acp/`, `go/internal/checkpoint/checkpoint_native_scan.go` (`CollectImportNativeArtifacts`), `go/internal/mjimport/import_grok.go`, `go/internal/mjimport/import.go`, `go/internal/mjimport/import_adapter_transcript.go`, `go/internal/mjimport/import_native_import.go`.

## Plan of Work

### Slice 1A: ACP protocol, per-turn usage, quota probe, login environment, util-MCP WebFetch, and pricing

1. **Per-turn usage (`go/internal/worker/acp_air_tasks.go`, `acp_drive.go`, `acp_grok_usage.go`, `acp_session.go`)**:
   - Add `grokSessionNotificationMethod = "_x.ai/session_notification"` alongside `grokUsageNotificationMethod = "_x.ai/session/update"`.
   - Route both methods for `HarnessKindGrok` to `d.observeGrokUsageNotification` without marking `agentOutputCount` at arrival time; have `Collector.Complete` return whether a `turn_completed` notification matched the finished prompt's `promptId` (`response.Meta`), and mark `s.agentOutputCount.mark()` in `acp_session.go` ONLY on that correlated match (so non-`turn_completed` events and late reports from an earlier prompt never mark an unanswered live prompt as succeeded).
   - Add captured-notification regressions in `go/internal/worker/acp_grok_usage_tests_test.go`.

2. **Plan mode (`go/internal/core/acp_surface.go`, `go/internal/worker/acp_session.go`)**:
   - In `AcpSessionSurface.PlanControl` and `applySessionMode`, let `HarnessKindGrok` check `advertisedPlanModes()` / advertised `modes` first (matching `Claude`/`Kimi`/`Antigravity`), using `GrokPermitsUnadvertisedPlanMode` strictly when `modes == nil` (never overriding an advertised mode list that omits `plan`).
   - Keep `GrokHandlesExitPlanMode`, missing tool-call status handling, and `GROK_ASK_USER_QUESTION=false`.
   - Add regressions verifying advertised `default`/`plan`/`ask`, advertised list without `plan` (refused!), and absent `modes` legacy fallback.

3. **`additionalDirectories` negotiation (`go/internal/worker/acp_launch.go`, `acp_session.go`, `acp_session_directories_test.go`)**:
   - Extract explicit boolean `grokShell` from `initialize._meta` (missing/non-boolean stays unknown -> legacy withhold).
   - On **`session/new`**:
     - If `sessionCapabilities.AdditionalDirectories != nil`, accept all as today.
     - Else if `spec.Harness == core.HarnessKindGrok && grokShell == false`, filter `spec.AdditionalDirectories` against Grok 2.0's canonicalized rules (`evalSymlinks` when resolvable, else cleaned path): drop any directory that overlaps `cwd` or an earlier accepted directory (same path, ancestor, or descendant); then if `len(accepted) > 0` and `cwd` plus every accepted directory share one immediate parent directory, withhold those directories. Emit a single clear `l10n.Msg` notice naming only the withheld directories and why (reusing the existing project-memory / tool-cache / workspace-directory classifier).
   - On **`session/resume` / `session/load`**:
     - If `capabilities.AdditionalDirectories == nil && spec.Harness == core.HarnessKindGrok && grokShell == false`: pass `additionalDirectories: []` so Grok 2.0 keeps the session's recorded folders cleanly without `-32602` failures (including migrated 1.0 sessions and relocated checkpoints). Inspect `$GROK_HOME/agent-host/sessions/<resumeID>/meta.json` `workspacePaths` (best-effort read-only); if any directory in `spec.AdditionalDirectories` is not already in `workspacePaths` (compared via canonical/path identity), emit a clear `l10n.Msg` notice listing those directories and explaining that Grok Build keeps the directories a resumed session was created with.
   - Update `acp_session_directories_test.go` (and check `worker_runtime_tool_cache_test.go:908,1143`) with captured 1.0.89 and 2.0.31 initialize fixtures covering new-session acceptance, overlap withholding, single-parent withholding, mixed sibling+other acceptance, and resume behavior.

4. **Quota probe & `GrokLoginEnvironment` (`go/internal/accounts/grok_usage.go`, `go/internal/accounts/harness_login.go`, `go/internal/core/credentials.go`)**:
   - Update `core.GrokLoginEnvironment` to the 9 empirically proved variables: `GROK_AUTH`, `GROK_AUTH_PATH`, `GROK_LOCAL_AUTH`, `GROK_CLI_CHAT_PROXY_BASE_URL`, `GROK_AUTH_PROVIDER_COMMAND`, `CURSOR_AUTH_TOKEN`, `CURSOR_API_KEY`, `CURSOR_BACKEND_URL`, `CURSOR_API_ENDPOINT`. Update `accounts/harness_login.go` (`discoveryEnvironment` and `discoveryCredentials`) so endpoint overrides (`GROK_CLI_CHAT_PROXY_BASE_URL`, `CURSOR_BACKEND_URL`, `CURSOR_API_ENDPOINT`) and credential overrides (`GROK_AUTH`, `GROK_AUTH_PATH`, `GROK_LOCAL_AUTH`, `GROK_AUTH_PROVIDER_COMMAND`, `CURSOR_AUTH_TOKEN`, `CURSOR_API_KEY`) behave consistently with other harnesses.
   - In `go/internal/accounts/grok_usage.go`:
     - Preserve the numeric JSON-RPC error code on rejected responses (`Code *int64` on `GrokUsageError` or internal RPC error helper) and issue monotonic request IDs (`nextID++`).
     - In `billing()`: call `initialize`, then call `_x.ai/account/usage`. ONLY when `_x.ai/account/usage` returns JSON-RPC `-32601` (`Method not found`), issue a fresh request ID and fall back to `_x.ai/billing` (`GrokUsageParse`). Never fall back on auth errors, malformed payloads, or no-data variants.
     - Implement `GrokAccountUsageParse(payload any) (GrokUsageReport, error)` for `_x.ai/account/usage`: require `kind == "planUsage"`, valid `period` (`"weekly"` -> `"Week"`, `"monthly"` -> `"Month"`), and a present finite numeric `usedPercent` (never treat null/missing `usedPercent` as `0`); convert positive integer `resetsAtMs` to epoch seconds (`ms / 1000`). Return `GrokUsageErrorNoData` for `managedByTeam`, `spend` (never count on-demand spend as included quota), `apiKey`, `modelEndpoint`, `noBillingData`, or `planUsage` lacking `usedPercent`/`period`.
     - Keep `_x.ai/auth/info` in the same stdio session for `AccountIdentityHash`.
     - Update tests in `grok_usage_test.go` and `grok_usage_unix_test.go` (including dynamic request IDs, `-32601` fallback, all 6 `AccountUsage` kinds, partial failure with missing `usedPercent`, and the 9 scrubbed env vars).

5. **Util-MCP WebFetch & pricing (`go/internal/core/util_mcp.go`, `go/internal/core/usage_pricing.go`)**:
   - Add `UtilMcpCapabilityWebFetch` for `HarnessKindGrok` in `UtilMcpCapabilitiesForLaunch` (and update `util_mcp_test.go` if it asserts per-harness capability lists).
   - Add `grok-5-beta` to `Rates()` in `go/internal/core/usage_pricing.go` at xAI's documented standard API list rates (`{2000, 6000, 200, 2000}`, checked `2027-01-01` at `https://docs.grok.com/developers/pricing.md`).
   - Run `go -C go/scripts/l10ncheck run . -update ../..` if any new `l10n` strings were introduced and fill in catalog translations per `AGENTS.md`.

### Slice 1B: Dual-layout Grok 2.0 + 1.0 checkpointing and SessionWiki history reader

1. **Checkpointing (`go/internal/core/config_harness.go`, `go/internal/checkpoint/*`, `go/internal/controller/controller_resume_select.go`)**:
   - Return `[]string{"agent-host/sessions", "sessions"}` from `NativeSessionDirs()` for `HarnessKindGrok`.
   - Extend `grokSessionArtifact` in `checkpoint_harness_paths.go` to admit exact 2.0 paths `agent-host/sessions/<session-id>/<file>` (direct children only, excluding `*.lock`, `*-wal`, `*-shm`, `*-journal`, and never shared `agent-host/data.sqlite`) AND existing legacy `sessions/<cwd-key>/<session-id>/<file>`.
   - Add `isGrokAgentHostSessionDB(path)` (`agent-host/sessions/<id>/session.sqlite`), `isGrokAgentHostMeta(path)` (`agent-host/sessions/<id>/meta.json`), and `rewriteGrokAgentHostMeta(raw, targetCwd, relocationContext)`:
     - Parse JSON preserving all unknown fields (`jsonvalue.Parse` / `jsonvalue.Object`).
     - Normalize `targetCwd` (strip trailing separator except root `/` or `C:\`).
     - When `workspacePaths[0]` already matches `cleanTargetCwd` (same-workspace restore such as ordinary Suspend/Resume), keep `workspacePaths[0] = cleanTargetCwd` and preserve recorded `workspacePaths[1:]` entries that remain valid on the destination (so additional repos, project memory, and tool cache are never stripped!).
     - When `workspacePaths[0]` differs from `cleanTargetCwd` (relocation or cross-host Move), set `workspacePaths[0] = cleanTargetCwd`, translate archived repository checkout paths (`archive.Manifest.Repositories` + `spec.WorkspaceRoot`) and enabled `spec.DestinationMemory` root, drop untranslatable stale host-A paths, and validate against Grok 2.0's non-overlap / non-single-parent rules (falling back to `[cleanTargetCwd]` if needed).
   - Extend `isSqliteNativeDatabase` so `HarnessKindGrok` returns `true` for `isGrokAgentHostSessionDB(path)` (enabling SQLite backup snapshot on capture, `SyncTypeSqlitePages` transactional page reader on live sync, and stale `-wal`/`-shm` removal on full restore while preserving live data on `missingOnly` repair).
   - In `collectNativeArtifactsImpl`: if Grok collected an authoritative 2.0 session (`agent-host/sessions/<id>/meta.json` + `session.sqlite`), drop any stale legacy `sessions/<cwd>/<id>/` shadow artifacts for that same `<id>`.
   - In `NativeArtifactsHoldConversation(HarnessKindGrok, paths)`: require EITHER (both `agent-host/sessions/<id>/meta.json` AND `agent-host/sessions/<id>/session.sqlite` for the same `<id>`) OR a legacy conversation file under `sessions/<cwd>/<id>/` (`chat_history.jsonl`, `updates.jsonl`, or `history.jsonl`).
   - In the resume path (`controller_resume_select.go` / `controller_resume_session.go`): explicitly distinguish a confirmed unused archive (`CurrentNativeSessionIsUnused(canonical, nil)` — safe to omit the archived session ID and start fresh) from a used archive whose Grok native artifacts are incomplete (`!ArchiveHoldsNativeConversation` when canonical history exists -> fail restore visibly rather than silently dropping native continuity!).
   - Add integration tests in `go/internal/checkpoint/checkpoint_test.go` and controller resume tests covering:
     - 2.0 capture with a WAL-only committed last turn via both ordinary `CollectNativeArtifacts` and `CollectNativeSyncArtifacts`, verifying `-wal`/`-shm`/`*.lock`/`agent-host/data.sqlite` exclusion,
     - Restore over stale `-wal`/`-shm` sidecars (full replace vs `missingOnly`),
     - Same-workspace restore preserving `workspacePaths[1:]` additional directories, AND cross-workspace/cross-host move translating additional repo/memory paths while dropping stale host-A paths and preserving unknown fields,
     - Incomplete 2.0 capture (only `meta.json`, only `session.sqlite`, or only `usage.json`) rejected by `NativeArtifactsHoldConversation` AND failing visibly on resume of a used session while still allowing a confirmed unused 0-turn session to start fresh,
     - Migrated session with both 2.0 and stale legacy shadow collecting only 2.0, plus legacy-only 1.0 archives remaining readable and restorable.

2. **SessionWiki native history reader (`go/internal/mjimport/nativeparser/adapters_grok.go`, `go/internal/history/poll.go`)**:
   - Implement a zero-external-dependency Grok 2.0 reader in `adapters_grok.go`:
     - Open `session.sqlite` with `mode=ro` (`core.SQLiteFileURI`) in ONE read transaction (`BEGIN`) reading `ItemTable` (`agentHost:sessionManifest`, `agentHost:listingProjection`, `agentHost:turnModel`) and `cursorDiskKV` (`agentKv:blob:<latestRootBlobIdHex>` and every 32-byte SHA-256 hash listed in protobuf field 1). Return an error if `session.sqlite` is unreadable or any referenced blob is missing/corrupt (no `immutable=1` fallback on live DBs!).
     - Project messages in order: handle both string and array-of-parts `content`, unwrap `<user_query>...</user_query>`, skip `<user_info>` and `<system-reminder>` preludes, project `text`, `reasoning`, `tool-call`, and `tool-result` with `Redact`/`kgRedactJSON`, and extract edited paths from successful file-mutating tool calls (`Write`, `StrReplace`, `EditNotebook`, `Delete`).
   - Keep `GrokBuild` coherent across `agent-host/sessions/<uuid>` and legacy `sessions/<encoded-cwd>/<uuid>` so existing legacy keys and `KeepConfiguredPaths()` semantics stay intact, a 2.0-only profile or removal of `sessions/` after migration never triggers `incomplete native inventory` at `poll.go:295`, change tokens track `meta.json` + `session.sqlite` + `session.sqlite-wal`, and deduplication prefers 2.0 over a migrated legacy shadow while keeping the last good row on malformed 2.0 files.
   - Add captured real `2.0.31` SQLite regression tests in `adapters_grok_test.go` and `history/poll_test.go` (legacy -> both -> 2.0-only -> unchanged -> WAL append -> removal -> malformed 2.0).

### Slice 2: Pin upgrade to `2.0.31`, managed install/image, ambient guard, fixtures, and `mj import grok`

1. **Pin & manifests (`go/internal/core/harness_runtime.go`, `go/internal/harnessinstall/assets/grok/runtime.json`, `go/internal/harnessinstall/runtime_manifests.go`)**:
   - Set `core.GrokVersion = "2.0.31"` and `Pin(HarnessKindGrok).InstallID = "grok-2.0.31"` (no `LazyHelpers`).
   - Update `assets/grok/runtime.json` with `"version": "2.0.31"` and all 6 verified `.zst` SHA-256 digests (`linux-x86_64`, `linux-aarch64`, `macos-x86_64`, `macos-aarch64`, `windows-x86_64`, `windows-aarch64`, verified against upstream `.sha256` files).
   - Update `GrokPrimaryBase` to `"https://x.ai/cli/unified"` and single-source the `agent-host-<version>-<target>.zst` filename helper in `runtime_manifests.go` (for both primary URL and GCS fallback `https://storage.googleapis.com/grok-build-public-artifacts/cli/unified/...`).

2. **Managed install, `buildManagedHarness`, `locateInImage`, ambient guard, and `session_image.go`**:
   - In `installGrokFromMetadata` (`harness_install.go`): remove Unix `bin/agent` symlink creation and the Windows early return; on BOTH Unix and Windows, run `<entrypoint> agent-host unpack` and `<entrypoint> agent-host warm` via `runBoundedCommandChecked` with `GROK_AGENT_HOST_RUNTIME_DIR=<staging>/runtime`, `GROK_DISABLE_AUTOUPDATER=1`, and a private temp `HOME`/`USERPROFILE`/`GROK_HOME` removed afterward.
   - In `validateEntrypoint`: remove the `bin/agent` requirement for Grok and verify `<install>/runtime` directory exists and is non-empty (Unix and Windows).
   - In `buildManagedHarness`: for `HarnessKindGrok`, set `GROK_AGENT_HOST_RUNTIME_DIR=<install>/runtime` and `GROK_DISABLE_AUTOUPDATER=1`.
   - In `locateInImage` AND ambient `locateWithNode`:
     - Always set `GROK_DISABLE_AUTOUPDATER=1` for `HarnessKindGrok`.
     - Check for a baked runtime beside the executable (`filepath.Join(filepath.Dir(filepath.Dir(bridge)), "runtime")`) and pass `GROK_AGENT_HOST_RUNTIME_DIR` on image launches (unless already set in `environment`) so image-policy launches use the pre-unpacked read-only `/opt/mj-harnesses/.../runtime` without unpacking into the session home!
     - Reuse the `antigravityMatchesPin` version check pattern (`grokMatchesPin`) so an old `1.0.x` binary on PATH in an older image never silently shadows managed `2.0.31` (preserving custom non-built-in launches).
   - In `session_image.go`: bake `agent-host-2.0.31-<target>.zst` into `<dir>/bin/grok`, `chmod 0755`, run `GROK_AGENT_HOST_RUNTIME_DIR=<dir>/runtime GROK_HOME=/tmp/mj-grok-home HOME=/tmp/mj-grok-home GROK_DISABLE_AUTOUPDATER=1 <dir>/bin/grok agent-host unpack && rm -rf /tmp/mj-grok-home` (NO `warm` in root image layer, NO `bin/agent` symlink). Verify non-root ACP startup from read-only `/opt/mj-harnesses`.
   - Update `harness_install_test.go` (including upgrading `TestGrokRealInstallLaunchesFromFinalDirectory` to run real ACP `initialize` from the final read-only install directory with managed env!), `session_image_unix_test.go`, `harness_install_managed_windows_test.go`, and captured `2.0.31` initialize fixture.

3. **`mj import grok` 2.0 discovery, exact capture, and transcript verification (`go/internal/checkpoint/checkpoint_native_scan.go`, `go/internal/mjimport/*`)**:
   - In `checkpoint.CollectImportNativeArtifacts`, handle `HarnessKindGrok` explicitly: validate `sessionID` and `sourcePath` inside `home` with no intermediate symlinks and collect ONLY the exact selected directory (`agent-host/sessions/<id>` snapshotting `session.sqlite`, OR legacy `sessions/<cwd>/<id>`).
   - In `mjimport/import_grok.go`, `import.go`, `import_adapter_transcript.go`, and `import_native_import.go`: scan both `agent-host/sessions/<uuid>` (2.0 first, reading `meta.json` `workspacePaths[0]`, `title`, `updatedAtMs`, rejecting symlinks) and legacy `sessions/<encoded-cwd>/<uuid>`, deduplicating by session ID (preferring 2.0); share discovery with `mjimport/import.go` recent project directories; route transcript projection through `GrokBuild`'s common `readTranscript`; add `HarnessKindGrok` to `verifyCapturedTranscript` so preview-to-confirm drift is rejected.

## Concrete Steps

All commands run from `/Users/jonathan/Projects/mjolnir`. Run `go test` outside the sandbox (`BypassSandbox: true` per `AGENTS.md`, since loopback TCP and Unix sockets fail with `EPERM` inside the macOS sandbox).

Formatting and cross-platform static checks on every slice:

    gofmt -l <changed .go files>
    go/scripts/go-dev vet ./internal/... ./cmd/...
    (cd go && GOOS=darwin go vet ./internal/... ./cmd/...)
    (cd go && GOOS=windows go vet ./internal/... ./cmd/...)
    (cd go && golangci-lint run ./internal/<changed packages>)

Focused uncached integration/regression tests per slice:

    # Slice 1A
    go/scripts/go-dev test -count=1 ./internal/core ./internal/accounts ./internal/worker ./internal/l10n -run "Grok|UtilMcp|LaunchCapabilities|SessionDirectories|PlanControl|EnvironmentCredentialSource|SuppliedNativeToken|ProfileCredentialFingerprint|HostMbxWritableDirectories"
    # Slice 1B
    go/scripts/go-dev test -count=1 ./internal/checkpoint ./internal/controller ./internal/mjimport/nativeparser ./internal/history ./internal/core -run "Grok|NativeSession|LiveSync|Sqlite|Poll"
    # Slice 2
    go/scripts/go-dev test -count=1 ./internal/harnessinstall ./internal/mjimport/... ./internal/checkpoint ./internal/core ./internal/worker -run "Grok|SessionImage|Managed|WorkFacts|Import"
    MJ_RUN_IGNORED_TESTS=1 go/scripts/go-dev test -count=1 -v -run TestGrokRealInstallLaunchesFromFinalDirectory ./internal/harnessinstall

Commit each slice on `master` (staging only modified files; include intervening release coverage and workaround decisions in the commit body per `AGENTS.md`), run `request_review`, resolve any legitimate findings, and push only after both review and validation pass. After the final push, consider dispatching `gh workflow run nightly.yml --ref master` to verify macOS CI if appropriate.

## Validation and Acceptance

- **Slice 1A**: Focused tests prove `_x.ai/session_notification` `turn_completed` correlated by prompt ID at `Collector.Complete` (with non-`turn_completed` and late-previous-prompt guards), advertised `modes` first (and refusal of advertised lists omitting `plan`), `additionalDirectories` negotiation on `session/new` (non-overlap, non-single-parent, symlink resolution) and `session/resume` (`[]` + honest warning on missing extras), `_x.ai/account/usage` all 6 variants + typed `-32601` fallback to `_x.ai/billing` + 9-var `GrokLoginEnvironment`, `UtilMcpCapabilityWebFetch` for Grok, and `grok-5-beta` standard list pricing.
- **Slice 1B**: Focused tests prove Grok 2.0 `agent-host/sessions/<uuid>/` capture with a WAL-only turn via both snapshot and live sync, sidecar/lock/`data.sqlite` exclusion, same-workspace restore preserving `workspacePaths` additional directories and cross-workspace move translating repos/memory while dropping stale host-A paths, explicit distinction between confirmed unused threads and incomplete used 2.0 archives on resume, shadow suppression, legacy 1.0 restore compatibility, and real `2.0.31` SQLite SessionWiki projection in a single `mode=ro` read tx across the full `history/poll.go` lifecycle.
- **Slice 2**: All 6 `runtime.json` `.zst` SHA-256 digests and decompressed `.sha256` digests verified; `TestGrokRealInstallLaunchesFromFinalDirectory` passes real ACP `initialize` from final read-only install directory with managed env; `session_image` and `locateInImage` tests confirm baked `unpack` (without `warm` or `bin/agent`) passes `GROK_AGENT_HOST_RUNTIME_DIR` on image launches and runs cleanly as a non-root user from read-only `/opt/mj-harnesses`; ambient 1.0 PATH binary does not shadow `2.0.31`; `mj import grok` lists, captures, and verifies 2.0 and legacy 1.0 sessions with drift rejection; live E2E probe against the managed `2.0.31` binary passes.

## Idempotence and Recovery

Every slice is an ordinary commit on `master`. Scratch downloads live in the session scratch directory and are never committed. Because `InstallID` changes from `"grok-1.0.112"` to `"grok-2.0.31"`, existing `grok-1.0.112` cache installs remain intact for running workers while new workers install `grok-2.0.31` into a sibling directory. Existing 1.0 checkpoints restore into `sessions/<encoded-cwd>/<uuid>/` and auto-migrate on `session/resume` under `2.0.31`.

## Artifacts and Notes

Empirical probe scripts and results are preserved in the session scratch directory (`probe_falsifiers_resume_and_storage.py`, `probe_falsifiers_auth_and_usage.py`, `probe_falsifiers_part2.py`, `probe_falsifiers_part3.py`). Key verified wire facts:

- `1.0.112` `_x.ai/account/usage`: `{"code": -32601, "message": "Method not found", "data": "unknown ACP extension method: x.ai/account/usage"}`.
- `2.0.31` `_x.ai/billing`: `{"code": -32601, "message": "Method not found", "data": "unknown ACP extension method: x.ai/billing"}`.
- `2.0.31` `_x.ai/account/usage`: internally tagged `kind` in `planUsage | managedByTeam | spend | apiKey | modelEndpoint | noBillingData`; `planUsage` carries `period` (`weekly`/`monthly`), `usedPercent` (0..100), `resetsAtMs` (epoch ms), `partialFailure`.
- `2.0.31` `session/resume` with mismatched/added `additionalDirectories`: `-32602` (`this session has no additional directories...` or `this session's additional directories are ..., in that order...`); `additionalDirectories: []` succeeds and keeps `meta.json` `workspacePaths`.
- `2.0.31` `session/new` `additionalDirectories` errors: `-32602` `overlaps <folder>` (equal/ancestor/descendant after symlink resolution) and `every folder of the session sits directly in <parent>`.
- `2.0.31` live process tree at `session/new` readiness: `grok` -> `/bin/sh` -> (`<runtime>/<hash>/node/bin/node`, `/bin/sh` -> `cat`), zero new persistent processes after `Shell` turns, zero survivors on immediate `SIGKILL` across 3 concurrent isolated homes.

## Interfaces and Dependencies

- `go/internal/accounts/grok_usage.go`: `grokAccountUsageMethod = "_x.ai/account/usage"`, `GrokAccountUsageParse(payload any) (GrokUsageReport, error)`.
- `go/internal/worker/acp_air_tasks.go`: `grokSessionNotificationMethod = "_x.ai/session_notification"`.
- `go/internal/worker/acp_launch.go`: `sessionDirectoriesNegotiate` accepting Grok 2.0 capability context (`grokShell` + resume mode) and pure geometry helpers for canonicalized overlap and single-parent detection.
- `go/internal/checkpoint/checkpoint_harness_paths.go`: `isGrokAgentHostSessionDB`, `isGrokAgentHostMeta`, `rewriteGrokAgentHostMeta(raw []byte, targetCwd string, ...) ([]byte, error)`.
- `go/internal/mjimport/nativeparser/adapters_grok.go`: internal `mode=ro` single-tx SQLite reader + protobuf field-1 blob hash parser + JSON message projector on `GrokBuild`.
- `go/internal/core/harness_runtime.go`: `GrokVersion = "2.0.31"`.

## Change Note

- 2027-01-01 (post-Slice 1A Round 1 review): Correlated Grok `turn_completed` output counting with `Collector.Complete` prompt-ID matching rather than notification arrival; updated Slice 1B to preserve `workspacePaths` additional directories on same-workspace restore and translate repos/memory on cross-workspace move, distinguish confirmed unused archives from incomplete used Grok archives on resume, and land SessionWiki `nativeparser` + `history/poll.go` in Slice 1B; updated Slice 2 to pass baked `GROK_AGENT_HOST_RUNTIME_DIR` through `locateInImage` and land `mj import grok` 2.0 discovery/capture together with the `2.0.31` pin.
- 2027-01-01 (post-Oracle 1 review & falsifier probes): Re-sequenced from 3 milestones to 4 safe slices (1A ACP/quota/pricing/WebFetch, 1B dual-layout checkpointing, 2A pin/install/image/ambient guard, 2B import/SessionWiki) so 2.0-only imports never precede the 2.0.31 pin; added `session/resume` `additionalDirectories: []` + `meta.json` diff warning after proving Grok 2.0 freezes folders on resume; added overlap + symlink canonicalization rules for `session/new`; changed `meta.json` relocation to `[targetCwd]` only (dropping stale host-A extras) after proving unaltered `meta.json` writes into `cwd1`; restricted `NativeArtifactsHoldConversation` to require both `meta.json` and `session.sqlite` (with legacy shadow suppression) and kept `ErrorReportsMissingNativeSession` false; dropped `LazyHelpers` after proving the full daemon tree is pre-readiness; kept `warm` for host installs only (not root container layers) after finding UID-keyed `node-compile-cache`; dropped `anvilclient` version coupling and unlisted-model passthrough; added `UtilMcpCapabilityWebFetch` and all 9 empirically proved `GrokLoginEnvironment` vars; switched `nativeparser` to single-tx `mode=ro` without `immutable=1` fallback and added `CollectImportNativeArtifacts` + `verifyCapturedTranscript` for Grok.
