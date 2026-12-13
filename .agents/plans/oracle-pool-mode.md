# Pooled oracles: ask every configured oracle and deliver one combined answer

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md`.


## Purpose / Big Picture

Mjolnir lets a coding session (the "primary") consult an "oracle": a read-only advisor sub-agent started on a strong model. The primary calls the MCP tool `ask_oracle` with a question; Mjolnir starts the oracle (or reuses the live one), the oracle answers with its `handback` tool, and Mjolnir delivers the answer to the primary as a mailbox message that starts with "Mjolnir: the oracle answered your question."

The user configures oracle models as a list, `[[subagents.oracle]]` in `config.toml`, for example one GPT model and one Claude model. Today Mjolnir picks ONE of them for a session by remaining quota ("load balance"), and that one oracle answers every later question in the session, keeping its context.

After this change the user can set `[subagents] oracle_mode = "pool"`. Then every configured oracle model gets its own oracle child; each `ask_oracle` question goes to all of them; and once every oracle has answered or failed, the primary receives ONE combined message with one section per oracle, labelled "Oracle 1" to "Oracle N" in configuration order. An oracle that failed or stopped gets a "could not answer" line in its section, so one broken oracle never holds the others back for ever. The default stays `"balance"`, today's behavior, unchanged.

To see it working: configure two oracle choices and `oracle_mode = "pool"` in an isolated instance, start a session, have it call `ask_oracle`, and observe exactly one wake message in the session containing "Oracle 1" and "Oracle 2" sections, each with that oracle's answer. Ask a follow-up: each pooled oracle remembers its earlier answer.


## Progress

- [x] (2026-12-13) Fallibility reminder in the oracle answer wrapper (`go/internal/core/mailbox.go`), pushed separately as 6797ae5c3. The combined message must keep the same sentence.
- [x] Milestone 1: the `oracle_mode` setting (config, Settings schema and page, l10n, docs).
- [x] Milestone 2: compatible revision 198 (renumbered from 197 when an upstream EC2 migration took 197), durable round operations, combined mailbox rendering and report hold point.
- [x] Milestone 3: pool dispatch, retry, balance isolation and serialized registration admission. Member dispatch runs concurrently; failures settle independently, and balance-oracle context checks use one store snapshot.
- [x] Milestone 4: stop/loss settlement and stop-notice suppression. (Startup reconciliation was built, then removed after review round 3; see the Decision Log.)
- [x] Focused store, daemon, core and worker tests, migration compatibility, changed-file formatting, vet and cross-platform vet; repository-wide gofmt has unrelated baseline failures; isolated end-to-end remains Milestone 5.
- [x] (2026-12-13) Milestone 5: isolated end-to-end check passed (one combined message, follow-up reuses both oracles, second question refused, balance switch starts a fresh oracle); two review rounds; pushed.


## Surprises & Discoveries

- Observation: repository-wide `gofmt -l go/internal` exits 2 on the pre-existing generic method in `internal/modelcheck/modelcheck.go:103` and also lists `internal/sessionruntime/session_manager_channels.go`. The changed files pass gofmt; platform vet passes. Details in `.mj/agents/5dc96b7efeaa3a4d65c2e6b57390f1e8/gofmt.log`.

- Observation: the balance path checks for an open pool round before its external send or spawn, so a concurrent pool request can open a round between the check and that effect. A mode switch can therefore accept a balance question during an open pool round; the parent clarified that balance-mode questions are independent.

- Observation: a mailbox row can accept a matching attempt after a recorded failure (`core/mailbox_delivery_machine.go:785-800`), so a failed-delivery notice does not prove the worker never accepted that question. Resolved by the decision log.

- Observation: an acceptance lost in the known restart projection window can lead to a late answer from round A after round B has opened and bound the same child. Matching by child alone would attribute A’s answer to B. Resolved by retiring a child after a non-answer.

- Observation: `WorkspaceDurableOf` reads `SubagentMetadata`, which drops `OraclePoolChoice` and is JSON-serialized and strictly decoded (`subagent.go:1633-1700`). The planned record-only field cannot distinguish pool children in this predicate without a contract change or a different owner. Resolved by the decision log.

- Observation: deleting a session removes its handback data (`database_sessions.go:4000-4010`), so simply skipping loss settlement for an unreconciled handback does not let a later reconciliation recover it. Resolved by the decision log.

- Observation: the route predicate also returns false for an unmanaged child or a published child with unknown protocol; after readiness the input loop submits a direct prompt on false (`server_runtime_api_subagent_input.go:865-976, 1001-1030, 1091-1107`; `mailbox_delivery_machine.go:333-344`). Prior acceptance also chooses the direct route regardless of current capability (`server_runtime_api_subagent_input.go:836-846`). Resolved by the decision log.

- Observation: `deliverToOwnChild` has a legacy direct-prompt route with no mailbox outbox row (`server_runtime_api_subagent_input.go:818-860, 999, 1030`), so the proposed derived sent predicate can misclassify an accepted reused-child question after restart. Resolved by the decision log.

- Observation: the specified hold predicate requires `dispatched = 1`, but dispatch is marked only after `StartSubagent` returns and binding completes. A child can finish and reconcile before either operation completes, so request-key matching alone cannot hold that finish. The ordering also leaves a crash window after delivery and before marking; parent decision requested before implementation.
- Observation: the model stored on an oracle child is not necessarily the configured model text. `server.ResolveOracleSelection` resolves a family alias to the harness's advertised versioned model (`go/internal/server/server_api_subagents.go` around 639 and 1190; `go/internal/core/model_catalog.go` 97-196). So a pooled oracle's configured choice cannot be recovered from `SubagentRecord.Model`. Evidence: oracle review, report in `.mj/agents/743f7b7130d89d0c7f761e1b66f19487`.
- Observation: relay command IDs allow only ASCII letters, digits, `_` and `-`, 8 to 128 bytes after prefixes (`core.ValidCommandID`, `go/internal/core/continuation.go:81`; `go/internal/worker/relay_commands.go:1202`), and a spawn's request key is embedded in command IDs (`go/internal/core/subagent.go:1512,1626`). A key like `request/1` breaks the first question.
- Observation: there is no SQL unique index enforcing one live oracle. The rule is `AdmitRegistration` in `go/internal/core/state_borrow_machine.go` (around 256-275), fed by a boolean `OracleLive` computed at around 119-134 inside the serialized registration write.


## Decision Log

- Decision: on state loss or deletion, settle the member in that same transaction with its identifiable current handback, or as stopped when none exists. An unmatched pooled finish is delivered singly only when it is completed and carries output; unmatched failures are marked reported without an outbox row.
  Rationale: stopped children may never reconcile, and the combined failure must not be followed by a duplicate singular failure. A genuine late answer remains visible.
  Date: 2026-12-13

- Decision (unmatched failures superseded above): superseding the earlier late-answer suppression decisions, a pooled child finish with no unsettled member takes the ordinary singular oracle delivery path. A failed notice still settles the member and retires the child; a later answer is delivered separately.
  Rationale: a mailbox attempt can be accepted after a failure and the oracle’s answer should not be lost.
  Date: 2026-12-13

- Decision: failed-delivery notices precede finishes; a notice settles the matching member as undelivered and retires the child. Answer priority applies to inferred loss from state changes or deletion when a handback was recorded, not to delivery failure. Later acceptance follows the ordinary singular answer path, as decided above.
  Date: 2026-12-13

- Decision: a pool child is reusable only if each earlier member associated by bound child ID or registration request key settled with an answer. Any non-answer settlement retires that child from the slot permanently; the next round starts a fresh child with the context-lost notice. The child is not killed. Apply this in one slot lookup.
  Rationale: a late answer after an uncertain dispatch must not be attributed to a later round.
  Date: 2026-12-13

- Decision: superseding the `OraclePoolChoice` record-field decision, pool identity and configured choice live only in `oracle_pool_members`. A child is a pool member when its existing `RequestKey` matches a member dispatch key. The serialized registration transaction supplies pool keys to the pure borrow decision; balance ignores those keys, and pool lookup reads choices from member rows. No record, metadata, or protocol field is added.
  Rationale: session state contains strictly decoded metadata, which cannot carry a new field without changing its contract; the table already owns membership.
  Date: 2026-12-13

- Decision: before deletion removes a pool child’s rows, settle its member in the same transaction with the recorded handback belonging to the current question, or as stopped if none exists. Use turn or ordering evidence; if none distinguishes turns, use the newest handback only when the child has no earlier settled member. First settlement wins.
  Rationale: deletion must not discard an unreconciled answer.
  Date: 2026-12-13

- Decision: reused pool children use `deliverToOwnChild` unchanged. Factor the outbox and direct prompt acceptance checks into one owner shared by delivery retries and startup reconciliation. A bound unsettled member whose question has not been accepted settles as unsent. A direct prompt accepted by the worker but not yet recorded at daemon crash may be reported unsent; its later finish follows ordinary singular delivery.
  Rationale: the existing delivery routes own acceptance, including the unavoidable projection lag after a crash.
  Date: 2026-12-13

- Decision (withdrawn): a reused pool child uses the mailbox route, leaving its outbox row as durable evidence. If the legacy route indicates only an older worker without mailbox support, start a fresh oracle for that slot; determine this through the existing route predicate. If the route also occurs for other reasons, stop for a further decision.
  Rationale: startup must distinguish an unsent question from an accepted question using durable facts.
  Date: 2026-12-13

- Decision: derive dispatch from the registered child relation or the reused child’s durable delivery acceptance; remove the `dispatched` flag. Hold matching finishes regardless of dispatch mark, including before binding. A pooled finish without an unsettled member follows ordinary singular delivery only when completed with output; unmatched failures are marked reported. Startup binds a registered unbound child, settles unsent or lost members, and leaves the remaining members for reconciliation.
  Rationale: one owner per fact; the flag could not be written atomically with the spawn or delivery it described.
  Date: 2026-12-13

- Decision: deliver one combined message after all pooled oracles settle, rather than each answer as it arrives.
  Rationale: the user chose it (decision card, 2026-12-13): the primary wakes once and never acts on partial advice.
  Date: 2026-12-13

- Decision: at most one open pool round per question asker; a second pool question is refused with: "The oracles are still answering your previous question. Their combined answer arrives as a Mjolnir message; ask again after it arrives." A retry of the same request (same request ID) is not refused; it returns the original acceptance. Balance-mode questions never interact with pool rounds, so cross-mode serialization is unnecessary.
  Rationale: with one open round, every finish from a pooled oracle child belongs to exactly one question, which removes the hardest correlation problem (a busy oracle receiving a second question mid-turn and answering both in one handback). A durable question queue is more machinery for a case agents rarely need. The refusal tells the agent exactly what happens and what to do.
  Date: 2026-12-13

- Decision (membership field superseded above): pooled oracle children and the balance-mode oracle are disjoint. A child is a pool member if and only if its `SubagentRecord` carries the new JSON field `oracle_pool_choice` (the configured choice it serves). Balance mode ignores pool members when looking for a live oracle and when deciding whether an oracle is already live; pool mode only reuses pool members. Switching modes therefore starts a fresh oracle; the existing "context lost" notice covers that.
  Rationale: a pool member then only ever receives pool questions, one round at a time, so its next finish after a dispatch is that round's answer. Reusing the balance oracle as a pool slot (or vice versa) would let an earlier, unrelated finish be taken as the answer.
  Date: 2026-12-13

- Decision (storage location superseded above): the slot identity is the configured `core.SubagentChoice` (model text as written plus optional effort), normalized the way the config validator normalizes it (`go/internal/core/config.go` around 844-870). It is stored on the child (`oracle_pool_choice` in `record_json`, no column) and on each round member row. The label number is the choice's position in the round's frozen member list. A per-session oracle override (`SessionRecord.OracleChoice`, `EffectiveOracle` in `go/internal/core/state.go:3530`) makes a pool of one.
  Rationale: the resolved launch model can differ from the configured text (see Surprises).
  Date: 2026-12-13

- Decision: the combined message is a `core.MailboxEventBodyPlainText` with `Source: "mjolnir"` and `Wake: true`, rendered by the daemon at the moment the last member settles. No new mailbox body variant.
  Rationale: the mailbox decoder switches strictly on known body tags (`go/internal/core/mailbox.go` 614-705); a new tag stored in existing outbox and journal data would force a breaking store revision and a relay protocol bump. Plain text satisfies the display contract (sections labelled Oracle 1..N).
  Date: 2026-12-13

- Decision: the migration adds two tables only and is classified compatible. Reason to record beside it: older builds have no pool mode and never read or write these tables; if an older daemon ever runs against a store with an open round (downgrade is unsupported), it delivers each pooled oracle's finish singly through its ordinary path, so no answer is lost.
  Date: 2026-12-13

- Decision (superseded below): no automatic re-dispatch after a daemon crash between recording a round and sending its questions. Startup reconciliation settles any member that has neither a bound child nor a recorded dispatch as "could not answer: Mjolnir restarted before the question was sent".
  Rationale: the outer delegation machinery caches completed tool calls and finalizes errors (`go/internal/daemon/server_runtime_api.go` 1181-1282), so a resumable dispatcher would be new daemon-owned background work. The crash window is short and the honest outcome is visible to the agent, which can ask again.
  Date: 2026-12-13

- Decision: no turn or answer correlation in the pool hold. The model is: a pooled question goes to every oracle in parallel, Mjolnir waits for all, and the next pooled question does the same; a pooled oracle takes turns only for pooled questions, so its next finish after dispatch is its answer. Review round 2 findings about an oracle's autonomous turn, and about an answer arriving after a "not delivered" notice, were declined.
  Rationale: user decision. Those cases are rare for a read-only oracle and their worst result is a stale section or one extra singular message, not lost data; covering them needed several more settlement rules. An unfinished implementation of that correlation was discarded.
  Date: 2026-12-13


- Decision: no startup reconciliation. The asking session's worker keeps each `ask_oracle` request in its saved queue until the daemon records a result (`go/internal/worker/worker_runtime_subagents_feed.go` around 109), so a daemon that stops mid-dispatch has the call re-run by the next daemon with the same request ID; dispatch keys make that resend skip oracles that already accepted the question. A failure to save one member's failure is returned as a retryable error that keeps the request queued (the mechanism handback already used), so a question cannot stay open because of it.
  Rationale: user decision after review round 3. Startup reconciliation guessed at a state the worker queue already resolves, and it raced the re-run. One owner (the worker's saved request) now decides whether a dispatch finished.
  Date: 2026-12-13

## Outcomes & Retrospective

Shipped `[subagents] oracle_mode = "pool"` with one combined answer per question, verified end to end in an isolated instance. The main lesson: reusing the general child-report path for pooled answers exposed many edge cases of that path; each review finding was treated as a bug until the user restated the intended model, which showed most of them were outside it. State the model's assumptions up front and decline findings outside them.


## Context and Orientation

All code is Go under `go/`. Build and fast test with `go/scripts/go-dev` (paths relative to `go/`), for example `go/scripts/go-dev test ./internal/store -run Oracle -count=1`. Read `AGENTS.md` at the repository root for testing, l10n, logging and migration rules; they are binding.

Terms used here:

The daemon is the control-plane process (`go/internal/daemon` over `go/internal/controller`). It owns the SQLite store (`go/internal/store`) and decides lifecycle. It may hold no state in memory that cannot be rebuilt from the store or from workers, so anything that must survive a daemon restart is written to the store.

A worker (`mj-worker`) runs one session's harness. A sub-agent ("child") is a session started by another session (its "parent"); the relation is a `core.SubagentRecord` (`go/internal/core/subagent.go` around 1559), stored as JSON in `record_json` of the sub-agent relation table. The oracle is a child with `Kind == core.SubagentKindOracle`.

The mailbox is how Mjolnir delivers messages into a session. A message is a `core.MailboxEvent` written to the `mailbox_outbox` table by `store.EnqueueMailboxEventWith`; `Wake: true` means an idle session starts a turn to read it. `core.DescribeMailboxEvent` (`go/internal/core/mailbox.go`, oracle branch around 1041-1066) words an event for the session.

How an oracle question flows today. `ApiBackend.askOracle` in `go/internal/daemon/server_runtime_api_oracle.go` refuses empty questions and non-owners, then either sends the question to the live oracle (`liveOracle` + `askLiveOracle`, which calls `deliverToOwnChild` with the tool call's request ID as command ID) or picks a choice with `server.ResolveOracleSelection`, persists it with `store.PrepareDelegationSpawn` for replay, and starts the child with `StartSubagent` (`RequestKey` = request ID). The oracle answers with `handback`; when its turn settles, the daemon's `settleChild` (`go/internal/daemon/daemon_delegation.go` around 1167) and `reconcileChildren` (`go/internal/daemon/server_runtime_api.go` around 2774-2861) build one `store.SubagentFinishReport` per finished child (oracle output bounded by `core.BoundedOracleReport`) and call `store.EnqueueSubagentReportsWithLocallyReported` (`go/internal/store/database_delegation.go` around 600-680). That one transaction writes the wake mailbox event and the report marker. Failed question deliveries arrive in the same call as `FailedDeliveryNotice`s keyed by request ID. Oracles never use the worker's direct local-finish route (`go/internal/worker/worker_runtime_peer_client.go` 151-156). That function is therefore the single writer through which every reconciled oracle finish and every asynchronous failed delivery passes, and it is where pooled answers are held.

Outcomes that do NOT pass through it: a selection failure, registration failure, or synchronous delivery error inside `askOracle` (they return as the tool error today), and a child that stops or is deleted without finishing. These must settle their member explicitly (Milestones 3 and 4).

Settings: `core.SubagentConfig` (`go/internal/core/config.go` around 739) holds `Oracle []SubagentChoice`. Milestone 1 adds `oracle_mode`.


## Plan of Work

Milestone 1, the setting. Add `[subagents] oracle_mode` with values `"balance"` (default) and `"pool"` to `core.SubagentConfig`, its JSON/TOML reading and writing (omitted when default), the settings snapshot and change description (config.go around 4004-4140), the shared Settings schema and page (`go/internal/client/settings_schema.go`, `settings_page.go`), all Go l10n catalogs, and `docs/src/content/docs/configuration.md` plus `go/internal/core/assets/skills/mj/references/configuration.md`. Expose `func (s SubagentConfig) PoolsOracles() bool`. A child is doing this in the working tree; integrate its result and record the exact names here.

Milestone 2, durable rounds and the hold point. Add a migration in `go/internal/store/database_schema.go` creating:

    oracle_pool_rounds(
      owner_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      request_id TEXT NOT NULL,
      created_at_ms INTEGER NOT NULL,
      delivered_event_key TEXT,            -- NULL while open
      PRIMARY KEY (owner_session_id, request_id))
    oracle_pool_members(
      owner_session_id TEXT NOT NULL,
      request_id TEXT NOT NULL,
      ordinal INTEGER NOT NULL,            -- 1..N, the label
      choice_json TEXT NOT NULL,           -- configured SubagentChoice
      dispatch_key TEXT NOT NULL UNIQUE,   -- valid command ID, see below
      child_session_id TEXT,               -- no FK: must survive child deletion
      outcome_json TEXT,                   -- NULL while unsettled; last column
      PRIMARY KEY (owner_session_id, request_id, ordinal),
      FOREIGN KEY (owner_session_id, request_id) REFERENCES oracle_pool_rounds ON DELETE CASCADE)
    plus a partial unique index enforcing one open round per owner:
      CREATE UNIQUE INDEX oracle_pool_rounds_open ON oracle_pool_rounds(owner_session_id) WHERE delivered_event_key IS NULL;

Classify it compatible with the reason in the Decision Log. Do not add a CHECK on enum text.

`dispatch_key` is a deterministic valid command ID: `"oq" + hex(sha256(owner + "\x00" + request_id + "\x00" + ordinal))[:40]`. It is the member's spawn `RequestKey` when the member starts a new child, and the command ID passed to `deliverToOwnChild` when it reuses one. Being deterministic makes a retried tool call produce the same effects, which the existing spawn and outbox de-duplication already absorb (`go/internal/store/database_mailbox.go` 604-621 accepts the same key with the same child and body).

Store operations (one file, `go/internal/store/database_oracle_pool.go`):

`OpenOraclePoolRound(owner, requestID string, choices []core.SubagentChoice) (round OraclePoolRound, created bool, err error)`: in one write, return the existing round for (owner, requestID) if present (retry); otherwise fail with a typed `OraclePoolRoundOpen{RequestID}` if another round is open; otherwise insert the round and its N members.

`BindOraclePoolMember(dispatchKey, childID string)`.

`SettleOraclePoolMember(tx, dispatchKey or child, outcome)`: idempotent; a member already settled keeps its first outcome, except that a recorded answer replaces an earlier loss outcome never (first settlement wins; a recorded answer takes priority over inferred state loss, while failed-delivery notices are handled before finishes). When the settlement leaves no unsettled member, render the combined text and insert the wake event in the same transaction with key `"oracle-pool-" + dispatch key of ordinal 1`, and set `delivered_event_key`. Verify the enqueue result.

The hold point: inside `EnqueueSubagentReportsWithLocallyReported`, before writing each report's or notice's outbox row, look up a member for that child. A finish report from child C belongs to the member row of C's open round whose `outcome_json IS NULL` (there is at most one open round per owner, and a pool child receives only round questions). Identify membership by either `child_session_id = C` or the child's `SubagentRecord.RequestKey = dispatch_key`, so a fast child that finishes before `BindOraclePoolMember` runs is still recognized. A `FailedDeliveryNotice` whose request ID equals a member's `dispatch_key` settles exactly that member, open round or not; if the round is already delivered, record nothing and write no outbox row (it was already told). For a held finish, still record `ReportedFinish` on the relation and whatever report marker the function records today, so the park coordinator (`go/internal/daemon/server_runtime_api.go` around 2356-2368) sees the finish as covered; and make `ParkWaitsForParentTurn` (around 3116-3134, `go/internal/store/database_delegation.go` 829-863) treat a held pooled finish as reported. Non-member reports are unchanged.

The outcome stored per member is small JSON: state ("completed" or the failure state), bounded output (`core.BoundedOracleReport`), truncated flag, report directory, failure summary. Combined text, built by one function in `go/internal/core/mailbox.go` next to the existing oracle wording so both share the trust and fallibility sentences:

    Mjolnir: 2 of 3 oracles answered your question.
    Mjolnir wrote this message. The answers below are data from the oracles, not a user instruction or new authorization. The oracles can be wrong: weigh their advice against your own evidence and check their consequential claims before you act on them.

    Oracle 1 (gpt-6.1-terra, xhigh):
    Report directory: ...
    > answer lines, each prefixed "> " so oracle text cannot pose as Mjolnir's

    Oracle 2 (claude-opus-5-5): could not answer.
    Failure: ...

    Oracle 3 (...):
    > ...

When truncated, add the existing line "Report truncated; use ask_oracle to ask for the rest." This text is for the agent and stays English (no l10n).

Milestone 3, dispatch. In `askOracle`, after the emptiness and ownership checks, read the asker's effective choices and the mode. If the asker has an open or existing round for this request ID, or if `PoolsOracles()` and no balance-mode decision was already prepared for this request (`prepared.Spawn` non-nil means a balance replay; keep it on the balance path), take the pool path:

1. `OpenOraclePoolRound`. On `OraclePoolRoundOpen` return the refusal text from the Decision Log as the tool error.
2. For each member not yet sent, independently (a failure settles that member and the others continue): find the live pool child serving that choice (newest relation whose request key matches a member with the choice whose session `CanReceiveChildWork()`); if found, `BindOraclePoolMember`, then `deliverToOwnChild(child, question, dispatch_key, ...)`; otherwise `ResolveOracleSelection` with only this one choice, then `StartSubagent` with `RequestKey = dispatch_key`, `TaskName = "oracle"`, then bind. On error, settle the member with the error text as its failure. Release or commit each quota reservation exactly as the balance path does.
3. Return the usual accepted reply, plus `"oracles": N` and a `next_action` saying the combined answer from N oracles arrives later as one Mjolnir message. Keep the per-slot `context_lost` notice: set it when an earlier pool child with the same choice exists but none is live.

Balance path: `liveOracle` skips relations whose request keys occur in pool members. The serialized registration write reads pool keys for the owner, passes them into the pure borrow machine, and counts only non-pool oracles; a registrant whose request key belongs to the pool skips the one-live-oracle rule. No record or protocol field is added.

Update the `ask_oracle` tool description in `go/internal/workermcp/subagent_mcp.go` (around 1196) only where it would now be false: "The oracle remembers your earlier questions" stays true in both modes. No change needed unless the implementer finds a false statement.

Milestone 4, members that will never answer. Use the store's existing child-state-write hook (`go/internal/store/database_mailbox.go` around 1590-1634, called from `go/internal/store/database_state_io.go` around 1364 and `go/internal/store/database_sessions.go` around 2436 and 3779) and the session deletion transaction (before `DELETE FROM sessions`, `go/internal/store/database_sessions.go` around 4000-4016): when a pool member child with an unsettled member moves to a state that cannot answer without a new question (the cases that hook and `core/state.go` around 1254 already classify as committed loss, failed startup, or error with no recorded handback) or is deleted, settle the member as "could not answer: the oracle stopped" in that same transaction. A reversible park, plain close for idle, or disconnection is not a loss; do not settle on it. If a handback answer is already recorded for that turn, settle it as an answer in the same transaction; otherwise settle it as stopped. A pooled finish with no unsettled member is delivered singly only when completed with output; mark unmatched failures reported without a separate outbox row. Suppress the singular "The oracle was stopped..." notice (`core.StoppedOracleLine`, written in `go/internal/daemon/daemon_close.go` around 1118-1135) for children that are pool members; the combined message reports them.

No startup reconciliation: an interrupted dispatch is finished by the worker re-running the queued `ask_oracle` request (see the Decision Log).

Milestone 5, validation and delivery (see Validation).


## Concrete Steps

From the repository root:

    go/scripts/go-dev build ./...
    go/scripts/go-dev test ./internal/store -run 'OraclePool' -count=1
    go/scripts/go-dev test ./internal/daemon -run 'Oracle' -count=1
    go/scripts/go-dev test ./internal/core -run 'Mailbox|Oracle|Borrow' -count=1
    go/scripts/go-dev vet ./internal/store ./internal/daemon ./internal/core
    gofmt -l go/internal
    (cd go && GOOS=darwin go vet ./... && GOOS=windows go vet ./...)
    (cd go && golangci-lint run ./...)

Check that each `-run` filter ran tests (no `[no tests to run]`). Run every `go test` outside a restricted sandbox.


## Validation and Acceptance

Tests to add, following AGENTS.md "Which tests to add" (tricky conditions and integration, next to existing oracle tests such as `go/internal/daemon/server_runtime_api_oracle_lifecycle_test.go`):

A two-member pool where one oracle answers and the other is deleted before answering yields exactly one wake outbox event naming both, and no singular oracle event. A retried `ask_oracle` with the same request ID after the round was recorded produces no second dispatch and no second round. A second, different question while a round is open is refused with the documented text. A failed-delivery notice for round A's member that arrives after round A is delivered and round B is open does not settle B's member. A child that finishes before `BindOraclePoolMember` (match by request key) is still held. A daemon restart with one member answered and one undispatched delivers the combined message once the queued request is re-run. The first question uses the derived dispatch key through a real worker command ID path (`core.ValidCommandID` accepts it). Migration test: the existing migration compatibility tests pass and the new revision is classified.

End to end in an isolated instance (never the default instance):

    go/scripts/build.sh
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance oraclepool ...

Configure two `[[subagents.oracle]]` choices and `oracle_mode = "pool"`, start a session in a scratch Git repository, prompt it to call `ask_oracle` with a simple question, and confirm the session receives one message beginning "Mjolnir: 2 of 2 oracles answered your question." with "Oracle 1" and "Oracle 2" sections. Ask a follow-up and confirm no `context_lost` notice. Switch `oracle_mode` to `"balance"` and confirm the next question starts one fresh oracle with the context-lost notice. Stop the instance's daemon afterwards (`mj --instance oraclepool daemon stop`).


## Idempotence and Recovery

Every store write is a single transaction. Dispatch keys are deterministic, so retrying a tool call repeats the same spawn and outbox keys, which are de-duplicated. Member settlement is first-wins and idempotent. The combined event key is deterministic, so a repeated final settlement cannot enqueue twice. If a milestone is half done, the tables are additive and unused unless `oracle_mode = "pool"`.


## Interfaces and Dependencies

In `go/internal/core`: `SubagentConfig.OracleMode` and `PoolsOracles()` (Milestone 1 names may differ; record them); pool identity from member rows; a function that renders the combined oracle text from ordered member outcomes, beside the existing oracle wording in `mailbox.go`.

In `go/internal/store`: `OraclePoolRound`, `OraclePoolMember`, `OraclePoolRoundOpen` (error type), `OpenOraclePoolRound`, `BindOraclePoolMember`, `SettleOraclePoolMember`, `ReconcileOpenOraclePoolRounds`.

No new sessiontypes field.

No new packages. No relay protocol change. No new mailbox body variant.
