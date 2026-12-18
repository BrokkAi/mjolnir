# Track tool output when it is saved

## Purpose / Big Picture

A long session should finish a turn without searching its entire conversation for large tool results. Other sessions should be able to save drafts and read receipts while output is compressed. Opening a tool should still show its original output after a restart, including while older data is being processed.

This living ExecPlan follows `.agents/PLANS.md`. This is plan 2 of 3. The designated reviewer and user approved the redesign before implementation.

## Progress

- [x] (2026-12-18 15:17Z) Traced the production paths and measured the query on four long transcripts.
- [x] (2026-12-18 15:49Z) The reviewer approved the original proposal to move the scan off the writer.
- [x] (2026-12-18 16:06Z) Revised the design at the user's request to eliminate repeated scans.
- [x] (2026-12-18 16:12Z) Received designated approval with minor revisions and incorporated the trigger guards, sparse progress writes and removal-only batches.
- [x] (2026-12-18 16:15Z) User approved tracking and a one-time background pass.
- [x] (2026-12-18 16:18Z) Measured the old writer and added transactional tracking.
- [x] (2026-12-18 16:24Z) Switched consumers and verified migration, interruption, late changes, competing claims and restart. Compared alternating builds on the same host.
- [x] (2026-12-18 16:26Z) Initial code review, focused race tests and module lint passed. Updated the separate revision 43 upgrade fixture, then reran the upgrade and handoff tests successfully.
- [x] (2026-12-18) The fixture update passed review and the full store suite passed. Published 718670addf and 0f928aa0df on master through 8f0419f5ce.

## Surprises & Discoveries

Seven slow spill_tool_details jobs occupied the single database writer for 45.514 seconds during a slow dashboard launch. That includes compatibility checks and publication. We have no phase timings for that incident. A later read-only replay of candidate predicates and ordering returning sizes took 9.61, 7.08, 1.59 and 5.45 seconds on first observation. Repeats varied with cache state and load. A 20,809-row session returned six candidates totaling 38,095 bytes. SQLite used the position index but still had to read eligibility fields stored after large JSON bodies. Switching to byte length alone still took 8.58 seconds in that session.

The old search exists for storage maintenance. Expanding a tool already reads by session and stable item ID. The dashboard has no need to find outputs to compress. The old idle path waits after every nonempty event page that leaves the session idle, even if there is nothing to do. Background recovery also searches after daemon startup. Issue #2102 recorded 2,614 slow spill jobs in 48 hours. Median time for those slow jobs was 548 milliseconds and the 95th percentile was 2,983 milliseconds.

## Decision Log

On 2026-12-18 the user chose tracking at save time. Moving just the scan to a reader left idle sessions waiting and pinned a database snapshot. Keep the earlier review's split between CPU work and the serialized file append. The writer already owns file deletion and must sync the original bytes before publishing a reference.

On 2026-12-18 the author chose SQLite triggers for tracking. They run in the same transaction even on writes from a compatible older daemon. A unique, never reused pending row number identifies the exact saved version. This avoids comparing large bodies again on the writer. Both timestamps and event ordinals can be equal across changes. A plain item key can be reused after deletion.

On 2026-12-18 the author retained the reviewer's recommendation to interpret the 4 KiB floor in bytes. Some multibyte results qualify sooner. Keep original data readable throughout. Use an incremental scan once for old data because building a filtered index over existing bodies would block upgrade.

On 2026-12-18 the author accepted three review changes. Guard triggers to avoid probing the pending table on streaming updates. Save progress periodically over empty pages because one page can span many short sessions. Distinguish an empty selection from a batch that only removes work. The latter still needs a transaction.

## Outcomes & Retrospective

Issue #2102 covers several slow operations. This work targets tool output. Five alternating runs of five iterations each on temporary databases compared the implementation with 0d4d923eec. Times below are medians of per-run means in milliseconds. The receipt starts as tool processing begins. The writer measure covers the spill callback through its reply. Each sample also saved the new outputs and one 64 KiB streaming update before timing the spill.

    History  Outputs   Idle total       Writer         Receipt        Save
    100          0     0.32 → 0.70      0.24 → 0       0.65 → 0.89    0.56 → 0.65
    20,809       0    13.68 → 0.77     13.52 → 0      14.28 → 0.97    0.71 → 0.76
    20,809       6    49.68 → 40.53    49.22 → 1.47   49.98 → 1.57    9.30 → 9.60
    100         64   347.14 → 353.19  345.97 → 9.52  171.96 → 1.83   86.12 → 93.92

