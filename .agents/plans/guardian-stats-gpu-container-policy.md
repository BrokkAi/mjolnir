# Guardian Classifier Stats, GPU Selection, and Containerized Guardian Policy

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan follows `.agents/PLANS.md` from the repository root and must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

After this change, a Mjolnir user opening the Guardian settings page in either the terminal UI (`mj-tui`) or the web UI (`web/`) can see persistent statistics for Mjolnir's local Stage-1 Wolf Defender Jev permission classifier backed by SQLite, configure which GPU device index the local classifier uses, and choose whether newly created containerized sessions run in YOLO mode or Guardian mode.

Specifically, the user gains four observable capabilities:

1. Every daemon-handled Guardian permission review is recorded in SQLite (`guardian_reviews`), capturing the agent provider (`HarnessKind`), whether the review resolved locally in Stage 1 or escalated to Stage 2, the outcome, and the Stage-1 inference latency in milliseconds whenever Wolf scored the request.
2. The Guardian settings page in both TUI and Web renders a stacked bar chart grouped by provider (omitting providers with zero reviews). Each provider bar visually separates Local (Stage 1) and Stage 2 shares, displays explicit percentages for both, and reports local classifier latency (median `p50` and average `avg` in milliseconds) alongside an overall summary.
3. The Guardian settings page lets the user select a specific GPU device index (`guardian.gpu_device`, optional 0-based index; blank means default GPU 0). When NVIDIA GPUs are detectable via `nvidia-smi`, both surfaces offer a choice list naming each GPU; otherwise they offer a numeric device-index field. The chosen device index is passed to ONNX Runtime's CUDA and DirectML execution providers (`with_device_id`).
4. The Guardian settings page lets the user set `guardian.container_permissions` to `yolo` (default, preserving existing behavior) or `guardian`. When set to `guardian`, newly created containerized sessions record `ExecutionPolicy::ConfiguredApprovals` instead of `ExecutionPolicy::Unconstrained`, giving them the exact same native-guardian-plus-Wolf-on-top approval path as non-containerized Guardian sessions.

## Progress

- [x] (2026-12-03 02:35Z) Completed read-only reconnaissance across Guardian review flow, ONNX Runtime GPU setup, containerized execution policy, SQLite migrations (`mj-store`), daemon HTTP/RPC routes, and shared/TUI/Web settings UI.
- [x] (2026-12-03 02:38Z) Authored ExecPlan in `.agents/plans/guardian-stats-gpu-container-policy.md`.
- [x] (2026-12-03 03:16Z) Milestone 1: Core types, config (`gpu_device`, `container_permissions`), GPU discovery, ONNX `with_device_id` wiring, and containerized execution policy resolution across `mj-core`, `mj-github-relevance`, `mj-controller`, `mj-daemon`, and `mj-server` viewer target projection.
- [x] (2026-12-03 03:16Z) Milestone 2: SQLite schema migration 171 (`guardian_reviews`), store write/aggregate queries (`mj-store/src/database/guardian_stats.rs`), daemon review recording hook (`mj-session-runtime`, `mj-daemon`), and HTTP API `GET /api/v1/guardian/stats` (`mj-server`, `mj-daemon`, `mj-client`).
- [x] (2026-12-03 03:45Z) Milestone 3: Shared settings schema (`gpu_device` dynamic GPU choices / numeric fallback, `container_permissions` choice, explicit null-choice wire round-trip), server Guardian-only GPU injection (`mj-server/src/server/settings.rs`), TUI Guardian stats chart + background fetch + GPU picker + session permission badges (`mj-tui`, `mj-cli`), and Web GuardianStatsCard + rebuilt embedded bundle (`web/`, `mj-server/src/web/dist/`).
- [x] (2026-12-03 04:14Z) Milestone 4 (Round 1 review fixes): Fixed container Guardian policy on checkpoint resume (`controller/resume.rs`), scoped provisioning policy preservation to containers only (`controller/provisioning.rs`), mapped GPU discovery through `CUDA_VISIBLE_DEVICES` (`mj-core/src/guardian.rs`), and gated timeout Stage-2 attribution on `reached_stage2` (`standalone.rs`); overrode inaccurate `UseAcpFallback` review finding.
- [x] (2026-12-03 04:32Z) Milestone 4 (Round 2 review fixes): Replaced `nvidia-smi` GPU discovery with direct CUDA Driver API (`libcuda.so.1`) enumeration in `mj-github-relevance` so picker indices match CUDA logical ordinals across `CUDA_DEVICE_ORDER` and `CUDA_VISIBLE_DEVICES`, and added `UNIQUE(session_id, request_id)` + `INSERT OR IGNORE` deduplication to `guardian_reviews`.
- [ ] Milestone 4 (final): Round 3 `request_review` and push to `origin/master`.

## Surprises & Discoveries

