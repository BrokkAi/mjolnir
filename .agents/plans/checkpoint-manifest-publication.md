# Publish a recovery point without putting its file list on the shared writer

## Purpose / Big Picture

A checkpoint lets a session survive the loss of its worker. Mjolnir must know which exact copy can be resumed, which changes it includes and whether a lifecycle action such as Suspend has made it final. The dashboard needs a timestamp. The next checkpoint needs an inventory of the last copy so it can request changes. Resume needs to check the files against that inventory. Choosing the current version must be atomic with the database state that governs Suspend and Move. File preparation and verification can run independently.

Keep one complete, independently verifiable copy per session, assembled while the worker continues to run. Make the database work to publish it independent of the file count and manifest length after the first replacement of an old row. The manifest is the inventory of file locations, hashes and restore information. In a separate change, stop the worker from making temporary copies of whole files that already match this inventory. Measure both effects separately. The first two startup changes are already on master. This work addresses ongoing interference between sessions. Opening an existing dashboard no longer depends on a checkpoint write in that code.

This living ExecPlan follows `.agents/PLANS.md`. It is plan 3 of 3. The user approved the publication change followed by the independent worker change.

## Progress

- [x] (2026-12-18 15:15Z) Traced publication, restoration and cleanup.
- [x] (2026-12-18 16:41Z) Measured publication on 8f0419f5ce and reviewed an initial manifest proposal with the designated reviewer.
- [x] (2026-12-18 16:57Z) Reconsidered the problem at the user's request. Compared observed file changes, isolated capture costs, SQLite updates and bursts. The designated reviewer approved the small database record and a separate worker improvement. Dropped shared storage for ordinary files after reviewing cleanup.
- [x] (2026-12-18 17:31Z) The designated reviewer revisited simplifications at the user's request. Adopted the existing text representation of SHA-256, reuse of verified inputs and narrower tests. Added the option to keep the existing database format.
- [x] (2026-12-18 17:49Z) User approved milestones 1 through 3, then milestone 4 after the first change ships.
- [x] (2026-12-18 17:56Z) Implemented publication and updated recovery readers, including the new check for archiving a closed child that shares its parent's checkout in go/internal/history/archive.go.
- [x] (2026-12-18 18:00Z) Addressed both publication review findings. Tested replacing a damaged inventory from a running worker and following multiple superseded builds in a live test poll.
- [x] (2026-12-18 18:05Z) Publication passed review and validation and landed on master at 782ea8275e. All five affected Go packages, focused race and upgrade tests, lint, crash tests and Git and history-only Suspend and Resume passed.
- [x] (2026-12-18 18:13Z) Implemented the worker change. Focused tests passed, including replacing and editing private memory, freezing transfers and leaving no staged files when nothing changed.
- [x] (2026-12-18 18:22Z) Worker review passed, full worker and checkpoint suites and focused race tests passed, lint was clean and a67f5d9e79 landed on master. Dispatched the macOS workflow in run 50359706668.

## Surprises & Discoveries

During the 67.38-second workspace touch, 24 checkpoint publications logged as slow occupied the writer for 10.193 seconds in total, including the portion of the first job before the request. Even the small touch ran for 293 ms. The slow-write log only reports work taking at least 250 ms. It includes commit time and does not identify the manifest sizes. Disk pressure affected multiple operations. This evidence cannot tell us how many seconds the proposed change would have saved.

A read-only sample at 16:45 UTC showed 4,883 rows containing 3.55 GB of manifest text. Only 49.36 MB belonged to the 171 running sessions. Those rows ranged from a median of 13 KB to a maximum of 4.44 MB. No proposed change immediately reclaims the other 98.6 percent. In a later sample of 170 running sessions, about 66 percent of manifest bytes described project memory and its private baseline for reconciling edits. Another 19 percent described agent reports. Both memory trees can differ. Preserve both even when project memory synchronization has failed.

Over three 40-second intervals, 19 before-and-after pairs of published manifests showed 14,598 whole files whose paths, lengths and hashes matched across observations. All 14,598 had new physical storage names. Some observations can span several generations. The worker avoids transferring unchanged bodies, but still copies each file into temporary storage before comparing hashes. The daemon usually hard-links the previous file into the new directory and removes the superseded directory. A hard link is a second name for the same bytes.

