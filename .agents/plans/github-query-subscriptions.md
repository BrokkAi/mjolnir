# Subscribe a session to a GitHub search query

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It must be maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: BrokkAi/mjolnir#1835. Deferred follow-up: BrokkAi/mjolnir#1836 (free text matched in comments).


## Purpose / Big Picture

Today an agent session in Mjolnir can call the `gh_subscribe` tool to follow one existing GitHub issue or pull request (PR). After that, the session receives a notification in its mailbox for each new comment, review, or merge/close/reopen on that item. There is no way to say "tell me when someone opens a new issue" or "tell me when an issue gets the `bug` label".

After this change, a session can call `gh_subscribe` with a `query` instead of a `target`. The query uses GitHub's search syntax, for example `repo:BrokkAi/mjolnir is:issue author:alice label:bug "crash"`, or it can be a GitHub search URL copied from the browser. Each time an issue or PR in that repository starts to match the query, the session receives one mailbox notification. That covers a new item that matches, and an existing item that changes so that it now matches (for example, a label is added or a closed issue is reopened). We call this "entering the result set". With `follow: true`, each matching item is also followed for comments, exactly as `gh_subscribe(target)` would do. Two new tools, `gh_unsubscribe` and `gh_subscriptions`, cancel and list query subscriptions.

To see it working: in an isolated Mjolnir instance, start a session on a GitHub repository and have the agent call `gh_subscribe(query: "is:issue label:bug")`. The tool returns a subscription id such as `ghq-1` and a plain-English interpretation of the query. Once the subscription is active, adding the `bug` label to an issue makes a notification like this appear in the session:

    Issue #1840 now matches your GitHub query ghq-1: "Crash when resizing"
    Opened by alice.
    ...

The integration tests in `mj-github-watch/src/service.rs` show the same thing against a fake GitHub server.


## Progress

- [x] (2026-12-07 18:40Z) Design agreed with the user. Issues #1835 and #1836 filed.
- [x] (2026-12-07 19:30Z) Code map gathered (see Context and Orientation).
- [x] (2026-12-07) Milestone 1: query language (parser, matcher, interpretation text, golden tests).
- [x] (2026-12-07) Milestone 2: store schema (revision 187, breaking after review) and data access (facets, history cursor, query subscriptions).
- [x] (2026-12-07) Milestone 3: watcher (facet recording, history read, activation, match detection, follow, poll set).
- [x] (2026-12-07) Milestone 4: mailbox event type, rendering, relay protocol 110 and the older-worker text path. Landed before Milestones 2 and 3 because the store builds the event.
- [x] (2026-12-07) Milestone 5: tool surface (`gh_subscribe` query form, `gh_unsubscribe`, `gh_subscriptions`) and daemon wiring; user documentation in `docs/src/content/docs/github-watch.md`.
- [x] (2026-12-07) Review fixes: pending/active redesign (no activation step; `change` new/entered/unconfirmed), query normalization round trip and login validation, history completion with ties (`history_complete`), revision 187 classified breaking.
- [x] (2026-12-07) Review round 2 fixes: issues-feed registration probe, anonymous fallback for all feed reads, separate history loop, Unicode-safe free text.
- [ ] Milestone 6: validation in an isolated instance; review; commit and push.


## Surprises & Discoveries

- Observation: the stored item snapshot only starts when a repository is first watched, so it cannot say whether an older item matched a query at the moment a subscription began.
  Evidence: `github_repo_cursor` in `mj-store/src/database/github_watch.rs` creates the cursor with `updated_at = watch_started_at = reconciled_through = now`; items not updated since then were never read.

- Observation: `github_seen_items` keeps the full body, but not labels, assignees, or open/closed state.
  Evidence: columns in `mj-store/src/database/schema.rs` around line 2228; `parse_github_item` (`mj-github-watch/src/service.rs:1425`) drops those fields from the raw JSON.

- Observation: workers, not the daemon, render mailbox events, and a worker can be older than the daemon. Each event type therefore declares the minimum relay protocol that can render it; older workers get text that the daemon renders.
  Evidence: `MailboxEventBody::minimum_relay_protocol` (`mj-core/src/mailbox.rs:342`), used by `RelayCommand::minimum_protocol` (`mj-core/src/relay/snapshot.rs:335`); the comment there says "a report that carries them reaches it as text rendered here".

- Observation (review): reporting only items created after the cutoff when the history read finished lost every existing item that started to match while it ran, and a feed page committed between the cutoff and the insert was never compared. Evidence: the review of da4cde027..823dd833b; covered now by `pending_subscription_reports_items_that_start_to_match_during_the_history_read` and `subscribing_reports_matches_committed_between_the_cutoff_and_the_insert`.

- Observation (review): `history_through >= history_until` is not completion. A full page ending at `history_until` can leave tied items on the next page. Evidence: `history_is_complete_only_after_its_range_is_read_through_ties_at_the_end`.

