# Scope runtime work to live sessions

Maintain this plan under `.agents/PLANS.md`.

## Purpose / Big Picture

Loading the daemon or checking a worker should stay cheap as stopped sessions accumulate. A caller asking about a historical session must still get its startup outcome. Verify this by starting the store with mixed running, parked, and stopped records, then reading both individual and batched statuses before and after lifecycle transitions.

## Progress

- [x] (2026-12-15 01:51Z) Located the eager startup queries, the retention rule, and the two status readers. Dispatched independent surveys of the other session scans.
- [x] (2026-12-15 01:56Z) Replaced full parent enumeration on environment retirement with indexed ancestor lookups and checked ordering, orphans and cycles against SQLite.
- [x] (2026-12-15 02:00Z) Captured the initial active index and session map together for lifecycle recovery. Switched removed-host checks, active projections, idle parking and EC2 replacement to the same index.
- [x] (2026-12-15 02:04Z) Added cleanup membership, checked the production snapshot path in isolated tests and verified both lifecycle transitions and first worker model policy publication.
- [x] (2026-12-15 02:07Z) Applied shared runtime membership to loading, updates and reads. Focused store tests covered eviction, reloading, historical wait revisions and orphan exclusion. Direct and child status tests passed against an isolated daemon store.
- [x] (2026-12-15 02:08Z) Verified quota selection and admission, including retained allocations after worker retirement. Sent the store and daemon changes for review.
- [x] (2026-12-15 02:13Z) Indexed browser feed candidates and used direct ID lookup for resume preflight. Verified ordered wire output, stopped parents, decisions, launch failures and row transitions with 1,000 unrelated historical sessions.
- [x] (2026-12-15 02:19Z) Integrated SessionWiki membership lookups and child poll revisions. Repeated the large fixture with the final metadata loader. The inventory below records the scope of each read.

## Surprises & Discoveries

The writer caches turns and child reports for active non-parked sessions. Startup groups were cached for every session with a group. On a previous 11,902-group fixture, even a prepared query took 2.84–2.96 seconds. Dashboard visibility includes stopped children of live parents. Its rule serves a different purpose from worker state retention.

A read-only state count found 11,524 sessions with groups, of which 9,026 were stopped and 2,335 parked. Only 163 had states eligible for the hot cache. Startup cleanup also walked every session once a second under the daemon owner lock. The owner already maintains active IDs across state changes.

## Decision Log

On December 15, 2026, use the existing store retention predicate for all three runtime records. Keep the full session catalog where the resume dialog, historical queries, or cleanup require it. Read uncached records only on request. A missing entry for an active session means it has no group. Preserve that distinction from an uncached historical entry. Keep durable wait and mailbox notifications for changes regardless of retention.

On December 15, 2026, give cleanup retries their own membership in the existing record index. Startup cleanup has a one-second retry loop. Even scanning active sessions would repeatedly visit over two thousand parked children. Deferred container cleanup applies to stopped sessions with a retained target. Both sets also supply the startup log counts.

On December 15, 2026, retain the browser feed's existing inclusion rule. Use it on changed rows in viewer publication. Include open decisions and launch failures from the current snapshot, then walk only the parent and form-holder chains required for those entries. The terminal feed also keeps historical relationships for navigation. Its first projection for a new set of opened families needs that metadata. Repeated reads of the same scope already use persistent differences.

Review on December 15 found that reading each child's startup payload on every poll would repeat work for long-running children. A writer publication may predate the transaction used to read the child. Keep the database authoritative for phases and group identity. Only reuse the parsed result of the same completed step. SQLite assigns each step a unique increasing sequence and the writer may only edit pending payloads.

## Outcomes & Retrospective

In generated SQLite stores with 100 running and 12,000 stopped sessions, the writer published 100 startup groups instead of 12,100. Warm bootstrap took 3.163–3.397 s before the change and 0.777–0.808 s on the final metadata loader. Separately reading and parsing 100 groups with a fresh transaction and prepared statement took 20–23 ms. Thirty polls of a 524,313-byte final prompt took 249 ms when decoding each time and 7.2 ms with the published step available.

The first version that restricted membership but still read whole groups took 0.655–0.708 s to bootstrap. The complete catalog alone took 0.625–0.709 s in separate runs. Do not subtract these noisy measurements to estimate individual stages. The final comparison uses the same fixture parameters in a fresh archive. No live daemon was restarted.

## Context and Orientation

The daemon is the local service behind the dashboard. Its SQLite writer publishes an immutable snapshot called CommittedState in `go/internal/store/database_committed.go`. At startup, committedStateBootstrap calls loadStateWith in `go/internal/store/database_state_io.go` to decode the session catalog. The writer later updates changed keys before committing. SessionRuntimeStateRetained determines which sessions keep worker details in memory. The terminal applies scopeSelection.keeps in `go/internal/wiretypes/runtime_feed.go`. The browser uses isDirectlyIncludedInBrowserFeed in `go/internal/server/server_viewer_wire.go`. Both views include exceptions for sessions needing attention. A startup group is the ordered set of steps from one launch. Its status summarizes the first failure, unfinished steps and the last submitted prompt.

## Plan of Work

First, collect retained IDs as records are decoded. Use these IDs in one pass to load turns, startup groups and reports. In the same writer, evict and refresh these records together on retention transitions. In `go/internal/daemon/server_runtime_api.go` return retained startup status from the published record and load historical data on request. Read child startup results with the other requested child data in `go/internal/store/database_materialized.go`. Keep all reads off UI event loops.

