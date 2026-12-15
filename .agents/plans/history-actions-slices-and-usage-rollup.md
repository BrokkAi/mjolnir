# Structured Session Actions, Python-Sliced `read_session`, `mj history` CLI, and `mj usage` Rollup

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Today Mjolnir already captures rich transcript, tool-call, and usage telemetry in the daemon database (`mj.sqlite3`), spills heavy settled tool payloads into compressed daemon-local `.mjtd` cold detail files to cut archive bloat by ~85–90%, and indexes all top-level conversations across eight harnesses into the shared SessionWiki SQLite index (`index.db`). However, four practical gaps limit how operators and coding agents can inspect past work without re-introducing archive bloat:

1. **Tool-call analytics vanish at trim/archive time.** When settled tool calls are trimmed at turn end or indexed into SessionWiki's summary mode, Mjolnir drops structured exit codes, signals, frozen tool durations, and bounded command previews, keeping only a folded 120-rune text line. Neither humans nor agents can query *"which commands failed or took >30s across the last 10 sessions in this project?"* or progressively drill into a single warm tool call's full input/output from `.mjtd`.
2. **`read_session` pagination has flag conflicts and no aggregate view.** Agents must juggle mutually exclusive `start`, `tail`, `before`, and `limit` options, and have no one-call way to get a compact structural summary of a session (per-tool call/error/duration breakdown, capped failure/observation evidence refs, and whole-session usage/sub-agent totals) without reading pages of raw transcript text.
3. **Session discovery and CLI history access are incomplete.** Inside `mj-memory` MCP (the only history surface reachable from containerized or remote sessions), `search_history` requires a non-empty `query` and has no `project` or `since`/`until` time cutoff, so an agent cannot list recent sessions in a project or fix a clean cutoff boundary. On the CLI, there is no `mj history` command at all.
4. **`mj usage` is single-session/tree only and hides valuation assumptions.** Running `mj usage` requires `--session` or `--parent`; there is no project, workspace, date-range, or top-N-expensive-sessions CLI rollup, and neither `mj usage` nor the multi-session usage report separates *valuation assumptions* (such as pricing Claude Max or Codex Pro subscription usage at API list rates, catalog alias repricing, or requested-vs-served model fallback) from *missing-data coverage gaps*.

After this change completes, Mjolnir keeps ~150–250 bytes of structured tool-action metadata (`exit_code`, `signal`, frozen `duration_ms`, `started_at_ms`, and a bounded ≤256-rune command/target preview) forever in compact tool presentations and a durable SessionWiki side table—without inflating `.hel.zip` checkpoints or `mj.sqlite3` and without breaking standalone `sessionwiki 0.34.30` compatibility—while serving full input/output drill-down on demand from warm `.mjtd` files until session destroy/archive. Agents using `mj-memory` get three clean tools: an upgraded `search_history` (supporting optional/empty `query`, normalized `project`, and inclusive `since`/`until` cutoffs), an upgraded `read_session(session_id, slice_begin, slice_end, aggregate, ...)` using Python-style slices and one-call structured aggregation, and a new progressive-disclosure `query_actions` tool. Operators get a matching `mj history` CLI command group (`search`, `read`, `summary`, `actions`, `action`) plus project/range/top-N rollups and explicit valuation assumptions in `mj usage`.