- Observation (live check): GitHub's issues endpoint returns nothing for a `since` on 1970-01-01, so a history read that began at the epoch found an empty first page, counted it as complete, and stored nothing; a comment on an old issue was then reported as a new issue. Evidence, 2026-12-07: `gh api 'repos/BrokkAi/mjolnir/issues?state=all&sort=updated&direction=asc&per_page=100&since=…'` returned 0 items for `since=1970-01-01T00:00:00Z` and `1970-01-01T00:00:01Z`, and 100 for `1970-01-02T00:00:00Z` and `2007-01-01T00:00:00Z`. The history now starts at `2007-01-01T00:00:00Z`, and the fake server in the tests refuses a 1970-01-01 `since` as GitHub does.


## Decision Log

- Decision (review round 2): registration probes the feed the watcher will read (`GET repos/{o}/{r}/issues?state=all&per_page=1`) under the session credential, with the public fallback, not the repository metadata.
  Rationale: a credential can read repository metadata without being allowed to read issues, while the poller then reads the feed with a repository credential and delivers titles and bodies.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision (review round 2): `GithubApi::get_json_or_public` is the one rule for reading feed pages: the credential first, then anonymously when it is denied (403/404/410), remembered for the rest of that API's reads. Main feed, reconciliation, history and the registration probe use it. Item timeline polling keeps its existing per-item fallback.
  Rationale: a public repository accepted at registration through the public fallback could otherwise stay pending forever when the repository credential is denied.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision (review round 2): history reads run in their own `history_loop` started by `run` beside the poll loop, sharing the stop token. Each pass takes repositories whose history was requested and is incomplete and that a live session subscribed, resolves credentials as the feed does, runs them `REPOSITORY_CONCURRENCY` at a time, resumes from stored progress, and backs off failures with the feed's schedule (`back_off_feed`). The poll cycle no longer reads history.
  Rationale: the poll stage waits for every repository before timelines run, so a long backfill (rate-limit waits included) delayed unrelated comment and review notifications. Page commits from both loops serialize in the store and advance separate cursor fields. Test: `a_held_up_history_read_does_not_delay_timeline_notifications`.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision (review round 2): free-text terms are tokenized first and lowercased per token, only when compared. `normalized()` and `interpretation()` keep the user's spelling, and a lone `OR`/`AND`/`NOT` term is quoted.
  Rationale: `İstanbul` lowercases to a string with a combining mark, which re-tokenizing splits, so the stored query changed meaning.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision (review revision, supersedes the activation rules in the earlier decisions on the history read and on the last history page): a subscription has no activation step. Every query subscription of a repository is evaluated on every stored write, pending or not. `active` versus `pending` is read only from the repository cursor's `history_complete`, which is the one owner of that fact. A write reports a match when the item's `updated_at` is not before the subscription's `created_at` and its new state matches, as `entered` (the stored earlier state is known and did not match), `new` (earlier state unknown and the item was created at or after the cutoff) or `unconfirmed` (earlier state unknown, item created before the cutoff). Inserting a subscription scans the repository's stored items updated since the cutoff in the same transaction. `GithubQueryMatch.created` became `change`.
  Rationale: the review found that entries during the history read were lost (activation reported only created items) and that matches committed between the cutoff and the insert were lost. Reporting unknown earlier state as `unconfirmed` makes the remaining uncertainty visible instead of dropping it, and removing the activation step removes a second owner of "is this subscription on".
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision: history is complete only when its range is proved read (a short page or an item past `history_until`), recorded in an explicit `history_complete` column, and a restart at `history_until` re-reads that second.
  Rationale: a full page whose last item is exactly at `history_until` left `history_through >= history_until` true while more tied items remained.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision: revision 187 is breaking, not compatible (supersedes the compatible classification above). It raises the minimum compatible revision to 187.
  Rationale: an older writer's `/clear` would not delete query subscriptions, and an older feed writer would leave facets stale. Revision 187 is unpushed, so it is changed in place.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision: `author:` and `assignee:` values must be GitHub logins (letters, digits, hyphens, optionally ending in `[bot]`, or `app/<slug>`), repository parts use letters, digits, `-`, `_` and `.`, and `normalized()` quotes labels whenever bare text would be read differently. Every accepted input in the golden parses back to the same normalized text.
  Rationale: the stored query text is the only representation, so it must round-trip.
  Date/Author: 2026-12-07, Claude (implementer), from the parent's review ruling.

