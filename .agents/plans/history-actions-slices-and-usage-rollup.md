# Structured Session Actions, Python-Sliced `read_session`, `mj history` CLI, and `mj usage` Rollup

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Today Mjolnir already captures rich transcript, tool-call, and usage telemetry in the daemon database (`mj.sqlite3`), spills heavy settled tool payloads into compressed daemon-local `.mjtd` cold detail files to cut archive bloat substantially, and indexes top-level conversations across eight harnesses into the shared SessionWiki SQLite index (`index.db`). Four practical gaps limit how operators and coding agents can inspect past work without re-introducing archive bloat:

1. **Tool-call analytics vanish at trim/archive time.** When settled tool calls are trimmed at turn end or indexed into SessionWiki's summary mode, Mjolnir drops structured exit codes, signals, frozen tool durations, and bounded command previews, keeping only a folded 120-rune text line. Neither humans nor agents can query *"which commands failed or took >30s across the last 10 sessions in this project?"* or progressively drill into a single warm tool call's full input/output from `.mjtd`.
2. **`read_session` pagination has flag conflicts and no aggregate view.** Agents must juggle mutually exclusive `start`, `tail`, `before`, and `limit` options, and have no one-call way to get a compact structural summary of a session (per-tool call/error/duration breakdown, capped failure/slow-action evidence refs, and whole-session usage/sub-agent totals) without reading pages of raw transcript text.
3. **Session discovery and CLI history access are incomplete.** Inside `mj-memory` MCP (the only history surface reachable from containerized or remote sessions), `search_history` requires a non-empty `query` and has no `project` or `since`/`until` time cutoff, so an agent cannot list recent sessions in a project or fix a clean cutoff boundary. On the CLI, there is no `mj history` command at all.
4. **`mj usage` is single-session/tree only and hides valuation assumptions.** Running `mj usage` requires `--session` or `--parent`; there is no project, workspace, date-range, or top-N-expensive-sessions CLI rollup, and neither `mj usage` nor the multi-session usage report separates *valuation assumptions* (such as pricing subscription profiles at API list rates, catalog alias repricing, or requested-vs-served model fallback) from *missing-data coverage gaps*.

After this change completes, Mjolnir keeps compact structured tool-action metadata (`exit_code`, `signal`, frozen `duration_ms`, and a redacted bounded ≤256-rune command/target preview) across turn-end trimming, `.hel.zip` checkpoints, and durable SessionWiki archiving—in a Mjolnir-namespaced side table (`mj_tool_actions` + per-session witness `mj_tool_actions_sessions`) that leaves `PRAGMA user_version = 10`, `meta.durable_version = 2`, and `archive.transcript` 2/3-tuples completely untouched—while serving full input/output drill-down on demand from warm `.mjtd` files (and verified untrimmed checkpoints) until session destroy/archive. Agents using `mj-memory` get three clean tools: an upgraded `search_history` (supporting optional/empty `query` listing, cross-platform normalized `project`, and inclusive `since`/`until` cutoffs), an upgraded `read_session(session_id, slice_begin, slice_end, aggregate, ...)` using Python-style slices and one-call structured aggregation, and a new progressive-disclosure `query_actions` tool. Operators get a matching `mj history` CLI command group (`search`, `read`, `summary`, `actions`, `action`) plus project/workspace/range/top-N rollups and explicit valuation assumptions in `mj usage`.