- Observation: Installed `mbx 1.30.0` takes Cargo subcommands directly (`mbx test ...`, `mbx check ...`) rather than `mbx cargo ...`, and workspace Cargo package names use the `brokk-mj-*` prefix (`brokk-mj-core`, `brokk-mj-store`, `brokk-mj-tui`, etc.).
  Evidence: `mbx cargo fmt --all` exited with `error: no such command: cargo`; `mbx test -p brokk-mj-core guardian` ran 23 tests and passed.

- Observation: `ort = 2.0.0-rc.15` exposes `with_device_id(self, device_id: i32) -> Self` on both `ort::ep::CUDA` (`src/ep/cuda.rs:113`) and `ort::ep::DirectML` (`src/ep/directml.rs:74`).
  Evidence: Checked in Cargo registry sources for `ort-2.0.0-rc.15`.
- Observation: `mj-worker` already runs the full Guardian approval pipeline (native harness guardian if any, plus relay `GuardianEndpoint` to the daemon's Wolf Stage 1 + Stage 2) whenever `WorkerLaunchConfig.execution_policy == ExecutionPolicy::ConfiguredApprovals`, with no container-specific bypasses. Containerized sessions currently get YOLO only because `TargetTemplate::permission_mode()` returns `None` for container targets and `TargetTemplate::execution_policy()` maps `None` to `ExecutionPolicy::Unconstrained`.
  Evidence: Verified across `mj-core/src/config/targets.rs:793-810`, `mj-core/src/config/harness.rs:1066-1210`, `mj-worker/src/worker_runtime/unix.rs:639-645,3481-3500,4806-4815`.
- Observation: Both the Web UI and the TUI (`mj-client::HttpDaemonClient`) already talk to the daemon's axum `/api/v1` router (`mj-server/src/server/api/routes.rs`). Adding `GET /api/v1/guardian/stats` next to `/usage/report` serves both surfaces over one shared HTTP route without touching the binary TCP `PROTOCOL_VERSION`.
  Evidence: Verified in `mj-server/src/server/api/routes.rs:120` and `mj-client/src/http/setup.rs:72-120`.
- Observation: The Web UI is compiled by `npm run build` in `web/` directly into `mj-server/src/web/dist/`, which is committed to Git and embedded into `mj-server`.
  Evidence: Verified in `web/vite.config.ts:6-17`.
- Observation: `mj-server/tests/golden/viewer-settings-exchange.txt` snapshots the `/api/v1/settings` JSON exchange, so adding fields to `GuardianConfig` and the shared settings schema requires checking and updating that golden test if it captures the `guardian` object.
  Evidence: Found during route search in `mj-server/src/server/tests.rs:5206-5370`.

## Decision Log

- Decision: Group Guardian stats by `HarnessKind` (`codex`, `claude`, `kimi`, `grok`, `muse`, `opencode`, `dsh`, `antigravity`), rendered using `HarnessKind::display_name()`, omitting harnesses with zero reviews and sorting by total reviews descending (tie-broken by `HarnessKind::ALL` order).
  Rationale: `GuardianReviewRequest` already carries `harness: HarnessKind`, each harness has distinct tool formats and native guardian behaviors that directly determine Wolf's Stage-1 allow rate, and `HarnessKind` is the exact set of coding-agent providers where unused harnesses would otherwise appear empty.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Store one row per daemon-handled Guardian review in a new additive SQLite table `guardian_reviews` via schema migration 171 (keeping `COMPATIBILITY_FLOOR = 169`), rather than pre-aggregated counters only.
  Rationale: Row-level storage lets us compute exact median (`p50`) and average (`avg`) local inference latency in Rust from non-null `stage1_elapsed_ms` values, supports future windowed queries (`created_at_ms` index), stays tiny (tens of bytes per permission review), and remains forward-compatible with the existing database compatibility floor.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Record Guardian reviews via an optional recorder callback installed on `SessionManagerControl` by `mj-daemon` (mirroring `install_guardian_stage1`), dispatching the SQLite insert on `mj_core::runtime::spawn_blocking` and logging warnings on write failure without failing the permission decision.
  Rationale: Keeps `mj-session-runtime` decoupled from `mj-store`, keeps unit tests isolated without disk I/O, never blocks the async runtime or permission reply on disk writes, and ensures a telemetry write hiccup never breaks tool approvals.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Add `gpu_device: Option<u32>` and `container_permissions: PermissionMode` (default `PermissionMode::Yolo`) to `GuardianConfig`.
  Rationale: Placing both under `[guardian]` keeps all Guardian behavior on the existing Guardian settings page, maintains 100% backward compatibility for existing `config.toml` files (both omit on serialization when default), and makes `GuardianConfig` the single configuration owner.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Provide `TargetTemplate::permission_mode_with(PermissionMode)` and `TargetTemplate::execution_policy_with(PermissionMode)` plus `TargetRuntimeSettings::from_template_with_guardian(&TargetTemplate, &GuardianConfig)` as the single owner for resolving target execution policy, applying `container_permissions` to all container runtimes (`LocalPodman`, `LocalDocker`, `AppleContainer`, `SshPodman`, `SshDocker`, `SshAppleContainer`, `SshNitro`) while leaving `LocalBare` always `Guardian`, `SshBare` per-target, and legacy `AwsEc2` `Unconstrained`. Preserve already-recorded `TargetRuntimeSettings.execution_policy` on existing sessions during container upgrade and in-place resume.
  Rationale: Enforces one owner per fact across session creation, provisioning, subagent spawn, viewer projection, and TUI badges, and ensures flipping `container_permissions` affects newly created containerized sessions without unexpectedly drifting or forcing container replacements on running sessions.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Expose Guardian stats and discovered GPUs over a single shared HTTP route `GET /api/v1/guardian/stats` returning `GuardianStatsResponse { stats: GuardianStats, available_gpus: Vec<GuardianGpuDevice> }` consumed by both Web (`web/src/api/client.ts`) and TUI (`mj-client::HttpDaemonClient::guardian_stats()`). Also inject discovered GPUs into the settings draft discovery pass so `guardian.gpu_device` renders as a GPU picker when GPUs are detected and falls back to a numeric text input otherwise.
  Rationale: Avoids bumping the TCP daemon `PROTOCOL_VERSION`, gives TUI and Web identical live data and identical GPU picker behavior, and never blocks users on platforms without `nvidia-smi`.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Enumerate CUDA GPUs directly via `libcuda.so.1` (`cuInit`, `cuDeviceGetCount`, `cuDeviceGet`, `cuDeviceGetName`) in `mj-github-relevance/src/onnx_runtime/runtime.rs` rather than shelling out to `nvidia-smi`.
  Rationale: `nvidia-smi` uses PCI bus order while CUDA defaults to `FASTEST_FIRST` and applies `CUDA_VISIBLE_DEVICES`; querying the CUDA Driver API directly matches the exact ordinals ONNX Runtime's CUDA execution provider consumes without spawning a subprocess or reimplementing NVIDIA environment variable parsing.
  Date/Author: 2026-12-03 / Antigravity.

- Decision: Enforce `UNIQUE(session_id, request_id)` with `INSERT OR IGNORE` on `guardian_reviews`.
  Rationale: Prevents duplicate counts or latency samples if a worker reconnects and replays a pending Guardian request whose verdict was lost in transit after the daemon recorded it.
  Date/Author: 2026-12-03 / Antigravity.

## Outcomes & Retrospective

All seven requested capabilities are implemented and verified across SQLite (`mj-store`), ONNX Runtime GPU selection (`mj-github-relevance`), container Guardian/YOLO policy (`mj-core`, `mj-controller`, `mj-server`, `mj-tui`), daemon review recording & HTTP stats API (`mj-session-runtime`, `mj-daemon`, `mj-server`, `mj-client`), and Guardian settings UI charts + GPU picker in both TUI (`mj-tui`, `mj-cli`) and Web (`web/`, rebuilt into `mj-server/src/web/dist/`). Pre-push review caught four real edge cases in Round 1 and two P2s in Round 2 (CUDA device ordering and retry deduplication), all fixed with regression tests.

## Context and Orientation

Mjolnir is a Rust workspace (`mj-*` crates) with a React/TypeScript web viewer (`web/`, compiled into `mj-server/src/web/dist/`) and a ratatui terminal dashboard (`mj-tui`, driven by `mj-cli`). All Cargo commands in this repository must be invoked through `mbx cargo ...` (never plain `cargo`), because `mbx` manages the shared build cache and target directory.

Key subsystems involved in this work:

- **Guardian configuration and policy (`mj-core`)**: `GuardianConfig` lives in `mj-core/src/config.rs` (lines 48–80) with `enabled`, `local_classifier`, and `use_gpu`. `PermissionMode` (`Guardian` | `Yolo`) and `ExecutionPolicy` (`ConfiguredApprovals` | `Unconstrained`) live in `mj-core/src/config/harness.rs` (lines 245–273). Target templates (`TargetTemplate`) live in `mj-core/src/config/targets.rs` (lines 647–820), where `TargetTemplate::container()` identifies all seven containerized runtimes (`LocalPodman`, `LocalDocker`, `AppleContainer`, `SshPodman`, `SshDocker`, `SshAppleContainer`, `SshNitro`). Frozen per-session target settings (`TargetRuntimeSettings`) live in `mj-core/src/state/target_runtime.rs` and `mj-core/src/state.rs` (`target_runtime_settings_for`).
- **Guardian review execution (`mj-session-runtime`, `mj-github-relevance`, `mj-daemon`)**: When a session runs under `ExecutionPolicy::ConfiguredApprovals`, the worker relays tool permission requests (`GuardianReviewRequest`, which carries `harness: HarnessKind`) to the daemon. `mj-daemon/src/daemon/process.rs` (lines 332–338) constructs `GuardianClassifier` from `mj-github-relevance/src/guardian_classifier.rs` and installs it via `manager_control.install_guardian_stage1(...)`. In `mj-session-runtime/src/session_manager/standalone.rs` (lines 1834–1929), `review_guardian_with_stage1` runs Stage 1 (`classifier.classify(request)`) if `config.guardian.local_classifier` is enabled, returning `Allow { stage: "stage1_wolf" }` if `unsafe_prob <= WOLF_STAGE1_ALLOW_THRESHOLD`, or escalating to Stage 2 (`review_guardian_with_utility`, returning `Allow`/`Deny` with `stage: "utility_llm"`, `UseAcpFallback`, or `Err(DaemonFailure)`).
- **ONNX Runtime GPU execution (`mj-github-relevance`)**: `mj-github-relevance/src/guardian_classifier.rs` (lines 509–549) calls `load_session`, which builds `ort::ep::CUDA::default().with_tf32(false)` on CUDA or `ort::ep::DirectML::default()` on DirectML. Both execution providers support `.with_device_id(i32)`.
- **SQLite database (`mj-store`, `mj-controller`)**: Schema version is currently **170** (`LATEST_SCHEMA_VERSION` in `mj-store/src/database.rs:34-36`), compatibility floor is **169** (`mj-store/src/database/schema.rs:8-10`). New additive tables are declared in `mj-store/src/database/baseline.sql` and applied transactionally in `mj-store/src/database/schema.rs` as an ordered `if version < 171` block. `mj-controller/src/database.rs` re-exports/wraps store helpers for the daemon.
- **Daemon HTTP API & client (`mj-server`, `mj-daemon`, `mj-client`)**: `mj-server/src/server/api/routes.rs` registers `/api/v1/*` routes backed by `SubagentBackend` (`mj-server/src/server/api/subagent_backend.rs`), implemented in `mj-daemon/src/server_runtime/api.rs` (`ApiBackend`). Both Web (`web/src/api/client.ts`) and TUI (`mj-client/src/http/`) call these `/api/v1/*` routes.
- **Settings UI (`mj-client/src/settings/`, `mj-server/src/server/settings.rs`, `mj-tui/src/setup/`, `web/src/features/settings/`)**: The settings tree, schema, defaults, labels, help text, and edit rules are shared in `mj-client/src/settings/`. Guardian is a page at path `["guardian"]` listed under Sessions. Dynamic choice lists (like sub-agent options) are attached to the JSON draft as `__*` transient metadata keys during discovery and stripped before save in `mj-client/src/settings/draft.rs`. TUI renders settings pages in `mj-tui/src/setup/render.rs` and handles input/state in `mj-tui/src/setup.rs`, `mj-tui/src/setup/events.rs`, `mj-tui/src/setup/form.rs`, and `mj-cli/src/dashboard/io.rs`. Web renders settings in `web/src/features/settings/SettingsView.tsx`.

## Plan of Work

### Milestone 1: Config, GPU Device Selection, GPU Discovery, and Containerized Guardian Policy

Update `GuardianConfig` in `mj-core/src/config.rs` to add two fields with backward-compatible defaults: `gpu_device: Option<u32>` (default `None`, skipped when `None`) and `container_permissions: PermissionMode` (default `PermissionMode::Yolo`, skipped when `PermissionMode::Yolo`). Validate `gpu_device` in `Config::validate` so any configured index fits in `i32` (required by ONNX Runtime). Update `mj-core/assets/skills/mj/references/configuration.md` to document both keys.

Add shared Guardian stats and GPU discovery data types to `mj-core/src/guardian.rs`: `GuardianStats`, `GuardianProviderStats`, `GuardianGpuDevice`, `GuardianStatsResponse`, `GuardianReviewRecord`, `GuardianReviewStage`, `GuardianReviewResultKind`, and `GuardianStage1Status`. Add a bounded, non-panicking GPU discovery helper `mj_core::guardian::discover_gpu_devices() -> Vec<GuardianGpuDevice>` (using `mj_core::subprocess` to invoke `nvidia-smi --query-gpu=index,name --format=csv,noheader` with a 2-second timeout, plus a pure parser function tested with unit tests). When `nvidia-smi` is absent or fails, return an empty vector cleanly.

Wire `gpu_device` into `mj-github-relevance/src/guardian_classifier.rs`: accept `gpu_device: Option<u32>` in `GuardianClassifier::new`, pass it through `supervise`, `Engine::load`, and `load_session`, and call `.with_device_id(id)` on `ort::ep::CUDA` and `ort::ep::DirectML` when `Some(id)` is provided. Pass `controller.config.guardian.gpu_device` in `mj-daemon/src/daemon/process.rs`.

Wire `container_permissions` cleanly through one authoritative owner:
- In `mj-core/src/config/targets.rs`, add `TargetTemplate::permission_mode_with(&self, container_permissions: PermissionMode) -> Option<PermissionMode>` and `TargetTemplate::execution_policy_with(&self, container_permissions: PermissionMode) -> ExecutionPolicy`. Keep `permission_mode()` and `execution_policy()` calling `_with(PermissionMode::Yolo)` (or keep `permission_mode()` returning `None` for containers only if badges expect it — wait: check `mj-tui/src/render/sessions.rs` and `mj-server/src/server/viewer_types.rs` carefully! In `TargetTemplate::permission_mode_with`, all `container()` variants return `Some(container_permissions)`, `LocalBare` returns `Some(PermissionMode::Guardian)`, `SshBare` returns `Some(*permissions)`, and `AwsEc2` returns `None`).
- In `mj-core/src/state/target_runtime.rs`, add `TargetRuntimeSettings::from_template_with_guardian(template: &TargetTemplate, guardian: &GuardianConfig) -> Self` and have `From<&TargetTemplate>` delegate to `from_template_with_guardian(template, &GuardianConfig::default())`.
- Update all production runtime-settings creation sites that hold `Config` to call `from_template_with_guardian(template, &config.guardian)`: `mj-controller/src/controller.rs` (new session creation), `mj-controller/src/controller/provisioning.rs` (new session provisioning; when `session.target_runtime` is already recorded, compare/preserve its recorded `execution_policy` so flipping config mid-provisioning does not falsely abort an existing session), `mj-controller/src/controller/subagents.rs` (template-based subagent spawn), `mj-controller/src/controller/resume/in_place.rs` (fallback when `target_runtime` is absent), and `mj-core/src/state.rs` (`target_runtime_settings_for` fallback when `target_runtime` is absent). Leave `mj-controller/src/controller/container_upgrade.rs` preserving the session's recorded `execution_policy`.
- Update `mj-server/src/server/viewer_types.rs` so target templates report `target.permission_mode_with(config.guardian.container_permissions)` (and `is_yolo` consistent with `execution_policy_with`), and update `mj-tui/src/render/sessions.rs` so session permission badges reflect the session's recorded `target_runtime.execution_policy` when present (showing Guardian for containerized Guardian sessions) and `target.permission_mode_with(config.guardian.container_permissions)` for target capacity/preview rows.

### Milestone 2: SQLite Stats Table, Daemon Recording Hook, and Shared HTTP Endpoint

Bump `mj-store` schema from 170 to 171 (keeping `COMPATIBILITY_FLOOR = 169`):
- Add the `guardian_reviews` table and its two indexes (`idx_guardian_reviews_harness`, `idx_guardian_reviews_created`) to `mj-store/src/database/baseline.sql` and as a transactional `if version < 171` migration in `mj-store/src/database/schema.rs` (updating `LATEST_SCHEMA_VERSION` in `mj-store/src/database.rs` and any schema-version assertions in `mj-store/src/database/tests.rs` and `tests/e2e/origin_delta_suspend.py` if present).
- Create `mj-store/src/database/guardian_stats.rs` implementing `record_guardian_review(record: &GuardianReviewRecord) -> Result<()>` and `load_guardian_stats() -> Result<GuardianStats>` (plus path-parameterized test helpers `record_guardian_review_at` / `load_guardian_stats_from`).
- In `load_guardian_stats`, open one reader transaction, read rows from `guardian_reviews`, aggregate per canonical `harness` string (`local_reviews` where `stage == "local"`, `stage2_reviews` where `stage == "stage2"`, `total_reviews = local + stage2`, `local_scored` + `avg_local_latency_ms` + `p50_local_latency_ms` over non-null `stage1_elapsed_ms` values). Omit any provider with `total_reviews == 0`. Map `harness` to `HarnessKind::display_name()` (falling back to the raw string for forward compatibility). Sort providers by `total_reviews` descending, then `HarnessKind::ALL` order, then name. Also compute overall totals and overall `avg_local_latency_ms` / `p50_local_latency_ms`.
- Re-export `record_guardian_review` and `load_guardian_stats` through `mj-controller/src/database.rs`.

Wire recording in `mj-session-runtime` and `mj-daemon`:
- Add `GuardianStatsRecorder` callback slot (`Arc<OnceLock<Arc<dyn Fn(GuardianReviewRecord) + Send + Sync>>>`) to `SessionManagerControl` / channels in `mj-session-runtime/src/session_manager/{handle.rs, channels.rs, actor.rs, standalone.rs}` alongside `guardian_stage1`.
- In `mj-session-runtime/src/session_manager/standalone.rs` (`review_guardian_with_stage1`), track `stage1_status` and `stage1_elapsed_ms` through Stage 1, and whenever `config.guardian.enabled` is true, emit a `GuardianReviewRecord` on every terminal outcome (Stage 1 local allow -> `stage = Local`, `outcome = Allow`; Stage 2 utility allow/deny -> `stage = Stage2`, `outcome = Allow`/`Deny`; Stage 2 `NoUtilityModel` -> `stage = Stage2`, `outcome = AcpFallback`; Stage 2 `Failed` -> `stage = Stage2`, `outcome = Error`).
- In `mj-daemon/src/daemon/process.rs`, install the recorder callback which spawns a `mj_core::runtime::spawn_blocking` call to `mj_controller::database::record_guardian_review`, logging a warning on error.

Expose `GET /api/v1/guardian/stats`:
- Add `async fn guardian_stats(&self) -> Result<GuardianStatsResponse, ApiError>` to `SubagentBackend` in `mj-server/src/server/api/subagent_backend.rs`, with a clean default/mock in test fakes.
- Implement it in `mj-daemon/src/server_runtime/api.rs` (`ApiBackend`), running `mj_controller::database::load_guardian_stats()` and `mj_core::guardian::discover_gpu_devices()` via `spawn_blocking` so the async runtime is never blocked.
- Register `.route("/guardian/stats", get(guardian_stats))` in `mj-server/src/server/api/routes.rs` and add the handler in `mj-server/src/server/api/`.
- Add `HttpDaemonClient::guardian_stats(&self) -> anyhow::Result<GuardianStatsResponse>` in `mj-client/src/http/setup.rs` (and delegate on `DaemonClient` in `mj-client/src/daemon.rs` if needed by `mj-cli`/`mj-tui`).

### Milestone 3: Shared Settings Schema + TUI and Web Settings Rendering

Update the shared settings model (`mj-client/src/settings/`):
- In `mj-client/src/settings/schema.rs`:
  - Update `["guardian"]` default value to include `gpu_device` and `container_permissions`.
  - Add labels: `["guardian", "gpu_device"] => "GPU device"`, `["guardian", "container_permissions"] => "Containerized sessions"`.
  - Add help text for both fields explaining what they do (noting `gpu_device` takes effect on next daemon start and blank uses default GPU 0; noting `container_permissions` applies to newly created containerized sessions and uses native guardian if any + Wolf on top when set to `guardian`).
  - Add static choices for `["guardian", "container_permissions"]`: `"yolo"` ("YOLO (no approvals)") and `"guardian"` ("Guardian (native + Wolf)").
  - Add dynamic choice handling for `["guardian", "gpu_device"]` reading transient `__guardian_gpus` from the draft (stripped on save in `draft.rs` alongside `__subagent_options`/`__reviewer_options`): when GPUs are present, offer `null` ("Default (GPU 0)") plus one option per discovered GPU (`0` -> `"GPU 0: <name>"`, etc.), preserving any configured value outside the discovered list; when no GPUs are present, treat `["guardian", "gpu_device"]` as an optional non-negative integer text field (`RowKind::Number` / `SettingsControl::Text { number: true, placeholder: "0 (default)" }`).
- In `mj-client/src/settings/edit.rs` and `page.rs` and `view.rs`: ensure setting/clearing `gpu_device` works cleanly for both Choice (`null` or integer `Value`) and Text (empty string -> `null`, non-negative integer <= `i32::MAX` -> integer `Value`, invalid -> clear validation error).
- In `mj-server/src/server/settings.rs`: populate `__guardian_gpus` on the draft from `state.subagent`'s discovered GPUs (or cached/blocking discovery) when rendering `/api/v1/settings*` so Web gets the GPU dropdown automatically when GPUs exist.

Render Guardian stats chart in **Web UI** (`web/`):
- In `web/src/api/types.ts`, add TypeScript interfaces `GuardianProviderStats`, `GuardianStats`, `GuardianGpuDevice`, and `GuardianStatsResponse`.
- In `web/src/api/client.ts`, add `getGuardianStats(): Promise<GuardianStatsResponse>` calling `GET /api/v1/guardian/stats`.
- Create a focused component `web/src/features/settings/GuardianStatsCard.tsx` rendered inside `SettingsView.tsx` whenever the active settings page path is `['guardian']`:
  - Fetches `getGuardianStats()` on mount / entering `['guardian']` (with a lightweight refresh button, loading state, and error notice if fetch fails).
  - Shows an overall header with total reviews, overall Local % vs Stage 2 %, and overall local classifier latency (`p50` and `avg` ms, or `—` if no scored calls yet).
  - Renders a legend (`Local (Wolf)` vs `Stage 2`) and one horizontal stacked bar row per non-empty provider (`stats.providers`):
    - Provider display name + total review count
    - Accessible stacked bar (two distinct colored segments proportional to `local_reviews / total_reviews` and `stage2_reviews / total_reviews`)
    - Explicit percentages for both segments (e.g., `Local 78% · Stage 2 22%`) and per-provider local latency (e.g., `p50 24 ms · avg 31 ms`).
  - When `stats.providers` is empty (`total_reviews === 0`), displays a concise empty state ("No Guardian reviews recorded yet.").
- Rebuild the embedded web bundle via `npm run build` in `web/` so `mj-server/src/web/dist/` stays in sync.

Render Guardian stats chart in **TUI** (`mj-tui` and `mj-cli`):
- Add `GuardianStats` state (`Option<GuardianStats>` / loading / error) and background fetch wiring when the TUI opens Settings or navigates onto the `["guardian"]` page (following the exact non-blocking background request/result pattern in `mj-cli/src/dashboard/io.rs` and `mj-tui/src/setup/events.rs`; never doing blocking I/O on the render loop).
- Also inject discovered `available_gpus` from the `GuardianStatsResponse` into the TUI settings draft (`__guardian_gpus`) so the TUI shows the GPU choice list when GPUs are detected and falls back to numeric input otherwise.
- In `mj-tui/src/setup/render.rs`, when rendering the `["guardian"]` page, render a clean "Local classifier stats" section below the Guardian settings rows (integrated cleanly into the page viewport/scrolling so narrow terminals remain scrollable and clean):
  - Summary line: total reviews, overall `Local XX% / Stage 2 YY%`, and overall local latency (`p50 XXms, avg YYms`).
  - Legend line showing the Local bar glyph/color (`█` in success/accent) and Stage 2 bar glyph/color (`▓` or `█` in secondary/warn; ASCII fallback `#` / `:` when ASCII mode is active).
  - One row per non-empty provider (`stats.providers`) with provider label, stacked horizontal bar proportional to Local vs Stage 2, explicit percentages for both (`Local XX% · Stage 2 YY%`), and local latency (`p50 XXms / avg YYms` or `—`).
  - Clean empty/loading state when no reviews exist yet or while loading.

## Concrete Steps

All Rust commands run from repository root `/home/jonathan/Projects/mjolnir/.mj/clones/8d81f8ad877d77cefe34936d9c6332ef` using `mbx cargo`. All Web commands run from `web/`.

1. Milestone 1 unit tests:
   `mbx cargo test -p mj-core guardian`
   `mbx cargo test -p mj-core target_runtime`
   `mbx cargo test -p mj-github-relevance guardian`
   `mbx cargo test -p mj-controller execution_policy`
2. Milestone 2 unit tests:
   `mbx cargo test -p mj-store guardian_stats`
   `mbx cargo test -p mj-store schema`
   `mbx cargo test -p mj-session-runtime guardian`
   `mbx cargo test -p mj-server guardian`
3. Milestone 3 tests & Web build:
   `mbx cargo test -p mj-client settings`
   `mbx cargo test -p mj-server settings`
   `mbx cargo test -p mj-tui setup`
   `mbx cargo test -p mj-tui golden`
   In `web/`: `npm run typecheck && npm test && npm run build`
4. Final checks:
   Verify `git status` and targeted test suites across all touched crates, then commit, call `request_review`, address findings, and push to `origin/master`.

## Validation and Acceptance

- **SQLite persistence & aggregation**: New unit tests in `mj-store` prove that migration 170 -> 171 creates `guardian_reviews` cleanly without breaking compatibility-floor invariants, records mixed Local and Stage 2 reviews across multiple harnesses with latencies, omits empty providers, computes exact percentages, counts, `avg_local_latency_ms`, and `p50_local_latency_ms`, and sorts providers deterministically.
- **Daemon recording**: New unit test in `mj-session-runtime` proves that `review_guardian_with_stage1` invokes the stats recorder on Stage 1 local allow (with latency), Stage 1 high score -> Stage 2 allow/deny (with Stage 1 latency), Stage 1 skip/overflow/unavailable -> Stage 2 (without Stage 1 latency), and ACP fallback, while NOT recording when `guardian.enabled == false`.
- **GPU selection**: Unit tests in `mj-core` prove `GuardianConfig.gpu_device` round-trips, omits when `None`, rejects out-of-range values, and parses `nvidia-smi` output cleanly; `mj-github-relevance` compiles and passes guardian classifier tests with `gpu_device: Option<u32>`.
- **Containerized Guardian preference**: Unit tests in `mj-core` and `mj-controller` prove that `container_permissions = PermissionMode::Yolo` keeps `ExecutionPolicy::Unconstrained` for containerized targets, `container_permissions = PermissionMode::Guardian` gives new containerized targets `ExecutionPolicy::ConfiguredApprovals` while preserving `LocalBare = Guardian`, `SshBare` per-target mode, and existing sessions' recorded policy.
- **Settings UI (Web + TUI)**:
  - Shared `mj-client::settings` tests prove `guardian.gpu_device` renders as choices when GPUs are discovered and numeric text input otherwise, and `guardian.container_permissions` toggles between `yolo` and `guardian`.
  - `mj-server` tests prove `GET /api/v1/guardian/stats` returns aggregated stats + GPUs and all `/api/v1/settings*` tests (including `viewer-settings-exchange.txt`) pass.
  - `mj-tui` rendering tests prove the Guardian settings page renders stacked bars by non-empty provider with Local % and Stage 2 % and local latency (in both Unicode and ASCII modes) and handles empty stats cleanly.
  - `web/` Vitest tests (`GuardianStatsCard` + `SettingsView`) prove the Guardian settings page fetches `/api/v1/guardian/stats`, renders stacked bars for non-empty providers only with Local %, Stage 2 %, and local latency, and `npm run typecheck && npm run build` succeeds cleanly.

## Idempotence and Recovery

Migration 171 uses `CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS` inside a single SQLite transaction, so reopening or re-migrating is idempotent and leaves older compatible binaries unaffected (`COMPATIBILITY_FLOOR` stays 169). All config additions are `#[serde(default)]` with default-skipping serialization, so existing `config.toml` files load without modification and rolling back never leaves unparseable defaults when untouched.

## Artifacts and Notes

Targeted test evidence across all modified crates and Web UI before review:

    - `mbx test -p brokk-mj-core -p brokk-mj-store -p brokk-mj-github-relevance -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon -p brokk-mj-server -p brokk-mj-client guardian`: core 23, store 1, github-relevance 8 (1 ignored), session-runtime 3, daemon 1, server 2 — all passed.
    - `mbx test -p brokk-mj-store revision_170_preferences_are_additive_and_survive_reopening`: 1 passed.
    - `mbx test -p brokk-mj-core an_apple_container_runtime_names_an_ssh_machine_and_survives_a_round_trip`: 1 passed.
    - `mbx test -p brokk-mj-controller registration_saves_the_initial_task_before_provisioning`: 1 passed.
    - `mbx test -p brokk-mj-client -p brokk-mj-server`: client 101 + 1 integration passed; server 306 passed (including 6 settings tests, GPU HTTP injection, and settings exchange golden).
    - `mbx test -p brokk-mj-tui setup`: 91 passed.
    - `TZ=UTC mbx test -p brokk-mj-tui golden`: 36 passed.
    - `mbx test -p brokk-mj-tui container_session_badge`: 1 passed.
    - `mbx test -p brokk-mjolnir dashboard`: 116 unit + 5 PTY integration tests passed.
    - `web/`: `npm run typecheck && npm test && npm run build`: passed (246 tests in 28 files; embedded bundle rebuilt in `mj-server/src/web/dist/`).
    - Round 1 review fixes validation: `mbx test -p brokk-mj-core guardian` (23 passed), `mbx test -p brokk-mj-session-runtime guardian` (4 passed), `mbx test -p brokk-mj-controller provisioning` (39 passed), `mbx test -p brokk-mj-controller resume` (55 passed).
    - Round 2 review fixes validation: `mbx test -p brokk-mj-core -p brokk-mj-store -p brokk-mj-github-relevance -p brokk-mj-session-runtime -p brokk-mj-daemon guardian` (core 22, store 2, relevance 8 + 1 ignored, session-runtime 4, daemon 1 — all passed), `mbx test -p brokk-mj-github-relevance discover_gpu` (1 passed).

## Interfaces and Dependencies

In `mj-core/src/config.rs`:

    pub struct GuardianConfig {
        pub enabled: bool,
        pub local_classifier: bool,
        pub use_gpu: bool,
        pub gpu_device: Option<u32>,
        pub container_permissions: PermissionMode,
    }

In `mj-core/src/guardian.rs`:

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(rename_all = "snake_case")]
    pub enum GuardianReviewStage {
        Local,
        Stage2,
    }

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(rename_all = "snake_case")]
    pub enum GuardianReviewOutcomeKind {
        Allow,
        Deny,
        AcpFallback,
        Error,
    }

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
    #[serde(rename_all = "snake_case")]
    pub enum GuardianStage1Status {
        Allow,
        EscalatedScore,
        Skipped,
        Overflow,
        Unavailable,
        Disabled,
    }

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    pub struct GuardianReviewRecord {
        pub created_at_ms: i64,
        pub harness: HarnessKind,
        pub stage: GuardianReviewStage,
        pub outcome: GuardianReviewOutcomeKind,
        pub stage1_status: GuardianStage1Status,
        pub stage1_elapsed_ms: Option<u64>,
    }

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    pub struct GuardianGpuDevice {
        pub index: u32,
        pub name: String,
    }

    #[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
    pub struct GuardianProviderStats {
        pub harness: String,
        pub display_name: String,
        pub total_reviews: u64,
        pub local_reviews: u64,
        pub stage2_reviews: u64,
        pub local_scored: u64,
        pub avg_local_latency_ms: Option<f64>,
        pub p50_local_latency_ms: Option<u64>,
    }

    #[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
    pub struct GuardianStats {
        pub providers: Vec<GuardianProviderStats>,
        pub total_reviews: u64,
        pub local_reviews: u64,
        pub stage2_reviews: u64,
        pub local_scored: u64,
        pub avg_local_latency_ms: Option<f64>,
        pub p50_local_latency_ms: Option<u64>,
    }

    #[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
    pub struct GuardianStatsResponse {
        pub stats: GuardianStats,
        pub available_gpus: Vec<GuardianGpuDevice>,
    }

In `mj-core/src/config/targets.rs`:

    impl TargetTemplate {
        pub const fn permission_mode_with(&self, container_permissions: PermissionMode) -> Option<PermissionMode>;
        pub const fn execution_policy_with(&self, container_permissions: PermissionMode) -> ExecutionPolicy;
    }

In `mj-core/src/state/target_runtime.rs`:

    impl TargetRuntimeSettings {
        pub fn from_template_with_guardian(template: &TargetTemplate, guardian: &GuardianConfig) -> Self;
    }

In `mj-github-relevance/src/guardian_classifier.rs`:

    impl GuardianClassifier {
        pub fn new(data_directory: PathBuf, use_gpu: bool, gpu_device: Option<u32>) -> Self;
    }

In `mj-client/src/http/setup.rs`:

    impl HttpDaemonClient {
        pub async fn guardian_stats(&self) -> anyhow::Result<mj_core::guardian::GuardianStatsResponse>;
    }
