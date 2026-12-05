# Model-check the worker relay dispatch and mailbox delivery protocols

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Two protocols in Mjolnir have produced a steady stream of bugs that only appear when a crash, a restart, a lost reply or a lifecycle change lands at an unlucky moment. The first is the worker relay: how a session's worker accepts turn commands, sends them to the coding agent, and recovers them after a crash. The second is mailbox delivery: how the daemon delivers `send_message` and other mailbox events to a session that may be busy, parked, suspended or moving. Ordinary tests rarely hit these orderings because each needs a specific interleaving.

After this plan, the decisions in the in-scope parts of each protocol are made by one pure Rust function per protocol that production code calls. "Pure" means the function does no input or output, reads no clock and draws no random numbers; it takes the current state and one event and returns the new state plus a list of effects (writes, messages, sends) for a thin driver to carry out. Because the function is pure, a model checker can run the same production function under every ordering of crashes, restarts, lost replies, retries and lifecycle changes that we allow, and report the shortest sequence of steps that breaks a stated property.

A developer sees it working by running `cargo test -p brokk-mj-core relay::dispatch_machine` and `cargo test -p brokk-mj-core mailbox::delivery_machine`. The property checks pass on current code. Each "mutant" test removes one protecting rule, which reintroduces a past bug such as the one fixed in commit `91b99f076`, and the checker finds a counterexample for the named property and prints it. Existing relay, store and daemon tests keep passing unchanged, because the extraction does not change behaviour, persisted formats or wire protocols.


## Progress

- [x] (2026-12-04 18:00Z) Read-only maps of the relay and mailbox protocols and a Stateright feasibility spike, done by three child agents. Their findings are folded into this plan.
- [x] (2026-12-04 18:25Z) Milestone 0: added `stateright = "0.31"` to `[workspace.dependencies]` in `Cargo.toml` and as a dev-dependency of `mj-core/Cargo.toml`; `cargo check -p brokk-mj-core --tests` passes (20.9 s, no warnings).
- [x] (2026-12-04 18:45Z) Milestone 0: committed; worktrees `.mj/worktrees/relay-machine` and `.mj/worktrees/mailbox-machine` created at that commit; implementers started.
- [x] (2026-12-05 00:10Z) Milestone R1 committed as `e6a0c1d72` and merged locally as `c5d46ddba`.
  - Scope, as approved: claim selection and the claim commit, same-ID resend deduplication, the outcome decision, and the recovery decisions (in-flight settlement, choosing the continuation, native-use evidence, `Close` replay). Interruption's journal write goes through a prepare/commit split as commit-as-event.
  - Worker-owned follow-ups: new-command admission (`submit_command_inner`), claim gating, completion follow-up actions (`commands.rs:3200`), relay-local finishing, checkpoint owner-loss, `RunUserShell` interruption, and the other callers of `append_relay_event`.
  - The model starts from accepted commands (an ordinary prompt and `Close`) and interleaves claim, commit result, harness receipt, outcome, crash and recover, lost reply with resend, and hold set and clear.
  - "Settled" includes a closed relay whose queued command is preserved in the durable image.
  - Results: 4 passed and 1 ignored (the deeper fault configuration, 53.9 s with `--ignored`) in 3.09 s; worker relay 668 passed, 1 ignored; worker lib 1306 passed, 10 ignored.
  - Mutants caught: native-use omission (`91b99f076`), rendered-payload replay (`8a8ea94d0`), same-ID resend, preserved-queue loss, livelock.
- [x] (2026-12-05 05:00Z) Milestone R1b was implemented (`844de4099`, with review fixes `2c3d2026b` and `4993e7313`) and then **dropped by the user on 2026-12-05, without landing**. Three review rounds in a row found worker lifecycle handshakes that an exit on unknown durability must complete: the cleanup path that read the stopped writer, the flush on the shared fatal channel, the startup ordering, and the suspend and preparation handshakes. Commit errors stay retryable, as before R1b, and the assumption in `Surprises & Discoveries` stands.
- [x] (2026-12-05 03:30Z) Milestone R2 committed as `e11081355`, on top of checkpoints `f314439a5` and `0c780fb94`.
  - Both automatic retry kinds, capacity and authentication, ask one pure gate in the dispatch machine, which includes the uncertain-steer hold. It evaluates `driver_present_at` and `quiet_at` at a single instant that the driver passes in.
  - This fixes a production defect that R2's probe found: a capacity retry dispatched while a prompt was held behind an uncertain steer.
  - Steering eligibility goes through the machine.
  - A separate steering model composes these relay faults: crash and recover while a steer is uncertain, rollback or unknown durability on the steer's own write, and a Move hold set or cleared.
  - Results: model 8 passed, 1 ignored, in 4.66 s; relay 670 passed; worker lib 1308 passed; strict clippy passed.
  - Mutants caught: the `052b22174` authentication gate and the analogous old capacity gate.
  Stream R's planned milestones are complete. R2 and its review fix `5f0fcb148`, which separates the retry timer from wall-clock activity, were landed alone by cherry-picking onto origin/master, without R1b or M2.
- [x] (2026-12-04 19:10Z) Plan review round 1: revised liveness checking (cycle check plus terminal-state properties), R1 harness receipt and rendered-input tracking, M1 receipt precedence and #1616 scoping, M2 sender-queue arbitration; added `mj-core/src/model_check.rs`.
- [x] (2026-12-04 19:40Z) Plan review round 2: one shared successor function in `model_check.rs` for the cycle search and the new `is_terminal`; boundary applied to initial states; hold clearing made free; fingerprint collision finding overridden (Stateright uses the same fingerprints). Stream M found that senders can be told "delivery failed" for mail the worker accepted; recorded as a known defect.
- [x] (2026-12-04 19:55Z) Plan review round 3: two P2 findings accepted and deferred to this commit (claims, not receipts, are blocked by a hold; finite normalized model state identity), per the AGENTS.md rule against further review loops; plan commits pushed to `master` as `b3a7efcdf`.
- [x] (2026-12-04 21:00Z) Milestone M1 committed as `c2319f356` and merged into `master` as `ea6b9dcd4`. Results:
  - `cargo test -p brokk-mj-core mailbox::delivery_machine`: 9 passed in 3.77 s. These cover the base properties, the mutants for `b0a5dd7c0`, `d0c45f144` and `2b74434f9` (the late receipt and the replayed clear), a livelock mutant, both known-defect tests, and receipt-before-restore.
  - `brokk-mj-store mailbox`: 17 passed, plus 1 targeted restore test.
  - `brokk-mj-daemon mailbox`: 14 passed; `subagent_input`: 3 passed.
  - `cargo fmt --all --check` passed. Clippy stopped only on the three known `subagent.rs` errors, and passed with that lint suppressed.
  - A deliberate inversion of the moving-recipient hold made `moving_recipient_holds_mail` fail as expected; it was then restored.
- [x] (2026-12-04 21:40Z) M1 review fix `ac548fa32`, merged into `master`. Changes:
  - Clear, restore and startup cleanup each read only their candidate rows, in one query: pending rows; rows accepted after the cut; pending parent messages.
  - A finite row-state proof checks that `apply_row` changes no row outside those filters.
  - Cleanup reads a message body only through a `json_valid` guard.
  - The clear property checks an independently recorded pre-clear pending set, and a `ClearLeavesPending` mutant is caught.
  - A failed receipt write drives `RowCommitFailed` back to Ready, and a `ReceiptWriteStuck` mutant is caught.
  Results: store mailbox 18 passed; restore 1 passed; model 12 passed in 1.16 s.
- [x] (2026-12-04 23:30Z) Milestone M1b committed as `48fb9d059` and merged locally as `17c683021`. It fixes both mailbox defects.
  - Each delivery attempt is recorded in a new sidecar table, `mailbox_delivery_attempts`, immediately before the worker submit and after the availability and protocol checks.
  - A receipt is accepted only for the row's current attempt. Restore supersedes outstanding attempts, so a superseded worker's late receipt is rejected and the row is offered again.
  - Final startup cleanup or a final refusal with an attempt outstanding settles the row as uncertain. A row still being delivered keeps today's pending status, and destruction is unchanged.
  - The old unfenced receipt API was deleted; only tests used it.
  - Migration revision 179 (`MAILBOX_ATTEMPT_REVISION`) is breaking and raises the minimum compatible revision to 179, because an older daemon's SQL would mark an attempted row accepted without checking the attempt.
  - Both known-defect tests now pass as ordinary properties. Mutants caught: restore ignoring the fence (`Restore, Receipt`) and cleanup ignoring an outstanding attempt (`Cleanup, SenderRead`).
  - Results: model 18 passed; store mailbox 22; daemon mailbox 14; `subagent_input` 3; migration filter 63 passed, 1 ignored. Full clippy and fmt passed.
  The live-checkpoints Move/Restart switchover takes revision 180.
- [x] (2026-12-05 02:10Z) Milestone M2 committed as `61e465bf8`, with review fixes `670782bb9` and `a0bd3253b`. It is **not landed**: three review rounds in a row found defects in reconciling the peer route (see `Surprises & Discoveries`), and on 2026-12-05 the user chose to redesign the peer route as Milestone M2b before landing. The commits stay in the mailbox worktree as M2b's base.
  - Route choice (`message_route`, which uses an optional capability to tell "unknown" apart from "legacy") and the sender queue's peer and daemon claims are decided in `delivery_machine`.
  - Peer catch-up records the peer attempt in the revision-179 sidecar in the same transaction as the outbox insert, and applies the uncertainty rule there too. No schema or wire changes.
  - Mutants caught: an in-flight peer claim race (`2885ca996`), a request-ID rebind (`5a652651b`), and a catch-up that drops its peer attempt (the peer-route form of the "delivery failed for accepted mail" defect).
  - Results: core model 28; store mailbox 25; daemon mailbox 14; send_message 14; subagent_input 3; peer lost-acknowledgement cleanup integration 1; worker peer 45; claim 16.
  M2 was held, then landed with M2b, as described below.
