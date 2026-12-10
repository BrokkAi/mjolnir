# Replace workers whose events the daemon cannot verify, and step past unreadable history

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

On 2026-12-10 three sessions on the owner's machine turned red after the daemon was upgraded to the Go 3.2.0 build while their workers were still Rust 3.0.0 builds. Every prompt failed with "the command was not sent to the worker: verify relay attachment event chain: relay event 5236 digest is invalid". The worker was healthy; the daemon could not verify one event the worker had written, declared the worker "unreachable", retried forever, and never replaced the old worker with the current build. Neither `mj restart` nor `mj suspend` could help, because both start by syncing over the same broken connection.

After this change, three things are true. First, the session shows a distinct state ("unverified events") instead of "unreachable", naming the event that failed. Second, when the worker runs an older build than the daemon, the daemon replaces it with the current build as soon as the worker is idle, without needing to verify the worker's history first, and never while it is busy. Third, when a worker reports that part of its journal is unreadable and names a cursor past the damage, the daemon takes a fresh copy of the worker's current state at that cursor, records a visible transcript notice saying how many events were skipped, and continues normally.

To see it working: install the build, and the three stuck sessions on the owner's machine recover by themselves once their workers are idle. Their transcripts gain a notice like "1 event (5236) could not be verified and was skipped", and prompts are accepted again. Automated tests reproduce the same sequence with a synthetic event.


## Progress

- [x] (2026-12-10 04:30Z) Diagnosis: digest mismatch is a Rust/Go float formatting difference (Rust `6.640116052643908e-6`, Go `0.000006640116052643908`); only event 5236 is present in the journal. Confirmed by replaying the journal copy through `core.ValidateRelayEventSelf`.
- [x] (2026-12-10 05:10Z) Read-only investigations of the daemon side and worker side finished (see Surprises & Discoveries).
- [x] (2026-12-10 05:40Z) Owner approved parts A, B and C, with a visible transcript notice for skipped events, and installation after pushing.
- [ ] Milestone 1 (part C): worker flags unreadable-history refusals; daemon cuts past them over existing history with a notice.
- [ ] Milestone 2 (parts A and B): typed verification error, new view state, upgrade observation and no-sync idle reservation for unverifiable workers.
- [ ] Integrated review, commit, `request_review`, push.
- [ ] Install, then confirm the three stuck sessions recover.


## Surprises & Discoveries

- Observation: the float formatting difference is the whole cause; every other byte of the 26 KB observation matches.
  Evidence: `cmp` of the worker's stored observation and Go's `relayMarshalJSON` re-encoding first differs at the `quota` probability; Rust's formatter (ryu) switches to exponent form below 1e-5, Go's below 1e-6. Integral floats also differ (Rust `1.0`, Go `1`).
- Observation: a Go worker opened on the Rust-written `relay.db` keeps it unchanged and never serves the bad event. An attach after 5235 is refused with a non-retryable `Desynchronized` error whose detail names `EarliestAvailable = 5236` (the frontier); an attach after 5236 returns an empty page.
  Evidence: scratch test on a copy of the real database (worker-side investigation report). Code: `desynchronizedAfterUnreadableOutbox` in `go/internal/worker/relay_replay.go`, `recoveryCursorAfter` in `go/internal/worker/relay_db.go`.
- Observation: the daemon never reads `EarliestAvailable`. On `Desynchronized` it runs `RepairProjection`, which rebuilds from a checkpoint below the damage and hits it again, so sync loops forever.
  Evidence: `syncReads` in `go/internal/sessionruntime/session_manager_standalone.go` (around the `RelayDesynchronized(result)` branch).
- Observation: the background upgrader only ever sees sessions that are connected and quiet, and the daemon deletes a session's upgrade policy when its view becomes disconnected. Even if it tried, the idle reservation syncs first and would fail on the same event.
  Evidence: `publishSession` and `observeBackgroundPolicy` in `go/internal/daemon/daemon_snapshot.go`; `handleLease` in `go/internal/sessionruntime/session_manager_actor.go` syncs before leasing; `UpgradeSessionWorker` in `go/internal/controller/controller_worker_restart.go`.
