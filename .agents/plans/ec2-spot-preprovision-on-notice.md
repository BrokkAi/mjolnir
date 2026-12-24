# Pre-provision replacement EC2 Spot hosts on IMDSv2 interruption notice

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document must be maintained in accordance with `.agents/PLANS.md`.


## Purpose / Big Picture

Today, Mjolnir's automatic EC2 Spot replacement (`mj ec2 create --spot --auto-replace`) polls the AWS Instance Metadata Service v2 (IMDSv2) on each Spot host over SSH to catch the ~2-minute Spot interruption notice (`spot/instance-action`). When a notice arrives, Mjolnir immediately flushes session mirrors every 20 seconds, but it deliberately waits 125 seconds (`imdsFallbackWakeDelay`) before waking the replacement loop, and it does not launch the replacement EC2 instance until after AWS finishes terminating the old instance, the daemon confirms termination via AWS APIs, sessions are fenced, and the old Elastic IP (EIP) is released. In live production (2026-12-24 on `ec2-p5-spot-b`), the replacement instance did not even launch until 3 minutes 15 seconds after the interruption notice, and full cloud-init plus Podman bootstrap added another ~2.5 minutes on top.

After this change, as soon as the daemon receives an IMDSv2 Spot interruption notice with `"action": "terminate"` for a Podman `--spot --auto-replace` host with active sessions, it immediately launches and bootstraps the replacement EC2 Spot host in a new `preprovisioning` phase while the dying host continues running and flushing session mirrors. If the AWS account has spare EIP quota (the common case), the replacement allocates its own EIP, installs `mbx`, and reaches `HostReady` before or right after the old host dies; if the account is at its regional EIP limit (`AddressLimitExceeded`), provisioning keeps the already-bootstrapped VM alive in an `eip_deferred` state and completes only the ~10-second EIP allocation and `mbx` installation after `releasing_old_eip` frees the old host's EIP. Admission blocking, confirmed-termination tombstones, session fencing, old-EIP release, config swap, session resume, and old-host cleanup all remain strictly gated on AWS-API termination confirmation (`ConfirmSpotInterruption` returning `ConfirmedSpot`).

A contributor can observe this end-to-end without spending AWS money by running the fake-AWS/fake-SSH daemon integration tests (`go/scripts/go-dev test ./internal/core ./internal/store ./internal/controller ./internal/daemon` on the EC2 replacement test suite) and the `modelcheck` state-machine verification tests: on an IMDSv2 `{"action":"terminate"}` notice, the replacement VM launches while the old instance is still `running` and `config.toml` still points at the old host; mirror flushes continue uninterrupted; once AWS confirms termination, fencing and EIP release advance straight through `provisioning` (instant skip when `HostReady`, or EIP-only completion when `eip_deferred`) into `swapping_target` and `resuming_sessions`; and a false/unfulfilled notice cleanly destroys the pre-provisioned VM and leaves the old host eligible for a later genuine termination claim.


## Progress

- [x] (2026-12-24 14:18Z) Round 9 oracle consultation and Round 10 single-store cleanup fix. Adopted Oracle 1's single-store ownership design: removed `resources.json` writes from `daemon_ec2_replace_provision.go` and the `terminated` return from `CheckEc2StandbyRunning`, verified `cloud.Account(ctx)` before `CheckEc2StandbyRunning` (pausing untouched on mismatch), and added both the account-mismatch test and a controller falsifying test proving `Ec2CleanupReplacedRecordLocked` cleans a listed-terminated Spot standby (`LaunchAcknowledged=true, HostReady=true, InstanceTerminated=false`) with zero `TerminateInstances` calls and removes its directory.
- [x] (2026-12-24 13:55Z) Round 7 check-in (`single_owner_preprovision_simplify`) and Round 8 structural simplification. Made `runEc2ReplacementPreprovisionPhase` (after `wg.Wait()` joins `monitorSpotLoss`) the sole owner of all phase exits out of `Preprovisioning`: `runEc2ReplacementProvisionPhase` never exits `Preprovisioning` in `pre` mode, and confirmed loss unconditionally tombstones the old EC2 record and advances to `Fencing` (cleaning up any config-changed or destroyed standby) so `Fencing` finishes retiring every remaining session before `ReleasingOldEIP` settles a config change to `Cancelled`. Removed `confirmedAbort`, `configChanged`, and dual-writer `PreprovisionAborted`/`Cancelled` exits from `daemon_ec2_replace_provision.go` and `commitPreprovisionLocked`.
- [x] (2026-12-24 13:34Z) Round 5 check-in (`fix_p1_override_p2_r6`) and Round 6 fix. Overrode the shared parked-only Spot polling P2 (tracked in `#2434`), added atomic CAS precedence in `commitPreprovisionLocked` and `runEc2ReplacementProvisionPhase`'s `finish` so confirmed Spot loss / fenced `SessionsToResume` can never be overwritten by `PreprovisionAborted` (plus a wake fallback if confirmation arrives after `PreprovisionAborted` committed), and added deterministic regression `TestEc2PreprovisionAbortRacePreservesConfirmedLoss`.
- [x] (2026-12-24 13:06Z) Round 3 check-in (`in_memory_with_restart_recovery`) and Round 4 fixes. Added an immediate `ConfirmSpotInterruption` pre-check before entering provisioning so restart recovery after a zero-mirror fence notices confirmed Spot loss right away without starting another placement step; kept AWS confirmation wakes active with exponential backoff (and on SSH probe failure) after aborting a repeated expired IMDS notice; added `zero-mirror-handoff` and confirmation-wake regression tests.
- [x] (2026-12-24 05:05Z) Round 2 review fixes. Added restart recovery for a tombstoned paused host, revalidation for deferred standbys, explicit retryable cleanup, durable cleanup receipts, and suppression of repeated expired IMDS notices. Added regression tests for all five cases.

- [x] (2026-12-24 04:49Z) Round 1 review fixes. Added concurrent Spot confirmation and fencing during bootstrap, retained confirmation across uncertain attempts and failed cleanup, and checked a cached standby against AWS before adoption. All four regression scenarios passed in the daemon tests.

