# Store each indexed session's native ID and import eligibility in the session index

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: https://github.com/BrokkAi/mjolnir/issues/2152 (read its comments too; they list cases found in review).


## Purpose / Big Picture

Mjolnir's dashboard has a Sessions dialog (the TUI's resume dialog, `go/internal/tui/resume.go`) with an Import tab. The Import tab lists sessions that other coding tools ("harnesses": Claude Code, Codex, OpenCode, DSH, Muse, Grok Build, Kimi Code, Antigravity) wrote on this machine, so the user can bring one into Mjolnir. Typing in the dialog's search box runs a full-text search over the daemon's session index (called SessionWiki, a SQLite database at `~/.local/share/mjolnir/sessionwiki/index.db`) and shows matching sessions on the tab.

Today that search cannot find DSH, Muse or legacy OpenCode JSON sessions at all, and it lets some rows that cannot be imported (Codex history-only rows, Antigravity IDE conversations) take places on the 50-row results page, so the tab can come up short. The cause is that the search works out each index row's native session ID (the ID the harness itself uses, which the Import tab's own scan uses to list the session) from the file path, while for several harnesses the real ID is inside the file. It also re-derives which sources the importer can list, instead of asking the importer.

After this change the indexer records each session's native ID when it indexes the session, using the same per-harness code the importer uses, and the search asks the importer which sources it lists. A user can then type words from a DSH, Muse or legacy OpenCode session on the Import tab and see that session; Codex history-only and Antigravity IDE rows never take a page slot; and no search reads a session file.

To see it working: start a test instance of Mjolnir that indexes a DSH or Muse session, open the Sessions dialog, switch to Import, type a word from that session, and see it listed. The milestones below give exact commands and tests.


## Progress

- Review round 14: same-version repair adds `native_id_token`; sync retries retained or pre-column IDs until a definitive read matches the indexed change token. Exact path IDs and tab ID ranking are covered by regression fixtures.

- Review round 6: unify native identity on the canonical harness and literal ID; preserve UUID-prefix search separately.

- [x] Milestone 1: `files.native_id` and `files.import_listing` columns; the indexer clears both whenever it rewrites a row.
- [x] Milestone 2: the index sync fills `native_id` for new, changed and unchanged NULL rows through each adapter's definitive native-ID function; the separate background pass and `import_listing` are removed.
- [x] Milestone 3: search, the Import join and the other consumers read the stored ID; harness-qualified child identity.
- [x] Milestone 4: the dashboard sends its Import list's `(harness, native ID)` pairs with Import and Archived tab searches; the daemon admits Import rows only from that set.
- [ ] Milestone 5: end-to-end check in an isolated instance, measurements, issue closed.


## Surprises & Discoveries

- Review round 9 revision check: a controlled Codex replacement between parsing and the native-ID read can briefly put the replacement ID and older messages under the earlier size token. The next sync sees the changed token and reparses; the new regression fixture checks that the token, messages and ID all converge to the replacement. No production index was touched. See the Decision Log for the chosen behavior.

- A same-version index can be read before the indexer opens it for repair. Row readers select NULL for each missing column until the writer adds it; this preserves read-only search during that window. The old-schema fixture exercises this before opening the writer.
- The host's `/usr/bin/gofmt` is Go 1.26 and cannot parse the repository's Go 1.27 generic methods. Run `"$(go env GOROOT)/bin/gofmt"` from `go/` so formatting uses the module's Go 1.27 toolchain.
- Import listing is not always a fact of one source path or its file change token. Codex's picker uses `state_5.sqlite` rows and their source, preview and rollout path, or its history/title indexes when that database is unavailable (`go/internal/mjimport/import_codex.go`, `ScanCodexSessions` and `codexIndexedSessionsLimited`). OpenCode's picker uses legacy JSON only when no database exists (`import_opencode.go`, `opencodeCandidates`), and Claude's picker limits its whole project set to 50 (`import_claude.go`, `ScanClaudeSessions`). These independent inputs can change without a transcript rewrite, so the proposed per-row NULL/token backfill can persist a stale listing decision. The parent must choose the invalidation/ownership design before Milestone 2 proceeds.


