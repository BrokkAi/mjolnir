# Harness-Scoped Model Choices and Catalog Identity

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan lives at `.agents/plans/harness-scoped-model-choices.md` and must be maintained in accordance with `.agents/PLANS.md` from the repository root.


## Purpose / Big Picture

Today, Mjolnir identifies every configured subagent, primary, oracle, reviewer, and brief-writer model by a bare model string without recording which agent harness runs it. When the daemon resolves a configured model, it concatenates the advertised model catalogs of every enabled profile across all harnesses into one flat list and collapses matching models into a single global identity. That causes two real failures in production. First, any harness whose display name happens to equal another harness's exact model ID hijacks resolution across the whole system: MiniMax Code (`mcode`) advertises `m:minimax:deepseek-flash:v:thinking` with display name `DeepSeek-Flash`, which beats DeepSeek (`dsh`)'s exact ID `deepseek-flash` alphabetically, making `dsh` unreachable for subagents and convincing the weekly quota reserve planner that subtle subagents have no pay-per-use fallback (reserving 99 percentage points of Kimi's weekly quota). Second, the same underlying weights hosted on different harnesses — such as `Opus` on Claude Code (`claude`) versus Antigravity (`antigravity`), or `DeepSeek-Flash` on DSH (`dsh`) versus MiniMax Code (`mcode`) — cannot be selected, configured, calibrated, or reserved separately, even though they have different effort lists, tool loops, quota pools, native Move continuity, and benchmark performance.

After this change, a configured model choice is a `(harness, model, effort)` triple while remaining backward compatible with existing configs and sessions whose `harness` is omitted. Every multi-profile picker, settings screen, review dialog, orphan/notice message, and `mj models` listing distinguishes choices by harness and displays the harness name beside the model (for example `deepseek-flash [DSH]` versus `m:minimax:deepseek-flash:v:thinking [MiniMax Code]`, and `opus [Claude Code]` versus `claude-opus-5-5 [Antigravity]`). Multiple accounts of the same harness (`claude`..`claude7`, `gemini`..`gemini3`) still pool and load-balance automatically under one choice, while different harnesses offering the same underlying model stay independent unless the user explicitly lists both. Effort pickers only list the efforts of the chosen harness, weekly reserve planning and empirical session-cost cells track each harness cleanly without cross-harness contamination, and exact model IDs always outrank display-name matches even for legacy unqualified entries.

Explicit scope boundary: user-facing historical USD spend totals (`mj usage` and Web Usage view in `go/internal/store/database_usage_report.go` and `web/src/features/usage/usageMath.ts`) remain grouped by priced model weights in this change; model selection, effort discovery, weekly reserves, empirical scheduler cost calibration, CLI, TUI, and Web pickers are all harness-scoped.

A user can observe this working end to end in three ways: running `mj models` in an isolated test instance with both `dsh` and `mcode` (or `claude` and `antigravity`) shows distinct harness-tagged rows; opening Settings -> Sub-agents or Code Review in the TUI or Web UI offers distinct `<model> [<Harness>]` options whose effort lists change per harness and save `{ harness = "...", model = "...", effort = "..." }` into `config.toml`; and the cross-role weekly reserve planner classifies `subtle` with `{ harness = "dsh", model = "deepseek-flash", effort = "max" }` (and even legacy unqualified `model = "deepseek-flash"`) alongside `mcode` as `Flexible` with zero Kimi reserve.


## Progress

- [x] (2026-12-14 16:04Z) Completed codebase reconnaissance covering `core`, `client`, `profilecatalog`, `accounts`, `store`, `server`, `daemon`, `worker`, `cli`, `tui`, and `web`.
- [x] (2026-12-14 16:25Z) Authored initial ExecPlan at `.agents/plans/harness-scoped-model-choices.md` and submitted to 3-oracle design review (`ask_oracle`).
- [x] (2026-12-14 16:48Z) Incorporated all 3 oracles' confirmed P1/P2 findings into this ExecPlan (worker launch stripping, config version 26, O(1) nullable `harness_kind` DDL with no backfill, dedicated `core.ModelOption` aggregate type, typed `HarnessKind` across store/API boundaries, requested-leg `ReviewerLegKey`, scoped `AdmissionOptions`, shared Settings row adapter + `brief_writer` merge unit, corrected `validateSubagentCategory`, and power-ranking alias search fix).
- [x] (2026-12-14 16:51Z) User resolved the P1-5 decision card (`harness_pinned_only`): UI pickers and Review Autoconfigure emit only harness-pinned choices, reversing `#1534` cross-harness balancing for newly UI-picked/autoconfigured single-slot roles while keeping legacy unqualified `config.toml`/CLI entries supported.
- [x] (2026-12-14 18:22Z) Milestone 1: Core types, config/protocol/schema epochs (26 / 134 / 201 floor 201 with O(1) nullable `session_turn_selections.harness_kind` snapshot), worker launch projection (rev-119 compatibility), 3-tier `model_catalog` precedence + grouped `ModelOption` projection, corrected `validateSubagentCategory`, `SubagentChoice.Equal`/`Clone`, and `ProfileCapabilitiesView` / `profilecatalog` scoped admission. Validated across `core`, `worker`, `workerlaunch`, `profilecatalog`, `store`, `daemon` protocol tests, and `sumcheck`.
- [x] (2026-12-14 20:06Z) Milestone 2: Server selection pre-filtering, `StartSessionRequest.Harness`, validated `?harness=` + `GET /api/v1/subagent-options`, prepared delegation & primary launch `ExpectedHarness` continuity, requested-leg `ReviewerLegKey` and historical demand fixes, harness-scoped `CellCostKey` / `HourlyRoleDemandBucket` / `RecentPlacement` / `power_ranking` alias lookup, and harness-pinned `review_autoconfigure` / `review_selection`. Validated across `store`, `core`, `accounts`, `profilecatalog`, `server`, `daemon`, `controller`, `vet`, `sumcheck`, and `gofmt`.
- [x] (2026-12-14 20:26Z) Milestone 3: Shared Settings row adapter (`settings_model_choice.go` + atomic `brief_writer` merge unit), CLI (`mj models`, `mj new`, `mj move`, `mj import`), TUI (`setup`, `review_settings`, `wizards`, `dashboard_sessions`, `palette`, goldens), Web UI (`types.ts`, `client.ts`, `SettingsView.tsx`, `NewSessionView.tsx`, Vite bundle), docs/skills, and Go + Web l10n catalogs. Validated across `client`, `tui`, `cli`, `server` settings exchange, Web `l10n`/`typecheck`/`vitest`/`build`, `l10ncheck`, `sumcheck`, and `gofmt`.
- [x] (2026-12-14 20:42Z) Milestone 4: Fixed all 3 Round-1 review P2s (selected harness preserved on `ResolvedReviewSettings` for reviewer/brief-writer child registration, terminal Auto Primary passing selected harness into `startCreateSessionInner`, and separating pre-upgrade unknown `bucket.Harness == nil` turns from exact harness exclusion/catalog scoping in `weekly_reserve.go`) plus 2 `golangci-lint` findings. All CI gates green (`golangci-lint`, Linux/macOS/Windows `go vet`, `sumcheck`, Go + Web `l10ncheck`, `gofmt`, `cmd/mj` upgrade/divergence tests, full package suites, Web vitest 463/463, Web E2E unit 7/7 + Playwright deterministic 35/35).
- [x] (2026-12-14 20:55Z) Round-2 review fix: Unified placement and candidate model identity canonicalization.
- [x] (2026-12-14 22:29Z) Round-3 check-in (`split_and_snapshot`): Split the 2-file exact-ID-beats-display-name fix onto `origin/master` in `.worktrees/model-id-precedence` (pushed cleanly at `153129d`); on this branch, resolved Seam 1 structurally (required `SelectedHarness` in constructor, pinned `[review].profile` harness, unified pre-discovery harness filtering, removed stray `ResumeSessionRequest.Harness`) and Seam 2 structurally (immutable turn-start `model_identity` snapshot from already-journaled config options via `core.SessionConfiguration.ModelIdentity` + rev-201 `session_turn_selections.model_identity`, deleting `buildHarnessModelCanonicalizer` and read-time catalog joins).
- [x] (2026-12-14 23:02Z) Merged `origin/master` (`153129d`), rebuilt Web bundle, and fixed Round-4 P1 (authoritative `HourlyRoleDemandBucket.ModelIdentity` bypassing live catalog re-resolution) and Round-5 P2s (unified snapshot-aware `ModelUsage` breakdown pricing across all 3 usage readers; direct `ProfileConfig` lookup for legacy pinned `[review].profile`).
- [x] (2026-12-14 23:25Z) Round-6 check-in (`fix_all_three_and_review`): Persisted optional `RequestedChoice` on `ResolvedReviewSettings` for lossless quota-Move reviewer leg recovery (plus `brief_writer` routing and unambiguous legacy fallback); unified canonical `model`/`effort` selector projection across `ConfigurationValues` and `projection_live.go` with custom `OptionID` invalidation tracking; shared one `categoryRequiresDelegationTools` predicate (`orchestrator` + `supervisor`) across discovery, placement, and filtering.


## Surprises & Discoveries

- Observation: `core.SubagentChoice` is the one configuration struct exempt from Mjolnir's #1557 forward-compatibility tolerance (`go/internal/core/config.go:902-934`), refusing any unknown JSON key everywhere it is decoded (config file, API `SubagentPolicy`/`SessionReview`, persisted SQLite JSON columns `sessions.subagents`, `sessions.review_json`, `sessions.oracle_choice`, `oracle_pool_members.choice_json`, `subagent_preference.policy`, `role_assignment_state.snapshot_json`, and Move selections).
  Evidence: `go/internal/core/config.go:906-907` explicitly requires bumping `client.ProtocolVersion` (133 -> 134); `go/internal/core/config.go:2213-2216,3125-3159` requires bumping `core.ConfigVersion` (25 -> 26) so older CLI processes do not misread or overwrite `config.toml`; and `go/internal/store/database_schema.go` rev 81/107 establish raising SQLite `schemaVersion` / `minimum_compatible_version` (200 floor 193 -> 201 floor 201).

- Observation: Oracle review revealed that `WorkerLaunchConfig.Subagents` (`go/internal/core/worker_launch.go:490`) DOES travel over the relay inside `RelayRequestRestartHarnessInPlace` (`go/internal/core/relay_protocol.go:2663`) and is decoded by existing rev-119 workers using `DisallowUnknownFields` + strict `SubagentChoice` decoding (`worker_launch.go:657-661`), even though `go/internal/worker/` never reads `.Straightforward` or `.Subtle` (verified via grep across `go/internal/worker/`).
  Evidence: `workerlaunch/worker_launch.go:1123-1138` computes `SubtleSubagents` and `OrchestratorsEnabled` from `policy.ForLaunch(...)`, and the worker only reads `SuppressesNative()` and `Mode`. Stripping `.Straightforward` and `.Subtle` from `launch.Subagents` right after deriving those booleans preserves 100% compatibility with running rev-119 workers with no relay protocol bump.

- Observation: `HarnessKind` has TWO string spellings across the codebase: TOML/JSON wire uses `UnmarshalText` (`open-code`, `go/internal/core/config_harness.go:75-88`), while SQLite `sessions.harness_kind` and `power_ranking` use `.ID()` (`opencode`, `config_harness.go:1258-1263`, `store/database_state_io.go:1238`), and `server/server_http_support.go:560-575` assigns query strings by reflection without calling `UnmarshalText`.
  Evidence: Any raw string comparison between store and config fails for OpenCode, and an unvalidated `?harness=bogus` query string would panic in `HarnessKind.DisplayName()`. Every internal type must use typed `core.HarnessKind`, converting only at explicit parse boundaries (`ParseHarnessKind` for store/power-ranking, `UnmarshalText` for config/JSON, validated helper for HTTP query/CLI).

- Observation: Backfilling `session_turn_selections.harness_kind` from `sessions.harness_kind` (or reading `COALESCE(s.harness_kind, sess.harness_kind)`) would fabricate false history for moved sessions because `sessions.harness_kind` is mutable (`store/database_worker_restart.go:123-135`), and would still leave ~40% of rows (deleted children) NULL while rewriting hundreds of thousands of rows in a startup write transaction.
  Evidence: Oracle inspection of `database_usage.go:61-81,1019-1028` and live store counts (~410k rows, ~40% without surviving `sessions` rows). O(1) nullable `ALTER TABLE session_turn_selections ADD COLUMN harness_kind TEXT` with zero backfill + snapshotting `harness_kind` on future inserts in `recordTurnSelectionAt` is fast and never fabricates history.

- Observation: `SessionConfigChoice` (`go/internal/core/acp.go:1451`) is shared by single-profile ACP catalogs (`ProfileConfig`), efforts, chat autocomplete, and shared slices in `ProfileConfig.RestrictedTo` (`core/worker_launch.go:1356-1378`). Adding an optional `Harness *HarnessKind` directly to `SessionConfigChoice` creates an invalid "tagged vs untagged" state and allows missed flatten sites to keep compiling.
  Evidence: All 3 oracles recommended a dedicated aggregate `core.ModelOption` (`{Harness HarnessKind, HarnessName string, SessionConfigChoice}`) used exclusively for merged multi-profile model lists (`SubagentOptions.Models`), plus a grouped `HarnessCatalog` resolver so the Go compiler catches every flatten site and Web receives `harness_name` without duplicating a 10-entry table in TypeScript.

- Observation: Keying `ReviewerLegMembership` by surviving candidate `(harness, model)` still misclassifies draws when an unqualified Flexible leg and a harness-pinned Protected leg share a harness and the paid peer is cooled, or when two legs on the same harness have different efforts (`weekly_reserve.go:1561-1581`).
  Evidence: Passing the configured reviewer choice (`*core.SubagentChoice`) through selection into `SchedulingContext` and keying `ReviewerLegMembership` by the requested `(harness, model, effort)` eliminates alias fan-out and candidate-sorting completely.

- Observation: `store/database_usage.go:1019-1130` aggregates empirical costs per completed session (not per turn), and records the harness's launch spelling (such as `opus` on Claude Code) while `server_api_subagents.go:701,1105` schedules resolved canonical identities (`claude-opus-5-5`).
  Evidence: Translating recorded launch models in `cellCostObservations` through the profile/harness catalog (matching how `hourlyRoleDemandBuckets` already uses `pricedModel`) aligns cell recording with scheduler lookup.

- Observation: `profilecatalog/profile_config.go:102-126` batches pinned `straightforward` and `subtle` overrides into a `map[string]bool` keyed by model string alone, which collides if straightforward pins `(claude, claude-opus-5-5)` and subtle pins `(antigravity, claude-opus-5-5)`.
  Evidence: `AdmissionOptions` must key requests and results by comparable `ModelSelectionKey{Harness, Model}` and filter profiles to matching harnesses before probing.

- Observation: `accounts/power_ranking.go:162-176,292-302,475-489` stops at the first model alias that has ANY entry before filtering by harness, allowing another harness's tagged row to mask a later exact harness match.
  Evidence: Verified directly in `power_ranking.go`. Fixing alias search to filter by harness across aliases is a small, high-value fix included in Milestone 2.

- Observation: `client/settings_edit.go:253-346` (`Stage` / `StageAll` / `ApplyValue`), `settings_page.go:410-444` (`TryRowKindOf`), `settings_view.go:617-628,793-825`, and `tui/setup_form.go:227,519-530` assume a setting path holds the exact value its control edits. Supporting a combined `{harness, model}` picker over scalar `harness` + `model` draft fields requires one shared row adapter called by all six sites, plus treating `review.brief_writer` (an object rather than an array) as one atomic conflict unit in `settings_save.go`.
  Evidence: Verified across `settings_edit.go`, `settings_page.go`, `settings_view.go`, `settings_save.go`, and `setup_form.go`.


## Decision Log

- Decision: Scope model choices by `core.HarnessKind` rather than `core.QuotaProvider` or profile ID, and display `HarnessKind.DisplayName()` as the badge (`<model> [<Harness>]`). `muse` and `muse-native` stay distinct.
  Rationale: `HarnessKind` pools peer accounts of the same harness (`claude`..`claude7`, `gemini`..`gemini3`) while cleanly separating distinct harnesses (`claude` vs `antigravity`, `dsh` vs `mcode`, `dsh` vs `opencode`). Unlike `QuotaProvider`, `HarnessKind` is a fixed static enum never subject to async placeholder states, and already aligns with `ReserveRoleChoice`, `PowerRankingEntry`, `PhysicalPool`, `CapabilitiesKey`, and native Move continuity. Confirmed by user: "if we're IDing by harness then that's what we should show."
  Date/Author: 2026-12-14 / Parent agent (confirmed by user).

- Decision: Represent harness as a structured optional field `Harness *core.HarnessKind` (`json:"harness,omitempty" toml:"harness,omitempty"`) on `SubagentChoice`, `BriefWriterConfig`, and `StartSessionRequest`, while using a separate aggregate `core.ModelOption` (`{Harness HarnessKind, HarnessName string, SessionConfigChoice}`) for `SubagentOptions.Models` and keeping `SessionConfigChoice` untouched.
  Rationale: Structured `harness` avoids parsing collisions with `:`/`/` in model IDs and keeps `Harness == nil` backward-compatible for existing configs, sessions, and CLI flags. Keeping `SessionConfigChoice` raw prevents cache/slice corruption and makes the Go compiler enforce grouped per-harness resolution at every multi-profile call site. Sending `harness_name` from Go avoids duplicating the 10-entry harness display table in TypeScript.
  Date/Author: 2026-12-14 / Parent agent (refined per 3-oracle review).

- Decision: Bump `core.ConfigVersion` (25 -> 26), daemon socket `client.ProtocolVersion` (133 -> 134), and SQLite `schemaVersion` / `minimum_compatible_version` (200 floor 193 -> 201 floor 201, `int64`), while keeping `RelayProtocolVersion` at 119 by stripping `.Straightforward`/`.Subtle` from `WorkerLaunchConfig.Subagents` at the worker launch builder.
  Rationale: Protects `config.toml`, daemon IPC, and SQLite from older strict `SubagentChoice` decoders, while allowing already-running rev-119 workers to accept in-place Moves and restarts without a relay bump because workers never read `.Straightforward`/`.Subtle`.
  Date/Author: 2026-12-14 / Parent agent (refined per 3-oracle review).

- Decision: Add `session_turn_selections.harness_kind TEXT` as an O(1) nullable DDL column in revision 201 with NO backfill `UPDATE` and NO read-time `COALESCE(..., sessions.harness_kind)`. Snapshot `harness_kind` from `sessions.harness_kind` in `recordTurnSelectionAt` for new turns; leave pre-upgrade rows unknown.
  Rationale: `sessions.harness_kind` is mutable across Moves and missing for deleted child sessions; backfilling fabricates wrong history and rewrites hundreds of thousands of rows at startup. Pre-upgrade weekly demand buckets smoothly fall back to `harnessByProfile[bucket.ProfileID]` only when the snapshotted profile is still present (never defaulting unknown profiles to Codex), while empirical `CellCostKey` only uses post-upgrade turns with known immutable harness (falling back to existing harness-aware benchmark priors when empty).
  Date/Author: 2026-12-14 / Parent agent (refined per 3-oracle review).

- Decision: Use a strict 3-tier precedence in `core.ModelID`: Tier 1a exact case-insensitive `choice.Value`, Tier 1b canonical identity `ChoiceModelID(choice) == NormalizeModel(wanted)`, Tier 2 case-insensitive `choice.Name`, Tier 3 `isClaudeFamily`, Tier 4 `NormalizeModel(wanted)`. Apply the sibling Value-before-Name precedence fix to `worker/acp_session_config.go:resolveSelectorValue`.
  Rationale: Splitting exact `Value` ahead of canonical identity prevents a synthetic moving-alias edge case (`sonnet[200k]` vs `anthropic/sonnet[200k]`) while still ensuring canonical identities beat colliding display names.
  Date/Author: 2026-12-14 / Parent agent (refined per Oracle 2).

- Decision: Key `CrossRoleReservePlan.ReviewerLegMembership` and `QuotaTelemetrySnapshot.ResolveCallerMembership` by the requested reviewer leg (`ReviewerLegKey{Harness, Model, Effort, HasEffort}`) passed through `SchedulingContext`, rather than inferring the leg from surviving candidates.
  Rationale: Survives cooled paid peers and same-harness distinct-effort reviewer legs where candidate tuples are identical, and deletes the fragile alias fan-out map and candidate-sorting logic.
  Date/Author: 2026-12-14 / Parent agent (refined per Oracles 2 & 3).

- Decision: Refine `validateSubagentCategory` static pool uniqueness: preserve legacy `ModelProvider` checks for `harness == nil` entries (and reject mixed `harness == nil` + `harness != nil` entries sharing `ModelProvider`), classify Antigravity via `ModelProvider` + `ModelMatchesScope` (leaving unknown opaque Antigravity models unconstrained rather than defaulting to Gemini; documenting Pro-only Argon separation), leave `ModelProvider == nil` models on `open-code`/`codex` unconstrained (preserving existing OpenRouter/custom configs), and key single-provider harnesses on `HarnessKind`. Keep duplicate reviewer slots allowed.
  Rationale: Fixes all four static-validation gaps caught by the oracles while allowing `Opus [Claude Code]` + `Opus [Antigravity]` and `DSF [DSH]` + `DSF [MiniMax Code]` in the same tier and still rejecting definite single-pool duplicates like `Opus [Claude Code]` + `Sonnet [Claude Code]`.
  Date/Author: 2026-12-14 / Parent agent (refined per 3-oracle review).

- Decision: Present `(harness, model)` in Settings (TUI and Web), TUI `ReviewSettingsDialog`, and Web `NewSessionView` as one combined `Model` dropdown (`<model> [<Harness DisplayName>]`) beside `Effort`, backed by one shared settings row adapter across `settings_schema.go`, `settings_page.go`, `settings_edit.go`, `settings_view.go`, `tui/setup_form.go`, and `tui/review_settings.go`, and treat `review.brief_writer` as one atomic conflict unit in `settings_save.go`.
  Rationale: Keeps the compact 2-column layout (stacking cleanly when narrow so badges are never truncated away), preserves Web's generic `ChoiceControl` with deterministic JSON key ordering, keeps `mj ui settings` working for both structured JSON and unambiguous bare strings, and prevents torn concurrent edits on `brief_writer`.
  Date/Author: 2026-12-14 / Parent agent (refined per 3-oracle review).

- Decision: Keep `OffersDraftedFamily` as a cross-harness billing-uncertainty check (resolving each profile in its own catalog) and drop the unproven native-harness tie-break preference in `Autoconfigure` (using deterministic `HarnessKindOrdinal` only as a final tie-breaker after full > subscription > profile count > version).
  Rationale: `OffersDraftedFamily` guards legacy upgrade billing uncertainty across harnesses; native-harness preference cannot distinguish opaque MiniMax variants from native DSH without an unproven family table.
  Date/Author: 2026-12-14 / Parent agent (refined per 3-oracle review).

- Decision: UI pickers (Settings, Code Review, New Session) and `Autoconfigure` always emit concrete harness-pinned choices (`harness_pinned_only`); do not add `[Any harness]` picker options.
  Rationale: User explicitly selected `harness_pinned_only` on the P1-5 decision card (2026-12-14). Multi-entry tiers (`primary`, `straightforward`, `subtle`, balanced `oracle`) still balance across Claude Code and Antigravity by listing both rows; each single-slot/run-all role (`review.reviewers[]` leg, `brief_writer`, pooled `oracle` slot) runs on one harness's peer accounts (reversing `#1534` / `b5d5f6e5c` for newly UI-picked/autoconfigured reviewer legs), while existing `config.toml` and bare CLI entries omitting `harness` remain backward-compatible. Keeps dropdowns clean and effort lists exact per harness.
  Date/Author: 2026-12-14 / User decision (`harness_pinned_only`).


## Outcomes & Retrospective

Completed full harness-scoped `(harness, model)` redesign across config (`ConfigVersion` 26), daemon IPC (`ProtocolVersion` 134), SQLite store (`schemaVersion` / floor 201 with O(1) nullable `session_turn_selections.harness_kind` snapshot), rev-119 worker launch compatibility (`ForWorkerLaunch()`), 3-tier `core.ModelID` precedence, aggregate `core.ModelOption` / `HarnessCatalog` projection, corrected per-pool `validateSubagentCategory`, scoped `ProfileCapabilitiesView` / `AdmissionOptions`, runtime selection/replay `ExpectedHarness` enforcement (subagents, oracles, HTTP/terminal Auto Primary, reviewers, and brief writers), requested-leg `ReviewerLegKey` and historical demand fixes, harness-scoped `CellCostKey` / `HourlyRoleDemandBucket` / `RecentPlacement` / `power_ranking` alias lookup, harness-pinned `Autoconfigure` (`harness_pinned_only`), shared Settings combined-choice row adapter + atomic `brief_writer` merge unit, CLI flags + `mj models` per-harness aggregation, TUI badges & narrow-width handling, Web `SettingsView` + `NewSessionView` (Auto Primary aggregate discovery + per-role abortable effort fetches), docs/skills, and Go + Web l10n catalogs.

All automated validation gates passed (Go package suites, `cmd/mj` upgrade/divergence tests, `golangci-lint` 0 issues, macOS/Windows `go vet`, `sumcheck`, Go + Web `l10ncheck`, Web vitest 463/463, `tests/e2e/web` unit 7/7 + deterministic Playwright 35/35). Remaining intentionally out of scope per plan: `mj usage` / Web Usage historical USD totals remain grouped by priced model weights (a separate follow-up can split spend reports by harness once post-upgrade `harness_kind` snapshots accumulate). Live build installation (`scripts/install.sh`) is not performed without explicit user authorization.


## Context and Orientation

Mjolnir is a Go workspace under `go/` (binaries `go/cmd/mj` and `go/cmd/mj-worker`) paired with a React/TypeScript web viewer under `web/` whose production bundle is embedded into `go/internal/server/data/web/dist`. The daemon (`mj daemon-run`, `go/internal/daemon` over `go/internal/controller`) is the control plane owning the SQLite database, config, profile capability catalog, HTTP API, quota telemetry, and weekly reserve planner; workers (`mj-worker`, `go/internal/worker`) are the data plane running each ACP harness process.

Key terms used throughout this plan:

- **Harness (`core.HarnessKind`)**: Which agent CLI/runtime Mjolnir runs, defined in `go/internal/core/config_harness.go:31-56`: `codex`, `claude`, `kimi`, `grok`, `muse`, `muse-native`, `open-code` (ID `opencode`), `dsh`, `antigravity`, `mcode`. Its user-facing product name is `HarnessKind.DisplayName()` (`config_harness.go:1266-1290`: Codex, Claude Code, Kimi Code, Grok Build, Muse Code, Muse Code (native), OpenCode, DSH, Antigravity, MiniMax Code). Note the two spellings: TOML/JSON wire uses `open-code` (`UnmarshalText`), whereas SQLite `sessions.harness_kind` and power ranking use `.ID()` (`opencode`, decoded via `ParseHarnessKind`).
- **Profile (`core.HarnessProfile`)**: A named account in `config.toml` under `[profiles.<id>]` with a `kind` (`HarnessKind`) and login home directory. Several profiles may share one harness (for example `claude`, `claude2`, `claude3`, or `gemini`, `gemini2`, `gemini3`).
- **Quota provider (`core.QuotaProvider`)**: The billing/quota vendor inferred for a profile (`Anthropic`, `OpenAI`, `Google`, `XAI`, `Moonshot`, `DeepSeek`, `Zai`, `Meta`, or `Other{Value}`), which may be placeholder/resolving for OpenCode/Codex/Muse and differs from model family on multi-vendor harnesses (Antigravity's `QuotaProvider()` is always `Google` even for its `claude,gpt` third-party pool).
- **Antigravity quota pools (`core.AntigravityQuotaPool`)**: Antigravity exposes up to three independent quota pools on one Google account (`config_harness.go:90-182`): `Gemini` (scope `gemini`), `Claude` ("Claude & GPT", scope `claude,gpt`), and `Argon` (scope `argon,g1-pro`, separate only on Pro plans), matched via case-insensitive substring rules in `core.ModelMatchesScope`.
- **Advertised ACP choice (`core.SessionConfigChoice`)**: One raw model or effort option reported by a single ACP harness (`go/internal/core/acp.go:1451-1455`), carrying `{Value, Name, Description}`. Stays raw and untagged across single-profile catalogs, efforts, caches, and chat pickers.
- **Aggregate model option (`core.ModelOption`)**: A new wrapper carrying required `Harness core.HarnessKind`, `HarnessName string`, and embedded `SessionConfigChoice` (flattened in JSON), used for multi-profile merged model lists (`SubagentOptions.Models`).
- **Model identity (`core.ChoiceModelID` / `core.ModelID`)**: Defined in `go/internal/core/model_catalog.go:74-147`. Maps a harness's advertised choice (such as Claude's moving alias `sonnet` with display name `Sonnet 5.5`) to its canonical identity (`claude-sonnet-5-5`) while preserving context hints (`[1m]`) and opaque IDs (`m:minimax:deepseek-flash:v:thinking`). `core.Offer` (`model_catalog.go:160-192`) maps a resolved identity back to a specific profile's launch `Value`.
- **Configured choice (`core.SubagentChoice`)**: Defined in `go/internal/core/config.go:908-934`. Used for every role list (`[subagents.primary]`, `[subagents.straightforward]`, `[subagents.subtle]`, `[subagents.oracle]`, `[review].reviewers`), per-session overrides (`SubagentPolicy`, `SessionReview`, `SessionRecord.OracleChoice`), pooled oracle dispatches (`oracle_pool_members.choice_json`), `subagent_preference.policy`, `role_assignment_state.snapshot_json`, and Move selections. `[review.brief_writer]` uses a sibling struct `core.BriefWriterConfig` (`config.go:256-269`) that converts to `*SubagentChoice` via `Choice()`.
- **Settings draft (`go/internal/client/settings_*.go`)**: An untyped `jsonvalue` mirror of `config.toml` edited by both TUI Settings (`go/internal/tui/setup*.go`) and Web Settings (`web/src/features/settings/SettingsView.tsx` via `go/internal/server/server_settings.go`). Discovered model/effort options are injected into hidden draft keys `_subagent_options` and `_reviewer_options` by `client.FillSubagentOptionsForView` and `client.FillReviewerOptionsForView` (`settings_discovery.go`).
- **Cross-role weekly reserve planner (`go/internal/accounts/weekly_reserve.go`)**: Classifies each role as `Flexible` (has an eligible pay-per-use fallback) or `Protected(pool set)` (subscription-only), then solves a two-stage LP allocating weekly quota reserves across physical account pools so flexible roles cannot starve subscription-only roles.
- **Cell cost observation (`store.CellCostKey`, `go/internal/store/database_usage.go:937-970`)**: Empirical completed-session API-USD mean computed from `session_turn_selections` + `session_turn_usage` for `(category, harness, model, effort)`, used by `accounts.ProfileScheduler` to weight candidate quota draws alongside `power_ranking`.

Relevant repository files by subsystem:

- Core config, choices, catalog, capabilities, and review autoconfigure: `go/internal/core/config.go`, `go/internal/core/config_loading.go`, `go/internal/core/config_harness.go`, `go/internal/core/acp.go`, `go/internal/core/model_catalog.go`, `go/internal/core/subagent.go`, `go/internal/core/profile_capabilities.go`, `go/internal/core/review_autoconfigure.go`, `go/internal/core/go.go`, `go/internal/core/state.go`, `go/internal/core/state_session_move.go`.
- Worker launch boundary and selector: `go/internal/workerlaunch/worker_launch.go`, `go/internal/core/worker_launch.go`, `go/internal/worker/acp_session_config.go`.
- Wire equality and client/settings layer: `go/internal/wiretypes/runtime_metadata_equal.go`, `go/internal/client/daemon.go`, `go/internal/client/http_setup.go`, `go/internal/client/settings_discovery.go`, `go/internal/client/settings_draft.go`, `go/internal/client/settings_edit.go`, `go/internal/client/settings_page.go`, `go/internal/client/settings_save.go`, `go/internal/client/settings_schema.go`, `go/internal/client/settings_view.go`.
- Discovery cache and admission: `go/internal/profilecatalog/profile_catalog.go`, `go/internal/profilecatalog/profile_config.go`.
- SQLite store: `go/internal/store/database.go`, `go/internal/store/database_schema.go`, `go/internal/store/database_usage.go`, `go/internal/store/database_delegation.go`, `go/internal/store/database_oracle_pool.go`, `go/internal/store/database_role_changes.go`.
- Quota, reserves, scheduling, power ranking, and review selection: `go/internal/accounts/weekly_reserve.go`, `go/internal/accounts/quota_telemetry.go`, `go/internal/accounts/profile_scheduler.go`, `go/internal/accounts/power_ranking.go`, `go/internal/accounts/review_selection.go`.
- Server, daemon, controller, sessiontypes: `go/internal/server/server_api_types.go`, `go/internal/server/server_api_routes.go`, `go/internal/server/server_api_config.go`, `go/internal/server/server_api_sessions.go`, `go/internal/server/server_api_subagents.go`, `go/internal/server/server_actions.go`, `go/internal/server/server_settings.go`, `go/internal/server/server_viewer_types.go`, `go/internal/daemon/daemon_create.go`, `go/internal/daemon/daemon_terminal_setup.go`, `go/internal/daemon/review_host_selection.go`, `go/internal/daemon/review_host_controller_environment.go`, `go/internal/daemon/server_runtime_api.go`, `go/internal/daemon/server_runtime_api_a1_execute.go`, `go/internal/daemon/server_runtime_api_oracle.go`, `go/internal/daemon/daemon_tests_daemon_protocol_test.go`, `go/internal/controller/controller.go`, `go/internal/controller/controller_subagents.go`, `go/internal/controller/controller_move_session_prepare.go`, `go/internal/sessiontypes/lib.go`, `go/internal/sessiontypes/viewer_move_recovery.go`.
- CLI, TUI, Web, Docs/Skills: `go/internal/cli/api_commands.go`, `go/internal/cli/main.go`, `go/internal/cli/import.go`, `go/internal/tui/setup_form.go`, `go/internal/tui/setup_render.go`, `go/internal/tui/review_settings.go`, `go/internal/tui/wizards.go`, `go/internal/tui/wizards_subagents.go`, `go/internal/tui/wizards_dashboard_begin.go`, `go/internal/tui/dashboard_sessions.go`, `go/internal/tui/palette.go`, `web/src/api/types.ts`, `web/src/api/client.ts`, `web/src/features/settings/SettingsView.tsx`, `web/src/features/new-session/NewSessionView.tsx`, `go/internal/core/assets/skills/mj/SKILL.md`, `go/internal/core/assets/skills/mj/references/configuration.md`, `docs/src/content/docs/{cli-reference,turn-review,profiles,api-reference}.md`.


## Plan of Work

The redesign is divided into four independently verifiable milestones. Every milestone keeps `go/scripts/go-dev build ./...` compiling and all affected tests green (shifting all signature consumers cleanly in the milestone that changes the signature).

### Milestone 1: Core Schema, Epochs, Worker Boundary, Per-Harness Catalog, and Scoped Admission

At the end of Milestone 1, `SubagentChoice` and `BriefWriterConfig` carry optional `Harness *HarnessKind`; `ConfigVersion` is 26, `client.ProtocolVersion` is 134, and SQLite `schemaVersion` / `minimum_compatible_version` is 201 (with O(1) nullable `session_turn_selections.harness_kind` and snapshot on new inserts); `WorkerLaunchConfig.Subagents` strips choices so rev-119 workers stay compatible; `core.ModelID` has strict 3-tier precedence; `core.ModelOption` and `core.HarnessCatalog` own multi-profile catalog merging; `validateSubagentCategory` uses the corrected per-pool rules; `ProfileCapabilitiesView` and `profilecatalog` scope discovery, `SelectedModels`, `Covers`, `OrphanedModelUses`, and `AdmissionOptions` by `(harness, model)`; and `worker.resolveSelectorValue` has Value-before-Name precedence.

In `go/internal/core/`:
1. `config_loading.go:26` and `config.go:2213-2216`: bump `ConfigVersion` from `25` to `26` and update the in-memory upgrade guard from `version <= 24` to `version <= 25` (plus version comment). In `config_loading.go:249-283`, note/handle removed-harness cleanup consistently for choices referencing a removed harness if any are added in future.
2. `config.go`:
   - Add `Harness *HarnessKind \`json:"harness,omitempty" toml:"harness,omitempty"\`` to `SubagentChoice` (line 908) and `BriefWriterConfig` (line 256).
   - Update `SubagentChoice.UnmarshalJSON` (lines 914-934) to allow `"harness"`, `"model"`, `"effort"` (still `deny_unknown_fields`, still requiring `"model"`). Improve `oneOrManyChoices` (lines 842-863) so a decode error from a table/list of `SubagentChoice` (such as an invalid `harness` variant) returns the underlying error rather than the generic `"did not match any variant"` message.
   - Export `SubagentChoice.Equal(other SubagentChoice) bool`, `SubagentChoice.Clone() SubagentChoice`, `HarnessEqual(left, right *HarnessKind) bool`, `CloneHarness(h *HarnessKind) *HarnessKind`, `FormatHarnessModelLabel(model string, harness *HarnessKind) string` (returning `model` when `harness == nil`, `fmt.Sprintf("%s [%s]", model, harness.DisplayName())` when non-nil), and `ParseHarnessFlag(text string) (HarnessKind, error)` (accepting both wire values like `open-code` and `.ID()` like `opencode` case-insensitively).
   - Update `BriefWriterConfig.Choice()` (line 264), `ApplyLegacyOverride` count-only expansion (line 667), `RoleAssignmentSnapshotFromConfig` (lines 4084-4090), and `DiffRoleAssignments` (lines 4140-4172) to preserve and display `Harness`.
   - Replace every hand-written choice equality/clone across `go/internal/` (`wiretypes/runtime_metadata_equal.go:218`, `tui/wizards.go:534`, `tui/review_settings.go:194-215`, `sessiontypes/viewer_move_recovery.go:316`, `tui/wizards_dashboard_begin.go:555`, `server/server_viewer_types.go:1434`, `controller/controller_move_session_prepare.go:768-783`) with `SubagentChoice.Equal` / `Clone`.
   - Update `validateSubagentCategory` (lines 865-900) and place the pool classifier helper beside `AntigravityQuotaPool` in `config_harness.go`:
     - Duplicate key: `(harnessKindOrEmpty, NormalizeModel(choice.Model), hasEffort, effort)`.
     - Non-oracle pool uniqueness:
       - If `choice.Harness == nil`: track `ModelProvider(choice.Model)` (as today) and reject if any earlier/later choice (qualified or unqualified) shares the same `ModelProvider(choice.Model)`.
       - If `choice.Harness != nil`:
         - `HarnessKindAntigravity`: if `ModelProvider` is Anthropic/OpenAI or `ModelMatchesScope(model, "claude,gpt")` -> `antigravity/claude` ("Antigravity (Claude & GPT)"); else if `ModelMatchesScope(model, "argon,g1-pro")` -> `antigravity/argon` ("Antigravity (Argon)"; Pro-only separate pool caveat documented); else if `ModelProvider` is Google or `ModelMatchesScope(model, "gemini")` -> `antigravity/gemini` ("Antigravity (Gemini)"); else unconstrained (opaque third-party models do not default to Gemini).
         - `HarnessKindOpenCode`, `HarnessKindCodex`: if `ModelProvider(choice.Model) != nil`, key on `(harness, provider)`; if `nil`, unconstrained (preserving existing OpenRouter/custom multi-model configs).
         - Single-provider harnesses (`claude`, `kimi`, `grok`, `muse`, `muse-native`, `dsh`, `mcode`): key on `string(*choice.Harness)` with label `choice.Harness.DisplayName()`.
   - Update `Config.SelectedModels(profileID string)` (lines 1262-1286): when `profileID != ""` and found in `c.Profiles`, include only choices where `choice.Harness == nil || *choice.Harness == profile.Kind`.
3. `model_catalog.go` and `subagent.go`:
   - Leave `SessionConfigChoice` (`acp.go:1451`) completely unchanged.
   - Define `ModelOption{Harness HarnessKind, HarnessName string, SessionConfigChoice}` (with custom `MarshalJSON`/`UnmarshalJSON` or embedded struct so `value`, `name`, `description` flatten beside `harness` and `harness_name`) and `HarnessCatalog{Harness HarnessKind, Models []SessionConfigChoice}`.
   - Update `ModelID(choices []SessionConfigChoice, wanted string) string` to strict tiers:
     1. Exact case-insensitive `choice.Value` match (`ModelVersionCmp` tie-break).
     2. Canonical identity match `ChoiceModelID(choice) == NormalizeModel(wanted)` (`ModelVersionCmp` tie-break).
     3. Case-insensitive `choice.Name` match (`ModelVersionCmp` tie-break).
     4. Existing `isClaudeFamily` fallback.
     5. `NormalizeModel(wanted)`.
   - Add `ResolveHarnessModelID(catalogs []HarnessCatalog, harness *HarnessKind, wanted string) string` (flattening only catalogs matching `harness`, or all catalogs when `harness == nil`, then calling `ModelID`) and `MergeHarnessChoices(catalogs []HarnessCatalog) []ModelOption` (grouping by `Harness` in first-seen order, running `MergedChoices` within each harness group, and emitting `ModelOption{Harness: kind, HarnessName: kind.DisplayName(), SessionConfigChoice: choice}`).
   - Change `SubagentOptions.Models` (`subagent.go:361`) from `[]SessionConfigChoice` to `[]ModelOption` (and update all consumers across `core`, `client`, `profilecatalog`, `server`, `tui` in the same buildable step or update callers cleanly alongside).
   - Update `SubagentOptions.Validate(choice *SubagentChoice)` (`subagent.go:382-400`): when `choice.Harness != nil`, filter `o.Models` strictly to `m.Harness == *choice.Harness` (never falling back to untagged entries!) before calling `ModelCatalogResolve` on their embedded `SessionConfigChoice`s; format errors with `FormatHarnessModelLabel`.
4. `profile_capabilities.go`:
   - Replace unscoped `ModelID`/`Options`/`EffortBlockers` with harness-scoped signatures (migrating all callers in `core`, `client`, `tui`, `server`, `daemon` together so the compiler checks every site):
     - `Catalogs(harness *HarnessKind) []HarnessCatalog`
     - `ModelID(harness *HarnessKind, wanted string) string`
     - `Options(harness *HarnessKind, model *string) *SubagentOptions`: distinguish "no enabled profile matches `harness`" (known empty `&SubagentOptions{}`) from "matching profiles are still pending discovery" (`nil`) so Settings does not poll indefinitely. When `model == nil`, collect models across enabled ready profiles (scoped to `harness` if non-nil) via `MergeHarnessChoices`; when `model != nil`, resolve `identity` over matching harness catalogs and merge efforts strictly from matching profiles offering `identity`.
     - `EffortBlockers(harness *HarnessKind, model string) []DiscoveryBlocker`: check only enabled profiles matching `harness`.
   - Fix `OrphanedModelUses` (`profile_capabilities.go:278-462`):
     - Add `Harness *HarnessKind` to `OrphanedModelUse`, include harness in dedup key and `selection()` label.
     - Detect a same-ID profile `Kind` replacement as removal of the old harness (`changed` set must include profiles whose `Kind` changed even with identical allow-lists, and must not run the restriction-only recheck at line 439 for a `Kind` replacement).
     - Carry `Kind` even on missing/pending entries, and scope pending checks to profiles matching `use.Harness` so a pending Antigravity profile cannot suppress an orphan warning when Claude is disabled.
5. `profilecatalog/profile_config.go` and `profilecatalog/profile_catalog.go`:
   - Introduce comparable `ModelSelectionKey{Harness core.HarnessKind, Model string}` (where `""` = wildcard).
   - Update `SubagentOptionsWith`, `OptionsFor`, and `AdmissionOptions` to accept/key by `ModelSelectionKey`: filter candidate profiles to the union of requested harnesses BEFORE probing (so an unrelated failing profile never blocks admission), share default catalog probes across keys, resolve `ModelID` strictly within the key's harness, and validate each pinned choice in `ValidateSessionSubagentPolicy` against its OWN `ModelSelectionKey` options (so straightforward `(claude, X)` and subtle `(antigravity, X)` never collide or accept each other's efforts).