- [x] (2026-12-24 04:15Z) Completed read-only reconnaissance across IMDSv2 watcher (`daemon_ec2_replace_imds.go`), EC2 replacement phases (`daemon_ec2_replace*.go`), pure state machine (`core/state_ec2_replace_machine.go`), SQLite store (`store/database_ec2_replacements.go`), and controller EC2 provisioning/EIP/cleanup (`controller/ec2_*.go`).
- [x] (2026-12-24 04:20Z) Authored ExecPlan in `.agents/plans/ec2-spot-preprovision-on-notice.md`.
- [x] Milestone 1: Pure state machine (`core/state_ec2_replace_machine.go`) — add `preprovisioning`, `preprovision_aborted`, `eip_deferred`, `ParseEc2SpotInstanceAction`, `Ec2SpendCapPeek`, `Ec2ReplacementBlocksAdmission`, updated lineage rules, and `modelcheck` invariants.
- [x] Milestone 2: Controller EIP deferral (`controller/ec2_create.go`, `controller/ec2_address.go`) — add `DeferEipOnLimit` option and `ErrEc2ProvisionEipDeferred` sentinel so regional EIP exhaustion during pre-provisioning preserves the bootstrapped VM for post-release completion.
- [x] Milestone 3: Daemon pre-provisioning orchestration (`daemon_ec2_replace_imds.go`, `daemon_ec2_replace.go`, `daemon_ec2_replace_claim_eip.go`, `daemon_ec2_replace_provision.go`, `daemon_ec2_replace_preprovision.go`, `daemon_ec2_replace_fencing.go`, `daemon_ec2_admission.go`) — parse notice action, wake pre-provision immediately on `terminate`, keep watcher alive and old host unblocked during `preprovisioning`, confirm termination before transitioning to `fencing`, clean up on false notice/user destroy, and short-circuit/resume `eip_deferred` in `provisioning`.
- [x] Milestone 4: Comprehensive tests across `internal/core`, `internal/store`, `internal/controller`, and `internal/daemon`, and validation. The parent owns review and publication. This worktree remains uncommitted by request.


## Surprises & Discoveries

- The daemon can exit between saving the old host tombstone and advancing a paused replacement to fencing. The tombstone confirms the loss but does not establish whether sessions have been fenced.
- The startup sweep checked session references only. A cleaned standby can still be referenced by an in-flight replacement, so the sweep now checks the replacement under the target lock.
- A deferred Spot instance can be reclaimed while waiting for EIP quota, just like a fully ready standby. IMDS can continue returning the same expired document after the attempt is cleaned.

- Bootstrap holds the target lock for the full cloud-init wait. A queued disconnect wake could leave sessions on a dead machine until that wait finished. An independent AWS probe can fence sessions via the store writer while the target lock remains held.
- The existing failed-cleaning path stops after a deterministic post-launch error. Reclaimed standbys need cleanup followed by the next placement. Round 2 records the retry decision in the cleanup disposition so it survives a phase change and restart.
- A failed attempt and a confirmed host loss are independent events. Pausing the entire row on an ambiguous launch prevented later fencing. A failed false-notice cleanup also needs to permit a later confirmed loss.

- A pause or cancellation can occur before confirmation. The old active record distinguishes that case from a confirmed loss because fencing always follows the durable tombstone.

- The service owns an existing retry timer that survives reconnects. The ordinary reachability timer can be cancelled by a reconnect.

- AllocateAddress saves a cleared pending flag on confirmed quota refusal. Its post-launch error wraps two causes.

- The existing store lists in-flight rows by IsInFlight and filters pending resumes with a phase allowlist.

- Observation: `ec2_host_replacements` stores `phase` and `current_attempt_disposition` as plain `TEXT` columns validated only in Go (`core.Ec2HostReplacementPhase.IsValid()` and `core.Ec2AttemptDisposition.IsValid()`), with no SQLite `CHECK` constraints (`go/internal/store/database_schema.go:6091-6098`).
  Evidence: `CREATE TABLE IF NOT EXISTS ec2_host_replacements (... current_attempt_disposition TEXT, phase TEXT NOT NULL ...)`. Consequence: adding `preprovisioning`, `preprovision_aborted`, and `eip_deferred` requires zero SQLite schema migration and preserves full backward compatibility.
- Observation: `ec2_host_replacements` uses `target_name TEXT PRIMARY KEY`, so inserting a row for a pre-provisioned replacement overwrites the previous `completed` row that carried `ReapTimestamps` for the target's lineage.
  Evidence: `go/internal/store/database_ec2_replacements.go:147` (`INSERT OR REPLACE INTO ec2_host_replacements`). Consequence: aborting a false pre-provision notice must NOT delete the row (which would erase `ReapTimestamps`); transitioning to `preprovision_aborted` preserves `ReapTimestamps` while allowing `Ec2ClaimLineageDecision` to re-claim the same `old_operation` later with its carried reap history intact.
- Observation: `ec2ProvisionBody` (`go/internal/controller/ec2_create.go:715-820`) already runs `RunInstances`, `WaitRunning`, SSH wait, cloud-init, and Podman verification on the auto-assigned ephemeral public IP BEFORE calling `Ec2AllocateAddressLocked` and `AssociateAddress` (`:781-788`), and it never modifies `config.toml`.
  Evidence: `go/internal/controller/ec2_create.go:778-788, 893-1049`. Consequence: launching and bootstrapping a replacement VM while the old host is still alive is completely isolated from the old host and from `config.toml`; the only potential resource conflict is AWS's regional EIP quota (default 5/account/region).
- Observation: If `preprovisioning` fails due to transient Spot capacity exhaustion across all placement AZs before the old instance actually terminates, transitioning straight to terminal `failed` before `fencing` would strand all sessions on the dying host unfenced when AWS finishes terminating it ~2 minutes later.
  Evidence: `runTarget` (`go/internal/daemon/daemon_ec2_replace.go:258`) exits once `row.Phase.IsInFlight()` becomes false. Consequence: `preprovisioning` must never transition to terminal `failed` on placement exhaustion; it waits for termination confirmation, transitions to `fencing` so all sessions are safely retired, and resets attempt state so post-termination `provisioning` gets one fresh pass after capacity shifts (or fails cleanly after fencing).
- Observation: `ec2ImdsWatchScript` (`go/internal/daemon/daemon_ec2_replace_imds.go:19-36`) prints the IMDSv2 `spot/instance-action` JSON document to stdout on exit 0, but production code previously logged it verbatim without parsing `action`.
  Evidence: `go/internal/daemon/daemon_ec2_replace_imds.go:369`. Consequence: pre-provisioning must parse the JSON document and launch only when `action` is `"terminate"`, while continuing to flush mirrors on any exit-0 notice.


