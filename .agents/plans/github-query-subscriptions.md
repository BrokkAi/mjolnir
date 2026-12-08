# Subscribe a session to a GitHub search query

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It must be maintained in accordance with `.agents/PLANS.md` at the repository root.

Tracking issue: BrokkAi/mjolnir#1835. Deferred follow-up: BrokkAi/mjolnir#1836 (free text matched in comments).


## Purpose / Big Picture

Today an agent session in Mjolnir can call the `gh_subscribe` tool to follow one existing GitHub issue or pull request (PR). After that, the session receives a notification in its mailbox for each new comment, review, or merge/close/reopen on that item. There is no way to say "tell me when someone opens a new issue".

After this change, a session can call `gh_subscribe` with a `query` instead of a `target`. The query uses GitHub's search syntax, for example `is:issue author:alice label:bug "crash"`, or it can be a GitHub search URL copied from the browser. It covers one of the session's own GitHub repositories. Each issue or PR created after the subscription is reported once, the first time Mjolnir sees it match the query. That includes a new issue that only matches later, for example when someone adds the `bug` label a few minutes after opening it. Items that already existed when the session subscribed are never reported. With `follow: true`, each reported item is also followed for comments, exactly as `gh_subscribe(target)` would do. Two new tools, `gh_unsubscribe` and `gh_subscriptions`, cancel and list query subscriptions.

To see it working: in an isolated Mjolnir instance, start a session on a GitHub repository and have the agent call `gh_subscribe(query: "is:issue label:bug")`. The tool returns a subscription id such as `ghq-1` and a plain-English interpretation of the query. When someone then opens an issue with the `bug` label, a notification like this appears in the session:

    New issue #1840 matches your GitHub query ghq-1: "Crash when resizing"
    You subscribed with gh_subscribe(query: "repo:BrokkAi/mjolnir is:issue label:bug"). Cancel with gh_unsubscribe("ghq-1").
      > Opened by alice.
      > ...

The integration tests in `mj-github-watch/src/service.rs` show the same thing against a fake GitHub server.


## Progress

- [x] (2026-12-07 18:40Z) Design agreed with the user. Issues #1835 and #1836 filed.
- [x] (2026-12-07 19:30Z) Code map gathered (see Context and Orientation).
- [x] (2026-12-07) First design implemented in commits da4cde027, d45614e51, 175fc776e, 823dd833b (query language, mailbox event and relay protocol 110, store and watcher, tool surface).
- [x] (2026-12-07) Review round 1 fixes (d496f966d), live-check fix for the history start date (5d6e0327b), review round 2 fixes (c781fb92c).
- [x] (2026-12-07) Review round 3 was not clean; design check with the user; the user chose the simplified design (Decision Log, first entry).
- [x] (2026-12-07) Milestone 7: simplified to the user's chosen design (own repositories, items created after subscribing); `author:app/<slug>` fixed.
- [x] (2026-12-07) Review rounds 4 and 5 fixes: follow registers once, first-poll cursor and reconciliation boundary, credential-less sessions, eligibility for sessions newer than the snapshot.
- [ ] Milestone 6: review; merge upstream; compile; push to `origin/master`.


## Surprises & Discoveries

- Observation: the stored item snapshot only starts when a repository is first watched, so it cannot say whether an older item matched a query at the moment a subscription began.
  Evidence: `github_repo_cursor` in `mj-store/src/database/github_watch.rs` creates the cursor with `updated_at = watch_started_at = reconciled_through = now`; items not updated since then were never read.

- Observation: workers, not the daemon, render mailbox events, and a worker can be older than the daemon. Each event type therefore declares the minimum relay protocol that can render it; older workers get text that the daemon renders.
  Evidence: `MailboxEventBody::minimum_relay_protocol` (`mj-core/src/mailbox.rs`), used by `RelayCommand::minimum_protocol` (`mj-core/src/relay/snapshot.rs`).