6. Worker launch compatibility (`go/internal/workerlaunch/worker_launch.go:1119-1139`):
   - Add `SubagentPolicy.ForWorkerLaunch() SubagentPolicy` in `go/internal/core/subagent.go` returning a copy with `Straightforward: nil` and `Subtle: nil` (preserving `Mode` and `Orchestrators`).
   - In `workerlaunch/worker_launch.go`, compute `launch.SubtleSubagents` and `launch.OrchestratorsEnabled` from `policy.ForLaunch(profile.Kind, subagentView)` first, then set `launch.Subagents = launch.Subagents.ForWorkerLaunch()`. Keep `RelayProtocolVersion = 119`.
   - Add a frozen rev-119 strict-decoder test confirming both initial launch config and `RelayRequestRestartHarnessInPlace` built from harness-qualified `SubagentPolicy` decode cleanly on an old worker.
7. `worker/acp_session_config.go:226-246`:
   - In `resolveSelectorValue`, keep exact-case `SelectContains` first, then run a case-insensitive `choice.Value` loop before a case-insensitive `choice.Name` loop. (Land as its own focused commit or cleanly separated in Milestone 1.)
8. Epochs & SQLite migration (`client/daemon.go`, `store/database.go`, `store/database_schema.go`, `store/database_usage.go`, `daemon/daemon_tests_daemon_protocol_test.go`):
   - Bump `client.ProtocolVersion` to `134` (`HarnessScopedChoicesProtocol = FailureCodeProtocol + 1`), add Version 134 comment and transcript entry in `daemon_tests_daemon_protocol_test.go`.
   - Add `const harnessScopedChoicesRevision int64 = acceptedCommandsRevision + 1` (201) in `store/database.go` and set `schemaVersion = harnessScopedChoicesRevision`.
   - Add breaking revision 201 in `store/database_schema.go`: inside `BeginWith(TransactionImmediate)`, guard with `tableHasColumn(tx, "session_turn_selections", "harness_kind")` before `ALTER TABLE session_turn_selections ADD COLUMN harness_kind TEXT` (O(1) DDL, ZERO backfill `UPDATE`), update `minimum_compatible_version = 201`, insert ledger row 201, set `PRAGMA user_version = 201`. Update `minimumCompatibleVersion` in `store/database_schema_test.go:31-34`.
   - Update `recordTurnSelectionAt` (`store/database_usage.go:66-81`) to snapshot `(SELECT harness_kind FROM sessions WHERE session_id=?1)` into `session_turn_selections.harness_kind` alongside `profile`.