You will be able to see it working end-to-end in an isolated daemon (`--instance` with private `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `SESSIONWIKI_DATA`) by running a session with failing and slow tool calls, suspending and destroying it, and observing that `mj history actions --project ... --failed`, `mj history read <id> --begin -1`, `mj history summary <id>`, `mj history action <action_id> --output --output-limit 4096` (before destroy, then reporting structured unavailability after destroy), and `mj usage --project ... --top 5` all return accurate, bounded, structured results while `.hel.zip` and `mj.sqlite3` remain compact and standalone `sessionwiki 0.34.30` still opens the shared `index.db` cleanly.

## Progress

- [x] (2026-12-14 12:52Z) Completed read-only reconnaissance across the Go codebase (`store`, `transcript`, `brokksessionwiki`, `sessionwiki`, `core`, `worker`, `workermcp`, `server`, `daemon`, `cli`, `logfmt` import boundaries).
- [x] (2026-12-14 13:00Z) Authored initial ExecPlan `.agents/plans/history-actions-slices-and-usage-rollup.md` (`b06c7f2da`).
- [x] (2026-12-14 13:12Z) Completed oracle design review (`d33eda41`, `gpt-6.3-astra xhigh`), verified findings against source (`index_sync.go`, `redact.go`, `clapstyle.go`, `daemon_process_run.go`, `wiretypes/quota.go`), and revised the ExecPlan to address all blockers and simplify milestone ordering (5 milestones).
- [x] (2026-12-14 20:51Z) Milestone 1: Forever-kept compact tool-action metadata (`core`, `transcript`, `sessionruntime`, `store`, `brokksessionwiki`, `sessionwiki`) with shared redaction/MCP allowlist, frozen duration across replays/hydrations, Mjolnir-namespaced durable `mj_tool_actions` + witness, incremental sync safety, and pre-destroy final capture.
- [x] (2026-12-14 21:33Z) Milestone 2: Unified valuation (`ValuationMetadata`, tri-state billing via `wiretypes.ProfileQuotaBillingFor`), `store.LoadUsageRollup`, `GET /api/v1/usage/rollup`, and `mj usage` rollup mode + updated text/JSON valuation framing.
- [x] (2026-12-14 22:25Z) Milestone 3: Shared history engine (`read_session` Python slices + `aggregate`, `search_history` listing/filters, `query_actions` with encoded `action_id`, sub-agent merging, and redacted `.mjtd` drill-down) + Relay Protocol 121 + 3-tool `mj-memory` MCP + goldens (landed atomically).
- [x] (2026-12-14 23:16Z) Milestone 4: Daemon `/api/v1/history/*` HTTP routes (`SubagentBackend`), `mj history` CLI command group (`search`, `read`, `summary`, `actions`, `action`) with `allowHyphenValues` signed slice flags, help goldens, and `l10n` catalogs.
- [x] (2026-12-14 23:37Z) Milestone 5 covered an isolated native-session smoke test, synthetic mixed-fixture archive and index measurements, query plans, standalone schema contract tests and documentation.
- [x] (2026-12-14 23:49Z) The user approved the round 3 design for credential masking, preview selection, model costs and CLI continuation flags.
- [x] (2026-12-14 23:55Z) Integrated the round 3 fixes with upstream turn identity changes. Focused tests across eight packages, translation checks and native, Windows and macOS vet passed. Verified populated action rows against the documented Brokk standalone binary.
- [x] (2026-12-15 00:00Z) Round 4 covered preservation of protected server identity through compaction, multiword credential operands, JSON arrays in output, native error snippets and replayable role-filtered slice continuations.
- [x] (2026-12-15 00:10Z) Protocol 119, 120 and 121 round trips verify that plain MCP reads choose paging after negotiation. Encoded response size now limits slice pages in both directions. A first query on a new index waits for the writer to create its schema.
- [x] (2026-12-15 00:14Z) Session and rollup valuation now use the identity captured when a turn launches. The model totals reuse the same component estimates as the turn total. A regression covers both an alias in a provider breakdown and a requested model after the alias was retargeted.
- [x] (2026-12-15 00:15Z) Native Codex imports preserve protected MCP identity across different event IDs. An explicit namespace or matching ID takes precedence. For equal arguments and tool names with conflicting server evidence, the summary omits both payloads and keeps the bare name. Tool result pairing stays in `FoldToolParts`.
- [x] (2026-12-15 01:06Z) Round 6 kept credential masking best effort. Reused the command operand handler for quoted strings, flags and URL passwords, and recognized authorization fields in JSON. The index wait deadline now ends before history execution.
- [x] (2026-12-15 01:17Z) Round 7 addressed protected MCP failure excerpts, ambiguous container paths for archived projects, reporting sessions omitted by project filters, and rejection of malformed rollup filters before running the query.
- [x] (2026-12-15 01:28Z) Round 8 shared the container path ambiguity check across usage, history search and action queries. Malformed search cursors now return HTTP 400. A negative end kept backward reads adjacent for static transcripts, but moved after an append.
- [x] (2026-12-15 01:38Z) Round 9 separated the position of a slice from the direction of paging. The Python-style API proposed in session `5216bc8ff9596be2ba1de36e98f51367`, message 129, was planned upstream in `791d0b427` and implemented here in `e5bdb2086`. Earlier pages use the existing `tail` direction with absolute filtered bounds. Appending a message cannot move those bounds. Rewriting older messages may still change which messages occupy those positions.
- [x] (2026-12-15 01:48Z) Verified backward CLI replay after a matching append and reindex. Round 10 aligned global action cursors with search by binding the query and caller without binding the list of all indexed sessions. History summaries use the same coverage rules as usage rollups to distinguish missing prices, zero costs and lower bounds.
- [x] (2026-12-15 02:00Z) Round 11 uses the saved action sort key as an exclusive boundary even if the action disappears. Direct action reads still verify identity. Shared-store sync checks the witness under the stored path and reads the source through its discovered path. Unbounded `tail` requests follow the same negotiated paging rules as plain reads.
- [x] (2026-12-15 02:12Z) Round 12 chose recorded start time and session ID for listings. Changing last activity leaves the listing position unchanged. Native rewrites can still change the recorded start. Full-text ranking remains unchanged. History and usage now check exact checkout paths before matching a managed clone to its parent project.
- [x] (2026-12-15 02:24Z) Shared read argument encoding keeps omitted legacy fields out of Go HTTP and relay requests. Upstream commit `cc63d2a88` assigned protocol 120 to S3 keep operations. Protocol 121 adds history slices and actions. Earlier controllers retain supported reads without receiving slice fields.
- [x] (2026-12-15 02:30Z) Round 13 distinguished an exact managed checkout from a repository-wide project filter. Catalog identity can cover several checkouts and cannot establish which one a session used. Only the retained directory can establish an exact match.
- [x] (2026-12-15 02:34Z) The isolated CLI rejected both single-session pagination flags in rollup mode before connecting. Round 14 extends the history request deadline to child transcript queries and applies the existing project redactor when rendering session listings. Matching still uses the stored path.
- [x] (2026-12-15 03:45Z) Round 15 keeps checkpoint drill-down without reading unrelated payload bodies. All three detail callers pass cancellation to the same loader. Indexed message queries execute under the history context in the existing transaction. A two-connection WAL test replaced an action with a failure between the message and summary reads. The original transaction still saw zero errors. A deliberately mixed read saw the new failure at the same index.
- [x] (2026-12-15 03:49Z) Round 16 resolves standalone terminal records from the same verified transcript before presenting checkpoint output. A trimmed terminal makes full detail unavailable. The archive reader checks for cancellation during shard assembly and hashing, between decoding and validation, and between transcript items. A single JSON decode can still finish before cancellation takes effect.
- [x] (2026-12-15 03:56Z) Round 17 adds four exact OAuth field names to the shared credential matcher. Full history summaries use the request context for usage queries and process each turn as it is read.
- [x] (2026-12-15 04:12Z) Round 18 chose the metadata saved in the durable archive to validate archived actions. A rewritten source that preserves path, modification time, size and message count remains indistinguishable. Cache rebuilds deliberately set size and modification time to zero, so the durable archive owns those values for historical reads. Restoring a live source still requires a matching source record.
- [x] (2026-12-15 04:44Z) Round 21 chose one coverage status for the whole requested scope. Account for unresolved selectors, invalid index records and known omissions from requested descendants before filtering or paging. Do not infer missing native records from an empty published transcript. Use Unicode folding for literal action filters without changing cursor inputs or full-text ranking.
- [x] (2026-12-15 04:50Z) Round 22 counts a source as checked only after validating the selected session's action records or completing a requested descendant scan. A gap with no checked source means unavailable. Once visibility is established, a failed descendant store open leaves usable parent actions in the response. Ownership checks and cancellation remain mandatory.
- [x] (2026-12-15 04:55Z) Round 23 distinguishes confirmed children from indexed sessions whose ownership could not be classified. Only an in-scope classification failure creates a gap. Scope discovery and cancellation errors still stop the query. Once a source is authorized, isolate read failures so a malformed action cannot erase its readable siblings. A successful empty scan counts as checked. A failed scan with no usable rows does not.
- [x] (2026-12-15 14:01Z) Round 24 chose to keep verified actions searchable with partial coverage if a changed source cannot be parsed. Record the failed refresh separately from the metadata that ties the actions to the retained transcript. Round 30 tightened the recovery rule below. A failure from an older discovery must not mark another writer's replacement stale.
- [x] (2026-12-15 14:14Z) Round 25 limits the incremental cutoff to unseen sources. Both file and shared-store adapters refresh changed indexed sessions regardless of age, so an advancing cutoff cannot strand a failed refresh. A bulk rewrite can take longer to sync. Global coverage starts with visible indexed sessions. A failed first import lacks common project and visibility metadata across adapters, so it only affects coverage when a requested session cannot be resolved.
- [x] (2026-12-15 14:19Z) Round 26 separates two reasons for partial coverage. A refresh failure means the last verified parse may be stale. A windowed parse can omit tool calls even on a successful read, so store that fact with the actions through archive and rebuild. Unreadable file metadata, incomplete discovery of previously live sessions and entirely malformed JSONL must preserve the previous records.
- [x] (2026-12-15 14:50Z) Round 27 keeps one visibility rule. When a changed transcript contains a malformed JSONL record, retain the last verified snapshot and report a failed refresh. A readable first import can still contribute partial results. If the native session can no longer be classified, keep the existing notice and hide it. The user favored the fewest special cases. This avoids a second source of ownership decisions and may delay newer turns until repair.
- [x] (2026-12-15 14:59Z) Round 28 applies the same refresh decision when Codex moves a rollout to its archive directory. A larger message count cannot establish that a damaged copy retained every action. The move check uses the existing native conversation identity and keeps live second copies distinct. Incremental sync can retry a moved conversation even when the replacement retains an old timestamp.
- [x] (2026-12-15 15:12Z) Round 29 extends the damaged-record rule to Codex SQLite history, keeps session-scoped aliases from matching a reused bundle ID, and applies the existing credential-name policy to HTTP headers in command text. A real SQLite migration fixture retained the shell call through damage and repair. An isolated project catalog test verified both checkout paths against the history matcher and usage rollup after reusing an ID.
- [x] (2026-12-15 15:26Z) Round 30 requires a fresh parse after a recorded failure. Only the transaction that publishes the new actions can clear the warning. The last verified actions remain available with partial coverage during recovery.
- [x] (2026-12-15 15:34Z) Round 31 treats an explicit authorization header as a credential field regardless of scheme. Previously the generic header rule masked the word `Token` and left the following value visible. Keep the existing heuristic for ordinary prose.
- [x] (2026-12-15 15:44Z) Round 32 treats skipped malformed records on first import as a failed read that needs retry. A successful read of a limited window remains reusable. A failed metadata lookup after a Codex move follows the same rule as a failed parse of the replacement.

## Surprises & Discoveries

- At `8e6da9297`, repairing a damaged first import without changing its size or timestamp left the result partial after daemon sync. A standalone output kept the count at four despite the missing command. Check action identities when verifying recovery.
- At `8e6da9297` the isolated daemon masked an authorization header after a URL in command previews, detail, search and read. The previous build had shown the synthetic value in search. All nine syncs passed.
- The isolated daemon at `f0f68067f` completed nine syncs. After a failed refresh it retained all four action identities with partial coverage when damaged content regained the exact original size and timestamp. A valid repair restored complete coverage.
- At `d304ba3b9` a damaged 215-byte rollout regained its original modification second after a failed refresh. Both live and archived tests cleared the warning while the parse count stayed at two and the old message remained. A separate test of the reported proxy header confirmed that the existing authorization matcher already masked the lowercase bearer value in an argument array and in shell text.
- The moved-file regression passed through seven isolated daemon syncs at `2bd754db6`. The shared-store test supplied the malformed-record signal itself. The production Codex history reader silently skipped invalid SQLite items, so the replacement test needs to read a real history database.
- On `359d23b95`, moving a damaged rollout kept the total at four actions but replaced a shell call with an anonymous output row. The isolated daemon check now compares the original tool call IDs across the move and repair.
- In an isolated test at `7ae1ba05c`, replacing a Codex rollout with entirely invalid JSON kept four indexed actions but hid the session. The file no longer supplied a readable session header. A raw SessionWiki import can mark a child as a main session, so a matching action record alone cannot establish visibility.
- A disposable archive test on `2b451e892` showed that a changed file returning with an unreadable replacement left its old actions marked complete. The unchanged control restored without parsing. Removing the record that links actions to the archive would let a rebuild erase the only good copy. The refresh flag preserves that link. Earlier failures that were only logged cannot be inferred from a saved index.

- A stable tool ID can span several updates within one millisecond. Round 19 shared the `mj trace` item revision check with history, including the standalone terminal records that contribute to an action. Round 20 also requires the same last applied event number and rolling digest in the checkpoint and the store snapshot used for the comparison. This can exclude an unchanged older call after unrelated activity. Tool rows have no last-update event number, and a compact summary cannot prove equality of full output. Local detail and compact action queries remain independent of the checkpoint.
- An action ID for a native transcript hashes the original indexed name and preview. Changing either field before computing or verifying the hash breaks drill-down for existing results. The history reader therefore uses the original values for identity, then removes descriptive protected titles, previews and error snippets before matching, grouping and sampling. Session aggregates and action lists use the same per-tool counters.
- Canceling an HTTP response alone leaves a rollup's SQLite snapshot pinned while it scans turns. The request context now reaches the transaction's queries, including the project and index metadata lookups. A cancellation remains distinct from an unavailable history index.

- The existing provider report uses current profile configuration (see `provider-usage-totals.md` and the “Break out usage by provider” session `be354ab0a3289bde3c1cd9a38aa8bdd7`, messages 233 and 237). Turn selections can retain a harness and model identity, but the model vendor does not establish who meters the profile's quota. The rollup uses fixed provider mappings from recorded harnesses. When a provider filter needs current configuration, the report counts those decisions separately from unresolved omissions. Reusing a profile with the same configurable harness can still change attribution. This preserves the existing accounting format.

- Reading a tool detail previously checked every checkpoint payload and then computed a whole-file digest that the caller discarded. The read now verifies the ZIP directory, session identity, manifest, canonical parts and combined transcript payload using the existing verifier. This still requires decoding the canonical session. A newer valid transcript remains authoritative even if trimmed, absent a particular call, or accompanied by damaged repository data. Restore continues to verify every payload. No new archive fields, cache or sidecar are needed.

- A 25,168,734-byte test archive held two transcript items and 24 MiB of seeded, incompressible native data. The selective read returned the same transcript as full verification with 2,767 versus 75,505,689 bytes read at `ab2eea761`. Linux `/proc/self/io` `rchar` includes cached reads and measurement overhead. This measures process reads on this fixture and does not estimate disk traffic or elapsed time.

- Legacy pages use global message indexes in their continuations. Modern CLI, HTTP and MCP requests default to a slice beginning at zero, so their continuation bounds count messages matching the selected role and carry any offset within the last message. On an older relay a plain MCP read keeps legacy paging. Explicit slices require protocol 121.

- In a fresh isolated instance the first history search could run before the index file existed. The indexer now releases waiting readers when schema initialization succeeds or the first pass exits. Existing indexes remain readable during startup. A failed initialization still reports the underlying open error.

- Observation: `enrichSettledTool` in `go/internal/transcript/transcript.go:187-243` runs on every settled upsert in `go/internal/transcript/projection_session_update.go:624-625`, where `item.CreatedAtMs` and `item.LastChangedAtMs` are already present. However, whole `tool_call` replay (`projection_session_update.go:164-186`), partial updates (`:242-298`), and late `.mjtd` hydration (`sessionruntime/session_manager_standalone_guardian.go:269-319`) can overwrite or rebuild `body.Presentation`, and `lastChangedAtMs` advances on subsequent terminal/enrichment upserts (`:547,588`). A simple nil-guard inside `enrichSettledTool` alone cannot freeze `DurationMs`; frozen duration must be carried forward across presentation rebuilds and hydrations on the same stable item, while Kimi placeholder adoption (`projection_terminals.go:273-330`) must never copy a placeholder's duration onto an existing real tool.
  Evidence: Direct inspection of `go/internal/transcript/transcript.go:182-276`, `projection_session_update.go:164-298,547-633`, `projection_terminals.go:273-360`, and oracle review `d33eda41`.

- Observation: `brokksessionwiki/tool_summary.go:14` imports `go/internal/transcript`, so `transcript` cannot import `brokksessionwiki` for `Redact` or `tool_summary_mjolnir.go` without introducing a package import cycle. Meanwhile `brokksessionwiki/redact.go` is pure stdlib (156 lines) and `core/mjolnir_mcp.go` is already imported by both `transcript` and `brokksessionwiki`. Moving pure secret redaction to `core.RedactSecrets` (with `brokksessionwiki.Redact` delegating to it) and putting the protected-MCP identifier-only allowlist policy in `core/mjolnir_mcp.go` eliminates any cycle and lets both layers share one owner.
  Evidence: `go/internal/brokksessionwiki/redact.go:1-45`, `go/internal/brokksessionwiki/tool_summary.go:14`, `go/internal/core/mjolnir_mcp.go:18-189`.

- Observation: Claiming `meta.durable_version = 3` in SessionWiki's shared `index.db` would collide with any future upstream `brokk-sessionwiki` v3 migration AND trigger a full-index `VACUUM INTO` copy of multi-GB user indexes on upgrade. By contrast, creating Mjolnir-namespaced durable tables (`mj_tool_actions` and `mj_tool_actions_sessions`) idempotently on writer open outside the disposable cache drop list—leaving `PRAGMA user_version = 10`, `meta.durable_version = 2`, and `archive.transcript` 2/3-tuples completely untouched—matches existing Go-only column precedents (`brokksessionwiki/index.go:714-750`) and avoids touching upstream version counters or rewriting multi-GB databases.
  Evidence: `go/internal/brokksessionwiki/index.go:133-156,287-370,549-600,714-807,885-957` and oracle check of cached `brokk-sessionwiki 0.34.30` `src/index.rs`.

- Observation: `brokksessionwiki/index_sync.go:134-149` has TWO distinct kept prefixes during incremental resumable sync: `session.KeptMessages` (`K`, the committed messages omitted from `session.Messages`) and `kept` (matching rows inside the incoming suffix computed by `storedPrefix` solely to avoid FTS churn). Deleting all `mj_tool_actions` for a session during a resumable sync would wipe the first `K` messages' actions, while inserting only `rows[kept:]` would miss metadata changes (exit code, duration, stable ID) whose FTS line did not change. The exact invariant is: delete `WHERE session_id = ?1 AND msg_index >= K` (`K = session.KeptMessages`), then iterate all incoming `session.Messages[j]` and insert tool summaries at `msg_index = K + j`. Furthermore, `foldMovedCopy` (`index_sync.go:283-306`), `Forget`, empty-archive cleanup, and permanent prune must explicitly delete old `mj_tool_actions` and `mj_tool_actions_sessions` rows.
  Evidence: `go/internal/brokksessionwiki/index_sync.go:118-161,283-307,646-760`, `go/internal/brokksessionwiki/index.go:1441-1518`.

- Observation: `sessionwiki/sessionwiki.go:204-223,2109-2140` uses a seconds-truncated activity token for live session sync, so a tool call pending at `t.1s`, settled at `t.8s`, and destroyed at `t.9s` can look "current" and skip final capture in `IndexBeforeDestroy`. Forcing a final direct capture/index pass for the root session inside `IndexBeforeDestroy` eliminates that same-second loss window without altering destroy failure policy.
  Evidence: `go/internal/sessionwiki/sessionwiki.go:204-223,1059-1075,2109-2140`, `go/internal/store/database_materialized.go:2352-2388`.

- Observation: `sessionwiki/sessionwiki.go:765-777` sets `ToolSummary.Name` to ACP `kind` (`execute`/`other`), so copying `Summary.Name` into `mj_tool_actions.tool_name` makes `--tool bash` unreliable. Meanwhile `commandSource` (`transcript/transcript.go:623-660`) inspects `command` string/argv, not `cmd`, so Codex/shell envelopes using `cmd` need explicit handling to populate `CommandPreview`.
  Evidence: `go/internal/sessionwiki/sessionwiki.go:745-785`, `go/internal/transcript/transcript.go:623-660`.

- Observation: `core.ToolCallDetailResult` (`go/internal/core/transcript.go:686-703`) is already an interface value, not a pointer. `daemon/daemon_process_run.go:594-613` spawns the session manager *before* constructing `runtimeState`, using `weak.Make(state)` published providers (`:619-630`) so callbacks always read live runtime state rather than an uninitialized pointer or stale startup config. Also, the HTTP server interface is `SubagentBackend` (`go/internal/server/server_api_subagent_backend.go:61`).
  Evidence: `go/internal/core/transcript.go:686-703`, `go/internal/daemon/daemon_process_run.go:594-638`, `go/internal/server/server_api_subagent_backend.go:61`.

- Observation: `wiretypes.ProfileQuotaBillingFor(harness, report)` (`go/internal/wiretypes/quota.go:433-459`) already owns tri-state profile billing classification (`QuotaBillingSubscription`, `QuotaBillingUsage`, `QuotaBillingUnknown`). `UsagePage` (`go/internal/core/storage.go:1023-1045`) has its own top-level fields separate from `UsageSummary`, and `sessionSummary` (`store/database_usage.go:605-616`) does not currently select `profile`. Also, `usage_pricing.go:3-15,60-89,182` has base rates checked `2026-10-14` plus later model additions through December 2026, and `UsageCoverage.IsPartial()` tracks token coverage only (excluding `MissingCostTurns`).
  Evidence: `go/internal/wiretypes/quota.go:433-459`, `go/internal/core/storage.go:996-1045,1112-1127`, `go/internal/store/database_usage.go:314-333,605-616,845-876`.

- Observation: Negative CLI option values such as `--begin -1` and `--end -2` require `allowHyphenValues()` (`go/internal/cli/clapstyle.go:530-532`) and a signed `int64` parser; without `allowHyphenValues()`, `clapparse` interprets `-1` as an unknown short flag.
  Evidence: `go/internal/cli/clapstyle.go:530-532`, `go/internal/cli/clapparse.go:568-574`.

- Observation: `core.RedactSecrets` already existed with broad 24-character token-run redaction for provider diagnostics and Jev classifier evidence (`accounts/codex_usage.go`, `worker/work_facts.go`, `core.RedactJSONStrings`). Separating that existing diagnostic policy as `core.RedactDiagnosticSecrets` while giving SessionWiki's high-confidence credential redactor `core.RedactSecrets` / `core.RedactJSONValue` preserves diagnostic redaction behavior without corrupting ordinary source code in tool previews.
  Evidence: `go/internal/core/redact.go`, `go/internal/accounts/codex_usage.go:376`, `go/internal/worker/work_facts.go:424`.

- Observation: Implementing Milestone 1 revealed three additional edge cases: (1) writer-open (`prepareIndex`) must call `ensureMjToolActionsSchema` even when `user_version == 10` is already current; (2) `archiveSession`, `rehydrateArchive`, and `restoreUnchanged` must verify exact `(path, mtime, size, msg_count)` witness matches so a foreign standalone 0.34.30 rewrite followed by archive or cache rebuild deletes stale actions instead of marking them valid; and (3) `sessionwiki_adapter_test.go`'s retention-size fixture grew from `<1024` bytes to `1068` bytes due to the new optional metadata fields, so the fixture assertion ceiling was raised to `1152` bytes (full mixed-fixture measurements follow in Milestone 5).
  Evidence: `go/internal/brokksessionwiki/mj_tool_actions.go`, `go/internal/brokksessionwiki/index.go:929,1541`, `go/internal/brokksessionwiki/index_sync.go:505,805`, `go/internal/sessionwiki/sessionwiki_adapter_test.go:688`.

## Decision Log

- On 2026-12-15 the user chose to reparse only sources with known failures. Metadata still permits quick reuse for healthy sessions. Retrying from the beginning costs a full read after a transient error and avoids hashing every source. A same-size rewrite in the same second can still go unnoticed when no previous failure was recorded.

- The command filter searches all retained preview text, including arguments. Matching beyond that preview would require preserving unbounded command bodies or changing search results when warm details expire. The original proposal explicitly traded away searching large inline scripts after archive. CLI, MCP and API documentation now give the bound.

- On 2026-12-14 the user chose one quote-aware credential policy for parsed input and text, including JSON pairs embedded in output. Limit durable previews to commands and recognizable targets. Keep protected MCP payloads withheld unconditionally. Document that matching credentials in arbitrary text is best effort. Only attribute estimated cost to models when the complete turn can be priced.

- Decision: Store forever-kept compact tool-action metadata in (1) optional `omitempty` fields on `core.ToolCallPresentation` (`exit_code`, `signal`, `duration_ms`, `command_preview`) carried through `mj.sqlite3` and `.hel.zip`, and (2) Mjolnir-namespaced durable SessionWiki tables `mj_tool_actions` and `mj_tool_actions_sessions` created idempotently on writer open, keeping `PRAGMA user_version = 10`, `meta.durable_version = 2`, and `archive.transcript` 2/3-tuples unchanged.
  Rationale: Preserves `#1637`'s archive shrinkage, avoids `mj.sqlite3` migrations, avoids colliding with future upstream `brokk-sessionwiki` v3 migrations or forcing multi-GB `VACUUM INTO` copies, survives `mj destroy` and cache rebuilds, detects foreign standalone `sessionwiki 0.34.30` rewrites via the per-session witness, and cleanly qualifies the standalone compatibility boundary (standalone 0.34.30 opens and syncs safely, while Mjolnir validates live witness freshness before trusting `mj_tool_actions` and cleans up orphaned rows).
  Date/Author: 2026-12-14 / Parent + Oracle review `d33eda41`.

- Decision: Move pure secret redaction to `core.RedactSecrets` (delegated by `brokksessionwiki.Redact`) and consolidate the protected-MCP identifier-only allowlist (`mj-agents`, `mj-review`, `mj-memory`, `mj-util`) in `core/mjolnir_mcp.go`; redact previews before persisting to `ToolCallPresentation`, and withhold raw input/output payloads for protected Mjolnir MCP calls in `query_actions` drill-down with an explicit `detail_withheld_reason` (returning identifier-only summary instead).
  Rationale: Avoids a `transcript -> brokksessionwiki` import cycle, guarantees one owner for MCP privacy policy across settlement, indexing, native imports, child projections, and drill-down, and prevents one agent from scraping another session's raw prompts, handbacks, or oracle bodies through `query_actions`.
  Date/Author: 2026-12-14 / Parent + Oracle review `d33eda41`.

- Decision: Keep sub-agent sessions excluded from SessionWiki `index.db` forever storage (`session.Subagent` never writes `mj_tool_actions`), while letting `query_actions` / `mj history actions` inspect live/retained operational managed children (via `subagent_accounting` `UNION` CTE + `materialized_transcript_items`) and native sub-agents (`native_agent_transcript WHERE staging = 0`) when `include_subagents` / `--parent` is set, explicitly reporting purged children in `omitted_purged_children` and never fabricating an `i` index for unindexed children.
  Rationale: Respects `#1602` and `session-search-top-level.md` so forever archives are not flooded by sub-agent tool noise, while giving complete, honest visibility across orchestrated runs.
  Date/Author: 2026-12-14 / Parent + Oracle review `d33eda41`.

- Decision: Use a versioned, URL-safe, unpadded base64url JSON tuple for `action_id` (`{"v":1,"k":"m","s":...,"id":...}` for managed sessions, `{"v":1,"k":"n","o":...,"c":...,"id":...}` for native sub-agents, `{"v":1,"k":"w","s":...,"i":...,"h":...}` with a short row fingerprint for standalone/archived rows without a stable ID), and re-verify session visibility, instance ownership, and action membership on every drill-down.
  Rationale: Arbitrary `stable_id` values can contain `:`, `/`, `%`, or `#` (a URL fragment), native sub-agents need both owner and child IDs, and ordinal-based IDs need a fingerprint to reject stale references after rewrites.
  Date/Author: 2026-12-14 / Parent + Oracle review `d33eda41`.

- Decision: Expose Python-style `slice_begin`, `slice_end`, and boolean `aggregate` on `read_session` starting at `RelayHistoryV3Protocol = 121`. Reuse `tail` for paging backward within a slice. Keep decoding legacy `start`, `before`, and `limit` for older active workers and resumed transcripts. Apply `slice_begin`/`slice_end` in the role-filtered index space when `role` is set, pack from the right under `max_chars` when tail-anchored, reject `offset > 0` on multi-message right-packed slices, intersect `aggregate` actions strictly with the exact selected unfiltered message indices, report `actions_coverage: "complete" | "partial" | "unavailable"`, and drop speculative retry/compaction observations without indexed `i` evidence. Do not revive `get_session_brief`, do not slow down `mj sessions --session`, and do not add a top-level `mj summary`.
  Rationale: Keeps `mj-memory` at exactly three clean tools (`search_history`, `read_session`, `query_actions`), prevents empty results on `(-1, null, role="dialogue")`, ensures exact slice-membership semantics under `aggregate`, and avoids fabricated diagnostics.
  Date/Author: 2026-12-14 / User + Parent + Oracle review `d33eda41`.

- Decision: Reorder milestones to implement valuation and `mj usage` rollups in Milestone 2 (before the history engine in Milestone 3), and land the Relay Protocol 121 wire types, `sessionwiki` engine dispatch, worker gating, and MCP tool definitions atomically in Milestone 3.
  Rationale: Prevents an intermediate milestone where a sealed `HistoryQuery` variant panics in `sessionwiki_history.go`, and lets Milestone 3's full-slice `read_session(aggregate=true)` reuse Milestone 2's unified `ValuationMetadata` and root/tree usage split directly.
  Date/Author: 2026-12-14 / Parent + Oracle review `d33eda41`.

- Decision: Implement `mj usage` rollups via `store.LoadUsageRollup` and `GET /api/v1/usage/rollup` (leaving the 24h TUI clock-hour widget `SessionUsageReport` untouched), ranking by known whole-turn ticks (`provider + estimated`, explicitly marked as a lower bound when missing reports/costs exist rather than poisoned by `AddCost`), classifying subscription billing via `wiretypes.ProfileQuotaBillingFor` (tri-state: subscription / usage / unknown), and sharing one cross-platform project identity matcher (`core/target_path.go` + accepted checkout/bundle identity) across both `mj history` and `mj usage`.
  Rationale: Fixes the provider-vs-estimate disagreement without breaking TUI/web widgets, ensures a session with $10 priced + 1 unknown turn still outranks a $5 session, avoids mislabeling unknown-billing profiles as API-paid, and matches host checkouts, managed clones, and container bundles accurately without merging unrelated repos that share `/workspace/...`.
  Date/Author: 2026-12-14 / Parent + Oracle review `d33eda41`.

- Decision: Keep out of scope: retrospective/analyst skill generation (`atel skill analyst`), standalone SQLite telemetry export (`mj history export`), immutable `.atel/scopes/*.json` manifests, and repo-local `.atel/` databases.
  Rationale: Explicitly scoped out by user.
  Date/Author: 2026-12-14 / User.

## Outcomes & Retrospective

All five milestones are implemented, validated, and documented:

The size comparison below measures Mjolnir's existing compaction with the new fields enabled. The four fields add a small amount to an already compact body. They keep the outcome searchable after full tool detail expires. A repeat measurement after the preview and credential changes produced the same byte counts.

- **Storage & retention measurements (synthetic 4-call mixed fixture with 102,400-byte shell output, file edit diff, failing command with error snippet, and protected Mjolnir MCP call):** Pre-trim serialized tool-body JSON was 208,560 bytes; post-compaction JSON was 1,349 bytes (99.35% shrinkage), of which the four new `ToolCallPresentation` metadata fields (`exit_code`, `signal`, `duration_ms`, `command_preview`) contributed 230 bytes total (vs 1,119 bytes without them). The untrimmed `.hel.zip` checkpoint was 10,439 bytes. In the matching SessionWiki index (`index.db` 118,784 bytes), `PRAGMA user_version` remained `10`, `meta.durable_version` remained `2`, all five `archive.transcript` entries stayed 2/3-tuples, and `mj_tool_actions`, `mj_tool_actions_sessions`, and their indexes occupied 6 SQLite pages (24,576 bytes total).
- **Query plans (`EXPLAIN QUERY PLAN`):** `LoadUsageRollup`'s `reportTurnsSQL` uses `SEARCH u USING INDEX session_turn_usage_completed_time (<expr>>? AND <expr><?)` for both narrow and full time ranges; `mj_tool_actions` lookups use `sqlite_autoindex_mj_tool_actions_1` (`session_id`), `idx_mj_tool_actions_started` (`started_at_ms`), and `idx_mj_tool_actions_session_stable` (`session_id, stable_id WHERE stable_id <> ''`).
- **Validation & bugs caught before push:**
  - `go/scripts/build.sh`, `go/scripts/go-dev vet ./...`, `go -C go/scripts/l10ncheck run . ../..`, `gofmt`, `git diff --check`, and all 14 targeted Go packages (`core`, `transcript`, `brokksessionwiki`, `sessionwiki`, `store`, `worker`, `workermcp`, `workerstaging`, `sessionruntime`, `server`, `client`, `daemon`, `cli`, `logfmt`) passed.
  - Isolated-daemon E2E smoke testing (`go/bin/mj --instance history-smoke-e2e`) caught a real CLI text-decoding bug where `historyDecode` did not unwrap the daemon's `{"data": ..., "index_state": ...}` envelope; fixed and re-verified on the real isolated daemon across `mj history search` (listing & FTS), `read --begin -1`, `summary`, `actions`, `action`, and `mj usage`.
  - The isolated daemon followed CLI continuation flags, masked a synthetic GitHub token in search and actions, and priced two synthetic turns across two models at 8,000,000 and 5,000,000 ticks, matching the 13,000,000-tick total.
  - After coordinating index creation with first reads, six fresh isolated daemons answered their first CLI search without a retry. Two requests exercised full-text search. Three instances used an explicit SessionWiki location and three used Mjolnir's isolated data directory. All six created schema 10.
  - An isolated managed store returned identical action JSON for the four-call fixture before and after direct pre-destroy capture. A call that settled in the same second gained its final exit status and duration. These checks exercised capture without destroying a live session.
  - Review also caught a standalone GitHub token shape missed by the redaction fast path. A regression now checks provider tokens without assignment or header markers.
  - Code review rounds 1 and 2 caught and resolved witness preservation across `rehydrateArchive`/cache rebuild, subagent backfill exemption, forced destroy snapshot override of archive restore, Windows `..` path resolution, Codex `Wall time` duration parsing, structured credential & JSON credential-key redaction, bounded request body extraction (`ExtractBytes`) on `/api/v1/history/*` POSTs, and `ownsMjolnirSession` gating on foreign-instance observation IDs.
- **Remaining limits:** The locally built `brokk-sessionwiki@0.34.30` binary indexed a synthetic Codex session and successfully listed, tagged, synced and showed it after Mjolnir opened the shared schema 10 index. A second isolated daemon check verified that the same standalone tag and sync operations preserved three populated action rows and that Mjolnir could query them afterward. Populated archive preservation and foreign rewrites were tested in Go. Live `.mjtd` -> `.hel.zip` checkpoint fallback, subagent merging, protected MCP withholding, and mixed usage valuation were verified thoroughly in Go integration/unit tests (`sessionwiki_actions_test.go`, `database_usage_rollup_test.go`, `server_runtime_usage_rollup_test.go`) rather than a multi-worker live harness launch in the isolated smoke script.

## Context and Orientation

Mjolnir is a Go program under `go/` split into a **control plane** (the per-user persistent daemon `mj daemon-run`, living in `go/internal/daemon`, `go/internal/controller`, `go/internal/sessionruntime`, `go/internal/store`, `go/internal/server`, and `go/internal/sessionwiki`) and a **data plane** (`mj-worker`, one per active session, running locally, in a container, or over SSH/EC2, living in `go/internal/worker`, `go/internal/workermcp`, and `go/cmd/mj-worker`). The CLI entrypoint is `go/cmd/mj` over `go/internal/cli`. Use `go/scripts/go-dev` for fast `go test`, `go vet`, and compile checks (package paths relative to `go/`), and `go/scripts/build.sh` to build runnable `go/bin/mj` and `go/bin/mj-worker` binaries with the required embedded worker stamp. Never run tests against the host's default instance or default `~/.local/share/sessionwiki/index.db`; always isolate live checks with `--instance <name>`, `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `SESSIONWIKI_DATA`.

Four storage and transport layers participate in this plan:

1. **Daemon SQLite store (`<data_dir>/mj.sqlite3`) and cold `.mjtd` tool-detail files (`<data_dir>/tool-details/<session_id>.mjtd`).** The daemon projects live worker Agent Client Protocol (ACP) events into `materialized_transcript_items` (`go/internal/store/data/database/baseline.sql:80-91`, current schema revision `200`, floor `193` for upgraded stores in `go/internal/store/database.go:42-58`). Each row holds `created_at_ms`, `last_changed_at_ms`, `item_kind`, `settled`, `detail_offset`, `detail_len`, and `body_json` (`core.TranscriptBody`). When a tool settles (`completed` or `failed`), `enrichSettledTool` (`go/internal/transcript/transcript.go:187-243`) populates compact metadata on `core.ToolCallPresentation` (`go/internal/core/transcript.go:241-266`). At turn end, `spillToolDetailBatch` (`go/internal/store/database_materialized.go:1671`) compacts settled tool and standalone terminal rows >4 KiB via `CompactToolCallForRetention` (`transcript.go:251-347`), appending the original full JSON into a Zstd/CRC32 framed `.mjtd` file (`go/internal/store/database_tool_details.go:24-232`) and storing `(detail_offset, detail_len)` on the SQLite row. `LoadToolCallDetail` (`database_materialized.go:1803-1851`, returning `core.ToolCallDetailResult` interface, plus verified `.hel.zip` checkpoint fallback in `go/internal/sessionruntime/tool_detail.go:23-107`) hydrates a single item on demand; native sub-agent rows live separately in `native_agent_transcript` (`staging = 0` for published rows, loaded via `store.LoadNativeAgentToolCallDetail` in `database_native_agents.go:439-479`). Suspend writes a `.hel.zip` checkpoint containing compact `canonical/session.json` (`go/internal/core/archive.go:1052-1075`) without copying `.mjtd`. Destroy (`mj destroy`) or `archive_after_days` deletes the `sessions` row, cascades `materialized_transcript_items`, and unlinks `.mjtd`, while retaining `session_contexts`, `session_turn_usage`, `session_turn_selections`, `session_provider_cost`, and `subagent_accounting` (`go/internal/store/database_sessions.go:4013-4034`).

2. **Shared SessionWiki SQLite index (`$SESSIONWIKI_DATA/index.db`, default `~/.local/share/sessionwiki/index.db`).** Implemented in `go/internal/brokksessionwiki/` (matching standalone `brokk-sessionwiki 0.34.30`, `PortedVersion` at `index.go:137`) and driven by `go/internal/sessionwiki/`. Derived cache tables (`files`, `messages`, external-content FTS5 `msgs` using `porter unicode61`) are versioned by `PRAGMA user_version = 10` (`SchemaVersion = 10`). Durable tables (`meta`, `summaries`, `tags`, `notes`, `archive`) survive cache rebuilds and are versioned by `meta.durable_version` (`2`). `MjolnirAdapter` (`go/internal/sessionwiki/sessionwiki.go:232-256,698-828`) indexes top-level Mjolnir sessions (live transcripts or `.hel.zip` checkpoints; sub-agents are excluded at `:1112`) with resumable incremental sync (`sessionwiki_resume.go` + `session.KeptMessages`). Native adapters (`go/internal/brokksessionwiki/adapters_*.go`) index external Claude Code, Codex, Kimi, Grok, Muse, DSH, OpenCode, and Antigravity sessions, pairing calls and results via `FoldToolParts` (`tool_summary.go:47-165`) into one compact summary line (`RenderSummary`). When a session's source disappears (including after `mj destroy`, which first calls `IndexBeforeDestroy`), `archiveOrPrune` (`index_sync.go:646-815`) preserves its messages in `archive`.

3. **`mj-memory` MCP server and worker relay.** Inside each session target, `mj-worker` launches `worker memory-mcp --history-socket <path>` (`go/internal/workermcp/memory_mcp.go`, `memory_mcp_history.go`). Tool calls decode into sealed `core.HistoryQuery` variants (`go/internal/core/history.go:38-234`, strict JSON decoding denying unknown fields while allowing `null` on pointer fields), pass through `worker.historyEndpoint` (`go/internal/worker/worker_runtime_history.go:84-235`, gating features via `core.HistoryQueryProtocolRequirement` against `RelayProtocolVersion = 119` in `go/internal/core/relay.go:362`, `RelayMinProtocolVersion = 1`), and execute on the daemon via `sessionruntime.HistoryExecutor` wired in `go/internal/daemon/daemon_process_run.go:594`. Import boundary `go/internal/logfmt/import_boundaries_test.go:50-52` forbids `sessionruntime -> sessionwiki`, while `sessionwiki` already imports `store`. Responses are capped at `core.MaxResponseBytes` (1 MiB encoded JSON) under a 4-permit semaphore and 60-second deadline.

4. **Daemon HTTP API, CLI, and Usage accounting.** `go/internal/server/server_api_routes.go:132-274` mounts `/api/v1` behind `requireAPIAuth` (`SubagentBackend` interface in `server_api_subagent_backend.go:61`). `go/internal/cli/root.go` builds the command tree via `clapOf` / `subcommand` / `group` / `leaf` (`go/internal/cli/ec2.go:152-231` is the canonical nested group pattern, `allowHyphenValues()` in `clapstyle.go:532` allows negative option values like `--begin -1`); user-facing text uses `l10n.Text` checked by `go -C go/scripts/l10ncheck run . -update ../..` and verified by `cli/golden_test.go` and `cli/help_language_test.go`. Usage pricing lives in `go/internal/core/usage.go`, `usage_pricing.go` (base API list rates `2026-10-14` with later additions through December 2026 in `UsdTicks = 10^10` per USD), `usage_model_catalog.go`, `usage_report.go`, `go/internal/wiretypes/quota.go:433-459` (`ProfileQuotaBillingFor`), and `go/internal/store/database_usage.go` / `database_usage_report.go`.

## Plan of Work

Work proceeds in five incremental, independently verifiable milestones. Every milestone leaves the repository compiling, linted, and tested with zero intermediate panics or broken contracts.

### Milestone 1: Forever-kept compact tool-action metadata (`core`, `transcript`, `sessionruntime`, `store`, `brokksessionwiki`, `sessionwiki`)

Goal: Capture structured, fixed-bound, redacted tool-action facts (`exit_code`, `signal`, frozen `duration_ms`, and a ≤256-rune one-line `command_preview`) at settlement, preserve frozen fields across replays, updates, and `.mjtd` hydrations, persist them in Mjolnir-namespaced durable SessionWiki tables (`mj_tool_actions` + `mj_tool_actions_sessions`) without bumping `user_version` or `meta.durable_version`, handle resumable incremental sync and lifecycle deletes accurately, and eliminate the pre-destroy same-second capture race.

First, establish shared pure helpers in `go/internal/core/`:
- Create `go/internal/core/redact.go` moving the pure stdlib secret-redaction logic (`RedactSecrets(string) string` plus `RedactJSONValue(any) any` that recursively redacts JSON string values and object keys without corrupting JSON structure) out of `go/internal/brokksessionwiki/redact.go`, and have `brokksessionwiki.Redact` delegate to `core.RedactSecrets`.
- Extend `go/internal/core/mjolnir_mcp.go` with `IsProtectedMjolnirMCPServer(server string) bool` covering `"mj-agents"`, `"mj-review"`, `"mj-memory"`, and `"mj-util"` and a pure identifier-only preview/argument allowlist helper (covering `mj-agents`, `mj-review`, `mj-memory` including `search_history`/`read_session`/`query_actions`, and `mj-util` without leaking prompt/message/URL-secret/file-content bodies). Update `brokksessionwiki/tool_summary_mjolnir.go` to delegate to this shared policy so there is one owner and zero `transcript -> brokksessionwiki` import cycle.
- Add four optional `omitempty` fields to `ToolCallPresentation` in `go/internal/core/transcript.go:241-266`: `ExitCode *int64`, `Signal *string`, `DurationMs *int64`, and `CommandPreview *string` (keeping `UnmarshalJSON` lenient with `deny = false` so existing rows and `.hel.zip` archives round-trip unchanged).
- Add shared cross-platform path-normalization and time-bound parsing helpers in `go/internal/core/history_filter.go`: `NormalizeProjectPath(raw string) string` (using `core/target_path.go:67-109` to normalize separators, trailing slashes, and Windows drive-letter casing without case-folding POSIX paths), `ProjectBasename(raw string) string`, and `ParseHistoryTimeBound(raw string, isUpper bool) (time.Time, error)` supporting RFC3339 (including fractional seconds and offsets) and UTC `YYYY-MM-DD` dates.

Second, upgrade settlement enrichment, replay, and hydration in `go/internal/transcript/`, `go/internal/store/`, and `go/internal/sessionruntime/`:
- Factor one shared `ToolOutcomeForTool(call *schema.ToolCall, terminals []core.TerminalOutputRecord) ToolOutcome` in `go/internal/transcript/transcript.go` using the parsed `rawOutput` object + terminal precedence already in `ToolOutputIsError` (`transcript.go:169-181`, `summary.go:154-188`, never passing raw `json.RawMessage` directly to `ToolOutcomeFromRawOutput`).
- Update `commandSource` (`transcript/transcript.go:623-660`) to recognize `"cmd"` in addition to `"command"` for shell envelopes. Add `boundedCommandPreview(call *schema.ToolCall, presentation *core.ToolCallPresentation) *string` that: for any protected Mjolnir MCP tool (`core.IsProtectedMjolnirMCPServer`) emits ONLY the allowlisted identifier summary (never raw prompt/message/query/title fallback); otherwise takes shell command/argv or primary target arg, passes through `core.RedactSecrets` and `core.SanitizeTerminalText`, collapses whitespace to one line, and caps at 256 runes (also capping `Signal` to 64 bytes).
- Introduce `enrichSettledToolAt(body *core.TranscriptBody, createdAtMs, settledAtMs int64, prior *core.ToolCallPresentation)`: when `body` is settled (`completed` or `failed`) and not yet `DetailTrimmed`, populate `ExitCode`, `Signal`, and `CommandPreview` before clearing `Presentation.Source`. For `DurationMs`: if `prior != nil && prior.DurationMs != nil`, carry `*prior.DurationMs` forward verbatim (distinguishing known `0` from `nil`); otherwise if `presentation.DurationMs == nil && createdAtMs > 0 && settledAtMs >= createdAtMs`, set `d := settledAtMs - createdAtMs; presentation.DurationMs = &d`.
- In `go/internal/transcript/projection_session_update.go`: carry the prior item's frozen `DurationMs` (and `CommandPreview` if already captured) whenever a whole `tool_call` replay (`:164-186`) or partial update (`:242-298`) replaces or rebuilds `body.Presentation` on the **same stable item**, and pass `item.CreatedAtMs, item.LastChangedAtMs` into `enrichSettledToolAt` inside `upsert` (`:624-633`). In `go/internal/transcript/projection_terminals.go:273-360` (Kimi placeholder adoption), explicitly do NOT copy a placeholder's frozen duration onto an adopted real tool; let the real tool freeze duration from its adopted `CreatedAtMs` on first settlement. In `go/internal/sessionruntime/session_manager_standalone_guardian.go:269-319` (late `.mjtd` hydration), preserve any frozen `DurationMs` already recorded on the compact row when restoring the pre-trim body.
- In `CompactToolCallForRetention` (`transcript.go:251-325`), call `enrichSettledToolAt(body, 0, 0, existingPresentation)` so legacy rows compacted at spill time get `ExitCode`, `Signal`, and `CommandPreview` while leaving unknown historical `DurationMs` as `nil` (never inventing a duration from a potentially drifted `last_changed_at_ms`).

Third, add Mjolnir-namespaced durable action storage in `go/internal/brokksessionwiki/` and populate it in `go/internal/sessionwiki/`:
- Extend `go/internal/brokksessionwiki/model.go` and `tool_summary.go`: add optional `ExitCode *int64`, `Signal *string`, `DurationMs *int64` to `ToolResult`, and optional `StableID string`, `ActionToolName string`, `ToolKind string`, `CommandPreview string`, `ExitCode *int64`, `Signal *string`, `StartedAtMs *int64`, `DurationMs *int64` to `ToolSummary`. Update `FoldToolParts` (`tool_summary.go:47-165`) to record `StartedAtMs` from `call.Ts` independently of whether a result arrived, propagate `ExitCode`/`Signal` from `ToolResult`, and set `DurationMs` from `ToolResult.DurationMs` if valid (`>= 0`) else `(result.Ts - call.Ts).Milliseconds()` when both timestamps exist and `result.Ts >= call.Ts`. Update `adapters_codex.go:1457-1534` to emit a scalar `ExitCode` only when unambiguous across multipart output (preserving any-error `IsError`) and `DurationMs` from valid `duration_seconds` when present. Keep `RenderSummary` text completely unchanged.
- In `go/internal/brokksessionwiki/index.go`, keep `SchemaVersion = 10` (`PRAGMA user_version = 10`), `durableMigrations` at v2 (`meta.durable_version = 2`), and `archive.transcript` 2/3-tuples completely untouched. Add an idempotent writer-open setup `ensureMjToolActionsSchema(conn)` creating two Mjolnir-namespaced durable tables outside the cache drop list (never dropped by cache rebuilds):

    CREATE TABLE IF NOT EXISTS mj_tool_actions (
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
    CREATE INDEX IF NOT EXISTS idx_mj_tool_actions_started ON mj_tool_actions(started_at_ms);
    CREATE INDEX IF NOT EXISTS idx_mj_tool_actions_session_stable ON mj_tool_actions(session_id, stable_id) WHERE stable_id <> '';

    CREATE TABLE IF NOT EXISTS mj_tool_actions_sessions (
        session_id TEXT PRIMARY KEY,
        path TEXT NOT NULL,
        mtime INTEGER NOT NULL,
        size INTEGER NOT NULL,
        msg_count INTEGER NOT NULL,
        archived INTEGER NOT NULL DEFAULT 0,
        schema_version INTEGER NOT NULL DEFAULT 1
    );

  Add a read-only capability helper `HasMjToolActions(conn store.Queryer) (bool, error)` (matching `FilesHasIndexedAt`) so read-only opens never attempt DDL or migrations and report `actions_coverage: "unavailable"` on pre-upgrade indexes.
- In `go/internal/brokksessionwiki/index_sync.go`:
  - Inside `indexOne` (same transaction, right after `storedPrefix` validation at `:134-149`): if `session.Subagent` is true, skip writing `mj_tool_actions` (and delete any stale rows for `session.ID`). Otherwise execute `DELETE FROM mj_tool_actions WHERE session_id = ?1 AND msg_index >= ?2` with `?2 = session.KeptMessages` (`K`, never `K + kept` and never `0` on a resumed parse!), then iterate **all** incoming `session.Messages[j]` and insert every `*ToolEventSummary` row at `msg_index = K + j` (redacting `preview` and `error_snippet` via `core.RedactSecrets`), and upsert `mj_tool_actions_sessions` with the session's `(path, mtime, size, totalMsgCount = K + len(session.Messages), archived = 0)`.
  - On `archiveSession` (`:773-815`), update `mj_tool_actions_sessions SET archived = 1 WHERE session_id = ?1` and preserve all `mj_tool_actions` rows (likewise preserve across `restoreUnchanged` and `rehydrateArchive`, never adding cache FKs).
  - Explicitly `DELETE FROM mj_tool_actions WHERE session_id = ?1` and `DELETE FROM mj_tool_actions_sessions WHERE session_id = ?1` on permanent prune / empty-content prune (`archiveOrPrune`), `Forget` (`index_query.go:1036-1056`), old identity removal in `foldMovedCopy` (`index_sync.go:283-306`), and empty-archive cleanup (`index.go:1178-1190`).
  - During sync discovery (`needsParse`), if a live `files` row has a missing or mismatched `mj_tool_actions_sessions` witness (e.g. rewritten by standalone `sessionwiki 0.34.30`), force a re-parse (`KeptMessages = 0`) so stale actions are replaced cleanly!
- In `go/internal/sessionwiki/sessionwiki.go`:
  - Bump `sessionParseFormatVersion` (`:61-76`) so prior resume cursors cannot skip populating `mj_tool_actions`.
  - In `transcriptIndex.tool` (`:698-828`), set `ActionToolName` to the qualified Mjolnir MCP name (for MCP calls), else the shell command / ACP tool title (from `Presentation.Summary` / `call.Title`), falling back to `ToolKind` (without altering `Summary.Name` or FTS text), and copy `stable_id`, `ToolKind`, `CommandPreview`, `ExitCode`, `Signal`, `StartedAtMs` (`createdAtMs`), and `DurationMs` from `ToolCallPresentation`. Keep standalone `TranscriptBodyTerminalOutput` parked/reconciled to its owning tool via `TerminalRefs` (never inventing fake message indices for unclaimed standalone terminals and never forcing all compact tools to disable resume).
  - In `IndexBeforeDestroy` (`sessionwiki.go:2099-2140`), force a direct capture+index pass for the dying top-level session rather than trusting the seconds-truncated live token, so a tool call that settled in the same second as `mj destroy` is guaranteed committed into `mj_tool_actions` before teardown (preserving existing destroy failure policy and logging any error visibly).

Result and proof: `go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/sessionruntime ./internal/store ./internal/brokksessionwiki ./internal/sessionwiki` passes new tests including: (a) extended `sessionwiki/sessionwiki_resume_test.go` comparing ordered `mj_tool_actions` rows between resumed incremental sync and full sync across kept calls, intervening dialogue, unchanged FTS summary with changed exit/duration, shorter/empty rewrite, and context reset; (b) whole-call replay + partial title update + `.mjtd` hydration preserving frozen `DurationMs` (including `0` vs `nil`); (c) Kimi placeholder adoption and same-second settle-then-destroy; (d) foreign-writer simulation (standalone `sessionwiki 0.34.30` semantics rewriting `files`/`messages`, archiving, rebuilding cache, forgetting) proving witness detection and zero stale hits.

### Milestone 2: Unified valuation (`ValuationMetadata`), `store.LoadUsageRollup`, and `mj usage` rollup (`core`, `wiretypes`, `store`, `server`, `client`, `daemon`, `cli`, `l10n`)

Goal: Build single-owner turn valuation and project/workspace/range/top-N rollups ahead of Milestone 3 so `mj usage` and `read_session(aggregate=true)` share one consistent pricing and valuation engine.

First, in `go/internal/core/usage_pricing.go` and `go/internal/core/storage.go`:
- Export `PricingScheduleBaseline = "2026-10-14"` and `PricingBasisAPIList = "api_list_rates"` with explicit note that base API list rates were checked `2026-10-14` with subsequent model additions through December 2026, excluding tools, speed/region premiums, and extended-context premiums (exclusions apply to estimates only, not provider-reported costs).
- Define `UsageCostSources`, `UsageValuationAssumptions`, `ValuationMetadata`, `UsageRollupQuery`, `UsageRollupSession`, `UsageRollupModel`, and `UsageRollupReport` (exact signatures in `Interfaces and Dependencies`).
- Add optional `Valuation *ValuationMetadata` (`json:"valuation,omitempty"`) to BOTH `core.UsageSummary` (`core/storage.go:1112-1127`) AND `core.UsagePage` (`core/storage.go:1023-1045`). Add `UsageCoverage.HasCostGaps() bool` (`MissingCostTurns > 0 || IsPartial()`) so callers distinguish token coverage from cost coverage clearly.

Second, in `go/internal/store/database_usage.go` and new `go/internal/store/database_usage_rollup.go`:
- Define a `UsagePricingContext{Catalogs *core.ModelCatalogs, ProfileBilling map[string]wiretypes.QuotaBilling}` snapshot struct (built once per request by daemon before I/O using `wiretypes.ProfileQuotaBillingFor(profile.Kind, publication.EffectiveReport(id))` and `profilecatalog.AdvertisedModels()`, releasing daemon locks before SQLite I/O).
- Factor ONE shared turn-valuation accumulator `usageValuationAcc` used by BOTH `sessionSummary` (`database_usage.go:596-750`) and `LoadUsageRollup`:
  - Update `sessionSummary`'s selection query (`:605-616`) to select `profile` alongside `model` and `effort`.
  - For each full-turn turn: if non-partial `ProviderDetails.Cost != nil` (including known `$0.00`), credit `ProviderUsdTicks` and `ProviderTurns++` (and do NOT count requested-model fallback or subscription-estimate assumptions when provider cost won); else compute attributed estimate comparing `catalogs.PricedModel(turnProfile, model)` against original `model` to detect catalog-alias repricing (counted once per priced turn) and tracking requested-model fallback when `ProviderDetails.ModelUsage` breakdown was absent/unusable; if estimated, credit `EstimatedUsdTicks` and `EstimatedTurns++`, and check `ProfileBilling[turnProfile]`: if `QuotaBillingSubscription` increment `SubscriptionAPIEquivalentTurns` and record `turnProfile`, if `QuotaBillingUnknown` (or nil/removed profile) increment `BillingUnknownTurns` (never mislabeling unknown as API-paid and never poisoning coverage); else increment `MissingCostTurns`.
  - Populate `Valuation` on `UsageSummary`, copy it explicitly onto `UsagePage` in `LoadSessionUsage` (`database_usage.go:314-333`), and merge `Valuation` (deduplicating/sorting `SubscriptionProfiles`) in `mergeSummary` (`:845-876`). Never add cumulative `ProviderSessionCost` into per-turn totals.
- Implement `LoadUsageRollup` in `go/internal/store/database_usage_rollup.go` in a single read-only SQLite snapshot:
  - Anchor roots on `session_contexts` anti-joined to `subagent_accounting.child_session_id`, left-joining `sessions` and `workspaces` (`operational_session_present = sessions.session_id IS NOT NULL`). Build one `member -> root` ownership map in memory using a single recursive `subagent_accounting` CTE.
  - Resolve project filter matching once per root using `sessions.project_directory`, `project_session_aliases`/`session_contexts.bundle_id` (matching configured bundle root/checkout identities without merging unrelated bundles that happen to share `/workspace/...`), and a single **batched** SessionWiki metadata map passed in by the daemon for destroyed roots (zero N+1 callbacks and zero `store -> brokksessionwiki` import; unfiltered rollups work even when SessionWiki is unavailable).
  - Stream `reportTurnsSQL` ONCE over the requested `[since_ms, until_ms]` window (matching the `completed_at_ms` expression index at `baseline.sql:796-798`), applying `profile`/`provider` predicates per turn on `session_turn_selections.profile` (including descendants), and feeding each matched turn into both root and overall `usageValuationAcc` accumulators.
  - Keep sessions with at least one matching turn (plus matching unfinished turns when unfiltered by completed range), filter `--active-only` using `SessionState.IsActive()` (excluding absent operational roots), rank roots by known whole-turn ticks (`ProviderUsdTicks + EstimatedUsdTicks`, descending, tie-breaking by `session_id`), explicitly mark `is_lower_bound = coverage.HasCostGaps()` (so a session with $10 priced + 1 missing turn still outranks a $5 session rather than being poisoned to unknown!), distinguish known `$0.00` (`priced_turns > 0 && ticks == 0`) from wholly unknown (`priced_turns == 0`), and return top `N` (default 5, or all when `--details` or `--top 0`) plus `unknown_cost_sessions` and `by_model` (keeping multi-model provider totals in an explicit unsplit bucket rather than inventing a split).

Third, wire `GET /api/v1/usage/rollup` in `go/internal/server/server_api_routes.go` (registered before line 266 under `requireAPIAuth`), `server_api_turns.go`, `server_api_subagent_backend.go` (`SubagentBackend`), and `go/internal/daemon/server_runtime_api.go` (also passing the live `UsagePricingContext` snapshot into existing `/sessions/{id}/usage` and `/sessions/{id}/usage/tree`).

Fourth, extend `mj usage` in `go/internal/cli/api_commands.go:627-810`:
- Make `--session` and `--parent` optional (keeping them mutually exclusive, and rejecting `--after-seq`/`--limit` in rollup mode and `--project`/`--workspace`/`--since`/`--until`/`--provider`/`--profile`/`--top`/`--active-only`/`--details` when `--session` or `--parent` is set). Handle global `--workspace` (`cli/root.go:349`) cleanly alongside command `--workspace` (`cli/main.go:1411-1422`).
- In rollup mode, print the compact overview (total spend with small nonzero amounts rendered as `<$0.01` / `$0.0042`, provider vs estimated breakdown, explicit coverage line, explicit valuation-assumptions line naming baseline schedule + subscription profiles + alias/fallback turns + unknown-billing turns, top-N most expensive sessions table, and unknown-cost session count) or raw JSON with `speakEnglish()`.
- Enrich existing `mj usage --session` and `mj usage --parent` text and JSON with `ValuationMetadata`. Update `go/internal/cli/testdata/help/usage.txt` / `help-short/usage.txt`, `cli/api_commands_test.go`, and `l10n` catalogs.

Result and proof: `go/scripts/go-dev test ./internal/core ./internal/store ./internal/server ./internal/client ./internal/daemon ./internal/cli` passes unit tests covering provider-over-estimate precedence, known `$0` vs unknown, `$10 + unknown` outranking `$5`, tri-state subscription/usage/unknown billing, catalog-alias and requested-fallback counting, destroyed root + purged grandchild inclusion, host/clone/container project matching, and `EXPLAIN QUERY PLAN` verifying index use on `completed_at_ms`.

### Milestone 3: Shared history engine, Relay Protocol 121, and 3-tool `mj-memory` MCP (`core`, `sessionwiki`, `daemon`, `worker`, `workermcp`, `workerstaging`)

Goal: Land the Relay Protocol 121 wire types, the complete `sessionwiki` query engine (`read_session` slices + `aggregate`, `search_history` listing/filters, `query_actions` with encoded `action_id` and `.mjtd` drill-down), worker protocol gating, and 3-tool `mj-memory` MCP advertisement **together in one coherent milestone** so no sealed `HistoryQuery` variant is ever unhandled.

First, wire contract and protocol 121 in `go/internal/core/`:
- In `go/internal/core/relay.go`, add `RelayHistoryV3Protocol uint32 = 121` directly after `RelayKeepS3Protocol = 120` (`:361`), advance `RelayProtocolVersion = RelayHistoryV3Protocol`, leave `RelayMinProtocolVersion = 1`, and update `go/internal/core/relay_protocol_test.go:1275-1276` (`RelayVersionRangeCurrent` in `relay_protocol.go:47` derives automatically).
- In `go/internal/core/history.go`:
  - Extend `HistoryQuerySearchHistory` with `Project *string`, `Since *string`, `Until *string` (`omitempty`, `serde:"default"`), and mark `Query` with `serde:"default"` so omitted `query` decodes to `""` (explicit `null` still rejected by `RejectNull`). In `Validate()`: trim `Query`; when `""` (listing mode), reject `ContextMessages > 0` and reject `Role != nil` (avoiding silent no-op filters); when non-empty, enforce `<= 4096` bytes (and invalid FTS syntax must return an error, never fall back to listing); validate `Since`/`Until` via `core.ParseHistoryTimeBound` and `since <= until`.
  - Extend `HistoryQueryReadSession` with `SliceBegin *int64`, `SliceEnd *int64`, `Aggregate bool` (`omitempty`, `serde:"default"`). In `Validate()`: reject mixing `SliceBegin != nil || SliceEnd != nil` with `Start != 0 || Before != nil` or explicit non-default `Limit`; reject `Aggregate` combined with `Start != 0 || Offset != 0 || Tail || Before != nil || MaxMessageChars != nil`; reject `Offset != 0` with explicit `Tail` or on multi-message tail-anchored slices (`(SliceBegin != nil && *SliceBegin < 0 && SliceEnd == nil) || (SliceEnd != nil && *SliceEnd < 0)` unless resolved to 1 message — enforce at execution time too).
  - Add sealed variant `HistoryQueryQueryActions` with `ActionID *string`, `SessionID *string`, `SessionIDs *[]string`, `IncludeSubagents bool`, `Project *string`, `Tool *string`, `Command *string`, `Search *string`, `FailedOnly bool`, `ExitCode *int64`, `MinDurationMs *int64`, `Since *string`, `Until *string`, `SummaryOnly bool`, `IncludeInput bool`, `IncludeOutput bool`, `OutputLimit *uint64`, `Limit uint64` (default 50, max 100), and `Cursor *string`. Reuse `historyRejectNullSessionIDs` and `MergedSearchHistorySessionIDs` bounds (≤50 IDs, 1–256 bytes each). In `Validate()`: when `ActionID != nil`, reject ALL list/scope filters (`SessionID`, `SessionIDs`, `IncludeSubagents`, `Project`, `Tool`, `Command`, `Search`, `FailedOnly`, `ExitCode`, `MinDurationMs`, `Since`, `Until`, `SummaryOnly`, `Cursor`), reject `OutputLimit != nil && !IncludeOutput`, and clamp/validate `OutputLimit` in `1..262144` (default `8192`); when `ActionID == nil`, reject `IncludeInput || IncludeOutput || OutputLimit != nil`, reject `MinDurationMs != nil && *MinDurationMs < 0`, reject `IncludeSubagents` when neither `SessionID` nor `SessionIDs` is set (preventing unrestricted cross-project child scans), and reject an explicit empty `session_ids: []`.
  - Update `HistoryQueryProtocolRequirement` (`:404-420`), checking v3 (`RelayHistoryV3Protocol = 121`) **before** the v2 `dialogue`/`self` branches so v3 features never downgrade to protocol 94.

Second, implement the daemon-injected `HistoryDepsHolder` and query engine in `go/internal/sessionwiki/` and `go/internal/daemon/`:
- Define `sessionwiki.HistoryDeps` and thread-safe `sessionwiki.HistoryDepsHolder` (using `atomic.Pointer[HistoryDeps]`). In `go/internal/daemon/daemon_process_run.go:594`, construct `depsHolder` and pass `sessionwiki.NewHistoryExecutor(&depsHolder)` into `SpawnSessionManagerObserved`, then right after `state := newRuntimeState(...)` (`:613`) publish callbacks capturing `weak.Make(state)` (matching `:619-630`): `ToolDetailLoader` delegating to `sessionruntime.LoadToolCallDetailWithCheckpointFallback`, `ProjectAliases` resolving a session's accepted checkout/bundle identity from live `state`, and `UsagePricingContext` snapshotting live config, cached quota publications (`EffectiveReport`), and advertised catalogs. `store.LoadNativeAgentToolCallDetail` is called directly by `sessionwiki` (no extra callback needed), preserving `logfmt/import_boundaries_test.go:50-52`.
- Implement Python-slice paging and `aggregate` in `go/internal/sessionwiki/sessionwiki_history.go`:
  - `resolvePythonSlice(n int, begin, end *int64, defaultWindow int)` clamps signed `int64` bounds to `[0, n]` BEFORE converting to `int`. If `SliceBegin == nil && SliceEnd == nil && !Aggregate`, treat as legacy first-20 forward read (preserving continuation past 20); if `Aggregate` with nil bounds, resolve to `[0, n]`.
  - Filter `messages` by `role` first; resolve `[lo, hi)` over `matching`; include `total_messages` (unfiltered), `filtered_messages` (when `role != nil`), and `slice: {begin: lo, end: hi}` in the `jsonvalue.Object` response.
  - When `Aggregate == false`, resolve Python bounds once per initial read. For tail-anchored slices or explicit `tail=true`, fill the page from the end and return it in chronological order. Emit `earlier: {slice_begin: lo, slice_end: first, tail: true}` with the first returned position as an exclusive boundary. A split message has a separate `next: {slice_begin: hi-1, slice_end: hi, offset: nextOffset}`. Replay the serialized earlier cursor with a matching append between one-message pages and verify it stops at the filtered lower bound.
  - When `Aggregate == true`: omit `messages` and build the summary strictly over `matching[lo:hi]`:
    - `slice_scope`: `"full"` when `lo == 0 && hi == len(matching) && role == nil`, else `"partial"`.
    - `message_counts`: `{user, assistant, tool, total}`.
    - Check `HasMjToolActions` and the session's `mj_tool_actions_sessions` witness (verifying `files` row exists and matches witness for live rows, or `archived == 1` for archived rows). Intersect `mj_tool_actions` strictly with the **exact unfiltered `i` set** of `matching[lo:hi]` (never `min..max` range, so `role="dialogue"` slices correctly report 0 actions). Report `actions_coverage`: `"complete"` when witness is valid, `"partial"` or `"unavailable"` for pre-upgrade/foreign-rewritten sessions (never fabricating verified action counts from heuristic text lines).
    - Return `actions` (`total`, `errors`, `with_exit_code`, `non_zero_exit`, `total_duration_ms`, `unknown_duration`, `by_tool`) and `observations` (`tool_errors` and `slow_actions`, each capped at 5 samples carrying `{i, action_id, tool, preview, exit_code?, duration_ms?, error_snippet?}`).
    - On `"full"` slices for Mjolnir sessions owned by this daemon instance (`sessionwiki.go:1079-1084`), load `store.LoadUsageTree` with the live `UsagePricingContext` snapshot, look up the root entry by `session.SessionID == row.SessionID` (never assuming index 0!), and include `session_usage` distinguishing `root_usage` (`scope: "session_total"`) and `tree_usage` (`scope: "tree_total"`, when sub-agents exist) plus `subagent_count`.
- Upgrade `search_history` in `go/internal/sessionwiki/sessionwiki_search_history.go`:
  - Bypass BOTH the tokenizer-migration wait (`sessionwiki_history.go:45-52`) AND `ensureSearchTokenizer` (`sessionwiki_search_history.go:284-303`) when `params.Query == ""` (listing mode).
  - Parse `files.started`/`files.ended` into canonical UTC `time.Time` keys for chronological sorting (`orderKey`) and cursor encoding (never raw mixed-offset string compare).
  - Apply shared project matching (`core.NormalizeProjectPath` + live bundle/checkout aliases + bare basename match) and interval-overlap `since`/`until` filtering to BOTH search hits AND zero-hit `term_counts` diagnostics; note `time_filter_scope: "session_overlap"` in response metadata when `since`/`until` is active on text search.
  - Include `list_mode`, `project`, `since`, `until`, `caller`, and the resolved IDs of explicitly selected sessions in the cursor fingerprint. Use a listing cursor format for empty-query listing.
- Implement `query_actions` in new `go/internal/sessionwiki/sessionwiki_actions.go`:
  - Define versioned URL-safe unpadded base64url JSON `action_id` encoder/decoder (`{"v":1,"k":"m","s":...,"id":...}`, `{"v":1,"k":"n","o":...,"c":...,"id":...}`, `{"v":1,"k":"w","s":...,"i":...,"h":...}` with 12-hex SHA-256 fingerprint of `(tool_name, preview)`).
  - **List / summary mode (`action_id == nil`):** Resolve top-level sessions (checking witness freshness on `mj_tool_actions` and honoring visibility/self-exclusion/project/time rules, WITHOUT pre-eliminating parent sessions by session interval when `include_subagents` is true!). When `include_subagents` is true, walk `subagent_accounting` recursively with `UNION` deduplication, verify instance ownership, project retained operational children's `materialized_transcript_items` (`item_kind = 'tool'`) and published native sub-agents (`native_agent_transcript WHERE staging = 0`), and collect purged descendants into `omitted_purged_children` (deduplicated once per child, never inventing `i` for unindexed children). Filter every normalized action record in Go using Unicode case-folding and literal substring matching (`strings.Contains`, never SQL `LIKE`), strict action-level `started_at_ms` bounds for `since`/`until` (excluding unknown timestamps when bounded), sort by total order `(has_start DESC, started_at_ms DESC, source ASC, owner ASC, session_id ASC, stable_id ASC, msg_index ASC)`, compute `summary` once over all matched rows, and paginate with a fingerprinted cursor + `limit`. Report `detail_hint` (`"likely"` vs `"archived"` vs `"unknown"`) rather than asserting disk presence without probing.
  - **Drill-down mode (`action_id != nil`):** Decode `action_id`, re-verify session visibility, instance ownership (for managed/native store reads), child ancestry (for native sub-agents), and row fingerprint (for `"w"` IDs). Never allow an arbitrary ID to read non-action items. Load compact metadata first. For `include_input`/`include_output`: if the tool is a protected Mjolnir MCP server (`core.IsProtectedMjolnirMCPServer`), return identifier-only summary + `detail_withheld_reason: "protected_mjolnir_mcp"` instead of raw prompt/message/body payloads. Otherwise invoke `deps.ToolDetailLoader` (or `store.LoadNativeAgentToolCallDetail` for `"n"` IDs), redact JSON inputs via `core.RedactJSONValue` and rendered outputs via `core.RedactSecrets`, enforce UTF-8-safe byte truncation reserving escaping/metadata headroom so the encoded JSON response always stays safely inside `core.MaxResponseBytes` (1 MiB), and on `ToolCallDetailResultUnavailable` or archived/native rows return metadata + sanitized `detail_unavailable_reason` (never leaking host paths).
  - Always return `jsonvalue.Object` at top level so visibility notices append safely without panicking.

Third, update worker, MCP definitions, guidance, and goldens:
- In `go/internal/worker/worker_runtime_history.go:95-99`, add the `RelayHistoryV3Protocol` hint in `RequestsForProtocol`.
- In `go/internal/workermcp/memory_mcp_history.go:250-350`: update `search_history` (optional `query`, `project`, `since`, `until`, updating its follow-up example from old `start`/`limit` to `slice_begin`/`slice_end`!), update `read_session` (`session_id`, `slice_begin`, `slice_end`, `aggregate`, `role`, `offset`, `max_chars`, `max_message_chars`, `tail`, stopping advertisement of legacy `start`/`before`/`limit`), and add `query_actions`.
- Update `HistoryGuidance` in `go/internal/core/session_instructions.go:252`, update `go/internal/workermcp/memory_mcp_test.go:109`, and regenerate instruction goldens under `go/internal/worker/testdata/tests/golden/` and `go/internal/workerstaging/testdata/tests/golden/`.

Result and proof: `go/scripts/go-dev test ./internal/core ./internal/sessionwiki ./internal/sessionruntime ./internal/daemon ./internal/worker ./internal/workermcp ./internal/workerstaging ./internal/logfmt` passes full unit, protocol-gate (v94/v119/v120 vs v121), slice/right-pack/aggregate, action-ID/security/redaction/sub-agent, and golden tests.

### Milestone 4: Daemon `/api/v1/history/*` HTTP routes and `mj history` CLI (`server`, `client`, `daemon`, `cli`, `l10n`)

Goal: Expose Milestone 3's exact engine over the daemon HTTP API and add the `mj history` CLI command group.

First, in `go/internal/server/`:
- Add `HistoryQuery(ctx context.Context, query core.HistoryQuery) (any, error)` to `SubagentBackend` (`go/internal/server/server_api_subagent_backend.go:61`), implemented in `go/internal/daemon/server_runtime_api.go` by invoking the daemon's `sessionwiki.HistoryExecutor` with `callerSessionID = nil` (HTTP MUST NEVER accept a caller-session override, and executes off the request thread via `joinBlocking`).
- Register four routes BEFORE `server_api_routes.go:266` under `requireAPIAuth`:
  - `POST /history/search` — wraps body as `{"tool":"search_history","arguments":<body>}` and validates via `core.DecodeHistoryQuery` + `Validate()`.
  - `POST /history/read` — wraps body as `{"tool":"read_session","arguments":<body>}` and validates via `core.DecodeHistoryQuery` + `Validate()`.
  - `POST /history/actions` — wraps body as `{"tool":"query_actions","arguments":<body>}` (rejecting `action_id` on the collection endpoint) and validates via `core.DecodeHistoryQuery` + `Validate()`.
  - `GET /history/actions/{action_id}` — decodes query params `include_input`, `include_output`, `output_limit` into `HistoryQueryQueryActions` and validates via `Validate()`.
- Add matching methods to `go/internal/client/http_sessions.go` and `go/internal/cli/api_client.go`.

Second, in `go/internal/cli/`:
- Add a signed `int64` parser helper `storeI64` beside `storeU64` in `go/internal/cli/clapstyle.go` / `api_commands.go`.
- Create `go/internal/cli/history_commands.go` following `go/internal/cli/ec2.go:152-231` (`group(cmd, true, nil)`):
  - `mj history search [QUERY]` (`--project`, `--session` repeatable, `--role`, `--since`, `--until`, `--order`, `--limit`, `--context`, `--max-chars`, `--cursor`, `--json`).
  - `mj history read <SESSION_ID>` (`--begin` with `allowHyphenValues()` + `storeI64`, `--end` with `allowHyphenValues()` + `storeI64`, `--role`, `--tail`, `--offset`, `--max-chars`, `--max-message-chars`, `--aggregate`, `--json`).
  - `mj history summary <SESSION_ID>` (`--begin` with `allowHyphenValues()`, `--end` with `allowHyphenValues()`, `--role`, `--json`) — thin alias setting `Aggregate: true` and rendering compact human summary text (or raw JSON).
  - `mj history actions` (`--session`, `--parent`, `--project`, `--tool`, `--command`, `--search`, `--failed`, `--exit-code` with `allowHyphenValues()`, `--min-duration-ms`, `--since`, `--until`, `--summary`, `--limit`, `--cursor`, `--json`).
  - `mj history action <ACTION_ID>` (`--input`, `--output`, `--output-limit`, `--json`).
- Sanitize every human-output column via `core.SanitizeTerminalText`; call `speakEnglish()` on `--json` paths; use `l10n.T`/`l10n.F` for human output.
- Register `commandHistory` in `go/internal/cli/root.go` and dispatch in `go/internal/cli/main.go`.
- Update `go/internal/cli/testdata/root-help.golden`, `go/internal/cli/testdata/root-help-short.golden`, add `go/internal/cli/testdata/help/history*.txt` and `help-short/history*.txt` goldens, and run `go -C go/scripts/l10ncheck run . -update ../..` + fill translations (`fr`, `es`, `pt-BR`).

Result and proof: `go/scripts/go-dev test ./internal/server ./internal/client ./internal/cli` and `go -C go/scripts/l10ncheck run . ../..` pass, including tests explicitly passing `--begin -1 --end -2` as separate argv tokens!

### Milestone 5: Isolated-daemon E2E, size & query-plan measurement, standalone coexistence, and `docs/`

Goal: Verify the integrated Go binaries end-to-end in an isolated instance, measure real storage overhead and SQLite query plans, prove standalone `sessionwiki 0.34.30` coexistence, and document the new features.

First, build fresh binaries with `go/scripts/build.sh` and run an isolated smoke test (using a `trap` to guarantee `daemon stop` and temp cleanup even on assertion failure, with `MJ_DATA_DIR`, `MJ_CONFIG_DIR`, and `SESSIONWIKI_DATA` all pointing inside a temp dir):
1. Exercise `mj history search`, `mj history read --begin -1`, `mj history summary`, `mj history actions --failed`, `mj history action <id> --output --output-limit 512`, and `mj usage --project ... --top 5` across live, suspended (verifying untrimmed checkpoint fallback separately from local `.mjtd`), and destroyed/archived states.
2. Measure compact JSON, `.hel.zip`, and `index.db` sizes (including indexes) on a mixed realistic fixture vs pre-change baseline, and check `EXPLAIN QUERY PLAN` on `LoadUsageRollup` (narrow range and whole-history) and `mj_tool_actions` queries.
3. Verify standalone `sessionwiki 0.34.30` (or exact 0.34.30 SQLite contract) opening, rewriting a live native file, archiving, cache-rebuilding, and forgetting on the isolated `index.db`—proving zero errors, zero stale hits, and preserved archived `mj_tool_actions`.

Second, update `docs/src/content/docs/cli-reference.md`, `docs/src/content/docs/api-reference.md`, `docs/src/content/docs/profiles.md`, and `docs/src/content/docs/sessions.md` to document `mj history`, the 3-tool `mj-memory` MCP surface, and `mj usage` rollups + valuation assumptions.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/5216bc8ff9596be2ba1de36e98f51367`). Package paths passed to `go/scripts/go-dev` are relative to `go/`.

Milestone 1 validation:

    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/sessionruntime ./internal/store ./internal/brokksessionwiki ./internal/sessionwiki ./internal/logfmt

Milestone 2 validation:

    go/scripts/go-dev test ./internal/core ./internal/wiretypes ./internal/store ./internal/server ./internal/client ./internal/daemon ./internal/cli

Milestone 3 validation:

    go/scripts/go-dev test ./internal/core ./internal/sessionwiki ./internal/sessionruntime ./internal/daemon ./internal/worker ./internal/workermcp ./internal/workerstaging ./internal/logfmt

Milestone 4 validation (including l10n & help goldens):

    go -C go/scripts/l10ncheck run . -update ../..
    go/scripts/go-dev test ./internal/server ./internal/client ./internal/cli
    go -C go/scripts/l10ncheck run . ../..

Milestone 5 build, full targeted checks, and isolated smoke test:

    go/scripts/build.sh
    go/scripts/go-dev vet ./...
    go/scripts/go-dev test ./internal/core ./internal/transcript ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store ./internal/worker ./internal/workermcp ./internal/workerstaging ./internal/sessionruntime ./internal/server ./internal/client ./internal/daemon ./internal/cli ./internal/logfmt

Isolated smoke harness (always clean up on exit; never touch host `~/.local/share/sessionwiki/index.db`):

    TMP=$(mktemp -d)
    trap 'MJ_DATA_DIR="$TMP/data" MJ_CONFIG_DIR="$TMP/config" SESSIONWIKI_DATA="$TMP/wiki" go/bin/mj --instance history-smoke daemon stop >/dev/null 2>&1 || true; rm -rf "$TMP"' EXIT
    export MJ_DATA_DIR="$TMP/data"
    export MJ_CONFIG_DIR="$TMP/config"
    export SESSIONWIKI_DATA="$TMP/wiki"
    go/bin/mj --instance history-smoke daemon start
    sqlite3 "$SESSIONWIKI_DATA/index.db" "PRAGMA user_version; SELECT value FROM meta WHERE key='durable_version'; SELECT count(*) FROM mj_tool_actions;"

Expected SQLite version check on the isolated index after syncing at least one session with tool calls:

    10
    2
    <positive integer>

## Validation and Acceptance

Acceptance is defined by observable behavior, not compilation alone:

1. **Forever metadata, frozen duration, and size verification:** Tests prove `CompactToolCallForRetention` shrinks large settled tool rows while preserving `exit_code`, `signal`, frozen `duration_ms` (including `0` distinct from `nil`), and redacted ≤256-rune `command_preview`; whole-call replay, partial title update, and `.mjtd` hydration preserve frozen duration on the same stable item; Kimi placeholder adoption never copies placeholder duration onto an existing real tool; same-second settle-then-destroy captures the settled action in `mj_tool_actions`; and mixed-fixture size measurement records exact byte deltas against HEAD.
2. **Incremental sync & standalone `sessionwiki 0.34.30` coexistence:** `sessionwiki/sessionwiki_resume_test.go` proves identical ordered `mj_tool_actions` between resumed incremental sync (`KeptMessages > 0`) and full sync across kept calls, intervening dialogue, unchanged FTS summary with changed exit/duration, shorter/empty rewrite, and context reset. Coexistence tests prove `PRAGMA user_version == 10`, `meta.durable_version == 2`, unchanged 2/3-tuple `archive.transcript`, preserved archived `mj_tool_actions` across cache rebuild/`rehydrateArchive`, witness detection when a foreign writer rewrites a live session, and cleanup on `Forget`/`foldMovedCopy`/prune.
3. **Unified valuation & `mj usage` rollup:** Tests prove `mj usage --project <dir> --top 5` ranks sessions by known whole-turn ticks (`provider + estimated`, with `$10 + unknown` outranking `$5`, known `$0` distinct from unknown, and `unknown_cost_sessions` counted separately), matches `mj usage --parent` on unfiltered trees, includes destroyed-but-retained roots and purged grandchildren, classifies billing tri-state via `wiretypes.ProfileQuotaBillingFor` without mislabeling unknown profiles as API-paid, counts catalog-alias repricing and requested-model fallback only when actually used for an estimate, and populates `ValuationMetadata` on `UsagePage`, `UsageSummary`, `UsageTree`, and `UsageRollupReport`.
4. **Python-sliced `read_session`, filtered/listing `search_history`, and `query_actions`:** Tests prove `(-1, null)` and `(-1, null, role="dialogue")` work even after 20 trailing tool calls; tail-anchored overflow packs from the right and emits valid `earlier`/`next` cursors; `offset > 0` is rejected on multi-message right-packed slices; `aggregate: true` intersects actions strictly with selected message indices, reports `actions_coverage`, and separates `root_usage` from `tree_usage` on full slices; legacy `start`/`tail`/`before`/`limit` calls from protocol-94 workers still succeed; `search_history` listing bypasses tokenizer migration/check, normalizes UTC sort/cursor keys, and matches host/clone/container/Windows project paths without merging unrelated bundles; `query_actions` rejects malformed/stale encoded `action_id`s, withholds raw payloads for protected Mjolnir MCP calls (`mj-agents`, `mj-review`, `mj-memory`, `mj-util`), merges live managed children + published `staging=0` native sub-agents + `omitted_purged_children` in one deterministic order, stays within 1 MiB encoded JSON, and reports structured `detail_unavailable_reason` once archived.
5. **CLI, protocol, boundary, and localization gates:** Tests prove `--begin -1 --end -2` work as separate argv tokens, `--after-seq`/`--limit` are refused in `mj usage` rollup mode, HTTP `/api/v1/history/*` never accepts a caller-session override, and `relay_protocol_test.go`, `worker_runtime_history_test.go`, `memory_mcp_test.go`, `import_boundaries_test.go`, `cli/golden_test.go`, `cli/help_language_test.go`, and `l10ncheck` all pass.

## Idempotence and Recovery

All schema and data additions are additive and safe to repeat. Optional `omitempty` fields on `core.ToolCallPresentation` require no `mj.sqlite3` migration and remain compatible with existing `.hel.zip` checkpoints. `mj_tool_actions` and `mj_tool_actions_sessions` are created idempotently via `CREATE TABLE IF NOT EXISTS` on writer open without advancing `PRAGMA user_version` (`10`) or `meta.durable_version` (`2`) and without triggering a whole-index `VACUUM INTO`. Read-only opens probe table existence and degrade gracefully on pre-upgrade indexes. All history and usage endpoints are read-only and never mutate session records, checkpoints, or `.mjtd` files.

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
      "actions_coverage": "complete",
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
            {"i": 41, "action_id": "eyJ2IjoxLCJrIjoibSIsInMiOiI1MjE2YmM4ZiIsImlkIjoidG9vbDpjYWxsXzE5In0", "tool": "bash", "exit_code": 1, "duration_ms": 4210, "preview": "go/scripts/go-dev test ./internal/worker", "error_snippet": "FAIL ..."}
          ]
        }
      ],
      "session_usage": {
        "root_usage": {"scope": "session_total", "turn_cost_usd_ticks": 1840000000},
        "tree_usage": {"scope": "tree_total", "subagent_count": 3, "turn_cost_usd_ticks": 4125000000},
        "valuation": {
          "pricing_schedule": "base_2026-10-14_with_additions",
          "pricing_basis": "api_list_rates",
          "assumptions": {"subscription_api_equivalent_turns": 12, "subscription_profiles": ["claude-max"]}
        }
      }
    }

Expected compact text shape of `mj usage --project /home/jonathan/Projects/mjolnir --since 7d --top 5`:

    mjolnir — 14 sessions (2 destroyed/archived)
    Known turn spend (API list baseline 2026-10-14 + later model additions): $18.42 USD ($0.31 provider, $18.11 estimated) [lower bound]
    Coverage: 196/204 turns priced (4 missing usage, 4 missing cost)
    Assumptions: 142 estimated turns on subscription profile(s) claude-max, codex-pro priced at API list rates (not subscription spend); 6 turns priced via catalog alias; 8 turns with unknown profile billing.

    Most expensive sessions
      ESTIMATE  SESSION   COVERAGE  TITLE
        $6.14   a1b2c3d4  full      Port sessionwiki index tests
        $4.02   e5f6a7b8  partial   Fix Windows worker staging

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

    const RelayHistoryV3Protocol uint32 = 121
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

In `go/internal/sessionwiki/sessionwiki_history.go`, define daemon-injected dependencies via a published atomic holder (never capturing uninitialized runtime pointers or stale startup config, and keeping `sessionruntime` free of `sessionwiki` imports):

    type HistoryDeps struct {
        ToolDetailLoader    func(ctx context.Context, sessionID, stableID string) (core.ToolCallDetailResult, error)
        ProjectAliases      func(projectQuery string) []string
        SessionProjectMatch func(sessionID, storedProject, projectQuery string) bool
        UsagePricing        func() store.UsagePricingContext
    }

    type HistoryDepsHolder struct { /* atomic.Pointer[HistoryDeps] */ }

    func NewHistoryExecutor(holder *HistoryDepsHolder) func(ctx context.Context, request core.HistoryRequest, callerSessionID *string) core.HistoryResult