- [x] (2026-12-05 07:00Z) M2 and M2b landed **without reconciling peer catch-ups** (the user chose option 1 on 2026-12-05). Landing commit `32c321c06`, on top of the M2 line and an M2b cherry-pick.
  - Kept: route ownership with the claim-race fix (`2885ca996` mutant), request-ID binding (`5a652651b` mutant), pruning through `apply_row`, the display fix (no Accepted without an accepted ordinal), the definition of uncertain, and the attempt and cleanup rules for the daemon route.
  - Removed: attempts recorded at peer catch-up, settlement at catch-up, and the protocol-106 `peer_may_have_delivered_request_ids` field with its plumbing, so the landing makes no relay protocol change.
  - Peer-route admission matches master's behaviour.
  - The peer-route "delivery failed for accepted mail" case is a known-defect model test (`[Cleanup, SenderRead]`) referencing #1752, which also tracks the admission case after a peer refusal. `sender_never_told_failed_after_acceptance` is guaranteed for the daemon route only.
  - Results: model 27; store mailbox 24; daemon mailbox 14; `subagent_input` 3; stopped admission 1; worker peer 22; worker claim 16; clippy and fmt passed.
  Stream M's milestones are complete.
- [ ] Parent integration: review, merge each milestone into `master`, request review, push, check CI.


## Surprises & Discoveries