The long empty case no longer submits work. Small histories have reader overhead, especially the first pooled connection. Tracking adds save work. The session still waits for its own output processing, which dominates the dense case. These are synthetic timings. They cannot establish how many seconds the incident would have saved.

In a separate ten-iteration timing run on the six-output fixture, the old selection averaged 15.95 ms and preparing summaries 31.81 ms. The new reader averaged 2.44 ms and preparation including compression 38.75 ms. On the writer, claims averaged 0.39 ms, append 0.05 ms, sync 0.002 ms, SQL updates 1.14 ms, commit 0.08 ms and publication 0.007 ms. Compatibility checks averaged 0.29 ms. Temporary storage sync costs can differ substantially from the live host. Instrumentation used Go test overlays kept outside the source tree.

Three recovery runs on 20,809 unrelated rows took 51–55 ms each, with 651 pages and 21 progress writes per run. A page read averaged 71 microseconds and peaked at 1.10 ms. Rechecking after completion took 44–78 microseconds. The separate CLI fixture in `go/cmd/mj/daemon_upgrade_test.go` also needed to drop both triggers and tables before removing columns to reproduce revision 43.

## Context and Orientation

The daemon is the background service. It serializes changes in `go/internal/store/database_writer.go`. In `go/internal/store/database_materialized.go` a projection is the transcript reconstructed from worker events. A generation identifies a version of that history. The frontier is the last applied event number. The session manager in `go/internal/sessionruntime/session_manager_standalone.go` calls SpillAndTrimSettledToolsVersioned when idle. A spill keeps a summary and points to the compressed, checksummed original in `tool-details/<session>.mjtd`. LoadToolCallDetailFrom reads either representation.

In `go/internal/store/database_state_io.go`, upsertTranscriptItem saves an item and clears any previous detail reference. Full replacements delete and reinsert rows except preserved summaries. ProjectionPage also supports remove followed by upsert of the same ID. The spill itself writes the summary and reference. These operations must all leave correct pending work, including on rollback.

## Plan of Work

### Milestone 1. Measure the current costs

In `go/internal/store/database_tool_details_bench_test.go` benchmark temporary stores with short and long histories, zero and six eligible items, multiple full batches, outputs over 64 KiB and bodies that cannot shrink. Measure repeated idle calls, competing draft or receipt writes, ingestion of streaming and settled items, and recovery. Separate read time, compression, append and sync, SQL, commit and publication in test measurements. Run the benchmark command below before changing production code. Keep the same fixtures and build flags for comparison.

### Milestone 2. Track saved versions

Advance schemaVersion in `go/internal/store/database.go` and append a forward migration in `go/internal/store/database_schema.go`. In one transaction create a narrow STRICT table tool_detail_pending with pending_id INTEGER PRIMARY KEY AUTOINCREMENT, a unique (session_id, stable_id) referencing materialized_transcript_items with ON DELETE CASCADE, and position, update_ordinal and item_kind. Index (session_id, position, stable_id) for ordered reads. Store no output bytes. Create tool_detail_backfill with singleton INTEGER PRIMARY KEY CHECK(singleton = 1) and the next (session_id, stable_id) to examine. Seed it from the last key by descending primary key order with LIMIT 1. An empty store has no row. The cursor is a sort boundary and survives deletion of that item. No body reads, transcript index builds or rewrites at upgrade.