## Decision Log

- (2026-12-24, round 9 oracle consultation — adopted Oracle 1 single-store CAS-only over Oracle 2 record-first write) Keep single-store ownership between SQLite (`ec2_host_replacements` owns phase/disposition intent) and `resources.json` (`Ec2CleanupReplacedRecordLocked` owns termination state), matching base `c0c92e6`. Verify `cloud.Account(ctx)` before `CheckEc2StandbyRunning` (pausing untouched on mismatch), simplify `CheckEc2StandbyRunning` to `(bool, error)`, and on `!running` only CAS `CurrentAttemptDisposition = RefusedCleaning` so `Ec2CleanupReplacedRecordLocked` handles listed-terminated instances and records `InstanceTerminated = true` itself. If a daemon outage outlasts EC2's ~1-hour terminated-instance retention and the standby is completely unlisted, shared cleanup pauses safely via the same `LaunchAcknowledged && !InstanceTerminated` guard used by `mj ec2 destroy`.
- (2026-12-24, round 7 check-in / operator decision `dec_3bb9cc64af55ba373595785809cde8fc`) Restrict all phase exits out of `Preprovisioning` to a single locked decision point in `runEc2ReplacementPreprovisionPhase` after `wg.Wait()` joins `monitorSpotLoss`, and route every confirmed Spot loss (including mid-fencing config changes and destroyed standbys) through `Preprovisioning -> Fencing` after writing the old host tombstone so `runEc2ReplacementFencingPhase` finishes fencing all remaining sessions before `ReleasingOldEIP` settles the config change to `Cancelled`.
- (2026-12-24, round 3 check-in / operator decision `dec_2a6a99f630ec1a56caa1bc0e5bdbda5a`) Keep expired-notice deduplication in memory and keep `ec2_host_replacements` schema-neutral (no SQLite migration). Recover a zero-mirror restart during `preprovisioning` by checking `ConfirmSpotInterruption` immediately before entering provisioning (`runEc2ReplacementPreprovisionPhase`), and keep waking AWS confirmation on aborted IMDS notices without launching a second speculative standby.
- (2026-12-24, round 2) A paused row with preprovision_paused owes fencing. Startup wakes it even after the old host tombstone is durable. A post-fencing pause clears the marker and retains the cleanup command.
- (2026-12-24, round 2) Check ready and EIP-deferred standbys against AWS before adoption. Reclaimed standbys and speculative bootstrap failures use refused_cleaning to advance placement. Only deterministic failures after confirmation use failed_cleaning. Error text no longer decides retries.
- (2026-12-24, round 2) Keep a cleaned standby tombstone until the abort or cancellation transaction clears the attempt references. Then remove the directory or allow startup to remove it. Suppress duplicate expired notices per operation for the service lifetime using action and timestamp, falling back to trimmed output if the timestamp is absent.

- (2026-12-24, round 1) Keep a single target runner. During provisioning it owns a cancellable, joined monitor that checks AWS every 15 seconds and on target wakes. Only positive confirmation permits the monitor to block admission, stop mirror flushing, and fence sessions. The target runner persists the tombstone and advances the phase under the target lock. Fencing rechecks skipped groups.
- (2026-12-24, round 1) Fence commits accept the exact expected phase of preprovisioning or fencing. Resume candidates in preprovisioning are evidence that confirmation preceded the transaction. They block old-host admission after restart and count as pending auto-resumes. This supersedes the original exclusion of preprovisioning from pendingEc2AutoResume.
- (2026-12-24, round 1) Persist preprovision_paused as an attempt disposition. Preserve the cleanup command while checking the old host, then finish paused after fencing and EIP release. Recheck an earlier cleanup pause on later wakes. Verify cached HostReady in DescribeInstances before swap. A missing or non-running standby goes through cleanup before advancing placement.

- Keep admissions and mirror flushing available after a pre-confirmation cleanup failure. Expose the replacement operation and destroy command on cleanup failure, spend cap, and old EIP release failure.

- Use the retry timer for 15-second confirmation checks. Restore the flush loop from the durable row even when SSH can no longer probe IMDS.

- Use errors.As on the wrapped AWS API error and require cleared pending state before deferral.

- Keep the existing store queries and exercise them with a deferred attempt and an aborted claim.

- Decision: Model pre-provisioning as a new in-flight phase (`Ec2ReplacementPhasePreprovisioning`) and a dedicated false-notice/pre-termination abort terminal phase (`Ec2ReplacementPhasePreprovisionAborted`) inside the existing `ec2_host_replacements` single state machine (Option A), rather than introducing a separate un-rowed goroutine and new fields on the old `Ec2Record` (Option B).
  Rationale: Keeps one owner per target (`runTarget`), one durable crash-recovery ledger (`ec2_host_replacements` + `CurrentAttemptOperation` / `LaunchUncertain` / `EipAllocationPending`), and zero concurrent-owner races when AWS terminates the old instance while cloud-init is still in flight on the replacement VM. Supersedes the v1 deferral in `.agents/plans/ec2-spot-auto-replace.md:62` at explicit owner request (2026-12-24).
  Date/Author: 2026-12-24 / parent agent.
- Decision: Attempt EIP allocation during `preprovisioning`, but pass `DeferEipOnLimit: true` so `AddressLimitExceeded` preserves the bootstrapped VM in `CurrentAttemptDisposition = eip_deferred` rather than tearing it down; complete EIP allocation + `mbx` installation after `releasing_old_eip` frees the old EIP.
  Rationale: Accounts with spare EIP quota (the typical 1-4 host setup) get a 100% `HostReady` replacement VM ready for instant swap the moment fencing finishes, while accounts at the 5-EIP ceiling still overlap the entire ~2-minute launch/cloud-init/Podman bootstrap with the warning window and never fail or waste a VM due to EIP quota.
  Date/Author: 2026-12-24 / parent agent.