- Observation: the relay already has a single writer thread and stores its whole state as one snapshot in SQLite, so the relay half is closer to a state machine than expected, but its "apply" methods are not a reducer.
  Evidence: `mj-worker/src/relay/writer.rs:45` spawns thread `mj-relay-writer` that applies every write in order. Commit `79a7fd0a7` (#1732) replaced `apply_relay_event` with domain methods on `RelaySnapshot` (for example `mj-core/src/relay/snapshot/commands.rs:397,522,918`) that apply already chosen facts; admission, claim, recovery and failure decisions still live in `mj-worker/src/relay/commands.rs`, `journal.rs` and `requests.rs`.

- Observation: Stateright's `eventually` property is not a liveness proof. It reports paths that end in a terminal or boundary state without meeting the condition, and it treats a revisited state as nonterminal, so cycles (retry loops) can hide a violation. It has no fairness assumptions.
  Evidence: `stateright-0.31.0/src/lib.rs:267-310` and `src/checker/bfs.rs:301-351` in the Cargo registry.

- Observation: "journal before execute" alone cannot make delivery to an external agent at-most-once if the agent can act and the worker crash before the completion is recorded. The property that can hold is "the worker never sends the same command to the harness twice, and a crash after a send leaves the outcome marked uncertain", which is how mj already behaves.
  Evidence: in the spike, the correct toy model passed and the buggy variant (execute, then journal) produced the trace `Retry(0), Retry(0), Deliver(0), Execute, Crash, Restart, Deliver(0), Execute`.

- Observation: the store marks a row failed during final child startup cleanup even if the worker has already accepted it, when the receipt has not committed yet; the later receipt overrides it.
  Evidence: `worker_receipt_wins_startup_archive_in_either_transaction_order`, `mj-store/src/database/mailbox.rs:573-590`; cleanup SQL at `mailbox.rs:421`; override at `mailbox.rs:461-465`.

- Observation: a sender can be told "message delivery failed" for a message the worker accepted. When a child reaches a terminal state, `settle_failed_parent_messages_with` (`mj-store/src/database/mailbox.rs`) marks every pending parent message without a stored receipt as failed. `subagent_message_result` reports that state to the sender. A receipt that was already on its way then overrides the row to Accepted, so a resumed child may act on a message its parent was told had failed.
  Evidence: Stream M; `mj-daemon/src/server_runtime/api.rs:2204-2243,7156-7181`; `mj-store/src/database/mailbox.rs:26-41`; the ordering is exercised by `worker_receipt_wins_startup_archive_in_either_transaction_order`.

- Observation and open risk, relay commit errors: the R1 combined model first found a `terminal_commands_settled` counterexample. A recovery commit wrote durably but reported an error, and the worker continued with a stale committed image that a later write overwrote the recovery with. Production cannot reach that path. Startup recovery errors make the worker exit (`mj-worker/src/relay.rs:1244`; `worker-bin/main.rs:718-755`). Claim and outcome commit errors in the live coordinator end a non-Closed worker (`mj-worker/src/worker_runtime/unix/dispatch.rs:1963-1978,2272-2296`). A post-`commit_image` error (`spoil_checkpoint_cut`, `journal.rs:582-589`) leaves the cache and working snapshot both advanced. Only request-handler commit errors are retryable while the writer continues (`requests.rs:60-69`, `writer.rs:57-70`), and the code assumes SQLite rolled such a commit back. The model now follows those paths exactly. One case is assumed, not checked: a COMMIT that reports an error although its WAL commit frame is durable, as an fsync failure can. On the request-handler path, the worker would then continue on its pre-commit image, which is the counterexample class above. The user approved this follow-up as Milestone R1b and later dropped it (see the Decision Log), so the assumption stands as a documented risk.
  Evidence: Stream R plan-notes; failing run `combined-correct.log` (trace `... Crash, Recover, FailAfter, Recover, ClearHold`).

- Observation: R1's validation exposed four defects on `master` outside this plan's scope, each fixed separately:
  - a JEV decision-log race in which two writers for one directory let a stale record overwrite a newer one. The fix keeps one writer, which retires only on the latest Drain. Commits `a5febbf6c` and `579b6de81`, each with a deterministic test that failed before.
  - a colocated-lifecycle test whose fake daemon let its presence lease lapse (`469d0fc99`).
  - a handback test that used a 7-second wall-clock bound in place of the 5-second fail-open contract, which it now checks in paused time (`6036a075b`, `8884fb538`).
  - a `web_fetch` test server that dropped HTTP/1.1 connections without `Connection: close` (`36975e7c9`).
  Evidence: the Stream R notes, and the stress logs of the baseline and test-fix children.

- Observation: non-queue ACP controls are claimed while an in-place Move hold is active. A worker probe held dispatch, submitted `RestoreExecutionMode`, and claimed it. This matches the holds' documented scope, which is queue promotion only, so it is not treated as a defect here. Whether controls should also be held while the harness is being replaced belongs to `.agents/plans/relay-dispatch-hold-unification.md`.
  Evidence: Stream R probe `probe_move_hold_control_claim`.

- Observation: `.agents/plans/relay-dispatch-hold-unification.md` (committed `02aa7f974`, not started, scheduled after #1726) will replace the hold checks in `promote_next_queued_command` and `claim_pending_commands_up_to`. That is the same claim code R1 moves into `dispatch_machine::step`. Once R1 lands, that plan's `DispatchGate` predicate should be evaluated inside `step`, so the claim decision keeps one owner.

- Observation, confirmed reachable by independent code reading on `master` and `origin/live-checkpoints`: the mailbox model found that a receipt from a worker superseded by a restore can commit after the restore's re-offer pass, losing the mail. `reoffer_mirror_mailbox_events_with` (`mj-store/src/database/mailbox.rs:293-318`) resets only rows already accepted after the cut. A row whose receipt is still on its way is left pending, and the late receipt (`mark_mailbox_event_accepted_with`, which checks no worker identity) then marks it accepted. The verifier's witness runs like this. A live mirror is captured at cut C (`mj-session-runtime/src/session_manager/live_sync_run.rs:152-209,329-348`). The worker keeps running and accepts mail after C. The delivery task has the worker's answer but has not yet submitted its receipt write (`mj-daemon/src/daemon/mailbox_delivery.rs:295-325`). The target is lost. Full recovery selects the older mirror and re-offers before provisioning (`mj-controller/src/controller/resume.rs:2982-2991,3355-3358`). Finally the delayed receipt marks the row accepted. Nothing orders the two writes. The database writer (`mj-store/src/database/writer.rs`) runs jobs in submission order, but the receipt has not been submitted when the restore runs. The actor's lifecycle lease and the recovery gate do not cover the receipt task, and no restore step stops or drains in-flight receipts. The window is narrow: it needs the target to be lost after acceptance and before the receipt is written, and then a restore from an older mirror. The live-checkpoints branch keeps the same code and widens mirror-based restore. A daemon crash cannot cause it, because the delayed task dies with the daemon. M1 pins the counterexample as `known_defect_restore_reoffer_misses_late_receipt`, and M1b fixes it.
  Evidence: Stream M probe `check_restore_against_delayed_receipt`; verifier report from 2026-12-04 (session "Verify restore vs late mailbox receipt race").

- Observation: the `8a8ea94d0` defect lived in rendering, not recovery: a new continuation command rendered the original payload again. `Close` is reset to Pending on recovery by design, and `commit_snapshot` can fail after its write committed.
  Evidence: `git show 8a8ea94d0 -- mj-core/src/relay/snapshot.rs mj-core/src/continuation.rs`; `mj-worker/src/relay/journal.rs:550,730`.

- Observation: three `clippy::large_enum_variant` errors in `mj-core/src/subagent.rs` make `cargo clippy -p brokk-mj-core --all-targets -- -D warnings` fail on current `master`, independent of this plan.
  Evidence: introduced by `9c6996d67` ("Record child spawn checkout facts and task type"); the latest completed `master` CI run (`6bffa1730`) failed.

- Observation: the spike's toy model fully explores 2 commands, 1 crash, 1 drop and 1 duplicate (12,330 unique states) in 74 ms on a debug build. Three commands took 14 s, so default bounds must stay small.


## Decision Log

- Decision: check the production code itself rather than a separate specification. Each protocol's decisions move into one pure step function that production calls, and the model checker runs that function.
  Rationale: a separate TLA+ model would drift from code that changes weekly (about 20 ExecPlans touched Move alone). Checking the function that runs removes drift for the extracted core.
  Date/Author: 2026-12-04, parent agent with the user's approval ("that sounds ideal").

- Decision: start with the relay and mailbox protocols, not Move.
  Rationale: the user asked for it because branch `origin/live-checkpoints` is changing Move and checkpoints. No `mj-worker/src/relay/*`, `mj-core/src/relay/*` or mailbox delivery file appears in that branch's diff.
  Date/Author: 2026-12-04, user.

- Decision: use the `stateright` crate (0.31.0, MIT), with its plain `Model` trait, as a dev-dependency of `brokk-mj-core` only.
  Rationale: it provides breadth-first search with shortest counterexamples, `always` and `sometimes` properties, symmetry reduction, a random-simulation mode and an interactive explorer, with no checker code for us to maintain. It adds a handful of crates to `Cargo.lock` (`choice`, `dashmap`, `hashbrown 0.14`, `id-set`, `nohash-hasher`, `stateright`). `licenses/deny.toml` sets `include-dev = false`, so the release licence check does not see it. An in-house checker would be about 250 lines but would leave diagnostics and correctness to us.
  Date/Author: 2026-12-04, parent agent.

- Decision (revised 2026-12-04 after review; supersedes "check liveness at quiescence under fault budgets"): check "eventually" properties in two parts, without Stateright's `eventually`. First, the model has no cycles. Every environment action that can recur, including hold toggles, retry ticks, sweeps, lost replies, refusals, crashes and duplicates, spends a budget held in the model's state. No action that leaves the state unchanged is ever enabled (`next_state` returns `None` for it). `mj_core::model_check::assert_acyclic(&model)` then confirms that no reachable state can reach itself again. Second, every terminal state is settled: `Property::always("..._settled", |m, s| !model_check::is_terminal(m, s) || settled(s))`. Here `is_terminal` means no enabled action leads to a next state inside the model's boundary, which is the same graph the cycle search walks. Only injecting a fault or a hold spends budget. Resolving one, such as clearing a hold or ending an outage, stays enabled and free, so a protocol that is correctly waiting can always finish. Together these mean every execution with bounded faults ends in a settled state. States are identified by 64-bit fingerprints in both Stateright's checker and the cycle search; the chance of a collision is about N^2/2^65 for N states, which is negligible at these sizes.
  Rationale: a reviewer pointed out that budgets alone do not end every path. An unbudgeted hold toggle or a retry that revisits a state forms a cycle that never reaches quiescence, so a quiescence-only check never runs on that path and a permanent stall passes. The cycle check turns any such loop into a reported failure, with the path into it and the loop's actions. Each settled property keeps a `sometimes` witness so it cannot pass vacuously, and each stream adds one livelock mutant that `find_cycle` must catch, so the cycle check cannot pass vacuously either.
  Date/Author: 2026-12-04, parent agent.

- Decision: R1's duplicate-input property follows the rendered input through continuation ancestry, not command IDs.
  Rationale: the defect fixed in `8a8ea94d0` did not resend the same command ID. Recovery created a new continuation command whose stored payload is the original, and `RelayCommand::prompt_blocks_for_command` (now `mj-core/src/relay/snapshot.rs:269`, called from `mj-worker/src/worker_runtime/unix/dispatch.rs:2426`) rendered that payload again before the recovery note. An ID-keyed log cannot see this. Slash commands intentionally keep their payload on recovery, and `Close` is intentionally reset from InFlight to Pending (`mj-worker/src/relay/journal.rs:730`), so both are exempt. Found by the Stream R implementer.
  Date/Author: 2026-12-04, parent agent.

- Decision: M1's cleanup property is "the worker's receipt wins", not "cleanup never marks an accepted row failed".
  Rationale: the store cannot know about a worker acceptance whose receipt has not committed yet. The hard-won test `worker_receipt_wins_startup_archive_in_either_transaction_order` (`mj-store/src/database/mailbox.rs:573-590`) deliberately lets final startup cleanup set `Failed` and has the later receipt override it (`mailbox.rs:421,461-465`). The property that holds is that once the receipt commits, the row is Accepted unless a clear discarded it, in either transaction order. Found by the Stream M implementer.
  Date/Author: 2026-12-04, parent agent.

- Decision: M1 does not claim to check #1616. Its checkpoint cut stays an abstract event used only to exercise the daemon's re-offer behaviour around a restore. Checking that accepted mail survives the real cut needs the capture (`RelaySnapshot` to `CanonicalMailbox`) and restore (`mj-worker/src/relay.rs:3438`) mappings as pure mj-core functions. That is later work, after `origin/live-checkpoints` lands, because the capture side lives in `mj-controller/src/controller/checkpoint/`.
  Rationale: both reviewers noted that #1616 was a defect in what the archive carried. A model that assumes the archive is correct cannot catch it.
  Date/Author: 2026-12-04, parent agent.

- Decision: a durable write is an effect, and its result comes back as an event. Effects returned together by one call to `step` never depend on each other. Anything that must happen only after a write is durable is emitted by the `step` call that handles the write's result event.
  Rationale: this puts "persist before the harness can see it" (`mj-worker/src/relay/commands.rs:2525`) inside the checked function instead of leaving it as an ordering rule in the unchecked driver. The model can then crash the process between the write and the result.
  Date/Author: 2026-12-04, parent agent.

- Decision: crash recovery is a pure function from the durable image to a fresh machine state plus effects, used both by production restart and by the model's crash action.
  Rationale: recovery code is where several past bugs lived (`91b99f076`, `8a8ea94d0`). If the model had its own recovery, it would check the wrong thing.
  Date/Author: 2026-12-04, parent agent.

- Decision: no persisted-format, store-schema or wire-protocol change in this plan. `RelaySnapshot` serialization, the relay protocol version and the `mailbox_outbox` and sidecar tables stay as they are.
  Rationale: the extraction must be invisible to older workers, older daemons and existing stores. If an extraction turns out to require a format change, the implementer stops and asks the parent.
  Date/Author: 2026-12-04, parent agent.

- Decision: each past bug becomes a mutant test where possible: a test-only wrapper around `step` that removes one protecting rule, plus an assertion that the checker finds a counterexample for the named property. If a pre-fix behaviour cannot be expressed as a wrapper, record that in `Surprises & Discoveries` and keep only the property.
  Rationale: the mutant tests show that the environment model can reach the bug's situation. If someone later weakens the model (for example by removing the crash action), the mutant tests fail.
  Date/Author: 2026-12-04, parent agent.

- Decision: fix the "delivery failed for accepted mail" defect in a new Milestone M1b, by recording each delivery attempt durably before the offer and reporting uncertainty instead of failure when the target ends with an attempt outstanding. The same attempt record fences late receipts from a superseded worker, if that defect is confirmed.
  Rationale: the user accepted this recommendation on 2026-12-04. It follows the plan's "durable before visible" rule and gives the store, as the single owner of a row, the information each decision needs, instead of letting cleanup and the delivery service each infer the row's fate.
  Date/Author: 2026-12-04, user and parent agent.

- Decision (Stream M, M1): the delivery service's `step` receives a `Refresh` event carrying the authoritative pending rows after an enqueue or a clear, instead of separate created and cleared events. `Pace` keeps the existing retry cadence. `recover` takes `(session, &[DeliveryRow])`, because the session is needed to form legacy quota-continuation command IDs. No sender-notification effect exists, because the service does not notify senders; the sender's read is modeled as a separate action. The model's state identity is the normalized state itself. It stores no timestamps and represents ordinals by rank: cut 1 and receipt 2, the only strict comparison. Attempts are represented by their first command ID plus a flag recording any later, different ID, since the decision and the property compare IDs only for equality. Budgets are Boolean.
  Rationale: each choice matches what the existing service does, and each normalization keeps every comparison the code makes.
  Date/Author: 2026-12-04, Stream M implementer, accepted by the parent.

- Decision (2026-12-05, supersedes the next entry): drop R1b. Commit errors stay retryable, and the risk of a stale image after an ambiguous COMMIT stays documented. R2 lands alone.
  Rationale: three review rounds in a row found lifecycle handshakes that a fatal exit on unknown durability must complete, each one patched in turn. The user chose to drop R1b rather than redesign it now.
  Date/Author: 2026-12-05, user.

- Decision: a relay commit whose durability is unknown ends the worker (Milestone R1b).
  Rationale: R1's model showed that a worker continuing on an image older than the database can overwrite recovered state. Rolled-back errors stay retryable, because their durability is known. The user approved on 2026-12-04 ("Failing the worker on unknown durability is reasonable").
  Date/Author: 2026-12-04, user and parent agent.

- Decision: land the relay track (R1b with its review fix, and R2) without M2, from a clean worktree based on origin/master, and redesign M2's peer route as M2b before landing it.
  Rationale: after three review rounds in a row with findings, all on master were in M2's reconciliation of the peer route, which had two owners for "possibly delivered". The relay track drew no new findings. The user chose this option on 2026-12-05.
  Date/Author: 2026-12-05, user and parent agent.

- Decision (2026-12-05): land M2's core without reconciling peer catch-ups. Defer the peer-route reconciliation to #1752.
  Rationale: two review rounds on the M2 landing, after three on master, kept finding orderings in peer catch-up. A correct design turned out to need two things the mailbox does not own: a lifecycle distinction between "suspended" and "closed for good" (both are `state='stopped'` plus a shared in-memory close set today), and an atomic submission fence at the session actor, whose current check maps an uncertain row to Pending. Both are in code the live-checkpoints switchover is changing. A ruling in between, that a catch-up records a past send and is settled by one shared function used by every transition, is recorded in #1752 as the intended design. The user chose option 1 of three on 2026-12-05.
  Date/Author: 2026-12-05, user and parent agent.

- Decision (2026-12-05, supersedes the M2b design "the recipient's journal is the single authority on acceptance"): drop settle-by-key. Uncertain means "unconfirmed when settled" and is final. M2b is reduced to the admission fix, the definition pinned by a test, and the display fix.
  Rationale: settle-by-key depended on projection fencing, which does not exist, and it would have added a second writer of acceptance unless it replaced receipts. Keeping the attempt-fenced receipt as the only writer of acceptance is simpler and lets M2 land without waiting on restore work. The leftover case, a row that stays uncertain though the recipient accepted, is narrow: the recipient's startup is failing. It is honest under the definition, never reports failed, and never loses mail. The projection-fencing gap affects transcripts as well, so it is reported separately to the restore owner. The user chose this on 2026-12-05 after weighing the pros and cons.
  Date/Author: 2026-12-05, user and parent agent.

- Decision: the two implementers work in separate linked worktrees on detached HEADs, and the parent merges their commits into `master`.
  Rationale: the protocols touch disjoint files, and separate worktrees keep their builds from blocking each other or compiling each other's unfinished edits. Builds share the mbx cache, so a second worktree does not cost a full rebuild.
  Date/Author: 2026-12-04, parent agent.


## Outcomes & Retrospective

M1 (2026-12-04): the daemon's mailbox row transitions (clear, restore re-offer, final startup cleanup, failure, receipt) are now decided by `mj_core::mailbox::delivery_machine::apply_row`, inside the store's write transactions. Delivery selection and send-time admission go through the same module. Stateright explores them under crashes, lost replies, retries, parking, suspension, Move, clear and restore. Writing the model exposed two real defects before any property check ran, and both are now executable counterexamples: a sender told "delivery failed" for mail the worker accepted, and a restore that loses mail when a late receipt lands after it. M1b fixes both. One cost: clear, restore and cleanup now visit each of a session's outbox rows from Rust, where before one filtered SQL `UPDATE` did it. The total work is the same, but the write lock is held longer on sessions with a large mail history.


## Context and Orientation

Mjolnir (`mj`) runs coding agents ("harnesses" such as Claude Code or Codex) in sessions. Two kinds of process matter here. The daemon (`mj daemon-run`; crates `mj-daemon`, `mj-controller`, `mj-session-runtime`, `mj-store`) is the control plane. It owns a SQLite database (the "store") and decides session lifecycle. A worker (`mj-worker`, Cargo package `brokk-mj-worker-runtime`; one per session) is the data plane. It runs the harness and keeps running while no daemon is attached. When a daemon restarts, it reattaches to workers and replays what it missed. Crate `mj-core` (Cargo package `brokk-mj-core`) holds types shared by both. In Cargo commands, use the package names (`brokk-mj-core`, `brokk-mj-store`, `brokk-mj-daemon`, `brokk-mj-worker-runtime`), not the directory names.

The relay is the worker's record of everything it accepted and did. Its state is `RelaySnapshot` (`mj-core/src/relay/snapshot.rs:2112`), a large struct whose maps are all `BTreeMap`. It derives `Clone` and `PartialEq` but not `Eq` or `Hash`. The worker stores it in its own SQLite database (`mj-worker/src/relay/db/mod.rs`; `RelayDb::commit_batch_inner` at line 130 writes the snapshot difference and new outbox events in one transaction). The worker's in-memory owner is `DurableRelay` (`mj-worker/src/relay.rs:372-564`). A single thread, `mj-relay-writer` (`mj-worker/src/relay/writer.rs:45`), applies every write in order, so relay decisions are already serialized.

A relay command is a request from the daemon, such as "run this prompt" or "steer the running turn", identified by a command ID chosen by the sender. `handled_commands` maps each command ID to its accepted ordinal and final outcome, and `dispatches` holds each command's dispatch state: Queued, Pending, InFlight, Completed, Rejected or Interrupted (`snapshot.rs:1929,1980,2025`). Submitting the same ID with the same payload returns the original result; the same ID with a different payload is refused (`mj-worker/src/relay/commands.rs:1236-1340`). Command IDs are remembered only for a retention window (`command_retention`, `retained_command_receipts`; `snapshot.rs:2231,2312`; GC in `journal.rs:582,612`), so uniqueness is "within retention", not forever. Claiming a command marks it InFlight and, if the harness's native session was recorded as unused, records native use as Unknown in the same commit, before the harness sees the prompt (`commands.rs:2497-2541`, comment at 2525). "Native session use" records whether the harness may already hold conversation history for this session. On restart, `recover_nonterminal_commands` (`mj-worker/src/relay/journal.rs:652-755`) settles commands that were in flight instead of resending them.

Steering means sending extra input into a running turn. If a steer may have reached the harness but no outcome was recorded, the relay keeps an "uncertain steering" hold and does not promote or resend the held prompt until that is resolved (`mj-core/src/relay/snapshot/commands.rs:1528-1660`). Automatic steering is at `commands.rs:2546-2615`. Capacity and authentication retries can also schedule dispatch.

Mailbox delivery carries events into a session. Examples are a parent's `send_message`, a child's completion report, review verdicts and GitHub watch events. The producer writes a row to the store table `mailbox_outbox` (`mj-store/src/database/mailbox.rs`; insert and identity checks at 119-248). The row has a unique event key, a target session, a body, wake and unpark flags, and the acceptance or failure result. Inserting the same key with a different body is refused. A daemon service (`mj-daemon/src/daemon/mailbox_delivery.rs`; `run` at 114, sweep at 217, submit at 295, unpark and protocol checks at 404) offers pending rows to the target worker with a stable command ID. It retries until the worker accepts, refuses or the row is discarded. Its in-memory retry maps are rebuilt from the store after a restart. The worker accepts mail through `RelayCommand::DeliverMailboxEvent` (`mj-worker/src/relay/commands.rs:1141`) and keeps recently delivered keys to deduplicate (`mj-core/src/archive.rs:519`: "this is the worker's only deduplication record for mail"). "Accepted" means the worker stored the event durably. It does not mean the agent saw or answered it, and the delivery status the daemon shows keeps those apart (`mj-core/src/storage.rs:210`; plan `.agents/plans/1717-mailbox-delivery-and-response-state.md`). A parked session is a finished child whose processes were stopped; only a message that authorizes unparking starts it again (`mailbox_delivery.rs:401`). Senders route either through the daemon or, for colocated sessions, directly to the recipient worker (the "peer fast path"; `mj-worker/src/worker_runtime/peer_client.rs:273,360`). The first route chosen for a request sticks across retries (`mj-daemon/src/server_runtime/api/subagent_input.rs:642,669`).

A checkpoint cut is the point at which a worker's state is captured for suspend, restart or Move. A cut must carry accepted but undelivered mail (`mj-core/src/archive.rs:513`; restore at `mj-checkpoint/src/checkpoint/restore.rs:109` and `mj-worker/src/relay.rs:3438`). A Move transfers a session to another target or profile. This plan treats checkpoints and Move as events from outside. It does not change their code.

The following terms are used below. A model checker explores every state reachable from the initial states through allowed actions and checks properties in each state. A safety property must hold in every reachable state ("never X"). A counterexample is the shortest sequence of actions that reaches a state violating a property. A fault budget is a counter in the model's state that limits how many crashes, lost replies or duplicates may happen, so exploration ends. A mutant is a deliberately broken variant of the step function, used to show that a property check can fail.

Stateright usage, as used here. A model implements `stateright::Model` with associated types `State` (must be `Clone + Debug + Hash`) and `Action`, and methods `init_states`, `actions(&state, &mut Vec<Action>)`, `next_state(&state, action) -> Option<State>` and `properties() -> Vec<Property<Self>>`. Properties are built with `Property::always(name, condition)` and `Property::sometimes(name, condition)`, where `condition` is a plain function pointer `fn(&Model, &State) -> bool` (not a capturing closure; put any configuration in the model struct). A test runs `model.checker().spawn_bfs().join()` and then `assert_properties()`, which panics and prints the action path on failure. To assert that a mutant is caught, call `assert_any_discovery(name)`, which returns the counterexample path for printing; `discovery(name)` returns it as an `Option`. Do not use `assert_discovery(name, actions)`, which requires one exact action sequence. Single-thread breadth-first search gives the shortest counterexample and a deterministic order; keep the default (one thread) in tests.


## Plan of Work

The work has a shared milestone done by the parent, then two independent streams. Stream R (relay) is owned by one implementer in worktree `.mj/worktrees/relay-machine`. Stream M (mailbox) is owned by another in worktree `.mj/worktrees/mailbox-machine`. Within each stream the milestones run in order. Every milestone extracts decisions, wires production to call them, builds the model, adds properties and mutants, and validates, so each one delivers checked value on its own.

Rules for both streams follow; each rule is explained in the Decision Log. The step function is pure. Durable writes are effects whose results return as events. Recovery is a pure function of the durable image. When a decision moves into `step`, delete the old code path that made it; do not keep both. Code outside the stream's scope may still change state directly for now. List any such place in `Surprises & Discoveries` if it touches an in-scope fact. Do not change persisted formats, the store schema or the wire protocol. If the model finds a new violation in current code, stop. Write the counterexample, the property and your analysis to your report directory and message the parent. Do not fix it without the parent's decision.

Ownership. Stream R owns `mj-core/src/relay/**` (new module `mj-core/src/relay/dispatch_machine.rs`), `mj-worker/src/relay/**`, and the call sites in `mj-worker/src/worker_runtime/unix/dispatch.rs` that act on claimed commands. Stream M owns `mj-core/src/mailbox.rs` (new submodule file `mj-core/src/mailbox/delivery_machine.rs`, declared from `mailbox.rs`), `mj-daemon/src/daemon/mailbox_delivery.rs`, `mj-store/src/database/mailbox.rs`, `mj-daemon/src/server_runtime/api/subagent_input.rs` and, in M2 only, `mj-worker/src/worker_runtime/peer_client.rs` and `mj-worker/src/worker_runtime/subagents.rs`. Stream M treats the worker's mail admission (`mj-worker/src/relay/commands.rs:1141`) as an abstract actor in its model. If it needs that code changed, it asks the Stream R implementer through the parent. Neither stream edits these files, which branch `origin/live-checkpoints` changes:

    mj-session-runtime/src/session_manager/{actor.rs,actor_types.rs,handle.rs,live_sync_run.rs,tests.rs}
    mj-session-runtime/src/live_sync.rs
    mj-session-runtime/src/worker_client/tests.rs
    mj-core/src/runtime.rs, mj-core/src/worker_suspend.rs, mj-core/src/state/session_move.rs
    mj-controller/src/controller/checkpoint/**, mj-controller/src/controller/move_session*, mj-checkpoint/**
    mj-store/src/database.rs, mj-store/src/database/{schema.rs,sessions.rs,session_mirrors.rs}

Neither stream edits `Cargo.toml` or `Cargo.lock`; ask the parent if a dependency is needed.

Model state identity. `RelaySnapshot` does not implement `Hash`. Do not add derives to production types for the checker. Wrap the model state in a test-only newtype whose `Hash` and `PartialEq` are defined on a normalized view of the state, not on the raw value. The view must be finite. Ordinals, `latest_ordinal`, `latest_digest`, timestamps, attempt counters and similar bookkeeping grow on every pass through a loop, so with raw values a looping protocol never revisits a state, and the cycle search runs forever instead of reporting the loop. The view drops digests and timestamps. It replaces each ordinal or counter with the coarsest value that keeps every comparison the step function, recovery and the properties make: the value's rank among those referenced if they compare only order, or differences capped at one more than the largest threshold if they compare differences, such as retention windows. Each stream records which comparisons it found and the normalization it chose, as the argument that the view is sound. The serialization of a canonical `BTreeMap`-based value is a convenient way to hash the view once it is normalized.

Shared cycle check. `mj-core/src/model_check.rs` (test-only, declared `#[cfg(test)] pub(crate) mod model_check;` in `mj-core/src/lib.rs`) provides `assert_acyclic(&model)`, `find_cycle(&model) -> Option<String>` and `is_terminal(&model, &state) -> bool`. Both are generic over any `stateright::Model` whose state is `Hash + Debug` and whose action is `Clone + Debug`. Each model test calls `assert_acyclic` in addition to `checker().spawn_bfs().join().assert_properties()`. Each stream adds one livelock mutant: a wrapper that lets the protocol loop without progress (for example, re-queueing a settled item), with a test asserting that `find_cycle` returns `Some`. Until a model calls them, these functions carry `#[expect(dead_code, ...)]`. The first stream to call them deletes those attributes; the compiler warns about an unfulfilled expectation until it does.

Known lint failures. On commit `a47ad1fe7` and later, `cargo clippy -p brokk-mj-core --all-targets -- -D warnings` fails with three `large_enum_variant` errors in `mj-core/src/subagent.rs` (lines 496, 600, 945). Commit `9c6996d67` introduced them; it is outside this plan. Do not fix them here. Treat a clippy run as clean if those three are its only errors.

Default bounds. Each property test must finish in under five seconds on a debug build. If a deeper configuration is useful, add it as a separate `#[ignore]` test and document its command in `Concrete Steps`.

Hard-won markers. Put `// Hard-won: <sha or #issue>: <defect in one clause>` above a property or mutant test only if the fix commit or its issue shows the defect was found in use after merge (by a user, a live session or CI on `master`). Do not mark tests for defects found in pre-merge review.


### Milestone R1: relay dispatch core

Scope: command submission with ID deduplication, claiming the next command for the harness (including the native-use record), recording the harness outcome, and crash recovery of nonterminal commands. Out of scope for R1: steering (R2), checkpoint barriers, in-place Move hold, mailbox hook leases, daemon projection and acknowledgement, and command garbage collection. The step function reads the snapshot fields that those features set, such as an active checkpoint barrier or Move hold that blocks claims. The model sets those fields through abstract environment actions.

Create `mj-core/src/relay/dispatch_machine.rs` and declare it from the relay module. Define `DispatchMachine`, which holds the committed `RelaySnapshot` (exactly what the worker's database holds) and an optional pending commit (the next snapshot that has been decided but is not yet known to be durable, together with what to do once it is). Define `DispatchEvent` with at least `Submit`, `ClaimReady`, `HarnessOutcome` and `Committed(Result<(), CommitFailure>)`. Define `DispatchEffect` with at least `Persist { next, events }`, `Reply` and `SendToHarness`. Define `pub fn step(machine: &mut DispatchMachine, event: DispatchEvent) -> Vec<DispatchEffect>` and `pub fn recover(durable: RelaySnapshot) -> (DispatchMachine, Vec<DispatchEffect>)`. Use the existing types (`RelaySnapshot`, the relay command and outcome types in `mj-core/src/relay/protocol.rs` and `snapshot.rs`, and `ClaimedRelayCommand` or an mj-core equivalent of it) rather than copies. While a commit is pending, the only valid events are its `Committed` result or a crash. The production writer thread already guarantees this because it commits synchronously. Assert it with `debug_assert!`.

Wire production. Make the relay writer's submit path (`commands.rs:1236-1340`), claim path (`commands.rs:2232-2541`), outcome and interruption guards (`commands.rs:3362-3501`) and `recover_nonterminal_commands` (`journal.rs:652-755`) call `step` or `recover`. The driver loop for one writer operation is: call `step`; carry out each effect; when an effect is a `Persist`, run the existing commit and feed its result back as `Committed`. Collect the resulting `SendToHarness` effects as the claimed commands that the dispatcher sends today. Model a failed commit as production handles it. `commit_snapshot` can return an error after `commit_image` has already written, for example when `spoil_checkpoint_cut()` fails (`mj-worker/src/relay/journal.rs:550`), and the submit duplicate path expects this (`commands.rs:1320`). So after an error the model must allow both "the write happened" and "it did not", unless the worker exits on that error, in which case the error is a crash.

Build the model in a `#[cfg(test)] mod model` inside `dispatch_machine.rs`. The model state holds the machine; the durable image (the last committed snapshot); the sends emitted but not yet received by the harness (volatile, lost on a crash); a log of what the harness actually received, recording for each receipt the command ID, the command it continues (if any) and the rendered input produced by the production renderer `RelayCommand::prompt_blocks_for_command` (`mj-core/src/relay/snapshot.rs:269`); the daemon client's view (sent commands, replies received); and the fault budgets. Actions are:

- the client submits command `n` (up to `max_commands`);
- the client resends the same ID after a lost reply;
- the writer claims;
- the harness receives one pending send, which is a separate action from the claim's commit, so a crash can fall after the durable claim but before receipt, or after receipt but before any outcome;
- the harness reports Completed, Failed or Interrupted for an in-flight command;
- a reply is lost;
- a commit succeeds, fails, or (only if production continues after errors) fails after writing;
- the worker crashes, which resets the machine to `recover(durable image)` and forgets in-memory state;
- the environment sets a claim-blocking hold (checkpoint barrier or Move hold), which spends the hold budget, or clears an active hold, which is always enabled and spends nothing. Toggling still cannot loop, because each set spends budget.

The harness log survives crashes, because the agent outside the worker does not forget.

Properties for R1:

- `original_input_rendered_once`: following continuation ancestry back to the original command, the original command's input appears in what the harness receives at most once. Slash commands and `Close` are exempt, because both are replayed by design. This is the defect fixed in `8a8ea94d0`: an interrupted restart created a continuation whose rendering repeated the original request, duplicating the input.
- `never_sent_twice`: no command ID is received by the harness twice, except `Close`.
- `send_implies_native_use_recorded`: whenever the harness has received any prompt, the durable image does not record native use as Unused. This is `91b99f076`: the worker crashed after Codex wrote the first turn but before native use was saved, and restart treated the history as unused.
- `same_id_same_result`: a resend with the same ID and payload gets the original accepted ordinal, and a different payload is refused.
- `no_claim_under_hold`: no queued, turn-starting command (a prompt or queued `SetConfig`) moves to InFlight while a claim-blocking hold is active. Every hold is documented as a gate on promoting queued commands (`.agents/plans/relay-dispatch-hold-unification.md`, Purpose). Non-queue ACP controls such as `RestoreExecutionMode` are outside the hold by design and are not covered. A hold may legitimately begin after a durable claim and before the harness receives the command, and current code does not revoke that claim, so commands already claimed when the hold starts may still be received.
- `terminal_commands_settled`: in every terminal state, every accepted command is terminal or explicitly marked uncertain. `assert_acyclic` must also pass.

Add these `sometimes` witnesses:

- `crash_with_inflight`;
- `crash_after_claim_before_receipt`;
- `resend_after_lost_reply`;
- `command_completed`.

Add these mutants:

- the renderer includes the original payload when rendering an ordinary recovery continuation, which was the pre-`8a8ea94d0` rule, caught by `original_input_rendered_once`;
- `recover` resends in-flight commands under their own IDs, caught by `never_sent_twice`;
- the native-use record is dropped from the claim's `Persist` (`91b99f076`), caught by `send_implies_native_use_recorded`;
- a livelock mutant, caught by `find_cycle`.

R1 is accepted when all of the following hold:

- the property tests pass;
- every mutant is caught with a printed trace;
- existing relay tests pass unchanged;
- the code paths that used to make these decisions are gone.


### Milestone R1b: fail the worker when a commit's durability is unknown (dropped by the user on 2026-12-05)

Status: dropped, not landed. The section is kept so that later work can see what was tried. If this is revisited, start from one rule: any fatal worker exit completes every lifecycle handshake in progress (cleanup, startup, suspend receipts, preparation), in one place in the supervisor.

The relay worker currently answers some commit errors with a retryable error and keeps running on its in-memory image. This applies to commits on the request-handler path (`mj-worker/src/relay/requests.rs:60-69`, `writer.rs:57-70`). If SQLite's `COMMIT` reports an error after its WAL commit frame became durable, as an fsync failure can, that image is older than the database, and a later write computed from it can overwrite newer durable state. R1's model found this class of state, as described in `Surprises & Discoveries`. The user approved on 2026-12-04 the rule that a worker which cannot tell whether a write is durable must not continue.

Split commit errors where durability is known. An error raised before `COMMIT` runs (preparing or executing statements inside the transaction) means SQLite rolled the transaction back; durability is known (not written), and the request may keep its retryable error. An error from `COMMIT` itself, or from anything after it and before the commit is confirmed, means durability is unknown, and the worker must exit through the same path that startup recovery errors already use (`mj-worker/src/relay.rs:1244` to `worker-bin/main.rs:718-755`). The next worker then recovers from disk. Put this classification in one place, the relay database's commit function (`RelayDb::commit_batch_inner` in `mj-worker/src/relay/db/mod.rs:130` and its callers), and return a distinct error type for "durability unknown" so callers cannot treat it as retryable by accident. Errors after a successful `commit_image`, such as `spoil_checkpoint_cut`, already leave both images advanced and stay as they are.

Update the R1 model to match. A commit error is either "not written", which is retryable, or a crash; the written-but-reported-failed outcome on a continuing worker disappears, together with its assumption note. Add a mutant that keeps the worker running after a durability-unknown error, and show the checker catches it with `terminal_commands_settled` or a lost-recovery property. Add one integration test that injects a failure at the `COMMIT` step through the existing test hooks and checks that the worker exits rather than answering retryably. That is a tricky-condition test (partial failure).


### Milestone R2: relay steering, uncertain hold and retry gating

Scope: steer admission with its fixed targets, uncertain-steer hold and its resolution, automatic steering, and the capacity and authentication retry gating that decides whether dispatch may proceed. Move these decisions into `step` (new events such as `Steer`, `SteerOutcome`, `RetryDue`) and wire `mj-core/src/relay/snapshot/commands.rs:1528-1660`, `mj-worker/src/relay/commands.rs:2546-2615` and the retry scheduling paths through them. Extend the model with steering actions, an uncertain steer outcome (the harness may or may not have received it) and retry ticks.

Properties for R2:

- `held_prompt_not_sent_before_resolution`: a prompt held behind an uncertain steer is not promoted or sent until the hold is resolved.
- `retry_respects_hold`: an automatic or authentication retry never submits while an uncertain-steer hold exists. This is `052b22174`: uncertain steering hid a held queued prompt from the queue count, so an authentication retry saw an idle session and submitted behind the hold.
- R1's properties continue to hold with steering enabled.

Mutant for R2: the retry gate uses the queue count instead of the hold predicate (`052b22174`).


### Milestone M1: daemon outbox delivery for one recipient

Scope:

- send-time admission, including that mail to a session that is moving is held, not refused;
- the delivery service's per-recipient decisions: which pending row to offer next, whether to unpark, hold or retry, and the stable command ID per row;
- the store-side transitions of an outbox row: accepted receipt, failure, discard on clear, and archive at final child startup cleanup.

Out of scope for M1: route choice and the peer fast path (M2), the delivery and response status the daemon shows (a later plan), and checkpoint and Move internals.

Create `mj-core/src/mailbox/delivery_machine.rs`. It has two layers, both pure. The first is `pub fn apply_row(row: &OutboxRow, event: RowEvent) -> RowDecision`, which decides a durable row's next state. The store calls it inside the same SQLite write transaction that reads the row, so the transaction stays the point where these decisions are serialized. The SQL then only reads and writes rows; transition guards that currently live in `WHERE` clauses (for example "only if not yet accepted") move into `apply_row`. Use the store's existing write-transaction helper and confirm it takes the write lock before reading. The second layer is `pub fn step(state: &mut RecipientDelivery, event: DeliveryEvent) -> Vec<DeliveryEffect>` for the daemon service's per-recipient scheduling. Its state is rebuilt from store rows by `pub fn recover(rows: ...) -> RecipientDelivery` after a daemon restart.

- Events include `Enqueued`, `RecipientObserved` (running, busy, parked, suspended, moving, closing, final startup cleanup, destroyed; connected or not; protocol), `Sweep`, `AttemptResult` (accepted with ordinal, retryable refusal, final refusal, unknown) and `ClearCommitted`.
- Effects include `Submit { key, command_id }`, `Unpark`, `PersistRow(RowEvent)` and `NotifySender`.

Wire `mj-daemon/src/daemon/mailbox_delivery.rs` (114, 217, 295, 404), the row transitions in `mj-store/src/database/mailbox.rs` (155, 214, 248, 429, 442, 545, 913) and the admission check in `mj-daemon/src/server_runtime/api/subagent_input.rs:109` through these functions.

The model composes four actors:

- the store, where each transaction is atomic and survives crashes;
- the daemon service, which can crash and lose its memory, then recover from the store;
- an abstract recipient worker, which accepts mail with key deduplication within its retention, can refuse retryably, and can crash and restore to a checkpoint cut;
- a lifecycle environment, which moves the recipient through running, parked, moving, closing, suspended, final startup cleanup and destroyed.

The worker's acceptance can also be lost on the way back, which gives the `Unknown` outcome.

Properties for M1:

- `stable_command_id`: every attempt for one row uses the same command ID.
- `key_binds_one_body`: one event key never binds two different bodies or targets.
- `receipt_wins_over_cleanup`: once the worker's receipt for a row commits, the row is Accepted and stays Accepted, whatever order the receipt and final child startup cleanup transactions run in. The only exception is a later clear, which may discard it. Cleanup may set `Failed` on a row whose receipt has not committed yet; the store cannot know about that acceptance. This is `b0a5dd7c0`, whose existing test is `worker_receipt_wins_startup_archive_in_either_transaction_order` in `mj-store/src/database/mailbox.rs`. That temporary `Failed` is shown to the sender. See the known defect below.
- `moving_recipient_holds_mail`: mail for a moving recipient is held, not refused. This is `d0c45f144` (#1341): Move published Closing, and mail was refused.
- `clear_discards_only_older_mail`: a clear discards exactly the mail queued before it, and a late acceptance cannot bring back cleared mail. This is the defect pinned by the hard-won test `clear_mailbox_commits_with_projection_and_replay_preserves_newer_events` (`2b74434f9`) in `mj-store/src/database/mailbox.rs`.
- `restore_reoffers_mail_after_cut`: after a restore to a cut, the daemon offers again every row the worker accepted after the cut, and does not resend rows the cut carries (the re-offer logic is near `mj-store/src/database/mailbox.rs:272`). The cut is an abstract event that assumes the archive carries exactly the worker's accepted-pending mail up to the cut. This property therefore checks only the daemon's side. It does not check #1616 (fixes `39722ace5` and `4ae3a126e`), in which the archive itself dropped accepted mail; that needs the real capture and restore mappings and is later work.
- Known defect, `sender_never_told_failed_after_acceptance`: a sender is never told "message delivery failed" for a message the worker accepted. Current code violates this. `subagent_message_result` (`mj-daemon/src/server_runtime/api.rs:7156-7181`) reports the temporary cleanup `Failed` described above as `message delivery failed: <reason>`, and the later receipt then makes the row Accepted. Model the sender's read of the delivery state as an action. Keep this property out of `assert_properties` and add a test, `known_defect_sender_told_failed_after_acceptance`, that asserts the checker finds a counterexample (with `assert_any_discovery`) and prints it. Put a comment above it saying that whoever fixes the defect must change it to assert that the property holds. M1 does not fix the defect; the fix changes what senders see and needs a parent decision.
- `terminal_mail_settled`: in every terminal state, every row is accepted, failed or discarded, or its recipient is in a state where waiting is correct (parked without unpark permission, suspended or destroyed).

Add these `sometimes` witnesses:

- `daemon_crash_mid_attempt`;
- `acceptance_reply_lost`;
- `clear_with_pending`.

Add one mutant for each of `b0a5dd7c0` (an existing cleanup failure blocks the later receipt), `d0c45f144` and the clear defect, plus a livelock mutant caught by `find_cycle`. `assert_acyclic` must pass for the unmodified model.


### Milestone M1b: durable delivery attempts (behaviour change, approved by the user)

M1 leaves two known defects in place and pins each as an executable counterexample. M1b fixes the first, and the second if it is confirmed. Unlike the rest of the plan, M1b changes behaviour and adds a store migration. The user approved this on 2026-12-04.

First defect, confirmed. A sender can be told "message delivery failed" for mail the worker accepted. Final startup cleanup infers failure for a row with no stored receipt, and the receipt can still be on its way. Second defect, confirmed reachable (see `Surprises & Discoveries`). A receipt from a worker that a restore has superseded can commit after the restore's re-offer pass. It then marks a row accepted that the restored worker never received, and the mail is lost.

The fix is one mechanism. The row records its delivery attempt before the daemon offers it: the stable command ID and the identity of the worker it was offered to (that worker's relay store ID, which in-place Move already uses to bind queue retries to a destination). With that record, every decision about a row's fate has the information it needs, and the store, in its write transaction, stays the single owner of the row.

- When final startup cleanup finds a row with an outstanding attempt, it records the outcome as uncertain, not failed. It still fails rows that were never offered, as today.
- `subagent_message_result` reports an uncertain row as a successful result that says delivery is uncertain and why, so the sender does not resend automatically. It is not an error.
- A receipt is accepted only if it matches the row's current attempt. The existing precedence rules still hold: a receipt overrides an inferred failure or uncertainty, and a clear is final.
- Restore's re-offer supersedes every outstanding attempt to the old worker for rows the cut does not carry. That worker's late receipt then no longer matches, so the row is offered again to the restored worker.

Store the attempt in the existing sidecar table `mailbox_delivery_state`, or in a new narrow sidecar table, not as new columns appended after `event_json` in `mailbox_outbox`. `AGENTS.md` forbids appending filtered columns after a large payload column. Classify the migration as compatible or breaking, with the reason next to it, as `AGENTS.md` requires. Check in particular that an older daemon's receipt writes, which do not know about attempts, cannot corrupt the new state. Write the migration and the new reads in `mj-store/src/database/mailbox.rs` and the store's migration module. `schema.rs` is on the live-checkpoints branch's list, so if the migration has to touch it, keep that change to the smallest additive edit and tell the parent before committing. Then do the following:

- move these decisions into `apply_row`;
- turn `known_defect_sender_told_failed_after_acceptance` and `known_defect_restore_reoffer_misses_late_receipt` into normal property checks that pass;
- add mutants that remove the attempt check from receipts and the uncertainty rule from cleanup.

Migration revision and landing order: M1b uses store revision 179. Upstream `master` has 176 (spawn worktree provenance, breaking) and 177 (review chains, compatible). Live-checkpoints landed on `master` as `b5b56da23` with revision 178 (history-only suspend intent, breaking, raising the minimum compatible revision to 178; `HISTORY_ONLY_INTENT_REVISION` in `mj-store/src/database.rs`). That session's next landing, a Move/Restart switchover, has also drafted revision 179 (`LIFECYCLE_MIRROR_INTENT_REVISION`). Whichever of the two lands second renumbers, so M1b keeps its revision in one named constant. If live-checkpoints renumbers, M1b moves above its new number.

Validate with the Stream M commands, plus the store migration tests (`cargo test -p brokk-mj-store migrat`; check the count) and the daemon's send-message tests.


### Milestone M2: route ownership

Scope: the sticky route decision for a subagent request (`subagent_input.rs:435,642,669,876,961`), the sender worker's request queue, and the peer fast path (`mj-worker/src/worker_runtime/peer_client.rs:273,360`). Under the fast path, a colocated sender delivers directly to the recipient worker before the daemon's outbox catches up. The two routes compete inside the sender worker: `claim_peer_send_locked` (`mj-worker/src/worker_runtime/subagents.rs:2305`) and `claim_requests` (`subagents.rs:2641`) both decide under the same `QueueState` lock. A peer send can own a request's slot before any acceptance is recorded. Move both claim decisions and the daemon's route decision into pure functions in `delivery_machine.rs` that those call sites use. Extend the model with a sender queue in which a peer send owns a slot while it is still in flight; a daemon claim that can arrive during that window; and lost replies on both routes.

Properties for M2:

- `one_route_per_request`: once a route is chosen it does not change across retries, configuration changes or worker changes. This is `2885ca996`: the peer fast path raced the daemon's request claim.
- `peer_request_id_binds_once`: a repeated peer request ID binds to its first content, and a withdrawn reclaim is refused (`5a652651b`).
- M1's properties hold with both routes enabled.

Mutants for M2: the daemon's claim ignores a slot that an in-flight peer send owns, which was the race fixed by `2885ca996` and is not the same as ignoring a recorded peer acceptance; a repeated peer ID rebinds.


### Milestone M2b: peer-route admission and the meaning of "uncertain" (reduced scope, approved by the user)

Why. M2's third review round found two problems. (a) After an explicit peer refusal, a stopped child bypassed admission: a fresh row was queued, then pruned, and the sender was told "queued" for a message never delivered. The generic session-message path has the same bypass (`mj-daemon/src/server_runtime/api/subagent_input.rs:165`). (b) When cleanup won the race with the peer catch-up, the row stayed uncertain even after the recipient had accepted the message.

The first redesign settled every row by event key from the recipient's projected journal. It was dropped after its read-only check showed that the projection has no fencing. An observation page from a superseded worker can still be committed after a restore, because the projection validates only the ordinal and the previous digest. A restore also leaves the projected per-key acceptance in place. Settling from the projection would therefore have reintroduced the M1b mail-loss defect, unless projection fencing existed first, and that work belongs to the restore owner.

Scope:

- Admission. A request routed to the mailbox whose peer evidence says nothing was delivered goes through normal recipient admission. The bypass for terminal recipients applies only to sends that may have reached the worker. The same rule applies to the generic session-message path. Property: `refused_then_stopped_is_not_reported_queued`. Mutant: admission bypassed after a refusal.
- The meaning of "uncertain". Uncertain means the daemon could not confirm delivery when the row settled. It is final and is never re-settled from the projection. Finding (b) is defined behaviour under this meaning. A test pins it: the row stays uncertain and is never reported as failed or discarded.
- Display. The status projection (`mj-store/src/database/materialized.rs:3559-3647`) must not show Accepted for a sidecar row with no `accepted_ordinal`, carrier, acknowledgement or discard. The status comes from the outbox row, which owns delivery state.

Out of scope: rewinding projected acceptance on restore, settle-by-key, and projection fencing.

Base: the mailbox worktree at `995512a5f`, which already includes the relay track and this plan. M2 and M2b land together after review.


## Concrete Steps

Parent, Milestone 0, from the repository root `/home/jonathan/Projects/mjolnir/.mj/clones/060f5cdf7531dc1e98cc1a6fe68ea78e`:

    git add Cargo.toml Cargo.lock mj-core/Cargo.toml .agents/plans/model-checked-relay-and-mailbox.md
    git commit -m "Plan model-checked relay and mailbox protocols; add Stateright"
    git worktree add --detach .mj/worktrees/relay-machine HEAD
    git worktree add --detach .mj/worktrees/mailbox-machine HEAD

`.mj/worktrees/` is listed in `.gitignore`. Each implementer works, builds and commits only inside its own worktree, on the detached HEAD. Implementers do not push. Commit at the end of each milestone, and at any coherent checkpoint inside one, with a message that names the milestone.

Stream R validation, from `.mj/worktrees/relay-machine`:

    cargo test -p brokk-mj-core relay::dispatch_machine
    cargo test -p brokk-mj-worker-runtime relay
    cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime --all-targets -- -D warnings
    cargo fmt --all --check

At the end of each R milestone, also run `cargo test -p brokk-mj-worker-runtime --lib`, because the writer, claim and recovery paths are shared by the whole worker.

Stream M validation, from `.mj/worktrees/mailbox-machine`:

    cargo test -p brokk-mj-core mailbox::delivery_machine
    cargo test -p brokk-mj-store mailbox
    cargo test -p brokk-mj-daemon mailbox
    cargo test -p brokk-mj-daemon subagent_input
    cargo clippy -p brokk-mj-core -p brokk-mj-store -p brokk-mj-daemon --all-targets -- -D warnings
    cargo fmt --all --check

Cargo reports success when a filter matches no tests. After every filtered run, check the "N passed" counts and record them in `Progress`. Run all `cargo test` commands outside the restricted sandbox, because the suites use loopback sockets. Run on the default dev profile, never `--release`. When a test fails, fix it and rerun only the failing tests.


## Validation and Acceptance

For each milestone:

- the new property tests pass;
- each mutant test passes, meaning the checker found a counterexample for the named property, and the test output shows the action trace when run with `-- --nocapture`;
- the pre-existing tests for the touched code pass unchanged;
- the commands above report nonzero test counts.

Mutants show that the checker catches a broken rule. Breaking a property directly also shows that the property is not vacuous. Temporarily invert one line in `step` that enforces it, confirm that the property test fails with a trace, and restore the line. Record the trace in `Artifacts and Notes`.

At integration, the parent merges each milestone into `master`, runs the Stream R or Stream M validation on the merged tree, requests review, pushes, and checks `gh run list --branch master --workflow CI --limit 3`. Nothing here changes user-visible behaviour, so no isolated-instance run is required beyond the existing suites. If review finds a behavioural risk in the wiring, the parent runs an isolated-instance smoke test (`mj --instance relay-model-smoke ...`) that kills a worker mid-turn and sends mail to a parked child.


## Idempotence and Recovery

The extraction is a refactor with existing tests as its safety net. Every step can be repeated. If a worktree's work goes wrong, reset it to its last good commit, or remove and recreate it with `git worktree remove --force .mj/worktrees/<name>` and `git worktree add --detach .mj/worktrees/<name> <commit>`. Never remove the other stream's worktree. Model-check tests write nothing outside the test process.


## Artifacts and Notes

M1 counterexamples (Stateright, shortest paths):

    CleanupBlocksReceipt (b0a5dd7c0): Rebind, Offer, Accept, Move, CheckMovingAdmission, Unmove, LoseReply, Offer, Crash, Offer, Accept, Cleanup, Receipt
    RefuseMoving (d0c45f144):         Rebind, Offer, Accept, Move, CheckMovingAdmission, Unmove, LoseReply, Offer, Crash, Offer, Accept, Clear, EnqueueNewer, ReplayClear, AcceptNewer, Receipt, Cleanup
    ReceiptRevivesClear / ReplayClearsNewer (2b74434f9): the same path as RefuseMoving
    Livelock mutant: cycle [RetryTick]
    Known defect, sender told failed after acceptance: Cleanup, SenderRead   (worker already accepted; receipt pending)
    Known defect, restore misses late receipt:          Restore, Receipt      (worker accepted ordinal 2 after cut 1)

Spike counterexample (toy model, not mj code), showing the expected shape of a printed trace:

    COUNTEREXAMPLE never_executes_twice:
      Retry(0), Retry(0), Deliver(0), Execute, Crash, Restart, Deliver(0), Execute
      executions: 0 -> 1 -> 2

Spike state counts (debug build, one thread; commands, crashes, drops, duplicates): (2,1,1,1) gave 12,330 unique states in 74 ms; (2,1,1,2) gave 56,474 in 437 ms; (3,1,1,1) gave 1,474,494 in 14.3 s.


## Interfaces and Dependencies

Shared test helper: `mj-core/src/model_check.rs` exports `pub(crate) fn assert_acyclic<M: stateright::Model>(model: &M)` and `pub(crate) fn find_cycle<M: stateright::Model>(model: &M) -> Option<String>` and `pub(crate) fn is_terminal<M: stateright::Model>(model: &M, state: &M::State) -> bool`; the first two require `M::State: Hash + Debug` and `M::Action: Clone + Debug`.

Dependency: `stateright = "0.31"`, declared in `[workspace.dependencies]` of the root `Cargo.toml` and used as `stateright.workspace = true` under `[dev-dependencies]` in `mj-core/Cargo.toml`. Only `#[cfg(test)]` code may use it.

At the end of R1, `mj-core/src/relay/dispatch_machine.rs` exports at least:

    pub struct DispatchMachine { /* committed: RelaySnapshot, pending: Option<PendingCommit> */ }
    pub enum DispatchEvent { Submit { .. }, ClaimReady { .. }, HarnessOutcome { .. }, Committed(Result<(), CommitFailure>) }
    pub enum DispatchEffect { Persist { next: RelaySnapshot, events: Vec<RelayEvent> }, Reply { .. }, SendToHarness(ClaimedRelayCommand) }
    pub fn step(machine: &mut DispatchMachine, event: DispatchEvent) -> Vec<DispatchEffect>;
    pub fn recover(durable: RelaySnapshot) -> (DispatchMachine, Vec<DispatchEffect>);

At the end of M1, `mj-core/src/mailbox/delivery_machine.rs` exports at least:

    pub fn apply_row(row: &OutboxRow, event: RowEvent) -> RowDecision;
    pub struct RecipientDelivery { /* per-recipient scheduling state, rebuilt from rows */ }
    pub enum DeliveryEvent { Enqueued { .. }, RecipientObserved(..), Sweep, AttemptResult { .. }, ClearCommitted { .. } }
    pub enum DeliveryEffect { Submit { key, command_id }, Unpark, PersistRow(RowEvent), NotifySender { .. } }
    pub fn step(state: &mut RecipientDelivery, event: DeliveryEvent) -> Vec<DeliveryEffect>;
    pub fn recover(rows: &[OutboxRow]) -> RecipientDelivery;

Names in braces are outlines. Implementers choose field names, reuse existing mj-core types where they exist, and record any deviation from these signatures in the `Decision Log` with the reason.

Later work, which needs a revision of this plan or a new plan:

- the checkpoint mail capture (`RelaySnapshot` to `CanonicalMailbox`) and restore (`mj-worker/src/relay.rs:3438`) mappings as pure mj-core functions, so a model can check #1616 against the real cut;
- revisiting R1b, an exit when a commit's durability is unknown, on a design where any fatal worker exit completes every lifecycle handshake in progress in one place in the supervisor, and with a real test in which COMMIT reaches disk although the commit reports an error. The R1b attempt found that relay access during a writer stop is infallible at about 583 sites; that matters only if R1b returns;
- projection fencing after a restore: observation pages from a superseded worker can be committed to the projection, which checks only the ordinal and the previous digest. A projection generation, bumped by the restore and checked by every page commit, would fence them. This belongs to the restore owner and is being verified independently. Once it exists, settle-by-key could be revisited as a replacement for receipts, not as an extra writer;
- one combined relay model whose state holds several pending sends and outcomes, so that R1's crash and commit interleavings and R2's steering run in one checker. R2 deliberately uses a separate steering model that adds the relay faults steering interacts with: crash and recover while a steer is uncertain, rollback or durability-unknown on the steer's own write, and a Move hold set or cleared during a steer;
- the relay commit cache and rollback (`07fc9d32b`);
- daemon projection and acknowledgement (`3927477d8`);
- checkpoint-barrier events (`451e2f61a`, `a226a7fa1`, `70fd2d39c`), after `origin/live-checkpoints` lands;
- mailbox delivery and response status (#1717);
- Move, also after `origin/live-checkpoints` lands.


## Revision notes

2026-12-04, review round 1 of the plan commit. Five review findings and two implementer findings changed the plan. Bounded fault budgets did not end every path, so liveness now uses a cycle check (`mj-core/src/model_check.rs`) plus properties on terminal states. R1 separates the harness's receipt from the claim's commit, and tracks rendered input through continuation ancestry, because the `8a8ea94d0` defect re-rendered the original payload under a new command ID. M1's cleanup property became "the receipt wins", because the store cannot see an acceptance whose receipt has not committed. M1 no longer claims to check #1616, because the defect was in the archive the model assumed correct. M2 now includes the sender worker's `QueueState` arbitration, where the `2885ca996` race happened.

2026-12-04, review round 2. The cycle search and the settled properties now share one definition of a state's successors, `is_terminal` is in `model_check.rs`, and initial states outside the model's boundary are skipped, as in Stateright. A hold's clearing no longer spends budget, so a correctly waiting relay can always finish. The fingerprint-collision finding was declined because Stateright's checker uses the same 64-bit fingerprints. Stream M's first finding, that a sender can be told delivery failed for mail the worker accepted, is recorded as a known defect with an executable counterexample and left unfixed pending a decision.

2026-12-04, review round 3. `no_claim_under_hold` now forbids new claims, not harness receipts, because a hold can begin between a durable claim and the send. The model's state identity is now a finite normalized view, because raw ordinals and digests grow on every loop and would hide a livelock from the cycle search. Both changes were sent to the implementers when the review arrived.

2026-12-04, M1b. The user approved fixing the first defect the mailbox model found. M1b adds durable delivery attempts, a behaviour change with a compatible-or-breaking store migration that must be classified, and is the planned place to fix a second, possibly mail-losing, restore defect if independent verification confirms it.

2026-12-05, landing split and M2b. Three review rounds in a row found defects in M2's reconciliation of the peer route. The user chose to land the relay track alone and to redesign the peer route around a single authority for acceptance, the recipient's journal, as Milestone M2b. M2's commits stay unlanded in the mailbox worktree as M2b's base. R2 is recorded as complete.

2026-12-05, M2b reduced. Settle-by-key was dropped: it depended on projection fencing that does not exist, and it would have added a second writer of acceptance. Uncertain is defined as "unconfirmed when settled". M2b keeps the admission fix and the display fix. Projection fencing goes to the restore owner as later work.

2026-12-05, R1b dropped. Three review rounds in a row found worker lifecycle handshakes that its fatal exit had to complete, and the user chose to drop it. R2 lands alone by cherry-pick. M2 and M2b land separately on a base without R1b.

2026-12-05, M2 landed without reconciling peer catch-ups. Peer-route reconciliation is deferred to #1752, together with its prerequisites (a suspended-versus-closed lifecycle distinction and a submission fence at the actor). The protocol-106 evidence field was removed, so the landing has no relay protocol change. Follow-ups are tracked in #1752, #1753, #1754, #1755 and #1756.