Second, classify startup and recurring loops by what they need. Reuse the existing live view for dashboard work, the retained set for hot runtime data and narrower existing lifecycle rules where recovery or resource ownership requires them. Record why history-dependent paths remain. Check behavior across state changes, including child and parent visibility, before moving a loop.

In `go/internal/daemon/daemon_record_index.go` take the owner's active membership and records together by value. Snapshot maps keep their earlier contents when the owner changes. Use the captured iteration for the startup lifecycle checks in `pollers_lifecycle.go` and removed-host checks in `daemon_snapshot.go`. Keep each consumer's final eligibility rule. Active sessions include parked children, error states and teardown. The narrower runtime cache excludes parked records. In `go/internal/store/database_environments.go`, order retiring workers by following only their parent links in the existing transaction. A missing parent attaches directly under the root. A cycle must abort retirement.

### Inventory of session reads

| Work | Source and scope |
| --- | --- |
| Writer bootstrap and publication | Collect IDs during catalog decode using SessionRuntimeStateRetained. On writes, handle changed keys and membership transitions only. |
| Individual and child startup status | Read the published entry for retained sessions. Load historical groups on demand. For a child batch, read only requested children inside the existing transaction. |
| Interrupted suspend, failed destroy and unowned operation recovery | Freeze the initial active index before subscribing to subsequent changes. Include error states. Preserve operation ownership checks. |
| Worker model policies | The manager target refresher publishes policies for pollable inputs before publishing its first targets. Remove the redundant initial publication for every session. |
| Removed hosts, idle parked children, EC2 replacement and active projections | Use the current active index with the matching session snapshot. Keep narrower state and target filters at the point of use. |
| Cleanup recovery and counts | Maintain separate sets for startup cleanup and stopped sessions holding targets. Keep the unchanged-failure and move checks. |
| Quota telemetry | Select active records first. Preserve the state and orchestrator restrictions that determine which profiles count. |
| Container admission | Use active records for current commitments. Preserve reservations and charge retired allocations from the same publication. |
| Environment retirement | Look up ancestry from the affected workers. Preserve full processing during historical migration. |
| Session catalog, relation validation and initial indexes | Read the complete catalog once for history, resume, ownership and consistency. Preserve stopped children and their parent links. |
| Activity timestamps, queued prompts, close kinds and shared project settings | Historical sessions display activity, keep durable prompts and share settings too. A worker-only filter would give incomplete results. |
| Tombstones and deleted records | Lost sessions, deletion records and cleanup obligations outlive workers. Filtering them to active sessions would lose work. |
| EC2 ownership and move source protection | Retained targets and addresses can still be in use after a session stops. Preserve these checks, along with history in archive and prefix lookup. |
| Browser feed and child listing | Index feed candidates at viewer publication, retain the existing exceptions and holder chains and emit in session ID order. Use direct ID lookup for resume preflight. |
| Browser history, search and recent bundles | Queries explicitly ask about history. Stopped or suspended catalogs still filter and sort historical rows. Recent use of a bundle can belong to a stopped session. |
| Terminal and dashboard | Keep the existing scoped projection and its incremental Advance path. The initial view needs compact relationship metadata across history, opened families, operations, notifications and decisions. |
| SessionWiki | Pass the immutable session map's ContainsKey method to the search and continuation queries. Check matching IDs directly. All states with records here are eligible, including stopped and lost sessions. |

## Concrete Steps

From the repository root, run tests outside the sandbox with fresh private directories and inherited session identity cleared. Use this pattern with a new temporary directory for each run.

    root=$(mktemp -d)
    env -u MJ_SESSION_ID MJ_DATA_DIR="$root/data" MJ_CONFIG_DIR="$root/config" go/scripts/go-dev test ./internal/store ./internal/daemon -run 'Startup|Retention|Retained|ChildProgress'
    env -u MJ_SESSION_ID MJ_DATA_DIR="$root/data" MJ_CONFIG_DIR="$root/config" go/scripts/go-dev test ./internal/store ./internal/daemon
    env -u MJ_SESSION_ID MJ_DATA_DIR="$root/data" MJ_CONFIG_DIR="$root/config" go/scripts/go-dev test ./internal/server ./internal/sessionwiki
    (cd go && golangci-lint run ./...)

Expect passing package summaries and zero lint findings. Run the relevant additional packages when the inventory identifies other consumers. Compare the same generated SQLite history with a fixed active population before and after the change.

## Validation and Acceptance

The number of status queries at startup must scale with retained sessions. Verify no eager historical startup groups, preservation of historical outcomes on direct lookup and child enumeration, correct cache contents after resume and parking, and wakeups when an uncached group settles. Existing orphan and consistency tests must stay green.

## Idempotence and Recovery

The change uses existing persisted records and needs no schema migration. Run tests with isolated stores only. Repeat any failed case in a fresh directory. Do not restart or install into the live instance.

## Artifacts and Notes

The timing comparison used four warm runs per case with the development Go flags. Seed three startup steps per session with a 4,121-byte final API prompt and no handbacks. For the first version, a smaller fixture with 100 running and 100 stopped sessions took 68–101 ms before and 49–52 ms after. The final version was measured on the larger fixture described in Outcomes. Timing covers writer bootstrap only. The test fixtures and private builds were removed.

## Interfaces and Dependencies

Keep the existing core session state rules, the store snapshot and the daemon's asynchronous store reads. No new dependency, external interface or package is required.

Initial plan written December 15, 2026 to replace repeated history reads with shared membership.
Updated December 15 after the inventory identified the existing active index and the separate resource ancestry requirement.
Updated December 15 after review to reuse decoded completed prompts while keeping the database snapshot authoritative, and to describe the viewer and SessionWiki inventory.