- Decision: Peek the 1-hour spend cap (`Ec2SpendCapPeek`) before pre-provisioning without appending to `ReapTimestamps`; keep appending strictly inside `fencing` (`Ec2SpendCapDecision`).
  Rationale: Avoids burning a reap slot on an unconfirmed/false notice, avoids double-counting, and guarantees that when the spend cap is reached, the old host's sessions are still fenced cleanly after termination. If a race somehow exceeds the spend cap by the time `fencing` runs with a pre-provisioned operation already created, `fencing` explicitly names that operation's `mj ec2 destroy <op> --region <region>` command in its pause notice (or cleans up a provably safe attempt) so no paid VM is silently orphaned.
  Date/Author: 2026-12-24 / parent agent.
- Decision: Set default false-notice expiration timeout to 5 minutes (`preprovisionNoticeTimeout = 5 * time.Minute`, injectable via `ec2ReplacementConfig` for tests), derived from AWS's documented 2-minute EC2 Spot interruption warning window plus shutdown/API propagation margin.
  Rationale: AWS's documented Spot interruption warning is 2 minutes (`https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/spot-instance-termination-notices.html`), and termination/status propagation can lag slightly. Waiting 5 minutes from `row.StartedAt` before declaring an unfulfilled notice false avoids tearing down a valid replacement on slow AWS termination while bounding paid orphan VM exposure if an IMDS notice was spoofed or stale.
  Date/Author: 2026-12-24 / parent agent.


## Outcomes & Retrospective

- Round 2 (2026-12-24 05:09Z). All five new regression cases passed under the race detector. All EC2 race tests passed across core, store, controller, and daemon. Daemon EC2 tests also passed without the race detector. Formatting, diff checks, vet and command builds passed. The tests used fake AWS and SSH services.

- Round 1 (2026-12-24 04:55Z). All four package EC2 race suites passed. The focused follow-up verified all 14 daemon pre-provisioning cases, including retry after a failed cleanup and a shutting-down verdict, plus standby inventory and service-error responses. Formatting, diff checks, vet and command builds passed. No live AWS resources were used.

- Milestone 4. Formatting, git diff --check, vet, command builds, and focused EC2 tests passed, including race runs in all four packages. The daemon fixture covered eleven scenarios with simulated launch and cleanup. The controller fixture exercised RunInstances, EIP association and mbx through the actual provisioning path. No live AWS resources were used.

- Milestone 3. The fake AWS service completed ready, deferred, restart, false notice, destroy, spend cap, capacity exhaustion, and cleanup error scenarios.

- Milestone 2. Controller EC2 tests passed. Deferred allocation and re-entry reached HostReady with one RunInstances call.

- Milestone 1. Focused core and store EC2 tests passed, including all five negative model variants.




## Context and Orientation

Mjolnir manages AWS EC2 Podman hosts through two durable stores:

1. Per-operation host record files at `<config-dir>/ec2/<operation-id>/resources.json` (plus `<operation-id>/id_ed25519` and `known_hosts`), owned by `go/internal/controller/ec2_record.go`, `ec2_create.go`, `ec2_address.go`, `ec2_destroy.go`, `ec2_swap.go`, and `ec2_spot_confirm.go`. Target mutations serialize on a per-target file lock `<config-dir>/ec2/locks/<target>.lock` (`Ec2LockTargetContext`).
2. One SQLite row per target in `ec2_host_replacements`, whose pure protocol types and transition guards live in `go/internal/core/state_ec2_replace_machine.go` (verified by `go/internal/core/state_ec2_replace_machine_model_test.go`), whose SQLite reads/writes live in `go/internal/store/database_ec2_replacements.go`, and whose daemon runner lives in `go/internal/daemon/daemon_ec2_replace*.go`.

Before this change, the replacement lifecycle was:

1. `daemon_ec2_replace_imds.go`: One goroutine per configured Spot host polls IMDSv2 over SSH (`ec2ImdsWatchScript`). On exit 0, it records `interruptionNoticed[op]` / `interruptionAt[op]` in memory, flushes session mirrors every 20 seconds, and waits `imdsFallbackWakeDelay` (125 seconds) before calling `wakeImdsReplacement`.
2. `daemon_ec2_replace.go`: `runTarget` loads the SQLite row. When no in-flight row exists, it calls `claimEc2HostReplacement` (`daemon_ec2_replace_claim_eip.go`), which calls `ConfirmSpotInterruption` (AWS EC2 `DescribeInstances` / `DescribeSpotInstanceRequests`), persists `InstanceTerminated=true` and `ReplacementTombstone=true` on `<old_op>/resources.json`, marks `<old_op>` dead in `deadConfiguredEc2Operations` (`daemon_ec2_admission.go`), builds placement attempts (`Ec2BuildReplacementPlacements`), and inserts the row in `Phase = fencing`.
3. `runTarget` then advances the row sequentially through: `fencing` (`daemon_ec2_replace_fencing.go`) -> `releasing_old_eip` (`daemon_ec2_replace_claim_eip.go`) -> `provisioning` (`daemon_ec2_replace_provision.go`) -> `swapping_target` (`daemon_ec2_replace_swap_clean.go`) -> `resuming_sessions` (`daemon_ec2_replace_resume.go`) -> `cleaning_old_host` (`daemon_ec2_replace_swap_clean.go`) -> `completed`.
4. `daemon_ec2_admission.go`: `hydrateDeadConfiguredEc2Operations` runs on daemon startup and marks dead any configured operation whose `ec2_host_replacements` row has `Phase != completed` or whose `resources.json` has `InstanceTerminated && ReplacementTombstone`.

Key invariant to preserve: **nothing treats the old host as dead before AWS API confirmation (`ConfirmSpotInterruption` == `ConfirmedSpot`)**. Until confirmed termination, the old host remains unblocked for admissions, keeps its `InstanceTerminated=false` / `ReplacementTombstone=false` record, keeps its IMDS watcher running to flush mirrors every 20 seconds, keeps its Elastic IP, keeps `config.toml` pointing to it, and keeps its sessions unfenced.


## Plan of Work

### Milestone 1: Pure state machine and modelcheck (`go/internal/core/`)

Edit `go/internal/core/state_ec2_replace_machine.go`:

1. Add `Ec2ReplacementPhasePreprovisioning Ec2HostReplacementPhase = "preprovisioning"` and `Ec2ReplacementPhasePreprovisionAborted Ec2HostReplacementPhase = "preprovision_aborted"`.
   - `IsInFlight()` returns `true` for `preprovisioning` (alongside the existing six in-flight phases).
   - `IsTerminal()` returns `true` for `preprovision_aborted` (alongside `completed`, `failed`, `paused`, `cancelled`).
   - `IsValid()` accepts both.