In `go/internal/core/usage_pricing.go` and `go/internal/store/database_usage_rollup.go`:

    const PricingScheduleBaseline = "2026-10-14"
    const PricingScheduleLabel = "base_2026-10-14_with_additions"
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
        BillingUnknownTurns            uint64   `json:"billing_unknown_turns,omitempty"`
        CatalogAliasRepricedTurns      uint64   `json:"catalog_alias_repriced_turns,omitempty"`
        RequestedModelFallbackTurns    uint64   `json:"requested_model_fallback_turns,omitempty"`
    }

    type ValuationMetadata struct {
        PricingSchedule string                    `json:"pricing_schedule"`
        PricingBasis    string                    `json:"pricing_basis"`
        Exclusions      []string                  `json:"exclusions"`
        CostSources     UsageCostSources          `json:"cost_sources"`
        Assumptions     UsageValuationAssumptions `json:"assumptions"`
    }

    type UsageRollupQuery struct {
        Project    *string    `json:"project,omitempty"`
        Workspace  *string    `json:"workspace,omitempty"`
        Provider   *string    `json:"provider,omitempty"`
        Profile    *string    `json:"profile,omitempty"`
        Since      *string    `json:"since,omitempty"`
        Until      *string    `json:"until,omitempty"`
        SinceTime  *time.Time `json:"-"`
        UntilTime  *time.Time `json:"-"`
        Top        int        `json:"top"`
        ActiveOnly bool       `json:"active_only,omitempty"`
        Details    bool       `json:"details,omitempty"`
    }

    type UsageRollupSession struct {
        SessionID                 string                       `json:"session_id"`
        Title                     string                       `json:"title"`
        State                     *SessionState                `json:"state,omitempty"`
        OperationalSessionPresent bool                         `json:"operational_session_present"`
        Project                   *string                      `json:"project,omitempty"`
        WorkspaceID               *string                      `json:"workspace_id,omitempty"`
        WorkspaceName             *string                      `json:"workspace_name,omitempty"`
        SubagentCount             uint64                       `json:"subagent_count"`
        Totals                    map[string]UsageCounterTotal `json:"totals"`
        Coverage                  UsageCoverage                `json:"coverage"`
        TurnCostUsdTicks          uint64                       `json:"turn_cost_usd_ticks"`
        HasKnownCost              bool                         `json:"has_known_cost"`
        IsLowerBound              bool                         `json:"is_lower_bound"`
        Valuation                 ValuationMetadata            `json:"valuation"`
    }

    type UsageRollupModel struct {
        Model             *string                      `json:"model"`
        Effort            *string                      `json:"effort,omitempty"`
        UnsplitProvider   bool                         `json:"unsplit_provider,omitempty"`
        Totals            map[string]UsageCounterTotal `json:"totals"`
        ProviderUsdTicks  uint64                       `json:"provider_usd_ticks,omitempty"`
        EstimatedUsdTicks uint64                       `json:"estimated_usd_ticks,omitempty"`
        TurnCostUsdTicks  uint64                       `json:"turn_cost_usd_ticks"`
        PricedTurns       uint64                       `json:"priced_turns"`
    }

    type UsageRollupReport struct {
        Query                  UsageRollupQuery             `json:"query"`
        SessionCount           uint64                       `json:"session_count"`
        DestroyedSessionCount  uint64                       `json:"destroyed_session_count"`
        UnknownCostSessions    uint64                       `json:"unknown_cost_sessions"`
        UnresolvedProjectRoots uint64                       `json:"unresolved_project_roots,omitempty"`
        WikiUnavailable        bool                         `json:"wiki_unavailable,omitempty"`
        Totals                 map[string]UsageCounterTotal `json:"totals"`
        Coverage               UsageCoverage                `json:"coverage"`
        TurnCostUsdTicks       uint64                       `json:"turn_cost_usd_ticks"`
        HasKnownCost           bool                         `json:"has_known_cost"`
        IsLowerBound           bool                         `json:"is_lower_bound"`
        Valuation              ValuationMetadata            `json:"valuation"`
        Sessions               []UsageRollupSession         `json:"sessions"`
        ByModel                []UsageRollupModel           `json:"by_model"`
    }

    type UsagePricingContext struct {
        Catalogs       *core.ModelCatalogs
        ProfileBilling map[string]wiretypes.QuotaBilling
    }

    type WikiRootMeta struct {
        Title   string
        Project string
    }

    func LoadUsageRollup(
        ctx context.Context,
        query core.UsageRollupQuery,
        pricing UsagePricingContext,
        profileProviders map[string]string,
        projectMatches func(sessionID, projectDir, bundleID string) bool,
        wikiMeta map[string]WikiRootMeta,
    ) (*core.UsageRollupReport, error)

