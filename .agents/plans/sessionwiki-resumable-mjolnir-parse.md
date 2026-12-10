# Index live Mjolnir sessions from where the last committed index left off

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md` (repository root), and must be maintained in accordance with it.


## Purpose / Big Picture

The Mjolnir daemon keeps a full-text search index of past and live sessions, called SessionWiki. Every indexing pass re-reads, decodes and re-projects the whole stored transcript of every live session that changed since the last pass, even when the change was one new message at the end. On a busy machine (about 16,000 sessions, a few thousand live), a CPU profile of the daemon showed this sync at about 19% of the daemon's CPU in steady state, about 0.8 of a core continuously. Of that, about 14.5 points were reading and decoding transcript items and projecting them into index messages, and about 4.5 points were writing the index.

After this change, a pass over a live Mjolnir session that only grew at its end reads the bodies of the new and still-changing items only, and keeps the index rows it already wrote for the rest. The search results are the same as before: an index built pass by pass must hold exactly the rows an index built from scratch holds. You can see it working by running the new tests described under Validation, which build the same session both ways and compare the stored rows, and by the parent agent profiling the installed daemon afterwards (the sync should fall from about 19% to a few percent).


## Progress

- [x] (2026-12-09) Milestone 1: the indexer owns a committed resume cursor per indexed key, and an optional adapter interface receives it (`go/internal/brokksessionwiki`: `files.resume`, `ResumableAdapter`, `Session.KeptMessages`, `indexOne`, `storedPrefix`, `committedResume`).
- [x] (2026-12-09) Milestone 2: the Mjolnir adapter resumes live sessions from the cursor (`go/internal/sessionwiki/sessionwiki_resume.go`, `store.LoadMaterializedTranscriptTailFrom`).
- [x] (2026-12-09) Milestone 3: tests that prove resumed indexing equals full indexing, and that a failed batch cannot leave a cursor that disagrees with the stored rows (`TestAResumedIndexEqualsAnIndexBuiltFromScratch`, `TestAFailedBatchLeavesNoResumeCursorForTheNextPass`, `TestSwitchingToolOutputModeDropsResumeCursors`, `TestIndexOneStoresTheCursorWithTheRowsAndClearsOtherPathsOfTheSession`).
- [x] (2026-12-09) Commit and push to origin/master (not installed).


## Surprises & Discoveries

- Observation: the change token for live Mjolnir sessions has one-second resolution, so a change written in the same second as the pass that indexed the session is not seen until the session changes again.
  Evidence: `liveTokens` in `go/internal/sessionwiki/sessionwiki.go` stores `value / 1000` of a millisecond watermark, and `needsParse` in `go/internal/brokksessionwiki/index_shared_store.go` skips a key whose stored token equals the new one. This plan does not fix it (see Decision Log); it is recorded so the parent can file it.


- Observation: retention compaction does change the indexed text, in full tool-output mode. A settled tool's `full_text` is the tool output; compaction replaces the stored body with a trimmed one that has no output, so an index built from scratch afterwards holds `full_text` NULL while a kept row still holds the old output. In summary mode (the default) the text is the same before and after.
  Evidence: the equivalence test in `full` mode failed at the compaction step before the digest covered compaction ("tool | ... | <9600 bytes compiling cr>" kept versus "<null>" from scratch). The plan's assumption in the Decision Log below was wrong for full mode, and the fallback the plan named was applied.

- Observation: a test that saves the whole projection again after compaction silently undoes the compaction, because the save upserts every item from the in-memory copy. The live projector replaces its in-memory items with the compacted ones; the test does the same (it copies `SpilledToolBody.Body` into its items before saving).
  Evidence: with the old items, the scratch index still showed the full output after "spilled 1".

- Observation: retention compaction runs when a relay page commits with the session idle (`go/internal/sessionruntime/session_manager_standalone.go`, `SpillAndTrimSettledToolsVersioned`), so about once per turn per session. With the digest covering compaction, that turn's next index pass is a full parse, and every other pass during the turn resumes. The compaction-induced full parse is wasted in summary mode, where the text does not change; the adapter cannot tell the mode (the indexer owns it), and one extra full parse per turn is small next to one per pass.

- Observation: the audit of every writer of `files` and `messages` found these paths, each either rewriting the `files` row with no cursor or leaving rows and cursor consistent. `indexOne` is the only writer of `resume`, and it also clears the cursor of any other `files` row of the same session id (messages belong to the session id, not to the path). `SetToolOutputMode` rewrites `messages.full_text` (switch to summary) or marks rows for re-parse (switch to full) without a parse; it now sets `resume` NULL in both branches. `rehydrateArchive` deletes the `files` row and inserts one without `resume`. `foldMovedCopy`, `Forget`, `archiveOrPrune` (prune branch) and `removeChildSessions` in `sessionwiki_top_level.go` delete the `files` row with the messages. The `mtime = -1` re-parse markers, `restoreUnchanged`, `archiveSession` and the `kind`/`project` updates leave messages untouched, so the cursor stays right. An older binary's `INSERT OR REPLACE INTO files` with an explicit column list resets `resume` to NULL.

- Observation: the resumed parse found no way to be wrong about a legacy tool without a separate item, so sessions with legacy tools (a settled tool with terminal outputs or refs) or standalone terminal-output items are always parsed in full. No test covers that refusal; the equivalence test uses modern tools only.

## Decision Log

- Decision: the resume cursor is stored in the SessionWiki index itself, in a new nullable column of the `files` row, written in the same transaction as the message rows it describes.
  Rationale: the cursor says "the first K stored rows of this session are right for the transcript up to position P". That is only true if the rows and the cursor are committed together. An in-memory cache in the adapter would go out of step when a batch transaction rolls back (the adapter would believe rows exist that were never committed). Putting the cursor in the same row and transaction gives one owner of the fact. Every other path that writes a `files` row uses `INSERT OR REPLACE` with an explicit column list, so the new column falls back to NULL (no cursor) on those paths without extra code.
  Date/Author: 2026-12-10, parent agent.

- Decision: the cursor is opaque bytes to the indexer; only the adapter interprets it. The new adapter method is optional (an interface the indexer checks for), and only `MjolnirAdapter` implements it in this plan.
  Rationale: the indexer should not know how any tool's transcript is laid out. File-based adapters (for example Claude Code's append-only JSONL) could later implement the same method with a byte offset as their cursor, but the profile shows only the Mjolnir path is hot today.
  Date/Author: 2026-12-10, parent agent.

- Decision: the Mjolnir cursor validates the kept part with a digest of item headers rather than storing every item's header.
  Rationale: storing a header per item would rewrite a large blob on every pass. A digest over the header columns that precede the body column (`stable_id`, `position`, `latest_content_event_ordinal`, `last_changed_at_ms`) costs one indexed read of small columns and catches any insert, removal or in-place change before the frontier. The store's writer refuses to move `last_changed_at_ms` or `latest_content_event_ordinal` backwards and refuses to change `position` (`go/internal/store/database_state_io.go`, around the `UPDATE materialized_transcript_items` that sets `body_json`), so any body change through that writer changes the digest.
  Date/Author: 2026-12-10, parent agent.

- Decision: retention compaction (which rewrites `body_json` of settled tool items without moving the header columns, in `go/internal/store/database_materialized.go` near `UPDATE materialized_transcript_items SET body_json = ?1, detail_offset = ?2`) is treated as not changing the indexed text. A test must prove that, by indexing a tool item before and after compaction and comparing the rows. If the test shows the text differs, add `detail_offset IS NOT NULL` to the digest and note the measured cost of the header query here (that column sits after the large body column, so reading it may walk the body's overflow pages).
  Rationale: the projection already reads the spilled detail for compacted Mjolnir rows so that their summary stays the same (`pendingDetails` in `transcriptIndex.finish`), which suggests compaction is meant to leave the indexed text unchanged.
  Date/Author: 2026-12-10, parent agent.

- Decision: the indexer reads the committed cursor inside the batch transaction, just before parsing each key (`committedResume` in `index_shared_store.go`), instead of loading cursors into `known` in `syncStore`.
  Rationale: `known` is a snapshot from before the batch. Reading inside the transaction that will write the rows makes the cursor and the rows one fact, read where they are written.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the tool-output mode is not part of the adapter's cursor. `SetToolOutputMode` clears every cursor when the mode changes, in both directions.
  Rationale: the mode belongs to the indexer, and the adapter's signature does not carry it. Changing it rewrites `full_text` rows without a parse, so cursors that vouch for the old rows must go with it. A test (`TestSwitchingToolOutputModeDropsResumeCursors`) fails if this is removed. The adapter's cursor carries `sessionParseFormatVersion`, `transcript.SummaryVersion` and `brokksessionwiki.Reader`.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the digest also covers whether an item was compacted, read as `typeof(detail_offset) <> 'null'`.
  Rationale: see the compaction observation. A plain `detail_offset IS NOT NULL` walks the body's overflow pages. `typeof()` is answered from the record header (the opcode carries the type-only flag), so the header query costs the same as one without the column. Measured with the sqlite3 shell on 20,000 rows of 30 KB bodies in a warm cache: header only 26 ms, `detail_offset IS NOT NULL` 78 ms, `typeof(detail_offset)` 26 ms.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the frontier is also lowered to the first streaming agent or thought item, not only to the first running tool.
  Rationale: a streaming message can stay unsettled while later items exist. Without this, its next change would fail the digest and cost a full parse; with it, the item is read again.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the full parse of a live session reads through the same `store.LoadMaterializedTranscriptTailFrom` (from position 0) as the resumed one, instead of `LoadMaterializedSessionFrom`.
  Rationale: the cursor's digest needs the headers (including the compaction flag) from the same snapshot as the items. The tail loader also skips the queue, turn and elicitation columns and the projection validation, which indexing does not use.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the cursor's newest-message time counts every message before the frontier, including messages a context reset hides, to match `finish`, which counts the whole transcript for `ended`. The plan's wording ("among the kept messages") would have dropped the hidden ones.
  Date/Author: 2026-12-09, implementing agent.

- Decision: `storedPrefix` fails when a session holds fewer stored rows than the kept count (`the resume cursor of session X keeps N stored messages, which the index does not hold`). It reads the last kept row first to check, which costs one row.
  Rationale: a silent shortfall would write a session with fewer rows than `msg_count`. This cannot happen when the cursor and rows commit together; the error makes a faulty adapter visible, and the atomicity test relies on it.
  Date/Author: 2026-12-09, implementing agent.

- Decision: the per-pass DEBUG line ("SessionWiki parsed live Mjolnir sessions", with `resumed` and a `full` map of reason to count) is logged by `MjolnirAdapter.Store()` for the passes since its previous call, because the adapter has no end-of-pass hook. The test reads the same tally.
  Date/Author: 2026-12-09, implementing agent.

- Decision: do not fix the one-second change token here.
  Rationale: changing the token's unit changes how bounded sync interprets it (`needsParse` falls back to treating the token as Unix seconds when `ModifiedAt` is not implemented), which needs its own change and a one-time reindex. It is unrelated to the CPU cost.
  Date/Author: 2026-12-10, parent agent.


## Outcomes & Retrospective

Done on 2026-12-09. A pass over a live Mjolnir session now reads only the item headers plus the bodies at and after the frontier, keeps the stored rows before it, and produces the same rows as an index built from scratch. The equivalence test runs ten passes in each tool-output mode (first pass, running tool, settled tool and reply, two appends, retention compaction, an early item rewritten in place, an append, a context reset, an append after it); six of the nine passes after the first resumed, and the other three (compaction, rewrite, context reset) parsed in full for the reasons the test names. A pass that only appends resumes. The profile gain (19% to a few percent) is for the parent to measure on the installed daemon.

Reverting the protected code makes the tests fail, checked by hand once each: skipping the digest check fails the equivalence test at the rewrite and compaction steps; ignoring `KeptMessages` in `indexOne` fails it at the first resumed step; reading the cursor from a map that survives a rollback instead of inside the transaction fails the failed-batch test; removing the cursor clearing in `SetToolOutputMode` fails the mode test.

What remains: the legacy-tool refusal has no test, and a retention compaction costs one full parse of that session per turn even in summary mode. A later change could skip the compaction flag when the index is in summary mode, if the adapter is given the mode.


## Context and Orientation

SessionWiki has two layers. The generic indexer lives in `go/internal/brokksessionwiki/`. It knows "adapters", one per tool whose sessions it indexes (Claude Code, Codex, Mjolnir and others). An adapter lists sessions and parses one session into a `Session` value (`go/internal/brokksessionwiki/model.go`) holding its `Messages`. The indexer writes each session as one row in the `files` table and one row per message in the `messages` table of its own SQLite database (schema in `go/internal/brokksessionwiki/index.go`, function that creates `files` around line 626; `SchemaVersion` around line 149 versions this disposable cache, and new columns are added with `ALTER TABLE files ADD COLUMN ...` around lines 709-718).

Adapters for tools that keep all sessions in one shared store return a `Store` with one `StoreKey{Key, Token}` per session. The Token is an opaque change marker. The sync loop is in `go/internal/brokksessionwiki/index_shared_store.go`: `syncStore` builds the list of keys whose token differs from the stored `files.mtime` (`needsParse`), and `indexSharedPending` opens one write transaction, calls `ParseSessionKey(adapter, key)` (in `go/internal/brokksessionwiki/adapters.go`; it calls `adapter.ParseKey` and then `FoldToolParts`) and `indexOne(tx, session, key, token, 0, outputMode)` for each pending key, and commits once at the end. `indexOne` (`go/internal/brokksessionwiki/index_sync.go`, line 49) replaces the `files` row and, through `storedPrefix`, keeps the stored message rows that equal the new parse up to the first difference, deletes the rest (`deleteSessionMsgsFrom`) and inserts the new rows (`insertMessages`). Message row ids are autoincrement and must stay in transcript order.

The Mjolnir adapter is `MjolnirAdapter` in `go/internal/sessionwiki/sessionwiki.go`. A session is "live" when it has a stored projection in the daemon's store (`a.sessions.live`); these are parsed by `projectedTranscript`, which calls `store.LoadMaterializedSessionFrom` (loads and decodes every transcript item) and then `projectedTranscriptOfFrom`. Stopped sessions without a projection are parsed from checkpoint archives (`checkpointedTranscript`); leave that path alone.

`projectedTranscriptOfFrom` visits the items in position order with a `transcriptIndex`. Each item yields at most one index message (a `positionedMessage` with the item's position). Some state crosses items, and the resume rules below exist because of it. A "context boundary" item (detected by `core.IsContextBoundary(stableID)` in `observeBoundary`) hides every message at or before its position. "Legacy tools" are old-format tool items whose output comes from a separate, later terminal-output item; they are resolved in `finish`. "Pending details" are compacted Mjolnir tool rows whose full body is read from a spill file in `finish`; they depend only on their own item. `finish` also computes `lastActivity`, the newest non-notice message time over the whole transcript. `ParseKey` uses the first user message as the title when the session has no given name and the projection has no title.

The daemon's transcript items are in the store table `materialized_transcript_items` (defined in `go/internal/store/database_schema.go`; check the column order with `sqlite3` on a test store's `.schema materialized_transcript_items`). Its columns include `session_id`, `stable_id`, `position`, `latest_content_event_ordinal`, `created_at_ms`, `last_changed_at_ms`, `body_json` (the large JSON body), and, added later and so stored after the body, `item_kind`, `settled`, `update_ordinal`, `detail_offset`, `detail_len`. Reading a column that comes after `body_json` can force SQLite to read the body's overflow pages, so the header query in this plan reads only columns before the body. `queryStoredTranscriptItems` in `go/internal/store/database_materialized.go` is the shared loader that decodes bodies (including `core.CoalesceContentChunks`); reuse it for the item bodies you do load.

A "frontier" in this plan is the transcript position from which a resumed parse re-reads items. Items before the frontier are trusted to be unchanged (checked by the digest) and their index rows are kept; items at or after it are loaded and projected again.


## Plan of Work

Milestone 1 adds the generic mechanism in `go/internal/brokksessionwiki/`. In `index.go`, add a nullable `resume BLOB` column to `files` in the create statement and as an additive `ALTER TABLE files ADD COLUMN resume BLOB` for existing indexes, following how `indexed_at` was added (bump `SchemaVersion` only if the existing pattern requires it for additive columns; read the surrounding code and follow it). In `model.go`, add to `Session` a field `KeptMessages int` documented as: the number of leading stored message rows of this session that the parse vouches for; `Messages` then holds only the messages after them. Zero means `Messages` is the whole session, as today. In `adapters.go`, define

    // ResumableAdapter is a shared-store Adapter that can parse a session
    // from where its last committed index left off.
    type ResumableAdapter interface {
        // ParseKeyResuming parses key. committed is the cursor stored with the
        // key's committed index rows, or nil. It returns the session (with
        // KeptMessages set when it resumed) and the cursor to store with the
        // rows written for it, or nil for none.
        ParseKeyResuming(key string, committed []byte) (*Session, []byte, error)
    }

and make `ParseSessionKey` (or a sibling the shared-store loop calls) use it when the adapter implements it. `FoldToolParts` must run only over `Messages`; that is correct for Mjolnir, which never emits separate tool-call and tool-result parts (confirm by checking that the Mjolnir adapter's messages never satisfy `toolPartCall` or `toolPartResult`, and say so in a comment). In `index_shared_store.go`, `syncStore` already loads the stored state of each key into `known` (a `rowState`); load the stored `resume` bytes for the pending keys in the same way (one query, or extend the existing query), pass them to the parse, and pass the returned cursor to `indexOne`. In `index_sync.go`, give `indexOne` the cursor and write it into the `files` row in the same `INSERT OR REPLACE`. When `session.KeptMessages > 0`, `storedPrefix` must start comparing at stored row number `KeptMessages` (skip the first K rows without reading their text; an `ORDER BY id LIMIT -1 OFFSET K` query does this), compare the following stored rows with `Messages`, and delete and insert from the first difference as today; `msg_count` becomes `KeptMessages + len(Messages)`. Then audit every statement in `go/internal/brokksessionwiki/` and `go/internal/sessionwiki/` that writes `messages` or `files` for a session (search for `INSERT`, `UPDATE`, `DELETE` on those tables, including archive, restore, fold-moved-copy and reconciliation paths) and make sure each either rewrites the `files` row without a cursor or explicitly sets `resume` to NULL. Record the audit result in Surprises & Discoveries.

Milestone 2 implements `ParseKeyResuming` on `MjolnirAdapter` in `go/internal/sessionwiki/sessionwiki.go`. Non-live sessions, and live sessions whose resume is refused for any reason below, take the existing full path and return a fresh cursor when the session is live. The cursor is a small versioned binary or JSON record holding: a format version made of `sessionParseFormatVersion`, `transcript.SummaryVersion`, `brokksessionwiki.Reader` and the tool output mode (a cursor from another version is refused); the frontier position P; K, the number of index messages produced by items before P that are inside the context (that is, the number of stored rows to keep); the digest of the header tuples of all items with position below P, in `position, stable_id` order; the context start in effect; the newest non-notice message time among the kept messages; the first user message text among the kept messages (for the title fallback); and a flag that the session has legacy tools or standalone terminal-output items.

To resume, read the header tuples of the session's items with position below P (one query selecting only the four header columns, ordered by `position, stable_id`), hash them, and compare with the cursor's digest. Refuse to resume (take the full path) when there is no cursor, the version differs, the digest differs, or the legacy flag is set. Otherwise load and decode only the items with position at or above P (a new store function beside `readMaterializedTranscript`, using the same column list and `queryStoredTranscriptItems`), and run them through a `transcriptIndex` that starts from the cursor's context start. If any reloaded item is a context boundary that moves the context start, refuse and take the full path, because the boundary hides kept rows. If any reloaded item is a legacy tool or a standalone terminal-output item, take the full path and set the legacy flag. Build the `Session` with `KeptMessages = K` and `Messages` = the in-context messages of the reloaded items, compute `Ended` from the larger of the cursor's newest time and the reloaded messages' newest time, and compute the title fallback from the cursor's first user text when it has one.

Every parse of a live session, full or resumed, ends by computing the next cursor. The new frontier is the position of the last item, lowered to the position of the first tool item, at or after the old frontier, whose call status is not `completed` or `failed`. The reason is that the newest item, and any tool call still running, are the ones most likely to change in place. The new K is the number of in-context messages with position below the new frontier, and the digest covers the header tuples of items below the new frontier. Log one DEBUG line per pass with the counts of resumed and full parses and the reason for each full parse, so the hit rate can be seen in the daemon log.

Milestone 3 adds the tests described under Validation.


## Concrete Steps

Work from the repository root `/home/jonathan/Projects/mjolnir`. Use `go/scripts/go-dev` for compiling and testing (package paths are relative to `go/`). Run tests outside any sandbox; they use loopback sockets. Do not run whole-module test suites or the race detector locally; CI does that after the push.

    cd go
    scripts/go-dev build ./...
    scripts/go-dev test ./internal/brokksessionwiki -run 'Resum|IndexOne|StoredPrefix' -count=1 -v
    scripts/go-dev test ./internal/sessionwiki -run 'Resum|Mjolnir|Projected' -count=1 -v
    scripts/go-dev vet ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store
    GOOS=darwin go vet ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store
    GOOS=windows go vet ./internal/brokksessionwiki ./internal/sessionwiki ./internal/store
    gofmt -l internal/brokksessionwiki internal/sessionwiki internal/store

Check that each `-run` filter actually ran tests: Go prints `[no tests to run]` and still reports `ok` when nothing matched. Never point a test at the default Mjolnir instance or at `~/.local/share/mjolnir`; tests must use their own temporary data directories, as the existing tests in these packages do.


## Validation and Acceptance

Add tests only of the kinds the repository allows (see "Which tests to add" in `AGENTS.md`); these are "tricky condition" tests (staleness, atomicity and partial failure), placed beside the code in `_test.go` files, using the existing test helpers in `go/internal/sessionwiki` that build a real store and a real SessionWiki index in temporary directories. Look at the existing tests of `MjolnirAdapter` and of `indexOne` to find those helpers.

First, an equivalence test: write a live session's transcript into a real store in several steps (append agent text, start a tool call, settle it, append more text, change an item before the frontier in place, add a context boundary, compact a settled tool item as retention does), and after each step run one sync pass. After each pass, build a second index from scratch over the same store and compare the stored `messages` rows (role, text, full_text, in id order) and the `files` row fields (title, started, ended, msg_count) of the session in both indexes. They must be equal after every step. Also assert that the steps that only appended took the resumed path (use the DEBUG counters or a test-visible hook on the adapter that records the path taken), so the test fails if resuming silently never happens. The test must fail if `KeptMessages` is ignored by `indexOne`, and must fail if the digest is not checked (change an item before the frontier without changing the transcript's end).

Second, an atomicity test: run a pass in which the batch transaction fails after the session was parsed (for example a second pending key whose parse succeeds but whose `indexOne` is made to fail, or by closing the transaction early through the test hook the existing tests use), then change the session and run a normal pass. The resulting rows must equal a from-scratch index. This proves the cursor that was parsed but never committed is not trusted.

Third, if the compaction step in the first test shows that compaction changes the indexed text, follow the Decision Log entry about `detail_offset` and record the measurement.

Acceptance: all the commands under Concrete Steps succeed, the new tests pass, and each new test fails when the code it protects is reverted (check this once by hand for the digest check and the transaction ordering, and note it in Outcomes).


## Idempotence and Recovery

The SessionWiki index is a disposable cache: an index without the new column is upgraded by the additive `ALTER TABLE`, and a NULL cursor means "parse in full", so the first pass after the upgrade parses every changed session in full and writes cursors. Rerunning any step is safe. If something goes wrong in a test index, delete the temporary directory. Never edit the live index at `~/.local/share/mjolnir/sessionwiki/`.


## Artifacts and Notes

Profile of the installed daemon before this plan (15-second `perf` sample, cycle-weighted share of all daemon CPU, about 4.3 cores in use):

    19.0% session-wiki sync, of which
      10.5% load and decode transcript items (store.readMaterializedTranscript)
       4.0% project transcript (sessionwiki.projectedTranscriptOfFrom)
       1.6% delete stale rows, 1.5% redact, 0.8% insert, 0.4% storedPrefix


## Interfaces and Dependencies

No new libraries. Use `hash/fnv` or `crypto/sha256` from the standard library for the digest (sha256 is fine; the header read dominates). At the end, these must exist:

In `go/internal/brokksessionwiki/adapters.go`, the `ResumableAdapter` interface above. In `go/internal/brokksessionwiki/model.go`, `Session.KeptMessages int`. In `go/internal/brokksessionwiki/index_sync.go`, `indexOne` taking the cursor to store (`resume []byte`) and honouring `KeptMessages`. In `go/internal/sessionwiki/sessionwiki.go`, `func (a *MjolnirAdapter) ParseKeyResuming(key string, committed []byte) (*brokksessionwiki.Session, []byte, error)`. In `go/internal/store/database_materialized.go`, a function that reads the header tuples of a session's items below a position without bodies, and one that loads and decodes the items at or after a position.

Follow the repository's Go rules in `AGENTS.md`: gofmt, no new packages, keep helpers near their use, report errors rather than dropping them, commit only the files you changed (never `git add -A`), commit directly to `master` and push to `origin/master`; if the push is rejected, `git fetch` and `git merge origin/master`, then push. Do not run `scripts/install.sh`.


Revision note (2026-12-09, implementing agent): marked the work done and recorded the audit, the compaction finding (full mode only) and the choices made while implementing, as the instructions for a plan being implemented require. The design in the body of the plan is unchanged except where the Decision Log above says otherwise: the compaction flag in the digest, the cursor read inside the batch transaction, the mode cleared in `SetToolOutputMode`, and the frontier also lowered to streaming items.