- Observation: the daemon already receives the worker's build (relay hello) and full operational state (`RelayClient.Status`) before the event check fails, and throws both away.
  Evidence: `connectStandaloneInner` calls `client.Status` before `SyncInPlace`.


## Decision Log

- Decision: do not fix the float encoding in this plan; fix the daemon's handling of a worker it cannot verify.
  Rationale: owner's choice. Any future encoding drift, or real journal damage, would wedge sessions the same way; the handling fix covers all of them.
  Date/Author: 2026-12-10, owner.
- Decision: skipped events are visible. The daemon appends a system notice to the transcript naming how many events were skipped and their ordinal range.
  Rationale: owner approved. Silent gaps would make later transcript reading misleading.
  Date/Author: 2026-12-10, owner and parent agent.
- Decision: the worker, not the daemon, decides that history is unreadable. The worker adds an explicit `unreadable_history` flag to its `Desynchronized` refusal detail, and the daemon acts on the flag. The daemon does not infer unreadability from cursor arithmetic.
  Rationale: one owner per fact (AGENTS.md). A daemon-side guess from cursors would be a second predicate for the same question. Older Go workers without the flag keep today's behaviour; this is acceptable because the Go build is days old and such workers are replaced by the normal idle upgrade.
  Date/Author: 2026-12-10, parent agent.
- Decision: only replace a worker when its build differs from the daemon's current worker build, and only through the worker's atomic `ReserveIdle` hold. Never stop a worker on the basis of a `Status` snapshot alone. If the worker is busy, refuses the hold, or does not support it, the attempt is deferred and retried by the existing upgrade policy.
  Rationale: AGENTS.md requires worker replacement to wait for idle, because the worker owns the running turn. `ReserveIdle` closes the gap in which a queued or autonomous turn could start between an idle check and the stop. Replacing a current-build worker with the same build cannot change anything; for that case part C applies directly.
  Date/Author: 2026-12-10, parent agent.
- Decision: the cut past unreadable history requires a quiescent worker, as the existing adoption cut does. While the worker is busy, the daemon reports the unverified-events state and retries on its normal reconnect backoff.
  Rationale: the current-state copy (`LiveSessionBaseline`) is only coherent when no turn, shell or harness terminal is running; the worker already refuses otherwise. Building a partial cut for a busy worker would be a second, riskier mechanism.
  Date/Author: 2026-12-10, parent agent.
- Decision: add a new view error kind and API relay state named `unverified_events`, instead of reusing `unreachable` or `projection_integrity`.
  Rationale: `unreachable` is false (the worker answers) and `projection_integrity` means the daemon's own stored projection disagrees with itself, and the actor treats it as suppressing recovery. A wrong label sent the owner looking in the wrong place. Clients that do not know the new kind are older UI builds; per AGENTS.md no compatibility code is added for stale UIs.
  Date/Author: 2026-12-10, parent agent.