- Milestone 2 implementation found that `mjimport.NativeSessionIDFromPath` does not report source-read failures: Codex's `NativeID` falls back to the rollout suffix when its header cannot be read; Muse falls back to the parent directory when `firstStream` fails; DSH native sessions fall back to the encoded directory name when reading the generation fails. Merely opening the path cannot establish that those actual reads succeeded, especially for DSH directory sources. Persisting the fallback would violate the decision that unreadable sources stay NULL and may retain the wrong ID after access is restored without an index token change. An error-aware importer/adapter result needs a decision before proceeding.
- The Milestone 3 instruction to keep `isChild`'s filename UUID check for source probes conflicts with Milestone 4's “Search never reads sources”: tabbed `tabChild` invokes `childDecision`, which stats and reads Claude/Codex sources on a memo miss. The indexed parsers populate `files.kind`, but switching tabbed search to that retained metadata changes the established child-classification path and needs a decision.

- The Milestone 5 isolation command was unsafe as written: `sessionIndexDirFor` in `go/internal/core/config_loading.go` explicitly shares the default SessionWiki index for a named instance unless `SESSIONWIKI_DATA` or an explicit data-directory override is supplied. The named instance's first startup also discovered real harness homes despite the fixture-only configuration. Its daemon was stopped as soon as that discovery was noticed. Read-only inspection established that the daemon added `native_id` and filled 1,354 IDs in `~/.local/share/sessionwiki/index.db`, and indexed one DSH and one Muse test fixture there. The separately specified measurement index `~/.local/share/mjolnir/sessionwiki/index.db` still has no native_id column. No attempt was made to undo shared-index writes; other sync effects have not been established. Do not repeat the isolated test until the parent decides how to isolate it safely.

- The parent reports the shared-index incident has been cleaned up: both test fixture rows were forgotten using `brokksessionwiki.Forget`, and the named test instance was removed. No daemon or instance was started for the revised work.

## Decision Log

- Decision (2026-12-15): Keep native-ID reads within the indexer's existing sync and add no source-token rechecks. Sync records the ID with the parsed row and inventory token; if the source changes during the pass, its parse and ID reads can observe different versions. A subsequent sync detects the changed token and rewrites the token, messages and ID together. This is the same correction the indexer already uses for source changes during parsing. A controlled Codex fixture pins that recovery.
  Date/Author: 2026-12-15, Claude (parent session).

- 2026-12-15: Use a single harness-qualified, case-sensitive native identity key; canonicalize Muse Native to Muse. Exact native-ID search accepts any non-empty ID, while existing native prefix searches retain their search-only case folding.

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


- Decision (2026-12-15, supersedes the stored-eligibility parts of the two entries above): Import membership is owned by the dashboard's import scan, not computed by the daemon. For an Import-tab search (and an Archived-tab search, which hides archived copies of importable conversations), the dashboard sends the `(harness, native ID)` pairs its Import list currently holds; the daemon admits an Import row only when its stored `native_id` (or, for a row the post-sync pass has not reached, the path-derived ID) and harness are in that set. `files.import_listing` is dropped; the post-sync pass fills `native_id` only. The `mjimport` listing classifier is not needed.
  Rationale: The implementing worker found that picker membership depends on inputs outside each session's file: Codex's `state_5.sqlite` rows and history indexes (`go/internal/mjimport/import_codex.go` ~253–365), whether any OpenCode database exists (`import_opencode.go` ~28–70), and the Claude picker's 50-session limit (`import_claude.go` ~179–222). Those change without the index row changing, so no per-row stored verdict can stay correct, and any daemon-side copy of the listing rules drifts — which is what review kept finding. The scan that draws the Import list already knows exactly what it lists, including profiles the daemon cannot see. Sending its keys makes the search exact by construction, and the daemon keeps ranking and paging in SQL.
  Date/Author: 2026-12-15, Claude (parent session), after the implementing worker's Milestone 2 report.

