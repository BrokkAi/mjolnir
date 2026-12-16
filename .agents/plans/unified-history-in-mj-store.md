# Unified Session History, Compact Tool Actions, Native Polling, and Usage Rollups in `mj.sqlite3`

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` from the repository root.


## Purpose / Big Picture

Today Mjolnir's session history, archiving, search, and native transcript indexing live in two large packages ported from the standalone Rust `brokk-sessionwiki 0.34.30` crate: `go/internal/brokksessionwiki/` (17,246 production lines, 15,636 test lines) and `go/internal/sessionwiki/` (8,867 production lines, 7,931 test lines), totaling 26,113 production lines (49,680 lines with tests) on `master`. Because SessionWiki was designed as an external command-line tool with no daemon or primary session store of its own, Mjolnir treats its own primary SQLite database (`mj.sqlite3`) as an external file scraped asynchronously into a second SQLite database (`~/.local/share/sessionwiki/index.db`) while preserving wire compatibility with standalone `brokk-sessionwiki 0.34.30` and maintaining a second, overlapping set of eight native-harness parsers alongside `go/internal/mjimport/` (4,622 lines of discovery and metadata code). Adding structured tool-call analytics, Python-sliced session reads, CLI history access, and project usage rollups on top of that dual-database architecture in `origin/agent/history-actions-and-usage` grew to 18,122 added lines across 168 files and 33 review rounds fighting witness tables, disposable cache rebuilds, foreign-writer invalidation, and cross-database races.

After this refactor completes, Mjolnir owns one unified durable history store directly inside `mj.sqlite3` alongside `session_contexts`, `session_turn_usage`, and `project_catalog`, drops ongoing wire compatibility with standalone `brokk-sessionwiki 0.34.30`, migrates existing `~/.local/share/sessionwiki/index.db` durable archives (`archive` + `tags` tables, filtered by instance ownership) automatically once in read-only mode on upgrade, and replaces `go/internal/sessionwiki/` and `go/internal/brokksessionwiki/` with one lean `go/internal/history/` package plus unified per-harness native parsers inside `go/internal/mjimport/` serving both `mj import` and best-effort background polling across all eight native harnesses (`claude`, `codex`, `antigravity`, `opencode`, `dsh`, `muse`, `kimi`, `grok`).

From a user and agent perspective, four concrete capabilities work seamlessly with immediate searchability for Mjolnir sessions and roughly 83-90% less code in the history/sync/archive/search/reporting engine (and ~66-70% combined reduction once all eight native harness formats are unified under `mjimport`):

1. Searchable compact tool-call history (`exit_code`, `signal`, frozen `duration_ms`, and redacted <=256-rune `command_preview`) survives turn-end `.mjtd` compaction, `.hel.zip` checkpoints, `mj destroy`, and `archive_after_days` without retaining massive raw tool outputs, while live and suspended calls still support bounded on-demand full input/output drill-down from `.mjtd`.
2. Agents via `mj-memory` MCP and operators via `mj history` get unified session listing and FTS5 search (`--project`, `--since`, `--until`, optional query), Python-style sliced reads and single-call structured summaries (`read_session(session_id, slice_begin, slice_end, aggregate, ...)`), and progressive-disclosure action queries (`query_actions` / `mj history actions` / `mj history action <id>`).
3. Operators get project, workspace, date-range, and top-N-expensive-sessions rollups via `mj usage` (`--project`, `--workspace`, `--since`, `--until`, `--top`) that include destroyed-but-retained root sessions and recursive children, and explicitly separate provider-reported USD ticks, API-equivalent estimates on subscription plans, and missing-cost coverage gaps.
4. Native sessions created outside Mjolnir across all eight supported harnesses continue to be discoverable for `mj import` and searchable via best-effort background polling into `mj.sqlite3` with zero release gap during migration and zero SessionWiki witness/reconcile/dual-DB machinery.

You will be able to observe this working end-to-end in an isolated daemon (`go/bin/mj --instance history-v2-smoke` with private `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, `HOME`, and `XDG_DATA_HOME`): running a session with failing and slow tool calls, inspecting it immediately with `mj history search`, `mj history read <id> --begin -1`, `mj history summary <id>`, `mj history actions --failed`, and `mj history action <action_id> --output --output-limit 4096`, then destroying the session and confirming that `mj history search`, `mj history read`, `mj history summary`, `mj history actions`, and `mj usage --project <dir> --top 5` all continue returning complete results under the exact same stable `action_id` while `mj history action` reports structured warm-detail unavailability and `mj.sqlite3` contains no raw tool payload bloat.


## Progress

- [x] (2026-12-15 16:22Z) Audited `master` (`eea01fb`), `go/internal/brokksessionwiki/`, `go/internal/sessionwiki/`, `go/internal/store/`, `go/internal/transcript/`, `go/internal/mjimport/`, daemon/server/CLI/TUI/Web/MCP consumers, and the `history-actions-and-usage` design and 33-round review log.
- [x] (2026-12-15 17:27Z) Confirmed the three product scope decisions with the user: (1) drop standalone `brokk-sessionwiki 0.34.30` shared-DB compatibility with one-time read-only migration of existing `index.db`; (2) keep best-effort background polling of native sessions; (3) preserve all eight native harnesses (`claude`, `codex`, `antigravity`, `opencode`, `dsh`, `muse`, `kimi`, `grok`).
- [x] (2026-12-15 17:32Z) Collected exact repository anchors for schema revision 204, `ProjectionPage.Flush`, `deleteSessionRowsInTx`, `RelayProtocolVersion = 120`, HTTP/MCP/TUI/Web/Desktop/Controller consumers, import boundaries, and all eight native harness formats.
- [x] (2026-12-15 17:40Z) Authored initial ExecPlan in `.agents/plans/unified-history-in-mj-store.md` and submitted it to Oracle for architectural review (2 oracles: `gpt-6.3-astra` and `fable`).
- [x] (2026-12-15 18:10Z) Incorporated all verified findings from both Oracle reviews into this revised ExecPlan (mutation-driven projection keyed by `(session_id, item_key)` instead of `flushed_pos`/`update_ordinal`; `SAVEPOINT` failure isolation; `AGENTS.md`-compliant schema with integer ms timestamps, payload-last columns, no enum `CHECK`s, no `baseline.sql` edit, breaking floor bump at cutover; `history_native_ownership` table; archive-only instance-filtered legacy import reading 237 MB instead of 17.9 GB; item-bounded backfill + latency benchmark; zero-gap milestone reordering keeping `/api/v1/wiki/*` routes and existing archive protections; non-colon IDs for web UI compatibility; checked `uint64` single usage evaluator; `controller/migrate_*.go` and `desktop/src/app/Pages.tsx` coverage).
- [x] (2026-12-15 18:40Z) Updated ExecPlan per user decision: history (including `history_actions`) is strictly top-level sessions only (no child action rows, no `--parent` child merging), while `spawn_*` tool calls (e.g., `spawn_worker`, `spawn_orchestrator`, `spawn_agent`) retain their entire redacted JSON parameters forever in `ToolCallPresentation.RetainedParams` and `history_actions.params_json`.
- [x] User go-ahead to begin Milestone 1 implementation.
- [x] Milestone 1: Compact tool-action metadata, shared privacy/redaction policy, and independent `mj usage` rollups with unified `uint64` valuation.
- [x] Milestone 2: `mj.sqlite3` next-free schema revision, mutation-driven history projection inside `SAVEPOINT`, bulk-replacement/destroy/checkpoint-only hooks, `history_native_ownership`, item-bounded backfill, and scaled latency/WAL benchmark.
- [x] Milestone 3: Unified `go/internal/history/` query engine, best-effort native polling, Relay Protocol 124, `mj-memory` MCP v3, `/api/v1/history/*` HTTP routes, `mj history` CLI, and backend swap behind `/api/v1/wiki/*` + `archive.go`.
- [x] Milestone 4: Cutover — stop old `index.db` writes, run one-time read-only legacy `archive`+`tags` importer, raise `minimum_compatible_version` floor, update `controller/migrate_*.go`, and delete `go/internal/sessionwiki/` plus `brokksessionwiki` index/sync/query code.
- [x] Milestone 5: Incrementally unify all eight native harness readers + fixtures inside `go/internal/mjimport/` (preserving every harness format invariant) and delete `go/internal/brokksessionwiki/`.


- [x] Updated user documentation in all four locales. Added regressions for malformed legacy archives, native adoption and reclassification, independent child archiving, native ID search, ranking, and default versus open-ended slices.

## Surprises & Discoveries

- 2026-12-15. On Linux, `BenchmarkHistoryProjection` used a 2.2 GB store created by the revision-204 build (200 other sessions and one 7,500-message session with 300 KB inline tool outputs). A test overlay reused that database for the upgrade, with 250 writer commits and concurrent FTS queries. Revision 204 queue p95/p99 was 0.172/0.479 ms, commit p95/p99 1.159/3.655 ms, peak sampled WAL 4,120,032 bytes, drain 0.480 ms, and maximum RSS reported by time for the build and run 968,608 KiB. Decoding 16 rows on the writer initially raised queue p99 to 1,264 ms. Moving decoding onto a read snapshot and checking row identities at commit reduced queue p95/p99 to 0.193/0.369 ms and commit p95/p99 to 3.366/4.164 ms. Peak sampled WAL was 12,166,392 bytes, drain 0.658 ms, RSS 1,001,164 KiB. FTS integrity passed. The live samples cover the start of backfill. The development build ran on a shared machine, so treat small differences as indicative.

- Observation: `materialized_transcript_items.update_ordinal` is NOT a monotonic mutation sequence for all item kinds. `core/transcript.go:1294-1310` forbids `LatestContentEventOrdinal` on non-agent items, `store/database_state_io.go:973-992` stores `position` for them, and finishing a stream or failing a tool in `transcript/projection_session_update.go:534-550,577-590` need not advance any content ordinal. Furthermore, parallel tools settle out of position order, settled items can be removed (`projection_observation.go:1124`, `projection_terminals.go:327,433`), and bulk replacement (`writeMaterializedSession` in `store/database_state_io.go:781-925`, `SaveImportedSession`, session reset in `database_session_create.go:353-360`) bypasses `ProjectionPage.Flush` entirely.
  Evidence: Oracle 1 & Oracle 2 reviews verified directly against `core/transcript.go:1294-1310`, `store/database_state_io.go:781-992`, and `store/database_materialized.go:2868-3083,3152,3312-3500`. This killed the v1 `flushed_pos`/`flushed_update_ordinal` append design in favor of mutation-driven upsert/delete keyed on `(session_id, item_key)`.

- Observation: `AGENTS.md:602-630` enforces strict SQLite schema and migration rules that our v1 DDL violated: (1) do not put evolving enums in SQLite `CHECK(col IN (...))` constraints (validate in Go code); (2) keep large `TEXT`/`BLOB` payload columns last on every new table; (3) never mirror post-185 migrations into `baseline.sql` (fresh stores start at revision 185 and run the migration ladder in `store/database_schema.go:1072-1080,7062-7098`); (4) classify a migration as breaking and raise `minimum_compatible_version` whenever an older writer could destroy or update data without preserving the new durable tables; (5) keep startup migrations O(1) and run backfills in cancellable item-bounded batches (as `BackfillToolDetailsBatch` does at `database_materialized.go:1670-1678`).
  Evidence: Direct read of `AGENTS.md:602-630` and `store/database_schema.go:312-325,1034-1036,1072-1085`.