Daemon HTTP endpoints under `/api/v1` (`requireAPIAuth`, registered before `go/internal/server/server_api_routes.go:266` on `SubagentBackend`):

    POST /api/v1/history/search
    POST /api/v1/history/read
    POST /api/v1/history/actions
    GET  /api/v1/history/actions/{action_id}
    GET  /api/v1/usage/rollup

New CLI subcommands under `mj history` (`go/internal/cli/history_commands.go`) and extended `mj usage` (`go/internal/cli/api_commands.go`):

    mj history search [QUERY] [--project DIR] [--session ID...] [--role ROLE] [--since TS] [--until TS] [--order newest|oldest] [--limit N] [--context N] [--max-chars N] [--cursor C] [--json]
    mj history read <SESSION_ID> [--begin N] [--end N] [--role ROLE] [--tail | --offset N] [--max-chars N] [--max-message-chars N] [--aggregate] [--json]
    mj history summary <SESSION_ID> [--begin N] [--end N] [--role ROLE] [--json]
    mj history actions [--session ID] [--parent ID] [--project DIR] [--tool NAME] [--command CMD] [--search TEXT] [--failed] [--exit-code N] [--min-duration-ms N] [--since TS] [--until TS] [--summary] [--limit N] [--cursor C] [--json]
    mj history action <ACTION_ID> [--input] [--output] [--output-limit BYTES] [--json]
    mj usage [--session ID | --parent ID | --project DIR] [--workspace NAME] [--provider NAME] [--profile NAME] [--since TS] [--until TS] [--top N] [--active-only] [--details] [--after-seq N] [--limit N] [--json]