2. Add `Ec2AttemptDispositionEipDeferred Ec2AttemptDisposition = "eip_deferred"` and accept it in `Ec2AttemptDisposition.IsValid()`.
3. Add `Ec2ReplacementBlocksAdmission(phase Ec2HostReplacementPhase) bool`: returns `true` for all phases except `completed`, `preprovisioning`, and `preprovision_aborted`. Both `hydrateDeadConfiguredEc2Operations` and modelcheck call this single predicate.
4. Add `Ec2ReplacementAllowsImdsWatcher(phase Ec2HostReplacementPhase) bool`: returns `true` for `preprovisioning` and `preprovision_aborted` (phases where the old host is still alive and must keep watching/flushing mirrors).
5. Extract `Ec2SpendCapPeek(ts []string, nowRFC3339 string) (exceeded bool, recent []string)` containing the 1-hour pruning logic; implement `Ec2SpendCapDecision` by calling `Ec2SpendCapPeek` and appending `nowRFC3339` when `!exceeded`.
6. Update `Ec2ClaimLineageDecision(prev *Ec2HostReplacementRecord, oldOp, newReplacementID, nowRFC3339 string)`:
   - When `prev != nil && prev.Phase == Ec2ReplacementPhasePreprovisionAborted && prev.OldOperation == oldOp`: allow re-claiming `oldOp` and carry forward `prev.ReapTimestamps` (cloned).
   - Preserve every other lineage rule unchanged (never allow re-claiming `oldOp` from `completed`, `failed`, `paused`, `cancelled`, or any in-flight phase; carry `ReapTimestamps` forward from `completed` when `CompletedNewOperation == oldOp`).
7. Add `ParseEc2SpotInstanceAction(body []byte) (action string, timeRFC3339 string, ok bool)`: unmarshals `{"action":"...","time":"..."}`, trims `action`, returns `ok = action != ""`. Add `Ec2SpotActionTriggersPreprovision(action string) bool` returning `strings.EqualFold(strings.TrimSpace(action), "terminate")`.
8. Update `Ec2ProvisionStepDecision` (in `state_ec2_replace_machine.go`):
   - Handle `Ec2AttemptDispositionEipDeferred`: when in `preprovisioning`, the attempt is complete for pre-provisioning (return a ready/parked effect rather than launching again); when in `provisioning` (after `releasing_old_eip`), transition directly to launching/continuing the existing attempt (`Ec2ProvisionLaunchOrContinue`) so it attaches the EIP and finishes `HostReady` without creating a second VM.
   - Add a `Preprovisioning bool` field to `Ec2ProvisionStepInput` (or dedicated pure decision `Ec2PreprovisionConfirmDecision`) so the pure state machine owns every pre-provision branch: `ConfirmedSpot` -> transition to `fencing`; `ShuttingDown` -> wait/retry; `NotTerminated` within timeout -> wait/retry; `NotTerminated` past timeout -> cleanup attempt and abort to `preprovision_aborted`; `UserOrOtherTermination` / `AuthFailed` -> cleanup attempt (or pause if uncertain) and cancel/suppress.

Update `go/internal/core/state_ec2_replace_machine_model_test.go` and `go/internal/store/database_ec2_replacements.go` / `database_ec2_replacements_test.go`:

- Confirm `listEc2Replacements(attention=true)` does NOT list `preprovision_aborted` as needing attention, and `listEc2Replacements(attention=false)` (`ListInFlightEc2HostReplacements`) DOES include `preprovisioning` so daemon restarts recover in-flight pre-provisioning.
- Confirm `pendingEc2AutoResume` does NOT include `preprovisioning` or `preprovision_aborted`.
- Add unit tests and a `modelcheck.System` for pre-provisioning verifying: `no_admission_block_before_confirmation`, `at_most_one_paid_replacement_vm`, `false_notice_cleans_attempt_and_stays_claimable`, `eip_deferred_resumes_same_attempt_after_release`, and `exhausted_preprovision_still_fences_on_termination` (plus negative mutant tests).

### Milestone 2: Controller EIP deferral (`go/internal/controller/`)

Edit `go/internal/controller/ec2_address.go` and `go/internal/controller/ec2_create.go`:

1. Define `var ErrEc2ProvisionEipDeferred = errors.New("EC2 elastic IP allocation deferred until old host EIP is released")` in `ec2_create.go`.
2. Add `DeferEipOnLimit bool` to `Ec2ProvisionOptions` (zero value `false`, leaving CLI `mj ec2 create` and post-termination `provisioning` behavior 100% unchanged).
3. In `ec2_address.go`, add a helper `isEc2AddressLimitExceeded(err error) bool` checking for AWS's documented `AddressLimitExceeded` error code (both typed `smithy.APIError` and error text fallback for fake/wrapped CLI errors, matching existing error classifiers in `ec2_address.go` / `ec2_create.go`).
4. In `ec2ProvisionBody` (`ec2_create.go:781-788`), when `opts.DeferEipOnLimit` is true and `Ec2AllocateAddressLocked` returns an `AddressLimitExceeded` error (and no EIP was allocated — `record.EipAllocationID == nil`):
   - Clear `record.EipAllocationPending = false`, persist `record` (which already has `InstanceID`, `State=active`, `LaunchAcknowledged=true`, cloud-init + Podman verification complete), and return `ErrEc2ProvisionEipDeferred`.
   - Note: check `Ec2AllocateAddressLocked` (`ec2_address.go:115-157`) to confirm whether it sets `EipAllocationPending = true` before calling `AllocateAddress` and clears it on confirmed refusal; ensure `EipAllocationPending` is cleared ONLY when `AddressLimitExceeded` proves AWS refused allocation (never on an ambiguous network timeout!).
5. Verify re-entry of `Ec2ProvisionPlacementLocked` on the saved `eip_deferred` record with `DeferEipOnLimit: false`:
   - `ec2ProvisionBody` sees `record.InstanceID != nil`, verifies instance is running, skips `RunInstances`, reaches the EIP allocation step (`record.EipAllocationID == nil`), allocates + associates the EIP now that the old EIP is released, installs `mbx`, and persists `HostReady = true`.
   - Confirm in `ec2_create_test.go` that re-entry does NOT run a second `RunInstances`, does NOT fail on existing SG/keypair, allocates & associates the EIP cleanly, and reaches `HostReady = true`.