- Observation: Read-only measurements on the host's live `index.db` and `mj.sqlite3` (Oracle 2) revealed concrete production scale and exact legacy partitioning:
  - Live `index.db` is 17.9 GB (13.3 GB free pages), holding 13,590 Mjolnir rows (8,995 under default instance's `sessions/` root and 4,595 from named instances). Every one of the 4,163 archived default-root rows has a matching `archive` row, while all 4,832 live default-root rows exist in `mj.sqlite3`'s `sessions` table. Total `archive` JSON is only 237 MB (vs 17.9 GB file), plus 408 archived Claude and 12 archived Kimi rows, and 55 legacy rows have NULL `started` timestamps plus mixed-precision RFC3339 strings.
  - Live `mj.sqlite3` is 29.7 GB (557 MB WAL), with ~4,900 live top-level sessions (~3.3M messages; largest single session has 7,652 messages), 114,632 `session_contexts` (of which 105,034 are sub-agent children), and 14,011 rows in `session_native_conversations` (84 released after `/clear`, 21 live Claude rows).
  Evidence: Oracle 2 live-host probe + `store/data/database/baseline.sql:1248-1278`. This reshaped the legacy importer (read `archive` + `tags` only, filtered by instance root, using `INTEGER` ms nullable timestamps), backfill batching (item-bounded, never 25-session batches), and `history_native_ownership` (persisting released and child native IDs across destroy).

- Observation: `controller/controller_lifecycle.go:3825-3844,4322-4343` deletes `.hel.zip` checkpoint archives before calling `DeleteSession`, so a stopped checkpoint-only session (no `materialized_transcript_items` yet) would lose its only transcript copy if history capture ran solely inside `deleteSessionRowsInTx`. Also `sessionwiki/sessionwiki.go:3578-3892` and `daemon/daemon_resume.go:1042-1227` enforce rich archive-eligibility checks (environment ownership, dependent children, `ResumeWithParent`, checkout state, published branches, filesystem space) that must be preserved intact rather than replaced with a naive SQL query.
  Evidence: Oracle 1 §1 verification against `controller/controller_lifecycle.go` and `sessionwiki/sessionwiki.go:3578-3892`.

- Observation: `web/src/stores/useUiStore.ts:100,107,164` rejects colon-bearing session/wiki IDs in URL/route handling, `web/src/features/resume/WikiPanel.tsx:58-89` consumes UTF-16 JS string offsets for highlights, and `desktop/src/app/Pages.tsx:43` routes `<ResumeView ... wikiId={route.wikiId} />`. Therefore native session IDs and action IDs must never contain `:` (use `native-<harness>-<id>` or URL-safe base64url), and keeping existing `/api/v1/wiki/*` routes backed by `go/internal/history/` preserves TUI, Web, and Desktop compatibility with minimal UI churn.
  Evidence: Direct inspection of `desktop/src/app/Pages.tsx:43` and Oracle 1 & Oracle 2 findings on `useUiStore.ts` and `WikiPanel.tsx`.

- Observation: `controller/migrate_protocol.go:97-122,348-404,525-540`, `migrate_orchestrator.go:46-48,113-121,562-579,725-777`, `migrate_transfer_sender.go`, and `migrate_transfer_receiver.go` explicitly carry `session_wiki` transfer fields and rely on `core/config_layout.go` classifying the `sessionwiki` directory. Removing `layoutSessionwiki` from `config_layout.go` would cause `mj migrate` to copy the abandoned directory as unknown data.
  Evidence: Direct `rg` verification of `go/internal/controller/migrate_protocol.go` and `migrate_orchestrator.go`.

- Observation: `core/usage.go:81-86` defines `session_provider_cost` as a cumulative per-session amount in its own currency (not per-turn USD ticks), and `store/database_usage.go:61-87,518-861,1033-1047` already implements checked `uint64` whole-turn valuation and coverage accounting. Reusing one checked `uint64` evaluator across single-session `mj usage`, `read_session(aggregate=true)`, and `LoadUsageRollup` prevents currency mixing, double-counting, and `int64` overflow bugs.
  Evidence: Oracle 1 §6 verification against `core/usage.go:81-86` and `store/database_usage.go`.

- Observation: `core/mjolnir_mcp.go:141-190,218-239` only recognizes DSH spaced tool titles for `mj-agents` and `mj-review`, while `brokksessionwiki/tool_summary_mjolnir.go:17-47,119-126` drops separate Codex server identity for `mj-memory`/`mj-util`. All four protected Mjolnir MCP servers must be recognized from structured namespaces and spaced titles before truncation, failing closed on unknown tools of a protected server.
  Evidence: Oracle 1 §5 verification against `core/mjolnir_mcp.go` and `brokksessionwiki/tool_summary_mjolnir.go`.


## Decision Log

- 2026-12-15. Global search returns one excerpt and the total match count per session. Scoped search returns every matching message across pages. Session and message boundaries replace row offsets. Both search modes use session creation order, fixed at first insert. Native and legacy sessions use the first recorded start or end time. Filters still use the current interval. The reader owns the default page size so it can return a continuation beyond the first 20 messages. Resume details use the same live metadata as search.

- 2026-12-15. Keep DeleteSession savepoint isolation. Before unlinking a verified checkpoint that holds the only transcript, propagate failures to commit it. Forced removal can still discard an unverifiable checkpoint. Undated native actions retain NULL timestamps and match date filters by session overlap. Worker replies keep index_state beside data.

- 2026-12-15. Backfill reads start after the last materialized clear boundary. The writer also observes that boundary before the first batch or a concurrent live mutation. Legacy archives from an earlier host root qualify through a matching session context. Tests cover a late clear and a relocated archive alongside an unrelated instance.
- 2026-12-15. File readers expose the embedded ID observed during parsing. Polling rejects changed identities, checks child markers in the same pass and delays disappearance reconciliation for a harness when an unidentified new file could be a moved session. The last good rollout remains live even when the new header is unreadable and a stale database copy exists. This removed the separate eligibility scan.

- 2026-12-15. Report each failed native refresh through the sync outcome while continuing with other sessions. Preserve the previous source identity when a damaged bridge file has no readable ID. The JSON decoder skips unknown fields and streams DSH messages individually. A 268,767,636-byte DSH bridge fixture with the embedded ID after the array indexed in 3 seconds. A separate 279,815,384-byte Codex fixture with 2,050 paired commands retained 30,922 bytes of previews and spawn parameters across 2,056 actions, with 3,670,928 bytes for the database and WAL combined.
- 2026-12-15. Check container project ambiguity among the explicitly selected sessions, so an exact ID can disambiguate two bundles using the same checkout path.

- 2026-12-15. The user selected full streaming reads. File-backed JSONL sessions now use the same record iterator for import and polling, including concatenated zstd frames. Each pass retains conversation text and compact tool data. Spawn inputs retain their complete redacted parameters. The old head and tail previews and extra passes for edit provenance were removed. An isolated daemon indexed a 268,874,704-byte rollout and found the middle message and spawn brief.
- 2026-12-15. Reconcile native IDs from a complete inventory after other sources have had a chance to claim them. This covers reuse of the same path for a new thread. Continue action queries after the last timestamp and action key so inserts do not duplicate earlier results. A capped per-message preview lets later messages share a page.

- 2026-12-15. Reconcile missing native identities once after all readers finish. A thread that moved to an incomplete archive keeps its last complete live row. SQLite row-limit overflow cannot replace a full transcript. Added a move regression covering partial input, successful recovery, SQLite fallback and reclassification as a child.
- 2026-12-15. Legacy reads convert their original message boundary into a role-filtered position and return absolute `start` or `before` continuations. V3 reads use the same page packing loop with signed filtered slices. Tested forward, backward, between-message and within-message continuations with Unicode text.

- 2026-12-15. Each native ID has one reader per poll. Active Codex rollouts take precedence across profiles, followed by archived rollouts, then SQLite. Claiming the header ID before parsing protects cached and incomplete rollouts without a second directory walk. Reclassification hides the ID across source changes.
- 2026-12-15. The legacy worker methods keep absolute message continuations, literal matching, Markdown briefs and wiki rows. New action detail limits apply to each ordinary input and output after redaction. A truncated JSON value is returned as a string preview with `input_truncated`, while full retained spawn parameters are independent of that limit.

- 2026-12-15. The user selected reader-reported completeness. Readers can return recoverable messages for inspection while flagging malformed source records. Polling keeps the previous transcript and change token until a complete read succeeds. Shared stores supersede stale files. An inaccessible root cannot establish that a conversation disappeared.
- 2026-12-15. Keep action IDs for settled Mjolnir items restored under the same stable ID. Native readers share only a message position, so each successfully replaced transcript gets fresh action IDs. A skipped or failed read preserves the previous IDs.
- 2026-12-15. The source migration now finishes the read-only legacy import under the controller guard. The destination receives history inside the main database. The SSH tests cover a locked destination index and restarting interrupted publication.

- Decision: Store durable session history directly inside `mj.sqlite3` (next free schema revision) instead of a second SQLite database, and drop ongoing wire compatibility with standalone `brokk-sessionwiki 0.34.30`.
  Rationale: Eliminates the entire dual-database sync stack (`MjolnirAdapter`, `WikiIndexer` generations/epochs/watch, `sessionwiki_resume.go`, `IndexBeforeDestroy`, `sessionwiki_tags.go`, witness tables, disposable cache rebuilds, duplicate `archive.transcript` JSON blobs, and cross-DB snapshot skew). `mj history` replaces the standalone CLI, and a one-time read-only background importer migrates existing `index.db` archives safely.
  Date/Author: 2026-12-15 / User + Parent (endorsed by Oracle 1 & Oracle 2).

- Decision: Replace the v1 `flushed_pos`/`flushed_update_ordinal`/mutable-`msg_index` flush with mutation-driven upsert/delete keyed on `UNIQUE(session_id, item_key)` and ordered by `(sort_pos, item_key)`, projecting directly from in-memory settled mutations inside `ProjectionPage.Flush()` (and bulk replacement/reset/import hooks) wrapped in a SQLite `SAVEPOINT`.
  Rationale: Fixes all four correctness bugs found by both Oracles (non-monotonic `update_ordinal` on non-agent items, out-of-order parallel tool settles and late terminal attaches, `TranscriptMutationRemove` staleness, and `writeMaterializedSession` rewind/bulk replacement), avoids re-reading huge uncompacted `body_json` on the single writer, and guarantees a history error can never abort an operational destroy or stall session projection. Public 0-based `i` indices are computed at read time over ordered visible rows.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §1 & Oracle 2 #1-#2).

- Decision: Conform strictly to `AGENTS.md:602-630` schema rules: use next free schema revision, do not touch frozen `baseline.sql` (revision 185), omit SQLite `CHECK(col IN (...))` enum constraints (validate in Go), place large `TEXT` payload columns last, store all timestamps as nullable/non-null `INTEGER` Unix milliseconds, narrow FTS5 update triggers to `AFTER UPDATE OF text ... WHEN OLD.text IS NOT NEW.text`, never use `INSERT OR REPLACE` on `history_messages` or `history_sessions`, and advance `minimum_compatible_version` (breaking migration) at Milestone 4 cutover when `mj.sqlite3` becomes the sole authoritative history store.
  Rationale: Satisfies every repository schema/migration invariant, fixes 55 real legacy NULL timestamps and mixed-precision RFC3339 sort hazards, prevents FTS5 orphan/cascade corruption, and prevents an older daemon writer from destroying sessions without flushing history once `index.db` writes stop.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §2 & Oracle 2 #2, #6, #7).

- Decision: Add a durable `history_native_ownership(harness, native_id, session_id)` table (using `core.NativeIdentityKey`, folding `muse`/`muse-native`), populated at flush and copied from `session_native_conversations` and `sessions.native_session_id` at destroy (for both top-level and child sessions), and use colon-free deterministic IDs (`native-<harness>-<id>` / URL-safe opaque action keys).
  Rationale: `session_native_conversations` cascades on destroy, so released `/clear` conversations and destroyed sub-agent native conversations would otherwise reappear as foreign polled sessions. Colon-free IDs preserve `web/src/stores/useUiStore.ts:100,107,164` route validation and guarantee stable action IDs that do not change across live -> archived transitions or SQLite rowid reuse.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §4-§5 & Oracle 2 #4).

- Decision: Import legacy `index.db` from `archive` + `tags` ONLY (using `core.SessionIndexDBPath()`, filtered by this instance's `sessions/` root for Mjolnir rows and archived-only native rows, decoding 2/3-tuples and discarding tuple element 3), using item-bounded batches (<=500 messages/tx), a generation-numbered completion marker, and exposing `index_state: "ready" | "backfilling"` in query responses until both live backfill and legacy import finish.
  Rationale: Live host inspection showed `archive` is 237 MB vs 17.9 GB total `index.db` and partitions cleanly with live `sessions`; filtering by instance root gives default and named instances their exact own history without cross-polluting labs; item-bounded batches prevent multi-thousand-message sessions from blocking the single SQLite writer; exposing `index_state` prevents "no results" during backfill from being mistaken for an empty index.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §3 & Oracle 2 #3).

- Decision: Keep best-effort background polling for all eight native harnesses (`claude`, `codex`, `antigravity`, `opencode`, `dsh`, `muse`, `kimi`, `grok`), wiring the poller in Milestone 3 over the existing `brokksessionwiki` adapters first (with poll-on-open for Resume/Import) and unifying the eight harness parsers inside `go/internal/mjimport/` in Milestone 5.
  Rationale: Eliminates the Milestone 3-to-5 release gap where native indexing would otherwise vanish between nightly builds, separates the highest-risk 8-format parser consolidation from the database cutover, and preserves all eight harnesses with zero regression.
  Date/Author: 2026-12-15 / User + Parent (reordered per Oracle 1 §7 & Oracle 2 #5).

- Decision: Keep existing `/api/v1/wiki/*` HTTP routes, client types, `[sessionwiki]` config key, and archive-eligibility/lifecycle rules (`sessionwiki.go:3578-3892`) intact while swapping their backing store to `go/internal/history/`, adding `/api/v1/history/{search,read,actions}` and `/api/v1/usage/rollup` only for new capabilities, and retaining a pre-destroy lifecycle hook for checkpoint-only sessions before `.hel.zip` removal.
  Rationale: Eliminates unnecessary churn across TUI, Web, Desktop (`desktop/src/app/Pages.tsx`), settings schema, and config migrations; preserves title/project Resume tab matching, held-vs-active `SessionTextSearch`, UTF-16 JS highlight offsets, checkout/child archive safety, and checkpoint-only transcript survival while still dropping `.hel.zip` action-detail drill-down.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §1, §3 & Oracle 2 §5).

- Decision: Keep all four history tables (`history_sessions`, `history_messages`, `history_messages_fts`, `history_actions`) strictly top-level sessions only (dropping `--parent` / `include_subagents` child merging), with one targeted exception: retain the entire redacted JSON parameters of `spawn_*` tool calls (`spawn_worker`, `spawn_orchestrator`, `spawn_agent`, or any tool whose canonical name begins with `spawn_`) forever in `ToolCallPresentation.RetainedParams` and `history_actions.params_json`.
  Rationale: Persisting child tool calls across ~105k children averaging hundreds to thousands of calls each would add tens of millions of rows (6-40 GB), defeating archive compactness. Keeping `history_actions` top-level only makes `history_actions.message_id NOT NULL REFERENCES history_messages(id) ON DELETE CASCADE`, removes all dual live-child filter code and `omitted_purged_children` complexity, and retaining full redacted `spawn_*` parameters preserves the exact delegated briefs/specs on the top-level session after children are purged while remaining tiny (a handful of calls per parent session). Protected-MCP withholding still applies to all other `mj-agents`/`mj-review`/`mj-memory`/`mj-util` calls and to `spawn_*` raw tool outputs after `.mjtd` expiry.
  Date/Author: 2026-12-15 / User + Parent.

- Decision: Read live session metadata (`title`, `profile`, `target`, `bundle_id`, `project`) via `LEFT JOIN sessions` / `session_contexts` / `project_catalog` while a session is operational, freezing a snapshot onto `history_sessions` only at destroy, and never storing a redundant `bundle_id` copy on `history_sessions`.
  Rationale: Avoids stale metadata on Move, profile switch, ACP title updates, or `RebindSessionBundle`, and guarantees `mj history` and `mj usage` resolve project identity through the exact same `session_contexts` + `project_catalog`/`project_aliases`/`project_locations` join.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §2 & Oracle 2 #3, §5).

- Decision: Reject `role` when `aggregate: true` on `read_session`, allow `offset > 0` only on a single-message slice, carry packing direction explicitly in slice continuations, and reuse the existing `sessionwiki` transcript visibility and `/clear` context-reset rules (including `transcript.IndexedToolCall` formatting for archive restore).
  Rationale: Prevents misleading partial-role aggregate summaries, avoids backward-continuation gaps, preserves `/clear` privacy boundaries across FTS/reads/actions/restore, and preserves archive-restore parsing without format drift.
  Date/Author: 2026-12-15 / Parent (from Oracle 1 §1, §5 & Oracle 2 §4).


- 2026-12-16. The user chose to stream full native history and keep the last successful read on incomplete input. Keep the existing best-effort poller and the import picker’s identity rules, including Claude filename IDs. Do not add special handling for hypothetical manual edits. Reuse the same incomplete-scan signal across roots of a harness.

## Outcomes & Retrospective

The implementation uses store revision 211 and relay 124. The retained watch protocol still exposes progress for native polling. Native readers and fixtures live in `mjimport/nativeparser`, shared by import, history and the resume dialog. The old packages have been removed. The parser and format fixtures account for much of the retained code, so the original 90% estimate does not hold for the entire subsystem. The isolated daemon retained redacted spawn input across restart. Synthetic usage totals for the root, its descendants together with the root, and both projects were 10, 60 and 100 tokens. The build, switch checks, linter, documentation, focused race tests and SSH migration checks passed. In an isolated instance a 415,379,456-byte Codex SQLite thread previously failed at the 200,000-row cutoff. The streaming reader indexed the final message at row 200,001 in 2.76 seconds. A temporary SQLite trigger blocking live backfill produced one retry notice and the running daemon completed backfill after removal. A regression test reproduced loss of the last action during an unreadable archive scan before the fix. The revision 209 merge preserves the upstream migrations for work completion, review runs and decision questions and the relay gate for protocol 122. Compared with upstream db960d837f the net reduction in production Go is 8,143 lines. Legacy tool summaries from protected servers are replaced before full-text indexing. GET import searches use the previous dashboard’s supported sources, and an empty POST listing admits no rows.


## Context and Orientation

Mjolnir is a pure-Go (`CGO_ENABLED=0`) program under `go/` with two binaries: `go/cmd/mj` (CLI, TUI dashboard, and the persistent control-plane daemon `mj daemon-run`) and `go/cmd/mj-worker` (data-plane worker running one per active session, locally, in a container, or over SSH/EC2). Build runnable binaries with `go/scripts/build.sh` and run fast tests/vet with `go/scripts/go-dev test <pkg>` and `go/scripts/go-dev vet ./...` (package paths relative to `go/`; note `go test` must run outside the restricted sandbox because tests use loopback TCP and Unix sockets). Validate localization strings with `go -C go/scripts/l10ncheck run . ../..`. Never test against the host's default instance or default `~/.local/share/sessionwiki/index.db`; always isolate with `--instance <name>`, `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, `HOME`, `XDG_DATA_HOME`, and pinned profiles.

Here is how the relevant subsystems are structured on `master` (checked against `eea01fb`):

1. **Primary daemon store (`<data_dir>/mj.sqlite3`) and cold `.mjtd` tool-detail files (`<data_dir>/tool-details/<session_id>.mjtd`).**
   Owned by `go/internal/store/`. Driver is pure-Go `modernc.org/sqlite` (`go.mod:46`), compiled with FTS5 (`database_schema.go:3800-3855`). Connections run in WAL mode with `foreign_keys = ON`, `synchronous = FULL`, `busy_timeout = 5000`, and `SetMaxOpenConns(1)` (`database_schema.go:132-151,494-495,987-1045`). All daemon writes serialize through the unexported `submitDatabaseWrite` queue (`database_writer.go:739-749`); `openReadSnapshot` (`database_materialized.go:270-287`) is also unexported, and current wrapper reads use `context.Background()` (`database_schema.go:182-215`), so new history reads require an exported context-aware read snapshot helper in `store`. Fresh databases load frozen revision-185 `data/database/baseline.sql` (`database_schema.go:1072-1080,7062-7098`) and apply forward migrations in `database_schema.go` up to `schemaVersion` (revision `204` at `eea01fb`; always take the next free revision when landing because `origin/master` may advance).
   Operational sessions live in `sessions` (`baseline.sql:807-835`), referencing `session_contexts` (`baseline.sql:17-22`). Cascading from `sessions` are `materialized_sessions`, `materialized_transcript_items` (`baseline.sql:80-91`), `session_checkpoints`, `session_native_conversations` (`baseline.sql:1248-1278`), and `prompt_history` (via trigger; FTS5 table is `prompt_history_text` with `AFTER UPDATE OF text` triggers at `baseline.sql:706-734`). Surviving `DeleteSession` (`database_sessions.go:4030-4084`, plus multi-session delete at `:4127` and retired-harness cleanup at `database_retired_harnesses.go:286`) are `session_contexts`, `session_turn_usage`, `session_provider_cost`, `subagent_accounting`, `session_turn_selections`, and the project tables (`project_catalog`, `project_aliases`, `project_session_aliases`, `project_locations`, `baseline.sql:483-553`). Note `project_locations` has `(host, directory BLOB, checkout_root BLOB, repository_root BLOB, identity_json)` with no `bundle_id` column, and bundle rebinding updates `session_contexts` (`database_projects.go:233-240,280-282,347,530-536`).

2. **Transcript projection, bulk replacement, and tool compaction.**
   Owned by `go/internal/core/transcript.go`, `go/internal/transcript/`, and `go/internal/store/database_materialized.go` / `database_state_io.go`. Live ACP updates mutate items in `projection_session_update.go:161-176,274-279,534-590,624-633`, call `enrichSettledTool` (`transcript/transcript.go:187-244`) on completed/failed tool calls, and commit coalesced upserts, removes (`TranscriptMutationRemove`), and `p.pendingTurns` inside `ProjectionPage.Flush()` (`database_materialized.go:3152-3153,3312-3338,3448-3545,3628-3675`). Bulk replacement / restore / import / reset paths (`writeMaterializedSession` in `database_state_io.go:781-925`, callers at `database_materialized.go:2868-3083` and `database_sessions.go:41-69`, `SaveImportedSession` in `mjimport/import_native_import.go:705-719`, reset in `database_session_create.go:353-360`) replace transcript rows directly outside `ProjectionPage.Flush`. At idle, `session_manager_standalone.go:1600-1626` invokes `SpillAndTrimSettledToolsVersioned`, running `CompactToolCallForRetention` (`transcript.go:251-325`) to spill pre-trim JSON >4 KiB into `<data_dir>/tool-details/<session_id>.mjtd` (`database_tool_details.go:22-280`). `LoadToolCallDetail` (`database_materialized.go:1814-1870`) and `LoadNativeAgentToolCallDetail` (`database_native_agents.go:441-481`, `staging = 0` committed rows only) hydrate single items until `.mjtd` is unlinked after `DeleteSession`.

3. **Legacy SessionWiki integration (to be retired).**
   `go/internal/brokksessionwiki/` (17,246 prod / 15,636 test LOC) ports Rust `brokk-sessionwiki 0.34.30` (`~/.local/share/sessionwiki/index.db`, schema 10, durable `archive`/`tags`/`notes`/`summaries`/`meta`, disposable `files`/`messages`/`msgs`, plus 12 adapter registrations across 8 native harness families). `go/internal/sessionwiki/` (8,867 prod / 7,931 test LOC) wraps it with `MjolnirAdapter`, `WikiIndexer`, resumable cursors, `IndexBeforeDestroy`, `sessionwiki_tags.go`, `sessionwiki_top_level.go`, `sessionwiki_search_tabs.go`, `sessionwiki_history.go`, `sessionwiki_search_history.go`, and archive selection/restore (`sessionwiki.go:3578-4104`). Note `sessionwiki.go:571-606,683-687,906-919,963-976` defines the canonical Mjolnir transcript projection rules (including `/clear` context resets, hidden context stripping via `transcript/summary.go:51-61` and `core/transcript.go:1719`, system/plan/thought/mailbox/terminal handling, and `transcript.IndexedToolCall` formatting used by archive restore at `:4021-4066`).

4. **Worker `mj-memory` MCP, relay, HTTP API, CLI, TUI, Web, Desktop, and `mj migrate`.**
   - MCP & relay: `go/internal/core/history.go:20-516` (1 MiB response bound, 60s timeout, strict JSON decoding, non-pointer `start`/`limit` with default 20, sealed `HistoryQuery` variants including protocol-1 legacy variants `SearchSessions`, `GetSessionBrief`, `SearchSession`), `core/relay.go:362-367` (`RelayProtocolVersion = 120` at `eea01fb`, `RelayMinProtocolVersion = 1`), `core/session_instructions.go:252` (`HistoryGuidance`), `workermcp/memory_mcp_history.go`, `worker/worker_runtime_history.go:84-190`, `sessionruntime/session_manager_standalone.go:60-63` (`HistoryExecutor` callback; forbidden import edge `sessionruntime -> sessionwiki` in `logfmt/import_boundaries_test.go:49-52`), wired in `daemon/daemon_process_run.go:594`.
   - Daemon & HTTP: `daemon/daemon.go:379`, `daemon_state.go:416-662,945`, `daemon_resume.go:114-117,935-1260`, `daemon_terminal_repositories.go:142-145`, `server_runtime_api.go:249-255,706-729,5950-5994`, `server/server_api_routes.go:268-276`, `server_api_sessions.go:879-1137`, `client/http_sessions.go:202-330`, `client/daemon.go:475-879`, and `/api/v1/sessions/text-search` (`client/http_terminal.go:195-200`).
   - UI & CLI: `go/internal/tui/resume.go`, `tui/wiki_sync.go`, `tui/wizards_dashboard_resume.go`, `cli/dashboard_io*.go`, `cli/dashboard_chat_tasks.go`, `cli/dashboard_sessions.go`, `cli/api_commands.go` (`mj usage`, `mj resume --history`, `mj sessions`), `web/src/api/client.ts:536-559`, `web/src/features/resume/WikiPanel.tsx:58-168`, `web/src/stores/useUiStore.ts:100,107,164`, and `desktop/src/app/Pages.tsx:43`.
   - Host migration: `go/internal/cli/migrate.go:74-113`, `core/config_layout.go:58-204`, `core/config_loading.go:397-478`, `controller/migrate_protocol.go:97-122,348-404,525-540`, `migrate_orchestrator.go:46-48,113-121,562-579,725-777`, `migrate_transfer_sender.go`, and `migrate_transfer_receiver.go`.
   - Config: `core/config.go:709-743,843,1841,1939` (`[sessionwiki]` with `archive_after_days`), `client/settings_schema.go:79,377`, `tui/setup_previews.go:437-444`.
   - Usage: `core/usage.go:13-135` (cumulative per-session `ProviderCost` with its own currency vs per-turn `UsdTicks = 10^10` per USD), `core/usage_pricing.go`, `core/usage_report.go`, `wiretypes/quota.go:447-460` (`ProfileQuotaBillingFor`), `store/database_usage.go:61-917,1033-1047`, and `store/database_usage_report.go:20-330`.


## Plan of Work

Work proceeds in five independently shippable, test-verified milestones. Each milestone leaves `master` compiling, passing tests, and free of product regressions (in particular, native session indexing never goes dark between milestones, and `mj.sqlite3` does not become sole history authority until backfill, polling, and read-only legacy archive import are all live).

### Milestone 1: Compact Tool-Action Metadata, Shared Privacy Policy, and Independent `mj usage` Rollups (~520 prod LOC)

Goal: Land two low-risk, immediately useful pieces cleanly before touching history storage: (a) preserve the four compact tool-action metadata fields across turn-end compaction with one privacy owner across all four protected Mjolnir MCP servers, and (b) ship cross-session / project / workspace / date-range `mj usage` rollups with unified checked `uint64` valuation.

Work:

1. **Shared history redaction and complete protected-MCP policy (`go/internal/core/`):**
   Create `go/internal/core/redact_history.go` moving the existing pure-stdlib high-confidence credential redactor from `go/internal/brokksessionwiki/redact.go` (`RedactHistorySecrets(string) string`, plus recursive `RedactHistoryJSONValue(any) any`), keeping `brokksessionwiki.Redact` delegating to it until Milestone 5. Keep existing redaction rules intact plus explicit masking of `Authorization:` / `Proxy-Authorization:` header values through end-of-header and known JSON credential fields; do not expand into speculative free-text heuristics, and document explicitly that free-text scrubbing is best effort. Leave diagnostic `core.RedactSecrets` (`go/internal/core/redact.go`) untouched for Jev/work-facts/provider callers.
   Extend `go/internal/core/mjolnir_mcp.go` so ALL four protected servers (`mj-agents`, `mj-review`, `mj-memory`, `mj-util`) are recognized uniformly across ACP names, Codex server-qualified names, and DSH spaced titles (fixing the current DSH gap for `mj-memory`/`mj-util` at `:141-190,218-239` and Codex server identity drop in `brokksessionwiki/tool_summary_mjolnir.go:17-47,119-126`). Add `IsProtectedMjolnirMCPTool(token, title string) bool` failing closed for unknown tools of any protected server, plus `ProtectedMjolnirMCPActionSummary(...)` producing identifier-only output with zero prompt/handback/oracle payload leakage.

2. **Compact action fields and `spawn_*` parameter retention on `core.ToolCallPresentation` (`go/internal/core/transcript.go`, `go/internal/transcript/`):**
   Add five optional `omitempty` fields to `core.ToolCallPresentation` (`core/transcript.go:241-266`, which already decodes non-strictly at `:291-294`):

       ExitCode       *int            `json:"exit_code,omitempty"`
       Signal         string          `json:"signal,omitempty"`
       DurationMs     *int64          `json:"duration_ms,omitempty"`
       CommandPreview string          `json:"command_preview,omitempty"`
       RetainedParams json.RawMessage `json:"retained_params,omitempty"`

   Update `enrichSettledTool` (`transcript/transcript.go:187-244`) to accept `(body *core.TranscriptBody, createdAtMs, lastChangedAtMs int64)`. Extract nullable `ExitCode` (preserving `0` distinct from `nil`) and `Signal` using the existing terminal/error parsing in `transcript/summary.go:156-188` and `transcript/transcript.go:168-216`. Freeze `DurationMs = max(0, lastChangedAtMs - createdAtMs)` only when prior `presentation.DurationMs == nil`, and preserve frozen `DurationMs` across presentation rebuilds in `projection_session_update.go:161-176,274-279` and `.mjtd` hydration (`session_manager_standalone_guardian.go`) while ensuring Kimi placeholder adoption (`projection_terminals.go:273-330`) never copies a placeholder's duration onto an adopted real tool. Derive `CommandPreview` from `commandSource` (handling both `command` and `cmd` fields plus primary path/target), redact **before** truncating to 256 UTF-8 runes. For any tool whose canonical name starts with `spawn_` (including `mj-agents` `spawn_worker` and `spawn_orchestrator`, Codex `spawn_agent`, and any future `spawn_*` tool), unwrap any Codex MCP `{"server":...,"tool":...,"arguments":{...}}` envelope, redact secrets recursively via `core.RedactHistoryJSONValue`, and persist the entire redacted JSON object in `RetainedParams` (leaving `RetainedParams` nil for all non-`spawn_*` tools). For all other protected Mjolnir MCP tools (`core.IsProtectedMjolnirMCPTool` when not `spawn_*`), clear `CommandPreview`, `ErrorSnippet`, and argument-bearing tool titles unconditionally. Confirm `CompactToolCallForRetention` retains all five fields while continuing to strip `rawInput`, `rawOutput`, `_meta`, `TerminalOutputs`, `Source`, and diff patch bodies.

3. **Shared project-filter resolver (`go/internal/store/database_project_filter.go`):**
   Build one cross-platform project filter helper used identically by `mj usage` (Milestone 1) and `mj history` (Milestone 3). Given `--project <value>`:
   - Resolve managed sessions through `session_contexts.bundle_id` joined against `project_catalog`, `project_aliases`, `project_session_aliases`, and `project_locations` (`baseline.sql:521-552`, matching `store/database_projects.go` canonicalization and `store/database_migrate_rewrite.go:618-682` post-migrate rewrites).
   - Match exact normalized directory/checkout/repository paths (respecting host boundaries so two hosts with the same path are not conflated), exact `bundle_id` / `project_key`, and only fall back to basename matching when the input itself is a bare basename and unambiguous (explicitly rejecting ambiguous basename or `/workspace/...` container matches with a clear error).
   - Provide a path-only match rule for uncataloged native/legacy history sessions (used in Milestone 3).

4. **Unified checked `uint64` valuation and `mj usage` rollups (`go/internal/core/usage_report.go`, `go/internal/store/database_usage.go`, `database_usage_rollup.go`, `server/`, `client/`, `cli/`):**
   Factor one shared checked-`uint64` whole-turn evaluator out of `store/database_usage.go:518-861,1033-1047` so single-session `mj usage`, `read_session(aggregate=true)`, and `LoadUsageRollup` produce identical numbers and coverage semantics:
   - Never sum cumulative `session_provider_cost` (`core/usage.go:81-86`) across turn rows; keep cumulative session provider cost separately per currency (or report `MixedCurrency` explicitly) and compute whole-turn `ProviderReportedUsdTicks uint64`, `EstimatedAPIUsdTicks uint64`, `KnownTotalUsdTicks uint64`, `MissingCostTurns uint64`, `PartialProviderCostTurns uint64`, `IncompleteReportTurns uint64`, `IsLowerBound bool`, and explicit billing assumptions (`SubscriptionEstimatedTurns`, `UsageBilledTurns`, `UnknownBillingTurns`, `AliasRepricedTurns`, `RequestedModelFallbackTurns`) via `wiretypes.ProfileQuotaBillingFor` (`wiretypes/quota.go:447-460`) — explicitly labeled as a billing classification, not an invoice proof, and recording whether current profile/catalog state or recorded turn selections were used.
   - Implement `store.LoadUsageRollup` (`go/internal/store/database_usage_rollup.go`, ~200 LOC) in one context-aware read snapshot:
     - Root membership = `session_contexts` anti-joined to `subagent_accounting.child_session_id` (so destroyed roots are included and children are never double-ranked as roots).
     - Apply `--project` and `--workspace` filters at the root (`workspace` accepts ID or configured name resolution).
     - Expand descendants once per root via recursive CTE over `subagent_accounting`, then join `session_turn_usage` to `session_turn_selections` by `(session_id, command_id)` and filter turn completion time using the existing indexed expression in `database_usage_report.go:20-29`. Include a root whose only in-window turn belongs to a child; exclude zero-turn roots when a time window is specified (report matched root count explicitly).
     - `TopN` limits only the returned ranked `TopSessions` slice (sorted by `KnownTotalUsdTicks DESC, SessionID ASC`, separating known `$0` from `UnknownCostSessions`), never the aggregate rollup totals! Leave the existing 24-hour TUI clock-hour widget `LoadSessionUsageReport` untouched.
   - Add `GET /api/v1/usage/rollup` (`server_api_routes.go`, `server_api_sessions.go` behind `requireAPIAuth`), `Client.UsageRollup` (`client/http_sessions.go`), and rollup flags (`--project`, `--workspace`, `--since`, `--until`, `--top`) on `mj usage` (`cli/api_commands.go:648-708`), rejecting mixed `--session`/`--parent`/`--after-seq`/`--limit` and rollup flags upfront before connecting.

Proof: Tests in `core`, `transcript`, `store`, `server`, `client`, and `cli` pass, including retention compaction fixtures (verifying huge outputs stay out of durable bodies), protected-MCP canary tests across ACP/Codex/DSH, and usage rollup tests covering known `$0` vs unknown, last-request-only Codex turns, partial provider cost, mixed currencies, changed profile/alias, merged project bundles, two hosts sharing a path, and child-only time windows. `l10ncheck` and help goldens pass.


### Milestone 2: `mj.sqlite3` History Schema, Mutation-Driven Projection, Lifecycle Hooks, Item-Bounded Backfill, and Performance Gate (~650 prod LOC)

Goal: Introduce the durable history tables into `mj.sqlite3` as a compatible additive dual-write alongside existing SessionWiki (before cutover in Milestone 4), validate all projection/visibility/rollback/destroy/checkpoint-only edge cases, and run a scaled multi-GB latency/WAL benchmark BEFORE switching any reader off `index.db`.

Work:

1. **Additive schema migration (next free revision, e.g. 207+ when landing; `go/internal/store/database.go`, `database_schema.go`):**
   Do **not** modify frozen revision-185 `baseline.sql` (fresh stores run the migration ladder from 185 to current). Add the next free revision `historyStoreRevision` in `database.go` and one O(1) DDL migration in `database_schema.go` (compatible during Milestone 2-3 dual-write because SessionWiki `index.db` remains authoritative until Milestone 4, where a second revision advances `minimum_compatible_version` at cutover!). Follow every `AGENTS.md:614-630` rule:
   - No `CHECK(col IN (...))` enum constraints (validate enums in Go code).
   - Large `TEXT` payload columns last (`text` last on `history_messages`; `command_preview`, `error_snippet`, and nullable `params_json` last on `history_actions`).
   - All timestamps as `INTEGER` Unix milliseconds (`started_at_ms`, `ended_at_ms`, `archived_at_ms`, `created_at_ms`, nullable where unknown).
   - Tables: `history_meta`, `history_sessions`, `history_messages` (keyed by `UNIQUE(session_id, item_key)` ordered by `(sort_pos, item_key)`), `history_messages_fts` (`USING fts5(text, content='history_messages', content_rowid='id', tokenize='porter unicode61')` with `AFTER INSERT`, `AFTER DELETE`, and narrowed `AFTER UPDATE OF text ... WHEN OLD.text IS NOT NEW.text` triggers), `history_actions` (immutable `action_key TEXT PRIMARY KEY`, `message_id INTEGER NOT NULL REFERENCES history_messages(id) ON DELETE CASCADE`, trailing nullable `params_json TEXT` populated only for `spawn_*` calls), and `history_native_ownership(harness, native_id, session_id)`.
   - Never use `INSERT OR REPLACE` on `history_sessions` or `history_messages` (always `ON CONFLICT(...) DO UPDATE`).

2. **Canonical Mjolnir transcript projector and mutation-driven write hooks (`go/internal/store/database_history.go`, ~380 LOC):**
   - Reuse the existing visibility and rendering semantics from `sessionwiki/sessionwiki.go:571-606,683-687,906-919,963-976`, `transcript/summary.go:51-61`, and `core/transcript.go:1719` (moving pure transcript-item -> history-row projection helpers into `go/internal/transcript/` so `store` calls them directly without duplication!):
     - Preserve the last `/clear` context-reset boundary (track `clear_pos INTEGER NOT NULL DEFAULT 0` on `history_sessions`; when a `/clear` marker arrives, delete rows with `sort_pos <= clear_pos` in the same tx so FTS, reads, actions, counts, and restore never leak pre-`/clear` content!).
     - Preserve `transcript.IndexedToolCall` tool summary line formatting so archive restore keeps working unchanged, plus system/plan/thought/mailbox/terminal item handling and protected-MCP scrubbing.
     - Associate standalone terminal records with their owning tool item through the existing terminal ref mapping so a late terminal exit updates the owning compact `history_actions` row in place.
     - Keep `history_sessions`, `history_messages`, `history_messages_fts`, and `history_actions` strictly for top-level sessions (skip `subagent_accounting` children completely; children still record their `(harness, native_id)` into `history_native_ownership` at destroy so native polling never re-imports destroyed child transcripts). Copy `ToolCallPresentation.RetainedParams` into `history_actions.params_json` for `spawn_*` calls on top-level sessions (NULL for all other tools).
   - **Write path 1 — `ProjectionPage.Flush()` (`database_materialized.go:3448-3545`):**
     Project directly from the coalesced in-memory mutations already owned by `ProjectionPage` (settled upserts, `TranscriptMutationRemove`, remove-before-upsert, and `p.pendingTurns` — zero second SQL read and zero second `body_json` unmarshal!). Pure streaming deltas (`settled == false`) perform zero history/FTS work. Always upsert `history_sessions` parent FIRST (with `backfill_state = 'partial'` if the session existed pre-upgrade and has not been backfilled yet, so live writes never suppress backfilling the earlier prefix!), then upsert/delete affected `(session_id, item_key)` rows and matching `history_actions`. Wrap the entire history projection inside a SQLite `SAVEPOINT mj_history_flush`: on any error, `ROLLBACK TO SAVEPOINT mj_history_flush`, `RELEASE SAVEPOINT`, log at `ERROR`, and let the operational page commit normally.
   - **Write path 2 — Bulk replacement, restore, import, and reset:**
     Invoke the exact same projector inside `writeMaterializedSession` (`database_state_io.go:781-925`, covering `database_materialized.go:2868-3083` and `database_sessions.go:41-69`), `SaveImportedSession` (`mjimport/import_native_import.go:705-719`), and materialization reset (`database_session_create.go:353-360`), truncating/replacing `history_messages` and `history_actions` cleanly inside a savepoint so rewinds to lower frontiers never leave stale rows or miss new rows.
   - **Write path 3 — Destroy and checkpoint-only pre-destroy capture:**
     - Inside `deleteSessionRowsInTx` (`database_sessions.go:4072-4084`, also covering multi-session deletes at `:4127` and retired-harness cleanup at `database_retired_harnesses.go:286`), inside a `SAVEPOINT` BEFORE `DELETE FROM sessions`:
       1. Copy all `(harness, native_id, session_id)` rows from `session_native_conversations` and `sessions.native_session_id` into `history_native_ownership` (including children!).
       2. Flush any remaining unsettled items (`WHERE session_id = ?1 AND settled = 0`, using `materialized_transcript_unsettled`).
       3. Only if the session has at least one visible history message (never creating empty shells for never-started sessions!), freeze effective metadata (`title` honoring override -> ACP -> base per `core/state.go:5250-5261`, `harness`, `profile`, `target`, effective canonical `project` via `sessionwiki.go:155-196` logic, `native_id`, `started_at_ms`, `ended_at_ms`, `archived_at_ms = now`) onto `history_sessions`. Idempotent repeated deletes must never overwrite or clear an already-retained archive.
     - Pre-destroy checkpoint-only fallback (`controller/controller_lifecycle.go:3825-3844,4322-4343`): BEFORE removing the `.hel.zip` archive on destroy, check whether a stopped top-level session has zero `materialized_transcript_items` and no complete `history_sessions` row yet. If so, read its verified checkpoint transcript outside the DB writer and commit it via exported `store.SeedHistoryFromCheckpoint` before unlinking `.hel.zip`. (If force-destroy is requested and the checkpoint is missing/corrupt, log at `WARN` and proceed per existing force-destroy semantics.)
   - **Exported `store` APIs for `go/internal/history/`:**
     Keep `submitDatabaseWrite` and `openReadSnapshot` unexported inside `store`. Export narrow, context-aware read/write entrypoints: `store.WithHistoryReadTx(ctx, func(Queryer) error) error` (using `QueryContext`/`QueryRowContext` so HTTP/MCP cancellation actually cancels SQLite queries instead of `context.Background()`!), `store.BackfillHistoryBatch(...)`, `store.UpsertPolledNativeSession(...)`, `store.ImportLegacyArchiveBatch(...)`, and `store.MarkMissingNativeArchived(...)`.

3. **Cancellable, item-bounded live session backfill (`go/internal/store/database_history_backfill.go`, ~150 LOC):**
   Model directly on `BackfillToolDetailsBatch` (`database_materialized.go:1670-1678`):
   - Stream unbackfilled top-level `sessions` (including any row with `backfill_state = 'partial'` touched by a live page before backfill reached it!), read and project at most 500 transcript items per unit **outside** the writer lock, then commit inside a short `submitDatabaseWrite` tx merging only items absent or older than live mutations (never clobbering newer live writes!), advancing a durable `(session_id, position)` cursor in `history_meta` in the exact same transaction.
   - Never holds upgrade admission; cancels cleanly on shutdown/handoff (`daemon/daemon_process.go:620-680` pattern) and yields between batches.

4. **Scaled performance & WAL benchmark gate (before starting Milestone 3):**
   Build a dedicated benchmark test creating an isolated schema-204 store seeded with realistic scale (one 7,500-message active session with large tool outputs plus hundreds of historical sessions), upgrade it to the new revision, and replay live `ProjectionPage.Flush()` commits concurrently with backfill and FTS search. Record baseline vs new writer-queue delay, commit p95/p99, peak RSS, peak WAL size, and `PRAGMA wal_checkpoint(TRUNCATE)` drain time in `Surprises & Discoveries`. Verify FTS5 integrity via `INSERT INTO history_messages_fts(history_messages_fts, rank) VALUES('integrity-check', 1)`.

Proof: Targeted tests in `store` and `transcript` verify: (a) interleaved pending tool at pos 10 / settled msg at pos 11 / later settle of 10; (b) `TranscriptMutationRemove` + remove-before-upsert; (c) bulk restore to a lower frontier; (d) `/clear` boundary hiding old FTS/actions/reads; (e) live page racing backfill on a multi-turn pre-upgrade session; (f) stopped checkpoint-only session preserved before `.hel.zip` unlink; (g) repeated idempotent destroy and savepoint rollback isolation; (h) `history_native_ownership` preserving released `/clear` and child native IDs; and (i) scaled writer-latency/WAL measurement recorded.


### Milestone 3: Unified `go/internal/history/` Engine, Best-Effort Native Poller (Zero Gap), Relay 124 / MCP v3, `mj history` CLI, and `/api/v1/wiki/*` Backend Swap (~1,500 prod LOC)

Goal: Build the complete query, slice, aggregate, action, archive, and native-polling engine in `go/internal/history/`, ship Relay Protocol 124 + `mj-memory` MCP v3 + `/api/v1/history/*` + `mj history` CLI, and swap the daemon's existing `/api/v1/wiki/*` and `/api/v1/sessions/text-search` handlers onto `go/internal/history/` — with native polling ALREADY active (initially invoking the existing `brokksessionwiki` adapters so there is zero release window without native indexing!).

Work:

1. **Unified query engine (`go/internal/history/`):**
   Register `"internal/history": "mj_history"` in `go/internal/logfmt/logging.go:582-629` and add the forbidden edge `internal/sessionruntime -> internal/history` in `go/internal/logfmt/import_boundaries_test.go`.
   - `query_fts.go` (~80 LOC): FTS5 query compiler (whitespace-AND terms, `"phrases"`, `OR`, trailing `prefix*`, explicit 400 errors on malformed syntax).
   - `search.go` (~320 LOC): ONE context-aware `Search(ctx, SearchRequest) (SearchResponse, error)` inside `store.WithHistoryReadTx`:
     - Joins `history_sessions hs LEFT JOIN sessions s ON s.session_id = hs.session_id LEFT JOIN session_contexts sc ON sc.session_id = hs.session_id`. Live sessions read current effective `title`/`profile`/`target`/`project` from `sessions` + `session_contexts` (never stale after Move, rename, or `RebindSessionBundle`!).
     - Supports ALL existing tab semantics accurately:
       - Held/live sessions vs active sessions (`daemon_state.go:423-472`, `core/state.go:1240,1277`) so `SessionTextSearch` continues matching ALL held sessions (including suspended), not only running ones!
       - Resume tab search matching **title, project, ID, AND transcript FTS** (`sessionwiki_search_tabs.go:123,215-271`), plus `user_only` / dialogue filters.
       - Import tab search intersecting polled native matches against the current eligible, visible, unadopted discovery keys **before** pagination!
       - Global vs scoped (`session_ids`, up to 50) FTS pagination: session-boundary cursor for global search AND within-session message cursor for heavily matching scoped sessions, query-bound cursor verification, caller self-exclusion (`self_hits_omitted`), and zero-hit term/prefix diagnostics.
       - Optional empty `Query` for listing recent sessions sorted by `sort_at_ms DESC, session_id DESC` (or `ASC` when `order = "oldest"`), filtered by shared Milestone-1 `Project` matcher and inclusive `Since`/`Until` millisecond cutoffs.
       - Returns `index_state: "ready" | "backfilling"` so callers know if startup backfill or legacy import is still running.
   - `read.go` (~300 LOC): ONE `Read(ctx, ReadRequest) (ReadResponse, error)` inside `store.WithHistoryReadTx`:
     - Resolves exact `session_id`, unique >=8-char prefix, exact `native_id`, or `"self"` (reporting explicit child-session pointer if ID belongs to `subagent_accounting`).
     - Orders visible rows by `(sort_pos ASC, item_key ASC)` and computes 0-based original message index `i`. Applies optional `role` filter (`user`, `assistant`, `tool`, `dialogue`) while preserving each emitted message's original unfiltered `i` for citations and drill-down.
     - Resolves Python-style `*int64` `slice_begin` / `slice_end` against filtered count `N` with overflow-safe clamping (omitting both bounds defaults to `[0, min(20, N))` when `aggregate == false` and `[0, N)` when `aggregate == true`; `[100:]` runs to `N`).
     - Packing under `max_chars` (default 16,000, max 64,000, total response capped under `core.MaxResponseBytes = 1 MiB` including JSON escaping): tail-anchored slices pack right-to-left and emit messages chronologically; continuations explicitly encode `{slice_begin, slice_end, tail}` (preserving packing direction and avoiding gaps, with single-message `offset` continuation when a single message is cut; reject `offset > 0` on multi-message slices). Document explicitly that absolute indices remain stable across appends (not rewrites/resets).
     - When `aggregate == true`: reject `role` (so aggregates are never misread as full-session stats), omit `messages`, and return `AggregateSummary` in the exact same SQLite read tx: role counts, per-tool call/error/duration stats from `history_actions` joined strictly to the exact selected `history_messages.id` set, up to 5 sample failing/slow pointers `(i, action_id, tool_name, command_preview, exit_code, duration_ms, error_snippet)`, and (on full slice `[0, N)`) clearly labeled `session_total_usage` (`root_usage` + `tree_usage` via Milestone 1's checked `uint64` evaluator) and sub-agent counts from `subagent_accounting`.
     - Provide `Brief` and `Hits` (with UTF-16 JS code-unit highlight offsets for `WikiPanel.tsx:58-89`) over the same ordered rows, and `LoadArchivedForRestore` loading the **full** session (never truncated to default 20!) and reusing `transcript.IndexedToolCall` parsing.
   - `actions.go` (~220 LOC): ONE `QueryActions(ctx, ActionsRequest) (ActionsResponse, error)` over top-level `history_actions JOIN history_sessions` (no `--parent` / child merging):
     - List/summary mode: queries `history_actions JOIN history_sessions` (joining `sessions` / `session_contexts` for live metadata and project filtering), filtering by `--session`, `--project`, `--tool`, `--failed`, `--command` (`LIKE` over redacted `command_preview` and `params_json` for `spawn_*` calls), `--min-duration`, `--since`, `--until`, `--summary` (`GROUP BY tool_name`), keyset cursor `(started_at_ms, action_key)`. Returns metadata + <=256-rune redacted previews only (plus a `has_retained_params: true` boolean indicator on `spawn_*` calls; never dumps raw payloads or full `params_json` in list mode to keep progressive disclosure intact).
     - Single-action drill-down (`action_id`): decodes colon-free URL-safe `action_key`, re-verifies session ownership, context visibility (post-`/clear`), and action identity before reading detail.
       - For `spawn_*` calls with retained `params_json`: requesting `include_input` returns the full durable redacted `params_json` **both before and after `mj destroy` / archive** (exempted from protected-MCP input withholding, while `include_output` still follows warm `.mjtd` availability / protected-MCP rules).
       - For all other protected Mjolnir MCP tools (`core.IsProtectedMjolnirMCPTool`, re-checked against hydrated body): returns metadata + `"detail_withheld_reason": "protected_mjolnir_mcp"`.
       - For ordinary tools: reads warm body via `store.LoadToolCallDetail` while the session is retained in `sessions`, applies `core.RedactHistorySecrets` / `core.RedactHistoryJSONValue` BEFORE UTF-8 truncating requested `input`/`output` to `output_limit` (default 8,192, max 65,536). If archived/destroyed (`.mjtd` gone), returns durable `history_actions` metadata + `"detail_available": false` with sanitized reason. No `.hel.zip` ZIP drill-down fallback.
   - `archive.go` (~320 LOC): Port `SelectSessionsToArchiveFromState`, `ArchiveProtectsOwnedSessions`, and `ArchiveSpacePreview` from `sessionwiki/sessionwiki.go:3578-3892` intact (preserving environment ownership, dependent children, `ResumeWithParent`, checkout/branch/origin cleanliness checks, and real filesystem space calculations!), replacing ONLY their `index.db` check with a `mj.sqlite3` `history_sessions` usable-transcript check (automatic age archive still waits until a usable retained transcript exists!). Port `sessionwiki/sessionwiki_archive_test.go` directly.
   - `native_poll.go` (~220 LOC): Best-effort background poller running on daemon startup (after backfill) and every 5 minutes, plus a coalesced non-blocking `TriggerNativePoll()` hook wired into Resume/Import open (so Import search is never 5 minutes stale!). Never holds upgrade admission; cancels cleanly on shutdown.
     - In Milestone 3, calls the existing `brokksessionwiki` adapters behind a small internal `nativeSourceProvider` interface (exact same configured profile loop as `sessionwiki.go:1773-1845` — CLI only for Antigravity, active/archived/history for Codex, stock OpenCode, etc. — and swapped to unified `mjimport` readers in Milestone 5 with zero poller rewrite!).
     - Deterministic colon-free IDs: `native-<harness>-<safe_native_id>` (URL-safe encoding if raw native ID contains colons or path separators; hashed fallback only when `native_id == ""`).
     - Checks `history_native_ownership` AND live `sessions` BOTH before parsing AND inside the single-session write tx (preventing a poll-vs-adopt race from recreating an adopted session!).
     - Uses opaque `(change_token, source_mtime, source_size)` + exact typed `(harness, root_key, source_key)` matching (never string `LIKE` prefixes!).
     - Updates `source_key` in place when a file moves with identical stat; clears `archived_at_ms` if a file reappears; never overwrites a previously complete transcript with a malformed/corrupt parse or advances `change_token` on partial failure; hides any row newly reclassified as a child (`Subagent == true`); marks disappeared files `archived_at_ms = now` only after a complete, error-free root discovery (treating a missing/unreadable root as an error, never empty success!), and never deletes the row.
     - For growing native sessions, upserts/updates changed rows by `item_key` rather than deleting and re-inserting thousands of unchanged FTS rows on every poll.

2. **Relay Protocol 124, `mj-memory` MCP v3, and harness guidance (`core/`, `worker/`, `workermcp/`):**
   - Bump `RelayProtocolVersion` to next free protocol version (`RelayHistoryV3Protocol = 124` or next free at landing) in `go/internal/core/relay.go:362-367`.
   - In `core/history.go`: capture explicit JSON field presence BEFORE applying legacy `limit = 20` default; omit new fields on legacy wire; reject mixing legacy `start`/`before`/`limit`/`tail` with `slice_begin`/`slice_end`/`aggregate`; check protocol-124 requirement before existing dialogue/self checks; distinguish an explicit v3 read with omitted bounds from a legacy v2 read cleanly (e.g., via explicit slice mode flag or wire shape); keep all legacy protocol-1 variants (`SearchSessions`, `GetSessionBrief`, `SearchSession`, legacy `ReadSession`) decoded and translated cleanly in `history.Execute`.
   - In `workermcp/memory_mcp_history.go`: advertise `search_history`, `read_session` (Python slices + `aggregate`), and `query_actions` (with `readOnlyHint: true`, updated MCP allow-lists where applicable, and updated `core/session_instructions.go:252` `HistoryGuidance`).

3. **Daemon, HTTP API, Client, `mj history` CLI, and zero-churn UI backend swap:**
   - Wire `history.Execute`, `history.RunStartupBackfill`, and `history.RunNativePoller` in `daemon/daemon_process_run.go:594-614`.
   - Swap `daemon_state.go:416-535`, `daemon_resume.go:114-117,935-1260`, `daemon_terminal_repositories.go:142-145`, and `server_runtime_api.go:249-255,706-729,5950-5994` onto `go/internal/history/` while keeping existing `/api/v1/wiki/search`, `/api/v1/wiki/sessions/{id}`, `/brief`, `/hits`, `/restore`, and `/api/v1/sessions/text-search` routes and client response shapes working seamlessly for TUI (`tui/resume.go`), Web (`WikiPanel.tsx`), Desktop (`desktop/src/app/Pages.tsx`), `mj resume --history`, and `mj sessions`! Keep `/api/v1/wiki/sync` triggering `TriggerNativePoll()` and `/api/v1/wiki/sync/watch` reporting lightweight poller/backfill status (eliminating the heavy `WikiIndexer` generation state machine without breaking TUI/Web/Desktop!).
   - Mount the three new routes `/api/v1/history/search`, `/api/v1/history/read`, and `/api/v1/history/actions` (behind `requireAPIAuth` with bounded request body extraction) in `server_api_routes.go` and `server_api_sessions.go`, add client methods in `client/http_sessions.go`, and add `mj history` (`search`, `read` with `allowHyphenValues()` on `--begin`/`--end`, `summary`, `actions`, `action`) in `go/internal/cli/history.go` (~220 LOC).

Proof: All Go tests across `core`, `transcript`, `store`, `history`, `worker`, `workermcp`, `sessionruntime`, `server`, `client`, `daemon`, `cli`, `tui`, and `logfmt` pass, plus `web/` tests and `l10ncheck`. Explicit tests verify protocol-120 legacy worker roundtrips, `useUiStore` colon-free native IDs, `WikiPanel` UTF-16 highlights, Resume title/project/held-session search, poll-vs-adopt race barrier, and isolated daemon E2E across all `mj history` subcommands before and after `mj destroy`.


### Milestone 4: Cutover, One-Time Read-Only Legacy `archive`+`tags` Import, Compatibility Floor Bump, `mj migrate` Update, and Delete `go/internal/sessionwiki/` (~-14,000 prod / -16,000 test LOC)

Goal: Make `mj.sqlite3` the sole authoritative history store with zero lost legacy archives, update `mj migrate` cleanly, and delete `go/internal/sessionwiki/` plus all `brokksessionwiki` index/sync/query files.

Work:

1. **Stop all writes to `index.db` and advance `minimum_compatible_version`:**
   - Remove `WikiIndexer` / `InertWikiIndexer` / `sessionwiki.SpawnWikiIndexer` from `daemon/daemon.go:379`, `daemon_state.go:112-116,213,945`, `daemon_process_run.go:614`, `daemon_resume.go:1250-1254` (`IndexBeforeDestroy`), and `server_runtime_run.go:250,432`.
   - Add a tiny schema revision (`historyAuthoritativeRevision = historyStoreRevision + 1`) in `go/internal/store/database_schema.go` classified as **breaking** (raising `minimum_compatible_version` in the same transaction) so no older pre-cutover daemon binary can open the upgraded store and destroy sessions without flushing history.

2. **One-time read-only legacy `archive`+`tags` importer (`go/internal/history/migrate_legacy.go`, ~220 LOC):**
   Runs once on daemon startup ONLY AFTER old `index.db` writes are completely removed (so no archive can ever be inserted behind the cursor!), never holding upgrade admission, cancellable and resumable via a generation-numbered marker in `history_meta` (`legacy_import_gen` + `legacy_import_cursor`):
   - Locate legacy `index.db` using the exact existing `core.SessionIndexDBPath()` resolution (`core/config_loading.go:419-467`) without creating the file if absent.
   - Open strictly read-only via `core.SQLiteFileURI` with `mode=ro&_pragma=busy_timeout(5000)` (never `immutable=1`, never opening for write!).
   - Read **`archive` + `tags` (`mj-target:`, `mj-profile:`, `mj-harness:`) ONLY** (skipping disposable `files`/`messages`/`msgs` cache and unused `notes`/`summaries` — documenting clearly in release notes that user-authored SessionWiki `notes`/`summaries` remain untouched in the preserved `index.db`).
   - Filter Mjolnir archive rows by `archive.path` under **this instance's `sessions/` root** (or matching `session_contexts` in this store), and skip child sessions using existing child checks (`sessionwiki_top_level.go:185-200,425-462`) and `history_native_ownership`. For archived native rows, recover canonical colon-free native IDs using `wiki_native` rules before retiring `wiki_native.go` (importing ONLY archived native rows; live native files come from the poller so zero duplicates are minted under legacy 12-hex hashes).
   - Decode `archive.transcript` 2/3-tuples (`[role, text]` or `[role, text, string|null]`), **discarding element 3** (legacy raw tool output), re-applying `core.RedactHistorySecrets` and protected-MCP scrubbing, storing nullable `INTEGER` ms timestamps.
   - Commit in item-bounded batches (<=500 messages/tx) via `store.ImportLegacyArchiveBatch` using explicit `ON CONFLICT(session_id) DO NOTHING RETURNING session_id` (gating ALL child message inserts on winning, never clobbering an existing Mjolnir row, and advancing `legacy_import_cursor` in the same tx). Handle malformed rows visibly (log at `WARN` with count, do not falsely advance past unread I/O errors). Never modify or delete `index.db`.

3. **Update `mj migrate` (`controller/migrate_*.go`, `core/config_layout.go`, `cli/migrate.go`):**
   - Keep `layoutSessionwiki` and `layoutSessionwikiBuilt` explicitly classified as `MigrateActionSkip` in `core/config_layout.go:88,119,175,203` so `mj migrate` never copies an abandoned `sessionwiki/` directory as unknown data.
   - Update `controller/migrate_orchestrator.go`, `migrate_protocol.go`, `migrate_transfer_sender.go`, and `migrate_transfer_receiver.go`: before sealing source `mj.sqlite3` transfer, wait for (or complete) any in-progress legacy `index.db` import on the source host (or record source-host identity so the destination never resumes against the destination's unrelated `index.db`), and document clearly in CLI help/dry-run that embedded history migrates inside `mj.sqlite3` while `--skip-history` / `--include-history` / `--overwrite-history` remain accepted without touching any external destination `index.db`.
   - Keep `[sessionwiki]` config key (`archive_after_days`, ignored deprecated `enabled`) unchanged across `core/config.go`, `client/settings_schema.go`, and `tui/setup_previews.go`.

4. **Delete `go/internal/sessionwiki/` and `brokksessionwiki` index/sync/query code:**
   - Delete `go/internal/sessionwiki/` completely (8,867 prod / 7,931 test LOC) and update `go/internal/logfmt/logging.go` + `import_boundaries_test.go`.
   - Delete `brokksessionwiki`'s index/sync/query/curation files (`index.go`, `index_sync.go`, `index_sync_entry.go`, `index_query.go`, `index_path_keys.go`, `index_shared_store.go`, `account_link.go`, `commands.go`, and their `*_test.go`, ~5,200 prod / ~8,200 test LOC) — keeping `tool_summary_mjolnir.go` and `wiki_native.go` (used by remaining adapters and `tui/resume.go:1153`) until Milestone 5 so Milestone 4 compiles cleanly!
   - Update `docs/src/content/docs/sessions.md` (and localized doc equivalents) to document `mj history` and remove the `cargo install brokk-sessionwiki@0.34.30` requirement.

Proof: `go/scripts/build.sh`, `go/scripts/go-dev vet ./...`, `go -C go/scripts/l10ncheck run . ../..`, and full package tests including `controller` migration tests and isolated 204 -> cutover upgrade tests (with WAL-backed read-only legacy `index.db` fixture containing URI punctuation, NULL `started`, 2/3-tuple archive rows, named-instance rows, and interrupted mid-batch resume) all pass with zero imports of `internal/sessionwiki`.


### Milestone 5: Unify All Eight Native Harness Readers in `go/internal/mjimport/` and Delete `go/internal/brokksessionwiki/` (~-6,000 net prod / -7,400 test LOC)

Goal: Eliminate the duplicate native-harness stack across `go/internal/mjimport/` and `go/internal/brokksessionwiki/adapters_*.go` one harness at a time, preserving 100% of all eight native harnesses (`claude`, `codex`, `antigravity`, `opencode`, `dsh`, `muse`, `kimi`, `grok`) and their behavioral fixtures, then delete `go/internal/brokksessionwiki/` completely.

Work:

1. **Shared native reader primitives (`go/internal/mjimport/native_common.go`, ~300 LOC):**
   Define the unified `NativeSessionMeta`, `NativeParsedSession`, `NativeAction`, and `ResolveNativeID(harness, sourceKey) (id string, definitive bool, err error)` contract (explicitly separating source-read errors from path fallback so a failed read can never mint a fallback ID, and binding identity + content to the same parsed observation!). Provide:
   - Bounded streaming JSONL/zstd reader (`.jsonl`, concatenated `.zst`/`.zstd` frames, bounded large lines).
   - Thin read-only SQLite snapshot helper over `database/sql` (`?mode=ro`, single connection, `BEGIN DEFERRED` consistent read tx — replacing OpenCode's 200-LOC `ocDB` and Codex history's bespoke SQLite boilerplate while preserving WAL visibility and error propagation).
   - Shared redacted tool-call/result folding and action extraction using `core.RedactHistorySecrets` and `core.IsProtectedMjolnirMCPTool`.
   - On `mj import` adoption (`SaveImportedSession` in `mjimport/import_native_import.go`), preserve compact tool actions from the parsed native source so adopting a polled session never loses its previously searchable tool actions while leaving exactly one canonical visible session in search!

2. **Incremental per-harness migration (one commit/PR-slice per harness, porting fixtures before deleting each `brokksessionwiki/adapters_<h>.go`):**
   - `import_claude.go`: `<home>/projects/<encoded>/<id>.jsonl` + nested `subagents/agent-*.jsonl` edit evidence (excluded from global search); preserve picker filters vs named-ID bypass and hidden context.
   - `import_codex.go`: active rollouts + `archived_sessions` + `.zst` + `state_5.sqlite`/`session_index.jsonl` + read-only `thread_history_<n>.sqlite`/`state_<n>.sqlite` (rollouts take precedence over SQLite-only history; keep positional Serde array decoding where verified against real fixtures; keep SQLite-only search distinct from import rejection).
   - `import_antigravity.go`: CLI (`antigravity-cli/brain`) + IDE (`antigravity/brain`) + `conversation_summaries.db` (include summary-DB state in `ChangeToken` so title/parent/child changes without brain-file stat changes are detected; keep poller registering CLI only unless IDE polling is explicitly opted in).
   - `import_opencode.go`: XDG `opencode/` + channel/DB overrides (`OPENCODE_DB`), SQLite v1/v2 migration phase & cursor precedence (`brokksessionwiki/adapters_opencode.go:431-499`), ordered `session_part` + inline tail, consistent single read-only tx, and search-only legacy JSON (still marked unimportable in picker). Replace scratch-DB v2 conversion with direct decode.
   - `import_dsh.go`: flat ACP JSON (`DSH_ACP_DATA_DIR`, picker-eligible) + native generation directories (`session[.vN].jsonl[.zst|.zstd]`, preserving generation selection and ambiguity handling for polling); preserve `parent_session_id` and `origin=subagent`/depth child checks.
   - `import_muse.go`: dated XDG and private `.data/muse` sessions, retained frames, strict completeness/workspace checks for `mj import` vs active-tail best-effort tolerance for polling; never descend into `subagent/`.
   - `import_kimi.go` (+ small platform path helpers): `session_index.jsonl`, `state.json`, `agents/main/wire.jsonl` (fallback `wire.jsonl`), indexed cwd fallback, archived listing vs named lookup.
   - `import_grok.go`: `<home>/sessions/<percent-encoded-cwd>/<uuid>/`, `chat_history.jsonl`/`history.jsonl`, `summary.json`, `events.jsonl`, `.cwd` fallback.

3. **Switch `history/native_poll.go` from `brokksessionwiki` adapters to `mjimport` unified readers, update `tui/resume.go:1153` to call `mjimport.ResolveWikiNative`, and delete `go/internal/brokksessionwiki/` completely** (removing `"internal/brokksessionwiki"` from `go/internal/logfmt/logging.go`).

Proof: Full build (`go/scripts/build.sh`), `go/scripts/go-dev vet ./...`, `go -C go/scripts/l10ncheck run . ../..`, all Go package tests across the workspace, `web/` build and tests, and `rg -n 'internal/(brokk)?sessionwiki' go/` returning zero matches.


## Concrete Steps

All Go commands run from the repository root using `go/scripts/go-dev` (package paths relative to `go/`). Run `go test` outside the restricted sandbox.

Milestone 1 validation:

    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/store ./internal/server ./internal/client ./internal/cli
    go -C go/scripts/l10ncheck run . ../..

Milestone 2 validation (including scaled latency/WAL benchmark):

    go/scripts/go-dev test ./internal/store ./internal/transcript ./internal/controller ./internal/logfmt
    go/scripts/go-dev test -v -run TestHistoryFlushAndBackfillBenchmark ./internal/store

Milestone 3 validation:

    go -C go/scripts/l10ncheck run . -update ../..
    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/store ./internal/history ./internal/worker ./internal/workermcp ./internal/sessionruntime ./internal/server ./internal/client ./internal/daemon ./internal/cli ./internal/tui ./internal/logfmt
    (cd web && npm run build && npm test)

Milestone 4 validation:

    go/scripts/build.sh
    go/scripts/go-dev vet ./...
    go/scripts/go-dev test ./internal/logfmt ./internal/core ./internal/store ./internal/history ./internal/controller ./internal/daemon ./internal/server ./internal/client ./internal/cli ./internal/tui ./internal/mjimport
    rg -n 'internal/sessionwiki' go/ || echo "CLEAN: zero internal/sessionwiki imports"

Milestone 5 validation (final gate):

    go/scripts/build.sh
    go/scripts/go-dev vet ./...
    go -C go/scripts/l10ncheck run . ../..
    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/store ./internal/mjimport ./internal/history ./internal/worker ./internal/workermcp ./internal/workerstaging ./internal/sessionruntime ./internal/controller ./internal/server ./internal/client ./internal/daemon ./internal/cli ./internal/tui ./internal/logfmt
    rg -n 'internal/(brokk)?sessionwiki' go/ || echo "CLEAN: zero sessionwiki imports"

Isolated live daemon smoke test (always pin `HOME`, `XDG_DATA_HOME`, `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `OPENCODE_DB` so no host stores or profiles are touched):

    TMP=$(mktemp -d)
    trap 'MJ_DATA_DIR="$TMP/data" MJ_CONFIG_DIR="$TMP/config" HOME="$TMP/home" XDG_DATA_HOME="$TMP/xdg" go/bin/mj --instance history-v2-smoke daemon stop >/dev/null 2>&1 || true; rm -rf "$TMP"' EXIT
    mkdir -p "$TMP/home" "$TMP/xdg"
    export HOME="$TMP/home" XDG_DATA_HOME="$TMP/xdg" MJ_DATA_DIR="$TMP/data" MJ_CONFIG_DIR="$TMP/config"
    go/bin/mj --instance history-v2-smoke daemon start
    sqlite3 "$MJ_DATA_DIR/mj.sqlite3" "SELECT type, name FROM sqlite_master WHERE name IN ('history_meta','history_sessions','history_messages','history_messages_fts','history_actions','history_native_ownership','history_messages_ai','history_messages_ad','history_messages_au') ORDER BY type, name;"
    sqlite3 "$MJ_DATA_DIR/mj.sqlite3" "INSERT INTO history_messages_fts(history_messages_fts, rank) VALUES('integrity-check', 1);"

Expected SQLite output: all 6 tables/virtual tables and 3 triggers listed, and `integrity-check` exits 0 with no errors.


## Validation and Acceptance

Acceptance is defined by concrete falsifiers and observable behavior (following `AGENTS.md` testing rules — integration, golden, E2E, and tricky-condition tests; no trivial unit tests):

1. **Tool-action compaction, `spawn_*` parameter retention & privacy matrix (Milestone 1):** Mixed fixture (100 KiB shell output, edit diff, exit code 2, signal, zero duration vs unknown duration, `spawn_worker`/`spawn_orchestrator` with full `instructions` containing a synthetic secret canary, and non-`spawn_*` protected `mj-agents`/`mj-review`/`mj-memory`/`mj-util` calls across ACP, Codex, and DSH spaced titles) confirms huge raw outputs never enter durable bodies, frozen `DurationMs` survives replays/updates/`.mjtd` hydrations without Kimi placeholder leakage, `spawn_*` calls retain their full redacted JSON parameters in `RetainedParams` / `history_actions.params_json` across compaction and `mj destroy`, and non-`spawn_*` protected canaries never appear in `command_preview`, `error_snippet`, tool titles, FTS, or drill-down.
2. **Projection correctness & lifecycle falsifiers (Milestone 2):**
   - Interleaved out-of-order settle: pending tool at pos 10, settled message at pos 11, flush, then settle 10 (and late terminal attach) -> pos 10 appears accurately in `history_messages`, `history_messages_fts`, and `history_actions` without stale duplicates.
   - `TranscriptMutationRemove` + remove-before-upsert + bulk restore at a lower frontier (`writeMaterializedSession`) -> old rows removed from FTS and actions; new rows indexed cleanly; FTS `integrity-check` passes.
   - `/clear` context-reset boundary -> pre-`/clear` messages and actions are excluded from FTS, reads, counts, direct action IDs, and restore.
   - Live page racing background backfill on an upgraded pre-211 multi-turn session -> both historical prefix and new turn survive intact with zero missing messages.
   - Stopped checkpoint-only session (no `materialized_transcript_items`) destroyed -> pre-destroy checkpoint read seeds `history_sessions` before `.hel.zip` removal; repeated delete is idempotent and never clears retained history; forced savepoint error rolls back history write without failing `DeleteSession` or `ProjectionPage.Flush`.
   - Scaled benchmark on a multi-GB store with a 7,500-message session records writer queue latency, commit p95/p99, peak RSS, and WAL drain time within acceptable bounds.
3. **Unified queries, Relay 124, MCP v3, CLI, and UI parity (Milestone 3):**
   - Raw protocol-120 worker envelopes (`start`/`tail`/`before`/`limit`, `get_session_brief`, `search_sessions`, `search_session`) succeed against the new daemon; protocol-124 slices (`(-1, null)`, `(-1, null, role="dialogue")` after 20 trailing tools, right-packed tail overflow with direction-preserving continuations, single-message `offset`, `aggregate=true` with exact selected-message action join and `session_total_usage`, rejection of `role` + `aggregate` and mixed legacy + slice fields) all behave as specified within the 1 MiB response bound.
   - `action_id` remains identical before and after `mj destroy`; warm `.mjtd` drill-down returns redacted, UTF-8-bounded output before destroy and `"detail_available": false` after destroy; stale/deleted action IDs never resolve to a recycled row.
   - TUI Resume (`Live`/`Suspended`/`Import`/`Archived`, title/project/FTS search), TUI Sessions filter (all held sessions including suspended), Web `WikiPanel` (UTF-16 highlights and colon-free `useUiStore` routes), Desktop `Pages.tsx`, `mj resume --history` (full restore, never 20-message truncated), and `archive_after_days` (preserving checkout/child/`ResumeWithParent` protections) all pass.
4. **Usage rollup & valuation (Milestone 1):** `mj usage --project <dir> --top 5` includes destroyed roots and child-only in-window turns, never double-ranks children, keeps `TopN` separate from overall totals, distinguishes `$0` known vs unknown vs partial provider cost vs mixed currencies, classifies billing via `ProfileQuotaBillingFor`, and rejects mixed single-session pagination flags before connecting.
5. **Cutover, read-only legacy import, and `mj migrate` (Milestone 4):**
   - Isolated 204 -> cutover upgrade against a WAL-backed read-only legacy `index.db` (with URI punctuation in path, NULL `started`, 2/3-tuple archive rows with raw output in element 3, `mj-*` tags, default-root + named-instance rows, and mid-batch interrupt/resume) imports only this instance's archives without modifying `index.db`, discards tuple element 3, exposes `index_state: "backfilling"` until complete, and rejects an older pre-cutover daemon binary from opening the upgraded store.
   - `mj migrate` transfers embedded history in `mj.sqlite3`, skips abandoned `sessionwiki/` directory, and handles mid-import source state safely.
6. **Unified 8-harness native polling & import (Milestones 3 & 5):** Behavioral fixtures pass for all eight harnesses (`claude`, `codex`, `antigravity`, `opencode`, `dsh`, `muse`, `kimi`, `grok`); barrier test proves concurrent poll + `mj import` adoption yields exactly one visible session and preserves compact native actions; `history_native_ownership` prevents released `/clear` and destroyed child native conversations from reappearing; moving a Codex rollout updates `source_key` in place; malformed JSONL never clobbers good history; `go/internal/sessionwiki/` and `go/internal/brokksessionwiki/` are completely deleted.


## Idempotence and Recovery

- **Schema migrations** run in single immediate transactions tracked in `schema_migrations` (`database_schema.go`); startup on an already-migrated store is an O(1) no-op.
- **Projection & destroy resilience:** History projection inside `ProjectionPage.Flush()` and `deleteSessionRowsInTx` runs inside a SQLite `SAVEPOINT` so a history failure logs at `ERROR` and rolls back only the savepoint without stalling active turns or blocking `mj destroy`.
- **FTS5 recovery:** Because `history_messages_fts` is external-content over `history_messages` maintained by triggers, rebuilding the index is a single SQL command (`INSERT INTO history_messages_fts(history_messages_fts) VALUES('rebuild')`), and integrity is verifiable via `integrity-check`.
- **Backfill & legacy `index.db` import:** Both are cancellable, resumable via durable `history_meta` cursors committed in the same item-bounded transactions as the inserted rows, and never hold upgrade admission. Legacy `index.db` is opened strictly read-only (`mode=ro`) and never modified or deleted.
- **Native polling safety:** Never modifies harness files, commits per-session via `store`, skips corrupt/unreadable inputs without erasing prior history, treats missing roots as errors (never archiving rows on scan error), and clears `archived_at_ms` if a disappeared file returns.


## Artifacts and Notes

Verified baseline vs realistic target production Go LOC (excluding tests, measured on `master` at `eea01fb`; targets are architectural estimates, not acceptance criteria, and include store/controller/protocol/UI glue):

    Subsystem                                           Master Prod   Branch Prod   Target Prod   Reduction
    --------------------------------------------------  -----------   -----------   -----------   ---------
    Index DB, sync loop, generations, resumable parse,
      IndexBeforeDestroy, tags, top-level ownership          10,302       ~12,000          ~600    -94% / -95%
    Search, tabs, history slices, actions, archive,
      tool summaries, redaction, util.go                      5,830        ~9,500        ~1,500    -74% / -84%
    One-time read-only legacy archive+tags importer               0             0          ~220    new
    Best-effort native polling scheduler                          0             0          ~220    new
    HTTP + Client + MCP + mj history CLI + usage rollup
      + migrate controller glue (delta)                    (~1,200)        ~3,500          ~750    -79% vs branch
    --------------------------------------------------  -----------   -----------   -----------   ---------
    Subtotal: History / Sync / Archive / Search / Usage      16,132       ~25,000        ~3,290    -80% / -87%
    Native 8-harness readers + mjimport discovery            13,423       ~14,000   ~6,500-7,500   -44% to -52%
      (9,981 brokksessionwiki adapters + 3,442 mjimport)
    --------------------------------------------------  -----------   -----------   -----------   ---------
    Combined (`sessionwiki`+`brokksessionwiki`+scanners)     29,555       ~39,000   ~9,790-10,790  -64% to -72%

Review-round failure classes from the 33-round `origin/agent/history-actions-and-usage` branch eliminated by construction:

    - Witness tables, rehydrateArchive, disposable cache rebuilds, foreign 0.34.30 rewrites,
      same-size/same-second recovery, moved-copy folding, failed-refresh partial coverage
      (Rounds 1-2, 11, 18, 24-30, 32): eliminated by single mj.sqlite3 owner + deterministic
      colon-free native-<harness>-<id> keys + explicit best-effort polling contract.
    - Selective .hel.zip checkpoint verification & rolling-digest matching for action drill-down
      (Rounds 15-16, 19-20): eliminated by serving warm action drill-down from .mjtd only.
    - Cross-DB WAL snapshot skew & native action-ID content-hash invalidation
      (Rounds 5, 21-23): eliminated by single SQLite read tx and immutable action_key IDs.
    - Container /workspace & managed-clone path ambiguity
      (Rounds 7-8, 12-13, 29): eliminated by resolving managed sessions through session_contexts
      and project_catalog/aliases/locations directly.


## Interfaces and Dependencies

### 1. SQLite Schema Additions (`mj.sqlite3`, Next Free Revision; Migration Ladder Only, Not `baseline.sql`)

In `go/internal/store/database_schema.go` (strictly following `AGENTS.md:614-630`: no enum `CHECK`s, integer ms timestamps, large payload columns last, `AFTER UPDATE OF text`, never `INSERT OR REPLACE`):

    CREATE TABLE IF NOT EXISTS history_meta (
        key   TEXT PRIMARY KEY,
        value TEXT NOT NULL
    ) STRICT;

    CREATE TABLE IF NOT EXISTS history_sessions (
        session_id        TEXT PRIMARY KEY,
        source            TEXT NOT NULL,          -- validated in Go: 'mjolnir' | 'native' | 'legacy_wiki'
        backfill_state    TEXT NOT NULL DEFAULT 'complete', -- 'complete' | 'partial' | 'damaged' | 'unreadable'
        tool              TEXT NOT NULL,
        harness           TEXT NOT NULL DEFAULT '',
        root_key          TEXT NOT NULL DEFAULT '', -- typed discovery root for native polling
        source_key        TEXT NOT NULL DEFAULT '',
        change_token      TEXT NOT NULL DEFAULT '',
        source_mtime      INTEGER NOT NULL DEFAULT 0,
        source_size       INTEGER NOT NULL DEFAULT 0,
        profile           TEXT NOT NULL DEFAULT '',
        target            TEXT NOT NULL DEFAULT '',
        native_id         TEXT NOT NULL DEFAULT '',
        clear_pos         INTEGER NOT NULL DEFAULT 0,
        sort_at_ms        INTEGER NOT NULL DEFAULT 0, -- fixed session order
        started_at_ms     INTEGER,                -- nullable Unix ms (55 legacy rows have NULL started)
        ended_at_ms       INTEGER,                -- nullable Unix ms
        archived_at_ms    INTEGER,                -- NULL while live/stopped or present native file
        project           TEXT NOT NULL DEFAULT '',
        title             TEXT NOT NULL DEFAULT ''
    ) STRICT;

    CREATE INDEX IF NOT EXISTS idx_history_sessions_sort
        ON history_sessions(sort_at_ms DESC, session_id DESC);
    CREATE INDEX IF NOT EXISTS idx_history_sessions_project
        ON history_sessions(project, started_at_ms DESC, session_id DESC);
    CREATE INDEX IF NOT EXISTS idx_history_sessions_native
        ON history_sessions(harness, native_id) WHERE native_id <> '';
    CREATE INDEX IF NOT EXISTS idx_history_sessions_source
        ON history_sessions(source, root_key, source_key) WHERE source_key <> '';

    CREATE TABLE IF NOT EXISTS history_messages (
        id            INTEGER PRIMARY KEY,
        session_id    TEXT NOT NULL REFERENCES history_sessions(session_id) ON DELETE CASCADE,
        item_key      TEXT NOT NULL,              -- stable_id (or part-suffixed / native / legacy key)
        sort_pos      INTEGER NOT NULL,           -- materialized position or native/legacy ordinal
        role          TEXT NOT NULL,              -- validated in Go: 'user' | 'assistant' | 'tool'
        created_at_ms INTEGER,
        text          TEXT NOT NULL,              -- large payload column LAST
        UNIQUE(session_id, item_key)
    ) STRICT;

    CREATE INDEX IF NOT EXISTS idx_history_messages_order
        ON history_messages(session_id, sort_pos, item_key);
    CREATE INDEX IF NOT EXISTS idx_history_messages_role_order
        ON history_messages(session_id, role, sort_pos, item_key);

    CREATE VIRTUAL TABLE IF NOT EXISTS history_messages_fts USING fts5(
        text,
        content='history_messages',
        content_rowid='id',
        tokenize='porter unicode61'
    );

    CREATE TRIGGER IF NOT EXISTS history_messages_ai AFTER INSERT ON history_messages BEGIN
        INSERT INTO history_messages_fts(rowid, text) VALUES (new.id, new.text);
    END;
    CREATE TRIGGER IF NOT EXISTS history_messages_ad AFTER DELETE ON history_messages BEGIN
        INSERT INTO history_messages_fts(history_messages_fts, rowid, text) VALUES ('delete', old.id, old.text);
    END;
    CREATE TRIGGER IF NOT EXISTS history_messages_au AFTER UPDATE OF text ON history_messages
    WHEN OLD.text IS NOT NEW.text BEGIN
        INSERT INTO history_messages_fts(history_messages_fts, rowid, text) VALUES ('delete', old.id, old.text);
        INSERT INTO history_messages_fts(rowid, text) VALUES (new.id, new.text);
    END;

    CREATE TABLE IF NOT EXISTS history_actions (
        action_key      TEXT PRIMARY KEY,         -- immutable, colon-free URL-safe key (survives destroy)
        session_id      TEXT NOT NULL REFERENCES history_sessions(session_id) ON DELETE CASCADE,
        message_id      INTEGER NOT NULL REFERENCES history_messages(id) ON DELETE CASCADE,
        stable_id       TEXT NOT NULL DEFAULT '', -- links warm managed rows to materialized_transcript_items
        tool_name       TEXT NOT NULL,
        status          TEXT NOT NULL,            -- validated in Go: 'completed' | 'failed' | 'unsettled'
        is_error        INTEGER NOT NULL DEFAULT 0,
        exit_code       INTEGER,
        signal          TEXT NOT NULL DEFAULT '',
        duration_ms     INTEGER,
        started_at_ms   INTEGER NOT NULL,
        command_preview TEXT NOT NULL DEFAULT '', -- large/variable payload columns LAST
        error_snippet   TEXT NOT NULL DEFAULT '',
        params_json     TEXT                      -- NULL for ordinary calls; full redacted JSON params for spawn_* calls
    ) STRICT;

    CREATE INDEX IF NOT EXISTS idx_history_actions_session
        ON history_actions(session_id, started_at_ms DESC, action_key DESC);
    CREATE INDEX IF NOT EXISTS idx_history_actions_message
        ON history_actions(message_id);
    CREATE INDEX IF NOT EXISTS idx_history_actions_started
        ON history_actions(started_at_ms DESC, action_key DESC);
    CREATE INDEX IF NOT EXISTS idx_history_actions_tool
        ON history_actions(tool_name, started_at_ms DESC, action_key DESC);

    CREATE TABLE IF NOT EXISTS history_native_ownership (
        harness    TEXT NOT NULL,                 -- normalized via core.NativeIdentityKey (muse-native -> muse)
        native_id  TEXT NOT NULL,
        session_id TEXT NOT NULL,                 -- owning Mjolnir session_id (top-level or child)
        PRIMARY KEY (harness, native_id)
    ) STRICT;

### 2. Core & Store Interfaces

In `go/internal/core/redact_history.go` and `go/internal/core/mjolnir_mcp.go`:

    func RedactHistorySecrets(text string) string
    func RedactHistoryJSONValue(value any) any
    func IsProtectedMjolnirMCPTool(token, title string) bool
    func ProtectedMjolnirMCPActionSummary(tool MjolnirMCPTool, rawInput json.RawMessage) string

In `go/internal/store/database_history.go` (all writes routed through unexported `submitDatabaseWrite`; all reads context-aware):

    func WithHistoryReadTx(ctx context.Context, fn func(ctx context.Context, q Queryer) error) error
    func SeedHistoryFromCheckpoint(sessionID string, snapshot HistorySeedSnapshot) error
    func BackfillHistoryBatch(ctx context.Context, maxItems int) (advanced bool, done bool, err error)
    func ImportLegacyArchiveBatch(ctx context.Context, batch []LegacyArchiveImportRow, nextCursor string, markDoneGen *int) error
    func UpsertPolledNativeSession(ctx context.Context, session HistorySessionRecord, messages []HistoryMessageRecord, actions []HistoryActionRecord) (skippedOwned bool, err error)
    func MarkMissingNativeArchived(ctx context.Context, harness, rootKey string, seenKeys map[string]struct{}, archivedAtMs int64) error

In `go/internal/store/database_usage_rollup.go` (sharing checked `uint64` turn evaluator with `database_usage.go`):

    type UsageRollupFilter struct {
        Project     string
        Workspace   string
        SinceMs     *int64
        UntilMs     *int64
        TopN        int
    }

    func LoadUsageRollup(ctx context.Context, filter UsageRollupFilter, profileBilling func(core.HarnessKind, string) wiretypes.QuotaBilling) (core.UsageRollupReport, error)

### 3. Unified History Engine & Surface Contracts (`go/internal/history/`)

In `go/internal/history/`:

    func Execute(ctx context.Context, request core.HistoryRequest, callerSessionID *string) core.HistoryResult
    func Search(ctx context.Context, req SearchRequest) (SearchResponse, error)
    func Read(ctx context.Context, req ReadRequest) (ReadResponse, error)
    func QueryActions(ctx context.Context, req ActionsRequest) (ActionsResponse, error)
    func Brief(ctx context.Context, sessionID string, maxChars int) (string, bool, error)
    func TranscriptHits(ctx context.Context, sessionID, query string, opts HitsOptions) (client.WikiHitTranscript, bool, error)
    func LoadArchivedForRestore(ctx context.Context, sessionID string) (*ArchivedRestoreSnapshot, error)
    func SelectSessionsToArchiveFromState(ctx context.Context, state *core.StateState, days uint32) ([]string, error)
    func ArchiveProtectsOwnedSessions(state *core.StateState, sessionIDs []string) map[string]bool
    func ArchiveSpacePreview(ctx context.Context, state *core.StateState, days uint32) (ArchiveSpaceSummary, error)
    func RunStartupBackfill(ctx context.Context)
    func RunLegacyArchiveImport(ctx context.Context)
    func RunNativePoller(ctx context.Context, cfg NativePollerConfig)
    func TriggerNativePoll()

HTTP routes mounted under `/api/v1` (behind `requireAPIAuth`):

    POST /api/v1/history/search
    POST /api/v1/history/read
    POST /api/v1/history/actions
    GET  /api/v1/usage/rollup
    GET|POST /api/v1/wiki/search               (retained, backed by history.Search)
    GET  /api/v1/wiki/sessions/{wiki_id}       (retained, backed by history)
    GET  /api/v1/wiki/sessions/{wiki_id}/brief (retained, backed by history.Brief)
    GET  /api/v1/wiki/sessions/{wiki_id}/hits  (retained, backed by history.TranscriptHits)
    POST /api/v1/wiki/sessions/{wiki_id}/restore (retained, backed by history.LoadArchivedForRestore)
    POST /api/v1/wiki/sync                     (retained thin TriggerNativePoll hook)
    GET  /api/v1/wiki/sync/watch               (retained lightweight backfill/poll status)
    GET  /api/v1/sessions/text-search          (retained, backed by history.Search over all held sessions)

`mj-memory` MCP advertised tools (`RelayHistoryV3Protocol`, next free protocol >= 121):

    search_history(query?, session_ids?, project?, since?, until?, role?, order?, limit?, context_messages?, max_chars?, cursor?)
    read_session(session_id, slice_begin?, slice_end?, aggregate?, role?, offset?, max_chars?, max_message_chars?)
    query_actions(action_id?, session_id?, project?, tool?, failed?, command?, min_duration_ms?, since?, until?, summary_only?, include_input?, include_output?, output_limit?, limit?, cursor?)

### 4. Unified Native Harness Contract (`go/internal/mjimport/native_common.go`)

    type NativeSessionMeta struct {
        Harness     core.HarnessKind
        RootKey     string
        SourceKey   string
        NativeID    string
        Definitive  bool
        Project     string
        Title       string
        Mtime       int64
        Size        int64
        ChangeToken string
        Subagent    bool
        Importable  bool
    }

    type NativeParsedSession struct {
        Meta            NativeSessionMeta
        RawCwd          string
        EditedPaths     []string
        CompactedPrefix bool
        StartedAtMs     *int64
        EndedAtMs       *int64
        Messages        []NativeMessage
        Actions         []NativeAction
    }

    func DiscoverNativeSourcesForProfile(harness core.HarnessKind, home string) ([]NativeSessionMeta, error)
    func ParseNativeSource(meta NativeSessionMeta, mode ParseMode) (*NativeParsedSession, error)
    func ResolveNativeID(harness core.HarnessKind, sourceKey string) (id string, definitive bool, err error)


## Revision Notes

- 2026-12-15 (rev 1): Revised ExecPlan in full after dual Oracle architectural review (`gpt-6.3-astra` and `fable`). Replaced `flushed_pos`/`flushed_update_ordinal`/mutable-`msg_index` flushing with mutation-driven `(session_id, item_key)` projection inside `SAVEPOINT` plus bulk-replacement and checkpoint-only pre-destroy hooks; aligned DDL with `AGENTS.md:602-630` (integer ms timestamps, payload-last columns, no enum `CHECK`s, no `baseline.sql` edit, breaking floor bump at cutover); added `history_native_ownership` for `/clear` and destroyed-child ownership; narrowed legacy `index.db` import to read-only `archive`+`tags` filtered by instance root in item-bounded batches; switched to colon-free IDs and retained `/api/v1/wiki/*` routes behind the new engine to avoid TUI/Web/Desktop regressions; reordered milestones so native polling stays live continuously with zero gap; unified checked `uint64` usage valuation without summing cumulative `session_provider_cost`; and added `controller/migrate_*.go`, `desktop/src/app/Pages.tsx`, `core/session_instructions.go`, and scaled latency/WAL benchmark gates.
- 2026-12-15 (rev 2): Updated ExecPlan per user direction to make `history_actions` strictly top-level sessions only (`message_id NOT NULL REFERENCES history_messages(id) ON DELETE CASCADE`, dropping `--parent`/`include_subagents` child merging) while retaining the entire redacted JSON parameters of `spawn_*` calls (`spawn_worker`, `spawn_orchestrator`, `spawn_agent`, etc.) in `ToolCallPresentation.RetainedParams` and `history_actions.params_json` across compaction and destroy.