- Observation (live check): GitHub's issues endpoint returns nothing for a `since` anywhere on 1970-01-01. Evidence, 2026-12-07: `gh api 'repos/BrokkAi/mjolnir/issues?state=all&sort=updated&direction=asc&per_page=100&since=…'` returned 0 items for `since=1970-01-01T00:00:00Z` and `1970-01-01T00:00:01Z`, and 100 for `1970-01-02T00:00:00Z` and `2007-01-01T00:00:00Z`. This mattered only for the full-history read, which the simplified design removes.

- Observation (three review rounds): reporting existing items that start to match ("enters the result set") needs a correct stored copy of every item's earlier state. Keeping that copy correct produced most of the review findings: entries lost while the history read ran, a race while saving a subscription, a history read finishing early on tied timestamps, the history read blocking other notifications, a stale copy after a period when nobody watched the repository, and an older same-second read overwriting a newer one. Allowing queries on repositories outside the session's own produced the rest: which credential to probe with, metadata versus issues access, anonymous fallbacks for feeds and timelines, and continued delivery after access is lost. Evidence: the reviews of da4cde027..823dd833b, ..5d6e0327b and ..c781fb92c.


## Decision Log

- Decision (2026-12-07, user, after the design check; supersedes "notify when an item enters the result set", the snapshot comparison, the full-history read and everything built for it, and queries on repositories outside the session's own): a query subscription covers one of the subscribing session's own GitHub repositories, and it reports each issue or PR created at or after the subscription's `created_at`, once, the first time Mjolnir stores a state of it that matches. Existing items are never reported.
  Rationale: the two recurring groups of review findings came from (a) keeping every item's earlier state correct and (b) reading repositories with a credential other than the session's. This rule needs no earlier state: "created after subscribing" is in every feed item, and "once" is enforced by a mailbox event key without a timestamp. Limiting queries to the session's own repositories means the daemon already polls them with the credential that serves that session, so no probe, no anonymous fallback, and no second access policy exist. A new issue labelled shortly after it is opened is still reported. The cost, accepted by the user: an old issue that later gains a label is not reported, and other repositories cannot be watched.

- Decision (2026-12-07, round 4 review): query subscriptions are refused for a session started with `--no-github-credentials`, and `QueryEligibility` excludes such sessions, so nothing is delivered to them even if a row exists.
  Rationale: the feed is read with Mjolnir's own credentials, while such a session reads GitHub anonymously (`gh_subscribe(target)` rejects private items for it). A query could deliver private titles and bodies. The refusal says to start a session without the flag; `gh_subscribe(target)` still works for public items.

- Decision (2026-12-07, round 3 review): `author:app/<slug>` and `-author:app/<slug>` match the feed login `<slug>[bot]`, case-insensitively.
  Rationale: GitHub's search syntax names apps that way, while the issues feed reports the bot login.

- Decision: match queries locally against the per-repository issues feed the watcher already polls, not with GitHub's search API, saved searches, or RSS.
  Rationale: the feed already reads every new or changed issue and PR, so matching costs no extra API calls. The search API has a separate, low rate limit and an index that lags behind changes. GitHub has, as far as we know, no public API for saved searches and no RSS feed for issue search results.
  Date/Author: 2026-12-07, agreed with the user.

- Decision: single-repository queries only, with free text matched in the title and body. Organization-wide queries are out of scope; comment text is deferred to #1836.
  Date/Author: 2026-12-07, user.

- Decision: the match decision runs inside the store transaction that records each item (`record_github_page`, and `observe_github_seen_item` for the single-item hydrate path), through a `GithubQueryMatcher` trait object supplied by `mj-github-watch`, so `mj-store` does not know the query language.
  Rationale: one serialized decision point. A subscription saved concurrently with a page commit either sees the page's items in its insert scan or is seen by the page's write, never neither.
  Date/Author: 2026-12-07, Claude (parent and implementer).

- Decision: saving a subscription scans, in the same transaction, the repository's stored items created at or after the subscription's `created_at`, and reports those that match.
  Rationale: `created_at` is the time the tool call was made; a feed page can commit a new matching item between that time and the insert.
  Date/Author: 2026-12-07, Claude (parent), from round 1 review.

- Decision: the feed stores each item's open/closed state, labels, and assignees in a side table, `github_seen_item_facets`, written with the item in the same transaction and with the same "keep only the newer state" rule.
  Rationale: the insert scan above must match stored items, and labels and assignees are not in `github_seen_items`. A side table avoids appending often-read columns after that table's large `body` column.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: store the query text, not a parsed form, and parse it again when loaded. Every accepted input must parse back from its normalized text to the same query: `author:`/`assignee:` values must be GitHub logins (letters, digits, hyphens, optionally ending in `[bot]`, or `app/<slug>`), repository parts use letters, digits, `-`, `_` and `.`, labels and phrases are quoted whenever bare text would read differently, and free text keeps the user's spelling and is lowercased per token only when compared.
  Rationale: one representation. Review rounds 1 and 2 found stored text that changed meaning (`"OR"`, `-author:"alice bob"`, `İstanbul`).
  Date/Author: 2026-12-07, Claude (parent and implementer).

- Decision: deliver matches as a new mailbox event type, `GithubQueryMatch`, with relay protocol 110. Workers below 110 receive text rendered by the daemon.
  Rationale: the existing pattern for new event types. Plain text from the daemon would bypass the shared escaping of untrusted GitHub content.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: the extended `SubagentToolAction::SubscribeGithub` and the two new actions are not gated by a relay protocol check.
  Rationale: a worker never runs a newer protocol than its daemon. An older worker's `{"target": ...}` still decodes, and the item form serializes exactly as before (test `subscribe_github_keeps_the_item_encoding_and_adds_the_query_form`).
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: subscribing to the same query again (same session, repository, normalized query and `follow`) returns the existing subscription. `gh_unsubscribe` and `gh_subscriptions` take the default delegation admission; only the idempotent `SubscribeGithub` runs without it.
  Rationale: a request replayed after a daemon handoff must not create a second subscription.
  Date/Author: 2026-12-07, Claude (implementer).

- Decision: `gh_unsubscribe` and `gh_subscriptions` cover query subscriptions only. `/clear` and session deletion remove query subscriptions as they remove item subscriptions.
  Date/Author: 2026-12-07, Claude (parent).

- Decision: revision 187 is breaking: it raises the minimum compatible revision to 187.
  Rationale: an older writer's `/clear` would not delete query subscriptions, and an older feed writer would leave facets stale.
  Date/Author: 2026-12-07, Claude (parent), from round 1 review. Revision 187 is unpushed, so it is changed in place.

- Superseded decisions, kept for the record: "enters the result set" with a stored earlier state per item; a full-history read per repository (first inside the poll cycle, then in its own loop) with `history_until`/`history_through`/`history_complete` cursor columns and a 2007 start date; `pending`/`active` status; `new`/`entered`/`unconfirmed` change kinds; a registration probe of the issues endpoint with the session credential; an anonymous fallback for feed reads (`GithubApi::get_json_or_public`); polling repositories outside the session's projects for query subscribers (`load_github_query_subscribers`). All are removed by Milestone 7.


## Outcomes & Retrospective

Three review rounds showed that "enters the result set" for existing items, built on a stored copy of each item's earlier state, kept producing new edge cases, and so did cross-repository credentials. Narrowing the feature to what the user needs most (new items in the session's own repositories) removes both groups of findings by design. To be completed after Milestone 7.