- Decision (2026-12-15): Native ID storage needs a definitive answer. Add an error-aware form of each adapter's native-ID computation that reports whether the ID came from a successful read of the source or from the path fallback taken after a read failed (Codex rollout header, Muse first stream, DSH native generation header, legacy OpenCode JSON, DSH ACP record); keep `Adapter.NativeID` as a thin wrapper over it so there is still one owner, and expose the error-aware form through `mjimport` next to `NativeSessionIDFromPath`. The post-sync pass stores only definitive IDs and leaves `native_id` NULL (retried on a later pass) after a read failure. Path-only harnesses are always definitive.
  Rationale: The implementing worker found that the current `NativeID` silently falls back to a path-derived guess when the read fails (`go/internal/brokksessionwiki/adapters_codex.go` ~314, `adapters_muse.go` ~138, `adapters_dsh_native.go` ~253). Storing that guess would record a wrong ID permanently, since restoring access does not change the index row.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision (2026-12-15): "Search never reads sources" in this plan covers the native ID and Import membership. It does not change the shipped child classification of tabbed search (`tabChild`/`childDecision` in `go/internal/sessionwiki/sessionwiki_search_tabs.go`), which keeps its process-wide memo and post-sync warm-up and may read a source on a memo miss.
  Rationale: That classifier and its warm-up were designed, reviewed and shipped with the sort toggle; replacing it with indexed `kind` would change established child visibility and is outside this issue.
  Date/Author: 2026-12-15, Claude (parent session).

