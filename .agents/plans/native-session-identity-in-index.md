# Store each indexed session's native ID and import eligibility in the session index

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: https://github.com/BrokkAi/mjolnir/issues/2152 (read its comments too; they list cases found in review).


## Purpose / Big Picture

Mjolnir's dashboard has a Sessions dialog (the TUI's resume dialog, `go/internal/tui/resume.go`) with an Import tab. The Import tab lists sessions that other coding tools ("harnesses": Claude Code, Codex, OpenCode, DSH, Muse, Grok Build, Kimi Code, Antigravity) wrote on this machine, so the user can bring one into Mjolnir. Typing in the dialog's search box runs a full-text search over the daemon's session index (called SessionWiki, a SQLite database at `~/.local/share/mjolnir/sessionwiki/index.db`) and shows matching sessions on the tab.

Today that search cannot find DSH, Muse or legacy OpenCode JSON sessions at all, and it lets some rows that cannot be imported (Codex history-only rows, Antigravity IDE conversations) take places on the 50-row results page, so the tab can come up short. The cause is that the search works out each index row's native session ID (the ID the harness itself uses, which the Import tab's own scan uses to list the session) from the file path, while for several harnesses the real ID is inside the file. It also re-derives which sources the importer can list, instead of asking the importer.

After this change the indexer records each session's native ID when it indexes the session, using the same per-harness code the importer uses, and the search asks the importer which sources it lists. A user can then type words from a DSH, Muse or legacy OpenCode session on the Import tab and see that session; Codex history-only and Antigravity IDE rows never take a page slot; and no search reads a session file.

To see it working: start a test instance of Mjolnir that indexes a DSH or Muse session, open the Sessions dialog, switch to Import, type a word from that session, and see it listed. The milestones below give exact commands and tests.


## Progress

- [x] Milestone 1: `files.native_id` and `files.import_listing` columns; the indexer clears both whenever it rewrites a row.
- [ ] Milestone 2: one background pass in `sessionwiki` fills both columns from the importer, for new, changed and pre-existing rows.
- [ ] Milestone 3: search, the Import join and the other consumers read the stored ID; harness-qualified child identity.
- [ ] Milestone 4: import eligibility owned by the importer (`mjimport`) and used by the Import tab search.
- [ ] Milestone 5: end-to-end check in an isolated instance, measurements, issue closed.


## Surprises & Discoveries

- A same-version index can be read before the indexer opens it for repair. Row readers select NULL for each missing column until the writer adds it; this preserves read-only search during that window. The old-schema fixture exercises this before opening the writer.
- The host's `/usr/bin/gofmt` is Go 1.26 and cannot parse the repository's Go 1.27 generic methods. Run `"$(go env GOROOT)/bin/gofmt"` from `go/` so formatting uses the module's Go 1.27 toolchain.


## Decision Log