Isolated tests on 8f0419f5ce timed the existing worker addFile and daemon materializeGeneration functions with synthetic unchanged files of about 4 KiB each. Medians of seven runs in milliseconds follow. The materialization time includes the first manifest encoding and sync. Rewrite includes the second encoding and sync. Worker cleanup and daemon cleanup refer to removing temporary and superseded files. Tests exclude discovery, network, independent Git capture and database time.

    Files   Worker   Cleanup   Build   Rewrite   Cleanup   Manifest KB   File metadata KB
       32      1.1       0.2     1.3       0.6       0.1            13                 16
    2,000     84.7      16.9    34.0      10.3      10.1           798              1,002
    6,000    290.0      53.2    92.6      27.4      25.9         2,398              3,010

The second test submitted updates through the actual SQLite writer and measured its write-ahead log, the file that records committed database changes. Changing a fixed-width suffix of an approximately 800 KB synthetic document produced an 8 KB log. Adding one byte near the end produced an 816 KB log. The earlier test measured 17.51 ms for a full 4.39 MB replacement versus 0.32 ms for 128 bytes on an unstressed store. Stable paths or field order alone cannot guarantee a small transaction.

A third test sampled 24 evenly spaced size quantiles of 167 running sessions. The same isolated writer processed 24 back-to-back publications followed by a read receipt, another small database write. Synthetic payloads changed throughout on every round. Compared sizes were the observed JSON lengths, their individual Zstandard level 3 compressed lengths, and 64 bytes as a proxy for a small reference. Median times across 15 rounds after initialization follow. These are size comparisons with the old SQL, excluding compression, file writes and verification. The actual 24 incident writes were spread over the request.

    Input                     Total payload   Time through receipt
    Full inventory               6,652,934 B              45.63 ms
    Compressed-size proxy         1,036,986 B              26.96 ms
    Small reference proxy             1,536 B              21.87 ms

A separate warm Linux comparison over twelve interleaved rounds isolated whole-file preparation and cleanup. For 2,000 unchanged 4 KiB inputs the current code took a median 84.4 ms. Reading and hashing took 38.9 ms with the range helper or 28.6 ms with a streaming hash to end of file. These figures exclude the path lookup, discovery and network. In a separate local test a write through an existing writable memory mapping changed a file's SHA-256 while its device, inode, length, modification time and status-change time all stayed the same. These fields cannot prove an independently editable file is unchanged.

## Decision Log

On 2026-12-18 the author retained the existing recovery contract. A generation is one version of the session's recovery copy. One database transaction determines which generation is current, arbitrates concurrent requests, records its timestamp and captured event number, and respects the final generation chosen for Suspend. Restore identities also include a SHA-256 fingerprint of the original manifest. The database never searches inside that document. Publish its fingerprint after the entire generation is durable. This preserves one publication point and lets the per-session work happen independently.

On 2026-12-18 the author considered removing the disk manifest and relying entirely on SQLite. This simplifies readers, but even one added byte can make SQLite rewrite the whole document. In a separate sample compression reduced 49.19 MB to 9.69 MB, with one compressed row still 1.42 MB. Per-file SQL rows would avoid rewriting stable entries but move thousands of inserts, deletes and comparisons onto the shared writer for first captures and large changes. Bundling the two memory trees would make a small edit trigger a large transfer. Changing checkpoint frequency or skipping a generation would change recovery guarantees. None is needed.

On 2026-12-18 the author accepted the reviewer's recommendation to keep whole files in their generation directories. The existing shared live directory holds append logs whose published prefixes stay valid. Startup cleanup deliberately skips it. Putting ordinary files there would leave abandoned large payloads after a crash until another successful sync or session deletion. It would require more rollback logic and a different cleanup policy. Retaining a directory costs some links and unlinks, but keeps deletion safe and simple.

On 2026-12-18 the reviewer recommended one manifest on disk with a text fingerprint in SQLite. The existing checkpoint archive, projection and steering digests use 64 lowercase hexadecimal characters. Using the same representation both in SQLite and during restore avoids conversions for the sake of 32 bytes per row. The existing core.IsLowerHexSha256 validator distinguishes malformed strings from actual digests. Keep the worker optimization separate. File metadata alone missed a real edit. A filesystem watcher or separate trust rules for individual memory trees would require extra state and invalidation paths. The proposed worker change continues to compare bytes.