Use guarded AFTER INSERT and AFTER UPDATE triggers on materialized_transcript_items. Generate a shared SQL predicate for the triggers and historical scan, freezing its meaning for this revision. A possible candidate has settled = 1, detail_offset IS NULL and item_kind in ('tool', 'terminal_output'). It qualifies if also octet_length(body_json) > 4096. The insert trigger runs only WHEN the new row qualifies. The update trigger runs only WHEN the old row was a possible candidate (no old size check) or the new row qualifies. Delete the old key on that path and insert the new key only if it qualifies. This keeps pending table lookups off ongoing streams while covering every previously pending row. Measure the cost of accessing the old metadata on large streaming updates. Every qualifying save gets a new number. A spill, removal, change to a small or unfinished item, replacement or purge retires the old entry automatically. Match the normal migration ledger and user_version updates. Classify as compatible because older writes also execute the triggers and the stored representations are unchanged. Verify this against earlier supported writes, including spill and foreign key deletion, in `go/internal/store/database_schema_test.go`. At the current compatibility floor (historyStoreRevision, commit f7414c7549), the writer uses the same SQLite library and foreign key enforcement. Test its insert, update, spill and delete statements plus a migration interrupted before the ledger update. Teach restorePre153TranscriptLayout and stampSchemaVersion to remove the new triggers and tables before rewinding the schema. Check fresh and upgraded schemas agree and the cursor initialization uses only the existing key index. Run schema tests below.

### Milestone 3. Consume pending work

Replace the candidate search in submitToolDetailBatch and spillToolDetailBatch in `go/internal/store/database_materialized.go`. Use openReadSnapshot for both daemon and explicit-path reads. Its read-only connection starts a deferred transaction. Check generation even on an empty batch. Select pending keys in (position, stable_id) order for one session, within both position and update_ordinal bounds and after the existing ToolDetailCursor. Preserve 32 eligible items plus a lookahead key. Use the existing partial unsettled index for open tools. An unfinished fallback terminal can still be matched to a provider tool by its raw output, so defer the entire session. Other unfinished tools defer only standalone terminal output. Leave deferred keys pending. Fetch only selected bodies by primary key on that same snapshot. End the snapshot before decoding, trimming, marshaling and preparing compressed frames with the encoding extracted from AppendToolDetailsBatch in `go/internal/store/database_tool_details.go`. Skip writer submission only when zero pending rows are selected or the fallback defers the whole session. Even a batch consisting entirely of bodies that must stay inline needs a writer job to retire their pending numbers.

Keep the last examined cursor and Remaining behavior even when nothing shrinks. Pass each pending number and its prepared result to one immediate transaction on the existing writer. Repeat generation and unsettled checks. For a stale versioned session return ProjectionSupersededError, preserving existing missing-session errors. For maintenance, a missing or changed generation ends that session cleanly. A new fallback stops with no continuation. Leave newly deferred terminal keys untouched. For each remaining entry delete by pending_id. Only a successful deletion authorizes processing. Any update, earlier consumer or delete and reinsert will have retired that number. The transaction excludes further changes. No extra body comparison, lock or durable in-progress state is needed.

If every prepared number was stale or newly deferred, return with no file access or empty commit. For unchanged legacy summaries, undecodable bodies and items that cannot shrink, commit just the removal and keep the inline data. A batch of removals alone never opens the detail file. Report unreadable data with session and item ID. A new qualifying save requeues it. For shrinking entries append and sync only the accepted frames before updating the source rows by primary key. Require one updated row per frame. Commit before returning counts or replacements to the session manager. On errors roll back the whole batch including removals. Preserve file cleanup, actor reconciliation, unavailable-writer errors and the same commit path for explicit databases. Run spill and concurrency tests below.

### Milestone 4. Process older stores once

Add IndexToolDetailsPage and ToolDetailBackfillCursor in `go/internal/store/database_tool_backfill.go`. Keep the existing supervised backfillToolDetails task in `go/internal/daemon/daemon_process.go` after startup recovery. First resume from tool_detail_backfill if present. On a reader walk the transcript primary key backwards, starting at or below the saved key. Read at most retentionBatchItems rows plus one lookahead per snapshot, computing eligibility alongside each key. Apply the limit to all source rows so sparse histories cannot force an unbounded read. Close the snapshot and check for shutdown and handoff between pages. Use the first unexamined key for the next page. Inserts and replacements on either side of that boundary are already tracked.

For pages with matches, recheck only those keys against current eligibility on the writer using INSERT ... SELECT by primary key with ON CONFLICT(session_id, stable_id) DO NOTHING. Never replace a live pending number during backfill. In that same transaction advance the existing cursor with UPDATE WHERE singleton = 1 or delete it at end of input. Only the migration creates the singleton. Carry the next key locally between writes. Persist on matches, completion, or after retentionBatchItems consecutive empty pages. At the current 32 rows per page, that saves progress every 1,024 unmatched rows, even across sessions. On 20,809 rows with no matches this gives 21 progress commits instead of 651. Verify the trade-off between replay on interruption and writer cost with the sparse benchmark. An inline body that could not shrink and was saved during this scan may be checked once more by the legacy pass. Spilled bodies are excluded. A scan error leaves durable progress intact, reports the error and still permits processing existing pending work.