### Milestone 3: Daemon pre-provisioning orchestration (`go/internal/daemon/`)

1. **`go/internal/daemon/daemon_ec2_admission.go`:**
   - In `hydrateDeadConfiguredEc2Operations` (~line 229), replace `row.Phase != core.Ec2ReplacementPhaseCompleted` with `core.Ec2ReplacementBlocksAdmission(row.Phase)` so `preprovisioning` and `preprovision_aborted` never mark a live host dead.
2. **`go/internal/daemon/daemon_ec2_replace_imds.go` and `daemon_ec2_replace.go`:**
   - Add `preprovisionNoticeTimeout time.Duration` to `ec2ReplacementConfig` (default `5 * time.Minute` in `defaultEc2ReplacementConfig`).
   - Add `preprovisionNoticed map[string]bool` (protected by `s.mu`, cleared when `preprovision_aborted` resets a false notice or when a replacement advances past `preprovisioning`) alongside `interruptionNoticed` / `interruptionAt`.
   - In `reconcileImdsWatchers` (`:96`) and `imdsEligible` (`:178`): allow the watcher to stay armed while `row != nil && row.OldOperation == op && core.Ec2ReplacementAllowsImdsWatcher(row.Phase)`.
   - On exit 0 of `ec2ImdsWatchScript` (`:355-391`):
     - Parse `action, actionTime, parsed := core.ParseEc2SpotInstanceAction(out.Stdout)`.
     - Log `action` and `action_time` alongside `detail`.
     - If `parsed && core.Ec2SpotActionTriggersPreprovision(action)` and `s.imdsAutoReplace(name, op)`:
       - Record `s.preprovisionNoticed[op] = true` (under `s.mu`), emit a clear user notice (`"Spot interruption notice received for %s; flushing session mirrors and starting replacement host."`), and **immediately** call `s.wakeImdsReplacement(name, op)` (no 125-second wait!).
     - Otherwise (non-`auto_replace`, Nitro, or non-`terminate` action such as `stop`/`hibernate`), keep the existing mirror-flush notice and do NOT mark `preprovisionNoticed[op]`, while keeping the existing 125s fallback wake gated on `imdsAutoReplace` (Wait: if `action` is explicitly `"stop"` or `"hibernate"`, do not pre-provision; normal disconnect/termination confirmation still applies if the instance later terminates).
   - In `runTarget` (`daemon_ec2_replace.go:232-298`):
     - Before stopping the old watcher (`:252`), stop it ONLY when `row.Phase != core.Ec2ReplacementPhasePreprovisioning`.
     - When `row == nil || !row.Phase.IsInFlight()`:
       - Check whether a pre-provision notice is active for the currently configured `oldOp` (`s.hasPreprovisionNotice(name)`).
       - If the old record already has `InstanceTerminated && ReplacementTombstone`, call `claimEc2HostReplacement` directly (goes straight to `fencing`).
       - Otherwise if a pre-provision notice is active, call `claimEc2HostPreprovision` (inserts `Phase = preprovisioning` without marking dead or writing tombstone!). If `claimEc2HostPreprovision` returns unclaimed (e.g., spend cap already reached or no longer eligible), fall through to `claimEc2HostReplacement` (which handles confirmed death if the host already died).
       - Otherwise call `claimEc2HostReplacement` as today.
     - Dispatch `case core.Ec2ReplacementPhasePreprovisioning:` to `runEc2ReplacementPreprovisionPhase`.
     - When transitioning out of `preprovisioning` into `fencing`, stop the old-op IMDS watcher (`s.stopImdsWatcherForOperation(name, row.OldOperation)`).
3. **`go/internal/daemon/daemon_ec2_replace_claim_eip.go`:**
   - Implement `claimEc2HostPreprovision(ctx, r, targetName, deps)`:
     - Check target config via `ec2ClaimEIPActive` (Podman `--spot --auto-replace`, `!DestroyRequested`, `!InstanceTerminated`, `InstanceID != nil`, `LaunchSpec != nil`).
     - Check lineage via `Ec2ClaimLineageDecision(prev, rec.Operation, "probe", now)` and spend cap via `core.Ec2SpendCapPeek(decision.ReapTimestamps, now)` — if disallowed or spend cap exceeded, return `Claimed: false` without error (leaving post-termination claim to fence + pause when the instance actually dies).
     - Verify at least one active (`Running` or `Disconnected`) session exists on `oldKey` (matching `imdsEligible`).
     - Build placements via `Ec2BuildReplacementPlacements` (outside lock or matching `claimEc2HostReplacement`).
     - Re-verify under `<target>.lock` (`!DestroyRequested && !InstanceTerminated`), mint `replacementID`, call `store.ClaimEc2HostReplacement` with `Phase: core.Ec2ReplacementPhasePreprovisioning`. Do NOT modify `resources.json` or call `markEc2OperationDead`.