For milestone 4 the worker builds a temporary path index for each preparation. Only append logs use an inode to compare versions. Whole files omit it and compare their SHA-256 with the prior whole file at that path. Read editable files through EOF. On a mismatch rewind the same handle and hash the bytes as they go to the transfer file. No second hash is needed for generated records in memory or for the private Git pack already under the staging directory. Keep the map of selected paths until release, with an empty range source for a whole file matching the previous version.

## Outcomes & Retrospective

The new design means the shared writer receives a small publication record even when the full manifest is large. Every publication still needs a durable commit. Disk pressure can delay it. New checkpoints depend on one intact file in their build directory. Existing manifests stay readable in SQLite and are replaced naturally. The first replacement may free many pages. The database file will not shrink automatically. File discovery, per-file metadata transfer, directory links, verification and encoding one complete inventory still scale with the file count.

On 2026-12-18 five isolated crash tests passed at the boundaries before publication, after publication, after recording suspend intent, after stopping the worker and after sealing. In five runs of five iterations the median SQLite log growth for a normal replacement was 4,152 bytes for a 13 KB, 800 KB or 4.44 MB inventory. First replacements of inline rows produced 12,392 to 16,512 bytes. Median time through a small write behind 24 queued publications in a paired synthetic test fell from 63.17 to 29.90 ms. In two runs per build with a real worker and 2,000 unchanged 4 KiB memory files, median publication fell from 2.21 to 0.88 ms. Whole sync time was essentially unchanged at 291 versus 290 ms. These synthetic sessions used no Git repositories and excluded the first sync. Worker preparation was still the largest cost.

For milestone 4, eight measurements per case alternated builds in four groups on Linux, with the published 782ea8275e as the control. The worker prepared real files, including path lookup and cleanup. Times below are medians in milliseconds. Bytes are the total length of the temporary files, measured outside the timer. Files were 4 KiB each except for the last two rows, which use a single 32 MiB file. A differing previous digest represents a changed file.

    Files  Edited   Before ms   After ms   Before bytes   After bytes
        32       0        0.91       0.28        131,072             0
        32       1        1.73       0.25        131,072         4,096
        32      32        1.62       0.79        131,072       131,072
     2,000       0       88.64      14.91      8,192,000             0
     2,000       1       87.36      14.49      8,192,000         4,096
     2,000   2,000       85.91      73.15      8,192,000     8,192,000
     6,000       0      314.37      45.29     24,576,000             0
     6,000       1      299.08      45.42     24,576,000         4,096
     6,000   6,000      305.45     223.31     24,576,000    24,576,000
         1       0       31.51      17.61     33,554,432             0
         1       1       30.20      45.88     33,554,432    33,554,432

In a separate interleaved test a real worker and a local relay served synthetic memory files without Git capture. Four runs per build each measured seven checkpoints after excluding the initial one at each size. For 2,000 unchanged files median preparation fell from 201.1 to 77.9 ms and the complete checkpoint fell from 300.7 to 136.6 ms. With 32 files the total was 24.1 versus 17.0 ms. These timings depend on disk activity and include relay overhead. Comparing first can cost more for a large edit because the worker reads and hashes it again to freeze the exact bytes sent. No timestamp shortcut can recover that time reliably.

The isolated Git and history-only Suspend and Resume tests passed on the worker change, as did loss of an active worker and a file added late during Suspend. The worker crash hook requires the worker's testhooks build tag alongside mjtesthooks for the daemon. With both tags, killing the worker immediately after preparation and killing the daemon after publication each passed recovery and teardown with zero leaks.

The daemon crash test also exposed intermittent teardown failures on both 782ea8275e and a67f5d9e79. Recovery verified the published build and SQLite integrity checks passed, then the lab found a Kimi discovery process still running. Starting a session after discovery settled passed, as did a fresh run with the original timing. Issue #2194 tracks the process lifetime. All assertions remain in place.

## Context and Orientation