Then run the existing per-session maintenance loop. Replace NextToolDetailBackfillSession's transcript search with a seek to the next distinct pending session after the previous ID and a keyed lookup of its applied event number. Advance past deferred sessions. Use the same consumer as the idle path, including after an interrupted append. Once the singleton is gone, every later startup checks only pending work. Finishing a turn never waits for the legacy walk. Historical output remains available inline until the consumer actually commits. Run upgrade, restart and concurrent write tests and compare results with milestone 1.

## Concrete Steps

After approval run from the repository root, outside the restricted sandbox for Go tests. Use test-owned temporary store paths and isolated daemon instances. The expected results are passing packages and no lint findings.

    go/scripts/go-dev test ./internal/store -run 'Schema|Migration|Spill|Compaction|ToolDetail|ToolCallDetail|Unsettled'
    go/scripts/go-dev test ./internal/sessionruntime ./internal/daemon -run 'Spill|ToolDetail|ToolCallDetail|Backfill'
    go/scripts/go-dev test ./internal/store
    go/scripts/go-dev test ./cmd/mj -run 'Upgrade|Handoff'
    (cd go && go test ./internal/store -run '^$' -bench ToolDetailBatch -benchtime=5x -benchmem -count 5)
    (cd go && go test -race ./internal/store ./internal/sessionruntime -run 'Spill|ToolDetail|ToolCallDetail|Compaction|Unsettled')
    (cd go && golangci-lint run ./...)

## Validation and Acceptance

Use real SQLite fixtures and query plans to prove empty and sparse turns seek pending keys and fetch no unrelated bodies. Compare idle wait, writer occupancy, competing writes and any added ingestion cost at different history lengths. Measure the one-time background pass, including writer job count and snapshot duration. Hold preparation open and complete a competing write. After processing, another idle call and a daemon restart with no new work must neither rescan history nor submit a spill job. Report remaining sync and commit costs.

Start with an older fixture containing large inline results, prior spills and multibyte text. Interrupt and resume the scan with concurrent updates and deletion on both sides of its cursor. Verify expansion during and after recovery. Exercise identical timestamps and ordinals with different bodies, delete and reinsert, rollback, deferred terminal claims, history replacement, purge, duplicate consumers, nonshrinking first pages, corrupt frames and shutdown. Only the winning version may be appended. Read it back after restart through the existing detail loader. The old full-scan benchmark and pending-key plan checks should distinguish the original behavior from the result.

## Idempotence and Recovery

A failed append or commit leaves the original inline row and pending entry. Unreachable file bytes after rollback are possible as today. Retry on the next idle pass or restart. The cursor and pending rows survive shutdown. Test all migrations against disposable stores and never upgrade the live database as part of this work.

## Artifacts and Notes

The incident was logged at 15:00:26 through 15:01:34 UTC on 2026-12-18. Keep benchmark output under `$MJ_KEEP_DIR` and summarize it here. Keep live transcript content out of fixtures.

## Interfaces and Dependencies

Keep public spill signatures, ToolDetailCursor, spilledToolBatch semantics, the file format and the detail reader. Add a store function for the bounded legacy pass used by backfillToolDetails. Keep its continuation local to that task between persisted boundaries. The private prepared batch contains the observed projection generation, continuation, pending numbers, source item metadata, optional summaries and encoded frames. Use existing SQLite and compression dependencies. No new service, package or worker protocol.

Revision of 2026-12-18 by the author. Replaced the repeated search with pending IDs maintained during writes and a one-time incremental background pass at the user's request. The designated reviewer approved the design with three minor revisions, incorporated above. The approved implementation uses the same read-only snapshot helper for daemon and explicit-path callers. The benchmark lives in a separate test file beside the store tests. Added measured outcomes and the CLI upgrade fixture correction after validation.

Revision of 2026-12-18 after delivery. Recorded completed validation and the published commits.