- Decision: the extended `SubagentToolAction::SubscribeGithub` and the two new actions are not gated by a relay protocol check.
  Rationale: the daemon speaks the worker's relay protocol and a worker never runs a newer protocol than its daemon, so only a worker at protocol 110 or later can send the new forms, and it can only be served by a daemon that decodes them. An older worker's `{"target": ...}` still decodes (`target` is now optional, `query` and `follow` default), and the item form serializes exactly as before (test `subscribe_github_keeps_the_item_encoding_and_adds_the_query_form`).
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: subscribing to the same query again (same session, repository, normalized query and `follow`) returns the existing subscription. `gh_unsubscribe` and `gh_subscriptions` take the default delegation admission; only the idempotent `SubscribeGithub` runs without it.
  Rationale: a request replayed after a daemon handoff must not create a second subscription, and a replayed unsubscribe would report an error for work that had succeeded, so it has to wait for admission instead of repeating.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: the last history page and the activation of pending subscriptions commit in one transaction (`record_github_page` with `GithubFeedProgress::History`), and `activate_github_query_subscriptions` is private to the store.
  Rationale: a separate activation transaction left a window in which an existing item could start to match between the last history page and activation, unreported. One transaction closes it and removes the "known gap" for that window; only changes during the history read itself remain unreported.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision (superseded by the live-check observation above: the history starts at `2007-01-01T00:00:00Z`): the history read starts at `1970-01-01T00:00:01Z`, not `00:00:00Z`.
  Rationale: the feed reader steps back one second to overlap its range, so the first request would otherwise ask GitHub for a time before the epoch.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: `load_github_watched_repositories` is unchanged. A separate `load_github_query_subscribers` feeds the poll set, which adds repositories of live sessions with query subscriptions to the repositories whose main feed is read.
  Rationale: `load_github_watched_repositories` only selects repositories whose item timelines are polled; a query subscription needs the issues feed, which is the other poll set. Adding query repositories to the timeline set would poll nothing.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: the single-item hydrate path (`hydrate_item`) records through the same match decision as a feed page (`observe_github_seen_item`).
  Rationale: it overwrites an item's stored state; without the decision, a state that enters a result set through hydration would be the baseline for the next feed read and never reported.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: an item stored with no facets is not evaluated against a subscription's previous state (the subscription is skipped for that item), and an item whose feed JSON has no `state` is stored without facets.
  Rationale: a missing previous state cannot say whether the item matched, and guessing either way gives a false event or a lost one. Production items always carry `state`; only older rows and test fixtures lack it.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: match queries locally against the per-repository issues feed the watcher already polls, not with GitHub's search API, saved searches, or RSS.
  Rationale: the feed already reads every new or changed issue and PR, so matching costs no extra API calls. The search API has a separate, low rate limit (about 30 requests per minute per token) and an index that lags behind changes. GitHub has, as far as we know, no public API for saved searches and no RSS feed for issue search results. Keeping one reader of item state also follows the project rule of one owner per fact.
  Date/Author: 2026-12-07, agreed with the user.

- Decision: notify when an item enters the result set, not only when a matching item is created.
  Rationale: the user chose saved-search behaviour. Queries on labels, assignees, or state would otherwise miss most of what users expect.
  Date/Author: 2026-12-07, user.

- Decision: version 1 supports single-repository queries only, with free text matched in the title and body. Organization-wide queries are out of scope; comment text is deferred to #1836.
  Rationale: the user does not need organization-wide queries. Comment matching needs a second feed and can come later.
  Date/Author: 2026-12-07, user.

- Decision: decide "entered the result set" by comparing each item's previous stored state with its new state, inside the database transaction that records each feed page (`record_github_page`). To make the previous state always known, the feed stores labels, assignees, and open/closed state for every item, and a repository's full history is read once, the first time a query subscription needs it.
  Rationale: this is exact for every field, including body edits, and needs no per-subscription list of matching items. The other options were: (a) fetch the current result set when subscribing, which leaves a gap for items that change during the fetch; and (b) rebuild an item's earlier state from its timeline, which cannot see body edits. Putting the comparison in the page-commit transaction puts it at one serialized decision point: a page is committed either before a subscription becomes active (and becomes part of its baseline) or after (and is compared), so the race cannot happen.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: a query subscription becomes active in the same transaction that finds the repository's history complete: at registration if the history is already complete, otherwise when the history read finishes. Only updates with `updated_at` at or after the subscription's creation time are reported. When a pending subscription activates, matching items created after the subscription was registered are reported.
  Rationale: the first rule stops reports of changes that happened before the user subscribed, even when the repository's feed has been idle for a while. The second rule means a new item is never missed while the history read runs. One known gap remains: an existing item that starts to match while the subscription is pending is not reported. This happens only during the one-time history read for a repository.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: store the query text, not a parsed form. Parse it again whenever it is loaded.
  Rationale: one representation, and no stored JSON format to evolve. The parser is deterministic.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: deliver matches as a new mailbox event type, `GithubQueryMatch`, with its own relay protocol revision. Workers below that revision receive text rendered by the daemon.
  Rationale: this is the existing pattern for new event types (see Surprises). Plain text sent from the daemon would bypass the shared escaping of untrusted GitHub content in `render_mailbox_events`.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: `gh_unsubscribe` and `gh_subscriptions` cover query subscriptions only. Item subscriptions keep their current life cycle (removed by `/clear` and session deletion).
  Rationale: a query subscription has no natural end, so it must be cancellable. Unsubscribing from items was not requested.
  Date/Author: 2026-12-07, Claude (parent).