In `go/internal/sessionruntime/live_sync.go`, materializeGenerationWithIntent creates a private build directory, writes manifest.json and syncs the file and directories. Shared files live under the session mirror directory. In `go/internal/sessionruntime/session_manager_live_sync_run.go`, runLiveSyncInner waits for the transcript to include the captured events, encodes and syncs the same manifest again and submits the whole string to store.PublishGeneration. No manifest fields change between these two writes.

The single database writer in `go/internal/store/database_session_mirrors.go` publishes one generation per session. A seal marks a final generation for a lifecycle action. A recorded suspend intent prevents an ordinary sync from overwriting that choice. The observer in `go/internal/store/database_committed.go` and session query in `go/internal/store/database_state_io.go` publish the generation, build, seal and timestamp. The application uses those fields to identify the set of recovery copies for automatic cleanup. A separate restore identity uses the build and a digest of the original manifest bytes.

## Plan of Work

### Approved scope

The approved publication change includes milestones 1 through 3 as one coherent change. It stops storing a second complete manifest in SQLite on every new publication. Old rows retain their existing format until replaced or removed. The worker work in milestone 4 can be reviewed and delivered independently after publication.

### Milestone 1. Write the finalized manifest once

After approval add a small BenchmarkMirrorPublication beside the tests in `go/internal/store/database_session_mirrors_test.go`. Measure elapsed time and growth of the SQLite write-ahead log for small, typical and largest observed sizes, including the first replacement of an old row. Compare to the original implementation on an isolated store. Use one-off measurements for competing receipt delay and total sync time. No new timing hooks are needed.

In live_sync.go derive the digest directly from the bytes passed to writePrivateFileSynced. Preserve the existing syncs of all directories. Return the digest on BuiltGeneration. In session_manager_live_sync_run.go remove the second encoding, truncateAndWrite and its unused helper. Keep worker coordination, the projection wait, cancellation and publication hooks in order. Set keepBuild before submitting to the writer. Reset it only on a definite PublishOutcomeStale. Before submission and on rejection, discard the unpublished build. On any submission error keep it, since SQLite may have committed before the reply failed. Leave reclamation to the existing reference-aware sweepSessionMirrors in `go/internal/daemon/daemon_process.go`. Only confirmed publication permits removing superseded builds and unreferenced files. Never replay an ambiguous mutation.

### Milestone 2. Publish a small reference

Add the next revision after the current head in `go/internal/store/database.go` and a forward migration in `go/internal/store/database_schema.go`. Treat it as breaking. Older readers expect JSON on every row and older writers could replace a file reference without updating its digest. In one transaction add a nullable manifest_sha256 TEXT column to session_mirrors, advance the compatibility floor, record the migration and set user_version. Leave existing rows untouched. Avoid a SQL CHECK constraint that would scan the table during upgrade. Use sql.NullString so only SQL NULL designates the original inline manifest_json. Every new publication stores the 64-character lowercase SHA-256 and empty legacy text on both insert and update. Do not build an index on existing manifests or read them at startup. Preserve the historical baseline and all old migrations.

In database_session_mirrors.go pass the digest to PublishGeneration and publishWith. Validate its format with core.IsLowerHexSha256 before submission. Retain the generation comparison, build name, captured event number, suspend checks, publication timestamp and replaced-build result. Keep manifest I/O and hashing outside the writer. Existing metadata queries and seal handling remain independent of manifest contents. Change positional test inserts to named columns, update the expected compatibility floor and rewind fixtures in the store and CLI upgrade tests.

Use a constant valid digest in metadata-only tests. For restore tests, use PublishTestGeneration in go/internal/store/database_test_fixtures.go to write the manifest in the build directory and publish its digest. Reuse the helper in preflight and lifecycle fixtures where applicable. Preserve the intended failure in tests that deliberately damage a payload. Explicitly seed inline SQL rows for old-format tests. Keep fixture writers out of production paths.

### Milestone 3. Resolve one verified source

In database_session_mirrors.go keep the metadata query narrow. `go/internal/daemon/server_runtime_api.go` LiveCheckpointPublishedAt and `go/internal/controller/controller_resume_session.go` host replacement need only published_at and generation. Avoid loading legacy JSON or opening any files for these callers. In `go/internal/controller/controller_move_session_admit.go` Move already holds the session's live sync slot and verifies the specific generation. Use that selection's publication time for validation, exactly as prepareMirrorArchive does in `go/internal/controller/controller_checkpoint_mirror_source.go` and Resume does in controller_resume_session.go. Remove the redundant database lookup.