## Context and Orientation

Terms used in this plan:

The daemon is the long-running Mjolnir server process (`mj daemon-run`). It owns the SQLite database (the "store"), the session records, and background services such as the GitHub watcher. A worker is a separate process, one per agent session, that runs the agent harness. A worker can be older than the daemon because it keeps running when the daemon is upgraded. The relay protocol is the versioned request format the daemon uses to talk to workers. Each worker accepts exactly one protocol version, and the daemon speaks the worker's version.

The mailbox is how Mjolnir puts notifications into an agent's context. A producer (such as the GitHub watcher) writes a `MailboxEvent` with a structured `MailboxEventBody` (`mj-core/src/mailbox.rs`) into an outbox table with a stable key (a second event with the same key is not stored), the daemon delivers it to the worker, and the worker turns it into text with `render_mailbox_events`. Rendering marks GitHub content as untrusted, because anyone on GitHub can write it.

The GitHub watcher lives in `mj-github-watch/src/service.rs`. Its loop (`run`, then `poll_cycle_with_backoff`) polls the issues feed of every GitHub repository of a live session (`sessions_by_github_repo`; `session_github_repositories(session)` gives one session's repositories), with a credential from `github_token_for_repository`. For each repository, `acquire_repository` reads `GET repos/{owner}/{repo}/issues?state=all&sort=updated&direction=asc&since=…` page by page. This list is "the feed". It returns issues and PRs (PRs have a `pull_request` key), with labels, assignees, state, author (`user.login`), title, body, `created_at` and `updated_at`. Each page is converted by `parse_github_item` and stored by `database::record_github_page` (`mj-store/src/database/github_watch.rs`) in `github_seen_items`, in one transaction that also advances the repository's cursor. `reconcile_repository` re-reads the feed about an hour later to recover items skipped when many updates share one timestamp. Every write to `github_seen_items` keeps only the newer state (`WHERE julianday(excluded.updated_at) >= julianday(github_seen_items.updated_at)`). `hydrate_item` fetches and stores one item; it is used by `gh_subscribe(target)` and by the scan of the session's own GitHub tool calls.

Item subscriptions are rows in `github_watch_subscriptions`. `subscribe_session_at` handles `gh_subscribe(target)`: it checks the session may own subscriptions (top-level sessions and orchestrators; `checked_subscription_owner`, `is_subscription_owner`, `resolve_subscription_owner`), refuses sessions started with `--no-github-events` and refuses when GitHub Watch is disabled. Registrations are guarded by the session's clear ordinal (a counter that `/clear` increments). `/clear` deletes the session's subscriptions in `clear_github_subscriptions_with`; session deletion removes them through triggers in `mj-store/src/database/schema.rs`.

The tool path: schemas in `mj-worker-mcp/src/util_mcp.rs`; the capability-to-tool-name table in `mj-core/src/util_mcp.rs` (`UtilMcpCapability::GithubSubscribe`, `GITHUB_SUBSCRIBE_TOOLS`); the worker handler in `mj-worker/src/worker_runtime/util_mcp/mod.rs`, which sends `mj_core::subagent::SubagentToolAction::{SubscribeGithub, UnsubscribeGithub, ListGithubSubscriptions}` to the daemon; the daemon routes them in `mj-daemon/src/server_runtime/api.rs` to `mj_github_watch::service::{subscribe_session_query_at, unsubscribe_session_query, list_session_queries}`.

Schema changes are revisions in `mj-store/src/database/schema.rs`, applied as an `if version < N` ladder; the revision constant is in `mj-store/src/database.rs`. Read `.agents/docs/schema-migrations.md` before changing one.

The GitHub watcher tests are in `mod tests` at the bottom of `mj-github-watch/src/service.rs`, against a fake GitHub server built with axum (`start_fake_github`) and an isolated store (`run_isolated_child`). The query goldens are `mj-github-watch/tests/golden/github-query-interpretations.txt` and `github-query-matches.txt`. The mailbox rendering golden test is `golden_mailbox_agent_context` in `mj-core/src/mailbox.rs`, with expected text in `mj-core/tests/golden/mailbox-events.txt`.


## Plan of Work

Milestones 1 to 5 of the first design are implemented in the commits listed in Progress. Milestone 7 changes that code to the chosen design. The end state is described here in full.

### Query language (`mj-github-watch/src/query.rs`, done; one fix)

`parse_github_query(input, default_repo)` accepts search text or a github.com `/issues` or `/pulls` search URL and supports `repo:`, `is:issue`/`is:pr`/`type:`, `is:open`/`is:closed`/`state:`, `author:` and `-author:`, `label:` (repeat for all, comma for any), `-label:`, `no:label`, `assignee:`, `-assignee:`, `no:assignee`, `in:title`/`in:body`, `sort:` (ignored), and free words and quoted phrases matched as whole words in the title and body. Anything else fails with a message naming the term and listing the supported ones; `in:comments` names #1836. `GithubQuery::matches`, `interpretation`, and `normalized` exist, and every accepted golden input round-trips. The one change in Milestone 7: `author:app/<slug>` and `-author:app/<slug>` compare against the login `<slug>[bot]`, case-insensitively. Add a row to `github-query-matches.txt` showing `author:app/dependabot` matching an item by `dependabot[bot]` and `-author:app/dependabot` excluding it.

### Store (`mj-store`)

Revision 187 (breaking; raises the minimum compatible revision to 187) creates exactly two things: `github_seen_item_facets(owner, repo, number, updated_at, state, labels, assignees, PRIMARY KEY(owner, repo, number))`, and `github_query_subscriptions(id INTEGER PRIMARY KEY, session_id, owner, repo, follow, clear_ordinal, created_at, query)` with indexes on `session_id` and `(owner, repo)`, removed with the session like item subscriptions. It no longer adds any column to `github_watch_cursors`, and the subscription table has no `active_from`.

In `mj-store/src/database/github_watch.rs`, `write_seen_item` stores the item and its facets; when the write won the "newer" rule, it evaluates each query subscription of the repository: report when `item.created_at >= subscription.created_at` and the matcher returns `Some(true)` for the new state. It never loads or compares the previous state. The mailbox event key is `github-query:<id>:<owner>/<repo>#<number>` (no timestamp), so an item is reported at most once per subscription; `follow` registers the item as `gh_subscribe(target)` would (role `Participant`). `insert_github_query_subscription(new, matcher)` checks the clear ordinal and that the session is live, returns an identical existing subscription unchanged, otherwise inserts and, in the same transaction, scans the repository's stored items created at or after `created_at` and reports those that match. `list_github_query_subscriptions(session_id)` returns the rows; `delete_github_query_subscription(session_id, id)` deletes only the owner's row; `clear_github_subscriptions_with` deletes the session's query subscriptions. Remove `GithubFeedProgress::History`, the history columns and helpers (`history_remaining`, `history_is_complete`, `GITHUB_HISTORY_START`, `load_github_history_pending`), and `load_github_query_subscribers`.

The matcher decides delivery eligibility as well as matching: `GithubQueryMatcher::matches` returns `None` for a subscription whose session no longer lists the repository among its GitHub repositories, so a session that loses a repository stops receiving its matches. Build the eligible set from the watcher's state snapshot where the matcher is created, and pass it in.

### Watcher (`mj-github-watch/src/service.rs`)

`subscribe_session_query_at` applies `checked_subscription_owner`, parses the query with the session's single repository as the default, and requires the query's repository to be one of `session_github_repositories(session)`. Otherwise it fails with: `query subscriptions cover this session's GitHub repositories (<list>); <owner>/<repo> is not one of them. Start a session on <owner>/<repo> to watch it.` It makes no GitHub request. It inserts the subscription and returns `subscription_id`, `repository`, `query` (normalized), and `interpretation`; there is no `status` or `note`. `list_session_queries` returns `subscription_id`, `repository`, `query`, `interpretation`, and `follow`. Remove `history_loop`, `history_pass`, `read_repository_history`, `FeedRange::History` (keep `FeedRange` only if the main and reconciliation ranges still need it), the poll-set extension for query subscribers, `GithubApi::with_public_fallback`, `get_json_or_public` and its state, and the registration probe. `run` goes back to running only the poll loop. Keep `back_off_feed` only if the poll loop still uses it.

### Mailbox event (`mj-core/src/mailbox.rs`)

`GithubQueryMatch` loses `change`: every report is a new item. Header: `New issue #1840 matches your GitHub query ghq-1: "Title"` (`PR` for pull requests, `item_reference` for the reference). Context: `You subscribed with gh_subscribe(query: "<query>"). Cancel with gh_unsubscribe("ghq-1").` Body: `Opened by <author>.` and the body excerpt. Relay protocol 110 and the older-worker text path stay. Remove `GithubQueryChange`. The mailbox golden shows one issue and one PR.

### Tool surface

The `gh_subscribe` description says the query covers one of this session's GitHub repositories and reports each issue or PR created after subscribing, once, the first time it matches; existing items are not reported. `gh_subscriptions` no longer mentions active or pending. Everything else stays.

### Tests (replace the tests of removed behaviour)

Remove the tests for history reads, ties, pending status, change kinds, the anonymous fallback, and the held-up history read, and the fake-server features only they use. Keep and adapt the follow, clear, and unsubscribe coverage. Scenario tests against the fake server:

1. An existing matching item, an existing item that gains the `bug` label after subscribing, and an existing item that is edited are never reported. A new matching issue is reported once; a later update to it is not reported again. A new issue that does not match when opened and gains the `bug` label later is reported once, at that point.
2. A matching item created after the cutoff and committed before the insert is reported by the insert scan, once.
3. A query naming a repository outside the session's repositories is refused with the message above. A subscription whose session no longer lists the repository receives nothing.

The daemon API test and the older-worker mailbox test follow the new result and event shapes. Documentation in `docs/src/content/docs/github-watch.md` describes the chosen behaviour and its limits.


## Concrete Steps

Work in the repository root. Build with plain `cargo` (mbx caching is configured; do not set `CARGO_TARGET_DIR`). Run tests outside the sandbox. Do not build the `mj` CLI package unless asked.

    cargo test -p brokk-mj-github-watch
    cargo test -p brokk-mj-store --lib github
    cargo test -p brokk-mj-store --lib revision_187
    TZ=UTC cargo test -p brokk-mj-core golden_mailbox_agent_context
    cargo test -p brokk-mj-daemon a_github_query_match_reaches
    cargo test -p brokk-mj-daemon server_runtime::api::tests
    cargo test -p brokk-mj-worker-mcp util_mcp
    cargo clippy -p brokk-mj-github-watch -p brokk-mj-store -p brokk-mj-core -p brokk-mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

Check that every filter ran at least one test: Cargo reports success when a filter matches nothing.


## Validation and Acceptance

1. `gh_subscribe(query: "is:issue label:bug")` in a session on BrokkAi/mjolnir returns `subscription_id`, the repository, the normalized query, and an interpretation sentence. `org:BrokkAi is:issue` fails naming `org:`. `repo:other/repo is:issue` fails with the "not one of this session's repositories" message.
2. In the integration tests: existing items are never reported; a new matching item is reported exactly once; a new item that matches only after a later label is reported once; the insert scan reports an item committed between the cutoff and the insert.
3. `gh_subscriptions` lists the subscription, and `gh_unsubscribe("ghq-1")` stops further reports.
4. An older-protocol worker receives the event as text.


## Idempotence and Recovery

Revision 187 runs once under the migration ladder. Each report is written in the same transaction as the item state that caused it, with a key per subscription and item, so a retried commit or a re-read of the same item cannot report it twice.


## Artifacts and Notes

The live check of the first design (isolated instance `ghq-test`, deleted afterwards) showed the three tools working against real GitHub: subscribe returned an id and interpretation, `org:` was refused, `gh_subscriptions` and `gh_unsubscribe` worked.


## Interfaces and Dependencies

No new crates. In `mj-github-watch/src/query.rs`: `GithubQuery`, `GithubItemState`, `parse_github_query`, and `GithubQuery::{owner, repo, matches, interpretation, normalized}`. In `mj-store/src/database/github_watch.rs`: `GithubItemFacets`, `GithubQueryMatcher`, `GithubQuerySubscription`, `NewGithubQuerySubscription`, `insert_github_query_subscription`, `list_github_query_subscriptions`, `delete_github_query_subscription`, and the matcher parameter on `record_github_page` and `observe_github_seen_item`. In `mj-core/src/mailbox.rs`: `MailboxEventBody::GithubQueryMatch`. In `mj-core/src/relay`: relay protocol 110. In `mj-core/src/subagent.rs`: the extended `SubscribeGithub`, `UnsubscribeGithub`, and `ListGithubSubscriptions`.


Revision note (2026-12-07): rewritten after the round-3 design check. The user chose to limit query subscriptions to the session's own repositories and to report only items created after subscribing. The history read, snapshot comparison, pending status, and cross-repository credential handling are removed; the superseded decisions are summarized in the Decision Log.