- Decision (2026-12-15, user's choice at the review check-in; supersedes the background post-sync pass of Milestone 2): The indexer's sync computes `native_id` itself. For a new or changed session it calls the adapter's error-aware native-ID function right after parsing and writes the definitive ID with the row (NULL after a failed read). For unchanged rows that still have NULL `native_id`, the sync fills them as it enumerates them, within its bounded work, using the revision it already holds, so an ID is only written for the revision the row records. Muse and Grok parse before the writer lock, so their IDs are resolved there before the lock is taken. The background pass, its source catalog, before/after token checks, conditional-update and refresh-publication machinery are deleted; the sync's own completion publication refreshes open searches.
  Rationale: The separate pass drew six review findings in three rounds (no refresh signal, concurrent-commit abort, write lock during reads, revision binding, adapter-wide inventory, newer-schema write refusal), all because it was a second writer rediscovering what the sync already knows. Inside the sync each of those holds by construction. Measured cost of the first sync after upgrade on the owner's index: about 23 MiB of Codex rollout headers (1,083 rollouts; 334 ms in a quick Python read; Go timing to be measured).
  Date/Author: 2026-12-15, Claude (parent session).

- Decision (2026-12-15): The dashboard sends its Import list only for Import- and Archived-tab searches, and the tabbed search route's request-body limit is sized for that list (comment states the size per entry and the count it allows) instead of inheriting the server's 128 KiB default.
  Rationale: Review found about 1,900 entries exceed 128 KiB; the owner has about 1,300 native sessions.
  Date/Author: 2026-12-15, Claude (parent session).

## Outcomes & Retrospective

2026-12-15, shipped to master (5b7434d). The index stores each native session's ID (`files.native_id`) and the change token it was read under (`native_id_token`); the indexer's own sync fills and retries it from the adapters' error-aware native-ID reads, keeps a known ID until a definitive read replaces it, and never stores a filename guess after a failed read. One identity key (`core.NativeIdentityKey`: literal ID, Muse Native folded into Muse) governs ownership, child pruning, adoption, Import membership, copy grouping and joins. The dashboard's Import list owns Import membership for tabbed searches (sent in a POST body, deduplicated, no size cap); older dashboards' GET keeps the released admission rules. ID lookup uses one ordered rule (exact SessionWiki ID, literal native ID, SessionWiki prefix, then case-insensitive UUID/`ses_` prefix), applied after visibility filtering. DSH, Muse and legacy OpenCode sessions are now searchable and joinable on the Import tab.

Not done: Milestone 5's end-to-end dashboard check never ran in a properly isolated instance (the first attempt wrote to the shared SessionWiki index; cleaned up, see Surprises). Tracked limitation: a session swapped for another conversation between the parse and the ID read and then deleted can be archived under the wrong ID (#2158, parsers should return the ID from the bytes they read). Superseded searches stopping promptly landed separately (#2154).

Lessons: the separate post-sync backfill pass and every daemon-side copy of a dialog decision (Import eligibility, Live admission) drew review findings round after round; each was resolved by giving the fact one owner (the sync for the ID, the dashboard's list for membership, one key for identity). A named `--instance` does not isolate the SessionWiki index or harness homes.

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

Milestone 2 fills the ID. Remove `import_listing` from Milestone 1's schema repair, row readers and `SessionRow` (it was never released, so no compatibility is needed beyond keeping the repair idempotent on an index that already gained it during development: leave an existing column alone, just stop writing or reading it). In `go/internal/sessionwiki`, add one background pass that, for live rows (`archived_at IS NULL`) whose `native_id` is NULL and whose tool is a native harness, calls `mjimport.NativeSessionIDFromPath` and writes the literal ID. A source that cannot be read leaves the column NULL and is retried on a later pass, without a WARN on every pass. Run the pass on the indexer's background loop after a sync completes, the same way the child-check warm-up runs (see `RunWarm` in `go/internal/sessionwiki/sessionwiki.go` and its start from the daemon run loop), and follow the same rules: no upgrade admission, stop between rows on the daemon's shutdown context or while an upgrade is draining (`core.UpgradeIsDraining`), write in bounded batches so no write transaction holds the index for long, and log one INFO line per pass that did work. Sharing the warm-up's loop is fine if that keeps one owner of post-sync work.

Milestone 3 switches readers to the stored ID. `brokksessionwiki.ResolveWikiNative` gains `dsh` and `muse` tool mappings and canonicalises Muse and MuseNative to the Muse harness; it prefers a stored ID when one is given and keeps its path-derived fallback for NULL rows (rows the Milestone 2 pass has not reached yet). In `go/internal/sessionwiki/sessionwiki_search_tabs.go`, classification selects `f.native_id` and passes it to the resolver, and uses the result for the native-ID prefix search (lowercase only for the comparison), for duplicate-copy grouping (`copyOf`), for the archived-copy-of-importable rule, and for ownership. `wikiRow` sets `client.WikiRow.NativeID` from `SessionRow.NativeID` when present. `SessionRow.MarshalJSON` serialises the stored ID as `native_id`. Native prefix resolution in `index_query.go` matches `native_id` (with the old path scan only for NULL rows). History exact-ID ranking (`sessionwiki_history.go` around line 362) compares the lowercased stored ID. In `go/internal/tui/resume.go`, build the Import list's native index with Muse canonicalised the same way. Finally make child identity harness-qualified: key `topLevelSnapshot.childNativeIDs` by the same `(harness, native ID)` identity as `store.NativeConversationKey` and pass the row's harness and stored ID into `ownsIndexedChild`; keep `isChild`'s filename UUID check as it is (it only decides whether to probe a source).

Milestone 4 makes the dashboard's Import list the owner of Import membership. The dashboard already holds that list: the TUI builds its Import rows from the native scan (`go/internal/cli/import_dashboard.go` around line 289, rows keyed by harness and native ID in `go/internal/tui/resume.go`). For an Import-tab or Archived-tab search, send the `(harness, native ID)` pairs of the current Import list with the request. The tabbed search is used only by the TUI, so change its transport to carry this set in a request body (for example a POST of the existing search route, or a new tabbed-search route with a JSON body); keep the existing untabbed GET for the web viewer and agent search_history unchanged and compatible. Muse and MuseNative pairs use the Muse harness. In `go/internal/sessionwiki/sessionwiki_search_tabs.go`, the Import tab admits a row only when `brokksessionwiki.ResolveWikiNative` (preferring the stored `native_id`) gives a `(harness, ID)` in the sent set, in addition to the existing top-level and ownership rules; the Archived tab's rule that hides archived copies of importable conversations, and the copy grouping, use the same set. When the dashboard's scan has not finished, send what it has; the dialog already shows the scan in progress. Remove the daemon-side listing heuristics this replaces (the supported-harness and local-checkout guesses in `tabAdmitsSession` for the Import tab), and do not add a `mjimport` listing classifier. Search never reads sources for the native ID or Import membership (child classification keeps its existing memo and warm-up).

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

In `go/internal/sessionwiki`, extend `TestFullTextSearchPageLimitAndRecentSessionOrder` (`sessionwiki_queries_test.go`): on the Import tab at limit 1 with a sent Import set, a word from a DSH ACP session and from a Muse session in the set finds that session; index rows whose `(harness, ID)` is not in the set (Codex history-only, Antigravity IDE, DSH CLI directories, Claude sessions beyond the picker's list) never take the slot; a legacy OpenCode JSON session in the set is admitted; pasting a DSH or Muse native ID finds it; a Claude sub-agent and a Codex top-level session sharing a UUID do not hide each other. Extend the warm-up/indexer test so the post-sync pass fills `native_id` for a pre-existing NULL row, leaves an unreadable source NULL, and refills it after the indexer rewrites a changed row. Add a case where a Claude transcript that the dashboard's list does not hold (for example a non-interactive one) never appears on the Import tab, and its retained archived copy is not hidden from Archived. Extend the server/client route tests for the tabbed search's request body, and keep the untabbed GET's existing tests unchanged.

In `go/internal/tui`, extend the resume dialog tests so a MuseNative profile's scan row joins a `muse` index hit.

End to end (Milestone 5): a named instance alone is NOT isolated. It shares the SessionWiki index at `~/.local/share/sessionwiki/index.db` unless `SESSIONWIKI_DATA` is set, and a fresh instance discovers the real harness homes at startup. A run on 2026-12-15 wrote to that shared index this way (see Surprises & Discoveries). Before any retry, set `SESSIONWIKI_DATA` to a new scratch directory, write the instance's config so its profiles point only at fixture homes (and confirm startup does not add discovered profiles), and check with `lsof` that no other process has either index open. Build with `go/scripts/build.sh`, then start the instance with the default-instance variables cleared:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID SESSIONWIKI_DATA=<scratch dir> go/bin/mj --instance <fresh name> daemon status

point it at a home containing a DSH ACP record and a Muse session (copy small fixtures into the instance's configured profile homes), wait for the index sync, open the dashboard, open the Sessions dialog (Ctrl+\ then g), switch to Import, type a word from the DSH session, and observe it listed and importable. Stop the instance afterwards with `mj --instance native-id-test daemon stop` and confirm its PID exited.

Performance acceptance: on the real index read-only, a warm Import search must not be slower than before this change (record before/after for the words `review` and `the`), and a trace of a warm search must show no `openat`/`stat` of native session files.


## Idempotence and Recovery

The column repair is idempotent: it adds `native_id` only when missing. The backfill only touches rows whose `native_id` is NULL and can be interrupted and resumed. If something goes wrong, the old path-derived behaviour remains for NULL rows, so clearing the column (`UPDATE files SET native_id = NULL`) on a test index returns to today's behaviour. Never run that against the live index.


## Artifacts and Notes

Muse native-ID lookup now checks `Lstat` and reads only regular files; a symlink and FIFO are not opened. The index and SessionWiki suites, daemon wiki/ResumeCandidates/SessionText, client/server wiki routes, TUI Resume/Golden, cross-platform vet, gofmt and lint passed after this change. No daemon or instance was started.

The tabbed request includes deduplicated Import keys only for Import and Archived, and its authenticated route has no fixed body limit. A 50,000-entry request above 3 MiB passes the in-process route test; an empty Suspended request and legacy untabbed GET remain valid.

Revision after the review check-in: merged upstream cancellation (`5972a0df4`) and moved definitive native-ID computation into sync, including unchanged NULL rows and pre-lock reads for aliased shared stores. Removed the separate backfill writer, source catalog and its post-sync-only refresh follower. A strictly read-only Go measurement of the specified index and Codex source headers found 1,083 paths, all definitively identified, in 719 ms; this is header-read time, not a full sync or a controlled cold-cache benchmark. Evidence: `mj2152-sync-header-timing.log` in the worker report directory.

Review round 1: the post-sync native-ID pass now runs before child-cache warming and publishes the existing sync status when it writes IDs. The dashboard keeps that same watch open after sync completion; backfill publications refresh searches, including when status updates coalesce during a later sync. Source reads run outside transactions; a one-row `BEGIN IMMEDIATE` conditionally updates only the same index row and change token, eliminating snapshot upgrades and avoiding a write lock during source I/O. SQLite busy/locked rows are deferred while later rows are attempted. Tests use an isolated index and mock HTTP only; no daemon or instance was started.

Review round 2: resume builds reuse an immutable Import membership cache until profile, history or live-state inputs change. Child pruning reads `files.native_id`, including for archive copies when an indexed row exists. Backfill checks the indexer's file token per candidate, and inventories only shared stores containing candidates, before and after extracting IDs; it then conditionally writes only unchanged index rows. Sync captures source membership without another filesystem walk. All source checks run outside SQLite write transactions; changed or unreadable sources are left for a later sync and pass.

Milestone 5 remains incomplete. Repeated warm read-only whole-query timings on the specified measurement index, using an index-derived approximation of the Import set, have median `review` 597.6 ms before / 571.5 ms after and `the` 1.962 s before / 1.887 s after (three warm samples each). Logs: worker report directory `mj2152-before-repeat.log` and `mj2152-after-repeat.log`. The fixture dashboard was opened, but the search and source-access trace were not completed after the isolation failure described above; its daemon PID 3866074 exited and its tmux server was stopped.

Milestone 4: build; full index and SessionWiki suites; TUI Resume/Golden, importer, client/server Wiki/SessionText and CLI Wiki/Resume tests passed. The daemon Wiki fixture needed the newly required Import set and passed on rerun. Linux/macOS/Windows vet, gofmt and lint passed; added route/body, Muse join, membership and retained-copy cases passed. The dashboard derives membership in its background row build and refreshes the active search when the set changes. Evidence: worker report directory (`mj2152-m4-*.log`).

Milestone 3: full build and `brokksessionwiki` tests, TUI Resume/Golden, `mjimport`, and daemon Wiki/ResumeCandidates passed; SessionWiki's full test output was interrupted by the host `tee` panic, and its direct rerun identified two fixture/fallback failures that passed when rerun after correction. Added focused stored-ID and cross-harness coverage passed. Linux/macOS/Windows vet, gofmt and golangci-lint passed. Evidence is in the worker report directory (`mj2152-m3-*.log`).

Before Milestone 3, real index read-only Import search baseline (empty ownership fixture, limit 50): `review` cold 5.984 s, warm 566.6 ms; `the` first 4.985 s, warm 1.919 s. These measure the whole query, not just classification. Evidence: `.mj/agents/0d71c753c1561d9b35057073e38d8383/mj2152-baseline.log`.

Milestone 2: `scripts/go-dev build ./...`, full `brokksessionwiki` and `sessionwiki` tests, Linux/macOS/Windows vet, Go 1.27 gofmt, and golangci-lint passed. The focused sync test covers literal IDs, a missing source and retry. The first version used a deferred SQLite snapshot per source; review replaced it with a one-row immediate conditional update after reading the source, so a concurrent rewrite invalidates the candidate and busy rows are deferred to the next pass. An unused helper found by lint was removed and lint passed on rerun.

Milestone 1: `scripts/go-dev build ./...`, the full `brokksessionwiki` and `sessionwiki` suites, Linux/macOS/Windows vet, the Go 1.27 `gofmt -l internal`, and the listed golangci-lint packages passed. The focused schema repair and append/rewrite tests also passed.


## Interfaces and Dependencies

At the end of Milestone 2, `brokksessionwiki.SessionRow` has a field `NativeID *string` (serialised as `native_id`), every row rewrite clears `native_id`, and `import_listing` is no longer read or written.

At the end of Milestone 3, `brokksessionwiki.ResolveWikiNative(tool, path string, nativeID, harness *string) (core.HarnessKind, string, bool)` keeps its signature, maps `dsh` and `muse`, and returns `core.HarnessKindMuse` for both Muse profiles.

At the end of Milestone 4, the tabbed search request carries the dashboard's Import list as `(harness, native ID)` pairs, and the daemon admits Import rows only from that set; there is no daemon-side copy of the importer's listing rules.