You will be able to see it working end-to-end in an isolated daemon (`--instance` with private `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `SESSIONWIKI_DATA`) by running a session with failing and slow tool calls, suspending and destroying it, and observing that `mj history actions --project ... --failed`, `mj history read <id> --begin -1`, `mj history summary <id>`, `mj history action <action_id> --output --output-limit 4096` (before destroy, then reporting `archived` cleanly after destroy), and `mj usage --project ... --top 5` all return accurate, bounded, structured results while `.hel.zip` and `mj.sqlite3` remain compact and standalone `sessionwiki 0.34.30` still opens the shared `index.db` cleanly.

## Progress

- [x] (2026-12-14 12:52Z) Completed read-only reconnaissance across the Go codebase (`store`, `transcript`, `brokksessionwiki`, `sessionwiki`, `core`, `worker`, `workermcp`, `server`, `daemon`, `cli`, `logfmt` import boundaries) to verify every schema revision, relay protocol version, compatibility constraint, and test touchpoint.
- [x] (2026-12-14 13:00Z) Authored ExecPlan `.agents/plans/history-actions-slices-and-usage-rollup.md` covering Milestones 1 through 6.
- [ ] Milestone 1: Capture forever-kept compact tool-action metadata in `ToolCallPresentation` and SessionWiki durable table `tool_actions` (`durable_version = 3`, keeping `user_version = 10`).
- [ ] Milestone 2: Extend `core.HistoryQuery` wire contract, bump relay protocol 119 → 120 (`RelayHistoryV3Protocol`), update worker protocol gating, advertise upgraded `search_history` / `read_session` and new `query_actions` in `mj-memory` MCP, and regenerate instruction goldens.
- [ ] Milestone 3: Implement Python-slice + `aggregate` `read_session`, filtered/empty-query `search_history`, and daemon-backed `query_actions` (including `--parent`/sub-agent queries and `.mjtd` drill-down) in `go/internal/sessionwiki/` and wire daemon dependencies.
- [ ] Milestone 4: Expose `/api/v1/history/*` HTTP routes and add the `mj history` CLI command group (`search`, `read`, `summary`, `actions`, `action`) with help goldens and `l10n` catalogs.
- [ ] Milestone 5: Implement `LoadUsageRollup`, `GET /api/v1/usage/rollup`, explicit `ValuationMetadata`, and rollup mode in `mj usage`.
- [ ] Milestone 6: Run isolated-daemon end-to-end validation, standalone `sessionwiki 0.34.30` compatibility checks, import-boundary tests, and update `docs/`.

## Surprises & Discoveries

- Observation: `enrichSettledTool` in `go/internal/transcript/transcript.go:187-243` is already the single capture point for pre-trim metadata, called on every settled upsert in `go/internal/transcript/projection_session_update.go:624-625` (where `item.CreatedAtMs` and `item.LastChangedAtMs` are already in hand) and again inside `CompactToolCallForRetention` (`transcript.go:268`). However, `lastChangedAtMs` continues advancing on subsequent terminal/enrichment upserts (`projection_session_update.go:547,588`), so tool duration cannot be computed lazily at query time; it must be frozen once on first settlement when `Presentation.DurationMs == nil`.
  Evidence: Direct inspection of `go/internal/transcript/transcript.go:187-276` and `go/internal/transcript/projection_session_update.go:547-633`.

- Observation: `core.ToolCallPresentation` (`go/internal/core/transcript.go:239-266`) is shared verbatim by `CanonicalTranscriptBodyTool` in `.hel.zip` archives (`go/internal/core/archive.go:1064`), and `ToolCallPresentation.UnmarshalJSON` uses lenient decoding (`deny = false` at `core/transcript.go:291-294`). Adding optional `omitempty` fields to `ToolCallPresentation` therefore rides both `mj.sqlite3` and `.hel.zip` archives with zero store schema migration and full backward compatibility.
  Evidence: `go/internal/core/transcript.go:241-294`, `go/internal/core/archive.go:1052-1065`.

- Observation: SessionWiki's `index.db` has two independent version counters (`go/internal/brokksessionwiki/index.go:139-156`): cache `SchemaVersion = 10` (`PRAGMA user_version`) and durable `meta.durable_version` (baseline 1, currently migrated to 2). Bumping `user_version` to 11 or adding a 4th tuple element to `archive.transcript` (`decodeArchiveTranscript` at `index.go:575-577` rejects anything except 2 or 3 elements) breaks standalone `sessionwiki 0.34.30`. By contrast, adding a new durable table via `durableMigrations` v3 while keeping `user_version = 10` is completely ignored by standalone `sessionwiki 0.34.30` (`durable < latest` is false and `cacheSchemaNeedsWork` checks only the 7 known tables by name at `index.go:761-775`), survives cache rebuilds, and automatically triggers a `VACUUM INTO index.db.bak-v2` backup before running (`index.go:929-957`).
  Evidence: `go/internal/brokksessionwiki/index.go:133-156,290-370,549-600,761-775,862-957`.

- Observation: `go/internal/sessionwiki/` already imports `go/internal/store` (`store.LoadState()`, `store.SessionNativeConversations()`, `store.LoadSubagentReport()`), while `go/internal/logfmt/import_boundaries_test.go:50-52` forbids `sessionruntime -> sessionwiki`. That means `sessionwiki` can directly query daemon `store` helpers (`LoadSessionUsage`, `LoadUsageTree`, `materialized_transcript_items`, `subagent_accounting`) without breaking import boundaries, while `.hel.zip` checkpoint fallback (`sessionruntime.LoadToolCallDetailWithCheckpointFallbackFrom`) can be injected cleanly via a small callback from `daemon_process_run.go:594`.
  Evidence: `go/internal/logfmt/import_boundaries_test.go:31-100`, `go/internal/sessionwiki/sessionwiki_top_level.go:314-324`, `go/internal/sessionwiki/sessionwiki_history.go:258-265`.

- Observation: `go/internal/sessionwiki/sessionwiki.go:158-202` (`IndexedProjectDirectory`) stores container workspace paths (for example `/workspace/mjolnir`) for managed container sessions and host paths (for example `/home/jonathan/Projects/mjolnir`) for attached/worktree sessions, normalized via `brokksessionwiki.ProjectKey()` (`brokksessionwiki/util.go:625-717`, including Windows case/separator respelling). A `project` filter that compares only raw strings would silently miss Windows case variants, bare repository names, or container vs host paths for the same bundle.
  Evidence: `go/internal/sessionwiki/sessionwiki.go:158-202`, `go/internal/brokksessionwiki/util.go:625-717`.

- Observation: `mj usage` (`database_usage.go:596-750`, `sessionSummary`) and the multi-session report (`database_usage_report.go:196-650`, `LoadSessionUsageReport`) currently disagree on valuation and retention: `sessionSummary` prefers non-partial provider turn costs over API estimates and includes destroyed-but-retained sessions (`session_contexts` survives `deleteSessionRowsInTx` at `database_sessions.go:4021-4029`), whereas `LoadSessionUsageReport` is estimate-only (ignoring Grok provider turn costs), clock-hour-only (no arbitrary `since`/`until`), omits destroyed roots, and never joins project or workspace keys. Furthermore, `usage_pricing.go:3-15` records the `2026-10-14` API rate date and exclusions only in a source comment, and neither surface flags Claude Max / Codex Pro subscription turns priced at API list rates or silent catalog alias repricing (`usage_model_catalog.go:12-24`).
  Evidence: `go/internal/core/usage_pricing.go:3-15,58-258`, `go/internal/core/usage_model_catalog.go:12-24`, `go/internal/store/database_usage.go:596-825,1256-1295`, `go/internal/store/database_usage_report.go:196-650`.

- Observation: `mj-memory` MCP allowlists across Claude (`mcp__mj-memory__*`), Codex (`defaultToolsApprovalMode: "approve"`), and Antigravity (`workermcp.ToolNames()` eager tool list + `mcp(mj-memory/*)` grants) are all server-level or derived dynamically from `historyToolDefinitions()`, so adding `query_actions` requires zero per-harness allowlist hardcoding, though `workermcp/memory_mcp_test.go:109` and the worker/workerstaging `HistoryGuidance` goldens must be updated.
  Evidence: `go/internal/worker/acp_launch.go:472-478,508-517,641-646,666-674,729-839`, `go/internal/workermcp/memory_mcp.go:40-54`.

## Decision Log

- Decision: Store forever-kept compact tool-action metadata in two coordinated places with zero archive bloat: (1) optional `omitempty` fields on `core.ToolCallPresentation` (`exit_code`, `signal`, `duration_ms`, `command_preview`) captured once on first settlement in `enrichSettledToolAt`, and (2) a new durable SessionWiki side table `tool_actions` added via `durableMigrations` v3 while keeping `PRAGMA user_version = 10` and leaving `archive.transcript` tuples unchanged.
  Rationale: Preserves the ~85–90% size reduction from `#1637`, keeps `.hel.zip` and `mj.sqlite3` migration-free, survives `mj destroy` and `archive_after_days` across cache rebuilds, covers both Mjolnir and native harness sessions, and remains 100% compatible with standalone `sessionwiki 0.34.30`. Warm full input/output drill-down continues to use daemon-local `.mjtd` + verified `.hel.zip` fallback and degrades cleanly to `unavailable` once archived/destroyed.
  Date/Author: 2026-12-14 / Parent (agreed with user).

- Decision: Keep sub-agent sessions excluded from SessionWiki `index.db` forever storage, while letting `query_actions` / `mj history actions` inspect live or retained non-purged descendants via `include_subagents` / `--parent` directly from `materialized_transcript_items` + `.mjtd`, and explicitly reporting `omitted_purged_children` from `subagent_accounting` for descendants whose transcripts were purged.
  Rationale: Sub-agents produce several times the tool volume of top-level sessions and were deliberately excluded from SessionWiki in `#1602` and `session-search-top-level.md`. Reading retained children from `mj.sqlite3` while reporting purged descendants explicitly gives full tree visibility during and shortly after orchestrated runs without bloating forever archives or silently hiding missing child work.
  Date/Author: 2026-12-14 / Parent.

- Decision: Replace `read_session`'s advertised pagination flags with Python-style `slice_begin`, `slice_end`, and `aggregate` (`bool`), while keeping legacy `start`, `tail`, `before`, and `limit` decoded (unadvertised) on the wire for older active workers and resumed transcripts, gated at `RelayHistoryV3Protocol = 120`. Do not revive `get_session_brief` and do not add a top-level `mj summary` command or slow down default `mj sessions --session`.
  Rationale: Python slicing eliminates the mutual-exclusion rules between `start`/`tail`/`before`/`limit`, supports `-1, null` for the last message and `null, null, aggregate=true` for a whole-session summary without a `limit: 0` hack, and keeps `mj-memory` lean at exactly three tools (`search_history`, `read_session`, `query_actions`). On the CLI, `mj history summary` provides an ergonomic thin alias over `mj history read --aggregate`.
  Date/Author: 2026-12-14 / User + Parent.

- Decision: When `role` is specified on `read_session`, apply `slice_begin` and `slice_end` in the role-filtered index space (while still returning unfiltered `i` on every message plus `total_messages`, `filtered_messages`, and resolved `slice` bounds in the header), and pack from the right under `max_chars` whenever a slice is tail-anchored (`slice_begin < 0 && slice_end == nil`, or `slice_end < 0`).
  Rationale: Slicing unfiltered indices with `role="dialogue"` causes `(-1, null, role="dialogue")` to return empty whenever a session ends in tool calls. Slicing role-filtered indices makes `(-1, null, role="dialogue")` and `(-10, null, role="user")` always work as expected, while the tool description instructs callers to omit `role` when expanding an unfiltered `search_history` hit index `i`. Right-packing tail-anchored slices preserves the proven behavior of `historyBackwardPage` so oversized earlier messages never truncate the final outcome.
  Date/Author: 2026-12-14 / Parent.

- Decision: Expose `search_history` session listing by making `query` optional/empty (rather than adding a 4th `list_sessions` MCP tool), adding normalized `project` (`ProjectKey` + bare-basename match) and parsed RFC3339/ISO-date inclusive `since`/`until` bounds included in the cursor fingerprint.
  Rationale: Matches how `GET /api/v1/wiki/search` already lists recent sessions when `q` is empty, keeps `mj-memory` at three tools, and gives agents both project-scoped discovery and an inclusive upper-bound cutoff (`until`) so analysis does not drift as concurrent sessions run.
  Date/Author: 2026-12-14 / User + Parent.

- Decision: Implement `mj usage` project/workspace/range/top-N rollups via a new `store.LoadUsageRollup` query and `GET /api/v1/usage/rollup` route (rather than mutating the 24-hour TUI clock-hour widget contract `SessionUsageReport`), unifying provider-cost-preferred-then-estimate valuation and adding explicit `ValuationMetadata` across both `mj usage` single/tree and rollup outputs.
  Rationale: Keeps the TUI/web 24-hour usage graph contract untouched while fixing the provider-vs-estimate split, supporting arbitrary date ranges, including destroyed-but-retained root sessions via `session_contexts`, and clearly separating valuation assumptions (API rates as of `2026-10-14`, subscription-at-API-rates, catalog alias repricing, requested-model fallback) from true missing-usage coverage gaps.
  Date/Author: 2026-12-14 / Parent.

- Decision: Keep out of scope: retrospective/analyst skill generation (`atel skill analyst`), standalone SQLite telemetry export (`mj history export`), immutable `.atel/scopes/*.json` manifest files, and project-local repo SQLite stores.
  Rationale: Explicitly scoped out by user; the `since`/`until` bounds on `search_history`, `query_actions`, and `mj usage` deliver the practical cutoff benefit without manifest ceremony.
  Date/Author: 2026-12-14 / User.

## Outcomes & Retrospective

Pending implementation. This section will be updated as each milestone lands and is validated.

## Context and Orientation

Mjolnir is a Go program under `go/` split into a **control plane** (the per-user persistent daemon `mj daemon-run`, living in `go/internal/daemon`, `go/internal/controller`, `go/internal/sessionruntime`, `go/internal/store`, `go/internal/server`, and `go/internal/sessionwiki`) and a **data plane** (`mj-worker`, one per active session, running locally, in a container, or over SSH/EC2, living in `go/internal/worker`, `go/internal/workermcp`, and `go/cmd/mj-worker`). The CLI entrypoint is `go/cmd/mj` over `go/internal/cli`. Use `go/scripts/go-dev` for fast `go test`, `go vet`, and compile checks (package paths relative to `go/`), and `go/scripts/build.sh` to build runnable `go/bin/mj` and `go/bin/mj-worker` binaries with the required embedded worker stamp. Never run tests against the host's default instance or default `~/.local/share/sessionwiki/index.db`; always isolate live tests with `--instance <name>`, `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `SESSIONWIKI_DATA`.

Four storage and transport layers participate in this plan:

1. **Daemon SQLite store (`<data_dir>/mj.sqlite3`) and cold `.mjtd` tool-detail files (`<data_dir>/tool-details/<session_id>.mjtd`).** The daemon projects live worker Agent Client Protocol (ACP) events into `materialized_transcript_items` (`go/internal/store/data/database/baseline.sql:80-91`, current schema revision `200`, floor `193` for upgraded stores in `go/internal/store/database.go:42-58`). Each row holds `created_at_ms`, `last_changed_at_ms`, `item_kind`, `settled`, `detail_offset`, `detail_len`, and `body_json` (`core.TranscriptBody`). When a tool settles (`completed` or `failed`), `enrichSettledTool` (`go/internal/transcript/transcript.go:187-243`) populates compact metadata on `core.ToolCallPresentation` (`go/internal/core/transcript.go:241-266`). At turn end, `spillToolDetailBatch` (`go/internal/store/database_materialized.go:1671`) compacts settled tool and standalone terminal rows >4 KiB via `CompactToolCallForRetention` (`transcript.go:251-347`), appending the original full JSON into a Zstd/CRC32 framed `.mjtd` file (`go/internal/store/database_tool_details.go:24-232`) and storing `(detail_offset, detail_len)` on the SQLite row. Clicking or calling `LoadToolCallDetail` (`database_materialized.go:1803-1851`, plus verified `.hel.zip` checkpoint fallback in `go/internal/sessionruntime/tool_detail.go:32-90`) hydrates a single item in one positional read. Suspend writes a `.hel.zip` checkpoint containing compact `canonical/session.json` (`go/internal/core/archive.go:1052-1075`) without copying `.mjtd`. Destroy (`mj destroy`) or `archive_after_days` deletes the `sessions` row, cascades `materialized_transcript_items`, and unlinks `.mjtd`, while retaining `session_contexts`, `session_turn_usage`, `session_turn_selections`, `session_provider_cost`, and `subagent_accounting` (`go/internal/store/database_sessions.go:4013-4029`).

2. **Shared SessionWiki SQLite index (`$SESSIONWIKI_DATA/index.db`, default `~/.local/share/sessionwiki/index.db`).** Implemented in `go/internal/brokksessionwiki/` (ported from `brokk-sessionwiki 0.34.30`, `PortedVersion` at `index.go:137`) and driven by `go/internal/sessionwiki/`. Derived cache tables (`files`, `messages`, external-content FTS5 `msgs` using `porter unicode61`) are versioned by `PRAGMA user_version = 10` (`SchemaVersion = 10`). Durable tables (`meta`, `summaries`, `tags`, `notes`, `archive`) survive rebuilds and are versioned separately by `meta.durable_version` (currently `2`, `index.go:290-370`). `MjolnirAdapter` (`go/internal/sessionwiki/sessionwiki.go:232-256,698-828`) indexes top-level Mjolnir sessions (live transcripts or `.hel.zip` checkpoints; sub-agents are excluded at `:1112`). Native adapters (`go/internal/brokksessionwiki/adapters_*.go`) index external Claude Code, Codex, Kimi, Grok, Muse, DSH, OpenCode, and Antigravity sessions, pairing calls and results via `FoldToolParts` (`tool_summary.go:47-160`) into one compact summary line (`RenderSummary`, `tool_summary.go:179-205`). When a session's source disappears (including after `mj destroy`, which first calls `IndexBeforeDestroy`), `archiveOrPrune` (`index_sync.go:646-815`) preserves its messages in the durable `archive` table.

3. **`mj-memory` MCP server and worker relay.** Inside each session target, `mj-worker` launches `worker memory-mcp --history-socket <path>` (`go/internal/workermcp/memory_mcp.go`, `memory_mcp_history.go`). Tool calls decode into sealed `core.HistoryQuery` variants (`go/internal/core/history.go:38-201`, strict JSON decoding denying unknown fields), pass through `worker.historyEndpoint` (`go/internal/worker/worker_runtime_history.go:84-235`, which gates per-feature capabilities using `core.HistoryQueryProtocolRequirement` against the connected controller's protocol version, currently `RelayProtocolVersion = 119` in `go/internal/core/relay.go:362` with `RelayMinProtocolVersion = 1`), and are polled and executed on the daemon via `sessionruntime.HistoryExecutor` wired in `go/internal/daemon/daemon_process_run.go:594` to `sessionwiki.HistoryExecute` (`go/internal/sessionwiki/sessionwiki_history.go:82`). Responses are capped at `core.MaxResponseBytes` (1 MiB) and bounded by a 4-permit semaphore and 60-second SQLite progress-handler deadline.

4. **Daemon HTTP API, CLI, and Usage accounting.** `go/internal/server/server_api_routes.go:132-274` mounts `/api/v1` behind `requireAPIAuth` (loopback token, API bearer token, or viewer cookie). `go/internal/cli/root.go` builds the command tree via `clapOf` / `subcommand` / `group` / `leaf` (`go/internal/cli/ec2.go:152-231` is the canonical nested command group pattern); every user-facing help string uses `l10n.Text` checked by `go -C go/scripts/l10ncheck run . -update ../..` and verified by `cli/golden_test.go` and `cli/help_language_test.go`. Usage pricing lives in `go/internal/core/usage.go`, `usage_pricing.go` (API list rates checked `2026-10-14` in `UsdTicks = 10^10` per USD), `usage_model_catalog.go`, `usage_report.go`, and `go/internal/store/database_usage.go` / `database_usage_report.go`.

## Plan of Work

Work proceeds in six incremental, independently verifiable milestones. Each milestone leaves the repository compiling, linted, and tested on its own.

### Milestone 1: Forever-kept compact tool-action metadata (`core`, `transcript`, `brokksessionwiki`, `sessionwiki`)

Goal: Capture structured, fixed-bound tool-action facts (`exit_code`, `signal`, frozen `duration_ms`, `started_at_ms`, and a ≤256-rune one-line command/target preview) before retention trimming discards raw payloads, and persist them in a durable SessionWiki `tool_actions` side table that survives `mj destroy`, `archive_after_days`, and cache rebuilds while staying 100% compatible with standalone `sessionwiki 0.34.30`.

First, in `go/internal/core/transcript.go`, add four optional `omitempty` fields to `ToolCallPresentation` (lines 241–266): `ExitCode *int64`, `Signal *string`, `DurationMs *int64`, and `CommandPreview *string`. Keep `UnmarshalJSON` lenient (`deny = false`) so existing rows and older `.hel.zip` archives deserialize unchanged, and older readers ignore the new fields.

Second, in `go/internal/transcript/transcript.go`, introduce `enrichSettledToolAt(body *core.TranscriptBody, createdAtMs, settledAtMs int64)` (keeping `enrichSettledTool` as a convenience wrapper passing `0, 0` only where timestamps are unavailable). Inside `enrichSettledToolAt`, while `body` is a settled (`completed` or `failed`) and untrimmed `core.TranscriptBodyTool`: extract `outcome := ToolOutcomeFromRawOutput(rawOutput)` and observe every attached `TerminalOutputs` record via `outcome.ObserveTerminal` (reusing the exact precedence already in `ToolOutputIsError` at lines 169–181), recording `presentation.ExitCode = outcome.ExitCode` and `presentation.Signal = outcome.Signal`; freeze `presentation.DurationMs` ONLY when `presentation.DurationMs == nil && createdAtMs > 0 && settledAtMs >= createdAtMs` so later terminal/enrichment upserts never move duration; and capture `presentation.CommandPreview` before clearing `presentation.Source` at line 238. Derive `CommandPreview` from a dedicated bounded helper `boundedCommandPreview(call, presentation)` that prefers the allowlisted identifier-only summary for Mjolnir MCP tools (matching `go/internal/core/mjolnir_mcp.go` and `brokksessionwiki/tool_summary_mjolnir.go` so prompts, instructions, and message bodies are never stored), otherwise uses the shell command string or argv from `commandSource` (sanitized via `core.SanitizeTerminalText`, whitespace-collapsed to one line, capped at 256 runes), otherwise falls back to the primary file path/URL/query argument capped at 256 runes. Update `upsert` in `go/internal/transcript/projection_session_update.go:624-625` to call `enrichSettledToolAt(&item.Body, item.CreatedAtMs, item.LastChangedAtMs)`, and update `CompactToolCallForRetention` (`transcript.go:251-325`) to accept optional `(createdAtMs, lastChangedAtMs)` via `CompactTranscriptBodyForRetentionAt` so `spillToolDetailBatch` in `go/internal/store/database_materialized.go:1757` also populates the new fields on any legacy unsettled/uncompacted row before spilling to `.mjtd`.

Third, extend `go/internal/brokksessionwiki/model.go` and `tool_summary.go` so in-memory `ToolResult` carries optional `ExitCode *int64` and `Signal *string`, and `ToolSummary` carries optional `StableID string`, `ToolKind string`, `CommandPreview string`, `ExitCode *int64`, `Signal *string`, `StartedAtMs *int64`, and `DurationMs *int64`. Update `FoldToolParts` (`tool_summary.go:47-160`) so that when a call and result pair both have non-nil timestamps with `result.Ts >= call.Ts`, `DurationMs` is recorded as `(result.Ts - call.Ts).Milliseconds()`, `StartedAtMs` is recorded from `call.Ts.UnixMilli()`, and `ExitCode`/`Signal` propagate from `ToolResult`. Update `adapters_codex.go:1490-1525` to populate `ToolResult.ExitCode` (and `DurationMs` if `duration_seconds` is present) where it already parses exit codes, and keep `RenderSummary` (`tool_summary.go:179-205`) backward-compatible so FTS text format stays intact.

Fourth, add durable migration v3 in `go/internal/brokksessionwiki/index.go` (`durableMigrations`, lines 290–370) while leaving `SchemaVersion = 10` (`PRAGMA user_version = 10`) and `archive.transcript` 2/3-element tuples completely untouched. Migration v3 creates the durable table `tool_actions`:

    CREATE TABLE IF NOT EXISTS tool_actions (
        session_id TEXT NOT NULL,
        msg_index INTEGER NOT NULL,
        stable_id TEXT NOT NULL DEFAULT '',
        tool_name TEXT NOT NULL,
        tool_kind TEXT NOT NULL DEFAULT '',
        preview TEXT NOT NULL DEFAULT '',
        is_error INTEGER,
        exit_code INTEGER,
        signal TEXT,
        started_at_ms INTEGER,
        duration_ms INTEGER,
        output_lines INTEGER,
        error_snippet TEXT,
        PRIMARY KEY (session_id, msg_index)
    );
    CREATE INDEX IF NOT EXISTS idx_tool_actions_tool ON tool_actions(tool_name, session_id);
    CREATE INDEX IF NOT EXISTS idx_tool_actions_error ON tool_actions(is_error, session_id);
    CREATE INDEX IF NOT EXISTS idx_tool_actions_started ON tool_actions(started_at_ms);

Update `indexOne` / `insertMessages` (`go/internal/brokksessionwiki/index_sync.go:120-196`) to atomically replace `tool_actions` rows for the synced `session_id` from every `RoleTool` message carrying `ToolEventSummary` (applying `brokksessionwiki.Redact` to `preview` and `error_snippet` before writing). In `archiveOrPrune` (`index_sync.go:646-760`), preserve `tool_actions` whenever a session is archived into `archive`, and delete `tool_actions WHERE session_id = ?` only when a session is pruned (e.g. `SESSIONWIKI_NO_ARCHIVE` or empty messages). In `go/internal/sessionwiki/sessionwiki.go`, update `transcriptIndex.tool` (`:698-828`) to copy `stable_id`, `ToolKind`, `CommandPreview`, `ExitCode`, `Signal`, `StartedAtMs` (`createdAtMs`), and `DurationMs` from `ToolCallPresentation` (and standalone `TranscriptBodyTerminalOutput` exit code/signal/duration) into `brokksessionwiki.ToolSummary`, and bump `sessionParseFormatVersion` once so live Mjolnir sessions re-populate `tool_actions`. Add an optional backfill pass in `IndexBeforeDestroy` (`sessionwiki.go:2099-2140`) automatically benefiting from the updated `MjolnirAdapter`.

Result and proof: Running `go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store` passes new unit and round-trip tests proving that (a) settled tool calls retain `exit_code`, `signal`, frozen `duration_ms`, and `command_preview` across `CompactToolCallForRetention` and `.hel.zip` archive round-trips while keeping compacted row size within a few hundred bytes, (b) `durable_version = 3` creates `tool_actions` while keeping `PRAGMA user_version = 10` and passing a simulated standalone `0.34.30` open/read/rehydrate test, and (c) destroying an indexed Mjolnir session preserves its `tool_actions` rows across cache rebuilds.

### Milestone 2: Wire contract, relay protocol 120, and `mj-memory` MCP upgrades (`core`, `worker`, `workermcp`, `workerstaging`)

Goal: Define the versioned wire contract for Python-sliced + `aggregate` `read_session`, filtered/listing `search_history`, and the new `query_actions` MCP tool while keeping full backward compatibility with protocol 1–119 controllers and workers.

First, in `go/internal/core/relay.go`, define `RelayHistoryV3Protocol uint32 = 120` directly after `RelayCrashReportsProtocol = 119` (line 361) and advance `RelayProtocolVersion = RelayHistoryV3Protocol` (leaving `RelayMinProtocolVersion = 1`). Update `RelayVersionRangeCurrent` in `go/internal/core/relay_protocol.go:47` and the version pin test in `go/internal/core/relay_protocol_test.go:1275-1276`.

Second, in `go/internal/core/history.go`:
- Extend `HistoryQueryReadSession` (lines 93–107) with `SliceBegin *int64` (`json:"slice_begin,omitempty" serde:"default"`), `SliceEnd *int64` (`json:"slice_end,omitempty" serde:"default"`), and `Aggregate bool` (`json:"aggregate,omitempty" serde:"default"`). Keep `Start`, `Offset`, `Role`, `Limit`, `MaxChars`, `Tail`, `Before`, `MaxMessageChars` intact for legacy wire decoding. In `Validate()`: reject mixing slice fields (`SliceBegin != nil || SliceEnd != nil`) with legacy pagination fields (`Start != 0 || Tail || Before != nil`), and reject `Aggregate` combined with `Offset != 0 || MaxMessageChars != nil || Tail || Before != nil || Start != 0`. Because `DecodeHistoryQuery` pre-fills `Limit: PageDefault()`, do not reject the default `Limit` when `Aggregate` is true, so minimal calls like `{session_id, aggregate: true}` validate cleanly.
- Extend `HistoryQuerySearchHistory` (lines 46–58) with `Project *string`, `Since *string`, and `Until *string` (all `omitempty` + `serde:"default"`). Relax `Validate()` so `Query` may be empty (`""`) when listing recent sessions (with or without `Project`/`Since`/`Until`/`SessionIDs`/`Cursor`), while rejecting `ContextMessages > 0` when `Query == ""` (no anchor hits to expand) and validating that `Since` and `Until` parse as RFC3339 or `YYYY-MM-DD` dates and `Since <= Until` when both are set.
- Add sealed variant `HistoryQueryQueryActions` to `HistoryQuery` with fields: `ActionID *string`, `SessionID *string`, `SessionIDs *[]string`, `IncludeSubagents bool`, `Project *string`, `Tool *string`, `Command *string`, `Search *string`, `FailedOnly bool`, `ExitCode *int64`, `MinDurationMs *int64`, `Since *string`, `Until *string`, `SummaryOnly bool`, `IncludeInput bool`, `IncludeOutput bool`, `OutputLimit *uint64`, `Limit uint64` (default 50, max 100), and `Cursor *string`. Register it in `HistoryQueryToolName`, `MarshalJSON`, `DecodeHistoryQuery` (default `Limit: 50`), and `Validate()` (rejecting `IncludeInput`/`IncludeOutput`/`OutputLimit` when `ActionID == nil`, rejecting `OutputLimit` without `IncludeOutput`, bounding `OutputLimit` to `1..262144` with default `8192`, and rejecting list filters `Tool`/`Command`/`Search`/`FailedOnly`/`ExitCode`/`MinDurationMs`/`SummaryOnly`/`Cursor` when `ActionID != nil`).
- Update `HistoryQueryProtocolRequirement` (`core/history.go:404-420`) so `HistoryQueryQueryActions`, any `HistoryQueryReadSession` using `SliceBegin != nil || SliceEnd != nil || Aggregate`, and any `HistoryQuerySearchHistory` using `Query == "" || Project != nil || Since != nil || Until != nil` require `RelayHistoryV3Protocol` (120). Plain legacy `read_session` and `search_history` calls continue to require their old protocol levels (16 / 92 / 94).

Third, in `go/internal/worker/worker_runtime_history.go:95-99`, add the `RelayHistoryV3Protocol` hint branch in `RequestsForProtocol` telling callers they can upgrade/restart the daemon or retry without v3 options (`slice_begin`/`slice_end`/`aggregate`, `project`/`since`/`until`/empty-query, or `query_actions`).

Fourth, in `go/internal/workermcp/memory_mcp_history.go`:
- Update `search_history` JSON schema (`:282-313`): make `query` optional (remove from `required`), add `project`, `since`, and `until`, and explain both full-text search and empty-query session listing plus the `until` inclusive cutoff.
- Update `read_session` JSON schema (`:316-348`): advertise `session_id` (required), `slice_begin` (`["integer", "null"]`), `slice_end` (`["integer", "null"]`), `aggregate` (`boolean`), `role`, `offset`, `max_chars`, `max_message_chars`. Stop advertising legacy `start`, `tail`, `before`, `limit` (while continuing to dispatch them cleanly via `core.DecodeHistoryQuery` for resumed transcripts). Document Python negative slice semantics, role-filtered slicing, right-packing for tail slices, and `aggregate: true`.
- Add the third advertised tool `query_actions` with concise progressive-disclosure documentation (list returns metadata + ≤256-rune preview only; pass `action_id` with `include_input` / `include_output` + `output_limit` for single-action drill-down).
- Update `HistoryGuidance` in `go/internal/core/session_instructions.go:252` concisely (keeping guidance tight, mentioning `search_history`, `read_session`, and `query_actions`), add a `mj-memory.query_actions` summary rule in `go/internal/brokksessionwiki/tool_summary_mjolnir.go` (identifier fields only: `action_id`, `session_id`, `project`, `tool`, `failed_only`, `summary_only`), update `go/internal/workermcp/memory_mcp_test.go:109` (`["search_history", "read_session", "query_actions"]`), and regenerate instruction goldens under `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/`.

Result and proof: `go/scripts/go-dev test ./internal/core ./internal/worker ./internal/workermcp ./internal/workerstaging` passes strict-decode, protocol-gate (v92/v94/v119 vs v120), MCP `tools/list` (exact 3 tools), and golden tests.

### Milestone 3: Engine implementation for slices, `aggregate`, filtered/listing `search_history`, and `query_actions` (`sessionwiki`, `daemon`)

Goal: Implement all query semantics once in `go/internal/sessionwiki/` so both `mj-memory` MCP (via worker relay) and `mj history` CLI (via Milestone 4 HTTP routes) share a single authoritative engine.

First, define a lightweight optional dependency struct `sessionwiki.HistoryDeps` containing `ToolDetailLoader func(ctx context.Context, sessionID, stableID string) (*core.ToolCallDetailResult, error)` (and native-agent twin `NativeToolDetailLoader`) plus `ProjectBundleDirs func(projectQuery string) []string` (resolving host paths and container `/workspace/...` paths belonging to the same configured bundle). Wire a closure `sessionwiki.NewHistoryExecutor(deps)` in `go/internal/daemon/daemon_process_run.go:594` (passing `sessionruntime.LoadToolCallDetailWithCheckpointFallbackFrom` and config bundle resolution), while keeping `sessionwiki.HistoryExecute` working in unit tests with nil `deps` (degrading cleanly to `store.LoadToolCallDetail` without checkpoint fallback). This preserves `go/internal/logfmt/import_boundaries_test.go:50-52` (`sessionruntime` still never imports `sessionwiki`).

Second, implement Python-slice paging and `aggregate` in `go/internal/sessionwiki/sessionwiki_history.go`:
- Add a clean slice resolver `resolvePythonSlice(n int, begin, end *int64, defaultWindow int) (lo, hi int, tailAnchored bool)`: normalize negative indices by adding `n`, clamp to `[0, n]`, if `lo > hi` set `lo = hi`; when both `begin` and `end` are nil, use `[0, min(n, defaultWindow)]` when `aggregate == false` and `[0, n]` when `aggregate == true`. Set `tailAnchored = (begin != nil && *begin < 0 && end == nil) || (end != nil && *end < 0)`.
- In `historyReadPage`, when using slice mode: filter `messages` by `role` first; resolve `[lo, hi)` over `matching`; record `filtered_messages` (when `role != nil`) and `slice: {begin: lo, end: hi}` in the response header alongside `total_messages` (unfiltered). When `aggregate == false`: if `tailAnchored`, pack backward from `hi-1` down to `lo` under `max_chars` and the 100-message cap (emitting `earlier: {slice_begin: lo, slice_end: firstPos}` if truncated on the left, and `next: {slice_begin: hi-1, slice_end: hi, offset: nextOffset}` if the newest single message overflowed `max_chars`); otherwise pack forward from `lo` up to `hi`, emitting `next: {slice_begin, slice_end, offset?}`. Legacy `start`/`tail`/`before`/`limit` calls continue through `historyForwardPage`/`historyBackwardPage` unchanged.
- When `aggregate == true`: omit `messages` and build `summary` over the resolved slice `matching[lo:hi]` (translating `matching[lo:hi]`'s unfiltered `i` bounds to match `tool_actions` rows for `row.SessionID` in that index range, falling back to parsing `messages` role counts and compact tool lines when a pre-v3 archived session has no `tool_actions` rows yet!). Return:
  - `slice_scope`: `"full"` when `lo == 0 && hi == len(matching) && role == nil`, else `"partial"`.
  - `message_counts`: `{user, assistant, tool, total}`.
  - `actions`: `{total, errors, with_exit_code, non_zero_exit, total_duration_ms, unknown_duration, by_tool: [{tool, calls, errors, total_duration_ms, max_duration_ms}]}`.
  - `observations`: capped at 5 sample refs per kind (`tool_errors`, `slow_actions`, plus `turn_retries_or_interruptions` / `compactions` from daemon `api_events` on Mjolnir full slices), each ref carrying `{i, stable_id?, action_id?, tool, preview, exit_code?, duration_ms?, error_snippet?}` so the caller can immediately jump to `read_session(id, i, i+1)` or `query_actions(action_id=...)`.
  - `session_usage` and `subagents`: populated ONLY on `"full"` slices for Mjolnir sessions with retained daemon accounting (`store.LoadUsageTree`), explicitly labeled `scope: "session_total"`, showing token/cost summary, coverage, valuation basis, and descendant count/task names.

Third, upgrade `search_history` in `go/internal/sessionwiki/sessionwiki_search_history.go`:
- Add a shared `parseHistoryTimeBound(raw string, isUpper bool) (time.Time, error)` helper accepting RFC3339 (with fractional seconds and any timezone offset) or `YYYY-MM-DD` (expanding `since` to `00:00:00Z` and `until` to `23:59:59.999999999Z`). Parse `files.started` and `files.ended` timestamps with RFC3339 rather than naive string comparison. Filter sessions so `since` requires `effectiveEnded >= since` (or `started >= since` if `ended` absent) and `until` requires `effectiveStarted <= until` (and for `search_history` hits inside live sessions when `until` is given, note in header if session ended after `until` vs strictly inside the cutoff; for `query_actions`, filter individual actions strictly by `started_at_ms <= until.UnixMilli()` so future work never leaks across the cutoff!).
- Add `matchesProjectFilter(storedProject, query string, bundleDirs []string) bool`: normalize via `brokksessionwiki.ProjectKey`; match exact normalized path, any sibling path in `bundleDirs` (bridging host checkout paths and container `/workspace/...` paths for the same bundle), or—when `query` contains no path separator (`/` or `\`)—case-insensitive match against the last path component of `storedProject`.
- Add `project`, `since`, `until`, and `list_mode` to `searchHistoryFingerprint` (`:392-411`) so pagination cursors cannot cross filter boundaries.
- Add the empty-query listing branch before FTS compilation: when `params.Query == ""`, filter the already-loaded `searchHistoryFiles` map by `scope` (if `session_ids` given), `project`, `since`, `until`, visibility (`isChildLenient`), and global self-exclusion (`self_hits_omitted`), order by `orderKey` (`newest`/`oldest`), apply the existing global cursor boundary, and return `{sessions: [{session_id, title, tool, project?, total_messages, started?, ended?, indexed_at?, active?}], self_hits_omitted?, next_cursor?}` with zero FTS scan.

Fourth, implement `query_actions` in a new file `go/internal/sessionwiki/sessionwiki_actions.go`:
- Define canonical `action_id` encoding: `<session_id>:<stable_id>` when a `stable_id` is known (all Mjolnir sessions), or `<session_id>#<msg_index>` for native/archived rows without a `stable_id`.
- **List/summary mode (`action_id == nil`):**
  1. Resolve candidate top-level sessions from `session_id`/`session_ids` (supporting `"self"`, prefixes, native UUIDs), `project`, `since`, `until` using the same visibility and project/time helpers as `search_history`.
  2. Query `tool_actions` from `index.db` for those sessions (applying `tool`, `command`, `search` case-insensitive substring on `preview`/`error_snippet`, `failed_only`, `exit_code`, `min_duration_ms`, and strict `started_at_ms` bounds for `since`/`until`).
  3. When `include_subagents == true` and explicit session(s) are selected, walk descendants via `subagent_accounting` in `mj.sqlite3`: for every child that still has a `sessions` row, project its `materialized_transcript_items` (`item_kind IN ('tool', 'terminal_output')`) through the same filter predicates (and also check `native_agent_transcript` for native sub-agents owned by the session); for every child whose `sessions` row was purged/deleted, add `{child_session_id, parent_session_id, task_name, category}` to `omitted_purged_children`!
  4. Never include full input or output payloads in list results; set `detail_available: true` only when the session has a live/suspended daemon row with inline or `.mjtd`/checkpoint detail.
  5. Compute compact rollup `summary: {total, errors, non_zero_exit, total_duration_ms, by_tool, observations}` across all matched actions in the bounded scope; when `summary_only == true`, return `summary` plus `omitted_purged_children` and omit the per-action `actions` array; otherwise return a cursor-paginated slice (`limit`, default 50, max 100) ordered deterministically by `(started_at_ms DESC, session_id, msg_index)` alongside `summary` and `next_cursor`.
- **Single-action drill-down mode (`action_id != nil`):**
  1. Parse `action_id`, verify session visibility (and native-agent owner check if child), load the action's compact metadata from `tool_actions` or `materialized_transcript_items`.
  2. When `include_input` or `include_output` is true, invoke `deps.ToolDetailLoader(ctx, sessionID, stableID)` (or `NativeToolDetailLoader` for native children). On `ToolCallDetailResultFull`: extract input JSON (for `include_input`, redacted via `brokksessionwiki.Redact`, preserving JSON scalar types) and rendered output text (for `include_output`, via `transcript.ToolOutput`, redacted via `brokksessionwiki.Redact`, truncated on a valid UTF-8 boundary to `output_limit` bytes, returning `{text, captured_bytes, limit_bytes, truncated}`). On `ToolCallDetailResultUnavailable` or archived/native-only session with no `.mjtd`: return all structured action metadata plus `detail_unavailable_reason` (never error out or fabricate missing output).

Result and proof: `go/scripts/go-dev test ./internal/sessionwiki ./internal/daemon ./internal/logfmt` passes unit and integration tests covering Python negative/positive slices, role-filtered slicing, right-packing overflow, `aggregate: true` on full and partial slices, `search_history` empty-query listing + `project` (including Windows respelling and container bundle paths) + `since`/`until` + cursor fingerprint checks, `query_actions` filtering + `--parent`/`include_subagents` with both live and purged children + `.mjtd` drill-down + archived graceful degradation, and import-boundary tests.

### Milestone 4: Daemon HTTP `/api/v1/history/*` routes and `mj history` CLI (`server`, `client`, `daemon`, `cli`, `l10n`)

Goal: Expose the exact Milestone 3 engine over the daemon HTTP API and add the `mj history` CLI command group so humans and host scripts have first-class access to history search, session listing, Python-sliced transcript reading, session summaries, and progressive-disclosure tool-action inspection.

First, in `go/internal/server/`:
- Add `HistoryExecute(ctx context.Context, query core.HistoryQuery) (any, error)` (or typed request/response wrappers) to `ServerBackend` in `go/internal/server/server_api_subagent_backend.go`, implemented in `go/internal/daemon/daemon_state.go` by calling the exact same `sessionwiki` engine used by `mj-memory` MCP (with `callerSessionID = nil`, so CLI/API callers see all top-level sessions including active ones without self-exclusion).
- Register four routes under `/api/v1` (`requireAPIAuth`) in `go/internal/server/server_api_routes.go`:
  - `POST /history/search` (decodes `core.HistoryQuerySearchHistory`)
  - `POST /history/read` (decodes `core.HistoryQueryReadSession`)
  - `POST /history/actions` (decodes `core.HistoryQueryQueryActions` in list/summary mode)
  - `GET /history/actions/{action_id}` (query params `include_input`, `include_output`, `output_limit`, dispatches `core.HistoryQueryQueryActions` in drill-down mode)
- Add matching client methods in `go/internal/client/http_sessions.go` and `go/internal/cli/api_client.go`.

Second, in `go/internal/cli/`:
- Create `go/internal/cli/history_commands.go` following the nested-group pattern of `go/internal/cli/ec2.go:152-231`:
  - `mj history search [QUERY]` (`--project`, `--session` repeatable, `--role`, `--since`, `--until`, `--order`, `--limit`, `--context`, `--max-chars`, `--cursor`, `--json`). When `QUERY` is omitted, lists matching sessions cleanly in a compact table (`ID  ENDED  PROJECT  TITLE`).
  - `mj history read <SESSION_ID>` (`--begin`, `--end`, `--role`, `--offset`, `--max-chars`, `--max-message-chars`, `--aggregate`, `--json`).
  - `mj history summary <SESSION_ID>` (`--begin`, `--end`, `--role`, `--json`) — thin alias setting `Aggregate: true` and rendering a clean human overview of message counts, tool breakdown (calls, errors, duration), capped failure/slow observations with ready-to-run drill-down hints, and full-slice usage/sub-agent totals.
  - `mj history actions` (`--session`, `--parent`, `--project`, `--tool`, `--command`, `--search`, `--failed`, `--exit-code`, `--min-duration-ms`, `--since`, `--until`, `--summary`, `--limit`, `--cursor`, `--json`). `--parent <id>` sets `SessionID: <id>` and `IncludeSubagents: true`. Human output prints bounded single-line rows (`ACTION_ID  TOOL  STATUS/EXIT  DUR  PREVIEW`) and a compact footer if `omitted_purged_children` is non-empty.
  - `mj history action <ACTION_ID>` (`--input`, `--output`, `--output-limit`, `--json`). Human output escapes control sequences via `core.SanitizeTerminalText`, shows metadata + explicit `detail unavailable: <reason>` when archived.
- Register `commandHistory` in `go/internal/cli/root.go` and dispatch it in `go/internal/cli/main.go`. Call `speakEnglish()` on `--json` paths; use `l10n.T`/`l10n.F` for human output.
- Update `go/internal/cli/testdata/root-help.golden` and `go/internal/cli/testdata/root-help-short.golden`, add `go/internal/cli/testdata/help/history*.txt` and `go/internal/cli/testdata/help-short/history*.txt` goldens, and run `go -C go/scripts/l10ncheck run . -update ../..` + fill translations (`fr`, `es`, `pt-BR`) so `cli/golden_test.go`, `cli/help_language_test.go`, and `l10ncheck` pass cleanly.

Result and proof: `go/scripts/go-dev test ./internal/server ./internal/client ./internal/cli` and `go -C go/scripts/l10ncheck run . ../..` pass with zero golden or translation diffs.

### Milestone 5: `mj usage` project/top-N rollup and explicit valuation assumptions (`core`, `store`, `server`, `client`, `daemon`, `cli`, `l10n`)

Goal: Add project, workspace, date-range, and top-N-expensive-sessions rollups to `mj usage`, unify provider-cost-preferred-then-estimate valuation, and explicitly surface valuation assumptions separately from missing-data coverage gaps.

First, in `go/internal/core/usage_pricing.go` and `go/internal/core/storage.go`:
- Promote the rate date comment at `usage_pricing.go:3` into an exported constant `PricingRatesAsOf = "2026-10-14"` and `PricingBasisAPIList = "api_list_rates"`.
- Extend `ModelCatalogs.PricedModel` (`go/internal/core/usage_model_catalog.go:12-24`) with a boolean return `aliasRepriced bool` (or helper `PricedModelDetailed(profile, model) (priced string, aliasRepriced bool)`) so callers can count alias-repriced turns instead of doing so silently.
- Define additive `ValuationMetadata` (omitted when empty for wire compat) containing:
  - `PricingAsOf string` (`"2026-10-14"`)
  - `PricingBasis string` (`"api_list_rates"`)
  - `Exclusions []string` (`["tools", "speed_or_region_premiums", "extended_context_premiums"]`)
  - `CostSources UsageCostSources` (`provider_usd_ticks`, `estimated_usd_ticks`, `provider_turns`, `estimated_turns`, `missing_cost_turns`)
  - `Assumptions UsageValuationAssumptions` (`subscription_api_equivalent_turns`, `subscription_profiles []string`, `catalog_alias_repriced_turns`, `requested_model_fallback_turns`)
- Attach optional `Valuation *ValuationMetadata` (`json:"valuation,omitempty"`) to `core.UsageSummary` (automatically surfacing in `UsagePage` and `UsageTree`) and to the new `core.UsageRollupReport` struct (`since_ms *int64`, `until_ms *int64`, `project *string`, `workspace *string`, `total_sessions int`, `included_destroyed_roots int`, `summary UsageSummary`, `top_sessions []UsageRollupSession`, `unknown_cost_sessions int`, `by_model []UsageRollupModel`).

Second, in `go/internal/store/database_usage.go` (and a new sibling `go/internal/store/database_usage_rollup.go`):
- Extract the single per-turn valuation decision helper `valueTurn(turn, selection, catalogs, subscriptionProfiles)` shared by `sessionSummary` and `LoadUsageRollup`: prefer non-partial `ProviderDetails.Cost` (`provider_usd_ticks` + `provider_turns`), else attributed `core.Estimate` (`estimated_usd_ticks` + `estimated_turns`, tracking `catalog_alias_repriced_turns`, `requested_model_fallback_turns`, and `subscription_api_equivalent_turns` whenever the turn's profile is a subscription profile), else increment `missing_cost_turns`.
- Implement `LoadUsageRollup(query core.UsageRollupQuery, catalogs *core.ModelCatalogs, profileProviders map[string]string, subscriptionProfiles map[string]bool, wikiMetaLookup func(sessionID string) (title, project string, ok bool)) (*core.UsageRollupReport, error)`:
  - Anchor root sessions on `session_contexts` NOT IN `subagent_accounting.child_session_id` (so destroyed-but-retained roots remain visible, matching `LoadUsageTree`, with `operational_session_present` noting whether `sessions` still exists).
  - Resolve each root's project via `sessions.project_directory` / `project_session_aliases` / `session_contexts.bundle_id` and fall back to `wikiMetaLookup` for destroyed roots; resolve workspace via `session_contexts.workspace_id` joined to `workspaces.name`.
  - Filter turns by optional `since_ms` / `until_ms` (`completed_at_ms` index at `baseline.sql:796-798`, matching `LoadHourlyRoleDemandBuckets` at `database_usage.go:1256-1269`), optional `provider`, optional `profile`, optional `project` (same normalized + bundle-dir + basename matching as Milestone 3), optional `workspace`, and `include_suspended` (default `true` for CLI rollups, optional `--active-only`).
  - Roll descendants into their root via `subagent_accounting`, sort sessions by `DescendingCost` (`usage_report.go:312-328`), count `unknown_cost_sessions` explicitly, and return top `N` (default 5, or all when `--details` or `--top 0` is given) plus overall `summary` and `by_model`.

Third, wire `GET /api/v1/usage/rollup` in `go/internal/server/server_api_routes.go`, `server_api_turns.go`, and `go/internal/daemon/server_runtime_api.go` (where daemon config provides `profileProviders`, `subscriptionProfiles` from profile billing/quota class, `AdvertisedModels()`, and SessionWiki fallback metadata for destroyed roots).

Fourth, extend `mj usage` in `go/internal/cli/api_commands.go:627-810`:
- Relax `session` / `parent` from mutually required to optional: when neither is given, call `api.usageRollup(...)` with `--project`, `--workspace`, `--provider`, `--profile`, `--since` (RFC3339, `YYYY-MM-DD`, or relative shorthand like `24h`, `7d`, `30d`), `--until`, `--top` (default 5), `--active-only`, `--details`, `--json`.
- Render a compact human overview (total API-equivalent/provider spend, formatting small nonzero amounts like `<$0.01` / `$0.0042` instead of `$0.00`; explicit coverage line separating valued vs missing-usage turns; explicit valuation-assumptions line calling out e.g. *"includes N turns on subscription profile(s) claude-max priced at API list rates as of 2026-10-14; not subscription spend"* when `subscription_api_equivalent_turns > 0`; top-N most expensive sessions table with session ID, title, spend, and coverage badge; count of unpriced/unknown sessions; and `--details` for full session + model breakdown).
- Also enrich existing `mj usage --session` and `mj usage --parent` text and JSON with `ValuationMetadata` (noting API-equivalent basis and any subscription/alias assumptions).
- Update `cli/testdata/help/usage.txt` + `help-short`, `cli/api_commands_test.go`, and `l10n` catalogs.

Result and proof: `go/scripts/go-dev test ./internal/core ./internal/store ./internal/server ./internal/client ./internal/daemon ./internal/cli` passes unit tests proving provider-then-estimate consistency, subscription-vs-API assumption counting without poisoning coverage, catalog-alias counting, destroyed-root inclusion, project/workspace/date filtering, and top-N ordering.

### Milestone 6: Isolated-daemon end-to-end validation and documentation (`docs/`)

Goal: Prove the entire feature set works end-to-end against real binaries and real SQLite stores without touching the host's live daemon or `~/.local/share/sessionwiki/index.db`, confirm standalone `sessionwiki 0.34.30` index compatibility, and document the new CLI, API, and `mj-memory` surfaces.

First, build fresh binaries with `go/scripts/build.sh` and run an isolated smoke scenario using a temporary directory for `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `SESSIONWIKI_DATA` and `--instance history-actions-smoke`:
1. Start a session, run at least one successful shell command, one failing shell command (non-zero exit code), and one large >8 KiB tool output so turn-end `.mjtd` spill runs; also spawn a child or simulate a retained child.
2. Verify `mj history actions --session <id> --json` returns structured `exit_code`, `duration_ms`, and bounded `preview` (never full output), and `mj history action <action_id> --output --output-limit 512` returns the exact byte-bounded redacted output from `.mjtd`.
3. Verify `mj history read <id> --begin -1`, `mj history read <id> --begin -5 --role dialogue`, `mj history summary <id>`, `mj history search --project <dir>`, and `mj usage --project <dir> --top 5` all succeed with expected outputs.
4. Suspend the session and confirm `.hel.zip` `canonical/session.json` remains compact while retaining `exit_code`/`duration_ms`/`command_preview`.
5. Destroy the session (`mj destroy`), wait for SessionWiki sync to archive it, and verify: `mj history actions --project <dir> --failed` still finds the failing tool call with its `exit_code` and `duration_ms`; `mj history action <action_id> --output` returns structured metadata plus `detail_unavailable_reason` instead of crashing; `mj usage --project <dir>` still includes the destroyed session's spend; and opening the isolated `index.db` checks `PRAGMA user_version = 10` and `meta.durable_version = 3` and passes a cache-rebuild test preserving `tool_actions`.
6. Stop the isolated test daemon cleanly and remove its temp directory.

Second, update user-facing docs in `docs/src/content/docs/cli-reference.md`, `docs/src/content/docs/api-reference.md`, `docs/src/content/docs/profiles.md`, and `docs/src/content/docs/sessions.md` to describe `mj history`, the updated `mj-memory` tools (`search_history`, Python-sliced `read_session`, `query_actions`), and `mj usage` rollups + valuation assumptions.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/5216bc8ff9596be2ba1de36e98f51367` or any active checkout). Package paths passed to `go/scripts/go-dev` are relative to `go/`.

Milestone 1 validation:

    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store

Milestone 2 validation:

    go/scripts/go-dev test ./internal/core ./internal/worker ./internal/workermcp ./internal/workerstaging

Milestone 3 validation:

    go/scripts/go-dev test ./internal/sessionwiki ./internal/sessionruntime ./internal/daemon ./internal/logfmt

Milestone 4 validation (including golden & l10n checks):

    go -C go/scripts/l10ncheck run . -update ../..
    go/scripts/go-dev test ./internal/server ./internal/client ./internal/cli
    go -C go/scripts/l10ncheck run . ../..

Milestone 5 validation:

    go/scripts/go-dev test ./internal/core ./internal/store ./internal/server ./internal/client ./internal/daemon ./internal/cli

Milestone 6 build, full targeted checks, and isolated smoke test:

    go/scripts/build.sh
    go/scripts/go-dev vet ./...
    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store ./internal/worker ./internal/workermcp ./internal/workerstaging ./internal/sessionruntime ./internal/server ./internal/client ./internal/daemon ./internal/cli ./internal/logfmt

Isolated smoke harness (run with fresh temp dirs; never point at host default `~/.local/share/sessionwiki/index.db`):

    TMP=$(mktemp -d)
    export MJ_DATA_DIR="$TMP/data"
    export MJ_CONFIG_DIR="$TMP/config"
    export SESSIONWIKI_DATA="$TMP/wiki"
    go/bin/mj --instance history-smoke daemon start
    # exercise mj history search/read/summary/actions/action and mj usage --project --top 5
    sqlite3 "$SESSIONWIKI_DATA/index.db" "PRAGMA user_version; SELECT value FROM meta WHERE key='durable_version'; SELECT count(*) FROM tool_actions;"
    go/bin/mj --instance history-smoke daemon stop
    rm -rf "$TMP"

Expected SQLite output on the isolated index after syncing at least one session with tool calls:

    10
    3
    <positive integer>

## Validation and Acceptance

Acceptance is defined by observable behavior, not compilation alone:

1. **Forever metadata without bloat:** A test settling a 100 KiB shell tool output with exit code `2` and 1,500 ms duration proves `CompactToolCallForRetentionAt` shrinks `body_json` below 1 KiB while preserving `exit_code == 2`, `duration_ms == 1500`, `output_is_error == true`, and a sanitized ≤256-rune `command_preview`, and proves a subsequent terminal upsert does not mutate the frozen `duration_ms`.
2. **Standalone SessionWiki 0.34.30 compatibility:** A regression test opens an `index.db` migrated to `durable_version = 3` (with populated `tool_actions`), verifies `PRAGMA user_version == 10`, verifies `archive.transcript` rows remain 2- or 3-element JSON arrays, simulates a cache drop/rebuild + `rehydrateArchive`, and confirms all `tool_actions` rows for archived sessions survive intact.
3. **Python-sliced `read_session` & `aggregate`:** Tests prove `(-1, null)` returns the final message; `(-1, null, role="dialogue")` returns the final user/assistant message even when followed by 20 tool calls; an oversized tail slice packs from the right without dropping the newest message and emits an `earlier` cursor; `(null, null, aggregate=true)` returns per-tool counts/errors/durations, capped ≤5 observation refs with valid `i` drill-down indices, and `session_usage` with `scope: "session_total"`, while a partial slice omits `session_usage` or marks slice scope `"partial"`; and legacy `start`/`tail`/`before`/`limit` calls from protocol-94 workers continue succeeding unchanged.
4. **Filtered/listing `search_history`:** Tests prove empty-query `search_history(project=..., since=..., until=...)` lists matching sessions newest-first without FTS, normalizes project paths via `ProjectKey` (including Windows casing and bundle host/container aliases), respects inclusive RFC3339 and `YYYY-MM-DD` bounds across mixed timezone offsets, and rejects cursor reuse when `project`, `since`, or `until` changes.
5. **Progressive-disclosure `query_actions` & `mj history` CLI:** Tests prove list mode never returns full tool inputs or outputs; `--failed`, `--exit-code`, `--tool`, `--min-duration-ms`, `--command`, and `--search` filter accurately across live and archived sessions; `--parent` / `include_subagents` includes live/retained children from `mj.sqlite3` and lists purged children in `omitted_purged_children`; and `action <id> --output --output-limit N` returns redacted UTF-8-safe truncated output from `.mjtd` while live/suspended and returns `detail_unavailable_reason` alongside intact metadata once archived/destroyed.
6. **`mj usage` rollup & valuation transparency:** Tests prove `mj usage --project <dir> --top 5` ranks sessions by `DescendingCost` (with provider turn cost preferred over estimate, matching `mj usage --session`), includes destroyed-but-retained roots, keeps small nonzero spend visible (`<$0.01` / `$0.0042`), and reports `valuation.pricing_as_of == "2026-10-14"` plus `subscription_api_equivalent_turns`, `catalog_alias_repriced_turns`, and `requested_model_fallback_turns` separately from `coverage` missing-usage counts.
7. **Protocol, boundary, and localization gates:** `go/internal/core/relay_protocol_test.go`, `go/internal/worker/worker_runtime_history_test.go`, `go/internal/workermcp/memory_mcp_test.go`, `go/internal/logfmt/import_boundaries_test.go`, `go/internal/cli/golden_test.go`, `go/internal/cli/help_language_test.go`, and `go -C go/scripts/l10ncheck run . ../..` all pass.

## Idempotence and Recovery

All schema and data additions are strictly additive and safe to repeat. Adding optional `omitempty` fields to `core.ToolCallPresentation` requires no `mj.sqlite3` schema migration and does not break existing `.hel.zip` archives or older readers. SessionWiki durable migration v3 runs inside one `BEGIN IMMEDIATE` transaction after `prepareIndex` automatically writes `VACUUM INTO index.db.bak-v2`, uses `CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS`, and keeps `PRAGMA user_version = 10`; if interrupted before commit, reopening retries cleanly, and reverting simply stops writing `tool_actions` while leaving `index.db` readable by both Mjolnir and standalone `sessionwiki 0.34.30`. All history and usage endpoints are read-only, run under bounded read transactions and SQLite progress-handler deadlines, and never modify session records, checkpoints, or `.mjtd` files.

## Artifacts and Notes

Expected compact shape of `mj history summary <session_id> --json` (and `read_session(session_id, null, null, aggregate=true)`):

    {
      "session_id": "5216bc8f...",
      "title": "Fix Windows worker staging",
      "tool": "mjolnir",
      "project": "/home/jonathan/Projects/mjolnir",
      "started": "2026-12-14T10:00:00Z",
      "ended": "2026-12-14T10:42:15Z",
      "total_messages": 184,
      "slice_scope": "full",
      "slice": {"begin": 0, "end": 184},
      "message_counts": {"user": 6, "assistant": 28, "tool": 150, "total": 184},
      "actions": {
        "total": 150,
        "errors": 9,
        "with_exit_code": 64,
        "non_zero_exit": 7,
        "total_duration_ms": 214380,
        "unknown_duration": 0,
        "by_tool": [
          {"tool": "bash", "calls": 64, "errors": 7, "total_duration_ms": 198420, "max_duration_ms": 48100}
        ]
      },
      "observations": [
        {
          "kind": "tool_errors",
          "count": 9,
          "samples": [
            {"i": 41, "action_id": "5216bc8f...:tool:call_19", "tool": "bash", "exit_code": 1, "duration_ms": 4210, "preview": "go/scripts/go-dev test ./internal/worker", "error_snippet": "FAIL ..."}
          ]
        }
      ],
      "session_usage": {
        "scope": "session_total",
        "subagent_count": 3,
        "turn_cost_usd_ticks": 4125000000,
        "valuation": {
          "pricing_as_of": "2026-10-14",
          "pricing_basis": "api_list_rates",
          "assumptions": {"subscription_api_equivalent_turns": 12, "subscription_profiles": ["claude-max"]}
        }
      }
    }

Expected compact text shape of `mj usage --project /home/jonathan/Projects/mjolnir --since 7d --top 5`:

    mjolnir — 14 sessions (2 archived/destroyed)
    Estimated spend (API list rates as of 2026-10-14): $18.42 USD ($0.31 provider, $18.11 estimated)
    Coverage: 196/204 turns priced (4 missing usage, 4 unpriced model)
    Assumptions: 142 turns on subscription profile(s) claude-max, codex-pro priced at API list rates (not subscription spend); 6 turns priced via catalog alias.

    Most expensive sessions
      ESTIMATE  SESSION   COVERAGE  TITLE
        $6.14   a1b2c3d4  full      Port sessionwiki index tests
        $4.02   e5f6a7b8  partial   Fix Windows worker staging
        ...

## Interfaces and Dependencies

In `go/internal/core/transcript.go`, extend `ToolCallPresentation`:

    type ToolCallPresentation struct {
        // ... existing fields unchanged ...
        ExitCode       *int64  `json:"exit_code,omitempty"`
        Signal         *string `json:"signal,omitempty"`
        DurationMs     *int64  `json:"duration_ms,omitempty"`
        CommandPreview *string `json:"command_preview,omitempty"`
    }

In `go/internal/core/relay.go`, advance protocol version:

    const RelayHistoryV3Protocol uint32 = 120
    const RelayProtocolVersion uint32 = RelayHistoryV3Protocol

In `go/internal/core/history.go`, extend existing structs and add `HistoryQueryQueryActions`:

    type HistoryQuerySearchHistory struct {
        Query           string    `json:"query" serde:"default"`
        SessionIDs      *[]string `json:"session_ids" serde:"default"`
        SessionID       *string   `json:"session_id" serde:"default"`
        Project         *string   `json:"project,omitempty" serde:"default"`
        Since           *string   `json:"since,omitempty" serde:"default"`
        Until           *string   `json:"until,omitempty" serde:"default"`
        Role            *string   `json:"role" serde:"default"`
        Order           *string   `json:"order" serde:"default"`
        Limit           uint64    `json:"limit" serde:"default"`
        ContextMessages uint64    `json:"context_messages" serde:"default"`
        MaxChars        uint64    `json:"max_chars" serde:"default"`
        Cursor          *string   `json:"cursor" serde:"default"`
    }

    type HistoryQueryReadSession struct {
        SessionID       string  `json:"session_id"`
        Start           uint64  `json:"start" serde:"default"`
        Offset          uint64  `json:"offset" serde:"default"`
        Role            *string `json:"role"`
        Limit           uint64  `json:"limit" serde:"default"`
        MaxChars        uint64  `json:"max_chars" serde:"default"`
        Tail            bool    `json:"tail,omitempty" serde:"default"`
        Before          *uint64 `json:"before,omitempty" serde:"default"`
        MaxMessageChars *uint64 `json:"max_message_chars,omitempty" serde:"default"`
        SliceBegin      *int64  `json:"slice_begin,omitempty" serde:"default"`
        SliceEnd        *int64  `json:"slice_end,omitempty" serde:"default"`
        Aggregate       bool    `json:"aggregate,omitempty" serde:"default"`
    }

    type HistoryQueryQueryActions struct {
        ActionID         *string   `json:"action_id,omitempty" serde:"default"`
        SessionID        *string   `json:"session_id,omitempty" serde:"default"`
        SessionIDs       *[]string `json:"session_ids,omitempty" serde:"default"`
        IncludeSubagents bool      `json:"include_subagents,omitempty" serde:"default"`
        Project          *string   `json:"project,omitempty" serde:"default"`
        Tool             *string   `json:"tool,omitempty" serde:"default"`
        Command          *string   `json:"command,omitempty" serde:"default"`
        Search           *string   `json:"search,omitempty" serde:"default"`
        FailedOnly       bool      `json:"failed_only,omitempty" serde:"default"`
        ExitCode         *int64    `json:"exit_code,omitempty" serde:"default"`
        MinDurationMs    *int64    `json:"min_duration_ms,omitempty" serde:"default"`
        Since            *string   `json:"since,omitempty" serde:"default"`
        Until            *string   `json:"until,omitempty" serde:"default"`
        SummaryOnly      bool      `json:"summary_only,omitempty" serde:"default"`
        IncludeInput     bool      `json:"include_input,omitempty" serde:"default"`
        IncludeOutput    bool      `json:"include_output,omitempty" serde:"default"`
        OutputLimit      *uint64   `json:"output_limit,omitempty" serde:"default"`
        Limit            uint64    `json:"limit" serde:"default"`
        Cursor           *string   `json:"cursor,omitempty" serde:"default"`
    }

In `go/internal/sessionwiki/sessionwiki_history.go`, define daemon-injected dependencies (keeping `sessionruntime` free of any `sessionwiki` import):

    type HistoryDeps struct {
        ToolDetailLoader       func(ctx context.Context, sessionID, stableID string) (*core.ToolCallDetailResult, error)
        NativeToolDetailLoader func(ctx context.Context, ownerSessionID, childID, stableID string) (*core.ToolCallDetailResult, error)
        ProjectBundleDirs      func(projectQuery string) []string
        SubscriptionProfiles   func() map[string]bool
        ModelCatalogs          func() *core.ModelCatalogs
    }

    func NewHistoryExecutor(deps HistoryDeps) func(ctx context.Context, request core.HistoryRequest, callerSessionID *string) core.HistoryResult

In `go/internal/core/usage_pricing.go` and `go/internal/store/database_usage_rollup.go`, define valuation metadata and rollup query interfaces:

    const PricingRatesAsOf = "2026-10-14"
    const PricingBasisAPIList = "api_list_rates"

    type UsageCostSources struct {
        ProviderUsdTicks  uint64 `json:"provider_usd_ticks"`
        EstimatedUsdTicks uint64 `json:"estimated_usd_ticks"`
        ProviderTurns     uint64 `json:"provider_turns"`
        EstimatedTurns    uint64 `json:"estimated_turns"`
        MissingCostTurns  uint64 `json:"missing_cost_turns"`
    }

    type UsageValuationAssumptions struct {
        SubscriptionAPIEquivalentTurns uint64   `json:"subscription_api_equivalent_turns,omitempty"`
        SubscriptionProfiles           []string `json:"subscription_profiles,omitempty"`
        CatalogAliasRepricedTurns      uint64   `json:"catalog_alias_repriced_turns,omitempty"`
        RequestedModelFallbackTurns    uint64   `json:"requested_model_fallback_turns,omitempty"`
    }

    type ValuationMetadata struct {
        PricingAsOf  string                    `json:"pricing_as_of"`
        PricingBasis string                    `json:"pricing_basis"`
        Exclusions   []string                  `json:"exclusions"`
        CostSources  UsageCostSources          `json:"cost_sources"`
        Assumptions  UsageValuationAssumptions `json:"assumptions"`
    }

    func LoadUsageRollup(
        query core.UsageRollupQuery,
        catalogs *core.ModelCatalogs,
        profileProviders map[string]string,
        subscriptionProfiles map[string]bool,
        bundleDirs func(projectQuery string) []string,
        wikiMeta func(sessionID string) (title, project string, ok bool),
    ) (*core.UsageRollupReport, error)

Daemon HTTP endpoints under `/api/v1` (`requireAPIAuth` in `go/internal/server/server_api_routes.go`):

    POST /api/v1/history/search
    POST /api/v1/history/read
    POST /api/v1/history/actions
    GET  /api/v1/history/actions/{action_id}
    GET  /api/v1/usage/rollup

New CLI subcommands under `mj history` (`go/internal/cli/history_commands.go`) and extended `mj usage` (`go/internal/cli/api_commands.go`):

    mj history search [QUERY] [--project DIR] [--session ID...] [--role ROLE] [--since TS] [--until TS] [--order newest|oldest] [--limit N] [--context N] [--max-chars N] [--cursor C] [--json]
    mj history read <SESSION_ID> [--begin N] [--end N] [--role ROLE] [--offset N] [--max-chars N] [--max-message-chars N] [--aggregate] [--json]
    mj history summary <SESSION_ID> [--begin N] [--end N] [--role ROLE] [--json]
    mj history actions [--session ID] [--parent ID] [--project DIR] [--tool NAME] [--command CMD] [--search TEXT] [--failed] [--exit-code N] [--min-duration-ms N] [--since TS] [--until TS] [--summary] [--limit N] [--cursor C] [--json]
    mj history action <ACTION_ID> [--input] [--output] [--output-limit BYTES] [--json]
    mj usage [--session ID | --parent ID | --project DIR] [--workspace NAME] [--provider NAME] [--profile NAME] [--since TS] [--until TS] [--top N] [--active-only] [--details] [--after-seq N] [--limit N] [--json]
