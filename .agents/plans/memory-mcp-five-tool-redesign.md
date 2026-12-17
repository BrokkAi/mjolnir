# Redesign `mj-memory` MCP and `mj history` Around Five Single-Mode Tools

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` from the repository root.


## Purpose / Big Picture

Mjolnir recently unified retained session history and compact tool-call metadata directly into its primary SQLite database (`mj.sqlite3`, schema revision 211) so agents can explore past sessions and identify recurring workflows that should be encapsulated into new tools. However, the agent-facing Model Context Protocol (`mj-memory` MCP) surface was never rationalized after that refactor. New capabilities were bolted onto the older two-tool API (`search_history` and `read_session`) alongside a new 18-parameter tool (`query_actions`). The result is three polymorphic tools hiding six distinct operations behind mutually exclusive flags, two independent and schema-incompatible tool-statistics aggregators (`read_session(aggregate=true)` vs. `query_actions(summary_only=true)`), a coordinate mismatch bug in `read_session` when filtering by role, inconsistent scoping and self-exclusion rules across tools, missing cross-references between transcript messages and tool actions, and blind spots for pattern discovery (empty `command_preview` on Antigravity calls and grouping limited to raw harness-specific tool names).

After this redesign completes, both agents (via the `mj-memory` MCP server served by each session's worker) and human operators (via the `mj history` command-line interface and `/api/v1/history/*` daemon HTTP API) use five orthogonal, single-mode operations with zero overlapping responsibilities, one return shape per tool, uniform cross-cutting contracts, and bidirectional join keys (`session_id`, canonical snapshot message index `i`, and `action_id`):

1. `list_sessions` browses, filters, or inspects retained top-level sessions with structural activity counts (`message_counts`, `action_count`, `failed_actions`, `subagent_count`) and an optional compact usage summary (`include_usage: true`).
2. `search_history` performs full-text SQLite FTS5 search across all sessions or scoped `session_ids` with a required `query`, returning excerpts carrying `i`, honest `role` (`user`, `assistant`, `tool`, or `event`), and (for tool calls) `action_id`.
3. `read_session` reads a slice or page of one session's transcript in canonical unfiltered `i` coordinates, returning a compact redacted session header, messages with structured tool metadata and `action_id`, and clean message-boundary continuations (with no `aggregate` mode).
4. `list_actions` filters, sorts (`newest`, `oldest`, `slowest`), and optionally hydrates redacted tool inputs and outputs (via orthogonal `action_ids`, `include_input`, `include_output`, `offset`, and a page `max_chars` budget) across one or many sessions, always returning `{ actions: [...] }` with canonical snapshot `i`.
5. `summarize_actions` aggregates tool calls across one or many sessions grouped by `tool`, `command`, `session`, or `error`, with optional exemplar `samples` carrying `(action_id, session_id, i)` so an agent can spot recurring shell or tool patterns in a single call, inspect representative inputs/outputs with `list_actions`, and jump straight into surrounding conversation with `read_session`.

You can observe the result end-to-end against an isolated daemon (`env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID ... go/bin/mj --instance memory-v4-smoke` with private `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, `HOME`, `XDG_DATA_HOME`, and `SESSIONWIKI_DATA`): exercise a real managed session containing a failing ordinary shell command and a retained `spawn_worker` call alongside a polled Antigravity fixture, talk directly to `mj-worker worker memory-mcp --history-socket <path>` to verify `tools/list` advertises exactly the five tools and all five execute cleanly, verify CLI commands (`mj history sessions`, `mj history search`, `mj history read`, `mj history actions`, `mj history summary`) and live-to-archived transitions, and verify rolling wire compatibility between protocol-124 workers and the protocol-126 daemon.


## Progress

- [x] (2026-12-16 15:44Z) Audited `mj-memory` MCP definitions, `go/internal/core/history.go`, `go/internal/history/`, `go/internal/store/`, `go/internal/transcript/`, `go/internal/cli/`, `go/internal/server/`, `go/internal/worker/`, `go/internal/sessionruntime/`, relay protocol constants, golden files, and 4-locale docs; exercised live `mj-memory` tools against indexed sessions.
- [x] (2026-12-16 15:57Z) Agreed with the user on the five-tool MCP surface (`list_sessions`, `search_history`, `read_session`, `list_actions`, `summarize_actions`), folding action I/O drilldown into `list_actions` via orthogonal `action_ids` + budgeted `include_input`/`include_output` while keeping `list_actions` cross-session and `summarize_actions` separate.
- [x] (2026-12-16 16:05Z) Authored initial ExecPlan in `.agents/plans/memory-mcp-five-tool-redesign.md`.
- [x] (2026-12-16 16:28Z) Audited ExecPlan with Oracle (`gpt-6.3-astra`), verified all 10 findings directly against repository source, and incorporated every architectural, protocol-versioning, privacy, pagination, performance, CLI/HTTP, and validation revision into this ExecPlan.
- [x] Milestone 1: Narrow history `command_preview` extraction with the real Antigravity fixture.
- [x] Executable-only command grouping in a separate change after publishing the five public tools.
- [x] Milestone 2: Core `HistoryQuery` v4 wire types, `RelayHistoryV4Protocol`, negotiated peer-protocol dispatch (`sessionruntime` -> `daemon` -> `history`), unified `go/internal/history/` engine, faithful v3 compatibility paths, and scaled query/EXPLAIN benchmark.
- [x] Milestone 3: `mj-memory` MCP 5-tool surface, `mjolnir_mcp.go` allowlist/privacy, `HistoryGuidance` and 9 golden files, HTTP `/api/v1/history/*` routes with `core.Refusal` 400 errors, `cli/api_client.go` + `client/http_sessions.go`, and `mj history` CLI + l10n catalog updates.
- [x] Milestone 4: Isolated-daemon + `mj-worker worker memory-mcp` end-to-end verification, rolling v3/v4 protocol tests, cross-OS vet/lint/sumcheck/race gates, and user docs updates (`sessions.md`, `profiles.md`, `security.md`, `troubleshooting.md`, `workspaces-bundles.md`, and `configuration.md`).


## Surprises & Discoveries

- Upstream reserved protocol 125 for idle Move while this was in progress. Protocols 124 and 125 both use v3 history. Reserve 126 for the engine, then advertise it when the new public tools ship.
- The isolated lab starts the daemon on demand. Use `mj-worker worker memory-mcp` for stdio. Wait for archive indexing after the asynchronous destroy request.

- Observation: `read_session` currently mixes two incompatible coordinate systems when `role` is specified. In `go/internal/history/query.go:529-592`, `n`, `slice_begin`, `slice_end`, `total_messages`, and continuation objects index the role-filtered message list, while every returned message's `i` (and `search_history`'s hit `i`) is the unfiltered transcript index computed by `originalIndex`. Calling `read_session(session_id, role="dialogue", slice_begin=i, slice_end=i+1)` using a hit `i` returned by `search_history(role="dialogue")` reads the wrong message or an empty slice.
  Evidence: Direct read of `go/internal/history/query.go:529-592` (`f.role(q.Role)` applied before `SELECT count(*)` and `sliceIndex`, followed by `citation = *original`).

- Observation: Protocol 124 workers explicitly expect role-filtered slicing, `following`, and legacy `role="tool"` semantics on `read_session` and `search_history` (`go/internal/workermcp/memory_mcp_history.go:319`), and `HistoryQueryReadSession` has no wire discriminator between v3 and v4 (`modernRead` only checks omission of v2 `start`/`before`/`limit`). Silently changing `read_session` or `role="tool"` behavior without versioning by negotiated peer protocol would break live protocol-124 workers and in-flight continuations crossing daemon handoff. Fortunately, `StandaloneSession.ProtocolVersion()` (`go/internal/sessionruntime/session_manager_standalone.go:659-661`) already carries the negotiated peer protocol right where `applyHistory` spawns history jobs (`:1194-1208`).
  Evidence: Oracle audit finding #1 verified against `session_manager_standalone.go:60-63,659-661,1194-1208` and `daemon/daemon_process_run.go:598-609`.

- Observation: `command_preview` is empty on Antigravity `run_command` and `read_file` tool calls because `boundedCommandPreview` (`go/internal/transcript/transcript.go:741-788`) relies on `commandSource` (`:684-733`, which only checks `command` and `cmd` and is also shared with live non-history UI summaries) and a lowercase target-key list (`path`, `file_path`, `filePath`, `filepath`, `pattern`), missing Antigravity's `CommandLine`, `Path`, and `TargetFile` as well as Claude's `notebook_path` and Muse's `target_path`/`targetPath`/`filename`. Extending only the history preview path avoids unintended changes to live UI summaries and `ToolSummaryVersion` caches.
  Evidence: Live `query_actions` on session `90ef3c47b56d1cb00ab4c77628750f2a`, `go/internal/mjimport/nativeparser/testdata/antigravity/agy-1.5.7-linux.jsonl:2,5`, `adapters_antigravity.go:1005-1016`, `adapters_claude_code.go:306-327`, `adapters_muse.go:827-857`, and Oracle finding #9.

- Observation: `go/internal/transcript/transcript_bash.go` and `go/internal/transcript/transcript.go:797-915` already parse bash with `mvdan.cc/sh/v3/syntax`, unwrap `/bin/bash -lc ...` via `wrappedShellScript`, normalize command names via `normalizeCommandName`, and handle path basenames via `executableBasename`. Reusing these helpers for `CommandPatternKey` avoids a duplicate handwritten shell tokenizer.
  Evidence: Direct read of `go/internal/transcript/transcript_bash.go:1-58` and `go/internal/transcript/transcript.go:868-915` (Oracle finding #9).

- Observation: A bare tool-name heuristic (`core.IsLegacyPrivateTool`) cannot truthfully compute `detail_available` or replace decoded-call protection. `transcript.HistoryToolName` strips MCP server prefixes, can return `("unknown", true)` for unknown tools of protected servers or `("web_fetch", false)` for an ordinary homonym, and warm sessions can still lack local detail (`store.LoadToolCallDetail` in `go/internal/store/database_materialized.go:1816-1864` returns `nil`, `ToolCallDetailResultUnavailable`, or `ToolCallDetailResultFull`, as proven by `go/internal/history/query_test.go:54-105`). Warm availability is only authoritative after probing via `LoadToolCallDetail` plus `transcript.HistoryToolName`.
  Evidence: Oracle finding #4 verified against `database_materialized.go:1816-1864` and `transcript.go:2466-2491`.

- Observation: `role="tool"` in `history_messages` conflates actual tool calls with mailbox deliveries (`TranscriptBodyMessage`) and system notices (`TranscriptBodySystem`). On session `90ef3c47b56d1cb00ab4c77628750f2a`, `history_actions` reported 28 tool calls while `message_counts.tool` reported 32 messages. Because `history_actions.message_id` is a `UNIQUE NOT NULL` FK to `history_messages(id)`, checking `a.message_id IS NOT NULL` distinguishes indexed tool actions (`tool`) from non-action `role='tool'` rows (`event`) at query time with zero migration. Note that legacy SessionWiki archive imports (`database_history_import.go:258-288`) do not populate `history_actions`, so their old tool summaries appear as `event`, and `history/legacy.go:140-144` expects `filter.role` to operate on a subquery projecting only `role` (not `m.id`).
  Evidence: `go/internal/store/database_history.go:127-135,188,234-240`, `go/internal/history/legacy.go:140-144`, and Oracle finding #3.

- Observation: `cli/history_commands.go:179-199` calls `cli/api_client.go:1461-1490` (`*apiClient`), NOT `client.HttpDaemonClient` (`go/internal/client/http_sessions.go`), and `clapstyle.go:541,564-566` converts option underscores to hyphens (`--group-by`, `--max-chars`). Additionally, `server/server_api_failure.go:188-204` maps `core.Refusal` to HTTP 400 while plain `errors.New(...)` from `history/` becomes HTTP 500, and `go/scripts/go-dev:34-41` defaults `CGO_ENABLED=0` so `-race` requires `CGO_ENABLED=1`.
  Evidence: Direct read of `cli/api_client.go:1461-1490`, `server/server_api_failure.go:169-209`, and `go/scripts/go-dev:34-42` (Oracle finding #10).

- Observation: `UsageSummary` returned by `store.UsageTreeIn` (`go/internal/core/storage.go:1160-1169`) stores `provider_usd_ticks` and `estimated_usd_ticks` under `Valuation.CostSources` (`:1036-1044`) rather than direct fields, can return `nil` when a session has no `session_contexts` row, sorts `tree.Sessions` by `session_id` (so the root must be located by ID, not index 0), and represents costs in `10^-10` USD ticks with explicit missing-cost coverage counts.
  Evidence: `go/internal/store/database_usage.go:803-869`, `go/internal/core/storage.go:1036-1044,1160-1169`, and Oracle finding #7.


## Decision Log

- The user chose to count a complete first command when the saved preview ends inside a trailing comment. Use Bash comment positions relative to the parsed statement. Quoted or embedded hash characters do not establish a boundary. An unfinished pipeline or here-document still counts under the tool.

- The user selected the shared Windows target rules for drive paths and network shares. Use `core.IsAbsoluteIncludingUNCForSSH` in the transcript path helper and `core.ProjectFileName` for Windows file names. Two leading slashes can identify a Windows share even on a Unix controller, so those paths get Windows case and launcher normalization. Single-slash Unix paths preserve their original spelling.

- The user chose one rule for fresh and previously masked command previews. A literal `[redacted:…]` marker also shortens the preview. Keep normal masking for file and search targets. Separate field selection from decoding so the GitHub scanner can use the title for null or non-command metadata, while an explicit malformed argument array still suppresses title inference.

- The user chose to separate command decoding from retention. Decode the complete invocation for GitHub tracking and credential detection. Only then select a shell script or omit separate DSH arguments for display. File and search targets keep ordinary redaction so the surrounding text survives. No additional arguments are stored.

- The user selected minimal previews on a credential match. Check the original joined argv before quoting or changing any entry so the existing redactor can see a header and value together. Drop every argument on a match and keep only a safe executable basename with a single marker. If the name cannot be established safely, keep the marker alone. The same preview builder serves live and compacted history. Test split authorization headers, sensitive executable names, long inputs and ordinary quoted argv through both paths.

- The user selected complete first statements after the fifth executable review. Parse the saved preview once. If its first statement is incomplete, ambiguous or a definition, count the tool instead. A later clipped statement does not obscure an earlier complete call. Quote each argv entry at capture after redaction. Check shell patterns across the entire command word and never remove literal quotes from an already decoded executable.

- The user chose shared shell and executable path rules after the third executable-grouping review. `shellExecutable` checks expansions with the pinned shell library before unescaping a literal name. `executableBasename` uses POSIX slash rules except for Windows drive and network paths. Live summaries, history grouping, shell wrapper recognition and GitHub command scanning use the same helpers. This changes live summary rules and advances ToolSummaryVersion to 16. The normal cache reader recomputes stale summaries when source data is retained. Compacted rows keep their saved summary.

- Public review confirmed that upgraded workers may receive an old read with an explicit `aggregate` boolean. Accept it through worker compatibility dispatch with the same value validation as other resumed calls. Keep HTTP strict and omit it from the advertised schema. Freeze unqualified archive memory names at the set the legacy writer could produce.

- The user chose to retain the shared catalog rule for host paths. A path on multiple hosts remains ambiguous even alongside explicit IDs. Use the project ID or omit the path for exact calls (issue #2171). Keep the HTTP endpoint on its existing protocol until HTTP and MCP activate together.

- The user selected one value validator for direct engine, HTTP and MCP requests. `core.ValidateHistoryRequest` checks values for the negotiated protocol before opening a read transaction. `core.DecodePublicHistoryQuery` checks field names and delegates to that validator. Protocols 124 and 125 keep their historical behavior for empty search scopes, empty queries and legacy paging.

- The user chose to reject mixed paging at new workers. Reject slice bounds combined with `start`, `before` or `limit` even at default values. Keep accepting older workers’ transmitted defaults under protocols 124 and 125. Legacy paging on its own remains available for resumed sessions.

- The user split executable grouping into a separate review after the preview capture and five tools ship. The first version of the summary groups by tool, session or error. Command grouping below describes the follow-up on this branch.

- 2026-12-16. The user selected grouping by the first literal command name visible in the preview. Keep arguments as text, including options and subcommands. Shell assignments before a command are separate syntax. Report wrappers such as env and sudo as written. If a command name is dynamic or unavailable, use the tool name. This supersedes the earlier plan to infer subcommands.

- 2026-12-16. The user removed tool categorization. Report, filter and group by the recorded tool name. Preserve the existing history projection and its privacy rules. Command grouping remains opt-in and only parses known command tools.

- Decision: Redesign `mj-memory` MCP into five single-mode tools (`list_sessions`, `search_history`, `read_session`, `list_actions`, `summarize_actions`) rather than keeping three overloaded tools or splitting out a sixth `read_action` tool.
  Rationale: Each tool has one job, one return shape, and zero mutually exclusive mode flags. Folding action I/O hydration (`action_ids`, `include_input`, `include_output`, `max_chars`, `offset`) into `list_actions` eliminates N+1 round trips for inspecting multiple failures or `spawn_*` briefs while preserving a single `{ actions: [...] }` return schema. Keeping `summarize_actions` distinct from `list_actions` prevents recreating a ~19-parameter bimodal tool with conflicting sort domains and cursor exclusions, and makes cross-session pattern discovery directly discoverable.
  Date/Author: 2026-12-16 / User + Primary.

- Decision: Keep `list_actions` cross-session (`session_ids` optional) rather than requiring a single `session_id`.
  Rationale: `history_actions` is a globally indexed event log. Cross-session listing is necessary to sample concrete command variants across sessions when designing new tools, triage failures or slow calls across a project in one call, and search retained `spawn_*` briefs stored solely in `history_actions.params_json` (which are intentionally stripped from `history_messages` FTS5).
  Date/Author: 2026-12-16 / User + Primary.

- Decision: Require zero SQLite schema migrations (use the upstream revision unchanged) absent benchmark evidence showing an index is strictly required.
  Rationale: All required columns and primary/order/tool/time/message indexes already exist in revision 211 (`idx_history_sessions_sort`, `idx_history_messages_order`, `idx_history_actions_session`, `idx_history_actions_message`, `idx_history_actions_started`, `idx_history_actions_tool`). Avoiding a schema migration eliminates upgrade risk and multi-GB backfill cost; Milestone 2 includes a scaled benchmark to verify real latency before considering any index addition.
  Date/Author: 2026-12-16 / Primary (confirmed by Oracle finding #8).

- Decision: Version query semantics explicitly by negotiated peer relay protocol (`peerProtocol uint32`), passing `s.ProtocolVersion()` from `StandaloneSession.applyHistory` through `HistoryExecutor` into `history.ExecuteWithPricing` (with HTTP passing current `core.RelayProtocolVersion`). Gate all v4-changed semantics on `RelayHistoryV4Protocol` (next free constant, currently 126).
  Rationale: Prevents silently breaking protocol-124 workers' role-filtered `read_session` slices, in-flight continuations across daemon handoff, `following`, v3 cursors, and legacy `role="tool"` behavior, while also ensuring a protocol-126 worker attached to a protocol-124 controller never receives silently shifted role slices. Unfiltered plain `read_session` and non-tool/non-event `search_history` without `include_self` may still forward to a 124 controller under the explicitly degraded old result contract (missing `session` header, `action_id`, and `event` distinction), while any role-filtered modern `read_session`, `tool`/`event`/`include_self` `search_history`, and all three new tools require protocol 126.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #1).

- Decision: Enforce v4 public validation at one shared boundary (`core.ValidatePublicHistoryQuery` / `core.DecodePublicHistoryQuery`) used by both `workermcp` (for the 5 advertised tools) and HTTP `/api/v1/history/*`, while keeping hidden compatibility dispatch in `workermcp` for retired tool names (`get_session_brief`, `search_sessions`, `search_session`, `query_actions`) used by resumed transcripts and preserving v3 wire decoding in the daemon for older workers.
  Rationale: Eliminates split validation rules between MCP and HTTP, rejects blank `search_history` queries, explicit empty `session_ids: []` / `action_ids: []`, null array elements, and retired `aggregate` / legacy paging fields cleanly at the v4 public boundary (checking raw JSON presence so even `aggregate: false` or `start: 0` is rejected on HTTP/v4), while never breaking resumed conversations or connected protocol-124 workers.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #2).

- Decision: Fix `read_session` (for `peerProtocol >= RelayHistoryV4Protocol`) to use canonical unfiltered transcript indices `0..total_messages` for `slice_begin`, `slice_end`, `total_messages`, and continuations, using a single ordered-window scan over `[lo, hi)` with late body lookup when `role` is set, emitting one honest `role` vocabulary (`user`, `assistant`, `tool`, `event`) instead of duplicating `role` + `kind`, and dropping `following`.
  Rationale: Guarantees `i` from `search_history`, `list_actions`, `summarize_actions`, and `read_session` are always in the same coordinate system (within a snapshot), avoids a wide `ROW_NUMBER()` over full message texts, isolates `history/legacy.go:140-144` from v4 role semantics, and simplifies continuations to message-boundary `next`/`earlier` plus single-message `next_offset` expansion.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #3).

- Decision: Never guess `detail_available` on unprobed rows with a bare-name heuristic; keep `has_retained_params` (from `params_json IS NOT NULL`), use tri-state `detail_available: true | false | null` on unprobed rows (`true` = confirmed retained params, `false` = archived or non-Mjolnir with no retained params, `null` = warm/unprobed), and resolve warm detail + protection solely through the real decoded-call check (`store.LoadToolCallDetailIn` + `transcript.HistoryToolName`) when `include_input` or `include_output` is requested.
  Rationale: Bare tool-name heuristics misclassify homonyms and ignore unavailable `.mjtd` frames or missing terminal rows. Probing through one snapshot-reusing loader (`LoadToolCallDetailIn`) keeps batch hydration fast, preserves strict protection of all Mjolnir MCP servers, and never reports a false `true`.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #4).

- Decision: Make `input` non-polymorphic in v4 `list_actions`, enforce strict rune budgets plus dynamic serialized 1 MiB response budgeting, and require explicit single-field `offset` paging.
  Rationale: Emitting complete redacted JSON under `input` only when it fits at `offset == 0` and emitting rune-sliced text under `input_excerpt` (with `input_chars`, `input_offset`, `input_truncated`, `input_next_offset`) when truncated or paged avoids type-morphing JSON fields. Handling 1-rune budgets via `output_deferred: true` prevents zero-progress continuations or silently dropped output.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #5).

- Decision: Align HTTP `/api/v1/history/*`, `client.HttpDaemonClient`, `cli/api_client.go`, and `mj history` 1-to-1 with the five tools without redundant aliases, using `core.Refusal` (invalid request) for engine-level bad inputs so HTTP answers 400 rather than 500.
  Rationale: Follows `AGENTS.md` ("Prefer one mechanism per job and one owner per fact. When renaming CLI or API names, avoid aliases while keeping stored schema names"). Although `ef7b33f3aa` just shipped in `v3.9.1` (`0423d7ffce`), client and daemon upgrade together on startup, so retiring the redundant `read --aggregate` / `summary SESSION` / `action ACTION` CLI and HTTP forms avoids permanent duplicate operator vocabulary while negotiated relay-protocol handling preserves full compatibility for live `v3.9.1` (protocol 124) workers. Note that the old single-slice `read_session(aggregate=true)` per-slice summary is replaced by `list_sessions(session_ids=[id], include_usage=true)` + `summarize_actions(session_ids=[id], group_by="tool", samples=5)` (whole-session) or `list_actions` for fine-grained ranges.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #10, verified against tag `v3.9.1`).

- Decision: Reuse `go/internal/transcript/transcript_bash.go` (`mvdan.cc/sh/v3/syntax`) and `executableBasename` for `CommandPatternKey`, and scope the Antigravity/multi-harness `command_preview` extension strictly to `boundedCommandPreview` with fixture-verified keys only (`CommandLine`, `Path`, `TargetFile`, `notebook_path`, `target_path`, `targetPath`, `filename`).
  Rationale: Avoids duplicating bash parsing, avoids altering live non-history UI summaries or `ToolSummaryVersion` caches, avoids widening permanent retention with unproven generic keys (`script`, `query`, `url`), and explicitly bounds improvement to newly projected/refreshed rows without expensive retrospective rewrites.
  Date/Author: 2026-12-16 / Primary (from Oracle finding #9).


## Outcomes & Retrospective

The command writer quotes bare argument-array executables when Bash would parse them as declarations or arithmetic clauses. Tests distinguish these from shell statements. A drive path and both network spellings of GIT.EXE now produce the same masked preview, `git [redacted:credential]`. The server and share never appear in these previews.

An OpenCode SQLite fixture reproduced the extra arguments retained after import. The same call now yields `curl [redacted:credential]` whether it reaches the writer as a raw command or with an existing marker. Title fallback tests now detect the same GitHub review for absent, null, numeric and boolean metadata.

Milestone 1 uses only the adapter keys listed below. The Antigravity capture now yields both cargo commands and the source path. Existing compacted or unchanged cached rows are not rewritten.

Milestone 2. On 1,000 sessions and 50,000 actions, BenchmarkHistoryV4Queries measured 6.18 ms for sessions, 109 ms for a sparse tool name, 259 ms for tool samples, 196 ms for high-cardinality errors and 69.2 ms for a long filtered read on Linux amd64. After restoring timestamp index ordering, EXPLAIN showed idx_history_sessions_sort for sessions and idx_history_actions_started for both initial and continuation newest action pages with no temporary sort. The latest run measured 6.58 ms for sessions, 205 ms for the sparse tool, 281 ms for tool samples, 191 ms for errors and 79 ms for the filtered read. Sparse case-insensitive tool searches can scan much of the time index. Upstream now uses schema revision 213. The history changes introduce no migrations. The cross-protocol fixture reads the same assistant slice at index 3 on protocols 124 and 125 and at index 1 on protocol 126.

Milestones 3 and 4. The engine landed in 1ea746c1fd. Protocol 126 activates the five public tools together. The isolated daemon run verified CLI and stdio calls for all five, strict HTTP refusals, mixed paging rejection, a live child, the explicitly requested native scan, and reading retained data after archival. The three grouping dimensions each passed all three sort orders. The public tools landed in d5edcdda7e after confirming the worker rejects mixed paging even with zero, null and default legacy fields.

The separate executable grouping change uses only saved previews and leaves old rows untouched. Callers can inspect command_preview or request retained inputs for argument details. Older flattened argv paths with spaces and lost shell line breaks can be ambiguous (#2172). The shared command reader recognizes DSH executable input once for full and partial presentations, previews and GitHub command scanning. The shared shell word reader preserves Windows separators while decoding quoted components. The summary reuses one shell parser per query and retains no preview cache. On 50,000 distinct previews a command summary with limit 1 and no samples measured 271 ms. With samples the repeated preview case measured 355 ms for command and 253 ms for tool. The isolated smoke run verified all four grouping choices under all three sort orders. Review added the ACP title Run command, the separate DSH argument array and leading redirects to the regression fixtures. The shell parser selects the first command from a statement and ignores its argument values. DSH previews still omit the separate array, preserving the previous retention scope. The isolated daemon returned the expected shell and DSH markers and masked only the matching text within file and search targets before and after archival. The shared reader decodes literal ANSI-C quotes emitted by the preview writer for nonprinting characters in argv paths. Tests cover a tab and a newline in a parent directory. A synthetic GitHub comment was missed with separate arguments before the fix. The regression tests now detect that comment and verify masking of shell positional arguments and separate DSH arguments through live capture and compaction.

The package suites passed except for the existing quota recovery notice expectation (#2167), also reproduced on the unchanged base. Race tests passed including the complete session-runtime shard after retrying a live-sync timeout. Linux, Windows and Darwin vet, sumcheck, lint, catalog checks, and the localized docs build with link checks passed on the prepared changes. The timestamp index needs no migration.

## Context and Orientation

Mjolnir is a pure-Go (`CGO_ENABLED=0`) program under `go/` with two main binaries: `go/cmd/mj` (CLI, TUI dashboard, and the persistent control-plane daemon `mj daemon-run`) and `go/cmd/mj-worker` (data-plane worker running one per active session). Build runnable binaries with `go/scripts/build.sh` (stamps `mj-worker` and writes `go/bin/mj` and `go/bin/mj-worker`). Run fast package tests and vet checks with `go/scripts/go-dev test <pkg>` and `go/scripts/go-dev vet ./...` (package paths relative to `go/`; `go test` must run outside the restricted sandbox because tests bind loopback TCP and Unix sockets). Because `go/scripts/go-dev` defaults `CGO_ENABLED=0`, race tests must explicitly pass `CGO_ENABLED=1 go/scripts/go-dev test -race ...`. Also check `go/scripts/sumcheck`, `gofmt -l`, `golangci-lint run ./...` (from `go/`), cross-OS vet (`GOOS=darwin go vet ./...` and `GOOS=windows go vet ./...` from `go/`), and `go -C go/scripts/l10ncheck run . ../..`. Never test against the host's default Mjolnir instance; isolate manual smoke tests with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID`, private `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, `HOME`, `XDG_DATA_HOME`, `SESSIONWIKI_DATA`, and `--instance <name>`.

Key terms used throughout this plan:

- **Daemon (control plane):** The `mj daemon-run` process owning `<data_dir>/mj.sqlite3`, HTTP API (`go/internal/server/`), session runtime manager (`go/internal/sessionruntime/`), and history query execution (`go/internal/daemon/daemon_process_run.go:594-610`).
- **Worker (data plane):** The per-session `mj-worker` process that runs the coding harness, serves `mj-memory` over MCP stdio (`mj-worker worker memory-mcp --history-socket <path>`, implemented in `go/internal/workermcp/memory_mcp.go` and `memory_mcp_history.go`), and queues transient history requests to the daemon (`go/internal/worker/worker_runtime_history.go` and `worker_runtime_unix.go:4929-4985`).
- **Relay protocol version:** A monotonically increasing integer (`core.RelayProtocolVersion` in `go/internal/core/relay.go:370-371`, currently `RelayHistoryV3Protocol = 124`). Older workers stay connected to newer daemons; `StandaloneSession.ProtocolVersion()` (`go/internal/sessionruntime/session_manager_standalone.go:659-661`) records the peer's negotiated protocol. Newer workers attached to older daemons drop unsupported pending history queries locally in `historyEndpoint.RequestsForProtocol` (`go/internal/worker/worker_runtime_history.go:84-120`) using `core.HistoryQueryProtocolRequirement` (`go/internal/core/history.go:575-599`).
- **Wire envelope:** Worker MCP relay replies wrap the query object in `{"data": ..., "index_state": "ready" | "backfilling"}` (`go/internal/history/query.go:80-87`), whereas daemon HTTP responses return the flat query object with `"index_state"` alongside its top-level fields.
- **Unified history tables (`mj.sqlite3`, schema revision 211, `go/internal/store/database_schema.go:7339-7445`):**
  - `history_sessions`: top-level sessions (`source` in `mjolnir`, `native`, `legacy_wiki`). Indexes: `idx_history_sessions_sort` on `(sort_at_ms DESC, session_id DESC)`, `idx_history_sessions_project` on `(project, started_at_ms DESC, session_id DESC)`, plus partial native and source indexes. Live metadata (`title`, `project`, `harness`, `profile`, `target`, `native_id`) is overlaid via `LEFT JOIN sessions` and `LEFT JOIN session_contexts` (see `sessions` SQL constant at `go/internal/history/query.go:303-308`).
  - `history_messages`: one row per visible message (`id` integer PK, `session_id`, `item_key`, `sort_pos`, `role` in `user`/`assistant`/`tool`, `created_at_ms`, `text`). Indexes: `idx_history_messages_order` on `(session_id, sort_pos, item_key)` and `idx_history_messages_role` on `(session_id, role, sort_pos, item_key)`, plus external-content FTS5 `history_messages_fts` (`porter unicode61`). Mailbox events (`TranscriptBodyMessage`) and system notices (`TranscriptBodySystem`) are stored with `role = 'tool'` and have no `history_actions` row.
  - `history_actions`: one row per indexed top-level tool call (`action_key` PK, `session_id`, `message_id` `UNIQUE NOT NULL` FK to `history_messages(id)`, `stable_id`, `tool_name`, `status`, `is_error`, `exit_code`, `signal`, `duration_ms`, `started_at_ms`, `command_preview`, `error_snippet`, `params_json`). Indexes: `idx_history_actions_session` on `(session_id, started_at_ms DESC, action_key DESC)`, `idx_history_actions_message` `UNIQUE(message_id)`, `idx_history_actions_started` on `(started_at_ms DESC, action_key DESC)`, and `idx_history_actions_tool` on `(tool_name, started_at_ms DESC, action_key DESC)`.
- **Warm `.mjtd` tool details:** Raw tool inputs and outputs for unarchived Mjolnir sessions are spilled to `<data_dir>/tool-details/<session_id>.mjtd` (or stay inline when small) and hydrated by `store.LoadToolCallDetail` (`go/internal/store/database_materialized.go:1818-1864`), which returns `nil`, `ToolCallDetailResultUnavailable`, or `ToolCallDetailResultFull`. Archiving/destroying deletes `.mjtd`, leaving compact `history_actions` metadata plus full redacted `params_json` for `spawn_*` calls (`spawn_worker`, `spawn_orchestrator`, `spawn_agent`).
- **Protected Mjolnir MCP server:** One of `mj-agents`, `mj-review`, `mj-memory`, or `mj-util` (`go/internal/core/history_mcp.go:14-23`). Their raw arguments and outputs are withheld from `command_preview`, `error_snippet`, and warm hydration except for retained redacted `spawn_*` input parameters.
- **Canonical snapshot index `i`:** The 0-based position of a message in a session's unfiltered `history_messages` sequence ordered by `(sort_pos, item_key)` within the query's read transaction. Because pending tools can settle earlier, `/clear` deletes prior rows, and native transcript refresh replaces rows and action IDs, `i` is canonical within a snapshot rather than permanent across mutations; delayed drilldowns should verify `action_id` and relist if expired.

Repository files touched across the four milestones:

- Preview extraction: `go/internal/transcript/transcript.go`, `go/internal/transcript/tool_action_metadata_test.go`, `go/internal/mjimport/nativeparser/tool_summary_mjolnir_test.go`.
- Store snapshot loader: `go/internal/store/database_materialized.go` (export `LoadToolCallDetailIn` accepting an existing `Queryer` + `dataDir` so batch hydration reuses the read transaction).
- Core wire types, validation, relay gating, MCP allowlist, and guidance: `go/internal/core/history.go`, `go/internal/core/history_test.go`, `go/internal/core/relay.go`, `go/internal/core/relay_protocol_test.go`, `go/internal/core/mjolnir_mcp.go`, `go/internal/core/session_instructions.go`.
- Negotiated peer protocol plumbing: `go/internal/sessionruntime/session_manager_standalone.go`, `go/internal/sessionruntime/session_manager_standalone_history_test.go`, `go/internal/daemon/daemon_process_run.go`, `go/internal/daemon/server_runtime_api.go`.
- History query engine: `go/internal/history/query.go`, `go/internal/history/actions.go`, `go/internal/history/legacy.go`, new files within `go/internal/history/` (`sessions.go`, `summarize.go`) if helpful (do NOT create a new Go package), `go/internal/history/query_test.go`, and a new scaled read benchmark test in `go/internal/history/`.
- Worker MCP & relay gate: `go/internal/workermcp/memory_mcp_history.go`, `go/internal/workermcp/memory_mcp_test.go`, `go/internal/workermcp/memory_mcp_history_transport_test.go`, `go/internal/worker/worker_runtime_history.go`, `go/internal/worker/worker_runtime_history_test.go`, `go/internal/worker/acp_muse_test.go`, `go/internal/worker/worker_runtime_unix_test.go`, `go/internal/worker/worker_runtime_daemon_presence_test.go`, `go/internal/worker/worker_runtime_gh_rules_test.go`, and the 9 session-instruction golden files under `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/`.
- HTTP, clients, CLI, and l10n: `go/internal/server/server_api_routes.go` (including comment block at lines 135-138), `go/internal/server/server_api_history.go`, `go/internal/client/http_sessions.go`, `go/internal/cli/api_client.go` (lines 1461-1490), `go/internal/cli/history_commands.go`, CLI help/history tests, and Go l10n catalogs updated via `l10ncheck -update`.
- Docs: `docs/src/content/docs/{,es/,fr/,pt-br/}{sessions,profiles,security,troubleshooting,workspaces-bundles}.md` and `go/internal/core/assets/skills/mj/references/configuration.md`.


## Plan of Work

The implementation proceeds in four incremental, independently verifiable milestones. No SQLite schema migration is performed.

### Milestone 1: Scoped History Preview Extraction

Goal: Capture `command_preview` for Antigravity and other fixture-verified harness keys without altering live non-history UI presentation caches.

Work:

1. In `go/internal/transcript/transcript.go`:
   Keep extra preview keys out of `commandSource` (it feeds non-history UI summaries and `ToolSummaryVersion` caches). Extend `boundedCommandPreview` (lines 741-788) narrowly for history previews:
   - Keep `HistoryToolName(call)` protected check first (line 746) so protected Mjolnir MCP calls always return `nil` preview.
   - After checking `commandSource(raw)` on `call.RawInput` and `call.RawOutput`, if `preview == ""` and `rawInput` is a JSON object, check `"CommandLine"` (Antigravity `run_command`, fixture-verified in `mjimport/nativeparser/testdata/antigravity/agy-1.5.7-linux.jsonl:2`) as a shell script string.
   - In the target-key fallback list (line 770), add only the fixture-verified path keys from the native adapters: `"Path"`, `"TargetFile"` (Antigravity `adapters_antigravity.go:1005-1016`), `"notebook_path"` (Claude `adapters_claude_code.go:306-327`), and `"target_path"`, `"targetPath"`, `"filename"` (Muse `adapters_muse.go:827-857`) alongside existing `"path"`, `"file_path"`, `"filePath"`, `"filepath"`, `"pattern"`. Do NOT add unproven generic keys (`script`, `query`, `url`) that could widen permanent searchable retention.
   - Note explicitly: this improves newly projected Mjolnir calls and newly polled/refreshed native calls; already-compacted or unchanged cached rows are not retroactively rewritten.

Result and proof: Run `go/scripts/go-dev test ./internal/transcript ./internal/core ./internal/mjimport/nativeparser -count=1`. Add real-fixture regressions (marking the Antigravity blank-preview defect with `// Hard-won: ef7b33f3aa: ...`) proving `testdata/antigravity/agy-1.5.7-linux.jsonl:2,5` produces non-empty redacted `command_preview`s and protected Mjolnir MCP calls stay `nil`.


### Milestone 2: Core v4 Wire Types, Negotiated Protocol Dispatch, Unified Engine, and Scaled Benchmark

Goal: Add `RelayHistoryV4Protocol`, thread the negotiated peer protocol into history execution so protocol-124 workers keep exact v3 semantics while protocol-126 workers and HTTP get v4 semantics, implement all five tools in `go/internal/history/` with strict shared contracts and snapshot-reusing detail hydration, and verify query plans and latency on a scaled isolated store.

Work:

1. Relay protocol & negotiated version plumbing:
   - In `go/internal/core/relay.go:370-371`, check the current highest protocol version (124 on `6b67bcb646`; take `current + 1` if `origin/master` advanced). Define `RelayHistoryV4Protocol uint32 = 126` and set `RelayProtocolVersion = RelayHistoryV4Protocol`.
   - In `go/internal/sessionruntime/session_manager_standalone.go`:
     Update `HistoryExecutor` (line 63) to `type HistoryExecutor func(ctx context.Context, request core.HistoryRequest, callerSessionID *string, peerProtocol uint32) core.HistoryResult`. In `StandaloneSession.applyHistory` (lines 1194-1208), capture `peerProtocol := s.ProtocolVersion()` before spawning the goroutine and pass it into `execute(ctx, request, &sessionID, peerProtocol)`.
   - In `go/internal/daemon/daemon_process_run.go:598-609`, forward `peerProtocol` into `history.ExecuteWithPricing(ctx, request, caller, pricing, peerProtocol)` (keep `history.Execute` helper defaulting to `core.RelayProtocolVersion` or explicit version for tests). In `go/internal/daemon/server_runtime_api.go:6657` (`history.Query`), execute with `core.RelayProtocolVersion`.
   - In `go/internal/core/history.go:575-599` (`HistoryQueryProtocolRequirement`):
     - `HistoryQueryListSessions`, `HistoryQueryListActions`, `HistoryQuerySummarizeActions` require `RelayHistoryV4Protocol`.
     - `HistoryQueryReadSession`: any modern read (`!q.legacyReadArguments()` and `!q.Aggregate`) with `q.Role != nil` requires `RelayHistoryV4Protocol` (because canonical slicing, totals, continuations, and `tool`/`event` membership all change); keep legacy `start`/`before`/`limit` reads on their existing 94/16 gates, `Aggregate` on 124, and unfiltered modern reads (`q.Role == nil`) on 124 (or 94/16 when no slice bounds) as an explicitly degraded compatibility path when talking to a 124 daemon.
     - `HistoryQuerySearchHistory`: `q.IncludeSelf` or `q.Role` in `{"tool", "event"}` requires `RelayHistoryV4Protocol`; preserve existing 124/94/92 gates for other searches.
     - `HistoryQueryQueryActions` remains `RelayHistoryV3Protocol`.
   - Update `go/internal/worker/worker_runtime_history.go:95-102` with a clear `RelayHistoryV4Protocol` upgrade message naming `list_sessions`, `list_actions`, `summarize_actions`, role-filtered `read_session`, and v4 `search_history` options.

2. Core query types, strict decoding, and ONE shared public v4 validator (`go/internal/core/history.go`):
   - Add `HistoryQueryListSessions`, `HistoryQueryListActions`, and `HistoryQuerySummarizeActions` (see `Interfaces and Dependencies` for exact fields), implementing `isHistoryQuery()`, `MarshalJSON()`, `MarshalArgumentsJSON()` (writing bare argument JSON with proper defaults for HTTP/CLI callers!), `Validate()`, `DecodeHistoryQuery`, and `HistoryQueryToolName`.
   - Extend `HistoryQuerySearchHistory` with `IncludeSelf bool` (`json:"include_self,omitempty" serde:"default"`). Keep `SessionIDs`'s existing JSON tag untouched so v3 `boundCursor` hashes never drift!
   - Extend `historyRejectNullIDs` to reject `null` elements in BOTH `session_ids` and `action_ids` arrays.
   - Add ONE shared public boundary helper `DecodePublicHistoryQuery(tool string, rawArgs json.RawMessage) (HistoryQuery, error)` used identically by `workermcp/memory_mcp_history.go` (for the 5 advertised tools) and `server/server_api_history.go` (for HTTP):
     - Enforces the 5 public tools (`list_sessions`, `search_history`, `read_session`, `list_actions`, `summarize_actions`).
     - Inspects raw JSON keys BEFORE decoding to reject removed/v3-only fields even when passed as zero/false: rejects `aggregate`, `start`, `before`, and `limit` on `read_session`, and rejects the unadvertised singular `session_id` alias on `search_history` at the strict public boundary (while `workermcp/memory_mcp_history.go` retains explicit resumed-transcript compatibility only for the legacy calls protected by `memory_mcp_test.go:246-330`, as detailed in Milestone 3).
     - Enforces non-whitespace `query` (1-4096 bytes) on `search_history`, rejects explicit `session_ids: []` and `action_ids: []` everywhere (treating absent or `null` `session_ids` on `search_history` as omitted), validates `role` in `{"user", "assistant", "tool", "event", "dialogue"}`, validates `sort` in `{"newest", "oldest", "slowest"}`, validates `group_by` in `{"tool", "session", "error"}`, validates `sort_by` in `{"count", "failed", "duration"}`, validates `since`/`until`, `min_duration_ms >= 0`, limits, and requires `offset > 0` on `list_actions` ONLY when `len(action_ids) == 1` and `include_input != include_output` (exactly one true).
     - Wraps all public/engine client input errors (invalid arguments, bad cursor, out-of-range offset, malformed FTS query, `"self"` without a caller on HTTP, ambiguous/invalid project) in `core.Refusal` (invalid request) so `server_api_failure.go:188-204` returns HTTP 400 instead of 500 while relay MCP returns the same clear error string.

3. Snapshot-reusing detail loader (`go/internal/store/database_materialized.go`):
   - Factor `LoadToolCallDetailFrom` (lines 1822-1864) so its body delegates to a new exported `LoadToolCallDetailIn(q Queryer, dataDir, sessionID, stableID string) (core.ToolCallDetailResult, error)`. This lets `list_actions` batch hydration reuse the open read snapshot `r.db` and `store.DataDir()` instead of opening a fresh SQLite reader per action.

4. Unified `go/internal/history/` engine (branched cleanly by `r.v4()` where `r.peerProtocol >= core.RelayHistoryV4Protocol`):
   - **Shared foundation (`query.go`):**
     - Add a PK fast path in `r.resolve(input)` (`SELECT session_id FROM history_sessions WHERE session_id = ?1`) before falling back to prefix/native-ID scan, and redact `title` via `core.RedactHistorySecrets` on `unresolvedSession.Candidates` (emitting `started_at_ms` and `ended_at_ms` in v4; keeping `started`/`ended` on v3).
     - Reuse `reader.scope` as the single scope owner for `list_sessions`, `search_history`, `list_actions`, and `summarize_actions` (always aliasing the session source as `s` so `reader.scope`'s `s.session_id` clauses compose cleanly). When `action_ids` and `project` are combined on `list_actions`, narrow `s.session_id` to the actions' sessions before `ProjectAmbiguity` runs. Handle all-unresolved `session_ids` uniformly on all four multi-session tools: return empty results + `unresolved_sessions` (never broadening to all sessions), omitting `unresolved_sessions` on v4 when empty. On HTTP (`r.caller == nil`), reject `"self"` with an invalid-request `core.Refusal`.
     - Redact live session `title` and `project` via `core.RedactHistorySecrets` in all v4 outputs (`list_sessions`, `search_history`, `read_session` header, `summarize_actions(group_by="session")`).
     - Keep `filter.role` untouched for `legacyWindow` (`history/legacy.go:140-144`) and `peerProtocol < 126`; add v4 role matching where `"tool"` requires `EXISTS(SELECT 1 FROM history_actions ha WHERE ha.message_id = m.id)` and `"event"` requires `m.role = 'tool' AND NOT EXISTS(...)`.
     - Add `compactUsage(ctx, db, sessionID, pricing)` calling `store.UsageTreeIn`: handle `tree == nil` (no context), locate root member by `member.SessionID == sessionID` (not index 0), project `root_tokens` and `tree_tokens` directly from `Summary.Totals` (`input`, `cached_read`, `cached_write`, `output`, `thought`, `total` — never double-counting cached tokens), read `provider_usd_ticks` and `estimated_usd_ticks` from `tree.Summary.Valuation.CostSources` when non-nil alongside `root_cost_usd_ticks` / `tree_cost_usd_ticks` (`TurnCostUsdTicks`, in `10^-10` USD) and `missing_cost_turns` (`Coverage.MissingCostTurns`) so `$0` is distinguishable from unpriced turns, and project `models` to `[{ model, effort, total_tokens }]`.
   - **`listSessions(q core.HistoryQueryListSessions)`:**
     - Drive directly from `history_sessions s LEFT JOIN sessions l USING(session_id) LEFT JOIN session_contexts c USING(session_id)` (no wrapping `SELECT * FROM (...)` subquery or constant dummy sort columns!), applying `reader.scope`, `since`/`until`, `harness` (`COLLATE NOCASE` against `coalesce(l.harness_kind, s.harness)`), `archived` (`s.archived_at_ms IS NOT NULL` vs. `IS NULL` — where `false` means unarchived, including live, suspended, and present native sessions), default self-exclusion (`s.session_id <> caller` when `session_ids` omitted and `!q.IncludeSelf`), `EXISTS(SELECT 1 FROM history_messages m WHERE m.session_id = s.session_id)`, keyset cursor `(s.sort_at_ms, s.session_id)`, and `ORDER BY s.sort_at_ms DESC/ASC, s.session_id DESC/ASC LIMIT ?`.
     - For ONLY the `<= limit` returned rows on the page, run one grouped query (`SELECT m.role, a.message_id IS NOT NULL, count(*), coalesce(sum(a.is_error), 0) FROM history_messages m LEFT JOIN history_actions a ON a.message_id = m.id WHERE m.session_id = ? GROUP BY m.role, a.message_id IS NOT NULL`) to populate `message_counts: { user, assistant, tool, event, total }`, `action_count`, and `failed_actions`, plus `subagent_count` (from `len(tree.Sessions) - 1` when `q.IncludeUsage` loads the tree, or recursive CTE over `subagent_accounting` otherwise).
   - **`search(q core.HistoryQuerySearchHistory)`:**
     - For `peerProtocol < 126`: keep exact v3 code path (including empty-query listing, v3 cursor fingerprint, and legacy `role="tool"`).
     - For `peerProtocol >= 126`: respect `q.IncludeSelf`, apply v4 `tool`/`event` role filter, include redacted `harness`/`title`/`project` on session rows, left-join `history_actions` on hits and `r.context` to emit honest `role` (`user`/`assistant`/`tool`/`event`) and `action_id` (when tool), and omit empty `unresolved_sessions`.
   - **`read(q core.HistoryQueryReadSession)`:**
     - For `peerProtocol < 126` or legacy `start`/`before`/`limit`: keep exact v3/v2 behavior (including role-filtered slicing, `following`, and `aggregate=true` sharing low-level stats helpers).
     - For `peerProtocol >= 126` (v4 modern reads):
       - On unresolved `session_id`, return a structured invalid-request refusal/payload preserving `unresolved_session` details (`status`, `parent_session_id`, `report_dir`, `candidates`).
       - Fetch redacted session header (`session: { session_id, title, project, harness, profile?, started_at_ms, ended_at_ms, archived }`).
       - Compute unfiltered `total_messages`, clamp `lo`/`hi` in canonical unfiltered coordinates `0..total_messages`. Preserve `DefaultReadSlice()` 20-match page cap when both bounds are omitted versus full `[lo, hi)` when explicit bounds are given.
       - Single canonical traversal in both directions: when `q.Role == nil`, stream `[lo, hi)` directly via `idx_history_messages_order` (`skip = lo` forward or `total - hi` tail) with `LEFT JOIN history_actions`. When `q.Role != nil`, scan only the narrow `(m.id, m.role, a.message_id IS NOT NULL)` sequence over `[lo, hi)` in forward or reverse order, computing canonical `i = lo + scanned` (or `hi - scanned - 1` for tail) BEFORE skipping non-matching roles, stopping once the page is packed AND one more matching row is observed, then hydrating `m.text`, `m.created_at_ms`, and `history_actions` fields only for the winning message IDs.
       - Emit honest `role` (`user`/`assistant`/`tool`/`event`) on every message, plus `action_id` and `tool: { tool_name, status, is_error, exit_code, duration_ms, command_preview, error_snippet }` when `role == "tool"`.
       - Continuations: NEVER emit `following`. If `hi - lo == 1` and truncated, set `next: { slice_begin: lo, slice_end: hi, offset: end, tail: false }` (clearing `tail` so it works cleanly after a tail read). If `hi - lo > 1`, emit `next: { slice_begin: lastReturnedI + 1, slice_end: hi, tail: false }` (forward) or `earlier: { slice_begin: lo, slice_end: firstReturnedI, tail: true }` (tail) ONLY when another matching row actually exists in the remaining slice; truncated messages carry `next_offset` (including on `max_message_chars` skim). Dynamically budget serialized bytes against `core.MaxResponseBytes` (accounting for the actual serialized header and envelope, not a fixed 1024-byte constant).
   - **`listActions(q core.HistoryQueryListActions)`:**
     - Scope via `reader.scope` + optional `action_ids` intersection (tracking `unresolved_action_ids` for requested IDs not found in `history_actions` at all, omitted when empty). When neither `session_ids` nor `action_ids` is set and `!q.IncludeSelf && r.caller != nil`, exclude `a.session_id <> ?`.
     - Match tool names exactly, ignoring case, with SQL COLLATE NOCASE.
     - Unified `text` filter matches `instr(lower(a.tool_name || ' ' || a.command_preview || ' ' || a.error_snippet || ' ' || coalesce(a.params_json, '')), lower(?)) > 0`; do NOT select `params_json` unless `q.Text != nil` or `q.IncludeInput`.
     - Total-order keyset cursors bound via `boundCursor`: `newest` (`started_at_ms IS NULL ASC, started_at_ms DESC, action_key DESC`), `oldest` (`started_at_ms IS NULL ASC, started_at_ms ASC, action_key ASC`), `slowest` (`duration_ms IS NULL ASC, duration_ms DESC, started_at_ms IS NULL ASC, started_at_ms DESC, action_key DESC`). Encode nullable `{Duration, Started, Key}` so `0` is never confused with `NULL`. Track last emitted row separately from lookahead and emit `next_cursor` ONLY when another eligible row exists.
     - Compute canonical snapshot `i` ONLY for emitted rows via `originalIndex` on `(m.session_id, m.sort_pos, m.item_key)` (fetched via `a.message_id`).
     - Detail availability and hydration:
       - On unprobed rows (`!q.IncludeInput && !q.IncludeOutput`): set `has_retained_params: true` when `params_json IS NOT NULL`, and set tri-state `detail_available`: `true` if `params_json IS NOT NULL`, `false` if archived or `source != 'mjolnir'`, and `null` if warm/unprobed.
       - When `q.IncludeInput || q.IncludeOutput`: hydrate using `store.LoadToolCallDetailIn(r.db, store.DataDir(), sessionID, stableID)` and the authoritative `transcript.HistoryToolName(&call)` protection check (`actions.go:165-167`) for every raw field (retaining only redacted `params_json` for `spawn_*`). Enforce rune budget `q.MaxChars` (default 16,000, always emitting >=1 action per page and stopping with `next_cursor` once exhausted) AND serialized 1 MiB response budget. Redact completely first (`UseNumber` + `core.RedactHistoryJSONValue` / `core.RedactHistorySecrets`), then slice runes deterministically: emit `input` (any complete JSON value) only when `offset == 0` and it fits; otherwise emit `input_excerpt`, `input_chars`, `input_offset`, `input_truncated`, `input_next_offset` (strictly `> offset`). Emit symmetric `output` fields, explicit `input_unavailable`/`output_unavailable` reasons when archived/withheld/missing (without failing other batch rows), and `output_deferred: true` (with `output_chars`) if a 1-rune budget leaves 0 runes for `output` after `input`. Validate `offset <= totalRunes` before `int` conversion.
   - **`summarizeActions(q core.HistoryQuerySummarizeActions)`:**
     - Share the exact scope, self-exclusion, `unresolved_sessions`, tool filter, and filter predicates with `listActions` (with `group_by == "error"` implying `a.is_error = 1`).
     - Exact group identities:
       - `tool`: raw stored `tool_name` (exact binary grouping).
       - `session`: `session_id`; resolve redacted live `title`, `project`, `harness` ONLY for the `<= limit` winning sessions.
       - `error`: structured tuple `(tool_name, exit_code, signal, trim160(error_snippet))` with explicit `tool_name`, `exit_code`, `signal`, `error_snippet` fields on the group and deterministic display `key`.
     - Metrics: `total`, `failed`, `measured` (count of `duration_ms IS NOT NULL AND duration_ms >= 0`), `total_duration_ms` (`null` when `measured == 0`, `0` when all measured are `0`), `max_duration_ms` (`null` when `measured == 0`), `total_groups`.
     - Sort groups by `sort_by` (`count DESC`, `failed DESC`, `total_duration_ms DESC NULLS LAST`) with deterministic tie-breakers and slice top `q.Limit`.
     - Samples (`0..5` max per group): maintain compact top-K candidate keys during the aggregation pass (`failed` sorts `is_error DESC`, newest; `duration` sorts `duration_ms DESC NULLS LAST`, newest; `count` prefers distinct non-blank `command_preview` values newest-first, then fills remaining slots up to `samples` with newest remaining rows so repeated/blank calls still fill up to `samples`), then hydrate sample fields + canonical `i` ONLY for the `<= limit * samples` winners (omitting `error_snippet` from samples on `group_by="error"` to avoid duplicating 2KB snippets). Check total serialized size against `core.MaxResponseBytes` and return an invalid-request refusal to narrow `limit`/`samples` if exceeded (never emitting partial aggregate totals as complete).
   - **Faithful v3 compatibility:** Preserve v3 `query_actions`, v3 `read_session(aggregate=true)`, and v3 empty-query `search_history` exact contracts when `peerProtocol < 126` (sharing low-level helpers like `LoadToolCallDetailIn` and stats structs below the public handlers rather than forcing v3 through v4 public semantics).

Result and proof: Run `go/scripts/go-dev test ./internal/store ./internal/core ./internal/history ./internal/sessionruntime ./internal/worker -count=1`, plus a scaled isolated read benchmark in `go/internal/history/` (`BenchmarkHistoryV4Queries`) covering sparse tool names, frequent shell commands, high-cardinality errors, skewed long sessions, null timestamps, and `EXPLAIN QUERY PLAN` for unrestricted `list_sessions` (`USING INDEX idx_history_sessions_sort`, no temp B-tree sort). Record actual timings in `Outcomes & Retrospective`.


### Milestone 3: `mj-memory` MCP Surface, Allowlists, Guidance/Goldens, HTTP API, Clients, CLI, and L10n

Goal: Expose the five single-mode tools through `mj-memory` MCP, HTTP `/api/v1/history/*`, both daemon clients (`client.HttpDaemonClient` and `cli/api_client.go`), and `mj history`, update allowlists, guidance/goldens, and Go l10n catalogs, and remove redundant operator modes.

Work:

1. Worker MCP (`go/internal/workermcp/memory_mcp_history.go`):
   - Advertise ONLY the 5 tools in `historyToolDefinitions()`: `list_sessions`, `search_history` (`required: ["query"]`, `minLength: 1`, `session_ids` `minItems: 1`), `read_session` (`required: ["session_id"]`, no `aggregate` property), `list_actions`, and `summarize_actions`. Preserve `readOnlyHint: true`, `destructiveHint: false`, and empty `tools/list` when the history socket is nil.
   - Note snapshot semantics of `i` and native refresh expiry of `action_id` concisely in tool descriptions.
   - In `historyClient.call`: route the 5 advertised tools through `core.DecodePublicHistoryQuery` (except allow blind singular `session_id` / legacy `start`/`before`/`limit`/`aggregate` ONLY if explicitly keeping resumed-transcript compatibility — document and test the exact boundary!). Keep hidden compatibility dispatch for retired tool names (`get_session_brief`, `search_sessions`, `search_session`, `query_actions`) so resumed transcripts stay intact.
   - Update `go/internal/workermcp/memory_mcp_test.go` and `memory_mcp_history_transport_test.go`.

2. MCP allowlist, privacy, and agent guidance:
   - In `go/internal/core/mjolnir_mcp.go:148-172`, update `mjolnirMCPTools(MemoryMcpServer)` to `[]string{"list_sessions", "search_history", "read_session", "list_actions", "summarize_actions"}` and add `"query_actions"` to `IsLegacyPrivateTool`. Verify cross-cutting MCP registration in `go/internal/worker/acp_launch.go:641-652`, `acp_tests_requests_test.go:947-971`, and `worker_runtime_gh_rules_test.go:282`. Add privacy regressions for protected structured envelopes, DSH spaced titles (`mcp  mj-memory  query actions`), retained spawn before/after archive, and ordinary homonyms (`web_fetch` / `close` from a non-Mjolnir server).
   - Update `HistoryGuidance` in `go/internal/core/session_instructions.go:252` concisely for the 5 tools, update all 9 session-instruction golden files under `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/`, and update `acp_muse_test.go`, `worker_runtime_unix_test.go`, `worker_runtime_daemon_presence_test.go`, and `session_manager_standalone_history_test.go`.

3. HTTP API, both clients, CLI, and l10n catalogs:
   - In `go/internal/server/server_api_routes.go` (lines 135-138 comment and lines 280-283 routes) and `go/internal/server/server_api_history.go`, expose the 5 endpoints using `core.DecodePublicHistoryQuery`:
     - `POST /api/v1/history/sessions` -> `list_sessions`
     - `POST /api/v1/history/search` -> `search_history`
     - `POST /api/v1/history/read` -> `read_session`
     - `POST /api/v1/history/actions` -> `list_actions`
     - `POST /api/v1/history/actions/summary` -> `summarize_actions`
     Remove `GET /api/v1/history/actions/{action_id}` and `historyAction`.
   - Update BOTH `go/internal/client/http_sessions.go` (`*HttpDaemonClient`) AND `go/internal/cli/api_client.go:1461-1490` (`*apiClient`) to call the 5 endpoints using `MarshalArgumentsJSON()` (never sending envelope JSON or zero defaults).
   - Update `go/internal/cli/history_commands.go` to the 5 subcommands matching `clapstyle`'s hyphenated flag convention (`--group-by`, `--sort-by`, `--max-chars`, `--max-message-chars`, `--exit-code`, `--min-duration-ms`):
     - `mj history sessions` (`--session`, `--project`, `--since`, `--until`, `--harness`, `--archived` / `--unarchived`, `--usage`, `--order`, `--limit`, `--cursor`, `--json`)
     - `mj history search <query>` (required `query`, `--session`, `--project`, `--role`, `--since`, `--until`, `--order`, `--limit`, `--context`, `--max-chars`, `--cursor`, `--json`)
     - `mj history read <session_id>` (no `--aggregate`; `--begin`, `--end`, `--role`, `--offset`, `--max-chars`, `--max-message-chars`, `--tail`, `--json`)
     - `mj history actions` (`--action`, `--session`, `--project`, `--tool`, `--text`, `--failed`, `--exit-code`, `--min-duration-ms`, `--since`, `--until`, `--sort`, `--input`, `--output`, `--offset`, `--max-chars`, `--limit`, `--cursor`, `--json`)
     - `mj history summary` (`--session`, `--project`, `--tool`, `--text`, `--failed`, `--exit-code`, `--min-duration-ms`, `--since`, `--until`, `--group-by`, `--sort-by`, `--limit`, `--samples`, `--json`)
     Extend the human-readable terminal renderer (`cli/history_commands.go:206-285`) so it formats session counts/usage, message `action_id`s, action `i` + requested input/output + truncation/offsets, and grouped summary rows with samples (never silently dropping I/O or falling back to raw JSON unexpectedly).
   - Run `go -C go/scripts/l10ncheck run . -update ../..` and translate every new catalog entry per `.agents/docs/translation-glossary.md` so `go -C go/scripts/l10ncheck run . ../..` passes cleanly.

Result and proof: `go/scripts/go-dev test ./internal/workermcp ./internal/worker ./internal/workerstaging ./internal/server ./internal/client ./internal/cli ./internal/sessionruntime ./internal/daemon ./internal/mjimport/nativeparser -count=1` and `go -C go/scripts/l10ncheck run . ../..` pass.


### Milestone 4: Isolated End-to-End Verification, Full Gates, and Documentation Updates

Goal: Prove the built `mj` and `mj-worker` binaries work end-to-end in an isolated instance across managed warm/archived sessions, polled Antigravity native transcripts, and live `mj-worker worker memory-mcp` stdio calls; pass all required Go lint/vet/sumcheck/race checks; and update user docs.

Work:

1. Build runnable binaries with `go/scripts/build.sh`.
2. Run a reproducible isolated end-to-end check (see `Concrete Steps`) with inherited `MJ_CONFIG_DIR`, `MJ_DATA_DIR`, and `MJ_SESSION_ID` unset and `SESSIONWIKI_DATA` pinned inside `$TMP`:
   - Start isolated daemon (`--instance memory-v4-smoke`).
   - Seed both (a) a real managed session with a failing shell command, a retained `spawn_worker` call, and a child session ID, and (b) a polled Antigravity fixture (`agy-1.5.7-linux.jsonl` copied into the isolated `$HOME` Antigravity root). Request the native scan with `POST /api/v1/wiki/sync?native=true`. Wait until `mj history sessions --json` reports both sessions and `index_state == "ready"`.
   - Exercise all 5 CLI subcommands (`mj history sessions`, `search`, `read`, `actions`, `summary --group-by tool --samples 2`), verifying HTTP 400 on malformed cursor/offset/blank query.
   - Connect directly to `go/bin/mj-worker worker memory-mcp --history-socket <worker-socket>` over stdio JSON-RPC to observe live `tools/list` (exact 5 names) and live `tools/call` across all 5 tools.
   - Destroy/archive the managed session and confirm `mj history sessions`, `search`, `read`, `summary`, and `actions --tool spawn_worker --input` all still return complete data while non-spawn warm output reports unavailable cleanly.
   - Stop the isolated daemon (`env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID ... go/bin/mj --instance memory-v4-smoke daemon stop`), confirm PID exited, and remove `$TMP`.
3. Update user documentation:
   - Update English docs: `docs/src/content/docs/sessions.md` (lines 589-608: replace removed `summary SESSION` / `action ACTION` and wrong `--begin=-5 --role user` description with the 5 subcommands and hyphenated flags), `docs/src/content/docs/profiles.md` (lines 1283-1299: update `mj-memory` MCP tools, remove obsolete `before` and inaccurate child-self wording), `docs/src/content/docs/security.md`, `docs/src/content/docs/troubleshooting.md`, `docs/src/content/docs/workspaces-bundles.md`, and `go/internal/core/assets/skills/mj/references/configuration.md` (lines 488-522: replace obsolete SessionWiki sync guidance).
   - Update localized docs (`es/`, `fr/`, `pt-br/`) following `.agents/docs/docs-translation.md` (note per `AGENTS.md:569-571`, English docs updates are required and translations may be refreshed in the same pass or tracked cleanly).
4. Run final quality gates (outside sandbox for `go test`): `gofmt -l`, `go/scripts/sumcheck`, `golangci-lint run ./...` (from `go/`), `GOOS=darwin go vet ./...` and `GOOS=windows go vet ./...` (from `go/`), `CGO_ENABLED=1 go/scripts/go-dev test -race ./internal/core ./internal/history ./internal/workermcp ./internal/worker ./internal/sessionruntime`, and `go -C go/scripts/l10ncheck run . ../..`. Commit clean reviewable slices and run `request_review` before pushing to `origin/master`.


### Follow-up on this branch after publishing the five tools

Add `command` to the public decoder, MCP schema and CLI choices together. Implement `(*CommandParser).CommandPatternKey(commandPreview string) (string, bool)` in `go/internal/transcript/command_key.go` with the existing shell parser. For command tools, group by the literal executable basename that starts the first complete statement, after inline assignments. Fall back to the tool if the first statement is incomplete. Normalize launcher suffixes only when the preview shows a Windows drive or network path. Preserve bare names and POSIX filenames literally. Preserve wrappers, leave arguments uninterpreted and use the tool name for unknown names. Key groups by the pair `(kind, key)` and return both fields so a command and a tool with the same name stay separate.

Test assignments, wrappers, paths with spaces, Windows launchers, dynamic names and truncated previews. Benchmark command grouping and run `mj history summary --group-by command --samples 2` against the isolated fixture across harnesses. Verify the fourth grouping under each sort order and update localized examples.

## Concrete Steps

All commands run from the repository root unless noted. Run `go test` invocations outside the restricted sandbox per `AGENTS.md:643`.

Build runnable binaries (dev flags + worker stamp):

    go/scripts/build.sh

Milestone 1 & 2 targeted tests and scaled benchmark:

    go/scripts/go-dev test ./internal/transcript ./internal/core ./internal/store ./internal/history ./internal/sessionruntime ./internal/worker ./internal/mjimport/nativeparser -count=1
    go/scripts/go-dev test ./internal/history -run '^$' -bench BenchmarkHistoryV4Queries -benchmem

Milestone 3 tests and l10n catalog update/check:

    go -C go/scripts/l10ncheck run . -update ../..
    go -C go/scripts/l10ncheck run . ../..
    go/scripts/go-dev test ./internal/workermcp ./internal/worker ./internal/workerstaging ./internal/server ./internal/client ./internal/cli ./internal/daemon -count=1

Final quality gates (before `request_review`):

    gofmt -l go/internal/transcript go/internal/store go/internal/core go/internal/history go/internal/sessionruntime go/internal/daemon go/internal/workermcp go/internal/worker go/internal/server go/internal/client go/internal/cli
    go/scripts/sumcheck
    (cd go && golangci-lint run ./...)
    (cd go && GOOS=darwin go vet ./...)
    (cd go && GOOS=windows go vet ./...)
    CGO_ENABLED=1 go/scripts/go-dev test -race ./internal/core ./internal/history ./internal/workermcp ./internal/worker ./internal/sessionruntime -count=1

Reproducible isolated Milestone 4 smoke test skeleton:

    TMP=$(mktemp -d)
    mkdir -p "$TMP/data" "$TMP/config" "$TMP/home" "$TMP/xdg" "$TMP/sw"
    MJ="env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID MJ_DATA_DIR=$TMP/data MJ_CONFIG_DIR=$TMP/config HOME=$TMP/home XDG_DATA_HOME=$TMP/xdg SESSIONWIKI_DATA=$TMP/sw go/bin/mj --instance memory-v4-smoke"
    # 1. Start isolated daemon: $MJ daemon start
    # 2. Seed managed session (failing command + retained spawn_worker) & copy Antigravity fixture into isolated HOME; poll until indexed.
    # 3. Run:
    #      $MJ history sessions --json
    #      $MJ history search "migration" --json
    #      $MJ history read <session_id> --begin <i> --end <i+1> --role dialogue --json
    #      $MJ history summary --group-by tool --samples 2 --json
    #      $MJ history actions --failed --output --max-chars 8000 --json
    #      $MJ history actions --tool spawn_worker --input --json
    # 4. Probe worker MCP stdio directly:
    #      printf '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}\n{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}\n' | go/bin/mj-worker worker memory-mcp --history-socket <socket>
    # 5. Destroy/archive managed session, re-verify retained metadata + spawn_worker input + unavailable warm detail.
    # 6. Stop daemon and clean up: $MJ daemon stop && rm -rf "$TMP"


## Validation and Acceptance

Follow `AGENTS.md:645-688`: add integration, golden, tricky-condition, and real-fixture regression tests rather than trivial hand-built unit examples. Mark confirmed post-merge defect regressions (the `read_session` role-slice bug and Antigravity blank `command_preview`) with `// Hard-won: ef7b33f3aa: ...`.

1. **Five tools advertised, zero overlaps:** Live MCP `tools/list` on `mj-worker worker memory-mcp --history-socket <path>` returns exactly `["list_sessions", "search_history", "read_session", "list_actions", "summarize_actions"]` with `readOnlyHint: true`, and returns `[]` when no history socket is provided.
2. **Four-message mixed-protocol fixture (rolling upgrade falsification):** On `[user0, tool1, assistant2, user3]`, a protocol-124 request for `read_session(role="dialogue", slice_begin=1, slice_end=2)` returns `assistant2` (filtered slicing), whereas a protocol-126 request for `read_session(role="dialogue", slice_begin=2, slice_end=3)` returns `assistant2` (canonical slicing) and `slice_begin=1, slice_end=2` returns `[]`. A protocol-124 continuation crossing a daemon upgrade continues cleanly without repeating or skipping messages. A protocol-126 worker talking to a protocol-124 controller rejects `list_sessions`, `list_actions`, `summarize_actions`, role-filtered modern `read_session`, and `tool`/`event`/`include_self` `search_history` locally in `RequestsForProtocol` without poisoning mixed queues.
3. **Coordinate consistency & bidirectional join keys:** Searching with `role="dialogue"` yields canonical `i`, and `read_session(session_id, role="dialogue", slice_begin=i, slice_end=i+1)` returns that exact message. Every tool message in `read_session` and `search_history` carries `action_id`, and every action in `list_actions` and `summarize_actions(..., samples=N)` carries matching snapshot `i`.
4. **Honest `tool` vs. `event` counts:** On a fixture session with 28 indexed tool calls and 4 mailbox/system notices, `list_sessions` reports `message_counts.tool == 28`, `message_counts.event == 4`, `action_count == 28`. Reading with explicit `slice_begin=0, slice_end=32` (or paginating the 20-item default via `next`) returns all 28 messages for `role="tool"` and 4 messages for `role="event"`.
5. **Authoritative detail availability & privacy:** Using the existing broken warm-detail regression pattern (`go/internal/history/query_test.go:54-105`), unprobed list rows emit `detail_available: null` for warm sessions, `true` for retained `spawn_*`, and `false` for archived non-spawn rows. Probed batch hydration via `LoadToolCallDetailIn` withholds protected non-spawn MCP I/O, returns retained `spawn_*` input before and after archive, allows ordinary non-Mjolnir homonyms (`web_fetch`), reports unavailable `.mjtd` per-row without failing sibling rows, and redacts secrets on titles, projects, candidates, inputs, and outputs.
6. **Batch I/O budgeting, non-polymorphic `input`, and cursors:** `list_actions` paginates cleanly under `max_chars` (including `max_chars=1` with both `include_input` and `include_output` emitting `output_deferred: true` rather than zero-progress continuations), emits `input` only for complete JSON values and `input_excerpt` with `input_chars`/`input_offset`/`input_next_offset` when truncated or paged, handles Unicode/emoji and JSON scalars, sorts `newest`/`oldest`/`slowest` deterministically with `NULLS LAST` and zero-value preservation, and never emits a trailing `next_cursor` on the final page.
7. **Summary coverage.** All four `group_by` dimensions (`tool`, `command`, `session`, `error`) and three `sort_by` orders (`count`, `failed`, `duration`) are verified with ties, unmeasured `NULL` vs. measured `0` durations, and repeated/blank previews filling up to `samples`.
8. **HTTP 400 vs. 500 & CLI parity:** HTTP returns 400 (via `core.Refusal`) on blank search query, `aggregate: false` on read, `session_ids: []`, invalid cursor, out-of-range offset, malformed FTS query, and `"self"` over HTTP. CLI renders all five subcommands in both `--json` and human-readable modes (including hydrated I/O, truncation notices, usage, and summary samples).
9. **Scaled read benchmark & EXPLAIN verification:** `EXPLAIN QUERY PLAN` for unrestricted `list_sessions` uses `idx_history_sessions_sort` with no temporary B-tree sort, and `BenchmarkHistoryV4Queries` on a scaled isolated fixture completes all 5 query shapes well within the 60-second query budget with bounded allocations.


## Idempotence and Recovery

Because this redesign makes zero SQLite schema changes and leaves `history_sessions`, `history_messages`, and `history_actions` tables untouched, every milestone can be re-run, adjusted, or reverted without database migration rollback. Negotiated peer-protocol dispatch guarantees connected protocol-124 workers continue operating cleanly across daemon upgrades. Isolated smoke tests run entirely inside `mktemp -d` directories with environment overrides cleared and are removed after stopping the isolated daemon.


## Artifacts and Notes

Example end-to-end pattern-discovery call flow once implemented:

    1. summarize_actions({
         "project": "mjolnir",
         "since": "2026-12-01",
         "group_by": "tool",
         "sort_by": "count",
         "limit": 20,
         "samples": 2
       })
       -> {
            "total": 412, "failed": 37, "measured": 410, "total_duration_ms": 184210,
            "group_by": "tool", "total_groups": 48,
            "groups": [
              {
                "key": "run_command", "count": 94, "failed": 19,
                "measured": 94, "total_duration_ms": 122400, "max_duration_ms": 8420,
                "samples": [
                  {
                    "action_id": "ad5ba8af...", "session_id": "90ef3c47...", "i": 40,
                    "tool_name": "run_command", "status": "completed", "is_error": false,
                    "exit_code": 0, "duration_ms": 588,
                    "command_preview": "go test ./internal/history",
                    "detail_available": null
                  }
                ]
              }
            ]
          }

    2. list_actions({
         "project": "mjolnir",
         "text": "go test",
         "failed_only": true,
         "include_output": true,
         "max_chars": 12000,
         "limit": 5
       })
       -> { "actions": [ ...with i, detail_available: true|false, redacted output... ], "next_cursor": "..." }

    3. read_session({
         "session_id": "90ef3c47...",
         "slice_begin": 37,
         "slice_end": 43,
         "role": "dialogue"
       })
       -> {
            "session": { "session_id": "90ef3c47...", "title": "...", "project": "...", "harness": "antigravity", ... },
            "total_messages": 67, "slice_begin": 37, "slice_end": 43,
            "messages": [ ...canonical i in [37, 43) with honest role... ]
          }


## Interfaces and Dependencies

All code stays inside existing Go packages; do not create new Go packages.

In `go/internal/core/relay.go`:

    RelayHistoryV4Protocol uint32 = 126 // next free protocol above current RelayProtocolVersion
    RelayProtocolVersion   uint32 = RelayHistoryV4Protocol

In `go/internal/store/database_materialized.go`:

    func LoadToolCallDetailIn(q Queryer, dataDir string, sessionID string, stableID string) (core.ToolCallDetailResult, error)

In `go/internal/sessionruntime/session_manager_standalone.go`:

    type HistoryExecutor func(ctx context.Context, request core.HistoryRequest, callerSessionID *string, peerProtocol uint32) core.HistoryResult

In `go/internal/history/query.go`:

    func ExecuteWithPricing(ctx context.Context, req core.HistoryRequest, caller *string, pricing store.UsagePricingContext, peerProtocol uint32) core.HistoryResult
    func Query(ctx context.Context, query core.HistoryQuery, caller *string, pricing store.UsagePricingContext) (json.RawMessage, error)

In `go/internal/core/history.go`:

    func DecodePublicHistoryQuery(tool string, rawArguments json.RawMessage) (HistoryQuery, error)

    type HistoryQueryListSessions struct {
        SessionIDs   *[]string `json:"session_ids,omitempty" serde:"default"`
        Project      *string   `json:"project,omitempty" serde:"default"`
        Since        *string   `json:"since,omitempty" serde:"default"`
        Until        *string   `json:"until,omitempty" serde:"default"`
        Harness      *string   `json:"harness,omitempty" serde:"default"`
        Archived     *bool     `json:"archived,omitempty" serde:"default"`
        IncludeSelf  bool      `json:"include_self,omitempty" serde:"default"`
        IncludeUsage bool      `json:"include_usage,omitempty" serde:"default"`
        Order        *string   `json:"order,omitempty" serde:"default"`
        Limit        uint64    `json:"limit" serde:"default"`
        Cursor       *string   `json:"cursor,omitempty" serde:"default"`
    }

    type HistoryQueryListActions struct {
        ActionIDs     *[]string `json:"action_ids,omitempty" serde:"default"`
        SessionIDs    *[]string `json:"session_ids,omitempty" serde:"default"`
        Project       *string   `json:"project,omitempty" serde:"default"`
        Since         *string   `json:"since,omitempty" serde:"default"`
        Until         *string   `json:"until,omitempty" serde:"default"`
        IncludeSelf   bool      `json:"include_self,omitempty" serde:"default"`
        Tool          *string   `json:"tool,omitempty" serde:"default"`
        Text          *string   `json:"text,omitempty" serde:"default"`
        FailedOnly    bool      `json:"failed_only,omitempty" serde:"default"`
        ExitCode      *int64    `json:"exit_code,omitempty" serde:"default"`
        MinDurationMs *int64    `json:"min_duration_ms,omitempty" serde:"default"`
        Sort          *string   `json:"sort,omitempty" serde:"default"`
        IncludeInput  bool      `json:"include_input,omitempty" serde:"default"`
        IncludeOutput bool      `json:"include_output,omitempty" serde:"default"`
        Offset        uint64    `json:"offset,omitempty" serde:"default"`
        MaxChars      uint64    `json:"max_chars" serde:"default"`
        Limit         uint64    `json:"limit" serde:"default"`
        Cursor        *string   `json:"cursor,omitempty" serde:"default"`
    }

    type HistoryQuerySummarizeActions struct {
        SessionIDs    *[]string `json:"session_ids,omitempty" serde:"default"`
        Project       *string   `json:"project,omitempty" serde:"default"`
        Since         *string   `json:"since,omitempty" serde:"default"`
        Until         *string   `json:"until,omitempty" serde:"default"`
        IncludeSelf   bool      `json:"include_self,omitempty" serde:"default"`
        Tool          *string   `json:"tool,omitempty" serde:"default"`
        Text          *string   `json:"text,omitempty" serde:"default"`
        FailedOnly    bool      `json:"failed_only,omitempty" serde:"default"`
        ExitCode      *int64    `json:"exit_code,omitempty" serde:"default"`
        MinDurationMs *int64    `json:"min_duration_ms,omitempty" serde:"default"`
        GroupBy       *string   `json:"group_by,omitempty" serde:"default"`
        SortBy        *string   `json:"sort_by,omitempty" serde:"default"`
        Limit         uint64    `json:"limit" serde:"default"`
        Samples       uint64    `json:"samples,omitempty" serde:"default"`
    }

In `go/internal/client/http_sessions.go` (and mirrored on `*apiClient` in `go/internal/cli/api_client.go`):

    func (c *HttpDaemonClient) HistorySessions(ctx context.Context, query core.HistoryQueryListSessions) (json.RawMessage, error)
    func (c *HttpDaemonClient) HistorySearch(ctx context.Context, query core.HistoryQuerySearchHistory) (json.RawMessage, error)
    func (c *HttpDaemonClient) HistoryRead(ctx context.Context, query core.HistoryQueryReadSession) (json.RawMessage, error)
    func (c *HttpDaemonClient) HistoryActions(ctx context.Context, query core.HistoryQueryListActions) (json.RawMessage, error)
    func (c *HttpDaemonClient) HistoryActionsSummary(ctx context.Context, query core.HistoryQuerySummarizeActions) (json.RawMessage, error)


## Revision Note

- 2026-12-16: Revised across all sections following Oracle (`gpt-6.3-astra`) architectural audit. Key revisions: threaded negotiated peer protocol (`StandaloneSession.ProtocolVersion`) into `HistoryExecutor` / `history.ExecuteWithPricing` and tightened 126->124 worker gating so v3 workers never break on role-filtered reads or continuations; consolidated public v4 validation into `core.DecodePublicHistoryQuery` with `core.Refusal` 400 errors; replaced wide `ROW_NUMBER()` with a bounded canonical `[lo, hi)` scan, single `role` vocabulary (`user`/`assistant`/`tool`/`event`), and isolated `legacyWindow`; removed the flawed `isWithheldProtectedTool` heuristic in favor of tri-state unprobed `detail_available` and snapshot-reusing `store.LoadToolCallDetailIn` + `transcript.HistoryToolName`; tightened rune/1 MiB budgeting, `output_deferred`, and total-order keyset cursors; defined exact `summarize_actions` group keys, metrics, and sample tie-breakers while preserving faithful v3 adapters; reused `mvdan.cc/sh/v3/syntax` in `transcript/command_key.go` and narrowed `boundedCommandPreview` to fixture-verified keys; added `cli/api_client.go`, hyphenated CLI flags, `docs/src/content/docs/*/sessions.md`, `CGO_ENABLED=1` race tests, `sumcheck`/lint/cross-OS vet, and a reproducible isolated Milestone 4 smoke script.