- Decision (Milestone 2): `UnreadableHistoryAwaitingIdle` is defined in `go/internal/sessionruntime/worker_client_errors.go` (Milestone 2's file), with value receivers; Milestone 1 returns the value form and the detector also accepts the pointer form. `RelayEventVerificationFailure` synthesizes a verification error from it so both classify the same way, and `withVerificationObservation` can attach hello/Status onto either form.
  Rationale: Milestone 1 had not landed when Milestone 2 started; one shared definition in the sessionruntime package avoids a duplicate type when both land.
  Date/Author: 2026-12-10, Milestone 2 implementer.
- Decision (Milestone 2): the unverified lease carries a bare `RelayClient` inside a minimal `StandaloneSession` (client + operational snapshot + job sets, no projection), marked `ManagedSessionLease.Unverified`. It is never synced and never released back to the actor (`Release` drops it); `ReplaceConnection` clears the flag once the replacement connection is installed. The actor takes `ReserveIdle` itself before granting; the controller keeps that client open until the stop is confirmed, then the existing stop/install/start/`finishReplacement` steps run unchanged. Admission label: "worker swap (unverified)".
  Rationale: reuses the existing lease ownership machinery (the actor stands down while leased, so its reconnect cannot race the hold) instead of a parallel connection type through controller and daemon.
  Date/Author: 2026-12-10, Milestone 2 implementer.
- Decision (Milestone 2): on an established connection, `tickFailed` asks `Status` once (5s bound) before dropping the connection, so the unverified view carries fresh hello/Status there too; on the connect path the already-obtained values ride the error. Catch-up page clipping failures are wrapped as verification errors at their two call sites in `worker_client_relay.go` (the transport helper is unchanged).
  Rationale: the connect path is where the stuck sessions fail, but a worker that goes bad mid-connection must publish the same observation or the supervisor never sees it.
  Date/Author: 2026-12-10, Milestone 2 implementer.
- Decision (Milestone 2): no `web/` change. The viewer does not consume `relay.state` anywhere (no RelayHealth type in `web/src`); an unverified view is disconnected, so the existing unreachable attention already renders it. The API state is still added server-side for CLI/API clients.
  Rationale: plan said render wherever the other kinds are rendered; in `web/` the other kinds render only through attention, which needs no change. Inventing a new viewer surface was not asked for.
  Date/Author: 2026-12-10, Milestone 2 implementer.
- Decision: `UnreadableHistoryAwaitingIdle` is defined in `go/internal/sessionruntime/worker_client_errors.go` (Milestone 2's file) with the agreed shape `struct{ Err error }` plus `Error`/`Unwrap`; Milestone 1's cut returns it from Milestone 1's code. Milestone 1 initially defined it in `session_manager_standalone.go`; the duplicate was removed when Milestone 2 defined the same type for its classifier.
  Rationale: one definition for the shared error; the two children defined it independently in the same checkout.
  Date/Author: 2026-12-10, Milestone 1 child.
- Decision: the cut's busy pre-check reads the adoption-blocker facts off the worker's published operational state (open turn or harness turn, tools in flight, cancelling prompt, context reset, started shell, live harness terminal) instead of `HasWorkInFlight`. The baseline download remains the authority: a quiescent refusal from it maps to the same awaiting-idle error.
  Rationale: `HasWorkInFlight` also counts a harness still opening, which never blocks a live cut and would wedge the cut on exactly the workers that most need it; the worker-side blockers it cannot see (held native turns, configuration dispatch, goal resume) are still caught by the download refusing or holding.
  Date/Author: 2026-12-10, Milestone 1 child.
- Decision: `InstallLiveSessionBaselineOverHistory` reports a stored-cursor mismatch as `(false, nil)`, the same refusal shape the before-history install uses for existing history; only a generation mismatch is a `ProjectionSupersededError`.
  Rationale: matches the existing install's contract, which the adoption caller already handles by reloading the durable projection.
  Date/Author: 2026-12-10, Milestone 1 child.
- Decision: closing the old projection's active turn in `AdvanceMaterializedSessionPastUnreadableHistory` synthesizes an interrupted `LastTurnOutcome` at the new frontier and clears `ActiveTurn`. `SessionTitle` and `LastCommandResult` carry over from the existing projection; the adoption-only unavailable-questions notice is not repeated (the skipped-events notice is the one appended item).
  Rationale: the active turn's completion is among the skipped events, so no outcome was ever projected; leaving the previous turn's outcome in place would mislabel the last turn.
  Date/Author: 2026-12-10, Milestone 1 child.
- Decision: supersedes the busy pre-check entry above. The cut installs the adoption progress watch scoped to its own call (previous watch restored after), requests the baseline under a child context, and stops at the first Waiting payload with non-empty blockers, returning `UnreadableHistoryAwaitingIdle` naming the worker's blockers. A parent-context cancellation stays a cancellation. There is no daemon-side quiescence predicate and no refusal-text matching.
  Rationale: review fix requested by the parent agent. The worker's `adoptionBlockers` is the single owner of quiescence; a daemon-side re-derivation is a second predicate, and the real worker never refuses textually — it holds the request and streams Waiting payloads. Verified in code: `withBulk` carries the watch to the bulk client and detaches it after; SSH-lane clients abandon only that disposable bulk client, while a same-client connection (local targets, test duplex) is abandoned by the exchange's cancel rule and replaced by the actor's normal reconnect after the tick failure.


## Outcomes & Retrospective

Not yet started.


## Context and Orientation

Mjolnir runs agent sessions. The daemon (`mj daemon-run`, code in `go/internal/daemon` over `go/internal/controller` and `go/internal/sessionruntime`) is the control plane: it owns the SQLite store, session records and lifecycle operations. Each session has a worker process (`mj-worker`, installed in the session's worker root as `hel`, code in `go/internal/worker`) that runs the agent harness and owns a journal, the "relay database" `relay.db` in the worker root. The worker records everything that happens as numbered "relay events" (ordinal 1, 2, 3, ...). Each event carries a digest: a SHA-256 hash over a canonical JSON encoding of the event. The daemon keeps its own copy of the session, called the "projection" or "materialized session" (`core.MaterializedSession`), built by applying relay events in order; `AppliedEventOrdinal`/`AppliedEventDigest` record how far it has applied.

The daemon talks to a worker over the "relay" protocol. "Attach" asks the worker for events after a cursor (an ordinal and its digest). The daemon checks each received event in `RelayClient.decodeAttachment` (`go/internal/sessionruntime/worker_client_relay.go`) by calling `core.ValidateRelayEvent`, which recomputes the digest (`core.ValidateRelayEventSelf` in `go/internal/core/relay_snapshot_digest.go`) using `core.SerdeJSON` in `go/internal/core/relay.go`. Acknowledging a cursor lets the worker prune events up to it.

A session "actor" (`go/internal/sessionruntime/session_manager_actor.go`) owns the daemon's connection to one worker. On each tick it syncs. When sync fails, `tickFailed` drops the connection, counts failures, logs "session worker is unreachable", and after two failures publishes a disconnected view with a `wiretypes.ViewError` (kinds in `go/internal/wiretypes/daemon_types.go`: `unreachable`, `target_missing`, `projection_integrity`). The HTTP API maps the view error to a `RelayState` (`go/internal/server/server_api_types.go`, `RelayStateOf`); the TUI (`go/internal/chat`), CLI (`go/internal/cli`) and web viewer (`web/`) render it. The actor retries forever with backoff from 1 s doubling to 30 s.

Background worker upgrade: the daemon publishes a `WorkerUpgradeObservation` for a session from `publishSession`/`observeBackgroundPolicy` in `go/internal/daemon/daemon_snapshot.go`, only for connected, quiet sessions. `superviseWorkerUpgrades` in `go/internal/daemon/worker_upgrade.go` keeps a per-session `policyState`; `policyState.due` requires the session to be quiet and in durable state `Running` and the worker build to differ from the current one. A due session gets `runWorkerUpgradeAttempt`, which calls `Controller.UpgradeSessionWorker` in `go/internal/controller/controller_worker_restart.go`. That function prepares the harness and stages the new binary (no worker connection needed), then takes an idle reservation through `IdleWorkspaceLeaseAcquireForUpgrade` (`go/internal/controller/controller_checkpoint_workspace_lease.go`). The reservation asks the actor for its connection (`handleLease`, which syncs first), checks idleness, sends the relay request `ReserveIdle` (the worker then refuses new work until the hold is released or the connection drops), and syncs again. It then stops the old worker through the control script `hel stop` (no relay needed), installs the new binary over `{worker_root}/hel`, starts it on the same root, connects, waits for the native session, and hands the new connection to the actor (`lease.finishReplacement`). An upgrade attempt holds daemon handoff admission only during the swap (see AGENTS.md "Control plane and data plane").

Worker side of unreadable history: when the worker reads its outbox for an attach and an event fails `core.ValidateRelayEventSelf`, `relayRawOutboxPage.decode` (`go/internal/worker/relay_db.go`) returns `unreadableRelayOutbox`, and `desynchronizedAfterUnreadableOutbox` (`go/internal/worker/relay_replay.go`) answers with a non-retryable `Desynchronized` protocol error. Its detail `core.RelayErrorDetailDesynchronized` (`go/internal/core/relay_protocol.go`) carries `EarliestAvailable`/`EarliestDigest`, computed by `recoveryCursorAfter`: the first self-valid event after the damage, or the frontier. Attaching after that cursor works. The same detail type is also produced for ordinary desynchronization in `go/internal/worker/relay.go` (cursor behind retention or unknown).

"Live-baseline cut": an existing recovery step used by orphan adoption. The worker builds a `core.LiveSessionBaseline` (`go/internal/core/relay_live_baseline.go`; built by `DurableRelay.LiveSessionBaseline` in `go/internal/worker/relay.go`) holding its full operational state at its latest event, queued prompts, delivered startup prompts, pending questions and native sub-agent state. It refuses unless the worker is quiescent. The daemon downloads it with `RelayClient.LiveSessionBaseline`, converts it with `transcript.MaterializedSessionFromLiveBaseline` (`go/internal/transcript/projection_live.go`), which builds a fresh projection with an "adoption history unavailable" notice, and installs it with `store.InstallLiveSessionBaseline` (`go/internal/store/database_materialized.go`). That install deliberately does nothing when the session already has applied events (`applied_event_ordinal > 0`). `AdoptionNeedsCut` and `connectStandaloneInner` in `go/internal/sessionruntime/session_manager_standalone.go` show the adoption flow.


## Plan of Work

### Milestone 1: step past unreadable history (part C)

At the end of this milestone, a daemon attached to a current Go worker whose journal holds an event that fails its own digest check recovers by itself once the worker is idle, and the transcript shows a notice. Before it, the daemon loops in `RepairProjection` forever.

In `go/internal/core/relay_protocol.go`, add `UnreadableHistory bool` with JSON name `unreadable_history` and `omitempty` to `RelayErrorDetailDesynchronized`. Keep decoding tolerant of its absence. In `go/internal/worker/relay_replay.go`, `desynchronizedAfterUnreadableOutbox` sets it to true. No other producer sets it. Confirm that an older daemon decoding a detail with the new key still decodes it (unknown keys must be ignored by `UnmarshalJSON` for this type); if not, the field must not be added this way and the Decision Log must record the alternative.

In `go/internal/sessionruntime/session_manager_standalone.go`, in `syncReads`, before the generic desynchronized handling, detect a `Desynchronized` refusal whose detail has `UnreadableHistory` set and whose `EarliestAvailable` is above the daemon's applied ordinal. For it, call a new method on `StandaloneSession`, `cutPastUnreadableHistory(ctx, detail)`. That method downloads the worker's `LiveSessionBaseline`, checks it belongs to this session and that `baseline.State.LatestOrdinal >= detail.EarliestAvailable`, builds the advanced projection, installs it under the connection's projection generation, reloads the projection, and lets the sync loop continue from the new frontier. If the worker refuses the baseline because it is not quiescent, return a typed error (`UnreadableHistoryAwaitingIdle`, wrapping the worker's refusal) so the actor shows the unverified-events state and retries; never fall into `RepairProjection` for this refusal.

In `go/internal/transcript/projection_live.go`, add `AdvanceMaterializedSessionPastUnreadableHistory(existing *core.MaterializedSession, baseline *core.LiveSessionBaseline, skippedFrom, skippedThrough uint64) (core.MaterializedSession, error)`. It keeps the existing transcript items, sets the applied cursor to the baseline frontier, takes execution (idle), configuration, goal, pending questions and queued prompts from the baseline exactly as `MaterializedSessionFromLiveBaseline` does (factor the shared part rather than copying it), closes any turn the old projection still shows as active, and appends one system transcript item at position equal to the new frontier with a stable ID derived from the skipped range. The text says, for example, "1 event (5236) could not be verified and was skipped" or "N events (A–B) could not be verified and were skipped". `skippedFrom` is the daemon's applied ordinal plus one; `skippedThrough` is the baseline frontier.

In `go/internal/store/database_materialized.go`, add `InstallLiveSessionBaselineOverHistory(materialized *core.MaterializedSession, baseline core.LiveSessionBaseline, expectedGeneration uint64, previous core.RelayCursor) (bool, error)`. It commits in one transaction exactly what `InstallLiveSessionBaseline` commits (materialized session, steering, native agents and native replay phases, pending questions and the mailbox notification), but instead of refusing existing history it requires that the stored applied cursor equals `previous` and that the new frontier is above it, and returns `ProjectionSupersededError` or a refusal otherwise. Share the body with `installLiveSessionBaselineWith` instead of duplicating it.

### Milestone 2: a typed state and replacement for unverifiable workers (parts A and B)

At the end of this milestone, a daemon whose check rejects an event from an older-build worker shows `unverified_events`, and replaces the worker with the current build when the worker is idle. With Milestone 1, the new worker then refuses the old event with `unreadable_history`, and the daemon cuts past it.

Part A. In `go/internal/sessionruntime/worker_client_errors.go`, add `RelayEventVerificationError{Ordinal uint64; Err error}` with `Error`/`Unwrap`, and a detector `RelayEventVerificationFailure(err error) (*RelayEventVerificationError, bool)` using `errors.As`. Wrap every daemon-side failure of `core.ValidateRelayEvent` on received events and the frontier mismatch in `decodeAttachment`, and the equivalent checks on catch-up pages in the same file. Do not change `core.ValidateRelayEvent` itself; the worker relies on its plain errors. Wrap `UnreadableHistoryAwaitingIdle` errors from Milestone 1 so they classify the same way. Add `ViewErrorKindUnverifiedEvents = "unverified_events"` in `go/internal/wiretypes/daemon_types.go` and `RelayStateUnverifiedEvents` in `go/internal/server/server_api_types.go`, mapped in `RelayStateOf`, and render it wherever the other kinds are rendered (`go/internal/chat`, `go/internal/cli`, `go/internal/daemon/daemon_attention.go`, `go/internal/daemon/pollers_runtime_feed.go`, `web/`). Use wording such as "worker events failed verification" and keep the detail text. In `tickFailed` (`session_manager_actor.go`), publish this kind for a verification failure (no two-failure delay is needed because the failure is deterministic), do not take the projection-integrity branch, and do not enter transport recovery (`recoverWorker`); the worker is alive.

Part B, observation. When `connectStandaloneInner` fails with a verification error, it must return to the actor the worker build from the relay hello and the operational state from `Status` that it already obtained. Carry them on the error value (for example fields on `RelayEventVerificationError` filled in by the connect path) rather than in a second cache. The actor publishes them with its disconnected view, so `publishSession` in `go/internal/daemon/daemon_snapshot.go` can send a `WorkerUpgradeObservation` for such a session: quiet computed from that operational state with the same `IdleFor` logic connected sessions use, the reported worker build, and a flag `Unverified bool`. Do not delete the session's upgrade policy for this view kind. Each actor retry (at most every 30 s) refreshes the observation, so a busy worker becomes due once it goes idle. `policyState.due` (`go/internal/daemon/worker_upgrade.go`) keeps its rules: durable state `Running`, quiet, build differs, normal backoff after a failed attempt.

Part B, swap. In `Controller.UpgradeSessionWorker`, when the observation is `Unverified`, take the idle reservation without syncing. Add a reservation path, for example `IdleWorkspaceLeaseAcquireUnverified`, in `go/internal/controller/controller_checkpoint_workspace_lease.go`, which asks the actor for a lease in a new mode. The actor, holding no connection, opens a fresh `RelayClient` (hello and `Status` only, no attach), checks that the worker build still differs and that `IdleFor` reports idle, sends `ReserveIdle`, and keeps that client open as the lease's connection until the stop is confirmed. The actor must not start its own reconnect attempts while this lease is out; the lease owns the worker connection, as for a normal lease. If `ReserveIdle` is refused, unsupported, or the worker is busy, return the existing deferred outcome (`SessionNotIdle`), never a stop. After the reservation, the existing stop, install, start, connect and `finishReplacement` steps run unchanged. The post-start wait syncs the new worker; with Milestone 1, that sync performs the cut past unreadable history. Name the admission label distinctly (for example "worker swap (unverified)") as AGENTS.md requires.

### Ownership between implementers

Milestone 1 owns `go/internal/core/relay_protocol.go`, `go/internal/worker`, `go/internal/transcript/projection_live.go`, `go/internal/store/database_materialized.go`, and `syncReads` and new methods in `go/internal/sessionruntime/session_manager_standalone.go`. Milestone 2 owns `go/internal/sessionruntime/worker_client_errors.go`, `worker_client_relay.go`, `session_manager_actor.go`, `connectStandaloneInner` in `session_manager_standalone.go`, `go/internal/daemon`, `go/internal/controller`, `go/internal/wiretypes`, `go/internal/server`, `go/internal/chat`, `go/internal/cli` and `web/`. Milestone 2 depends on Milestone 1 only for `UnreadableHistoryAwaitingIdle`; agree on that type's name and package (`sessionruntime`) up front.


## Concrete Steps

Work from the repository root, `/home/jonathan/Projects/mjolnir/.mj/clones/22a738d8a9a661ffcc2498fcfaa4ab47` on the owner's machine. Compile and focused tests:

    go/scripts/go-dev build ./...
    go/scripts/go-dev test ./internal/<pkg> -run '<filter>' -count=1
    go/scripts/go-dev vet ./internal/<pkg>
    gofmt -l <changed files>
    cd go && GOOS=darwin go vet ./... && GOOS=windows go vet ./...
    cd go && golangci-lint run --new-from-rev=origin/master ./...
    go/scripts/sumcheck

Run `go test` outside the sandbox. Check that every filter ran at least one test (Go prints `[no tests to run]` and still reports `ok`). Because Milestone 2 changes a wire type, run the changed packages' tests whole, and from `tests/e2e/web` run `node --test *.unit.test.mjs` and `npx playwright test --project deterministic`.


## Validation and Acceptance

Tests to add, following AGENTS.md "Which tests to add":

A synthetic fixture stands in for the Rust-written event: take a Go-encoded `turn_assessment_updated` event that contains a probability between 1e-6 and 1e-5, rewrite that number's text into exponent form (for example `6.640116052643908e-6`), and compute the digest over the rewritten bytes with the same domain and payload layout as `core.RelayEventDigest`. Store it in a worker's `relay.db` (or serve it from a test relay) so that `core.ValidateRelayEventSelf` rejects it exactly as it rejected event 5236. Do not check in the owner's real journal; it holds private transcript text.

For Milestone 1, a test in `go/internal/sessionruntime` (or the package that already runs a real worker relay against a daemon projection) opens a real Go `DurableRelay` with the fixture as the newest unacknowledged event, connects a daemon session at the previous cursor, and asserts: the sync completes; the projection's applied cursor equals the worker frontier; the transcript ends with the skipped-events notice naming the ordinal; and a second sync is a no-op. A second case asserts that while the worker is not quiescent the sync returns `UnreadableHistoryAwaitingIdle` and leaves the stored projection unchanged, and that it succeeds after the worker goes idle. Add a protocol test that a `Desynchronized` detail containing `unreadable_history` decodes in the daemon client and that one without it decodes as false.

For Milestone 2, a test drives the actor and upgrade path against a worker that serves the fixture event without self-checking (a hand-written fake relay is fine, since a real current worker refuses instead). Assert: the published view kind is `unverified_events`; a `WorkerUpgradeObservation` with `Unverified` is sent; while the fake worker reports busy or refuses `ReserveIdle`, the attempt is deferred and the worker is never stopped; once idle, the reservation succeeds without any attach. Extend an existing golden test for the API or TUI session state to include the new state instead of adding a new family.

End-to-end acceptance on the owner's machine after install (the owner authorized installing): `scripts/install.sh` from a clean checkout of the pushed commit, then watch the daemon log `~/.local/share/mjolnir/logs/mj-daemon-*.log`. For each stuck session (session IDs starting `dc5f5120`, `0b5fe8d9`, `ca5bf892`), expect "replaced the session worker with the current build", then no further "digest is invalid" lines, the transcript notice, and a prompt sent to the session being accepted.


## Idempotence and Recovery

All code steps are additive and can be re-run. The cut is guarded by the projection generation and the expected previous cursor, so a repeated or racing cut either installs once or reports the projection as superseded. The upgrade path keeps the existing restart intent records (`BeginWorkerRestart`/`FinishWorkerRestart`), so a daemon restart mid-swap resumes or completes as today. If a test instance is used, stop its daemon afterwards with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance <name> daemon stop`.


## Artifacts and Notes

The failing log line on the owner's machine:

    WARN mj_session_runtime: session worker is unreachable session_id="dc5f5120..." projection_integrity=false error="verify relay attachment event chain: relay event 5236 digest is invalid"

The differing bytes:

    worker (Rust): "quota":6.640116052643908e-6
    daemon (Go):   "quota":0.000006640116052643908


## Interfaces and Dependencies

In `go/internal/core/relay_protocol.go`, `RelayErrorDetailDesynchronized` gains:

    UnreadableHistory bool `json:"unreadable_history,omitempty"`

In `go/internal/sessionruntime`:

    type RelayEventVerificationError struct {
        Ordinal     uint64
        Err         error
        WorkerBuild *string                     // from the relay hello, when known
        Operational *core.RelayOperationalState // from Status, when known
    }
    func RelayEventVerificationFailure(err error) (*RelayEventVerificationError, bool)
    type UnreadableHistoryAwaitingIdle struct{ Err error }
    func (s *StandaloneSession) cutPastUnreadableHistory(ctx context.Context, detail core.RelayErrorDetailDesynchronized) error

In `go/internal/transcript/projection_live.go`:

    func AdvanceMaterializedSessionPastUnreadableHistory(existing *core.MaterializedSession, baseline *core.LiveSessionBaseline, skippedFrom, skippedThrough uint64) (core.MaterializedSession, error)

In `go/internal/store/database_materialized.go`:

    func InstallLiveSessionBaselineOverHistory(materialized *core.MaterializedSession, baseline core.LiveSessionBaseline, expectedGeneration uint64, previous core.RelayCursor) (bool, error)

In `go/internal/wiretypes/daemon_types.go` and `go/internal/server/server_api_types.go`:

    ViewErrorKindUnverifiedEvents ViewErrorKind = "unverified_events"
    RelayStateUnverifiedEvents    RelayState    = "unverified_events"

`WorkerUpgradeObservation` (in `go/internal/daemon`) gains `Unverified bool`. Implementers may adjust exact names if the code calls for it, recording the change in the Decision Log.