## Outcomes & Retrospective

Not started.


## Context and Orientation

Terms used in this plan:

The daemon is the long-running Mjolnir server process (`mj daemon-run`). It owns the SQLite database (the "store"), the session records, and background services such as the GitHub watcher. A worker is a separate process, one per agent session, that runs the agent harness. A worker can be older than the daemon because it keeps running when the daemon is upgraded. The relay protocol is the versioned request format the daemon uses to talk to workers. Each worker accepts exactly one protocol version, and the daemon speaks the worker's version.

The mailbox is how Mjolnir puts notifications into an agent's context. A producer (such as the GitHub watcher) writes a `MailboxEvent` with a structured `MailboxEventBody` (`mj-core/src/mailbox.rs`) into an outbox table, the daemon delivers it to the worker, and the worker turns it into text with `render_mailbox_events`. Rendering marks GitHub content as untrusted, because anyone on GitHub can write it.

The GitHub watcher lives in `mj-github-watch/src/service.rs`. Its loop (`run`, then `poll_cycle_with_backoff`) works out which repositories to poll: the repositories of live sessions (`sessions_by_github_repo`), plus repositories that have item subscriptions (`database::load_github_watched_repositories` in `mj-store/src/database/github_watch.rs`). For each repository, `acquire_repository` reads `GET repos/{owner}/{repo}/issues?state=all&sort=updated&direction=asc&since=…` page by page. This list is called "the feed" here. It returns issues and PRs (PRs have a `pull_request` key), with labels, assignees, state, author (`user.login`), title, and body. Each page is converted by `parse_github_item` and stored by `database::record_github_page` in `github_seen_items`, in one transaction that also advances the repository's cursor. The cursor (`github_watch_cursors`) records how far the main feed has read (`updated_at`), when watching started (`watch_started_at`), and how far `reconcile_repository` has re-read (`reconciled_through`). Reconciliation re-reads the feed about an hour later to recover items skipped when many updates share one timestamp. Every write to `github_seen_items` keeps only the newer state (`WHERE julianday(excluded.updated_at) >= julianday(github_seen_items.updated_at)`).

Item subscriptions are rows in `github_watch_subscriptions` keyed by (owner, repo, number, session_id) with a role (`Creator` or `Participant`). `subscribe_session_at` (`service.rs:114`) handles `gh_subscribe(target)`. It checks the session may own subscriptions (top-level sessions and orchestrators; `is_subscription_owner` and `resolve_subscription_owner`), refuses sessions started with `--no-github-events` and refuses when GitHub Watch is disabled, loads the item with the session's GitHub credentials (and falls back to no credentials for public items), and commits a `Participant` registration with `database::commit_github_watch_registration`. That registration is guarded by the session's clear ordinal (a counter that `/clear` increments), so a registration started before `/clear` cannot land after it. `/clear` deletes the session's subscriptions in `clear_github_subscriptions_with` (`github_watch.rs:7-25`). Session deletion removes them through triggers that `mj-store/src/database/schema.rs` installs (around lines 4400-4418).

The tool path is: the tool's schema and description in `mj-worker-mcp/src/util_mcp.rs` (`definition("gh_subscribe")`, around line 96); the capability-to-tool-name table in `mj-core/src/util_mcp.rs` (`UtilMcpCapability::GithubSubscribe`, around line 63); the worker handler in `mj-worker/src/worker_runtime/util_mcp/mod.rs` (around line 97), which sends `mj_core::subagent::SubagentToolAction::SubscribeGithub { target }` (`mj-core/src/subagent.rs` around 506, with its wire form and tool-name mapping nearby) to the daemon; and the daemon, which handles it in `mj-daemon/src/server_runtime/api.rs` (around 1832-1844, calling the export at 577-590) and calls `mj_github_watch::service::subscribe_session_at`. The result type is `GithubSubscribeResult` (`service.rs:96`).

Schema changes are revisions in `mj-store/src/database/schema.rs`, applied as an `if version < N` ladder. The current revision constant is in `mj-store/src/database.rs` (around lines 44-47; 186 when this plan was written). Read `.agents/docs/schema-migrations.md` before adding one. Every revision must be marked compatible or breaking, with a reason.