4. **`go/internal/daemon/daemon_ec2_replace_provision.go` and new `go/internal/daemon/daemon_ec2_replace_preprovision.go`:**
   - Refactor the shared per-attempt provisioning loop in `daemon_ec2_replace_provision.go` so it can run in either mode (`preprovisionMode bool`):
     - In `preprovisionMode == false` (existing `Ec2ReplacementPhaseProvisioning`):
       - **Fast path 1:** If `row.CompletedNewOperation != nil`, verify `<completedNewOp>` record exists and `HostReady && !DestroyRequested && !InstanceTerminated` under lock; if ready, CAS `provisioning -> swapping_target` immediately! (If destroyed/missing while still on old config, clear `CompletedNewOperation` and fall through or cancel per `Ec2ProvisionStepDecision`.)
       - **Fast path 2:** If `row.CurrentAttemptDisposition != nil && *row.CurrentAttemptDisposition == core.Ec2AttemptDispositionEipDeferred`, transition disposition `eip_deferred -> launching` and invoke `Ec2ProvisionPlacementLocked` with `DeferEipOnLimit: false` on the existing `CurrentAttemptOperation` so it allocates+associates the EIP, installs `mbx`, and transitions to `swapping_target` without launching a second VM.
       - Normal path unchanged.
     - In `preprovisionMode == true` (`runEc2ReplacementPreprovisionPhase`):
       - Step 1: While `row.CompletedNewOperation == nil` and disposition is not `eip_deferred` and `row.CurrentAttemptIndex < len(row.Placements)`: run the shared attempt step with `DeferEipOnLimit: true`, `expectedPhase = Ec2ReplacementPhasePreprovisioning`:
         - On `HostReady`: CAS `CompletedNewOperation = attemptOp`, `CurrentAttemptDisposition = ready`, keeping `Phase = Ec2ReplacementPhasePreprovisioning`!
         - On `ErrEc2ProvisionEipDeferred`: CAS `CurrentAttemptDisposition = eip_deferred`, keeping `Phase = Ec2ReplacementPhasePreprovisioning`!
         - On placement refusal / post-launch failure: clean up the failed attempt and advance `CurrentAttemptIndex`; if all placements are exhausted (`CurrentAttemptIndex >= len(row.Placements)`), stay in `Phase = Ec2ReplacementPhasePreprovisioning` (do NOT transition to terminal `failed` before `fencing`!).
         - On `DestroyRequested` or config changed (`!ec2ProvisionCheckOld`): clean up any safe attempt, CAS `preprovisioning -> preprovision_aborted`, clear notice state, return `cont = false`.
         - On uncertain launch / uncertain EIP / auth failure: CAS `preprovisioning -> paused` naming the attempt operation (exact existing safety invariant), return `cont = false`.
       - Step 2 (confirm termination): Once Step 1 reaches a resting state (`CompletedNewOperation != nil` OR `eip_deferred` OR placements exhausted):
         - Under `<target>.lock`: verify `oldRecord` still exists, `!DestroyRequested`, config still points at `oldOp` (else clean up any pre-provisioned VM if safe, CAS `preprovision_aborted` or `paused`).
         - If `oldRecord.InstanceTerminated && oldRecord.ReplacementTombstone` is ALREADY set: call `r.markEc2OperationDead(oldKey, ...)`, CAS `preprovisioning -> fencing` (resetting exhausted attempt index to 0 if `CompletedNewOperation == nil && disposition != eip_deferred` so `provisioning` gets one fresh post-termination pass), return `cont = true`!
         - Call `ConfirmSpotInterruption(ctx, cloud, row.OldInstanceID, oldRecord.SpotRequestID, row.Account)`:
           - `ConfirmedSpot`: under `<target>.lock` re-verify `!DestroyRequested`, persist `oldRecord.InstanceTerminated = true, oldRecord.ReplacementTombstone = true`, save; call `r.markEc2OperationDead(...)`; CAS `preprovisioning -> fencing` (resetting exhausted attempt index as above); return `cont = true`.
           - `ShuttingDown`: return `cont = false, retryDelay = 15s` (caller schedules 15s retry).
           - `NotTerminated`: parse `row.StartedAt`; if `now().Sub(startedAt) < d.noticeTimeout`: return `cont = false, retryDelay = 15s` (waiting for AWS termination or immediate disconnect wake). If `>= d.noticeTimeout`: clean up any pre-provisioned VM (`CompletedNewOperation` or `CurrentAttemptOperation`, pausing with destroy command if uncertain/cleanup fails), CAS `preprovisioning -> preprovision_aborted`, clear `interruptionNoticed[oldOp]` and `preprovisionNoticed[oldOp]`, notify user, return `cont = false`.
           - `UserOrOtherTermination` or `AuthFailed`: clean up any pre-provisioned VM (or pause if cleanup fails/uncertain), suppress `oldOp`, CAS `preprovisioning -> cancelled` (or `paused`), notify user, return `cont = false`.
5. **`go/internal/daemon/daemon_ec2_replace_fencing.go`:**
   - When `exceeded` (spend cap reached after fencing) AND `row.CompletedNewOperation != nil` or `row.CurrentAttemptOperation != nil`: include the pre-provisioned operation's `mj ec2 destroy <op> --region <region>` command in the pause notice so no pre-provisioned VM can ever be silently orphaned.
6. **`go/internal/daemon/daemon_ec2_replace.go`:**
   - In `runStartupRecovery`: ensure `preprovisioning` rows are woken (already covered by `ListInFlightEc2HostReplacements`) and their old-op IMDS watchers are also re-armed on startup so mirror flushes resume if the daemon restarted mid-pre-provision!

### Milestone 4: Tests and validation

Update existing tests and add new tests covering every branch:

1. `go/internal/core/state_ec2_replace_machine_model_test.go`: unit tests for `ParseEc2SpotInstanceAction`, `Ec2SpendCapPeek`, `Ec2ReplacementBlocksAdmission`, `Ec2ReplacementAllowsImdsWatcher`, `preprovision_aborted` lineage re-claim preserving `ReapTimestamps`, and a new `modelcheck.System` verifying pre-provisioning invariants + mutants.
2. `go/internal/store/database_ec2_replacements_test.go`: persistence and CAS tests for `preprovisioning`, `preprovision_aborted`, `eip_deferred`, `ListInFlightEc2HostReplacements` inclusion, `ListAttentionEc2HostReplacements` exclusion, and `PendingEc2AutoResume` exclusion.
3. `go/internal/controller/ec2_create_test.go`: test `DeferEipOnLimit: true` encountering `AddressLimitExceeded` preserves `InstanceID` with `EipAllocationPending == false` and returns `ErrEc2ProvisionEipDeferred`, and a subsequent call with `DeferEipOnLimit: false` completes EIP allocation + association + `mbx` + `HostReady = true` without calling `RunInstances` again.
4. `go/internal/daemon/daemon_ec2_replace_imds_test.go`: update `TestEc2ImdsWatcherFlushWakeAndSwap` for immediate pre-provision wake on `{"action":"terminate"}`, plus tests verifying `{"action":"stop"}` / `{"action":"hibernate"}` / non-`auto_replace` / Nitro flush mirrors without pre-provisioning, and verifying the watcher continues flushing while `row.Phase == preprovisioning`.
5. `go/internal/daemon/daemon_ec2_replace_preprovision_test.go` (new): end-to-end daemon tests using the existing fake AWS/SSH harness covering:
   - Happy path: IMDSv2 `{"action":"terminate"}` launches and bootstraps the replacement VM to `HostReady` while the old instance is still `running` and `config.toml` still points at the old host (admissions to old host stay open!); once AWS returns `ConfirmedSpot`, `fencing -> releasing_old_eip -> provisioning (instant skip, 0 extra launches!) -> swapping_target -> resuming_sessions -> cleaning_old_host -> completed`.
   - 5-EIP ceiling path: `AddressLimitExceeded` during `preprovisioning` keeps the bootstrapped VM in `eip_deferred`; after `ConfirmedSpot -> fencing -> releasing_old_eip` frees the old EIP, `provisioning` finishes EIP attach + `mbx` on the same VM (exactly 1 `RunInstances` call) and swaps cleanly.
   - False/unfulfilled notice path: old instance stays `running` past `preprovisionNoticeTimeout` -> pre-provisioned VM is cleaned up, row transitions to `preprovision_aborted`, `ReapTimestamps` are preserved, `interruptionNoticed` is cleared, and a later genuine termination of the same `old_operation` claims and replaces cleanly.
   - User `DestroyRequested` during `preprovisioning` cleans up the attempt and transitions to `preprovision_aborted`.
   - Spend-cap peek: 2 reaps already within 1 hour -> notice does NOT launch a pre-provisioned VM, and once the instance terminates, normal claim fences sessions and pauses cleanly.
   - Placement exhaustion during `preprovisioning`: stays in `preprovisioning` until `ConfirmedSpot`, then fences all sessions cleanly before post-termination `provisioning` retries/fails (never strands unfenced sessions).
   - Daemon restart mid-`preprovisioning`: `hydrateDeadConfiguredEc2Operations` does NOT mark old host dead, startup recovery wakes the in-flight `preprovisioning` row and resumes the exact same attempt without launching a second VM.


