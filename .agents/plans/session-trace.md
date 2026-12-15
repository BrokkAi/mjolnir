# Read a session timeline with mj trace

This living ExecPlan follows .agents/PLANS.md. Keep it current through validation.

## Purpose / Big Picture

A person investigating one Mjolnir session can run `mj trace --session ID` on the machine holding its database to see a single time-ordered view. Add `--json` to get one structured record per line for filtering. This is a finite local diagnostic read, usable even if the daemon (the process managing sessions) is down.

## Progress

- [x] (2026-12-15 02:03Z) Checked the existing commands and identified the retained inputs.
- [x] (2026-12-15 02:08Z) Added the store reader, local log reader and command.
- [x] (2026-12-15 02:09Z) Checked the mixed timeline fixture, documented limits and built both binaries.
- [x] (2026-12-15 02:18Z) Quoted ambiguous fields and added batch recovery of legacy details from local checkpoints.

## Surprises & Discoveries

The event stream in go/internal/store/database_events.go skips old activity changes. A materialized transcript item in go/internal/core/transcript.go represents the current content of one logical entry, even when it took many updates to produce it. Some large items have only a summary in SQLite and a pointer to a separate file.

The original log handler in go/internal/logfmt/logging.go wrote error values verbatim. A session field can come after a line break in an error. A copied diagnostic inside such an error can even look exactly like a complete current record. A marker at the beginning of a file identifies a writer that protects these boundaries.

## Decision Log

On 2026-12-15 Codex chose the local instance and a full session ID to match existing CLI selection. Read the selected session directly from an existing read-only database and release the snapshot before writing output. This preserves retained activity and lets a slow output consumer run without holding up database maintenance. Read local logs only. Contacting remote workers would make inspection depend on their availability. Sort by recorded time in UTC with deterministic ties and keep the original identifiers because database event numbers and transcript positions count different things.

On 2026-12-15 Codex chose to reuse the verified archive reader in go/internal/sessionruntime/tool_detail.go for older transcript rows that predate spill files. A checkpoint is a saved copy of the session. Its verification reads the whole archive, so collect the needed IDs and look them up in one visit. Require the same revision before attaching a saved body. Keep explicit read errors for damaged spill files.

On 2026-12-15 Codex chose to quote ambiguous display values and messages in the shared writer. This protects session attribution in new records. Old error text can exactly reproduce the bytes of an attribute. A later review showed that even a single apparent match could be untrusted.

The 2026-12-15 review check-in established that the reader should skip old logs it cannot parse and explain the omission. A timestamp alone can occur in an embedded subprocess error. Share the actual header format with the writer and separate unattributed panic reports. Worker directories establish the session but cannot establish which timestamps came from older writers. Warn about discarded matches on standard error so JSON output stays machine-readable.

Following review on 2026-12-15, simplify the two kinds of log input. Each local worker file already belongs to one session. Show it line by line in file order, without interpreting any timestamps in stderr or changing worker files. Shared logs use core.DiagnosticLogHeader on the first line. The panic and queued writers share segment initialization. The logger records session IDs from structured attributes at the end of the line with its byte length. A trace accepts only complete matching records. This removes the need to search diagnostic text for fields. Warn about skipped older shared logs that mention the session ID. A recovery notice after a failed write produces a separate warning, since dropped lines could belong to any session. The session notice reader orders equal timestamps by insertion, matching the delivery queue.

## Outcomes & Retrospective

The CLI now joins the sources in one pass over the selected records. The fixture in go/internal/cli/trace_test.go checks both output formats with two sessions, time ties and an unrelated ID with a common prefix. The store test resolves a large saved body from a captured file location. The build, CLI tests and focused vet checks passed. Before the file format change, a live read returned 22 events, 128 transcript items and 36 log records in both formats with no ordering or attribution errors. With an empty data directory the command left it empty and started no daemon.

## Context and Orientation

The Go module lives in go/. The command tree in go/internal/cli/root.go and dispatch in go/internal/cli/main.go select the command after parsing the instance. The instance names a local data directory with mj.sqlite3 and diagnostic files. The table api_events stores durable events. materialized_transcript_items stores current messages and tool calls. session_notices holds pending notices. go/internal/store/database_tool_details.go verifies and decodes large bodies stored outside SQLite.

## Plan of Work

First add store.LoadSessionTrace in go/internal/store/database_trace.go to read retained events, transcript entries with file locations, pending notices and session creation time from one snapshot. Verify the query against a real database fixture.

Then add the command and collect session-related local log lines in go/internal/cli. In trace.go merge the results, keeping distinct timestamps for creation and last change in transcript data. Use existing transcript rendering and terminal sanitization. Resolve external bodies as needed when printing. Mark unavailable details clearly. Update command help, catalogs and the CLI reference. Test the result using records out of order, ties and unrelated sessions.

## Concrete Steps

From the repository root run the following after editing.

    go/scripts/go-dev test ./internal/store ./internal/cli -run Trace -count=1
    go/scripts/go-dev vet ./internal/store ./internal/cli
    go/scripts/build.sh
    go/bin/mj trace --session "$id" --json

Set id to the full session identifier from mj sessions in the same instance. Expect newline-delimited objects ordered by time. Run the command again without --json to see readable time and source labels.

## Validation and Acceptance

The focused tests must pass against real stored formats. Confirm a session's retained events, tool and conversation entries and matching local log records appear in time order and records for a different session are excluded. Check the compiled binary against a local session without printing private text into reports. Run the Go catalog checker and golangci-lint run ./... inside go/ before pushing.

## Idempotence and Recovery

Repeat the read after any interruption. The command makes no migration, starts no daemon and consumes no notices. A subsequent read can see new records or lose records removed by normal retention. No rollback of stored state is needed.

## Artifacts and Notes

A useful check for a populated session is to count the record kinds without displaying the payloads.

    go/bin/mj trace --session "$id" --json | jq -r .source | sort | uniq -c

## Interfaces and Dependencies

Use the existing SQLite store, core transcript types, diagnostic paths and Go standard library. The CLI entry point is trace(sessionID string, asJSON bool) error. store.LoadSessionTrace(path, sessionID string) returns a SessionTrace and an error. No schema, server endpoint or new module is required.

Revision of 2026-12-15 records implementation and validation. Untimed worker startup errors now sort before timestamped records so launch failures remain visible without inventing a time. Subsequent revisions protect field boundaries, omit unmarked shared logs and recover older saved bodies from verified checkpoints.