The existing GitHub watcher tests are in `mod tests` at the bottom of `mj-github-watch/src/service.rs`. They run against a fake GitHub server built with axum (`start_fake_github`, routes declared around line 2111) and an isolated store (`run_isolated_child`). The mailbox rendering golden test is `golden_mailbox_agent_context` in `mj-core/src/mailbox.rs`, with expected text in `mj-core/tests/golden/mailbox-events.txt`.


## Plan of Work

### Milestone 1: query language

Create `mj-github-watch/src/query.rs` (declare it in `mj-github-watch/src/lib.rs`). It holds a parser, a matcher, and an interpretation renderer. It makes no network or database calls.

`parse_github_query(input: &str, default_repo: Option<(&str, &str)>) -> Result<GithubQuery>` accepts either search text or a URL. For a URL (`https://github.com/...`), read and percent-decode the `q` parameter (`+` means a space). A URL of the form `https://github.com/{owner}/{repo}/issues?q=…` or `/pulls?q=…` supplies the repository, and if `q` has no `is:issue`/`is:pr`/`type:` term, `/issues` implies `is:issue` and `/pulls` implies `is:pr`. A URL without a repository path (`https://github.com/issues?q=…`) needs `repo:` in `q`. Split the text into terms on whitespace, keeping double-quoted phrases together. Supported terms, all case-insensitive in the qualifier name:

- `repo:owner/name`: exactly one. If missing, use `default_repo`; if there is none, fail with "add repo:owner/name; this session does not have exactly one GitHub repository". A URL repository and a different `repo:` term is an error.
- `is:issue`, `is:pr`, `type:issue`, `type:pr`: item kind. Conflicting kinds are an error.
- `is:open`, `is:closed`, `state:open`, `state:closed`: item state. Conflicting states are an error.
- `author:login` and `-author:login`. At most one positive `author:`.
- `label:name` (repeat for "has all"), `label:a,b` (has any of these), `-label:name`, `no:label`. Label names may be quoted: `label:"good first issue"`.
- `assignee:login`, `-assignee:login`, `no:assignee`. At most one positive `assignee:`.
- `sort:…`: accepted and ignored, because order does not matter for notifications. The interpretation says it was ignored.
- `in:title`, `in:body`, `in:title,body`: restrict where free text is matched (default: title and body). `in:comments`, or any list containing `comments`, fails with "matching text in comments is not supported yet (BrokkAi/mjolnir#1836)".
- Any other bare word or "quoted phrase" is free text. Every word and phrase must appear.
- Anything else fails with one message that names the unsupported term and lists the supported qualifiers. This covers other qualifiers (`org:`, `user:`, `milestone:`, `created:`, `is:merged`, `mentions:`, …), negated free text (`-word`), boolean `OR`/`AND`/`NOT`, and parentheses. Never drop a term silently.

`GithubQuery` stores the owner, repo, and these constraints, plus `fn interpretation(&self) -> String`, a plain-English sentence such as `open issues in BrokkAi/mjolnir by alice with label "bug", containing "crash" in the title or body (sort:updated-desc ignored)`, and `fn normalized(&self) -> String`, a canonical query text.

`GithubItemState` is the input to matching, and is built from the raw feed JSON or from the stored row plus facets: kind, state (open or closed), author, labels, assignees, title, body. `GithubQuery::matches(&self, item: &GithubItemState) -> bool` compares logins and labels without regard to case. Free text is matched as whole words, ignoring case: split title and body into words on any character that is not alphanumeric (Unicode-aware, `char::is_alphanumeric`), lowercase them, and require each query word to appear and each phrase to appear as consecutive words.

Test (golden): add `mj-github-watch/tests/golden/github-query-interpretations.txt` and one test in `query.rs` that runs a fixed list of inputs through the parser and writes, for each, either the normalized text and interpretation or the exact error message, then compares the whole output with the file. The list must include: a browser URL for `/issues` and one for `/pulls`; a URL with percent-encoding and `+`; quoted label names; `label:a,b`; every error case above; a Unicode phrase (for example `"naïve café"`); and `sort:` being ignored. A second golden section (or a second file) lists match results for a small fixed set of items × queries, including whole-word cases (`crash` does not match `crashes`; `"crash report"` matches only those words next to each other). Regenerate with `MJ_UPDATE_GOLDEN=1` if the repository's golden helper supports it; otherwise follow the existing golden helper used by `mj-core/src/mailbox.rs`.

### Milestone 2: store

Add one schema revision in `mj-store/src/database/schema.rs` and advance the revision constant in `mj-store/src/database.rs`. Mark it **compatible**, with this reason in a comment: the revision only adds a table, a side table, and nullable columns on `github_watch_cursors`; older daemons ignore them; downgrade is unsupported, and an older writer would only leave facets stale for a feature it does not know about. The revision:

1. Creates `github_seen_item_facets(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, updated_at TEXT NOT NULL, state TEXT NOT NULL, labels TEXT NOT NULL, assignees TEXT NOT NULL, PRIMARY KEY(owner, repo, number))`. `labels` and `assignees` are JSON arrays of strings. It is a side table, not new columns on `github_seen_items`, because the project's migration rules say not to append columns we read often after that table's large `body` column.
2. Adds `history_until TEXT` and `history_through TEXT` (both nullable) to `github_watch_cursors`. Both NULL means the full history has never been requested. `history_until` is the main-feed cursor when the history read started. `history_through` is how far the history read has got. History is complete when both are set and `history_through >= history_until`.
3. Creates `github_query_subscriptions(id INTEGER PRIMARY KEY, session_id TEXT NOT NULL, owner TEXT NOT NULL, repo TEXT NOT NULL, follow INTEGER NOT NULL, clear_ordinal INTEGER NOT NULL, created_at TEXT NOT NULL, active_from TEXT, query TEXT NOT NULL)`, with an index on `session_id` and one on `(owner, repo)`. `active_from` is NULL while the subscription waits for the repository history. Remove rows when the session is deleted, the same way `github_watch_subscriptions` rows are removed: extend the trigger in `schema.rs`, or use a foreign key with `ON DELETE CASCADE` if that table's sibling tables already do (match the existing pattern). Do not use `CHECK` constraints for any enumerated values.

Data access in `mj-store/src/database/github_watch.rs`:

- `GithubSeenItem` gains `facets: Option<GithubItemFacets>` (`state`, `labels`, `assignees`). `record_github_page` writes facets in the same transaction, with the same "keep only the newer state" condition as the item row. `GithubFeedProgress` gains `History(String)`, which advances `history_through` in that transaction.
- `record_github_page` gets a match hook. Before it overwrites an item row, it loads the previous row and facets. After the write, if the new state won the "newer" condition, it evaluates every active query subscription for that repository. For each subscription where `previous` did not match (or there was no previous row) and the new state matches, and the new `updated_at >= created_at` of the subscription, it enqueues a mailbox event in the same transaction, and, with `follow`, an item registration identical to `gh_subscribe(target)` (role `Participant`). To keep `mj-store` free of the query language, pass the evaluation in as a closure or trait object from `mj-github-watch` (for example `record_github_page(owner, repo, items, progress, &dyn GithubPageObserver)`), and have the closure return the events and registrations to write. Load the repository's active subscriptions inside the transaction so activation and matching see the same state.
- `insert_github_query_subscription(...)` inserts a row under the session's current clear ordinal (fail as `commit_github_watch_registration` does if the session was cleared or closed). If the repository's history is complete, set `active_from = created_at` in the same transaction. Otherwise leave it NULL and, if `history_until` is NULL, set `history_until = updated_at` and `history_through = '1970-01-01T00:00:00Z'` so the watcher starts the history read. Return the id and whether the subscription is active.
- `activate_github_query_subscriptions(owner, repo, observer)` runs in one transaction. If history is complete, it sets `active_from = created_at` on every pending subscription for the repository, and, for each one, enqueues an event for every stored item whose `created_at >= subscription.created_at` that matches now. Those are new items that appeared while the subscription waited.
- `list_github_query_subscriptions(session_id)` and `delete_github_query_subscription(session_id, id) -> bool` (only the owning session can delete).
- `clear_github_subscriptions_with` also deletes the session's query subscriptions. `load_github_watched_repositories` also returns repositories that have query subscriptions.

Test (integration, store against schema): a test that runs the new revision on a store at the previous revision that already holds `github_seen_items` and cursor rows, then checks the old rows are unchanged and the new columns are NULL. Use the existing migration-test pattern in `mj-store`.

### Milestone 3: watcher

In `mj-github-watch/src/service.rs`:

- Extend `parse_github_item` to fill `facets` from the raw JSON: `state`, `labels[].name`, `assignees[].login`. Build `GithubItemState` from a raw value or from a stored item plus facets in one helper, so both sides of every comparison use the same projection.
- Implement the page observer (Milestone 2) on top of `GithubQuery`. Parse each subscription's stored query text with `parse_github_query`; if a stored query no longer parses, log a warning with the subscription id and skip it. Do not delete it.
- Add a history stage for each repository that has a query subscription and an incomplete history. It calls `acquire_repository(owner, repo, from = history_through, until = Some(history_until), api, stop)`, with pages committed as `GithubFeedProgress::History`, so the read survives restarts and resumes where it stopped. Run it like `reconcile_repository`: after the main feed for that repository, and cancellable through the stop token. When the history becomes complete, call `activate_github_query_subscriptions`. Do not add a page or time limit; rely on the existing rate-limit handling (`wait_for_rate_limit`).
- In `poll_cycle_with_backoff`, treat a session with a query subscription as a live subscriber for its repository, so the repository is polled with that session's credentials when no project session covers it (the same choice made today for item subscriptions).
- Change `subscribe_session_at` (or add `subscribe_query_session_at` next to it) to take either a target or a query. For a query, apply the same ownership, `--no-github-events`, and "GitHub Watch disabled" checks; work out the default repository the same way the target path does; check that the repository is readable with the session's credentials (`GET repos/{owner}/{repo}`, with the same public fallback and error text style as items); then call `insert_github_query_subscription`. Return a result with `subscription_id` (`ghq-<id>`), `repository`, `query` (normalized), `interpretation`, and `status` (`active`, or `pending` with the note "reading the existing issues and pull requests in owner/repo; notifications start when that finishes").