- Decision: Store the native ID as a nullable `native_id TEXT` column on the index's `files` table, added with the same-version additive repair used for `indexed_at` and `resume`, not a schema-version bump and not a sidecar table.
  Rationale: Adding a column this way needs no reindex and older readers keep working with their own column lists. A sidecar needs a join and must be kept in sync on every write, delete and archive path.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision: Do not add `archive.native_id` in this change.
  Rationale: The archive table is durable; adding a column to it goes through the durable migration path, which first takes a `VACUUM INTO` backup of the whole index (about 2 GB on the owner's machine). Archived sessions keep their `files` row, including `native_id`, until a cache rebuild; after a rebuild they fall back to the path-derived ID, which is what happens today. Archived rows are not Import candidates except as copies of an importable conversation (see Milestone 3), where the path-derived fallback covers the UUID-named harnesses. Recorded as a limitation; a later change can add it when a durable migration is needed anyway.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision (superseded 2026-12-15, see next entry): The indexer obtains the ID by calling the harness adapter's existing `NativeID(rawKey)` after a successful parse.
  Rationale: `Adapter.NativeID` is the one owner of native identity.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision: Both facts, the native ID and import eligibility, are computed by one background pass in `go/internal/sessionwiki` that calls the importer (`mjimport.NativeSessionIDFromPath` and the new listing classifier) and stores them in `files.native_id` and `files.import_listing`. The indexer in `brokksessionwiki` only clears both columns to NULL whenever it inserts or rewrites a row, so a changed session is reclassified.
  Rationale: Import eligibility needs source content for at least one harness: the Claude importer reads each transcript's `entrypoint` and does not list non-interactive ones (`go/internal/mjimport/import_claude.go` around lines 306–396), and issue #2152's comments require that case. Search must never read sources, so eligibility has to be stored, and only `mjimport` knows it; `brokksessionwiki` cannot import `mjimport` (the importer imports the adapters), while `sessionwiki` already does. Computing the ID in the same pass keeps one mechanism and one owner (the importer) for both facts. Until the pass reaches a new or changed row (normally seconds after a sync), the row has NULL columns and search falls back to today's path-derived behaviour for it.
  Date/Author: 2026-12-15, Claude (parent session), after the implementing worker found the Claude case.

- Decision: Import eligibility (which index rows the Import tab can show) is decided by one function in `mjimport` that classifies a source as listed and importable, listed but unavailable, or not listed, reading the source when the importer's own listing does (Claude `entrypoint`). Its result is stored per row (see the previous entry). The search admits the first two.
  Rationale: The importer owns what its scan lists. `mjimport.NativeSourceImportIssue` already knows the layouts it cannot import, but it conflates "not listed" (Codex history rows, DSH CLI directories, Antigravity IDE) with "listed, cannot import yet" (legacy OpenCode JSON, shown with migration guidance). The search needs the difference.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision: Store the literal ID; lowercase only where the code compares UUID prefixes or looks up the ownership snapshot.
  Rationale: OpenCode IDs are not UUIDs and existing tests preserve uppercase Codex IDs; the Import join compares the literal `(harness, ID)`.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision: Out of scope: the legacy Codex edge where the importer can fall back to `payload.session_id` while the adapter falls back to the filename; and superseded-search cancellation (#2154).
  Rationale: Both are separate behaviour decisions; this plan keeps `Adapter.NativeID` authoritative and changes nothing else about Codex identity.
  Date/Author: 2026-12-15, Claude (parent session).


## Outcomes & Retrospective

(To be written at completion.)


## Context and Orientation

The Go program lives under `go/`. Two processes matter here. The daemon (`mj daemon-run`, code in `go/internal/daemon`) owns the session index and answers the dashboard's HTTP requests. The dashboard (the TUI, `go/internal/tui`, with I/O glue in `go/internal/cli`) draws the Sessions dialog and runs its own scan of native session files for the Import tab.

The session index is SQLite. Its schema and query code are in `go/internal/brokksessionwiki` (`index.go` creates tables; `index_sync.go` writes rows; `index_query.go` reads them; one adapter file per harness, such as `adapters_codex.go`, `adapters_dsh.go`, `adapters_muse.go`, `adapters_opencode.go`). Mjolnir's daemon-side wrapper around it is `go/internal/sessionwiki` (`sessionwiki.go`, and `sessionwiki_search_tabs.go` for the per-tab search the dialog uses). The importer, which turns a native session into a Mjolnir session and also produces the Import tab's list, is `go/internal/mjimport` (`import_native.go`, and one `import_<harness>.go` per harness).

Each indexed session has a row in the `files` table. `files.path` holds the raw key the adapter used to find the session (a file path, a directory path, or for database-backed harnesses a key like `<database path>\x1f<session id>` where `\x1f` is the ASCII unit separator). `files.tool` names the harness (`claude-code`, `codex`, `opencode`, `dsh`, `muse`, `grok-build`, `kimi-code`, `antigravity`, or `mjolnir` for Mjolnir's own sessions). `files.archived_at` is set when the original was deleted but the index kept a copy. Messages are in `messages` with a full-text table `msgs`.

The "native ID" is the identifier the harness itself uses for a session. Each adapter has a method `NativeID(key string) (string, bool)` that computes it from the raw key; for Claude, Codex history, OpenCode databases, Grok, Kimi and Antigravity it needs only the key, and for Codex rollouts, DSH, Muse and legacy OpenCode JSON it reads the session's header or record. `mjimport.NativeSessionIDFromPath` (`go/internal/mjimport/import_native.go` around line 326) calls the same adapter method, so it is already the single owner of native identity; this plan makes the index store its answer.

Today the search derives the ID instead: `brokksessionwiki.ResolveWikiNative(tool, path, nativeID, harness)` (`go/internal/brokksessionwiki/wiki_native.go`) maps a tool name to a harness and derives the ID from the path (UUID in the filename via `brokksessionwiki.NativeIDOf`, or the suffix after `\x1f` for OpenCode databases); it has no mapping for `dsh` or `muse` and rejects legacy OpenCode JSON paths. The per-tab search (`newTabSearchFilter` and `tabAdmitsSession` in `go/internal/sessionwiki/sessionwiki_search_tabs.go`) reads every `files` row once per search, decides which tab each belongs to, and passes SQL the list of rows to include or exclude; SQL then ranks and cuts the page. The TUI joins each returned row to its own Import list by `(harness, native ID)` in `mergedResumeRows` (`go/internal/tui/resume.go`, around lines 1030–1210) and drops rows it cannot join. The daemon also fills `client.WikiRow.NativeID` in `wikiRow` (`go/internal/sessionwiki/sessionwiki.go`, around line 3816), and history search and native-ID prefix resolution (`go/internal/brokksessionwiki/index_query.go`, around lines 700–785) use path-derived IDs too.

An "ownership snapshot" (`topLevelSnapshot` in `go/internal/sessionwiki/sessionwiki_top_level.go`) records which native IDs belong to Mjolnir's own sessions and sub-agents. Its `childNativeIDs` set is keyed by lowercased native ID without the harness, so a Claude sub-agent and a Codex session that share a UUID collide; Import adoption already uses the harness-qualified key `store.NativeConversationKey` (see `go/internal/daemon/daemon_views.go` around line 473 and the `adoptedNativeSessions` helper).

How each importer lists sessions and how each adapter writes them is summarised in the investigation report kept with this plan's issue (#2152). The facts this plan relies on: Claude lists `projects/<project>/<id>.jsonl` files and its ID is the filename stem; Codex lists rollout logs (history-only rows with `\x1f` keys are not importable); OpenCode lists database sessions (`<db>\x1f<id>`), and only when no database exists, legacy `storage/session/<project>/*.json` files that are shown as unavailable with migration guidance; DSH lists only flat ACP `<home>/sessions/<file>.json` records, not the CLI's session directories; Muse lists `YYYY/MM/DD/<id>/session.jsonl` (Muse and "MuseNative" profiles share one store and must join as the Muse harness); Grok and Kimi list session directories named by the ID; Antigravity lists CLI conversations only, not IDE ones.


## Plan of Work

Milestone 1 adds the columns. In `go/internal/brokksessionwiki/index.go`, add `native_id TEXT` and `import_listing TEXT` to the `files` table definition in `createCacheSchemaWithTokenizer`, and add both to the same-version repair that adds missing `indexed_at` and `resume` columns (`cacheSchemaNeedsWork` and the `ALTER TABLE ... ADD COLUMN` code near them), so an existing index gains them without a reindex. `files` has no large blob columns, so placing them last is fine. In `go/internal/brokksessionwiki/index_sync.go`, make every insert or rewrite of a `files` row (`indexOne` and any other write that replaces a row's content or token) set both columns to NULL, so a changed session is classified again; archiving a row (setting `archived_at`) leaves them as they are. Add `NativeID *string` and `ImportListing *string` to `SessionRow` (`index_query.go`) and select both in the row queries (`Recent`, search, resolve, and the scanners in `go/internal/sessionwiki/sessionwiki_search_tabs.go` and `sessionwiki_search_history.go`).

Milestone 2 fills the columns. In `go/internal/sessionwiki`, add one background pass that, for live rows (`archived_at IS NULL`) whose `native_id` or `import_listing` is NULL and whose tool is a native harness, calls `mjimport.NativeSessionIDFromPath` for the ID and the Milestone 4 listing classifier for eligibility (Milestone 2 can store eligibility from the classifier as soon as it exists; build the classifier first if that is simpler, then this pass), and writes both. Store the literal ID; store eligibility as a small fixed vocabulary of strings (for example `importable`, `unavailable:<reason>`, `not_listed`), validated in code, not with a SQL CHECK constraint. A source that cannot be read leaves the columns NULL and is retried on a later pass, without a WARN on every pass. Run the pass on the indexer's background loop after a sync completes, the same way the child-check warm-up runs (see `RunWarm` in `go/internal/sessionwiki/sessionwiki.go` and its start from the daemon run loop), and follow the same rules: it holds no upgrade admission, stops between rows on the daemon's shutdown context or while an upgrade is draining (`core.UpgradeIsDraining`), writes in bounded batches so no write transaction holds the index for long, and logs one INFO line per pass that did work. Merging it with the warm-up loop is fine if that keeps one owner of post-sync work.

Milestone 3 switches readers to the stored ID. `brokksessionwiki.ResolveWikiNative` gains `dsh` and `muse` tool mappings and canonicalises Muse and MuseNative to the Muse harness; it prefers a stored ID when one is given and keeps its path-derived fallback for NULL rows (rows the Milestone 2 pass has not reached yet). In `go/internal/sessionwiki/sessionwiki_search_tabs.go`, classification selects `f.native_id` and passes it to the resolver, and uses the result for the native-ID prefix search (lowercase only for the comparison), for duplicate-copy grouping (`copyOf`), for the archived-copy-of-importable rule, and for ownership. `wikiRow` sets `client.WikiRow.NativeID` from `SessionRow.NativeID` when present. `SessionRow.MarshalJSON` serialises the stored ID as `native_id`. Native prefix resolution in `index_query.go` matches `native_id` (with the old path scan only for NULL rows). History exact-ID ranking (`sessionwiki_history.go` around line 362) compares the lowercased stored ID. In `go/internal/tui/resume.go`, build the Import list's native index with Muse canonicalised the same way. Finally make child identity harness-qualified: key `topLevelSnapshot.childNativeIDs` by the same `(harness, native ID)` identity as `store.NativeConversationKey` and pass the row's harness and stored ID into `ownsIndexedChild`; keep `isChild`'s filename UUID check as it is (it only decides whether to probe a source).

Milestone 4 moves import eligibility to the importer. In `go/internal/mjimport/import_native.go`, add a function that classifies a source given its harness and raw key as listed and importable, listed but unavailable (with the reason), or not listed, reading the source exactly where the importer's own listing does: Claude transcripts whose `entrypoint` is not interactive are not listed (reuse the logic in `go/internal/mjimport/import_claude.go` around lines 306–396 rather than copying it). Build the layout part from the rules `NativeSourceImportIssue` already has, keeping the difference that legacy OpenCode JSON is listed but unavailable while Codex `\x1f` history rows, DSH CLI directories and Antigravity IDE conversations are not listed. Make `NativeSourceImportIssue` use it so there is one rule. The Milestone 2 pass stores its result. In `sessionwiki_search_tabs.go`, `tabAdmitsSession` admits an Import row only when the resolver succeeds and the stored `import_listing` is listed (importable or unavailable), in addition to the existing top-level, local-checkout and ownership rules; for a row whose `import_listing` is still NULL, fall back to today's path-only rule. Use the same helper for the archived-copy rule and duplicate grouping. Search itself never calls the classifier. `sessionwiki` already imports `mjimport`; `brokksessionwiki` and `client` must not.

Milestone 5 proves it end to end and records outcomes.


## Concrete Steps

All commands run from the repository root unless noted. Go commands use the fast dev wrapper from `go/`.

For each milestone, after editing:

    cd go
    scripts/go-dev build ./...
    scripts/go-dev test ./internal/brokksessionwiki ./internal/sessionwiki -count=1
    scripts/go-dev vet ./internal/brokksessionwiki ./internal/sessionwiki ./internal/mjimport ./internal/tui
    GOOS=darwin scripts/go-dev vet ./internal/brokksessionwiki ./internal/sessionwiki ./internal/mjimport ./internal/tui
    GOOS=windows scripts/go-dev vet ./internal/brokksessionwiki ./internal/sessionwiki ./internal/mjimport ./internal/tui
    gofmt -l internal
    mise exec -- golangci-lint run --allow-parallel-runners ./internal/brokksessionwiki/... ./internal/sessionwiki/... ./internal/mjimport/... ./internal/tui/...

Milestone 3 and 4 also run `scripts/go-dev test ./internal/tui -run 'Resume|Golden' -count=1`, `scripts/go-dev test ./internal/mjimport -count=1`, and `scripts/go-dev test ./internal/daemon -run 'Wiki|ResumeCandidates' -count=1`. Run every `go test` outside the restricted sandbox (they use loopback sockets).

Measurements read the real index without writing it: open `file:$HOME/.local/share/mjolnir/sessionwiki/index.db?mode=ro`. Never open it read-write; the live daemon owns it.


## Validation and Acceptance

Tests to add, extending existing fixtures rather than adding families (see AGENTS.md "Which tests to add"):

In `go/internal/brokksessionwiki`, extend the index sync tests so that an existing index without the columns gains them without losing rows, and a rewritten row has both columns cleared. In `go/internal/sessionwiki`, after the post-sync pass `files.native_id` holds the importer's literal ID for a DSH ACP record whose JSON `id` differs from its filename, a Muse session whose stream ID differs from its directory, a legacy OpenCode JSON record, a Codex rollout whose header ID differs from its filename (uppercase preserved), and an OpenCode database row (`<db>\x1f<id>`).

In `go/internal/sessionwiki`, extend `TestFullTextSearchPageLimitAndRecentSessionOrder` (`sessionwiki_queries_test.go`): on the Import tab at limit 1, a word from a DSH ACP session and from a Muse session finds that session; a Codex history-only row and an Antigravity IDE row never take the slot; a legacy OpenCode JSON session is admitted (listed but unavailable); a DSH CLI directory row is not; pasting a DSH or Muse native ID finds it; a Claude sub-agent and a Codex top-level session sharing a UUID do not hide each other. Extend the warm-up/indexer test so the post-sync pass fills `native_id` and `import_listing` for a pre-existing NULL row, leaves an unreadable source NULL, and refills both after the indexer rewrites a changed row. Add a case where a Claude transcript with a non-interactive `entrypoint` is stored as not listed and never appears on the Import tab, and its retained archived copy is not hidden from Archived by it.

In `go/internal/tui`, extend the resume dialog tests so a MuseNative profile's scan row joins a `muse` index hit.

End to end (Milestone 5): build with `go/scripts/build.sh`, start an isolated instance (clear the session's default-instance variables on the command line):

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance native-id-test daemon status

point it at a home containing a DSH ACP record and a Muse session (copy small fixtures into the instance's configured profile homes), wait for the index sync, open the dashboard, open the Sessions dialog (Ctrl+\ then g), switch to Import, type a word from the DSH session, and observe it listed and importable. Stop the instance afterwards with `mj --instance native-id-test daemon stop` and confirm its PID exited.

Performance acceptance: on the real index read-only, a warm Import search must not be slower than before this change (record before/after for the words `review` and `the`), and a trace of a warm search must show no `openat`/`stat` of native session files.


## Idempotence and Recovery

The column repair is idempotent: it adds `native_id` only when missing. The backfill only touches rows whose `native_id` is NULL and can be interrupted and resumed. If something goes wrong, the old path-derived behaviour remains for NULL rows, so clearing the column (`UPDATE files SET native_id = NULL`) on a test index returns to today's behaviour. Never run that against the live index.


## Artifacts and Notes

Milestone 1: `scripts/go-dev build ./...`, the full `brokksessionwiki` and `sessionwiki` suites, Linux/macOS/Windows vet, the Go 1.27 `gofmt -l internal`, and the listed golangci-lint packages passed. The focused schema repair and append/rewrite tests also passed.


## Interfaces and Dependencies

At the end of Milestone 1, `brokksessionwiki.SessionRow` has fields `NativeID *string` (serialised as `native_id`) and `ImportListing *string`, and every row rewrite clears both columns.

At the end of Milestone 3, `brokksessionwiki.ResolveWikiNative(tool, path string, nativeID, harness *string) (core.HarnessKind, string, bool)` keeps its signature, maps `dsh` and `muse`, and returns `core.HarnessKindMuse` for both Muse profiles.

At the end of Milestone 4, `mjimport` exposes one classification function (name it to read naturally, for example `NativeSourceListing(harness core.HarnessKind, key string) NativeSourceStatus`, where the status is a small closed set: listed and importable, listed but unavailable with a reason, not listed). If it is a closed set of variants, declare it as a sealed interface marked `//sumtype:decl` so `go/scripts/sumcheck` enforces exhaustive switches. `NativeSourceImportIssue` is implemented in terms of it.