Milestone 1 proof: `go/scripts/go-dev build ./...` and `go/scripts/go-dev test ./internal/core ./internal/store ./internal/worker ./internal/workerlaunch ./internal/profilecatalog -count=1` pass, including new regressions for 3-tier `ModelID` precedence, `MergeHarnessChoices`, `validateSubagentCategory` matrix, `OrphanedModelUses` with `Kind` replacement and unrelated pending profiles, two-harness `AdmissionOptions` collision, frozen rev-119 worker launch decode, and rev 200->201 migration (including moved-session history preservation and rev-200 refusal).

### Milestone 2: Runtime Selection, Weekly Reserves, Empirical Telemetry, Power Ranking, and Review Autoconfigure

At the end of Milestone 2, every runtime selection path, delegation replay, weekly reserve plan, reviewer leg lookup, empirical cell cost, power-ranking alias search, and review autoconfigure operate natively on typed `core.HarnessKind`.

In `go/internal/server/`, `go/internal/daemon/`, `go/internal/controller/`, `go/internal/sessiontypes/`, `go/internal/store/database_delegation.go`:
1. `StartSessionRequest` (`server_api_types.go:220-286`): add `Harness *core.HarnessKind \`json:"harness,omitempty"\``. Validate server-side in `server_api_sessions.go:330-390` that `Harness` conflicts with `ProfileID` and requires `Model`.
2. Dedicated `subagentOptionsQuery` (`server_api_routes.go`, `server_api_config.go:78-104`) and `client.SubagentOptionsRequest` (`client/http_setup.go:117-129`, `client/daemon.go:2624`): parse `?harness=` explicitly (accepting wire value / `ID()` or rejecting unknown values with HTTP 400; do NOT add `harness` to single-profile `profileConfigQuery`).
3. `server_api_subagents.go`:
   - In `resolveChoicesSelection` (`:632-715`) and `resolveModelProfileSelectionFrom` (`:1015-1155`): filter `offered` candidates by `choice.Harness` AND placement constraints (`SupportsDelegationTools` for orchestrators!) BEFORE computing `core.ModelID`, and resolve `ModelID` strictly within that filtered candidate set's catalogs. Carry `SelectedHarness core.HarnessKind` on `SubagentSelection`.
   - In reviewer fast path and streaming retry (`server_api_subagents.go:893-952`, `daemon/server_runtime_api.go:5716-5761,5871-5883`, `profilecatalog/profile_catalog.go:2137-2155`): filter candidate profiles by `choice.Harness` BEFORE starting slow probes, BEFORE `ModelID`, and BEFORE stopping the streaming retry; carry the full `*core.SubagentChoice` through retries.
   - Update `tui/dashboard_sessions.go:1669-1722` (`predictedAutoPrimaryProfile`) to filter candidates by `choice.Harness` and resolve `ModelID` per choice.