## Concrete Steps

All commands run in `/home/jonathan/Projects/mjolnir/.mj/clones/dbb3a9efc865069e8d1cc4833cf299fd/.mj/worktrees/ec2-preprovision`:

    gofmt -l go/internal/core/ go/internal/store/ go/internal/controller/ go/internal/daemon/
    git diff --check
    go/scripts/go-dev vet ./internal/core ./internal/store ./internal/controller ./internal/daemon
    go/scripts/go-dev test -count=1 ./internal/core -run "Ec2"
    go/scripts/go-dev test -count=1 ./internal/store -run "Ec2"
    go/scripts/go-dev test -count=1 ./internal/controller -run "Ec2"
    go/scripts/go-dev test -count=1 ./internal/daemon -run "TestEc2(Imds|Replacement|Admission)"
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/core -run "Ec2"
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/daemon -run "TestEc2(Imds|Replacement|Admission)"
    go/scripts/go-dev build ./cmd/...


## Validation and Acceptance

- Every new and existing EC2 test in `internal/core` (including `modelcheck`), `internal/store`, `internal/controller`, and `internal/daemon` passes with `-count=1` and `-race` (`CGO_ENABLED=1`).
- In the happy-path daemon test, `RunInstances` for the replacement VM occurs while the fake AWS server still reports the old instance state as `running` and while `config.toml` still points at the old operation's SSH identity; after the fake AWS server flips the old instance to `terminated` (`Server.SpotInstanceTermination`), fencing, EIP release, instant provisioning skip, target swap, session resume, and old-host cleanup all complete with exactly one replacement `RunInstances` call.
- In the 5-EIP-limit test, `AllocateAddress` fails with `AddressLimitExceeded` during `preprovisioning`, the VM is NOT terminated, `releasing_old_eip` releases the old EIP, and `provisioning` completes EIP association on the exact same instance ID.
- In the false-notice test, after `preprovisionNoticeTimeout` elapses with the old instance still `running`, the pre-provisioned instance is terminated/cleaned up, the row reaches `preprovision_aborted` retaining `ReapTimestamps`, and a later genuine Spot termination of the same `old_operation` succeeds.
- `go/scripts/go-dev build ./cmd/...` exits 0 with no warnings or errors.


## Idempotence and Recovery

- Every phase transition uses `store.UpdateEc2HostReplacementCAS` bound to `(target_name, replacement_id, expected_phase)`.
- Pre-provisioning reuses `Ec2PrepareInertAttemptLocked`, `LaunchUncertain`, and `EipAllocationPending` recovery guards, so a daemon crash or restart at any point during `preprovisioning` never launches a second paid VM or double-allocates an EIP.
- If a daemon restarts mid-`preprovisioning`, `hydrateDeadConfiguredEc2Operations` keeps the still-live old host unblocked, `ListInFlightEc2HostReplacements` wakes the `preprovisioning` row, and `reconcileImdsWatchers` keeps the mirror-flushing watcher active.
- If pre-provisioning encounters any ambiguous state (`LaunchUncertain` with empty inventory, `EipAllocationPending`, or failed cleanup on false notice), it pauses with an explicit `mj ec2 destroy <op> --region <region>` operator command rather than silently leaking a paid VM.


## Artifacts and Notes

Reconnaissance report: `.mj/agents/69f57c25f2666368d25fed7912ae0eaa/recon-preprovision.md`.


## Interfaces and Dependencies

In `go/internal/core/state_ec2_replace_machine.go`:

    const (
        Ec2ReplacementPhasePreprovisioning    Ec2HostReplacementPhase = "preprovisioning"
        Ec2ReplacementPhasePreprovisionAborted Ec2HostReplacementPhase = "preprovision_aborted"
    )
    const Ec2AttemptDispositionEipDeferred Ec2AttemptDisposition = "eip_deferred"

    func Ec2ReplacementBlocksAdmission(phase Ec2HostReplacementPhase) bool
    func Ec2ReplacementAllowsImdsWatcher(phase Ec2HostReplacementPhase) bool
    func Ec2SpendCapPeek(ts []string, nowRFC3339 string) (bool, []string)
    func ParseEc2SpotInstanceAction(body []byte) (action string, timeRFC3339 string, ok bool)
    func Ec2SpotActionTriggersPreprovision(action string) bool

In `go/internal/controller/ec2_create.go`:

    var ErrEc2ProvisionEipDeferred = errors.New("EC2 elastic IP allocation deferred until old host EIP is released")

    // Field added to Ec2ProvisionOptions:
    DeferEipOnLimit bool