Load the full record with one SQL statement for content callers. Keep its metadata, nullable fingerprint and legacy bytes together. Release the reader before opening files. Provide one method on this record returning the verified bytes and digest or an error. For SQL NULL hash the exact inline bytes without requiring a file. For a non-NULL value reject anything that fails core.IsLowerHexSha256. Validate session and build as single components, exclude the reserved live directory and read only manifest.json under that session and build. Use the current data layout and `core.ConfinedDirOpenRoot`, OpenDir and ReadBytes starting at the mirror root to refuse links and non-regular files. Treat nil results as missing. Verify SHA-256 against SQLite before decoding. Never fall back to inline text for a damaged reference.

Call that method in runLiveSyncInner for the previous delta base and in the controller's verification of one candidate. A running worker can replace an unreadable previous inventory. Request a complete capture using the normal empty known-file list, require every requested repository, keep the database generation fence, and log the repair on success. Restore and teardown still refuse to use that damaged generation. This is the distinction between building a new recovery copy and relying on an existing one. In `go/internal/controller/controller_resume_select.go` and `go/internal/controller/controller_resume.go` pass the verified digest directly into newSelectedMirror. Remove the test-only wrapper selectedMirrorFromSessionMirrorRecord and call the constructor directly with that digest. Compute it over the original bytes before any Git-only filtering. Decode once and pass the verified manifest to repository coverage checks. Keep payload verification against the session directory, including shared live files. In `go/internal/controller/controller_lifecycle.go` preserve both calls to verifyPublishedSuspendMirror, including history-only, coverage and event ordering checks before teardown. Within each independent verification use the worker fields already read by verifyPublishedMirror for the event ordering check. Today a wrapper discards those fields and the caller immediately reads them again.

Keep file reads inside candidate verification. A database query error still propagates. A missing, replaced or corrupt manifest fails that candidate just like a missing payload. Unpinned Resume can use an independently verified archive. An exact generation request must fail visibly on missing or damaged content. Preserve the existing recovery rules for interrupted lifecycle actions. Automatic clone publication in controller_publication.go must still record an inconclusive result when any recovery copy fails verification, even with a valid archive. Keep core.MirrorIdentity.RecoverySHA256 unchanged. Upstream 87875f820f extends the same rule to managed workspaces in AssessPublication. Preserve the separate PublicationSHA256 source identity there. No retry with another generation.

Update the direct SQL readers in tests/e2e/live_checkpoint_restore.py, tests/e2e/origin_delta_suspend.py and tests/e2e/test_hook_chaos.py. Use one shared test helper to resolve the row, verify the disk bytes against the digest and parse it. Keep the chaos test's independent checks of payload lengths, page and log hashes and exact generation. When a newer generation overtakes a test observer, recheck the row as published_mirror does today. Never silently substitute another generation for a pinned lifecycle observation.

### Milestone 4. Separately avoid temporary copies of unchanged worker files

After the publication change is reviewed and delivered, measure the worker change independently. In go/internal/worker/worker_runtime_unix_live_sync.go, build one map from logical path to known file for each prepare request. Replace the repeated linear scans in knownFor, including direct SQLite capture. Keep the same duplicate detection and selected paths in preparedSync. In go/internal/checkpoint/live_sync.go, for an independently editable whole file with a matching known path, type and previous digest, hash the already-open source through end of file. A match yields SyncFileDeltaUnchanged. Reserve its logical path, create no transfer copy and refuse range reads on that entry. Leave the existing worker protocol intact. No timestamp or inode shortcut.

For a missing or different prior digest, stage a complete snapshot from byte zero. Compute the reported hash and length from the staged bytes even if the source changes after comparison. A mismatch can cost another read. Only run the preliminary comparison on mutable sources with a known whole-file hash. The worker already owns some inputs in the preparation directory, including newly generated Git packs and JSON. Avoid a speculative extra read of those files. Use the producing call site to identify them. For whole-file data already in memory, compare the bytes directly and stage them once on a change. Share one equality rule and keep the existing log tail detection and SQLite page capture. Leave earlier workers usable during daemon replacement.