Tests (integration, against the fake GitHub server and an isolated store), as a few scenario tests and not one test per rule:

1. History and new items: the fake repository has existing items, some matching `is:issue label:bug`. Subscribe; the subscription is pending; the poll reads history and activates it. No events for existing matches. Then add a new matching issue to the fake data and poll: exactly one event. Poll again with no changes: no event. Also, an item created after subscribing but before activation produces one event at activation.
2. Enters, stays, leaves, enters again: an existing non-matching issue gets the `bug` label (event); then gets a comment, which only changes `updated_at` (no event); then is closed with `is:open` in the query (no event); then is reopened (event).
3. Reconciliation re-read of an unchanged item produces no second event (run `reconcile_repository` over the same range).
4. `follow: true` registers the matched item, and a later comment on it is delivered through the existing timeline path.
5. `/clear` removes query subscriptions; `delete_github_query_subscription` stops further events; deletion by another session fails.

### Milestone 4: mailbox event

In `mj-core/src/mailbox.rs` add:

    GithubQueryMatch {
        subscription_id: String,   // "ghq-<id>"
        query: String,             // normalized query text
        item_kind: GithubItemKind,
        number: u64,
        title: String,
        author: String,
        body: String,              // truncated to MAILBOX_COMMENT_BODY_LIMIT like comments
        created: bool,             // true: a new item; false: an existing item that now matches
        #[serde(default, skip_serializing_if = "Option::is_none")]
        repo: Option<String>,      // same rule as the other GitHub variants
    }

Render it in `render_mailbox_event`, escaping title and body with the same helpers the GitHub comment variant uses. Header: `New issue #1840 matches your GitHub query ghq-1: "Title"` when `created`, otherwise `Issue #1840 now matches your GitHub query ghq-1: "Title"` (use `item_reference` for the reference, `PR` for pull requests). Body: `Opened by alice.` followed by the body excerpt. Context: `You subscribed with gh_subscribe(query: "<query>"). Cancel with gh_unsubscribe("ghq-1").` Transcript line: `Issue #1840 matches ghq-1: <short title>`. Check `mj-transcript/src/projection` for the per-variant handling the other GitHub variants have (the "External events" list), and add the same handling.

Add a relay protocol revision constant next to the others in `mj-core/src/relay` (for example `RELAY_GITHUB_QUERY_MATCH_PROTOCOL`), raise `RELAY_PROTOCOL_VERSION` to it, and return it from `minimum_relay_protocol` for the new variant. Follow the precedent of `RELAY_FINISH_FACTS_PROTOCOL` (`git log -S RELAY_FINISH_FACTS_PROTOCOL` shows every place that change touched, including any compatibility test). Workers below the new revision must receive the event as daemon-rendered text, the way older workers receive `SubagentFinished` reports with facts.

Tests: extend `golden_mailbox_agent_context` and `mj-core/tests/golden/mailbox-events.txt` with one created-issue and one now-matching-PR event (run with `TZ=UTC`). Extend the existing relay compatibility test that covers a newer event sent to an older-protocol worker, so it also covers `GithubQueryMatch`.

### Milestone 5: tool surface

- `mj-worker-mcp/src/util_mcp.rs`: change the `gh_subscribe` schema to `target` (string), `query` (string), `follow` (boolean), with no required fields; the description states that exactly one of `target` or `query` is required, lists the supported qualifiers in one sentence, and explains `follow`. Add `gh_unsubscribe` (`subscription_id`, required) and `gh_subscriptions` (no parameters; "lists this session's GitHub query subscriptions and whether each is active"). Give the new tools the same reply timeout as `gh_subscribe`.
- `mj-core/src/util_mcp.rs`: `UtilMcpCapability::GithubSubscribe` advertises all three names.
- `mj-core/src/subagent.rs`: `SubagentToolAction::SubscribeGithub` gains `query: Option<String>` and `follow: bool` (wire form included; `target` becomes `Option<String>`), and add `UnsubscribeGithub { subscription_id }` and `ListGithubSubscriptions`, with their tool names. Check whether this wire enum crosses the worker/daemon version boundary the same way relay commands do. If it does, gate the new forms the same way, so an older daemon answers with a clear "not supported by this daemon" error and not a parse failure.
- `mj-worker/src/worker_runtime/util_mcp/mod.rs`: validate that exactly one of `target`/`query` is given (error text: "gh_subscribe needs exactly one of target or query"), forward, and handle the two new tools.
- `mj-daemon/src/server_runtime/api.rs`: route the new actions to the service functions, using the parent session the same way `SubscribeGithub` does.