4. Preserve selected harness through delegation replay (`store/database_delegation.go:121-164`, `daemon/server_runtime_api_a1_execute.go:346-376`, `daemon/daemon_create.go:336-373`, `daemon/server_runtime_api_oracle.go:93-145`, `sessiontypes/lib.go:220-246`, `controller/controller_subagents.go:241-246`): add optional `ExpectedHarness *core.HarnessKind` (`omitempty`) to prepared delegation payload and registration request; if a profile's kind changed between selection and registration, fail cleanly rather than launching on the wrong harness.

In `go/internal/store/database_usage.go` and `go/internal/accounts/`:
1. `store.CellCostKey` (`database_usage.go:937-970`): add `Harness core.HarnessKind` (typed comparable value, `""` = absent/legacy; update `Compare`). Update `cellCostObservations` (`database_usage.go:1019-1135`) to read `harness_kind` from `session_turn_selections` (parsed via `core.ParseHarnessKind` — NEVER `COALESCE` against mutable `sessions.harness_kind`), reject sessions with mixed or unknown harnesses from harness-tagged cells, and translate recorded launch models via an injected `canonicalModel func(harness core.HarnessKind, profileID *string, model string) string` (matching `ScheduledCandidate.Model` so Claude `opus` launches join `claude-opus-5-5` draws!).
2. `QuotaTelemetrySnapshot.CellCostObservation` (`quota_telemetry.go:349-385`) and `profile_scheduler.go:963-988,1283`: take `harness core.HarnessKind`, look up the harness-tagged cell (both exact-effort and all-effort branches), and when missing let the scheduler's existing harness-aware `power_ranking`/category prior apply (no cross-harness fallback or double-counting in `seenCell`). Include `candidate.Harness` in `seenCell`. Update `RecentPlacement` (`quota_telemetry.go:139-144,1872-1879,2332-2337`, `database_usage.go:1178-1195`) and `LogCellCostEstimates` (`quota_telemetry.go:2492-2525`) to preserve and print harness.
3. `store.HourlyRoleDemandBucket` & `hourlyDemandKey` (`database_usage.go:1235-1345`): add typed `Harness core.HarnessKind` (non-pointer comparable field on `hourlyDemandKey`, optional `*core.HarnessKind` on emitted bucket; also retain `Effort` if needed for reviewer leg attribution), read strictly from `session_turn_selections.harness_kind` via `core.ParseHarnessKind` (no `COALESCE` against `sessions.harness_kind`!).
4. `accounts/power_ranking.go:162-176,292-302,475-489`: fix alias search in both `Snapshot.Lookup` and `Store.Lookup` so searching aliases checks `entriesForHarness` across all aliases (preferring any harness-tagged match over untagged, never letting an unrelated harness's row on an earlier alias hide a later exact harness hit).
5. `accounts/weekly_reserve.go` and `accounts/quota_telemetry.go`:
   - `reserveRoles(config)` (`quota_telemetry.go:1342-1374`): copy `choice.Harness` into `ReserveRoleChoice.Harness` (or simplify directly around `core.SubagentChoice` where identical).
   - `resolveRole` (`weekly_reserve.go:1669-1761`): resolve each choice's `ModelID` strictly over catalogs from profiles satisfying `choiceMatchesHarness` and `harnessAllowed`. Record whether the choice had an explicit requested harness separately from the inferred `targetHarness` used for benchmark scaling.
   - Replace `CrossRoleReservePlan.ReviewerLegMembership` key with comparable `ReviewerLegKey{Harness core.HarnessKind, Model string, Effort string, HasEffort bool}` (trimmed model, `""` = wildcard). Delete the candidate-alias fan-out at `weekly_reserve.go:1891-1900`.
   - Thread the requested reviewer choice (`*core.SubagentChoice`) through `daemon/review_host_selection.go` -> `server_api_subagents.go` -> `accounts.SchedulingContext` -> `QuotaTelemetrySnapshot.ResolveCallerMembership` (`quota_telemetry.go:272-311`). Match exact `ReviewerLegKey` first, then normalized model match within matching harness/effort, with explicit safe fallback for ad-hoc per-session reviewer overrides not present in global config (never inheriting protection from an unrelated pinned leg!).
   - Fix historical demand attribution in `BuildCrossRoleReservePlan` (`weekly_reserve.go:1969,2016-2121`):
     - Determine bucket harness from `bucket.Harness` when non-nil; only when nil (pre-upgrade row), fall back to `harnessByProfile[bucket.ProfileID]` if that profile exists; if still unknown, keep unknown (`hasHarness = false`) rather than defaulting to Codex!
     - Scope pinned-session `ModelID` to `profile.Harness` and bucket `ModelID` to the bucket's harness.
     - In reviewer attribution, fix BOTH bypasses (`len(reviewerLegs) == 1` at line 2064 and zero-match catch-all at line 2112): never attribute a turn with a known harness that positively mismatches a harness-pinned leg.
     - In `benchmarkScale` (`weekly_reserve.go:1778-1780`), return `1.0` early only when `target.harness == sourceHarness` AND `UsagePricingNormalizeModel(target.model) == UsagePricingNormalizeModel(*sourceModel)`.
     - In `quota_telemetry.go:1477-1483` empirical budget calibration, exclude positive harness mismatches on reused profile IDs.
6. `core/review_autoconfigure.go`, `accounts/review_selection.go`, `daemon/server_runtime_api.go:5800-5824`, `server/server_settings.go:819-943`:
   - Add `Harness core.HarnessKind` to `AutoconfigureProfileModels` and `AutoconfigureModelOffer` (no redundant duplicate on embedded choice) and `EffortAdjustment`.
   - Deduplicate `ModelOffers` by `(Harness, Identity)` and run `MergedChoices` per harness group (avoiding positional zip hazards).
   - Keep `OffersDraftedFamily` as a cross-harness billing-uncertainty guard (resolving each profile in its own catalog).
   - Key effort knowledge, warming probes, and draft hydration by `(Harness, Model)`. Emit `SubagentChoice` with explicit `Harness` (or per user decision card for P1-5); tie-break equal offers deterministically by `HarnessKindOrdinal` (no unproven native-harness table).

Milestone 2 proof: `go/scripts/go-dev test ./internal/accounts ./internal/server ./internal/daemon ./internal/controller -count=1` passes, including new regressions for: live `dsh` + `mcode` `DeepSeek-Flash` collision (both pinned and unqualified, asserting both `RoleMembership["subtle"].Protected == false` AND 0% Kimi reserve), cooled-peer + distinct-effort reviewer leg `ResolveCallerMembership`, singleton/catch-all mismatched-harness demand non-attribution, `opus` launch -> `claude-opus-5-5` cell cost join, power-ranking cross-alias harness lookup, and prepared-delegation profile-kind-swap refusal.

### Milestone 3: Settings Engine, CLI, TUI, Web UI, Docs/Skills, and Localization

At the end of Milestone 3, every user-facing surface displays `<model> [<Harness DisplayName>]` and reads/writes `{harness, model, effort}` cleanly.

In `go/internal/client/settings_*.go`:
1. Create one cohesive combined-selection row adapter (e.g., in `go/internal/client/settings_model_choice.go`) owning ALL six projection operations for `subagents.<task>.<index>`, `review.reviewers.<index>`, and `review.brief_writer`:
   - Canonical `{harness, model}` `jsonvalue.Object` constructor (always emitting `harness` before `model`, omitting `harness` when empty/nil, returning `""` when model is empty) so Go `wiretypes.SettingsEqual` and Web `JSON.stringify` always match identically.
   - `ReadModelSelection(draft, rowPath) any`: returns canonical `{harness, model}` object (or bare string when legacy `harness == nil`, or `""` when blank).
   - `WriteModelSelection(draft, rowPath, incoming) (changed bool, err error)`: compares old vs proposed `(harness, model)` BEFORE mutating; writes scalar `harness` and `model` fields on the row object; clears `effort` (and review legacy state) ONLY when `(harness, model)` semantically changed! Bare string input maps to unambiguous single matching offered choice when present, or unqualified `harness = nil` when explicit/wildcard; empty string clears both.
   - `ModelSelectionChoices(draft, rowPath) []any`: builds offered choices from `_subagent_options` / `_reviewer_options` using the same constructor, inserting the current offline/legacy value if absent, invoked BEFORE `TryRowKindOf` so an offline pinned choice stays `RowKindChoices` and never degrades to a text field.
   - `FormatModelSelectionLabel(loc, value) string`: renders `core.FormatHarnessModelLabel(model, &harness)` for `{harness, model}`, `"Select a model"` for `""`, and bare `model` for legacy unqualified strings.
   - `ParseStagedModelSelection(draft, rowPath, value) (any, error)`: used by `Stage` independent of offered-choice count (0, 1, or many), validating `{harness, model}` objects (rejecting unknown harness) and allowing bare model strings when unambiguous or wildcard. In `StageAll`, invalidate stale row effort options when a preceding edit changes `(harness, model)`.
2. Wire the adapter into `settings_page.go` (`HiddenKey` hiding `harness` on subagent/reviewer/brief_writer rows; `TryRowKindOf`), `settings_schema.go` (default row `{"harness": nil, "model": "", "effort": nil}`, `Choices`, `ChoiceLabel`, `OptionLabel`, updated subagents help text `one per quota pool`), `settings_edit.go` (`ApplyValue`, `Stage`, `StageAll`), `settings_view.go` (`row`, `Apply`), and `settings_discovery.go` (`FillSubagentOptionsForView` and `FillReviewerOptionsForView` passing `(entryHarness, entryModel)` to `view.Options`).
3. In `settings_save.go`: treat `review.brief_writer` as one atomic merge/conflict unit (just like array-valued `subagents.*` and `review.reviewers`) so concurrent edits to `harness` and `model`/`effort` cannot synthesize a torn pair.

In `go/internal/tui/`:
1. `setup_form.go` and `setup_render.go`: replace direct draft reads and bare-string insertion with the shared `client` row adapter (`ReadModelSelection`, `ModelSelectionChoices`). Ensure narrow widths (`60` cols) fall back to the existing stacked layout when inline `modelWidth` cannot fit the `[Harness]` badge cleanly.
2. `review_settings.go`: introduce a typed `reviewModelChoice{harness *core.HarnessKind, model string, label string}` slice for each reviewer combo so inserting an offline current entry at index 0 never shifts indices into `d.models` or commits a display label as a model string. Refresh per-reviewer efforts and `knownEfforts` with `(reviewer.Harness, reviewer.Model)`, validate save snapshots with scoped resolution, and preserve `BriefWriter` untouched.
3. `wizards_subagents.go:155-190` (`policies()`) and `palette.go:231-252` (`paletteSessionFacts`): format subagent override choices with `core.FormatHarnessModelLabel(choice.Model, choice.Harness)`.

In `go/internal/cli/`:
1. `api_commands.go` (`mj models`, `renderModelsAggregate` lines 4141-4203): group by `(harness, ChoiceModelID)` using the shared per-harness catalog projection (`core.MergeHarnessChoices`) rather than `NormalizeModel(value)`, deduplicating profile IDs per `(harness, identity)`. Output `harness` (wire string) and `harness_name` (`DisplayName()`) in JSON, and `<value> [<Harness>]  <name>: <profiles>` in text.
2. `api_commands.go` (`mj new`), `main.go` (`mj move`), and `import.go` (`mj import`):
   - Add `--harness` on `mj new` (requiring `--model`, conflicting with `--profile`) and `--subagent-{straightforward,subtle,oracle}-harness` on `mj new` and `mj move` (each requiring its companion model flag), parsed via `core.ParseHarnessFlag`.
   - Update `sessionReview` (`api_commands.go:1617-1657`) to accept `--reviewer [HARNESS:]MODEL[:EFFORT]` with leading `:` escape (`:claude:private` -> literal model `claude:private`, `harness = nil`): peel trailing `:EFFORT` (or trailing `:` escape) first, then if leading `:` is present strip it as literal escape, else peel leading `<harness>:` when the first segment matches `core.ParseHarnessFlag` and the remainder is non-empty.

In `web/`:
1. `web/src/api/types.ts`: add optional `harness?: string` to `SubagentChoice` (line 73), and optional `harness?: string` + `harness_name?: string` to `SessionConfigChoice` / `ModelOption` (line 893). Use server-sent `harness_name` everywhere rather than duplicating a 10-entry harness table in TypeScript.
2. `web/src/api/client.ts`: add optional `harness?: string` to `getSubagentOptions` query parameters (`?harness=...`).
3. `web/src/features/new-session/NewSessionView.tsx`:
   - Enable aggregate subagent options discovery even when Auto Primary (`profileId == ""`) is chosen (passing a daemon-supported aggregate endpoint or empty/wildcard profile handling rather than skipping discovery).
   - Store straightforward and subtle selections as `{ harness?: string; model: string }` (encoded as canonical JSON `<select>` values), rendering each option using consistent `<value> [<harness_name>]` (matching Settings and TUI, or `name` if unified — keep Settings and NewSessionView consistent using `<value> [<harness_name>]` for clear alignment with config/CLI!).
   - Label the blank option as the global configured task default rather than `"Profile default"`.
   - Fetch per-role efforts separately via `getSubagentOptions(..., { model, harness })` keyed/aborted by `(profileId, delegationMode, task, harness, model)` so fast alternating switches never leak stale efforts, clearing effort immediately on selection change and suppressing stale hidden overrides.
   - Include `harness` in emitted `SubagentPolicy` choices.
4. `web/src/features/settings/SettingsView.tsx`: verify generic `ChoiceControl` works cleanly with canonical `{harness, model}` choice values, extend Vitest tests (`SettingsView.test.tsx`, `new-session.test.tsx`), update l10n catalogs (`go -C go/scripts/l10ncheck run . -update ../..` and `npm --prefix web run l10n -- --update`), and rebuild `go/internal/server/data/web/dist`.

In docs & skills:
- Update `go/internal/core/assets/skills/mj/SKILL.md`, `go/internal/core/assets/skills/mj/references/configuration.md`, and `docs/src/content/docs/{cli-reference,turn-review,profiles,api-reference}.md` for `harness` on `[[subagents.*]]` / `[review].reviewers` / `[review.brief_writer]`, CLI flags, `mj ui settings` combined model JSON syntax, and `mj models` output.

### Milestone 4: Full Verification, Code Review, and Push

Run full formatting, linting, cross-OS vet (`darwin`, `windows`), `sumcheck`, `l10ncheck` (Go + Web), targeted + affected package Go suites, `go/cmd/mj` upgrade/divergence tests (`TestDaemonSurvivesCompatibleMigrationThenExitsOnAnIncompatibleOne`, `TestAutomaticUpgradeWaitsForWorkThenMigratesWithoutAnotherInvocation`, `TestADifferentSameVersionBuildCannotReplaceAnIncompatibleStoreOwner`), Web typecheck/vitest/build, and Playwright deterministic E2E (`tests/e2e/web`). Commit logically, run `request_review`, fix any legitimate findings, re-verify, and push to `origin/master`. Do not run `scripts/install.sh` without user authorization.


## Concrete Steps

All commands run from the repository root `/home/jonathan/Projects/mjolnir/.mj/clones/de316ed86d53ba89fbbe10daf8c4549f`. Run `go test` outside the restricted sandbox per `AGENTS.md`.

1. Milestone 1 validation:

       go/scripts/go-dev build ./...
       go/scripts/go-dev test ./internal/core ./internal/store ./internal/worker ./internal/workerlaunch ./internal/profilecatalog -count=1

2. Milestone 2 validation:

       go/scripts/go-dev build ./...
       go/scripts/go-dev test ./internal/accounts ./internal/server ./internal/daemon ./internal/controller -count=1

3. Milestone 3 validation (l10n, Web, CLI/Client/TUI + goldens):

       go -C go/scripts/l10ncheck run . -update ../..
       npm --prefix web run l10n -- --update
       npm --prefix web run typecheck
       npm --prefix web run test
       npm --prefix web run l10n
       npm --prefix web run build
       TZ=UTC go/scripts/go-dev test ./internal/client ./internal/cli ./internal/tui -count=1

4. Milestone 4 final gates:

       gofmt -l go/
       go/scripts/sumcheck
       (cd go && golangci-lint run ./...)
       (cd go && GOOS=darwin go vet ./...)
       (cd go && GOOS=windows go vet ./...)
       go -C go/scripts/l10ncheck run . ../..
       go/scripts/go-dev test ./cmd/mj -run 'TestDaemonSurvivesCompatibleMigration|TestAutomaticUpgradeWaitsForWork|TestADifferentSameVersionBuildCannotReplaceAnIncompatibleStoreOwner' -count=1
       (cd tests/e2e/web && node --test *.unit.test.mjs && npx playwright test --project deterministic)


## Validation and Acceptance

Acceptance is verified by concrete automated regressions and end-to-end fixtures:

1. **Live bug regression (both pinned and unqualified):** `dsh` (`deepseek-flash`) + `mcode` (`m:minimax:deepseek-flash:v:thinking`, name `DeepSeek-Flash`) + `kimi` (`kimi-code/k3.1-pro`) through `resolveChoicesSelection` and `BuildCrossRoleReservePlan` confirms `subtle` resolves to `dsh`, `RoleMembership["subtle"].Protected == false`, and Kimi weekly reserve is `0%`.
2. **Same weights on two harnesses stay distinct everywhere:**
   - `MergeHarnessChoices` over `claude`, `claude2`, and `antigravity` produces exactly two `Opus` options (`claude` and `antigravity`).
   - `Config.Validate` accepts `Opus [Claude Code]` + `Opus [Antigravity]` and `DSF [DSH]` + `DSF [MiniMax Code]` (and two unknown OpenRouter models on OpenCode), while rejecting `Opus [Claude Code]` + `Sonnet [Claude Code]`, `Opus [Antigravity]` + `GPT [Antigravity]`, and mixed unqualified + qualified same-provider overlaps.
   - `AdmissionOptions` handles straightforward `(claude, X)` + subtle `(antigravity, X)` with disjoint efforts without colliding or gating on unrelated failing profiles.
   - `ResolveCallerMembership` distinguishes an unqualified Flexible reviewer leg from a harness-pinned Protected leg even when the paid peer is cooled, and distinguishes two same-harness legs with different efforts.
   - `cellCostObservations` + `ProfileScheduler` join a Claude `opus` launch session with a scheduled `(claude, claude-opus-5-5)` draw without contaminating Antigravity Opus.
3. **Worker, protocol, config, and store upgrade safety:**
   - Frozen rev-119 strict `WorkerLaunchConfig` decoder accepts both initial launch and `RelayRequestRestartHarnessInPlace` built from a harness-qualified `SubagentPolicy`.
   - `ConfigVersion` 25 loads and upgrades to 26 on save; rev 200 -> 201 migration is O(1), leaves pre-upgrade moved sessions' turns unfabricated (`NULL`), snapshots `harness_kind` on new turns, raises floor to 201, and refuses rev-200 readers.
   - Protocol 134 rejects protocol 133 non-management requests cleanly while keeping frozen management commands working.
   - Prepared delegation replay refuses launching if an unused profile's `Kind` changed between selection and registration.
4. **User-facing harness names and Settings integrity:**
   - `mj models` separates `(harness, ChoiceModelID)` rows and prints `[<Harness DisplayName>]`.
   - TUI Settings (`global-subagents`, including 60-col check), TUI Code Review (`review-settings`), Web `SettingsView`, and Web `NewSessionView` (including Auto Primary and out-of-order effort fetches) display `[<Harness DisplayName>]` and round-trip `{harness, model, effort}`.
   - `mj ui settings` stages both structured JSON and unambiguous bare strings, `StageAll` invalidates stale efforts on pair changes, and concurrent `brief_writer` harness vs model edits conflict atomically.
5. **All CI gates pass** (`gofmt`, `sumcheck`, `golangci-lint`, Linux/macOS/Windows `go vet`, Go + Web `l10ncheck`, Web typecheck/vitest/build, Playwright deterministic suite, upgrade tests).


## Idempotence and Recovery

Revision 201 uses a `tableHasColumn` guard inside an immediate transaction with no bulk table rewrite, so retrying after an interrupted startup is O(1) and idempotent. Never run development builds against the live default instance (`MJ_CONFIG_DIR` / `MJ_DATA_DIR`); all automated tests use isolated temp directories, and any manual CLI/daemon check clears `MJ_CONFIG_DIR`/`MJ_DATA_DIR`/`MJ_SESSION_ID` and passes `--instance <test-name>`, stopping the daemon afterward.


## Artifacts and Notes

Reconstructed live model catalog from `mj models --json` that triggered this redesign:

    dsh:   value="deepseek-flash",                       name="deepseek-flash"
    mcode: value="m:minimax:deepseek-flash:v:",          name="DeepSeek-Flash · default"
    mcode: value="m:minimax:deepseek-flash:v:thinking",  name="DeepSeek-Flash"

Diagnostic test output before this redesign:

    live labels:    resolved="m:minimax:deepseek-flash:v:thinking" protected=true  reserved=99
    distinct label: resolved="deepseek-flash"                      protected=false reserved=0


## Interfaces and Dependencies

Core types in `go/internal/core/`:

    // go/internal/core/config.go
    const ConfigVersion uint32 = 26 // go/internal/core/config_loading.go

    type SubagentChoice struct {
        Harness *HarnessKind `json:"harness,omitempty" toml:"harness,omitempty"`
        Model   string       `json:"model" toml:"model"`
        Effort  *string      `json:"effort,omitempty" toml:"effort,omitempty"`
    }

    func (c SubagentChoice) Equal(other SubagentChoice) bool
    func (c SubagentChoice) Clone() SubagentChoice

    type BriefWriterConfig struct {
        Enabled bool         `json:"enabled" toml:"enabled"`
        Harness *HarnessKind `json:"harness,omitempty" toml:"harness,omitempty"`
        Model   string       `json:"model" toml:"model"`
        Effort  *string      `json:"effort,omitempty" toml:"effort,omitempty"`
    }

    func HarnessEqual(left, right *HarnessKind) bool
    func CloneHarness(harness *HarnessKind) *HarnessKind
    func FormatHarnessModelLabel(model string, harness *HarnessKind) string
    func ParseHarnessFlag(text string) (HarnessKind, error)

    // go/internal/core/subagent.go
    func (p SubagentPolicy) ForWorkerLaunch() SubagentPolicy

    type SubagentOptions struct {
        Models      []ModelOption         `json:"models"`
        Efforts     []SessionConfigChoice `json:"efforts"`
        Unavailable []string              `json:"unavailable"`
        Pending     []string              `json:"pending,omitempty"`
        Failed      []string              `json:"failed,omitempty"`
    }

    // go/internal/core/model_catalog.go
    type ModelOption struct {
        Harness     HarnessKind `json:"harness"`
        HarnessName string      `json:"harness_name,omitempty"`
        SessionConfigChoice
    }

    type HarnessCatalog struct {
        Harness HarnessKind
        Models  []SessionConfigChoice
    }

    func ResolveHarnessModelID(catalogs []HarnessCatalog, harness *HarnessKind, wanted string) string
    func MergeHarnessChoices(catalogs []HarnessCatalog) []ModelOption

    // go/internal/core/profile_capabilities.go
    func (v ProfileCapabilitiesView) Catalogs(harness *HarnessKind) []HarnessCatalog
    func (v ProfileCapabilitiesView) ModelID(harness *HarnessKind, wanted string) string
    func (v ProfileCapabilitiesView) Options(harness *HarnessKind, model *string) *SubagentOptions
    func (v ProfileCapabilitiesView) EffortBlockers(harness *HarnessKind, model string) []DiscoveryBlocker

    // go/internal/core/review_autoconfigure.go
    type AutoconfigureModelOffer struct {
        Choice               SessionConfigChoice
        Harness              HarnessKind
        Identity             string
        Profiles             int
        SubscriptionProfiles int
    }

    type AutoconfigureProfileModels struct {
        Harness     HarnessKind
        Models      []SessionConfigChoice
        UsagePriced bool
    }

Store and accounts types in `go/internal/store/` and `go/internal/accounts/`:

    // go/internal/store/database.go
    const harnessScopedChoicesRevision int64 = acceptedCommandsRevision + 1 // 201

    // go/internal/store/database_usage.go
    type CellCostKey struct {
        Category  string
        Harness   core.HarnessKind // "" = absent/legacy
        Model     string
        Effort    string
        HasEffort bool
    }

    type HourlyRoleDemandBucket struct {
        HourStartMs     int64
        ProfileID       *string
        Harness         *core.HarnessKind
        Role            string
        Model           *string
        Effort          *string
        PinnedSessionID *string
        PricedUsd       float64
        PricedTurns     uint64
        UnpricedTurns   uint64
    }

    // go/internal/accounts/weekly_reserve.go
    type ReviewerLegKey struct {
        Harness   core.HarnessKind // "" = wildcard
        Model     string
        Effort    string
        HasEffort bool
    }

    // CrossRoleReservePlan.ReviewerLegMembership: map[ReviewerLegKey]RoleReserveMembership

    // go/internal/accounts/quota_telemetry.go
    func (s *QuotaTelemetrySnapshot) ResolveCallerMembership(
        category string,
        reviewerChoice *core.SubagentChoice,
        sessionID *string,
    ) RoleReserveMembership

Client, protocol, and settings helpers in `go/internal/client/`:

    // go/internal/client/daemon.go
    const HarnessScopedChoicesProtocol uint32 = FailureCodeProtocol + 1 // 134
    const ProtocolVersion = HarnessScopedChoicesProtocol

    // go/internal/client/http_setup.go
    type SubagentOptionsRequest struct {
        Profile string            `json:"profile"`
        Harness *core.HarnessKind `json:"harness,omitempty"`
        Model   *string           `json:"model,omitempty"`
        Config  *core.Config      `json:"config,omitempty"`
    }

    // go/internal/client/settings_model_choice.go
    func ReadModelSelection(draft any, rowPath []string) any
    func WriteModelSelection(draft *any, rowPath []string, incoming any) (bool, error)
    func ModelSelectionChoices(draft any, rowPath []string) []any
    func ParseStagedModelSelection(draft any, rowPath []string, value any) (any, error)

Web TypeScript mirrors in `web/src/api/`:

    // web/src/api/types.ts
    export interface SubagentChoice {
        harness?: string;
        model: string;
        effort?: string;
    }

    export interface ModelOption extends SessionConfigChoice {
        harness: string;
        harness_name?: string;
    }


## Revision Notes

- 2026-12-14: Revised full ExecPlan after 3-oracle adversarial review (`fable`, `gpt-6.3-astra`, `gpt-6.2-astra`). Fixed all confirmed P1 gaps: added worker launch policy stripping for rev-119 worker compatibility; added `ConfigVersion` 25 -> 26 alongside protocol 134 and SQLite rev 201 (`int64`, floor 201); removed the `session_turn_selections` backfill `UPDATE` and `COALESCE(..., sessions.harness_kind)` in favor of O(1) nullable DDL + turn-start snapshot; replaced optional `SessionConfigChoice.Harness` with a dedicated `core.ModelOption` aggregate type + grouped `HarnessCatalog` resolver; keyed `ReviewerLegMembership` and `ResolveCallerMembership` by requested `(harness, model, effort)` rather than surviving candidates and fixed singleton/catch-all demand bypasses; aligned `cellCostObservations` launch-to-identity model keys and `RecentPlacement`; keyed `AdmissionOptions` by `(harness, model)` and filtered before probing; fixed `validateSubagentCategory` for Antigravity aliases, OpenCode/Codex nil-provider models, and mixed legacy/qualified choices; unified Settings combined-choice reads/writes/staging into one shared row adapter and made `brief_writer` an atomic merge unit; added `RoleAssignmentSnapshotFromConfig`, `DiffRoleAssignments`, `ApplyLegacyOverride`, `power_ranking` alias lookup, `delegation_effects` harness continuity, `NewSessionView` Auto Primary / abortable per-role effort fetches, `mj models` per-harness catalog projection, and docs/skills updates. Opened a user decision card on whether UI pickers/Autoconfigure should also offer `[Any harness]` for single-slot roles (Oracle 1 P1-5).