## Plan Revision History

- 2026-12-14 (post-oracle review `d33eda41`): Revised plan before implementation to incorporate all verified oracle findings: switched `tool_actions` from `meta.durable_version = 3` to Mjolnir-namespaced `mj_tool_actions` + `mj_tool_actions_sessions` witness (keeping `user_version = 10` and `durable_version = 2` untouched, avoiding upstream collision and full-index `VACUUM INTO`); fixed incremental sync deletion boundary to `msg_index >= session.KeptMessages` and added lifecycle cleanup across `foldMovedCopy`/`Forget`/prune plus pre-destroy forced capture; preserved frozen `DurationMs` across whole-call replay, partial updates, and `.mjtd` hydration while protecting Kimi placeholder adoption; moved pure secret redaction and protected-MCP allowlist to `core` to prevent import cycles and protect `mj-agents`/`mj-review`/`mj-memory`/`mj-util` payloads on drill-down; switched `action_id` to a versioned URL-safe base64url JSON tuple; fixed `ToolCallDetailResult` interface signature, `SubagentBackend` name, `HistoryDepsHolder` published via `weak.Make(state)`, `UsagePage` valuation propagation, tri-state `ProfileQuotaBillingFor` billing, non-poisoned lower-bound cost sorting, `allowHyphenValues()` signed CLI flags, and milestone ordering (reordering M2 usage ahead of M3 engine+wire+MCP so no milestone leaves an unhandled sealed `HistoryQuery` variant).