## Concrete Steps

After approval, from the repository root use isolated instances and temporary stores. Run the crash tests only in the test lab's disposable root. Expect passing packages and no lint findings.

    (cd go && go test ./internal/store -run '^$' -bench MirrorPublication -benchtime=5x -benchmem -count 5)
    go/scripts/go-dev test ./internal/store -run 'Mirror|Schema|Migration'
    go/scripts/go-dev test ./internal/sessionruntime ./internal/controller ./internal/daemon -run 'LiveSync|Mirror|RestoreSource|SuspendGeneration|Publication|RecoveryCopies'
    go/scripts/go-dev test ./cmd/mj -run 'Upgrade|Handoff'
    (cd go && go test -race ./internal/store ./internal/sessionruntime ./internal/controller -run 'Mirror|LiveSync|Publication')
    GOFLAGS=-tags=mjtesthooks,testhooks go/scripts/build.sh
    MJ_CHAOS_ISOLATED=1 python3 tests/e2e/test_hook_chaos.py --hook live_sync_worker_prepared go/bin/mj
    MJ_CHAOS_ISOLATED=1 python3 tests/e2e/test_hook_chaos.py --hook live_sync_build_before_publish go/bin/mj
    MJ_CHAOS_ISOLATED=1 python3 tests/e2e/test_hook_chaos.py --hook live_sync_published_before_cleanup go/bin/mj
    go/scripts/go-dev test ./internal/checkpoint ./internal/worker -run 'LiveSync|PrepareFile|Whole'
    (cd go && golangci-lint run ./...)

## Validation and Acceptance

Exercise an isolated upgrade with an old inline record and no manifest file. Restore it before and after a restart. Replace it with a new generation. Verify the fingerprint, timestamp, identity, coverage, full restore and Git-only restore. Prove metadata-only lookups work without file access. Cover missing and altered files, malformed digests, link refusal, stale publication, suspend and seal races, uncertain success, process exit across live_sync_build_before_publish and live_sync_published_before_cleanup, and startup sweep. Confirm ordinary Resume can use a valid archive while a pinned Move and destructive cleanup cannot proceed on damaged evidence. Verify the automatic publication check examines both copies. Demonstrate that subsequent SQLite write size is independent of manifest size and compare foreground latency and total sync costs with baseline. Report any remaining bottleneck.

For the worker change test equal bytes in a replaced inode, same-size edits, growth, truncation, removal, empty files, private project memory edits and mismatched baselines. Verify no staging file or readable transfer range for unchanged data. Confirm a source mutation after preparation cannot change the transmitted bytes. Recheck all-changed, unchanged and one-edit workloads for 32, 2,000 and 6,000 whole files. Report actual time and temporary bytes written, including costs for large changed files. The earlier 85 ms for 2,000 files includes source reads and checks that must remain.

## Idempotence and Recovery

Only upgrade disposable stores during testing. Retry an interrupted migration transaction with a compatible build. Keep old inline rows readable. Preserve every referenced build through startup cleanup. Do not vacuum the live database, downgrade a migrated store or install a live build as part of this change.

## Artifacts and Notes

The read-only sample scripts and synthetic test overlays are under $MJ_KEEP_DIR. Key logs are checkpoint-churn.log, layout.log, costs.log, burst.log and probe-hash.log. The measurements above contain no session contents. Keep permanent regression tests self-contained with synthetic fixtures.

## Interfaces and Dependencies

Use the existing file layout, Go SHA-256 support, SQLite writer and checkpoint verifier. The worker and daemon continue to exchange known files and the same delta variants. Keep the separate S3 keep-directory manifest unchanged. No cross-session file store, new worker protocol or background conversion.

Revision of 2026-12-18 by the author. Applied the simplification review, recorded the byte comparison measurements, and distinguished the full publication change from the smaller option that preserves the existing database format. User approved both changes in sequence.

Revision of 2026-12-18 following code review. Recorded the approved scope, repair behavior and isolated publication measurements.

Revision of 2026-12-18 following delivery of publication. Recorded the worker implementation and measured the cost of comparison and staging separately from publication.