Tests: extend `subscribe_advertisement_and_forwarding_follow_launch_gate` in `mj-worker-mcp/src/util_mcp.rs` so it checks that all three tools are advertised only when the capability is on. Extend the daemon API test that covers `SubscribeGithub` with one query subscription, a list, and an unsubscribe.

### Milestone 6: validation

Run the focused suites (Concrete Steps), then an isolated-instance check (Validation and Acceptance), then request review, commit, and push to `origin/master`.


## Concrete Steps

Work in the repository root. Build with plain `cargo` (the project's build cache, mbx, is already configured; do not set `CARGO_TARGET_DIR`). Run tests outside the sandbox.

    cargo test -p mj-github-watch query
    cargo test -p mj-github-watch service::tests
    cargo test -p mj-store github
    TZ=UTC cargo test -p mj-core golden_mailbox_agent_context
    cargo test -p mj-core relay
    cargo test -p <package in mj-worker-mcp/Cargo.toml> util_mcp
    cargo test -p mj-daemon <filter matching the SubscribeGithub API test>
    cargo clippy -p mj-github-watch -p mj-store -p mj-core -p mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

Check that every filter ran at least one test: Cargo reports success when a filter matches nothing. Because this changes a relay protocol and a mailbox wire type, also run `cargo test -p mj-core --lib` and `cargo test -p brokk-mj-worker-runtime --lib`, plus the web unit tests (`node --test *.unit.test.mjs` in `tests/e2e/web`) if the transcript projection changed.


## Validation and Acceptance

Acceptance is behaviour:

1. `gh_subscribe(query: "repo:o/r is:issue label:bug")` returns `subscription_id`, an interpretation sentence, and `status`. An unsupported query such as `org:BrokkAi is:issue` fails with an error that names `org:` and lists the supported qualifiers.
2. In the integration tests, existing matches produce no events; a new matching item produces exactly one; an existing item that gains the label produces exactly one; re-reading the same state produces none; closing and reopening under `is:open` produces one per reopen.
3. `gh_subscriptions` lists the subscription as pending or active, and `gh_unsubscribe("ghq-1")` stops further events.
4. An older-protocol worker receives the event as text (relay compatibility test).

Isolated-instance check (read-only against real GitHub): build, start an isolated instance with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID mj --instance ghq-test ...`, create a session on a clone of BrokkAi/mjolnir, and have the agent call `gh_subscribe(query: "is:issue is:open")`, then `gh_subscriptions` until the subscription is active (the first history read of this repository is about 20 pages), and confirm no notification arrives for existing open issues. Ask the user before creating any real issue to observe a notification. Stop the instance's daemon afterwards and check that its process has exited.


## Idempotence and Recovery

The schema revision is additive and runs once under the migration ladder. The history read commits each page and resumes from `history_through` after a crash or restart. Page commits and activation are each one transaction, so a crash between them leaves no half-made decision. Each mailbox event gets a stable key (`github-query:<id>:<owner>/<repo>#<number>:<updated_at>`), so a commit retried after a crash cannot deliver the same match twice.


## Artifacts and Notes

None yet.


## Interfaces and Dependencies

No new crates. New public items:

In `mj-github-watch/src/query.rs`:

    pub struct GithubQuery { /* owner, repo, constraints */ }
    pub struct GithubItemState { pub kind: GithubItemKind, pub open: bool, pub author: String,
        pub labels: Vec<String>, pub assignees: Vec<String>, pub title: String, pub body: String }
    pub fn parse_github_query(input: &str, default_repo: Option<(&str, &str)>) -> anyhow::Result<GithubQuery>;
    impl GithubQuery {
        pub fn owner(&self) -> &str; pub fn repo(&self) -> &str;
        pub fn matches(&self, item: &GithubItemState) -> bool;
        pub fn interpretation(&self) -> String;
        pub fn normalized(&self) -> String;
    }

In `mj-store/src/database/github_watch.rs`: `GithubItemFacets`, `GithubFeedProgress::History`, `insert_github_query_subscription`, `activate_github_query_subscriptions`, `list_github_query_subscriptions`, `delete_github_query_subscription`, and the page observer parameter on `record_github_page`.

In `mj-core/src/mailbox.rs`: `MailboxEventBody::GithubQueryMatch`. In `mj-core/src/relay`: the new protocol constant. In `mj-core/src/subagent.rs`: the extended `SubscribeGithub` and the two new actions.
