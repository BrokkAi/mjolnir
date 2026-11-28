# Remove GitHub Classification Machinery and Harden Create-or-Comment Auto-Watch

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This document must be maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Mjolnir previously ran a GitHub relevance classification pipeline (a hosted Cloudflare Worker route set in `services/jev-proxy/` backed by Fastino GLiDE and TypeSafe Jev, plus an optional daemon-local ONNX Ettin-150M "student" model in `mj-github-relevance/`) to guess which newly opened issues and pull requests might interest active sessions. That pipeline added model/runtime complexity, proxy maintenance, and coupling between GitHub watching and `[jev] enabled`, while its deterministic creator detection (`opened_by_session`) was buried inside the classification loop and auto-watch-on-comment did not exist at all.

After this change, all GitHub relevance classification machinery (Cloudflare routes, local Ettin-150M model, prompt files, history-evidence extraction, classification tables, and notices) is removed, the trimmed `services/jev-proxy` Cloudflare Worker is deployed live, and Mjolnir provides a hardened, standalone **create-or-comment auto-watch** for GitHub pull requests and issues. When a top-level session, an orchestrator sub-agent, or any worker sub-agent under them creates, comments on, or reviews a GitHub PR or issue (including in repositories outside the session's checkout), the owning top-level or orchestrator session is automatically subscribed and woken on subsequent comments, reviews, review comments, and PR lifecycle transitions (merge, close, reopen). Plain worker sub-agents never hold subscriptions themselves; their GitHub writes attribute to their owning orchestrator or top-level session. Watching no longer depends on `[jev] enabled`, no longer suffers from the projection-lag permanent-miss race, and suppresses a session's own comments accurately even when multiple sessions share one GitHub account or when a worker comments while its parent is idle.

To observe the result after implementation: run the proxy unit tests and check live HTTP 404 responses on the retired GitHub proxy routes while non-GitHub routes remain live; run `node scripts/check-crate-boundaries.mjs` and the targeted Rust test suites across `mj-core`, `mj-transcript`, `mj-store`, `mj-github-relevance`, `mj-github-watch`, `mj-client`, `mj-server`, `mj-daemon`, `mj-tui`, and `mj-cli` (outside the sandbox); verify that creating or commenting on an issue/PR (directly, via `gh`, `gh api`, `curl`, MCP, or through a worker sub-agent, including cross-repo and delayed tool settlement) subscribes the owning top-level/orchestrator session and delivers subsequent activity without replaying pre-subscription comments or echoing the session's own action.

## Progress

- [x] (2026-11-28 16:40Z) Completed read-only inventory of GitHub classification machinery, Cloudflare Worker routes, local model/Guardian boundaries, session hierarchy, ACP tool persistence, and SQLite schema migrations.
- [x] (2026-11-28 16:45Z) Confirmed user scope: implement full create + comment/review auto-watch with per-session subscriptions and tool-driven registration; attach subscriptions only at top-level and orchestrator levels (workers attribute to their owning orchestrator or top-level session), with cross-repo support; deploy the trimmed `services/jev-proxy` Worker live.
- [x] (2026-11-28 16:52Z) Milestone 1 (partial — live deploy blocked on Cloudflare auth): Removed GitHub classification routes, limiter, tests/fixtures, workflow filter, and `scripts/jev-github-item-eval.py`; validated `npm run check`, `npm test` (51/51), and `npm run deploy:dry-run`. Live `npm run deploy` is blocked on this host because Wrangler has no active OAuth login or `CLOUDFLARE_API_TOKEN`; flagged for user deploy.
- [x] (2026-11-28 17:12Z) Milestone 2: Stripped GitHub student/relevance/GLiDE/history code from `mj-github-relevance`, `mj-core`, `mj-transcript`, `mj-server`, config, settings UI, license metadata, and docs while keeping Wolf Defender Jev Guardian and its shared `onnx_runtime` loader intact.
- [x] (2026-11-28 17:16Z) Milestone 3: Implemented relay protocol 100 (`GithubComment`/`GithubReview`/`GithubReviewComment` participant wording), expanded GitHub URL/anchor parsing, breaking schema migration 167 (`github_watch_subscriptions`, `github_watch_tool_cursors`, `github_watch_self_actions`, dropping classification tables), store queries, and `mj-transcript::github_actions` tool parser.
- [x] (2026-11-28 17:17Z) Milestone 4: Rewrote `mj-github-watch` service and `mj-daemon` wiring for hardened create-or-comment auto-watch (hierarchy ownership, unsettled-tool-safe cursor scanning, Stage-1 local feed-observation deferral, cross-repo direct refresh, multi-subscriber timeline delivery, and exact self-action suppression) with 21 passing watcher tests.
- [x] (2026-11-28 17:34Z) Milestone 5 (validation complete; ready for commit, review, and push): Passed `check-crate-boundaries.mjs`, `cargo fmt --check`, full 10-crate `cargo clippy --all-targets -- -D warnings`, targeted tests across `mj-core`, `mj-transcript`, `mj-store`, `mj-github-relevance`, `mj-github-watch`, `mj-client`, `mj-tui`, `mj-server`, `mj-daemon`, and `mj-cli --test daemon_startup`, and removed stale `github-classification-call-cut.md` project memory note.

## Surprises & Discoveries

- Observation: Auto-watch-on-comment did not exist before this work; only `opened_by_session` existed inside `classify_recorded_items` (`mj-github-watch/src/service.rs:543-734`), gated on item creation time and writing an immutable negative row in `github_watch_classifications` if tool output had not finished projecting yet.
  Evidence: Source inspection of `mj-github-watch/src/service.rs:543-945` and `mj-store/src/database/github_watch.rs:325-468,972-1024`.
- Observation: `services/jev-proxy` is shared across multiple classifiers (EOT GLiDE, handback, AFK-question, question-locator, continuation, turn-verdict). Only `/v1/github-item-verdict`, `/v2/github-item-verdict`, `/v1/github-item-glide`, `src/github-item.ts`, `GITHUB_ITEM_RATE_LIMITER`, and GH test fixtures are GitHub-specific.
  Evidence: `services/jev-proxy/src/index.ts:460-558` and `services/jev-proxy/wrangler.jsonc:8-16`.
- Observation: `mj-github-relevance` (`brokk-mj-github-relevance`, `publish = true`) also hosts Wolf Defender Jev Guardian (`src/guardian_classifier.rs`), which imports `github_student::{Notice, PreparationFailure, assets, runtime}` and uses `DataLayout::github_student_native_dir()`.
  Evidence: `mj-github-relevance/src/guardian_classifier.rs:1-2,311,766` and `mj-github-relevance/Cargo.toml:2,9`.
- Observation: `mj-server` depended on `mj-github-relevance` solely for one golden test (`github_relevance_daemon_notices_snapshot_golden` in `mj-server/src/server/tests.rs:5624-5701`). Removing that test allows dropping `mj-github-relevance` from both `mj-github-watch` and `mj-server`.
  Evidence: Workspace dependency search across all Cargo manifests and `.rs` files outside `go/`.
- Observation: `materialized_transcript_items` already has migration-v153 metadata columns (`item_kind`, `settled`, `update_ordinal`, `detail_offset`, `detail_len`) plus indexes `materialized_transcript_update_ordinal(session_id, update_ordinal, position, stable_id)` and partial index `materialized_transcript_unsettled(session_id, position, stable_id) WHERE settled = 0`. Meanwhile `mj-transcript/src/transcript.rs` already uses `tree-sitter-bash` to unwrap shells and parse command ASTs.
  Evidence: `mj-store/src/database/state_io.rs:511-620`, `mj-store/src/database/materialized.rs:1334-1394`, and `mj-transcript/src/transcript.rs:381-520,701-730`.
- Observation: `SubagentKind` has variants `Worker`, `Reviewer`, and `Oracle`; an orchestrator is a `SubagentMetadata` with `kind == SubagentKind::Worker && orchestrator == true`, whereas a plain worker has `kind == SubagentKind::Worker && !orchestrator`. Logical delegation ancestry is traversed via `state.subagents[id].parent_session_id`, distinct from physical `state.environment_owners`.
  Evidence: `mj-core/src/subagent.rs:930-1062` and `mj-core/src/state.rs:2759-2780,3251-3373`.
- Observation: Historical migration 130 (`migrate_github_watch_followers` in `mj-store/src/database/schema.rs:4005-4071`) calls `gone_session_rows_sql` referencing `github_watch_classifications` and `github_watch_classification_failures`. Rewriting `gone_session_rows_sql` in place would break forward migration from pre-130 stores (including `mj-cli/tests/daemon_startup.rs` v43 upgrade test).
  Evidence: `mj-store/src/database/schema.rs:3976-3985,4066-4067` and `mj-cli/tests/daemon_startup.rs:352-403`.
- Observation: `tree-sitter-bash` emits bare numeric shell arguments (such as `77` in `gh issue comment 77 -R acme/backend`) as AST node kind `number` rather than `word`, so `shell_literal_text` dropped them until `github_actions.rs` explicitly handled `number` nodes.
  Evidence: Caught by `cross_repo_comment_hydrates_only_the_item_and_delivers_replies` in `mj-github-watch/src/service.rs`.
- Observation: Comparing an absent opaque candidate's `tool.last_changed_at_ms` against `github_repo_cursor.updated_at` would wedge a session's tool cursor indefinitely in a quiet repository, because `cursor.updated_at` is the newest item's update time rather than the wall-clock feed observation time.
  Evidence: Caught during Milestone 4 implementation; resolved using Stage 1's local `mj_core::clock::epoch_millis()` observation timestamp.
- Observation: `Config::load_from` uses `serde_ignored` to reject unknown keys, so retiring `[github.watch] local_inference` and `use_gpu` required both `RETIRED_KEYS` and a `#[serde(from = "StoredGithubWatchConfig")]` decoder with `discard_legacy_setting`.
  Evidence: Caught by `config::tests::github_app_configuration_is_optional_and_round_trips` in `mj-core/src/config/tests.rs`.
- Observation: `licenses/SOURCE.md` and `scripts/generate-supplemental-third-party-notices.mjs` referenced `mj-github-relevance/src/github_student/runtime.json` directly and needed updating to `mj-github-relevance/src/onnx_runtime/runtime.json`.
  Evidence: Caught by the Milestone 5 leftover-reference audit.
- Observation: Wrangler live deploy (`npm --prefix services/jev-proxy run deploy`) requires interactive OAuth login or `CLOUDFLARE_API_TOKEN` on this host; `npx wrangler whoami` prompted for OAuth login even outside the sandbox.
  Evidence: Direct `npm --prefix services/jev-proxy run deploy` and `wrangler whoami` runs on 2026-11-28.

## Decision Log

- Decision: Keep the published workspace package `brokk-mj-github-relevance` (`mj-github-relevance/`) in place as the home of `guardian_classifier` and its shared ONNX runtime loader (`onnx_runtime` module), rather than creating or renaming a workspace crate.
  Rationale: `AGENTS.md` forbids creating a workspace crate merely to reorganize code, and `brokk-mj-github-relevance` has `publish = true` and is referenced by release and container build files. Stripping all GitHub student/relevance/GLiDE/history files and unused dependencies from it achieves complete removal without release-packaging churn. Keep the on-disk native cache directory `github-student-native` via `DataLayout::github_student_native_dir()` (or an alias pointing to the same directory) so Guardian does not re-download ONNX Runtime on upgrade, and move `github-student` to the legacy `MigrateAction::Skip` list in `mj-core/src/config/layout.rs`.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Make schema migration 167 **Breaking** (`minimum_compatible_version = 167`) and preserve migration 130's trigger helper (`gone_session_rows_v130_sql`) untouched.
  Rationale: Migration 167 drops `github_watch_classifications` and `github_watch_classification_failures`, replaces per-item `creator_session_id`/`lifecycle_*` ownership with `github_watch_subscriptions`, and adds `github_watch_tool_cursors` and `github_watch_self_actions`. Older rev-165/166 daemons query the dropped tables and would fail. Raising `minimum_compatible_version = 167` in the same transaction prevents older daemons from opening an upgraded store, while keeping `gone_session_rows_v130_sql` preserves forward upgrades from every historical revision.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Seed `github_watch_tool_cursors` in migration 167 in O(1) from `sessions LEFT JOIN materialized_sessions LEFT JOIN mailbox_reset_frontiers` instead of scanning `materialized_transcript_items`.
  Rationale: `schema-migrations.md` requires startup DDL to be O(1) on large tables (`materialized_transcript_items`). Seeding existing sessions at `applied_event_ordinal` avoids backfilling ancient pre-upgrade comments while still catching any tool call finishing after upgrade and scanning new sessions from `-1`.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Add `RELAY_PARTICIPANT_COMMENT_PROTOCOL = 100` and optional `#[serde(default, skip_serializing_if = "LifecycleRecipient::is_creator")] recipient: LifecycleRecipient` to `GithubComment`, `GithubReview`, and `GithubReviewComment` in `mj-core/src/mailbox.rs`.
  Rationale: A session that commented on someone else's PR/issue should see `"Comment on PR #42..."` rather than `"Comment on your PR #42..."`. Defaulting to `Creator` and omitting it when `Creator` keeps creator JSON identical and compatible down to protocol 33; returning protocol 100 when `Interested` causes older workers to receive the pre-rendered neutral plain-text wording without breakage.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Advance `github_watch_tool_cursors.scanned_update_ordinal` strictly below the minimum `update_ordinal` of any currently unsettled tool call (`settled = 0`) for that session, and hydrate spilled `.mjtd` details + terminal outputs when scanning settled tools.
  Rationale: Eliminates the projection-lag / long-running-tool permanent-miss race structurally. Even if Tool B settles at a higher ordinal while Tool A is still running at a lower ordinal, the watermark stops at `min_unsettled - 1`, guaranteeing Tool A is processed as soon as it settles regardless of whether `latest_content_event_ordinal` advances. Reading `.mjtd` frames ensures spilled tool output is never lost.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Hydrate absent opaque URL candidates directly via `GET /repos/{owner}/{repo}/issues/{number}` instead of gating on Stage 1's `/issues` feed observation timestamp.
  Rationale: Direct single-item reads avoid GitHub `/issues` list indexing lag and first-poll cursor boundary misses while advancing cleanly on 404/410 without ever wedging cursors in quiet repos. (Round-1 review improvement.)
  Date/Author: 2026-11-28 / parent agent.
- Decision: Resolve GitHub credentials by target `(owner, repo)` (`github_app::token_for_repository` / `GithubWatchHost::github_token_for_repository`) rather than only by session checkout bundle, anchor participant `subscribed_at` and worker `/clear` fencing to `tool.created_at_ms`, bind actions strictly to the explicit write target or structured JSON authoritative URL fields, and scope `github_watch_self_actions` to `(GithubEventKind, github_event_id)`.
  Rationale: Prevents cross-repo 404s under GitHub App repo-scoped tokens, preserves replies posted before long-running comment scripts exit, prevents pre-clear worker tools from restoring cleared subscriptions when settling after `/clear`, stops response body links from creating unintended watches, and prevents cross-ID-space suppression collisions between comments, reviews, review comments, and lifecycle events. (Round-1 review improvements.)
  Date/Author: 2026-11-28 / parent agent.
- Decision: Attribute subscriptions strictly to top-level sessions (`!state.is_subagent_session(id)`) and orchestrator sub-agents (`kind == Worker && orchestrator == true`). Plain worker sub-agents (`kind == Worker && !orchestrator`) walk `parent_session_id` up to their owning orchestrator or top-level session; `Reviewer` and `Oracle` sub-agents never create subscriptions. Scan non-destroyed sessions (including recently parked/stopped workers!) whenever their latest `update_ordinal` exceeds their cursor or they have unsettled tools.
  Rationale: Matches user requirement 1b and avoids missing a PR/issue created or commented on by a worker that finishes and parks between 60-second poll ticks.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Use the repo-wide `/issues` feed (`record_repository` + `reconcile_repository`) for repositories that have live top-level/orchestrator project sessions, and use targeted per-watch `GET /repos/{owner}/{repo}/issues/{number}` refreshes for repositories with no live project sessions (such as cross-repo watches or watches on stopped sessions).
  Rationale: Preserves cheap 1-request-per-poll multi-watch change detection and the opaque-create fallback for active project repos, while preventing a single cross-repo comment on a huge external repository (such as `kubernetes/kubernetes`) from flooding `github_seen_items` with thousands of unrelated issues.
  Date/Author: 2026-11-28 / parent agent.
- Decision: Leave `go/` untouched.
  Rationale: `AGENTS.md` explicitly states "Only work on go/ if you are explicitly instructed to do so."
  Date/Author: 2026-11-28 / parent agent.

## Outcomes & Retrospective

All GitHub classification machinery (Cloudflare proxy routes/limiter/tests/fixtures, local Ettin-150M model/tokenizer/relevance policy/history scanner/notices, classification DB tables, and Jev config coupling) has been removed while preserving Wolf Defender Jev Guardian and its shared ONNX Runtime loader, all non-GitHub `services/jev-proxy` routes, backward-compatible config/event deserialization, and historical database migrations.

Auto-watch now covers PR and issue creation, commenting, and reviewing through durable per-session subscriptions (`github_watch_subscriptions`), unsettled-tool-safe cursor scanning (`github_watch_tool_cursors`), exact self-action suppression (`github_watch_self_actions`), top-level/orchestrator hierarchy ownership (with worker attribution even across parking), cross-repo hydration/polling without full external repo feeds, and neutral participant mailbox wording at relay protocol 100.

Remaining external action: deploying the validated `services/jev-proxy` Worker live requires authenticating Wrangler (`npx wrangler login` or setting `CLOUDFLARE_API_TOKEN`) and running `npm --prefix services/jev-proxy run deploy`.

## Context and Orientation

Mjolnir is a Rust workspace with a daemon (`mj-daemon`, `mj-server`, `mj-controller`, `mj-store`, `mj-github-watch`, `mj-github-relevance`), shared core/transcript/client crates (`mj-core`, `mj-transcript`, `mj-client`, `mj-tui`, `mj-cli`), and a Cloudflare Worker proxy (`services/jev-proxy/`) written in TypeScript.

A **session** is an interactive coding-agent instance recorded in `mj-core/src/state.rs` (`SessionRecord`) and persisted in SQLite (`mj.sqlite3`, managed by `mj-store/`). Top-level sessions are started by the user and have no entry in `State.subagents`. Child sessions spawned via Mjolnir delegation have a `SubagentMetadata` entry in `State.subagents` with `parent_session_id`, `kind` (`Worker`, `Reviewer`, or `Oracle`), and `orchestrator: bool`. An **orchestrator** is a `Worker` child with `orchestrator == true` that can spawn its own depth-2 worker children; a **plain worker** has `kind == Worker && !orchestrator`.

Every session's transcript (prompts, replies, tool calls, terminal outputs, and `/clear` context boundaries) is projected into SQLite table `materialized_transcript_items` (`mj-store/src/database/state_io.rs` and `materialized.rs`). Each row carries `session_id`, `stable_id`, `position`, `latest_content_event_ordinal`, `created_at_ms`, `last_changed_at_ms`, `body_json`, `detail_offset`, `detail_len`, `item_kind`, `settled`, and `update_ordinal`. Large tool payloads may be spilled from `body_json` into local `.mjtd` cold frames addressed by `(detail_offset, detail_len)`, and terminal output may be stored in sibling `terminal:<id>` rows hydrated via `hydrate_full_tool_terminal_outputs`.

The **GitHub watch service** (`mj-github-watch/src/service.rs`) runs as a supervised background task inside `mj-daemon/src/daemon/process.rs`. It reads durable state from SQLite (`mj-store/src/database/github_watch.rs`), calls the GitHub REST API using session credentials supplied by `GithubWatchHost::github_token_for_session`, and inserts notifications into `mailbox_outbox` (`mj-store/src/database/mailbox.rs`), which the daemon's mailbox delivery service delivers to workers over the ACP relay protocol (`mj-core/src/relay.rs`, `mj-core/src/mailbox.rs`).

The **Cloudflare Worker** (`services/jev-proxy/`) is deployed as `mj-jev-proxy` at `https://mj-jev-proxy.eng-admin-a63.workers.dev`. It serves multiple independent classifier routes; only `/v1/github-item-verdict`, `/v2/github-item-verdict`, and `/v1/github-item-glide` belong to GitHub classification.

The crate **`mj-github-relevance`** (`brokk-mj-github-relevance`) currently houses both the GitHub local ONNX classifier (`github_student`, `github_relevance`, `github_item_glide`, `github_item_verdict`, `github_history`, `jev_transport`) and the unrelated **Wolf Defender Jev Guardian** local safety classifier (`guardian_classifier.rs`), which reuses ONNX Runtime download/selection helpers (`assets.rs`, `runtime.rs`, `runtime.json`).

## Plan of Work

### Milestone 1: Cloudflare Proxy (`services/jev-proxy`) Removal and Live Deployment

Remove all GitHub classification routes and artifacts from `services/jev-proxy/` and supporting workflow/scripts while preserving every non-GitHub route (turn-verdict v1-v7, glide-turn-verdict, handback-verdict, question-locator, question-locator-glide, afk-question-verdict, afk-question-glide, continuation-verdict v1-v2).

Specifically: delete `services/jev-proxy/src/github-item.ts`, `services/jev-proxy/tests/github-item.test.ts`, `services/jev-proxy/tests/fixtures/github-item-controls.json`, `services/jev-proxy/tests/fixtures/github-item-controls-v2.json`, `services/jev-proxy/tests/fixtures/github-item-aliases600.json`, and `scripts/jev-github-item-eval.py`. Update `services/jev-proxy/tests/fixtures/README.md` (if present and referencing deleted fixtures) and check `scripts/jev-evidence-experiment.py` or `scripts/attention-live-glide.py` for any stale GitHub-item references. In `services/jev-proxy/src/index.ts`, remove all imports from `./github-item.ts`, remove `GITHUB_ITEM_RATE_LIMITER` from `Env` and the limiter selector, remove `githubItem`, `githubItemV2`, `githubGlide`, and their route checks, `fastino` inclusion, request handlers, and `classify` parameters/union members (`GithubItemEvidence`, `GithubItemEvidenceV2`, `githubV2`, `"item" in state`). In `services/jev-proxy/wrangler.jsonc`, delete the `GITHUB_ITEM_RATE_LIMITER` binding. In `.github/workflows/jev-proxy.yml`, remove `'mj-core/src/github_item/questions.json'` from both `push.paths` and `pull_request.paths`. Update `.agents/docs/jev-proxy.md` and `.agents/docs/jev.md` to note that the GitHub item routes were removed and deployed.

Validate in `services/jev-proxy/` with `npm run check`, `npm test`, and `npm run deploy:dry-run`, then deploy live with `npm run deploy` and verify with `curl` that `POST /v1/github-item-glide` and `POST /v1/github-item-verdict` return HTTP 404 (`not_found`) while an existing non-GitHub route remains active (e.g. returns 405 on GET or 400 on empty JSON POST, not 404/500).

### Milestone 2: Local Model, Relevance Crate, Config, UI, and Docs Cleanup

Trim `mj-github-relevance` to contain only Wolf Defender Jev Guardian (`guardian_classifier.rs` + `guardian_classifier/manifest.json`) and its shared ONNX Runtime download/verification/device-selection helpers extracted into a clean `onnx_runtime` module (`src/onnx_runtime.rs`, `src/onnx_runtime/assets.rs`, `src/onnx_runtime/runtime.rs`, `src/onnx_runtime/runtime.json`, keeping the asset/runtime unit tests that protect Guardian's download, SHA-256 verification, and execution-provider selection). Delete `src/github_student.rs`, `src/github_student/{manifest.json,concurrent.rs,inference.rs,tests.rs}`, `src/ettin-tokenizer.json`, `src/github_relevance.rs`, `src/github_item_glide.rs`, `src/github_item_verdict.rs`, `src/github_history.rs`, `src/jev_transport.rs`, `tests/fixtures/github-history/`, and `tests/fixtures/github-student/`. Trim `mj-github-relevance/Cargo.toml` to remove dependencies only used by the deleted GitHub modules (`mj-transcript`, `half`, `indexmap`, `futures`, `ort`'s `"half"` feature, and any unused dev-deps; update crate description). Update `mj-github-relevance/src/guardian_classifier.rs` imports from `crate::github_student` to `crate::onnx_runtime` while preserving `DataLayout::github_student_native_dir()` so installed hosts reuse their cached ONNX Runtime library without re-downloading.

Remove `mj-github-relevance` from `mj-github-watch/Cargo.toml`, `mj-server/Cargo.toml`, and `scripts/check-crate-boundaries.mjs` (both from `brokk-mj-github-watch` and `brokk-mj-server`, and drop `brokk-mj-transcript` from `brokk-mj-github-relevance`). Delete `github_relevance_daemon_notices_snapshot_golden` in `mj-server/src/server/tests.rs` and `mj-server/tests/golden/github-relevance-notices.txt`.

In `mj-core`: trim `mj-core/src/github_item.rs` to retain only `GithubItemKind` (still needed by `MailboxEventBody` and `mj-github-watch`), delete `mj-core/src/github_item/` (`questions.json`, `questions_v2.json`, `questions_glide.json`, `history_unicode.rs`). In `mj-core/src/config/github.rs`, remove `local_inference` and `use_gpu` from `GithubWatchConfig`. In `mj-core/src/config.rs`, change `Config::github_events_enabled(&self)` to return `self.github.watch.enabled` (no longer ANDed with `self.jev.enabled`), and add `&["github", "watch", "local_inference"]` and `&["github", "watch", "use_gpu"]` to `RETIRED_KEYS` so legacy configs load cleanly and drop the retired keys on save; update `mj-core/src/config/tests.rs` to verify both decoupling from `jev.enabled` and legacy key retirement. In `mj-core/src/config/layout.rs`, move `github-student` to the legacy `MigrateAction::Skip` entries and remove the dead `github_student_dir()` accessor while keeping `github_student_native_dir()` for Guardian.

In `mj-transcript`: delete `mj-transcript/src/github_item.rs`, `mj-transcript/src/github_history.rs`, and `mj-transcript/tests/fixtures/github-history/`; remove their `pub mod` declarations from `mj-transcript/src/lib.rs` and remove any dependencies in `mj-transcript/Cargo.toml` that become unused (`aho-corasick`, `libm`, etc. — verify no other module uses them before removing!).

In `mj-client`, `mj-tui`, and docs: update `mj-client/src/settings/schema.rs` to remove `github.watch.use_gpu` defaults/labels/help and remove the `!jev_enabled(draft)` branch from `"github"` summary (updating `mj-tui/src/setup/tests/rendering.rs` accordingly). Update `docs/src/content/docs/security.md`, `docs/src/content/docs/api-reference.md`, `docs/src/content/docs/cli-reference.md`, `mj-core/assets/skills/mj/references/configuration.md`, and `CONTRIBUTING.md`.

### Milestone 3: Protocol 100, Schema Revision 167, Store Layer, and Tool-Action Extraction

First, extend `mj-core`:
- In `mj-core/src/relay.rs`, add `pub const RELAY_PARTICIPANT_COMMENT_PROTOCOL: u32 = 100;` and set `RELAY_PROTOCOL_VERSION = RELAY_PARTICIPANT_COMMENT_PROTOCOL`.
- In `mj-core/src/mailbox.rs`, add `#[serde(default, skip_serializing_if = "LifecycleRecipient::is_creator")] pub recipient: LifecycleRecipient` to `GithubComment`, `GithubReview`, and `GithubReviewComment`. In `minimum_relay_protocol()`, return `RELAY_PARTICIPANT_COMMENT_PROTOCOL` when `recipient == LifecycleRecipient::Interested` on those three variants (leaving `Creator` at `RELAY_LEGACY_MAILBOX_PROTOCOL`). In `describe_mailbox_event()`, render `"Comment on {item_kind} {reference} \"{title}\" by {author}:"`, `"Review on PR {reference} \"{title}\" by {author}{state}:"`, and `"Review comment on {item_kind} {reference} \"{title}\" by {author}:"` (without `"your"`) when `recipient == LifecycleRecipient::Interested`, preserving existing `"your"` wording for `Creator`. Keep `MailboxEventBody::NewGithubItem` intact for decoding stored historical events.
- In `mj-core/src/github_reference.rs`, extend `github_references` (or add a companion parser `github_url_references` while keeping `github_references` recognizing `https://api.github.com/repos/{owner}/{repo}/(issues|pulls)/{number}`) and provide anchor extraction for `#issuecomment-{id}`, `#pullrequestreview-{id}`, and `#discussion_r{id}` so both web and API URLs and comment/review IDs are parsed in one shared place.

Second, implement breaking schema migration 167 in `mj-store/src/database/schema.rs` (and `SCHEMA_VERSION = 167` in `mj-store/src/database.rs`):
- Preserve historical migration 130 by renaming `gone_session_rows_sql` to `gone_session_rows_v130_sql` and inlining its rev-130 SQL (no longer calling `github_watch::detach_github_watches_sql` if that helper changes).
- Add breaking migration 167 (`if version < 167`) with an explicit comment classifying it as Breaking and why, executing in one `BEGIN IMMEDIATE` transaction:
  1. Create `github_watch_subscriptions(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, session_id TEXT NOT NULL, role TEXT NOT NULL, subscribed_at TEXT NOT NULL, PRIMARY KEY(owner, repo, number, session_id)) STRICT;` and `CREATE INDEX github_watch_subscriptions_session ON github_watch_subscriptions(session_id);`.
  2. Create `github_watch_tool_cursors(session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE, scanned_update_ordinal INTEGER NOT NULL DEFAULT -1, clear_ordinal INTEGER NOT NULL DEFAULT 0) STRICT;`.
  3. Create `github_watch_self_actions(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, session_id TEXT NOT NULL, github_event_id INTEGER, started_at_ms INTEGER NOT NULL, completed_at_ms INTEGER NOT NULL) STRICT;`, `CREATE INDEX github_watch_self_actions_item ON github_watch_self_actions(owner, repo, number);`, and `CREATE INDEX github_watch_self_actions_session ON github_watch_self_actions(session_id);`.
  4. Migrate live creator watches from `github_watch_items`: `INSERT OR IGNORE INTO github_watch_subscriptions(owner, repo, number, session_id, role, subscribed_at) SELECT w.owner, w.repo, w.number, w.creator_session_id, 'creator', w.created_at FROM github_watch_items w JOIN sessions s ON s.session_id = w.creator_session_id WHERE w.creator_session_id IS NOT NULL AND s.state <> 'destroyed-with-data-loss';`.
  5. Drop old triggers (`session_rows_deleted`, `session_rows_destroyed`, `github_watch_items_live_creator`, `github_watch_classifications_live_session`, `github_watch_classification_failures_live_session`) and indexes (`github_watch_items_creator`, `github_watch_classifications_session`, `github_watch_classification_failures_session`).
  6. Rebuild `github_watch_items` as `github_watch_items_v167(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, kind TEXT NOT NULL, title TEXT NOT NULL, url TEXT NOT NULL, created_at TEXT NOT NULL, timeline_at TEXT NOT NULL DEFAULT '', timeline_id INTEGER NOT NULL DEFAULT 0, review_comments_at TEXT NOT NULL DEFAULT '', review_comments_id INTEGER NOT NULL DEFAULT 0, processed_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(owner, repo, number)) STRICT;` (no SQLite `CHECK` enum constraint on `kind` per `schema-migrations.md`), copying only rows that have a migrated subscription in `github_watch_subscriptions`, then swap tables.
  7. Drop `github_watch_classifications` and `github_watch_classification_failures`.
  8. Seed `github_watch_tool_cursors` in O(1): `INSERT OR IGNORE INTO github_watch_tool_cursors(session_id, scanned_update_ordinal, clear_ordinal) SELECT s.session_id, COALESCE(m.applied_event_ordinal, 0), COALESCE(f.through_ordinal, 0) FROM sessions s LEFT JOIN materialized_sessions m ON m.session_id = s.session_id LEFT JOIN mailbox_reset_frontiers f ON f.session_id = s.session_id WHERE s.state <> 'destroyed-with-data-loss';`.
  9. Recreate `session_rows_deleted`, `session_rows_destroyed`, and add `github_watch_subscriptions_live_session` and `github_watch_self_actions_live_session` triggers (using `gone_session_rows_v167_sql`: delete `mailbox_outbox`, `github_watch_subscriptions`, `github_watch_self_actions`, `github_watch_tool_cursors`, and delete any `github_watch_items` row with no remaining `github_watch_subscriptions`).
  10. Update `schema_compatibility SET minimum_compatible_version = 167`, record `schema_migrations(167)`, set `PRAGMA user_version = 167`.
- Update `mj-cli/tests/daemon_startup.rs` legacy v43 downgrade fixture to drop the new v167 triggers/tables before rewinding to v43, and add schema migration tests in `mj-store/src/database/schema.rs` verifying rev-166 -> rev-167 creator preservation, interested-only watch cleanup, trigger enforcement, and compatibility floor 167.

Third, rewrite `mj-store/src/database/github_watch.rs` and update `mj-store/src/database/mailbox.rs`:
- Remove all classification / failure / `scan_github_history` structs and functions.
- Update `clear_github_subscriptions_with`: delete `github_watch_subscriptions` and `github_watch_self_actions` for `session_id`, prune orphaned `github_watch_items`, and advance `github_watch_tool_cursors` for `session_id` to `(COALESCE(max_update_ordinal, ordinal), ordinal)`.
- Add store APIs for the hardened auto-watch:
  - `load_github_seen_item(owner, repo, number) -> Result<Option<GithubSeenItem>>` and `upsert_github_seen_item(owner, repo, item) -> Result<()>`.
  - `load_github_session_tool_batch(session_id) -> Result<Option<GithubToolScanBatch>>`: fast-checks `MAX(update_ordinal)` (index seek on `materialized_transcript_update_ordinal`) vs `github_watch_tool_cursors` plus unsettled check (`materialized_transcript_unsettled`). When new settled tools exist after `last_materialized_context_boundary`, loads settled `item_kind = 'tool'` rows with `update_ordinal > scanned_update_ordinal`, resolving spilled `.mjtd` details via `tool_details::read_tool_detail` and hydrating terminal outputs via `hydrate_full_tool_terminal_outputs` (falling back to summary body + `hydrate_terminal_outputs` when not spilled). Returns the settled tool items, the computed `next_cursor_ordinal` (`min(max_seen, min_unsettled - 1)` or `max_seen` when no unsettled tool exists), and `clear_ordinal`.
  - `load_session_clear_state(session_id) -> Result<Option<SessionClearState>>` returning `clear_ordinal` (deferred `None` if `applied_event_ordinal < clear_ordinal`) plus `clear_boundary_ms: Option<i64>` (the `created_at_ms` of the session's latest `CONTEXT_BOUNDARY_PREFIX` item, used to prevent a pre-clear worker tool call from re-subscribing a cleared parent).
  - `commit_github_watch_registration(registration: GithubWatchRegistration) -> Result<bool>`: serialized SQLite transaction that verifies owner's `clear_ordinal` hasn't advanced, inserts/upgrades `github_watch_subscriptions` (`creator` upgrades `participant` and lowers `subscribed_at`; `participant` never downgrades `creator` or moves `subscribed_at` later), upserts `github_watch_items` (initializing cursors to `subscribed_at`, or rewinding if `subscribed_at` strictly precedes the existing `timeline_at`), and optionally inserts `github_watch_self_actions`.
  - `advance_github_tool_cursor(session_id, scanned_update_ordinal, clear_ordinal) -> Result<()>`.
  - `load_github_watch_subscriptions(owner, repo, number)` and `first_github_watch_subscribed_session(owner, repo) -> Result<Option<String>>`.
  - `commit_github_timeline(...)`: reads all subscribers from `github_watch_subscriptions` and self-actions from `github_watch_self_actions` inside the write transaction, filters pre-`subscribed_at` events, applies exact self-action suppression first (suppressing poster even if a worker acted while owner was idle, and never suppressing another subscribed session even if its turn overlaps!), falls back to `authored_during_session_turn` only when no recorded self-action claims the event, builds role-appropriate `MailboxEventBody` (`Creator` vs `Interested`), deduplicates both `per_recipient_key` and legacy creator key, enqueues with `wake = true`, and advances cursors with compare-and-swap (skipping advance if a newer subscriber rewound the watch while the poll was in flight).
  - `has_unsettled_tools_before(session_id, cutoff_ms) -> Result<bool>` and `load_github_overlapping_tool_items(session_id, at_ms)` for the opaque-create feed safety net.

Fourth, add `mj-transcript/src/github_actions.rs` (exported as `pub mod github_actions;` in `mj-transcript/src/lib.rs`):
- Reuse `mj-transcript/src/transcript.rs`'s `tree-sitter-bash` AST helpers (`wrapped_shell_script`, `shell_literal_text`, `command_source`, `tool_content_details`) to extract structured `DetectedGithubAction` records from any settled `ToolCall` + terminal outputs:
  - Skip failed calls (`ToolCallStatus::Failed` or terminal `exit_code != Some(0)` when an exit code is present) for command-based detection.
  - Walk every simple command in compound shell scripts (`&&`, `||`, `;`, `|`, subshells, env prefixes like `GH_REPO=owner/repo`, `bash -lc "..."`, `/usr/bin/gh`).
  - Recognize explicit **create** commands: `gh pr create` (skipping `--dry-run`, `--web`, `--help`/`-h`), `gh issue create`, `gh api` POST (explicit `-X/--method POST` or implicit via `-f`/`-F`/`--field`/`--raw-field`/`--input` without GET/HEAD/DELETE) to `repos/{owner}/{repo}/issues` or `repos/{owner}/{repo}/pulls` or GraphQL `createIssue`/`createPullRequest`, `curl` POST to same endpoints, and MCP tools (`create_issue`, `create_pull_request`).
  - Recognize explicit **comment / review** commands: `gh pr comment`, `gh issue comment`, `gh pr review` (all skipping `--web`, `--help`/`-h`), `gh api` POST to `repos/{owner}/{repo}/issues/{n}/comments`, `repos/{owner}/{repo}/pulls/{n}/comments` (including `/replies`), `repos/{owner}/{repo}/pulls/{n}/reviews`, or GraphQL `addComment`/`addPullRequestReview`/`addPullRequestReviewThreadReply`, `curl` POST to same endpoints, and MCP tools (`add_issue_comment`, `create_issue_comment`, `create_pull_request_review`, `add_pull_request_review_comment`, `add_comment_to_pending_review`, `create_and_submit_pull_request_review`).
  - Resolve `(owner, repo, number)` from: (1) output web/API URLs (`github.com` or `api.github.com`), (2) command URL argument or endpoint path, (3) command numeric argument + `-R`/`--repo`/`GH_REPO`/MCP `{owner, repo}`/session's single project repository. Also extract `github_event_id: Option<i64>` from `#issuecomment-{id}`, `#pullrequestreview-{id}`, `#discussion_r{id}`, or JSON `"id"` alongside a matching comment/review URL!
  - Recognize **opaque URL outputs** (for the feed-assisted creation safety net): when a settled non-failed tool is NOT a recognized read-only command (`gh pr view|list|diff|checks|status|checkout`, `gh issue view|list|status`, `gh search`, `gh repo view`, `git ...`, `rg`, `grep`, `cat`, `ls`, `curl` GET) and outputs a full `github.com/{owner}/{repo}/(issues|pull)/{number}` or `api.github.com/repos/{owner}/{repo}/(issues|pulls)/{number}` URL, emit `OpaqueUrlCandidate` so the watcher can check it against `github_seen_items` (`created_at` overlapping `[tool.created_at_ms - 1000, tool.last_changed_at_ms + 1000]` and `own_account`).

### Milestone 4: Rewrite `mj-github-watch` Service and `mj-daemon` Integration

In `mj-daemon/src/daemon/process.rs`:
- Simplify `GithubWatchSnapshot` (remove `jev: JevConfig` field) and `GithubWatchHost` (remove `push_public_notice`, which was only used by local student notices).

In `mj-github-watch/src/service.rs`:
- Remove `GithubClassifier`, `PreparedPair`, `ClassificationTarget`, `Student`, `Notices`, `classify_recorded_items`, `prepare_session_evidence`, `build_session_evidence`, `classify_for_session`, `session_digest_for_evidence`, and `MAX_CLASSIFICATIONS_PER_POLL`.
- Implement `resolve_subscription_owner(state: &State, actor_session_id: &str) -> Option<SessionRecord>`:
  - If `actor_session_id` is not a sub-agent (`!state.is_subagent_session(id)`): return that session if live/non-destroyed and `!no_github_events`.
  - If `state.subagents.get(id)` has `kind == SubagentKind::Worker && orchestrator`: return that orchestrator session if non-destroyed and `!no_github_events`.
  - If `state.subagents.get(id)` has `kind == SubagentKind::Worker && !orchestrator`: walk `parent_session_id` with cycle protection until reaching an orchestrator or top-level session, returning it if non-destroyed and `!no_github_events`.
  - For `SubagentKind::Reviewer`, `SubagentKind::Oracle`, or synthetic native-agent IDs: return `None`.
- Update `sessions_by_github_repo(state)` to include live top-level sessions AND live orchestrator sessions (excluding plain workers, reviewers, oracles, and `no_github_events` sessions).
- Structure each poll cycle cleanly in three deterministic stages:
  1. **Acquire active project repo feeds:** For every repo in `sessions_by_github_repo(&state)`, run `record_repository` + `reconcile_repository` (concurrently up to `REPOSITORY_CONCURRENCY`) so `github_seen_items` is up to date.
  2. **Scan newly settled session tool calls:** Iterate every non-destroyed session in `state.sessions` (including parked/stopped worker sub-agents!) whose `resolve_subscription_owner` is `Some(owner)` and `owner` has a live worker OR already owns active work (specifically: any non-destroyed owner whose `!no_github_events`!). Load `load_github_session_tool_batch(actor_id)`. Verify owner's `clear_ordinal` via `load_session_clear_state(&owner.id)` (defer if projection behind `/clear`). Skip tool items whose `last_changed_at_ms` precedes owner's `clear_boundary_ms` (when `actor_id != owner.id`) so pre-clear worker calls cannot re-subscribe a cleared parent. For each detected create/comment/review action:
     - Look up `(owner, repo, number)` in `github_seen_items`; if missing, fetch `GET /repos/{owner}/{repo}/issues/{number}` using the owner session's GitHub token (or repo token fallback), upserting into `github_seen_items`. On transient error/rate limit, abort advancing `actor_id`'s cursor so it retries next poll. On 404/410, skip and log at DEBUG.
     - Register subscription (`creator` with `subscribed_at = item.created_at`, or `participant` with `subscribed_at = floor_to_second_rfc3339(tool.last_changed_at_ms)`) + `github_watch_self_actions` atomically via `commit_github_watch_registration`.
     - For `OpaqueUrlCandidate`: check `github_seen_items` (matching `own_account` and `created_at` within `[tool.created_at_ms - 1000, tool.last_changed_at_ms + 1000]`). If matched, register `creator`! If the repo is one of `actor`/`owner`'s project repos and the tool completed within the last poll window (so the feed might not yet have observed it if the tool finished during/after step 1), do not advance cursor past this tool until the next poll's feed runs (track a one-cycle deferral in memory or via cursor vs repo `updated_at`!).
     - Advance `github_watch_tool_cursors` to `batch.next_cursor_ordinal` (strictly below any unsettled tool!).
  3. **Refresh non-project watched repos and poll all watch timelines:** Load `load_github_watched_repositories()`. For watched repos NOT in `sessions_by_github_repo(&state)` (cross-repo or stopped-session watches), refresh each watched item directly with `GET /repos/{owner}/{repo}/issues/{number}` (updating `github_seen_items`; treating 404/410 as unchanged/empty observation). Then run `poll_repository_timelines` for every watched repository, fetching `/timeline`, `/pulls/{n}` (when close-without-merge), and `/pulls/{n}/comments` (for all watched PRs!), and committing via `commit_github_timeline`.

Write focused integration and tricky-condition tests in `mj-github-watch/src/service.rs`, `mj-transcript/src/github_actions.rs`, `mj-store/src/database/schema.rs`, `mj-store/src/database/github_watch.rs`, and `mj-core/src/mailbox.rs` covering:
- Auto-watch on PR/issue create (`gh pr create`, `gh issue create`, `gh api`, MCP, opaque script) and comment/review (`gh pr comment`, `gh issue comment`, `gh pr review` with empty stdout, `gh api .../comments`, `curl`, MCP) on both new and pre-existing old items.
- Projection lag / unsettled tool race: tool starts in poll 1 (`settled = 0`) while item appears on feed, finishes in poll 2 (`settled = 1`) -> watch IS registered and never permanently missed.
- Hierarchy attribution: worker sub-agent create/comment subscribes its owning top-level session or orchestrator (never the worker), even when the worker parks before the next poll; orchestrator's own create/comment subscribes the orchestrator; `Reviewer`/`Oracle` never subscribes; `--no-github-events` on owner blocks subscription.
- Cross-repo watch: session in `acme/frontend` comments on `acme/backend#77` -> hydrates via `GET /repos/acme/backend/issues/77`, does NOT pull `acme/backend`'s full issue feed, and wakes the session on later replies.
- Multi-subscriber + self-action suppression: Session A creates PR #10 and Session B comments on PR #10 at `T2`; Session B does NOT get pre-`T2` comments, receives neutral wording (`"Comment on PR..."`), and when Session A's worker comments while A is idle and B is running a turn on the same GitHub account, A is NOT echoed and B IS woken!
- `/clear` race fencing (including pre-clear worker tool call after parent `/clear`) and session destroy/delete trigger cleanup.
- Migration 166 -> 167 preserving creator watches, dropping classifier-only interested watches and tables, enforcing compatibility floor 167, and v43 full ladder upgrade in `mj-cli/tests/daemon_startup.rs`.
- Decoupling from `[jev] enabled = false` and retiring legacy `[github.watch] local_inference`/`use_gpu` keys on config load/save.

### Milestone 5: Verification, Cleanup, Code Review, and Push

Run `node scripts/check-crate-boundaries.mjs`, `cargo fmt --check`, targeted `cargo clippy --all-targets -- -D warnings`, and targeted `cargo test` (outside the sandbox!) for every touched crate. Remove the obsolete project memory entry `github-classification-call-cut.md` and its index pointer in `MEMORY.md`. Update this ExecPlan's `Progress` and `Outcomes & Retrospective`. Commit all changes cleanly on `master`, invoke `mj-review` (`request_review`), resolve or override findings per policy, and push to `origin/master`.

## Concrete Steps

1. Milestone 1 (working directory: `services/jev-proxy`):
       npm run check && npm test && npm run deploy:dry-run
       npm run deploy
       curl -i -X POST -H 'Content-Type: application/json' -d '{}' https://mj-jev-proxy.eng-admin-a63.workers.dev/v1/github-item-glide
       curl -i -X POST -H 'Content-Type: application/json' -d '{}' https://mj-jev-proxy.eng-admin-a63.workers.dev/v1/github-item-verdict
       curl -i -X POST -H 'Content-Type: application/json' -d '{}' https://mj-jev-proxy.eng-admin-a63.workers.dev/v1/glide-turn-verdict
   Expect HTTP 404 (`{"error":"not_found"}`) on both removed GitHub routes and HTTP 400 (`{"error":"invalid_evidence"}`) on `/v1/glide-turn-verdict`.

2. Milestones 2-5 (working directory: repository root):
       node scripts/check-crate-boundaries.mjs
       cargo fmt --check
       cargo clippy -p brokk-mj-core -p brokk-mj-transcript -p brokk-mj-store -p brokk-mj-github-relevance -p brokk-mj-github-watch -p brokk-mj-client -p brokk-mj-server -p brokk-mj-daemon -p brokk-mj-tui -p brokk-mjolnir --all-targets -- -D warnings
       cargo test -p brokk-mj-core -p brokk-mj-transcript -p brokk-mj-store -p brokk-mj-github-relevance -p brokk-mj-github-watch -p brokk-mj-client -p brokk-mj-tui
       cargo test -p brokk-mj-server --lib
       cargo test -p brokk-mj-daemon --lib
       cargo test -p brokk-mjolnir --test daemon_startup
   Run all `cargo test` commands outside the sandbox (`BypassSandbox: true`).

## Validation and Acceptance

Acceptance requires all of the following observable proofs:
1. `services/jev-proxy` passes `npm run check`, `npm test`, and `npm run deploy:dry-run`, is deployed live, and returns HTTP 404 for `/v1/github-item-glide`, `/v1/github-item-verdict`, and `/v2/github-item-verdict` while `/v1/glide-turn-verdict` still validates requests normally.
2. Zero production references remain (outside `go/` and historical migration bodies 75-130) to `github_student`, `github_relevance`, `github_item_glide`, `github_item_verdict`, `github_watch_classifications`, `github_watch_classification_failures`, or `ettin-tokenizer.json`, while Guardian (`guardian_classifier`) compiles and passes its unit tests.
3. `node scripts/check-crate-boundaries.mjs` prints `Crate ownership boundaries verified.` and exits 0.
4. `[github.watch] enabled = true` with `[jev] enabled = false` still enables GitHub watching (`Config::github_events_enabled() == true`), and legacy `[github.watch]` keys `local_inference` and `use_gpu` deserialize cleanly and disappear on save.
5. All targeted tests pass, including the new regression tests for create/comment/review detection, unsettled-tool projection lag, top/orchestrator/worker hierarchy attribution (including parked workers), cross-repo hydration/polling, multi-subscriber per-recipient delivery and wording, exact self-action suppression, `/clear` fencing, and migration 166 -> 167 + v43 full ladder upgrade.
6. `mj-review` passes cleanly before pushing to `origin/master`.

## Idempotence and Recovery

- `services/jev-proxy` deployment is idempotent (`npm run deploy` deploys the current tree; rolling back is `git checkout` + `npm run deploy`).
- SQLite migration 167 runs in a single `BEGIN IMMEDIATE` transaction so a crash leaves the store intact at revision 166. All subscription writes (`INSERT ... ON CONFLICT DO UPDATE`), self-action lookups, and outbox inserts (`ON CONFLICT(event_key) DO NOTHING`) are idempotent across restarts and replays.
- Every automated test uses isolated temporary directories (`tempfile::tempdir()` or isolated `--instance`), never touching the host's default Mjolnir store or running daemon.

## Artifacts and Notes

Will record key deployment output, test counts, and review verdicts here as milestones complete.

## Interfaces and Dependencies

In `mj-core/src/relay.rs`:

    pub const RELAY_PARTICIPANT_COMMENT_PROTOCOL: u32 = 100;
    pub const RELAY_PROTOCOL_VERSION: u32 = RELAY_PARTICIPANT_COMMENT_PROTOCOL;

In `mj-core/src/github_reference.rs`:

    #[derive(Debug, Clone, PartialEq, Eq)]
    pub enum GithubUrlAnchor {
        IssueComment(i64),
        PullRequestReview(i64),
        ReviewComment(i64),
    }

    pub fn github_references(text: &str) -> Vec<GithubReference>;
    pub fn github_url_anchors(text: &str) -> Vec<(GithubReference, Option<GithubUrlAnchor>)>;

In `mj-transcript/src/github_actions.rs`:

    #[derive(Debug, Clone, Copy, PartialEq, Eq)]
    pub enum GithubActionKind {
        Create,
        Comment,
    }

    #[derive(Debug, Clone, PartialEq, Eq)]
    pub struct DetectedGithubAction {
        pub owner: String,
        pub repo: String,
        pub number: u64,
        pub kind: GithubActionKind,
        pub github_event_id: Option<i64>,
    }

    #[derive(Debug, Clone, PartialEq, Eq)]
    pub struct OpaqueGithubUrlCandidate {
        pub owner: String,
        pub repo: String,
        pub number: u64,
    }

    pub struct ToolGithubActions {
        pub actions: Vec<DetectedGithubAction>,
        pub opaque_candidates: Vec<OpaqueGithubUrlCandidate>,
    }

    pub fn extract_github_tool_actions(
        call: &agent_client_protocol::v1::schema::ToolCall,
        terminal_outputs: &[mj_core::transcript::TerminalOutputRecord],
        default_repo: Option<(&str, &str)>,
    ) -> ToolGithubActions;

In `mj-store/src/database/github_watch.rs`:

    #[derive(Debug, Clone, Copy, PartialEq, Eq)]
    pub enum GithubSubscriptionRole {
        Creator,
        Participant,
    }

    pub struct GithubWatchRegistration {
        pub owner: String,
        pub repo: String,
        pub number: i64,
        pub session_id: String,
        pub clear_ordinal: u64,
        pub role: GithubSubscriptionRole,
        pub subscribed_at: String,
        pub kind: String,
        pub title: String,
        pub url: String,
        pub created_at: String,
        pub self_action: Option<GithubSelfAction>,
    }

    pub struct GithubSelfAction {
        pub github_event_id: Option<i64>,
        pub started_at_ms: i64,
        pub completed_at_ms: i64,
    }

In `mj-github-relevance/src/lib.rs`:

    pub mod guardian_classifier;
    pub(crate) mod onnx_runtime;

In `mj-github-watch/src/service.rs`:

    pub trait GithubWatchHost: Send + Sync + 'static {
        fn github_watch_snapshot(&self) -> GithubWatchSnapshot;
        fn github_events_enabled(&self) -> bool;
        fn github_token_for_session(
            &self,
            session_id: &str,
        ) -> impl Future<Output = Result<Option<String>>> + Send;
    }

    pub struct GithubWatchSnapshot {
        pub enabled: bool,
        pub config: GithubWatchConfig,
        pub state: State,
    }
