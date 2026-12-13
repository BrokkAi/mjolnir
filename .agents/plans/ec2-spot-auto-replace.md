# Automatically replace reaped EC2 spot hosts and resume their sessions (v1)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document must be maintained in accordance with `.agents/PLANS.md`.


## Purpose / Big Picture

Mjolnir can already launch AWS EC2 Spot instances with `mj ec2 create --spot`, continuously mirror running sessions' Git repositories and native harness history into the daemon's SQLite store (`session_mirrors`), and let a person manually resume a session onto another target after AWS confirms the EC2 instance terminated. When AWS reaps a Spot host overnight, however, active sessions on that host stall until someone notices, runs `mj ec2 destroy`, runs `mj ec2 create` again, and manually resumes each affected session.

After this v1 change, a user can opt an EC2 Podman Spot host into automatic replacement at creation time with `mj ec2 create --spot --auto-replace ...`. When AWS interrupts and terminates that Spot instance while it has at least one active session, the Mjolnir daemon confirms through the AWS EC2 API that the termination was an AWS-initiated Spot interruption, atomically blocks new admissions to the confirmed-dead host operation, fences the dead host's environments and sessions in single-writer transactions under daemon lifecycle ownership, releases the dead host's Elastic IP, provisions a replacement Podman Spot host in the same AWS region (deprioritizing the availability zone that just reaped the instance, with strict per-attempt idempotency so crashes never launch duplicate paid VMs or double-allocate EIPs), swaps the logical target in `config.toml` while preserving user template customizations, serially resumes the affected mirrored standalone sessions onto the new host, and cleans up the old host's remaining AWS resources while preserving confirmed-terminated tombstones for any skipped sessions until daemon GC confirms no references remain.

You can observe the feature end-to-end without spending AWS money by running the fake-AWS/fake-SSH daemon integration tests in Milestone 5 (using a real daemon writer, session manager, sub-agent reconciler, and `TurnReviewHost`), or on a real AWS account in an isolated `--instance` by interrupting a `--spot --auto-replace` Podman host via AWS Fault Injection Service (`aws:ec2:send-spot-instance-interruptions`): the logical target name stays unchanged, `mj ec2 list` shows the new instance ID with the old security group, key pair, and Elastic IP cleaned up, and the active mirrored standalone sessions return to `running` on the replacement VM with their commits, tracked edits, and conversation history intact.


## Progress

- [x] (2026-12-12 22:28Z) Audited current Go `origin/master` (`d9b8af386`) across `go/internal/cli`, `go/internal/core`, `go/internal/controller`, `go/internal/daemon`, `go/internal/sessionruntime`, `go/internal/targets`, and `go/internal/store`, and wrote the initial v1 ExecPlan.
- [x] (2026-12-12 22:37Z) Completed first Oracle architectural review against `d9b8af386` and revised the plan for per-attempt placement queues, environment-grouped fencing, CLI-free SQLite lineage, dedicated Resume origin, cancellable subprocesses/locks, reconciler-owned settlement, and AWS-documented Spot status codes.
- [x] (2026-12-12 22:43Z) Completed second Oracle verification pass and tightened all remaining seams: un-refreshed recorded-identity loss proof before SSH/availability/`CleanupStoppedTarget` (including same-IP reuse), non-reclaimed + non-nil-target group fencing without public `BeginEnvironmentRetirement`, owner-serialized dead-operation admission blocking across all machine runtimes, durable attempt disposition + `EipAllocationPending` + under-lock `DestroyRequested` checks, Podman target-template verification on swap, removing the redundant reviewer outbox in favor of `TurnReviewHost`'s restored-standing path + parent-lost review cleanup, and transactional parent-suppression revalidation.
- [x] (2026-12-12 23:00Z) Added Milestone 0 to extract the pure replacement protocol decisions into `go/internal/core/state_ec2_replace_machine.go` and model-check them with vendored `go/internal/modelcheck` (`Invariant`, `Recoverable`, `Acyclic`, and named mutants) ahead of controller/daemon wiring.
- [x] (2026-12-12 23:03Z) Completed final Oracle verification pass (GO for Milestone 0 + three concrete production wiring corrections) and updated the plan (rev 5) for: pausing instead of auto-cleaning on ambiguous swap refusal, setting `ReplacementTombstone = true` at claim time and preserving partial-failure cloud records, hydrating dead-op blocks before startup recovery + clearing only after `ReloadController` with an owner reservation, persisting `EipAllocationID` + deterministic inert-prep cleanup, preserving post-swap lineage on cleanup auth failure, checking `core.ErrOperationCancelled` + exact environment lease sets, transactional stale-report rejection + direct parent-lost review cancellation, and including CAS/admission/report-suppression guards in Milestone 0.
- [x] (2026-12-12 23:43Z) Milestone 0: Extract pure replacement protocol machine (`go/internal/core/state_ec2_replace_machine.go`) and verify invariants, trap-freedom (`Recoverable`), livelock-freedom (`Acyclic`), and named mutants using `go/internal/modelcheck`.
- [x] (2026-12-13 00:23Z) Milestone 1: Extract shared EC2 provisioning/cleanup core into `go/internal/controller`, add `--auto-replace`, Podman `LaunchSpec`, durable provisioning/EIP state, and `DestroyRequested` to `resources.json`, wire `CancellableProcessExecutor` and cancellable locks, and preserve confirmed tombstones in CLI cleanup.
- [x] (2026-12-12 23:58Z) Milestone 2: Add compatible SQLite migration revision 197 (`ec2_host_replacements` + `parked_host_loss_suppressed`) with `replacement_id` lineage CAS, `CommitEc2HostFenceGroup`, transactional delegation suppression, AWS Spot-interruption confirmation (`ConfirmSpotInterruption`), EIP release with ownership refresh and `InUse` backoff (`ReleaseEc2OperationEIPs`), and immutable recorded-identity tombstone consumption in `ClassifyTargetLoss`, `StillMatches`, `CleanupStoppedTarget`, and `CleanupRetainedMoveSource`.
- [x] (2026-12-13 00:29Z) Milestone 3: Implement owner-serialized dead-operation admission blocking, environment-grouped single-writer fencing (`CommitEc2HostFenceGroup` + `daemon_ec2_fence.go`) using `TryExclusive` live-sync checks, transactional reconciler suppression for pending auto-resume and parked-to-lost children, and parent-lost active review settlement.
- [x] (2026-12-13 01:17Z) Milestone 4: Implement `ec2ReplacementService` (per-target wake scheduler, claim/detection with persisted-tombstone fast-path, fencing spend cap, EIP release, per-attempt placement recovery with disposition guards and `EipAllocationPending` safety, target-and-machine-verified swap, `fromHostReplacement` serial mirror resume, old-host cleanup, daemon tombstone GC, and single-source-of-truth startup scan).
- [x] (2026-12-13 01:17Z) Milestone 5: Wire unreachable-actor wake, reconnect debounce cancel, and M5 spot-hint hook (`NotifySpotInterruptionHint`), update `l10n` catalogs (`source`, `es`, `fr`, `pt-BR`), and pass end-to-end 5-EIP ceiling, startup scan, trigger, crash/concurrency/same-IP/handoff/reconciliation tests, `l10ncheck`, `sumcheck`, `golangci-lint`, cross-platform `go vet`, and `./go/scripts/build.sh`.


## Surprises & Discoveries

- Observation: Live-delta-checkpoints Milestones 1 through 4 are already implemented in Go at `d9b8af386` (`session_mirrors` migration 172, seal/floor migration 173, `SessionRecord.HasRecoveryCopy()`, `SessionRecord.PublishedMirrorAtMs`, mirror-backed Resume/Suspend/Move, and `ec2InstanceGone` in `go/internal/controller/controller_environment.go:1495-1565`), whereas Milestone 5 (EC2 `.mj/keep` to S3 via presigned URLs and the worker IMDSv2 spot watcher) is not yet implemented in Go.
  Evidence: `go/internal/store/database_schema.go:5268-5319`, `go/internal/store/database_state_io.go:2562-2573`, and `go/internal/controller/controller_environment.go:1495-1565`. Consequence: v1 replacement works immediately on M1–M4 mirrors (Git, native history, transcript, attachments, reports, Codex goals, project memory) and exposes `NotifySpotInterruptionHint` so M5 plugs in `.mj/keep` S3 restore and spot-notice wake without redesign.

- Observation: Mirror restore does not schedule `auto-continue-restart-*` for an interrupted mid-turn prompt.
  Evidence: `prepareMirrorCanonicalWithFields` (`go/internal/controller/controller_resume_mirror_canonical.go:111-127`) applies a synthetic `core.RelayObservationCommandInterrupted` with `ContinuationID: nil`. Consequence: auto-resuming a mid-turn session brings it back cleanly settled without unattended duplicate execution of non-idempotent tool calls.

- Observation: AWS `RunInstances` idempotency (`ClientToken`) is zonal when AZ and subnet are set, `ec2_create.go:298-381,713-730,872-889` already assigns a fresh operation ID per placement attempt while resolving a moving SSM AMI alias, and `allocate-address` (`:1017-1033`) has no client token at all.
  Evidence: `go/internal/cli/ec2_create.go:298-381,713-730,872-889,1017-1033` and `go/internal/cli/ec2_destroy.go:662-702`. Consequence: each placement attempt must persist its own `current_attempt_operation` and durable `attempt_disposition` before mutating AWS, `allocate-address` must persist `eip_allocation_pending` before calling AWS, and an uncertain restart that still sees empty inventory must pause with an operation-specific cleanup command rather than launching a second paid VM or double-allocating an EIP.

- Observation: `go/internal/cli/ec2.go:232-255` runs locally without the daemon's SQLite writer, and `store/database_writer.go:731-749` refuses direct SQLite writes outside the daemon writer.
  Evidence: `go/internal/cli/ec2.go:232-255` and `go/internal/store/database_writer.go:731-749`. Consequence: `mj ec2 create` and `mj ec2 destroy` must stay completely outside SQLite; the daemon binds replacement progress and reap history to explicit `old_operation -> completed_new_operation` lineage, reconciles obsolete rows from `resources.json` and `config.toml` under `<target>.lock`, and owns tombstone GC.

- Observation: Retaining `<old_op>/resources.json` alone does not protect skipped sessions when a released IP is reused or when `CleanupStoppedTarget` runs, because `ClassifyTargetLoss` (`controller_environment.go:1434-1461`), `StillMatches` (`:1316-1321`), and `CleanupStoppedTarget` (`controller_lifecycle.go:3605-3634`, `controller_environment.go:614-640`) call refreshed `targets.BackendLocator` (which follows current machine SSH keys on `sameSSHPlace`) and probe availability or run cleanup *before* checking EC2 records.
  Evidence: `go/internal/core/state.go:5418-5431`, `go/internal/core/state_target_runtime.go:262-270`, `go/internal/controller/controller_environment.go:614-640,1316-1321,1434-1461`, and `go/internal/daemon/daemon_resume.go:484-525`. Consequence: all loss and stopped-cleanup paths must check the session's **un-refreshed recorded SSH identity file** against `<op>/resources.json` *before* refreshing SSH options, probing availability, or running container cleanup.

- Observation: Clearing `Target = nil` deletes the `session_targets` row without clearing `TargetRuntime` (`store/database_state_io.go:1327,1380-1394`), reclaimed environments retain their descriptors/workers with phase `reclaimed` (not `retired`, `store/database_environments.go:27-34,865-888`), `BeginEnvironmentRetirement` commits independently before returning (`:790-815,856-861`), and `HoldLiveSync` blocks (`sessionruntime/session_manager_handle.go:128-132`).
  Evidence: Citations above. Consequence: fencing must select only non-reclaimed environments and sessions with non-nil `Target`, acquire sync exclusion via `TryExclusive` (`daemon/daemon_lifecycle.go:723-727`) to defer on busy background leases, and execute environment reclamation + session updates + candidate/notice persistence inside one single-writer `tx`-scoped transaction without calling public `BeginEnvironmentRetirement`.

- Observation: `TurnReviewHost.ChildEnded` only queues an event without acknowledgment (`reviewhost/review_host_host.go:319-325`), whereas restored roles already read durable child standing, honor recorded handbacks, and settle ended reviewers on startup (`reviewhost/review_host_reviewer_child.go:338-362`, `daemon/review_host_controller_environment.go:185-206`, `sessionruntime/session_manager_actor.go:190-209`). Meanwhile, the sub-agent reconciler (`daemon/server_runtime_api.go:2303-2313,2596-2656,2861`) treats both `Error` and `Lost` as terminal (`core/subagent_status.go:178-186`) and checks finish identity including state (`:93-108`, `core/state_handback_machine.go:374-383`).
  Evidence: Citations above. Consequence: no separate `ended_reviewers_json` outbox is needed — durable `Lost` + normal transition notification + `TurnReviewHost`'s existing restored-standing recovery settles dead reviewers cleanly (paired with explicit orphaned-review settlement when the initiating *parent* died while reviewers live elsewhere). For non-reviewer children, pending auto-resume suppression must be revalidated inside the SQLite writer transaction before enqueuing a finish report (`store/database_delegation.go:664-690`).

- Observation: Existing `mj ec2` files are `ec2.go`, `ec2_aws.go`, `ec2_bootstrap.go`, `ec2_create.go`, `ec2_destroy.go` (`list` at `:229`, `tune` at `:865`, directory deletion at `:396-430,774-781`), and `ec2_record.go` (custom `UnmarshalJSON` at `:118-150`, `ec2SaveAttempt` cleanup sweep at `:263-296`). Actual AWS tags are `mj:managed-by` and `mj:operation` (`ec2_aws.go:326-342`), Podman ignores `--mbx-remote*` (`ec2_create.go:181-185`), an explicit `--subnet` pins one AZ (`:100-102`), CLI `ec2_create.go:1113-1146` runs worker prestage best-effort after unlocking, and `core.RunWithInputContext` does not exist (cancellation uses `core.CancellableProcessExecutor`).
  Evidence: Citations above. Consequence: our plan uses `mj:operation`, keeps `list`/`tune` and post-unlock best-effort worker prestage consistent with CLI create, drops unused `mbx_remote` fields from Podman `LaunchSpec`, uses `core.CancellableProcessExecutor`, and preserves confirmed tombstones in both CLI destroy and `ec2SaveAttempt`.


## Decision Log

- Decision: Scope v1 strictly to minimal safe automatic replacement and explicitly leave out nine non-essential capabilities.
  Rationale: Agreed with the user (2026-12-12): (1) no pre-launching on the 2-minute IMDS warning — wait for AWS `terminated` confirmation first; (2) no automatic on-demand fallback and no long-horizon capacity retry scheduler — try the saved placement list once and stop with a notice if spot capacity is dry; (3) same AWS region only; (4) EC2 Podman hosts only (no Nitro); (5) auto-resume only standalone `Running`/`Disconnected` sessions with a verified published mirror (`PublishedMirrorAtMs != nil`) and owned checkout — leave `Stopped` sessions stopped and mark dead borrowed/parked/reviewer children `Lost`; (6) resume sessions serially (1 at a time) instead of parallel resume + custom image pre-warming; (7) no backfilling of pre-v1 hosts without a saved `LaunchSpec`, and skip sessions with host `AdditionalMount` entries (leaving them in `Error` with an actionable notice); (8) skip environment groups with an active foreground lifecycle, unresolved `session_moves`, or container-upgrade ownership; (9) no dedicated dashboard replacement UI and no tunable sliding-window thrash policy — reuse existing session states, persist failure facts, and apply a hard 2-reaps-per-hour circuit breaker.
  Date/Author: 2026-12-12, user and plan author.

- Decision: Opt into automatic replacement explicitly via `mj ec2 create --spot --auto-replace`, persisted in `<config-dir>/ec2/<operation>/resources.json` alongside Podman `LaunchSpec`, `DestroyRequested`, `EipAllocationPending`, and durable post-launch state (`PublicIP`, `Platform`, `LocalNVMe`, `HostReady`).
  Rationale: Refusing `--auto-replace` without `--spot` or with `--runtime nitro` keeps v1 unambiguous. Storing `SSHCIDR` as `nil` when auto-discovered re-discovers controller public IPv4 on replacement. `DestroyRequested = true` (persisted under `<target>.lock` before manual teardown starts) disarms auto-replace permanently even if manual destroy fails partway through. `EipAllocationPending` prevents double-allocating a non-tokenized Elastic IP after a lost reply. `PublicIP`/`Platform`/`LocalNVMe`/`HostReady` make `swapping_target` reconstructable purely from durable disk state after a daemon restart.
  Date/Author: 2026-12-12, plan author (revised after Oracle reviews).

- Decision: Require AWS-confirmed Spot interruption using only AWS-documented termination codes and strict account/request ownership checks; never trigger replacement from SSH unreachability, IMDS alone, or user-initiated shutdown.
  Rationale: `go/internal/core/ec2_records.go:1-6` notes IMDS can be spoofed by a container. Confirmation validates `aws ec2 describe-instances` (reusing `controller_environment.go:1495-1564`): `State.Name == "terminated"` with `StateReason.Code == "Server.SpotInstanceTermination"` confirms Spot interruption; `shutting-down` retries shortly; any other present `StateReason.Code` (such as `Client.UserInitiatedShutdown`) fails closed. On `InvalidInstanceID.NotFound` (or `terminated` with absent `StateReason`), confirmation verifies `sts get-caller-identity == record.Account`, queries `describe-spot-instance-requests` on exact `record.SpotRequestID` (`cli/ec2_create.go:933-945`), verifies `InstanceId == record.InstanceID` and terminal request state (`closed`/`cancelled`), and accepts only AWS-documented Spot interruption `Status.Code` values (`instance-terminated-no-capacity`, `instance-terminated-by-price`), rejecting `instance-terminated-by-user` and any missing/undocumented/mismatched status.
  Date/Author: 2026-12-12, plan author (revised after Oracle reviews).

- Decision: Persist the ordered placement queue (`placements_json`), `current_attempt_index`, `current_attempt_operation`, and `current_attempt_disposition` on `ec2_host_replacements` before mutating AWS, write an inert `preparing` record before linking/launching, and pause on uncertain empty inventory or unexpected missing linked records.
  Rationale: Eliminates both duplicate paid VMs (zonal AWS `ClientToken` + moving SSM AMI alias) and ambiguous missing attempt directories (pre-prep vs post-cleanup vs manual `destroy <op>` / `--forget-uncertain`). Advancing to the next placement happens only after a classified refusal (`ec2RefusalOf`) plus settled cleanup and disposition update. Never delete an attempt directory before updating disposition, and never silently recreate a linked attempt whose directory disappeared.
  Date/Author: 2026-12-12, plan author (revised after Oracle reviews).

- Decision: Resolve old-generation loss proof from each session's **un-refreshed recorded SSH identity file** *before* SSH refresh, availability probing, or `CleanupStoppedTarget`; preserve confirmed-terminated `<old_op>/resources.json` tombstones in CLI code and sweep them only from daemon GC once zero actionable references remain.
  Rationale: Closes the same-IP reuse and `CleanupStoppedTarget` bugs caught in the second Oracle review. Checking recorded `TargetRuntime.Connection.(TargetConnectionSsh).SSH.IdentityFile` against `<op>/resources.json` before `BackendLocator` refresh ensures a skipped `Move`, `Error`, or `Stopped`-pending-cleanup session on `<old_op>` can never issue SSH/Podman cleanup against `<new_op>` even if AWS reassigns the released Elastic IP to `<new_op>`. Keeping tombstones (`state = "cleaned_up"`, `instance_terminated = true`, private keys deleted) out of CLI `ec2_destroy` and `ec2SaveAttempt` sweeps lets daemon GC reclaim them cleanly once no non-reclaimed environment, non-nil session target, or active `session_moves` record references `<old_op>/id_ed25519`.
  Date/Author: 2026-12-12, plan author (revised after second Oracle review).

- Decision: Serialize dead-generation admission blocking with replacement claiming through one daemon owner keyed by the confirmed-dead operation identity across every runtime template on that machine, revalidate the actual loaded destination identity before dispatch, and keep a confirmed-dead configured operation blocked even when replacement is `paused` or `failed`.
  Rationale: A single check at destination validation races with `ClaimEc2HostReplacement` and with `ResumeSession`'s later `ControllerLoad` (`daemon_resume.go:531-559`), and checking only target name misses alternate runtime templates on the same machine or unblocks a dead configured host if replacement pauses or fails. Keying the block on the confirmed-dead `<old_op>` identity inside the daemon owner closes all three races structurally.
  Date/Author: 2026-12-12, plan author (revised after second Oracle review).

- Decision: Fence by non-reclaimed physical environment group in strict owner-before-descendant order inside daemon housekeeping admission using `TryExclusive` live-sync checks, committing environment reclamation (`phase = 'reclaimed'`), session updates (restricted to non-nil matching `Target`), expected-version resume candidates, and in-transaction notices in one single-writer SQLite transaction per group without calling public `BeginEnvironmentRetirement`.
  Rationale: Eliminates crash-loss of resume candidates, prevents re-fencing already-fenced `Error` rows (whose `TargetRuntime` remains non-nil after `Target = nil`), avoids `BeginEnvironmentRetirement`'s independent pre-commit, avoids blocking on `HoldLiveSync`, and prevents retiring another active lifecycle's environment.
  Date/Author: 2026-12-12, plan author (revised after second Oracle review).

- Decision: Keep the CLI completely outside SQLite, bind replacement state and reap history to `old_operation -> completed_new_operation` lineage with a unique `replacement_id` CAS, split lock-taking wrappers from locked helpers, and re-verify both old/new records and `DestroyRequested` inside `<target>.lock` on every transition.
  Rationale: `store/database_writer.go:731-749` forbids CLI writes, `ec2_create.go` takes `<target>.lock` itself, target+phase CAS has an ABA race, and reading records before acquiring the lock can publish a manually destroyed VM. Lineage-bound reap history resets automatically on fresh manual `mj ec2 create` without CLI SQLite writes, and startup attention filtering suppresses obsolete predecessors once a host has been manually recreated.
  Date/Author: 2026-12-12, plan author (revised after Oracle reviews).

- Decision: Extract shared EC2 provisioning, record, bootstrap, and cleanup core into `go/internal/controller` with one provision-to-register boundary, keeping `list`, `tune`, CLI formatting, and optional image warming in `go/internal/cli`, keeping worker prestage best-effort (consistent with CLI create), and validating BOTH `config.Machines[target]` and `config.Targets[target]` in `Ec2SwapTargetConfigLocked`.
  Rationale: Follows `AGENTS.md` (no new Go package solely for reorganization). Verifying that the specific Podman target template still exists, is enabled, and resolves to the expected machine/operation (while preserving user customizations, non-managed SSH extra args, cache overrides, and exact `UniqueConfigID` of disabled bare targets) prevents swapping an edited/redirected target and guarantees post-swap config drift never triggers destroying an already-published VM.
  Date/Author: 2026-12-12, plan author (revised after second Oracle review).

- Decision: Add an internal `fromHostReplacement` Resume origin that verifies fenced state, nil target, unchanged `updated_at`, verified owned mirror (`PublishedMirrorAtMs != nil`, no silent legacy-archive fallback), zero `AdditionalMounts`, and exact destination operation inside admission, suppresses `resumeOwnedChildren` recursion, and never clears a newly attached target after an uncertain post-start failure.
  Rationale: Ordinary `ResumeSession` can rebind workspaces, wake `ResumeWithParent` stopped children in parallel, fall back to legacy archives, or resume a session the user manually suspended. Preserving `Target` after uncertain post-start failure follows `controller_resume_session.go:1635-1669,1870-1892`.
  Date/Author: 2026-12-12, plan author (revised after Oracle reviews).

- Decision: Keep the existing sub-agent reconciler as sole owner of parent finish reports (revalidating pending-resume suppression inside the SQLite writer transaction before enqueuing) and rely on `TurnReviewHost`'s existing restored-standing recovery for dead reviewers (no `ended_reviewers_json` outbox), while explicitly settling orphaned active reviews when the initiating parent died.
  Rationale: Simpler and structurally race-free. Transactional revalidation inside `store/database_delegation.go:664-690` prevents stale `Error` snapshots from enqueuing after a child returns to `Running`, waking reconciliation on pause/fail/cancel/skip delivers timely failure reports when auto-resume stops, durable parked-finish suppression prevents duplicate reports on `Parked -> Lost`, and `TurnReviewHost`'s restored-standing path (`review_host_reviewer_child.go:338-362`) already handles reviewer child settlement across daemon restarts without a second queue.
  Date/Author: 2026-12-12, plan author (revised after second Oracle review).

- Decision: Use `core.UpgradeActivityUnlessDraining` only for short commits (never holding file/config lock waits or cloud cleanup under admission), thread `core.CancellableProcessExecutor` and cancellable locks through long work, join runners before store shutdown, separate fencing from the 2-reaps-per-hour spend cap, and halt immediately on AWS auth errors or STS account mismatch.
  Rationale: Satisfies `AGENTS.md` upgrade-handoff rules honestly: `releasing_old_eip`, `provisioning`, `cleaning_old_host`, and the outer `resuming_sessions` loop hold zero admission and cancel promptly on handoff (`context.Canceled` leaves `cleaning_old_host` resumable rather than failing it); during `resuming_sessions`, the outer loop stops between sessions on drain while at most one already-accepted individual `ResumeSession` finishes under Mjolnir's existing per-session resume admission. Fencing before checking the 2-per-hour cap leaves dead sessions cleanly recoverable even on the 3rd reap.
  Date/Author: 2026-12-12, plan author (revised after Oracle reviews).


- Decision: Extract all protocol transitions and recovery/ownership decisions into a pure Go decision machine (`go/internal/core/state_ec2_replace_machine.go`) that production calls directly, and model-check it in Milestone 0 with vendored `go/internal/modelcheck` (ported from `github.com/multigres/testkit/modelcheck` with `Acyclic` and `Reachable` extensions).
  Rationale: Follows Mjolnir's established model-checking discipline (`state_move_machine.go`, `state_worker_restart_machine.go`, `state_handback_machine.go`): production calls the exact pure functions the checker explores, so the model cannot drift from the implementation. `modelcheck`'s `Invariant`, `Recoverable` (trap-freedom using only recovery actors), and `Acyclic` (livelock-freedom) exhaustively test every interleaving of crashes, lost AWS acknowledgments, manual CLI destroys/creates, config drift, same-IP reuse, and concurrent lifecycles — paired with named mutant tests that prove each safety guard actually catches the defect it prevents. Real-daemon/fake-AWS integration tests remain mandatory in Milestones 1–5 to cover Go wiring, SQLite transactions, SSH/lock cancellation, and AWS CLI JSON parsing.
  Date/Author: 2026-12-12, user and plan author.


## Outcomes & Retrospective

All six milestones (Milestones 0 through 5) were implemented on `master` in Go:

- **Milestone 0 (`go/internal/core/state_ec2_replace_machine.go` + `_model_test.go`):** Extracted the pure replacement protocol types and decision functions (`Ec2ClaimLineageDecision`, `Ec2SpendCapDecision`, `Ec2ProvisionStepDecision`, `Ec2SwapDecision`, `Ec2FenceMemberDecision`, `Ec2ResumeOriginDecision`, `Ec2CleanupAndTombstoneDecision`, `Ec2CASAllowed`, `Ec2AdmissionAllowed`, `Ec2ShouldDeliverChildFinish`) and verified invariants, trap-freedom (`Recoverable`), livelock-freedom (`Acyclic`), and named guard mutants with vendored `go/internal/modelcheck`.
- **Milestone 1 (`go/internal/controller/ec2_*.go`, `go/internal/cli/ec2*.go`, `go/internal/core/ec2_records.go`):** Moved EC2 AWS, bootstrap, record, address, registration, swap, create, and destroy logic plus the six embedded shell assets into `go/internal/controller`; added `--auto-replace`, `LaunchSpec`, durable provisioning/EIP fields, `DestroyRequested`, cancellable target locking and subprocess execution, tombstone retention in CLI cleanup, and confirmed-terminated identity lookup.
- **Milestone 2 (`go/internal/store/database_ec2_replacements.go`, `database_delegation.go`, `go/internal/controller/ec2_spot_confirm.go`, `ec2_address.go`, `controller_environment.go`, `controller_lifecycle.go`, `controller_move_session_settle.go`):** Added compatible additive SQLite migration revision 197 (`ec2_host_replacements`, `parked_host_loss_suppressed`) with lineage CAS and `CommitEc2HostFenceGroup`, transactional delegation finish suppression and stale-version rejection, AWS-documented `ConfirmSpotInterruption`, `ReleaseEc2OperationEIPs` with `InUse` backoff and ownership checks, and un-refreshed `RecordedEc2HostForSession` loss proof across `ClassifyTargetLoss`, `StillMatches`, `CleanupStoppedTarget`, and `CleanupRetainedMoveSource`.
- **Milestone 3 (`go/internal/daemon/daemon_ec2_admission.go`, `daemon_ec2_fence.go`, `daemon_lifecycle.go`, `daemon_resume.go`, `go/internal/sessionruntime/`):** Implemented owner-serialized dead-operation admission blocking (hydrated before startup recovery from both replacement rows and pre-claim tombstones, cleared only after `ReloadController`), `TryExclusive` environment-grouped fencing with short upgrade admission and immediate orphaned-review cancellation, the `fromHostReplacement` verified-mirror Resume origin, and `SessionManagerControl.SetOnSessionUnreachable`.
- **Milestones 4 & 5 (`go/internal/daemon/daemon_ec2_replace*.go`, `daemon.go`, `daemon_process_run.go`, `go/internal/l10n/catalogs/`):** Implemented `ec2ReplacementService` with per-target debounced wakes, persisted-tombstone pre-claim fast-path, fencing spend-cap pause, EIP release, per-attempt provisioning with disposition/uncertainty guards, customization-preserving swap with background worker prestage, serial session resume, old-host cleanup and tombstone GC, single-source-of-truth `<ec2-root>/*/resources.json` startup recovery scan, `NotifySpotInterruptionHint`, and full translations in `es`, `fr`, and `pt-BR`.

Remaining follow-on scope (explicitly out of v1): live-delta-checkpoints Milestone 5 will plug its IMDSv2 host spot-interruption watcher into `RuntimeState.NotifySpotInterruptionHint` and add S3 `.mj/keep` sync/restore. Live AWS FIS smoke testing was not executed because this run had no live AWS spend authorization; all protocol, crash/recovery, same-IP, 5-EIP ceiling, handoff, and reconciliation paths are verified by automated Go tests with real daemon/store/controller machinery and fake AWS/SSH executors.


## Context and Orientation

Mjolnir is a pure-Go (`CGO_ENABLED=0`) codebase under `go/` with two main binaries: `go/cmd/mj` (CLI, TUI, and daemon `mj daemon-run`) and `go/cmd/mj-worker` (per-session worker on the session target). The daemon (`go/internal/daemon` over `go/internal/controller`) is the control plane owning the SQLite store (`go/internal/store`), session lifecycles, notices, and client APIs. Workers (`go/internal/worker`) are the data plane running each harness and relaying ordered events to the daemon.

Key existing subsystems this plan builds on:

- **EC2 managed hosts (`go/internal/cli/ec2*.go`, `go/internal/core/ec2_records.go`).** Today `mj ec2` lives in `go/internal/cli/ec2.go` (Cobra flags and dispatch), `ec2_aws.go` (`ec2Cloud` AWS CLI runner, `mj:managed-by` / `mj:operation` tags at `:326-342`, error classifiers at `:134-200,345-362`), `ec2_bootstrap.go` (cloud-init scripts), `ec2_create.go` (per-attempt placement search at `:298-381`, SSM AMI lookup at `:713-730`, SSH/key/SG/launch at `:763-945`, non-tokenized EIP allocate/associate at `:1014-1040`, `mbx` install at `:1042-1059`, `core.ConfigUpdate` registration at `:1060-1110` including `UniqueConfigID` disabled bare target at `:1096-1108`, post-unlock best-effort worker prestage/image warming at `:1113-1162`), `ec2_destroy.go` (`list` at `:229`, `destroy` at `:378-461`, `ec2CleanupRecord` at `:573-784`, `ec2RemoveConfiguration` SSH-key-guarded removal at `:834-860`, `tune` at `:865`), and `ec2_record.go` (`ec2Record` at `:22-49`, serde-compatible `UnmarshalJSON` at `:118-150`, `ec2SaveAttempt` cleanup sweep at `:263-296`, `ec2LockTarget` at `:298-318`). `go/internal/core/ec2_records.go` provides `LookupEc2HostForLocator`, matching `-i <config-dir>/ec2/<operation>/id_ed25519` to `<operation>/resources.json`. `go/internal/cli/ec2_fixture_host_test.go` and `ec2_fixture_test.go` hold the fake-AWS/fake-SSH test harness; `go/internal/cli/ec2_test.go:35-75` holds package-private unit tests.

- **Live-delta checkpoints and mirror-backed Resume.** Milestones 1–4 of `.agents/plans/live-delta-checkpoints.md` are implemented in `go/`. Active sessions publish generations to `session_mirrors` (`go/internal/store/database_session_mirrors.go`), hydrated onto `SessionRecord.PublishedMirrorAtMs` (`go/internal/store/database_state_io.go:2562-2573`). `Controller.ResumeSessionControlled` (`go/internal/controller/controller_resume_session.go`) uses `selectRestoreSource` (`controller_resume_select.go:269-395`) and `prepareMirrorCanonicalWithFields` (`controller_resume_mirror_canonical.go:80-214`, settling active turns with `ContinuationID: nil`) to restore onto the destination target. `RuntimeState.startResumeSessionInner` (`go/internal/daemon/daemon_resume.go:281-685`) owns daemon lifecycle scheduling, `CleanupStoppedTarget` routing (`:484-525`), capacity reservation (`:531-537`), fresh `ControllerLoad` (`:531-559`), workspace rebinding, and `resumeOwnedChildren`. Milestone 5 (S3 `.mj/keep` via presigned URLs and the worker IMDSv2 spot watcher) is not yet landed in Go; when it lands, `ResumeSession` will pull `.mj/keep` automatically and the spot watcher will call `NotifySpotInterruptionHint`.

- **Target-loss classification, environments, sub-agents, and reviews.** `go/internal/controller/controller_environment.go` holds `ec2InstanceGone` (`:1495-1565`, strict `describe-instances` parsing + STS account verification on `InvalidInstanceID.NotFound`), `ClassifyTargetLoss` (`:1400-1478`), `StillMatches` (`:1297-1322`), and `CleanupStoppedTarget` retirement (`controller_lifecycle.go:3605-3634`, `controller_environment.go:614-640`). Physical container environments live in `environments` and `environment_workers` (`go/internal/store/database_environments.go:27-34,681-706,790-889`, using phase `reclaimed`), and `store/worker_lifecycle.go:248-265` enforces owner-before-descendant permit acquisition. `TargetRuntimeSettings.FollowingMachine` (`go/internal/core/state_target_runtime.go:252-271`) refreshes SSH options when `sameSSHPlace` matches, so recorded `TargetRuntime.Connection.(TargetConnectionSsh).SSH.IdentityFile` (before refresh) is the immutable proof of which EC2 operation a placement belongs to. Sub-agent finishes are derived by the reconciler (`go/internal/daemon/server_runtime_api.go:2303-2313,2596-2656,2861`) and committed via `store/database_delegation.go:664-690`, using `core/subagent_status.go:93-108,178-186` and `core/state_handback_machine.go:374-399`; reviewer children (`SubagentKindReviewer`) are owned by `TurnReviewHost` (`go/internal/daemon/daemon_state.go:174-176`, `go/internal/reviewhost/review_host_reviewer_child.go:338-362`, `go/internal/daemon/review_host_controller_environment.go:185-206`).

- **Daemon actors, lifecycle admission, upgrade handoff, notices, and SQLite.** `sessionActor` (`go/internal/sessionruntime/session_manager_actor.go:1433-1520`) publishes `ViewErrorUnreachable` separately from projection-integrity failures and retires once durable state satisfies `TerminalForReconnect`. Only pollable active sessions (`Running`/`Disconnected`) run an actor (`go/internal/sessionruntime/session_manager_pollable.go:45-60`). Daemon lifecycle operations register in `RuntimeState` (`go/internal/daemon/daemon_lifecycle.go:371-435,640-727,933-989`), live-sync exclusion uses `TryExclusive` (`:723-727`), and housekeeping admission uses `core.RecoveryGate` (`go/internal/core/recovery_gate.go:616-631`). Upgrade handoff uses `core.UpgradeActivityUnlessDraining` (`go/internal/core/upgrade.go:529-530,563-572,707-740`), cancellable locks live in `go/internal/core/file_lock.go:86` and `go/internal/core/config.go:2971-3001`, subprocess cancellation uses `core.CancellableProcessExecutor`, and daemon shutdown closes resources in `go/internal/daemon/daemon_process_run.go:253-265` after startup recovery queues durable intents (`:595-670`). `pushNoticef` (`go/internal/daemon/daemon_views.go:825-890`) is an in-memory ring, `store.SessionNotice` (`go/internal/store/database_notices.go:14-84`) delivers only to live workers, and durable session failure facts live on `sessions` (`go/internal/store/database_sessions.go:1892-1949`). SQLite writes must go through the single daemon writer (`go/internal/store/database_writer.go:166-172,731-749`), and the current schema revision is 196 (`go/internal/store/database.go:35-45`, `go/internal/store/database_schema.go:5944-5985`).


## Plan of Work

The implementation proceeds through six independently verifiable milestones (Milestone 0 through Milestone 5). Milestone 0 establishes and exhaustively model-checks the pure replacement protocol decisions first (depending on Track 1 landing `go/internal/modelcheck`); Milestones 1–5 wire those exact pure functions into `controller`, `store`, `daemon`, `sessionruntime`, and `cli` with real integration tests at every boundary.

### Milestone 0: Pure replacement state machine (`go/internal/core/state_ec2_replace_machine.go`) and `modelcheck` protocol verification

The goal of this milestone is to make the replacement protocol's state transitions, lineage rules, attempt disposition, swap guards, fencing classification, resume-origin eligibility, and tombstone retention pure Go functions in `go/internal/core/state_ec2_replace_machine.go` that production calls directly — with zero duplicated branching in `store`, `controller`, or `daemon` — and to verify all safety, trap-freedom (`Recoverable`), and livelock-freedom (`Acyclic`) properties across crashes, lost AWS replies, manual CLI operations, and concurrent lifecycles using `go/internal/modelcheck`.

Place the durable enum/value types (`Ec2HostReplacementPhase`, `Ec2AttemptDisposition`, `Ec2PlacementAttempt`, `Ec2ResumeCandidate`, `Ec2HostReplacementRecord`) in `go/internal/core/state_ec2_replace_machine.go` (using primitives and `core` values only, keeping `modelcheck` strictly test-only and independent of `core`) alongside pure decision and guard functions that production calls directly:

1. `Ec2ClaimLineageDecision(prev *Ec2HostReplacementRecord, oldOp, newReplacementID, nowRFC3339 string) Ec2ClaimDecision`: refuses duplicate active, `failed`, `paused`, or `cancelled` rows on the same `oldOp` (one unified rule: `cancelled` is terminal for an `oldOp` once manually destroyed/disarmed); carries `ReapTimestamps` (`[]string` RFC3339Nano, converted through one helper) forward *only* when `prev != nil && prev.Phase == Ec2ReplacementPhaseCompleted && prev.CompletedNewOperation != nil && *prev.CompletedNewOperation == oldOp`.
2. `Ec2SpendCapDecision(reapTimestamps []string, nowRFC3339 string) (exceeded bool, updated []string)`: prunes timestamps older than 1 hour and reports `exceeded = len(recent) >= 2` (checked *after* fencing completes, *before* launching any replacement VM).
3. `Ec2ProvisionStepDecision(input Ec2ProvisionStepInput) Ec2ProvisionDecision`: pure owner of placement-queue progression, deterministically linked inert `preparing` records (cleaning only provably unlinked inert `preparing` records under lock), `launching` / `refused_cleaning` / `failed_cleaning` / `ready` attempt dispositions, `LaunchUncertain`, `EipAllocationPending`, and authoritative `InstanceID`/`EipAllocationID` recovery (pausing with an operation-specific cleanup command when inventory is still empty or a linked attempt record vanished unexpectedly), `DestroyRequested` / manual config cancellation, `AuthFailed` / STS-account-mismatch immediate pause, classified placement refusals advancing `CurrentAttemptIndex` only after settled cleanup, and deterministic post-launch failure cleanup (kept distinct from lost-reply uncertainty).
4. `Ec2SwapDecision(input Ec2SwapInput) Ec2SwapEffect`: pure owner of the strict swap guard checking *both* `config.Machines[machineID]` and `config.Targets[targetName]` plus `!DestroyRequested` and `HostReady`, returning `Ec2SwapEffectProceed`, `Ec2SwapEffectAlreadySwappedRollForward`, or `Ec2SwapEffectPauseForManualCleanup` (never auto-destroying a VM when config no longer matches either old or new — because a crash between `ConfigUpdate` and the SQLite CAS followed by user edit/delete is indistinguishable from a pre-write deletion, so pausing and naming `<completed_new_operation>` prevents ever destroying an already-published VM!).
5. `Ec2FenceMemberDecision(input Ec2FenceMemberInput) Ec2FenceDecision`: pure owner of per-group/per-member fencing triage (`SkipContestedGroup`, `DeferBusyLease`, `RetireToErrorAutoResume`, `RetireToErrorManualOnly`, `RetireToLostNotifyParent`, `RetireToLostParkedSuppressed`, `RetireToLostReviewer`), explicitly proving that nil-target or reclaimed rows are ignored on replay.
6. `Ec2ResumeOriginDecision(input Ec2ResumeOriginInput) Ec2ResumeDecision`: pure owner of `fromHostReplacement` admission checks (exact `Error` state, nil target, unchanged `ExpectedUpdatedAt`, verified `PublishedMirrorAtMs != nil`, owned checkout, zero `AdditionalMounts`, configured destination matching `CompletedNewOperation`, no silent legacy archive fallback) and post-failure target preservation (never clearing `Target` after an uncertain post-start failure).
7. `Ec2CleanupAndTombstoneDecision(input Ec2CleanupInput) Ec2CleanupDecision`: pure owner of `cleaning_old_host` outcomes (missing `<old_op>` checked before STS and treated as done; supervisor cancellation `context.Canceled`/`core.ErrOperationCancelled` stays resumable; post-swap AWS/auth failure halts cleanup, retains `<old_op>`'s active retryable cloud record, and transitions to `completed` with an actionable cleanup warning preserving `CompletedNewOperation` lineage; successful AWS cleanup retains `ReplacementTombstone` if and only if actionable references or active pre-swap reservations remain).
8. Shared pure protocol guards called by both production and the model: `Ec2CASAllowed(current, targetName, replacementID, expectedPhase)`, `Ec2AdmissionAllowed(selectedOpIdentity, ownerInstalledOpIdentity, deadOps)` (enforcing equality with owner-installed destination as well as absence from confirmed-dead ops), and `Ec2ShouldDeliverChildFinish(observedState, observedVersion, currentState, currentVersion, parkedSuppressed, pendingAutoResumeMatch)` (rejecting stale terminal snapshots even after a child resumes to `Running`).

In `go/internal/core/state_ec2_replace_machine_model_test.go`, build multi-actor `modelcheck.System` models (with finite model-only external fault/crash/CLI budgets) calling these exact pure functions across four actors (`DaemonRunner`, `CloudAWS`, `ManualCLI`, `SessionLifecycle`) covering crashes at every phase/group boundary (including the ambiguous `ConfigUpdate`-then-crash-then-user-delete history tracked as **observer history**, not passed into `Ec2SwapDecision`!), lost `RunInstances` and `allocate-address` acknowledgments, EIP `InUse` lag, same-IP reuse, failed partial `mj ec2 destroy`, exact-op destroy right after config swap *before* `cleaning_old_host`, fresh manual `mj ec2 create` same name, concurrent `Move`/`Close`/`Resume`, and post-swap config drift:

- **Invariants (`Invariant`):** `at_most_one_paid_replacement_vm`, `no_double_allocated_eip`, `never_destroy_published_vm` (checked against observer history of prior config publish), `no_stale_runner_corruption` (`Ec2CASAllowed`), `fencing_replay_preserves_candidate_version`, `no_ssh_to_new_vm_for_old_placement` (even on same-IP reuse), `no_new_admission_to_confirmed_dead_op` (`Ec2AdmissionAllowed`, including while `paused`/`failed` and on delayed pre-swap snapshots), and `no_premature_or_duplicate_child_report` (`Ec2ShouldDeliverChildFinish`).
- **Trap-freedom (`Recoverable`):** From every reachable state, using only `DaemonRunner` + `ManualCLI` (with no AWS miracles required), a clean settled state is reachable — where either replacement completed cleanly, was cancelled cleanly, or paused durably with an addressable cleanup command and every mirrored session manually resumable, with zero orphaned unaddressable VMs and zero leaked unreferenced tombstones.
- **Livelock-freedom (`Acyclic`):** Checked on internal daemon progress (`DaemonRunner` moves) after external fault/user budgets are exhausted, ensuring zero infinite retry loops.
- **Named mutants:** Test-only mutants removing each single guard (e.g., auto-cleaning on ambiguous swap refusal, rotating AZ while `LaunchUncertain`, skipping `EipAllocationPending`, dropping `attempt_disposition`, omitting `DestroyRequested` recheck after claim, omitting `replacement_id` CAS, re-fencing `Target == nil` rows, deleting tombstones while referenced or destroying `<old_op>` pre-`cleaning_old_host`, dropping stale-version check in `Ec2ShouldDeliverChildFinish`) asserting that `modelcheck` catches every mutant on its expected named property. SQLite atomicity, real lock ordering, and input collection remain integration-test obligations in Milestones 1–5.

At the end of Milestone 0, `./go/scripts/go-dev test ./internal/core -run 'TestEc2ReplaceMachine' -count=1` passes with zero invariant/recoverable/acyclic violations, non-zero move coverage across all actors, and every named mutant caught.

### Milestone 1: Extract EC2 provisioning core into `go/internal/controller`, add `--auto-replace` and Podman `LaunchSpec`, wire cancellation, and protect tombstones

The goal of this milestone is to establish one shared, cancellable EC2 provisioning and cleanup implementation in `go/internal/controller` with a single provision-to-register boundary, persist everything needed to recreate a Podman Spot host and recover across restarts, and ensure CLI operations never erase confirmed replacement tombstones.

Move the non-CLI EC2 files (`ec2_aws.go`, `ec2_bootstrap.go`, `ec2_create.go`, `ec2_record.go`, and the AWS cleanup/record-resolution core of `ec2_destroy.go`) from `go/internal/cli` into `go/internal/controller`. Keep `go/internal/cli/ec2.go` (Cobra flags, `--json` rendering, progress printing), `list`, `tune`, and optional post-unlock `daemonfeed` image warming CLI-side, calling the exported `controller` functions. Move or adapt the package-private unit tests in `go/internal/cli/ec2_test.go:35-75` beside the moved `controller` code while keeping the CLI fixture tests (`ec2_fixture_host_test.go`, `ec2_fixture_test.go`) exercising the real `mj ec2` commands.

Split lock ownership cleanly: exported outer entry points (`Ec2Create`, `Ec2Destroy`) acquire `<ec2-root>/locks/<target>.lock` via `Ec2LockTargetContext(ctx, root, target)` backed by `core.AcquireFileLockCancellable` (`go/internal/core/file_lock.go:86`), while inner `*Locked` helpers assume the caller already holds the lock so daemon replacement never self-deadlocks. Route `Ec2Cloud` AWS CLI calls, SSH waits/commands (`WaitForEC2SSH`), and `buildcache.InstallMbx` through Mjolnir's existing `core.CommandExecutor` (`core.CancellableProcessExecutor` driven by `ctx` cancellation; `core.ProcessExecutor` for ordinary CLI invocations) so daemon shutdown or upgrade handoff cancels long AWS/SSH subprocesses cleanly without introducing a duplicate subprocess wrapper.

Extend `Ec2Record` in `go/internal/controller/ec2_record.go` (updating its custom `UnmarshalJSON` at `:118-150` so older records decode identically) with backward-compatible `omitempty` fields:

- `AutoReplace bool` (`json:"auto_replace,omitempty"`)
- `DestroyRequested bool` (`json:"destroy_requested,omitempty"`) — set and saved under `<target>.lock` by manual `mj ec2 destroy` *before* calling AWS teardown, permanently disarming auto-replacement even if manual teardown fails partway through.
- `EipAllocationPending bool` (`json:"eip_allocation_pending,omitempty"`) and `EipAllocationID *string` (`json:"eip_allocation_id,omitempty"`) — `EipAllocationPending` is saved right before calling non-tokenized `allocate-address` and cleared once `EipAllocationID` and `PublicIP` are persisted, so a lost reply followed by empty tagged EIP inventory pauses cleanly instead of allocating a second Elastic IP, while a saved `EipAllocationID` or `InstanceID` is treated as authoritative even if a first inventory query returns empty.
- `ReplacementTombstone bool` (`json:"replacement_tombstone,omitempty"`) and `ReplacementJobID *string` (`json:"replacement_job_id,omitempty"`) — `ReplacementTombstone` is set on `<old_op>/resources.json` **immediately at confirmed claim under `<target>.lock`** (before swap/resume exposes `<old_op>` to manual teardown), while `ReplacementJobID` links an inert `preparing` attempt record deterministically to `(replacement_id, attempt_index)` so an unlinked crash-left `preparing` file can be safely removed under lock without blocking future creates.
- `LaunchSpec *Ec2LaunchSpec` (`json:"launch_spec,omitempty"`) — normalized Podman Spot creation inputs: `InstanceTypes []string`, `Zones []string` (optional explicit zones in `record.Region`; an explicit `Subnet` pins one AZ), `Runtime Ec2Runtime`, `CPUs uint32`, `MemoryGiB uint32`, `DiskGiB uint32`, `DiskMbps *uint32`, `DiskIops *uint32`, `ZFSCache bool`, `Subnet *string`, `SSHCIDR *string` (`nil` when auto-discovered), `SpotMaxPrice *string`, and `CreatedZone string` (populated once launch succeeds). Omit `MbxRemote` and `MbxRemoteRegion` because Podman ignores both (`ec2_create.go:181-185`).
- Durable post-launch state on `Ec2Record`: `PublicIP *string` (`json:"public_ip,omitempty"`), `Platform *string` (`json:"platform,omitempty"`), `LocalNVMe bool` (`json:"local_nvme,omitempty"`), and `HostReady bool` (`json:"host_ready,omitempty"`, saved once SSH, cloud-init rootless Podman overlay verification, EIP association, and `mbx` install succeed; worker prestage stays best-effort after unlocking, matching `cli/ec2_create.go:1113-1146` since `ResumeSession` stages the worker on demand if absent).

Protect confirmed tombstones in CLI code: update `ec2SaveAttempt` (`ec2_record.go:277-294`) and manual `ec2Destroy` (`ec2_destroy.go:422-430,774-781`) to honor `ReplacementTombstone == true` for **both `active` and `cleaned_up`** records (including explicit `mj ec2 destroy <old_op>` run immediately after swap, while paused after fencing, or after a partial cloud cleanup failure): CLI destroy may clean AWS resources and delete private keys/`known_hosts`, saving `State = Ec2RecordStateCleanedUp` only once cloud cleanup actually succeeds, and must preserve `<old_op>/resources.json` until daemon GC removes it once zero actionable references or active pre-swap reservations remain. Keep `go/internal/core/ec2_records.go` narrow: add `ConfirmedTerminated bool` on `core.Ec2InstanceRef` and recognize **both** `state == "active" && instance_terminated == true` (cleanup pending) and `state == "cleaned_up" && instance_terminated == true` records as `ConfirmedTerminated: true`. Expose `controller.LoadEc2Record(root, operation)` and `controller.LoadActiveEc2RecordForTarget(root, targetName, identityPath)` for reading the full `Ec2Record` including `LaunchSpec`, `AutoReplace`, `DestroyRequested`, and `ReplacementTombstone`.

Separate the provisioning and config-registration boundary into two locked helpers:

1. `Ec2ProvisionPlacementLocked(ctx, root, cloud, executor, opts)` — takes a caller-supplied `OperationID` (used as AWS `ClientToken` and `mj:operation` tag), verifies `sts get-caller-identity` matches `ExpectedAccount` when non-empty (instead of overwriting `Account`), excludes `ExcludeOperations` (`old_operation`, `current_attempt_operation`) from the existing-instance target collision check (`ec2_create.go:242-270`), never overwrites an existing `<op>/id_ed25519` key file, reconciles any already-created AWS instance / Spot request / tagged EIP (`mj:operation = <op>`) before calling `RunInstances` or `allocate-address`, persists `EipAllocationPending`, `PublicIP`, `Platform`, `LocalNVMe`, and `HostReady = true` to `<op>/resources.json`, and returns the saved `Ec2Record`.
2. `Ec2RegisterHostLocked` (ordinary `mj ec2 create`, rejecting existing machine/target) and `Ec2SwapTargetConfigLocked(ctx, root, configPath, targetName, expectedOldIdentity, newRecord)` (atomic replacement swap using `core.ConfigUpdateToCancellable`). `Ec2SwapTargetConfigLocked` validates **both** `config.Machines[machineID]` and `config.Targets[targetName]` (confirming the specific Podman target template still exists, is enabled, and resolves to `machineID`):
   - **Already-swapped idempotent branch:** if `config.Machines[machineID]` is `MachineSsh` with `IdentityFile == <new_op>/id_ed25519` AND `config.Targets[targetName]` is an enabled `TargetTemplateSshPodman` whose SSH identity matches `<new_op>/id_ed25519`, succeed immediately without editing.
   - **Pre-swap required branch:** otherwise require `config.Machines[machineID]` to exist as `MachineSsh` with `IdentityFile == expectedOldIdentity` AND `config.Targets[targetName]` to exist as an enabled `TargetTemplateSshPodman` resolving to `machineID` / `expectedOldIdentity`. If either is missing or redirected, return `ErrEc2SwapTargetChanged` — and the caller **pauses** (`phase = "paused"`) naming `<new_op>` and `mj ec2 destroy <new_op> --region <region>` rather than auto-destroying `<new_op>` (because a crash between `ConfigUpdate` and the SQLite CAS followed by a user deleting/repointing both machine and template produces the exact same on-disk state as a pre-write deletion, so refusing auto-cleanup on swap mismatch structurally guarantees a previously published VM can never be destroyed!).
   - **Customization-preserving update:** enumerate `config.MachineRuntimes(machineID)` (`go/internal/core/config.go:2397-2416`) *before* mutating `config.Machines[machineID]`, preserve every user customization on every runtime template (image, pull policy, CPUs, memory, environment, workspace storage, disabled membership, exact `UniqueConfigID` of disabled bare targets, non-managed SSH extra args, and custom cache overrides), and update only the managed SSH host (`PublicIP`), `IdentityFile` (`<new_op>/id_ed25519`), managed `UserKnownHostsFile` entry (`<new_op>/known_hosts`), `Platform`, and managed `/mnt/nvme/mbx` vs `/mnt/ebs/mbx` cache directory for `newRecord.LocalNVMe`.

Update `ec2Destroy` selector resolution (`ec2_destroy.go:288-303,378-395`) so `mj ec2 destroy <operation>` always targets that exact operation ID (with key-guarded config removal leaving any other active operation untouched), while `mj ec2 destroy <target>` when multiple records match `<target>` resolves the currently configured operation (matching `config.Machines[target].SSH.IdentityFile`) and prints a notice naming `mj ec2 destroy <op> --region <region>` for any unconfigured partial replacement operation. Add `--auto-replace` to `mj ec2 create` in `go/internal/cli/ec2.go`, refusing `--auto-replace` when `!spot` or `runtime != podman`.

At the end of Milestone 1, all existing CLI EC2 fixture tests pass, `--auto-replace` validation and `LaunchSpec` persistence work, `Ec2SwapTargetConfigLocked` preserves edited templates and colliding raw IDs while refusing deleted/redirected templates, and `DestroyRequested` is durably saved before manual teardown.

### Milestone 2: Compatible SQLite migration (revision 197), AWS Spot confirmation, safe EIP release, and un-refreshed recorded-identity loss proof

The goal of this milestone is to add the durable replacement table with lineage-safe CAS and attempt disposition, build strict AWS Spot confirmation and EIP release, and ensure all target-loss and stopped-cleanup paths honor un-refreshed recorded EC2 tombstones before touching SSH.

In `go/internal/store/database.go`, add `ec2HostReplacementsRevision int64 = 197` and set `schemaVersion = ec2HostReplacementsRevision`, keeping `minimum_compatible_version` unchanged (compatible additive migration). In `go/internal/store/database_schema.go`, add migration 197 in `migrateSchema` (advancing both the migration ledger and `PRAGMA user_version` in one transaction) creating:

    CREATE TABLE IF NOT EXISTS ec2_host_replacements (
        target_name TEXT PRIMARY KEY,
        replacement_id TEXT NOT NULL,
        old_operation TEXT NOT NULL,
        old_instance_id TEXT NOT NULL,
        region TEXT NOT NULL,
        account TEXT NOT NULL,
        aws_profile TEXT,
        completed_new_operation TEXT,
        current_attempt_index INTEGER NOT NULL DEFAULT 0,
        current_attempt_operation TEXT,
        current_attempt_disposition TEXT,
        phase TEXT NOT NULL,
        started_at TEXT NOT NULL,
        updated_at TEXT NOT NULL,
        placements_json TEXT NOT NULL,
        sessions_to_resume_json TEXT NOT NULL,
        resumed_sessions_json TEXT NOT NULL,
        reap_timestamps_json TEXT NOT NULL,
        last_error TEXT
    );

Scalar columns precede JSON/text payload columns (per `AGENTS.md`), and `phase` / `current_attempt_disposition` (`preparing`, `launching`, `refused_cleaning`, `failed_cleaning`, `ready`) are validated in Go rather than SQLite `CHECK` constraints. Add `go/internal/store/database_ec2_replacements.go` with daemon-writer-owned operations:

- `LoadEc2HostReplacement(targetName string)`
- `ListInFlightEc2HostReplacements()` (rows whose `phase` is not `completed`, `failed`, `paused`, or `cancelled`)
- `ListAttentionEc2HostReplacements()` (rows in `failed` or `paused`, plus `completed` rows carrying a non-empty `last_error` post-swap cleanup warning)
- `ClaimEc2HostReplacement(record Ec2HostReplacementRecord)` — atomic single-writer claim delegating to `core.Ec2ClaimLineageDecision`, refusing if `target_name` has an active in-flight row or already has a `failed`/`paused`/`cancelled` row for the same `old_operation`, and carrying `reap_timestamps_json` forward *only* when the previous row has `phase == "completed" && completed_new_operation == record.OldOperation` (lineage-bound reap history; a fresh manual `mj ec2 create` has a different operation ID and resets history cleanly with zero CLI SQLite writes).
- `UpdateEc2HostReplacementCAS(targetName, replacementID string, expectedPhase Ec2HostReplacementPhase, mutate func(*Ec2HostReplacementRecord) error)` — CAS keyed on `(target_name, replacement_id, expected_phase)` (no ABA race).
- `HasActionableReferencesToEc2Identity(identityPath string) (bool, error)` — returns `true` if any non-reclaimed `environments` row, any `sessions` row with non-nil `Target` (including `Stopped` sessions pending cleanup), or any unresolved `session_moves` row (`SourceTarget` / `RecoverySession`) records `identityPath` in its un-refreshed `TargetRuntime`. Excludes reclaimed ledger rows and nil-target presentation snapshots so tombstones do not linger forever.

In `go/internal/controller/ec2_spot_confirm.go`, implement `ConfirmSpotInterruption(ctx context.Context, record *Ec2Record, cloud *Ec2Cloud) (SpotInterruptionVerdict, error)` and `IsEc2AuthError(err error) (string, bool)` (`ExpiredToken`, `ExpiredTokenException`, `AuthFailure`, `AccessDenied`, `AccessDeniedException`, `UnauthorizedOperation`). `ConfirmSpotInterruption`:

1. Queries `aws ec2 describe-instances --instance-ids <record.InstanceID>` reusing `controller_environment.go:1495-1564`'s strict single-instance response validation (verifying `InstanceId == record.InstanceID` and `State.Name`).
2. Auth error -> `SpotInterruptionVerdictAuthFailed`; `pending`/`running`/`stopping`/`stopped` -> `NotTerminated`; `shutting-down` -> `ShuttingDown`.
3. `terminated`: if `StateReason.Code == "Server.SpotInstanceTermination"` -> `ConfirmedSpot`; if `StateReason.Code` is present and anything else (e.g., `Client.UserInitiatedShutdown`) -> `UserOrOtherTermination`.
4. On `InvalidInstanceID.NotFound` (or `terminated` with absent `StateReason`): verify `sts get-caller-identity == record.Account` (mismatch -> `AuthFailed`), require non-empty `record.SpotRequestID`, query `aws ec2 describe-spot-instance-requests --spot-instance-request-ids <id>`, require exactly one matching request whose `InstanceId == record.InstanceID` and whose `State` is `closed` or `cancelled`, and accept **only** AWS-documented Spot interruption `Status.Code` values (`"instance-terminated-no-capacity"` or `"instance-terminated-by-price"`). Return `UserOrOtherTermination` for `"instance-terminated-by-user"` or any missing/undocumented/mismatched status.

In `go/internal/controller/ec2_destroy.go`, extract `ReleaseEc2OperationEIPs(ctx context.Context, cloud *Ec2Cloud, operation, expectedInstanceID string) error`. Query `describe-addresses` filtered by `mj:managed-by` and `mj:operation = operation`. For each matching allocation, verify that any `AssociationId` belongs to `expectedInstanceID` (refuse immediately if associated with an unrelated instance!), disassociate if associated, call `release-address`, and on `InvalidIPAddress.InUse` wait with cancellable backoff and **re-describe/refresh allocation ownership** before retrying. Treat confirmed absence (`InvalidAllocationID.NotFound` or empty filtered describe) as already released.

**Fix un-refreshed recorded-identity loss proof across existing loss & cleanup paths:** Add one shared helper `RecordedEc2HostForSession(session *core.SessionRecord, recordsRoot string) (core.Ec2InstanceRef, bool)` in `go/internal/controller/controller_environment.go` that inspects `session.TargetRuntime.Connection.(core.TargetConnectionSsh).SSH.IdentityFile` directly (before `targets.BackendLocator` / `FollowingMachine` refresh!) and calls `core.LookupEc2HostForIdentity(identityFile, recordsRoot)`. Wire this single helper into three places *before* any SSH availability probe, SSH refresh, or remote container cleanup:

1. `ClassifyTargetLoss` (`controller_environment.go:1427-1465`): if `RecordedEc2HostForSession` finds an `Ec2InstanceRef` with `ConfirmedTerminated == true` (tombstone!), immediately return `TargetLossClassificationLost` without calling refreshed `BackendLocator` or SSH availability! Otherwise if it finds an active `Ec2InstanceRef` whose host no longer matches the configured machine's SSH identity (for example same IP reused on `<new_op>`!), check `ec2InstanceGone` directly against that recorded `Ec2InstanceRef` instead of probing SSH on `<new_op>`.
2. `ConfirmedTargetLoss.StillMatches` (`controller_environment.go:1305-1322`): match via `RecordedEc2HostForSession` (immutable recorded identity) rather than refreshed `targets.BackendLocator`, so a same-IP replacement never makes `StillMatches` look up `<new_op>`.
3. `CleanupStoppedTarget` (`controller_lifecycle.go:3605-3634`, `controller_environment.go:614-640`) and retained Move source/worker cleanup: before issuing SSH container teardown, check `RecordedEc2HostForSession`; if `ConfirmedTerminated == true` (or `ec2InstanceGone` confirms the recorded old instance is terminated), settle the stopped environment locally (`reclaimed`, `Target = nil`, keeping `SessionStateStopped`) without ever touching SSH on `<new_op>`!

At the end of Milestone 2, store migration tests confirm rev 196 -> 197 compatibility and lineage CAS, controller tests prove every `ConfirmSpotInterruption` branch and EIP `InUse`/stale-association handling, and an instrumented same-IP test proves `ClassifyTargetLoss`, `StillMatches`, and `CleanupStoppedTarget` settle a skipped `Move`/`Error`/`Stopped`-pending-cleanup session locally without making *any* SSH call to the reachable replacement VM sharing the same IP.

### Milestone 3: Owner-serialized dead-generation admission blocking, environment-grouped single-writer fencing, and reconciler/review settlement

The goal of this milestone is to make it structurally impossible for new admissions to slip onto a confirmed-dead operation, for fencing to retire another lifecycle's environment or re-fence its own committed candidates on crash replay, or for sub-agent/review settlement to emit premature or duplicate notices.

1. **Owner-serialized dead-operation admission blocking (`go/internal/daemon/daemon_owner.go`, `daemon_create.go`, `daemon_resume.go`, `daemon_session_move.go`):**
   - Track a daemon-owner-protected set `deadConfiguredEc2Operations map[string]deadEc2OperationInfo` (keyed by canonical `<ec2-root>/<old_op>/id_ed25519` path, hydrated at daemon startup **before** `recoverMoves` / `recoverRestarts` / `recoverCreates` run in `daemon_process_run.go:595-670`, while replacement cloud runners start only after recovery queues; a blocked recovered create fails *that create* with a durable notice rather than aborting daemon startup at `daemon_create.go:1531-1540`). Also track an in-memory `preSwapAdmissions map[string]int` reservation counter under `withOwner` (always performing SQLite/file waits outside the closure per `daemon_owner.go:25-40`, `store/database_writer.go:166-172`) so in-flight admissions that started just before claim or hold an older pre-swap controller snapshot are covered until they finish or roll back, and tombstone GC never sweeps `<old_op>` while any reservation is non-zero (even when a pre-admitted create still has `Target == nil`).
   - Because the block is keyed by **configured operation identity**, it blocks **every** runtime template on that machine (including alternate templates, child spawns, and queued creates) AND keeps a confirmed-dead configured host blocked even if replacement enters `paused` or `failed`. Remove `<old_op>` from `deadConfiguredEc2Operations` **only after `r.ReloadController(ctx)` completes** following swap (never before!), and enforce `core.Ec2AdmissionAllowed` at both destination validation and publication/dispatch (requiring equality between the selected operation identity and the current owner-installed destination identity so a caller holding a delayed pre-swap controller snapshot cannot slip through after swap!).

2. **Environment-grouped single-writer fencing (`go/internal/daemon/daemon_ec2_replace.go`, `go/internal/store/database_ec2_replacements.go`):**
   - Select only **actionable, non-reclaimed** environments (`environments.phase != 'reclaimed'`) and sessions with **non-nil `Target`** whose un-refreshed recorded `TargetRuntime` SSH identity equals `<old_op>/id_ed25519`. (Handle any orphaned non-nil-target session without an environment row as its own single-session group; never re-select already-fenced `Error`/`Lost` rows with `Target == nil` even though their `TargetRuntime` column remains populated!)
   - Group sessions by physical `environment.ID` (sorted deterministically by `OwnerSessionID`, then `environment.ID`).
   - For each group:
     - Acquire daemon housekeeping admission (`daemon_lifecycle.go:699-727`, `core/recovery_gate.go:616-631`) and `store.WorkerPermitAcquire` in strict **owner-before-descendant** order (`store/worker_lifecycle.go:248-265`), **outside** short upgrade admission.
     - Acquire each member's live-sync exclusion via non-blocking **`TryExclusive`** (`daemon/daemon_lifecycle.go:723-727`, NOT blocking `HoldLiveSync`). If any member is held solely by a transient background lease (live sync, project memory), release permits and defer this group for a short recheck (bounded backoff) rather than permanently skipping it.
     - Revalidate under ownership: no member attached (`sessionManager` / `LossAffectedWorkers`), no member with an accepted foreground lifecycle in `RuntimeState` (`daemon_lifecycle.go:371-435,951-989`), no **unresolved** `MoveOperation` (`!op.IsResolved()`), no `containerUpgradeOwnsTargetWith`, no active create/restart/close intent, and no member in `{provisioning, startup-cleanup, checkpointing, closing, destroying}` or `Stopped` with pending cleanup. If any member is contested by a foreground lifecycle, unresolved Move, or pending-cleanup `Stopped` placement, release permits without modifying the environment, skip the entire group cleanly, and record a notice naming the skipped sessions (they remain protected by `<old_op>`'s tombstone!).
     - Acquire short `core.UpgradeActivityUnlessDraining("ec2 spot host fencing")` (never holding file/config locks across admission or writer callbacks!) and call **`store.CommitEc2HostFenceGroup(input)`** — one single-writer SQLite transaction (never calling public `BeginEnvironmentRetirement` or nested `submitDatabaseWrite`!) that rechecks environment non-reclaimed status, **current environment binding and exact worker/lease set against the admitted group** (`store/database_environments.go:605-623,681-705,790-815`), session `Target != nil`, recorded identity, `updated_at` versions, and `replacement_id` inside the transaction, and atomically:
       1. Marks the environment `phase = 'reclaimed'` (`store/database_environments.go:27-34,865-888`), clears environment reports (`:883-888`) and stale `worker_restarts` intents for members on `<old_op>`, runs `settleRecipientKeep` / `replaceTargets` (`store/database_sessions.go:1892-1949`), and deletes the group's `session_targets` rows (`Target = nil`).
       2. For each borrowed child (`core.IsBorrowed(target)`), `Parked` child (`State == SessionStateParked`), or reviewer child (`subagent.Kind == core.SubagentKindReviewer`): sets `State = core.SessionStateLost`, persists localized failure facts (`LastError` + failure words). If prior state was `Parked`, sets a durable `parked_host_loss_suppressed` marker on its `subagent_sessions` record so the reconciler never emits a duplicate second finish report.
       3. For each standalone owned session (`State` in `Running`/`Disconnected`/`Error` with owned checkout, `controller_resume_select.go:718-728`):
          - If `!session.HasRecoveryCopy()`: sets `State = core.SessionStateLost` and persists localized failure facts.
          - If `session.HasRecoveryCopy()`: sets `State = core.SessionStateError` and persists localized failure facts. If prior state was `Running` or `Disconnected`, `session.PublishedMirrorAtMs != nil`, and `len(session.AdditionalMounts) == 0`, appends `Ec2ResumeCandidate{SessionID, ExpectedUpdatedAt: newUpdatedAt}` to `ec2_host_replacements.sessions_to_resume_json` (deduplicated by `SessionID`). If `len(session.AdditionalMounts) > 0`, omits it from `sessions_to_resume_json` and inserts an in-transaction `store.SessionNotice` (`store/database_notices.go:39-67`) plus session failure words stating that automatic resume was skipped because host bind mounts do not carry over to a new EC2 VM and that manual Podman Resume requires passing explicit replacement mounts or clearing mounts.
     - Release upgrade admission and permits, reload controller (`r.ReloadController(ctx)` outside locks), notify `r.reviewHost` via existing `runtimeOwner` transition callbacks for dead reviewer children, and **for any fenced parent session that had an active turn/push review whose reviewer children live on *another* host**, cancel that orphaned review directly via the existing `reviewhost/review_host_dispatch.go:926-981` path (also invoked by `daemon_process_refresher.go:182-205`, so even a rapid parent resume cannot miss the refresher's terminal window!).

3. **Reconciler-owned parent settlement and `TurnReviewHost` replay:**
   - Keep the existing sub-agent reconciler (`daemon/server_runtime_api.go:2303-2313,2596-2656,2861`) as the sole owner of parent child-finish reports. Inside the writer transaction that enqueues sub-agent finish reports (`store/database_delegation.go:664-690`), call `core.Ec2ShouldDeliverChildFinish` transactionally against the child's live durable row: (a) **reject any stale terminal report whenever the child's current state/version no longer matches the observed terminal snapshot** (preventing a stale `Error` snapshot from enqueuing after the child already resumed to `Running`), (b) suppress enqueuing a terminal `Error` failure report while an active `ec2_host_replacements` row (`phase` in `fencing..resuming_sessions`) holds a matching `{SessionID, ExpectedUpdatedAt}` candidate not yet marked failed/skipped (waking the reconciler on failure, skip, pause, fail, or cancel), and (c) suppress re-emitting a finish report for a `Parked -> Lost` child marked `parked_host_loss_suppressed`.
   - For `SubagentKindReviewer` children: no second outbox table/column is needed. Durable `Lost` + normal `runtimeOwner` transition notification settles live `TurnReviewHost` groups, and across daemon restarts `TurnReviewHost`'s existing restored-standing recovery (`reviewhost/review_host_reviewer_child.go:338-362`, `daemon/review_host_controller_environment.go:185-206`) reads durable `Lost` standing, honors recorded handbacks, and settles ended reviewers automatically.

At the end of Milestone 3, tests with a real daemon writer, `RecoveryGate`, reconciler, and `TurnReviewHost` prove: crash after group 1 does not re-fence group 1 or mutate its candidate `UpdatedAt`; contested Move/Close/Resume groups are skipped cleanly before retirement; barrier-synchronized concurrent admissions targeting any runtime on the dead host are blocked (including when paused/failed); no premature or duplicate parent finish reports are emitted; and both dead reviewer children and orphaned reviews of dead parents settle across restarts.

### Milestone 4: Resumable `ec2ReplacementService`, per-attempt placement recovery, customization-preserving swap, `fromHostReplacement` serial resume, and daemon tombstone GC

The goal of this milestone is to build the single per-host daemon state machine in `go/internal/daemon/daemon_ec2_replace.go`, owned by `RuntimeState`, hydrating `deadConfiguredEc2Operations` **before** startup intent recoveries (`daemon_process_run.go:595-670`), starting cloud runners after recovery queues, and stopping/joining via `wg.Wait()` before store shutdown (`:253-265`).

The service runs at most one active goroutine per `targetName`, holds **no** upgrade admission across its background loop or across `releasing_old_eip`, `provisioning`, `resuming_sessions`, and `cleaning_old_host`, acquires file/config locks **outside** short upgrade admission (cancelling on context cancel or upgrade drain, `core/upgrade.go:529-530`), treats **both `context.Canceled` and `core.ErrOperationCancelled`** (`core/targets.go:2452-2464,2532-2559`) as supervisor cancellation, and re-reads `config.Machines[targetName]`, `config.Targets[targetName]`, `<old_op>/resources.json` (pre-swap), `<attempt_op>/resources.json`, and `replacement_id` **inside** `Ec2LockTargetContext` on every transition.

State machine execution:

1. **Detection, confirmation, and serialized claim:**
   - Woken for `targetName` (either by an unreachable session / M5 spot hint, OR by startup recovery finding a configured `--auto-replace` Podman Spot `<op>/resources.json` that already has `InstanceTerminated == true && ReplacementTombstone == true && !DestroyRequested` with no `ec2_host_replacements` row for `<op>` yet):
   - Check `ec2_host_replacements` via `core.Ec2ClaimLineageDecision`: skip if an active runner owns `targetName` or if an existing row for the currently configured `old_operation` is already `failed`, `paused`, or `cancelled` (one unified eligibility rule).
   - Under a short `Ec2LockTargetContext`, load `config.Machines[targetName]` and `controller.LoadActiveEc2RecordForTarget`. Exit if not `Spot && AutoReplace && !DestroyRequested && LaunchSpec != nil && LaunchSpec.Runtime == Ec2RuntimePodman && State == Ec2RecordStateActive`, or if `config.Targets[targetName]` is no longer an enabled Podman target on that machine.
   - **Persisted Spot confirmation fast-path (closes pre-claim crash window):** If `oldRecord.InstanceTerminated && oldRecord.ReplacementTombstone` is ALREADY `true` on disk (written after an earlier AWS `ConfirmedSpot` before a crash prior to `ClaimEc2HostReplacement`), consume that persisted confirmation directly — retaining all eligibility, config, and `!DestroyRequested` guards above without requiring a live disconnect or a second AWS `describe-instances` call — and proceed straight to building `placements_json`, marking `<old_op>/id_ed25519` dead in `deadConfiguredEc2Operations`, and calling `store.ClaimEc2HostReplacement` with `phase = "fencing"`.
   - **Fresh detection path (not yet persisted):** Verify at least one session on `<old_op>` is disconnected/unreachable (or a spot hint arrived) and zero sessions on `<old_op>` are actively connected. Release `<target>.lock` before calling AWS `ConfirmSpotInterruption`.
   - On `NotTerminated`: return. On `ShuttingDown`: schedule one recheck in 15s while unreachable. On `UserOrOtherTermination`: emit localized notice and suppress duplicate wakes for this `old_operation`. On `AuthFailed`: emit localized notice naming `target`, `region`, `aws_profile`, and error code, and stop retrying for this `old_operation`.
   - On `ConfirmedSpot`: re-acquire `Ec2LockTargetContext` and re-verify `config.Machines[targetName]` still points to `<old_op>` with `AutoReplace && !DestroyRequested`, and `config.Targets[targetName]` is still an enabled Podman target on that machine. Build the deterministic same-region ordered placement queue `placements_json` from `LaunchSpec` (if `Subnet != nil`, keep that single AZ and rotate `InstanceTypes`; otherwise put `CreatedZone` last among the region's zones). Immediately persist **`oldRecord.InstanceTerminated = true` AND `oldRecord.ReplacementTombstone = true`** to `<old_op>/resources.json` under `<target>.lock` **BEFORE** calling `store.ClaimEc2HostReplacement` (so a crash between file write and SQLite claim recovers cleanly via the persisted-confirmation path above!). Then generate a fresh 32-hex `replacement_id`, mark `<old_op>/id_ed25519` dead in the daemon owner's `deadConfiguredEc2Operations`, and call `store.ClaimEc2HostReplacement` with `phase = "fencing"`.
2. **`fencing`:**
   - Idempotently re-ensure `oldRecord.InstanceTerminated = true` and `oldRecord.ReplacementTombstone = true` under `<target>.lock` if `<old_op>/resources.json` exists and either flag is unset (defense in depth on recovery).
   - Run Milestone 3's environment-grouped fencing (retrying deferred background-lease groups briefly; skipping contested foreground-lifecycle/Move groups cleanly).
   - **Spend-cap check happens *after* fencing, *before* launching any new VM:** call `core.Ec2SpendCapDecision(row.ReapTimestamps, now)`. If `exceeded` (`>= 2` within the last 1 hour), CAS advance to `phase = "paused"` with localized `last_error` explaining the 2-per-hour limit and naming `mj ec2 destroy <target>` to clean up the dead host's EIP, security group, key pair, and config together (all dead sessions are already fenced cleanly to `Error`/`Lost` and ready for manual Resume elsewhere; `<old_op>` remains blocked for new admissions), wake the sub-agent reconciler (lifting pending-resume suppression!), emit a localized notice, and exit. Otherwise update `reap_timestamps_json` and CAS advance to `phase = "releasing_old_eip"`.
3. **`releasing_old_eip` (no upgrade admission):**
   - Under `Ec2LockTargetContext`, verify `<old_op>/resources.json` is still configured and `!DestroyRequested` (if manually destroyed/disarmed, CAS `cancelled`, wake reconciler, and exit). Verify `sts get-caller-identity == row.Account` (`AuthFailed`/mismatch -> `paused`).
   - Call `controller.ReleaseEc2OperationEIPs(ctx, cloud, row.OldOperation, row.OldInstanceID)`. On `context.Canceled` or `core.ErrOperationCancelled`, exit cleanly without failing the row. On `AuthFailed`, CAS `paused` + wake reconciler; on fatal AWS error, CAS `failed` + wake reconciler. Otherwise CAS advance to `phase = "provisioning"`.
4. **`provisioning` (no upgrade admission; cancellable on handoff):**
   - Verify `sts get-caller-identity == row.Account` before each attempt (`AuthFailed`/mismatch -> `paused` + wake reconciler).
   - Loop over `placements[row.CurrentAttemptIndex:]`, calling `core.Ec2ProvisionStepDecision` for every step transition:
     - Under `Ec2LockTargetContext`, re-verify `config.Machines[targetName]` still points to `<old_op>/id_ed25519`, `config.Targets[targetName]` is intact, and `oldRecord` still has `AutoReplace && !DestroyRequested`. If disarmed or destroyed, clean up any never-published attempt resources, CAS `cancelled`, wake reconciler, and exit!
     - **Durable attempt disposition protocol (closes missing-directory and orphan-`preparing` ambiguity):**
       - If `row.CurrentAttemptOperation == nil`: under `<target>.lock`, sweep only provably unlinked inert `preparing` records stamped with `ReplacementJobID == row.ReplacementID + ":" + strconv.Itoa(row.CurrentAttemptIndex)` left by a crash between file creation and row CAS; then generate a fresh 32-hex operation ID, write an inert `preparing` `<attempt_op>/resources.json` carrying `ReplacementJobID`, and CAS-persist `current_attempt_operation = attempt_op` and `current_attempt_disposition = "preparing"` before mutating AWS.
       - If `row.CurrentAttemptOperation != nil`: inspect `row.CurrentAttemptDisposition` and `<attempt_op>/resources.json` under `<target>.lock`:
         - If `disposition == "refused_cleaning"`: finish idempotent cleanup of `<attempt_op>`, then CAS increment `current_attempt_index` and clear `current_attempt_operation = nil`, `current_attempt_disposition = nil`, and continue loop!
         - If `disposition == "failed_cleaning"`: finish idempotent cleanup of `<attempt_op>`, then CAS `phase = "failed"`, wake reconciler, and exit!
         - If `<attempt_op>/resources.json` is missing while `disposition` is `"preparing"` or `"launching"` (for example the user ran `mj ec2 destroy <attempt_op>` or `--forget-uncertain`), treat as manually interrupted/uncertain: CAS `phase = "paused"` with actionable notice, wake reconciler, and exit — NEVER silently recreate it!
         - If `<attempt_op>/resources.json` has `DestroyRequested == true`: finish cleanup if needed, CAS `cancelled`, wake reconciler, and exit!
     - Set `current_attempt_disposition = "launching"` via CAS before calling `Ec2ProvisionPlacementLocked` (which sets `LaunchUncertain = true` before `RunInstances` and `EipAllocationPending = true` before `allocate-address`, persisting `EipAllocationID` alongside `PublicIP` when clearing `EipAllocationPending`):
       - On restart recovery with `LaunchUncertain == true` or `EipAllocationPending == true`: treat an already-persisted `InstanceID` or `EipAllocationID` as authoritative even if a first inventory query returns empty; otherwise reconcile *only* `current_attempt_operation` via Spot request + `client-token` + `mj:operation` tags (for instance) or `mj:operation` tags (for EIP). If the expected instance or pending EIP is still empty, **pause immediately** (`phase = "paused"`) naming `current_attempt_operation`, `account`, `region`, and `mj ec2 destroy <current_attempt_operation> --region <region>` — never rotate AZs or double-allocate an EIP while uncertain!
       - On `context.Canceled` or `core.ErrOperationCancelled`: return cleanly without modifying disposition/phase so the next daemon resumes this exact `current_attempt_operation`.
       - On classified placement refusal (`ec2RefusalOf`) with no instance launched: CAS `current_attempt_disposition = "refused_cleaning"` *before* deleting `<attempt_op>`'s pre-launch SG/keypair/directory, complete cleanup, then CAS increment `current_attempt_index` and clear `current_attempt_operation` / `current_attempt_disposition`!
       - On `AuthFailed` or generic lost/ambiguous cloud reply during launch/EIP allocation: CAS `phase = "paused"`, retain partial resources with exact cleanup command, wake reconciler, and exit.
       - On deterministic post-launch failure (SSH/cloud-init/Podman/`mbx`/EIP association failure on a confirmed instance, distinct from lost replies): CAS `current_attempt_disposition = "failed_cleaning"` *before* cleaning up `<attempt_op>` (terminating the broken VM and freeing its EIP/SG/keypair/directory), then CAS `phase = "failed"`, wake reconciler, and exit!
       - On success (`HostReady == true` saved on `<attempt_op>/resources.json` with `AutoReplace = true` and `LaunchSpec.CreatedZone = placement.Zone`): CAS `completed_new_operation = current_attempt_operation`, `current_attempt_disposition = "ready"`, `phase = "swapping_target"`, and break.
   - If the placement queue exhausts all placements without capacity: CAS `phase = "failed"`, emit localized notice naming `<target>` and `<region>`, wake reconciler, and exit.
5. **`swapping_target`:**
   - Acquire `Ec2LockTargetContext` **outside** upgrade admission (cancelling on context cancel or upgrade drain). Inside `<target>.lock`:
     - Load `<completed_new_operation>/resources.json` *inside* the lock (checking existence, `!DestroyRequested`, `!InstanceTerminated`, `HostReady == true`) and, when config is still on `<old_op>`, also load `<old_op>/resources.json` (`!DestroyRequested`).
     - Delegate to `core.Ec2SwapDecision` (splitting `OldDestroyRequested` from `NewRecordMissingOrDestroyed`):
       - If config is still on `<old_op>` and `<completed_new_operation>` is already missing/destroyed (`NewRecordMissingOrDestroyed == true`, meaning no live replacement VM remains) -> CAS `cancelled`, wake reconciler, and exit!
       - If config is still on `<old_op>` and `<old_op>` has `OldDestroyRequested == true` while `<completed_new_operation>` is still live (`!NewRecordMissingOrDestroyed`) -> CAS **`paused`** naming `<completed_new_operation>`, `account`, `region`, and `mj ec2 destroy <completed_new_operation> --region <region>`, wake reconciler, and exit (never silently abandoning a billable ready VM and never auto-destroying a VM that may have been published before a crash and manual rollback!).
       - If config is ALREADY on `<completed_new_operation>` (crash replay after swap!) and `<completed_new_operation>` has `DestroyRequested` or `!HostReady` -> CAS `paused` (naming `mj ec2 destroy <completed_new_operation> --region <region>`), wake reconciler, and exit (`<old_op>`'s `DestroyRequested` is ignored once `<new_op>` is installed!).
       - If config matches neither old nor new (ambiguous between pre-write user delete/repoint and post-publish crash + user delete/repoint) -> CAS `paused` naming `<completed_new_operation>`, `account`, `region`, and `mj ec2 destroy <completed_new_operation> --region <region>`, wake reconciler, and exit — **never auto-destroying `<completed_new_operation>` on swap mismatch!**
     - On `Ec2SwapEffectProceed`, acquire short `core.UpgradeActivityUnlessDraining("ec2 spot target swap")` **only** around `controller.Ec2SwapTargetConfigLocked` (releasing admission immediately on return; zero cloud cleanup under admission!). If `Ec2SwapTargetConfigLocked` returns `ErrEc2SwapTargetChanged`, pause as above without destroying `<completed_new_operation>`.
   - Release `<target>.lock`, call **`r.ReloadController(ctx)` FIRST**, and **only after `ReloadController` succeeds** remove `<old_op>` from `deadConfiguredEc2Operations` (updating the daemon owner's installed destination identity to `<new_op>` so no caller holding a delayed pre-swap controller snapshot can slip through!), kick off best-effort worker prestage in the background (matching CLI create), and CAS advance to `phase = "resuming_sessions"`.
6. **`resuming_sessions` (no outer upgrade admission; serial 1-at-a-time via `fromHostReplacement`):**
   - Add an internal `fromHostReplacement` origin to `startResumeSessionInner` (`go/internal/daemon/daemon_resume.go`) with join key `host-replacement:<replacement_id>`. Inside lifecycle admission (before workspace rebind or provisioning, and revalidated against the freshly loaded `Controller` snapshot at `:531-559`) delegate eligibility to `core.Ec2ResumeOriginDecision`:
     - Require `State == SessionStateError`, `Target == nil`, `UpdatedAt == candidate.ExpectedUpdatedAt`, `PublishedMirrorAtMs != nil`, owned checkout, and `len(AdditionalMounts) == 0`.
     - Require `config.Machines[machineID]` and `config.Targets[targetName]` to still exist, be enabled, and resolve to `row.CompletedNewOperation/id_ed25519`.
     - Require verified mirror source (no silent legacy-archive fallback if mirror verification fails).
     - Suppress `resumeOwnedChildren` recursion so `ResumeWithParent` stopped children are not woken in parallel.
     - Preserve any attached destination `Target` if Resume fails after provisioning/worker-start (`controller_resume_session.go:1635-1669,1870-1892`).
   - Loop serially over `row.SessionsToResume`:
     - Skip any `sessionID` already recorded in `row.ResumedSessions`.
     - Before starting each session, check `ctx.Err()` and upgrade draining (`UpgradeActivityUnlessDraining` prevents starting session $k+1$ while draining, while at most one already-accepted Resume finishes under Mjolnir's existing per-session admission). On cancel/drain, return without marking the session failed so the next daemon resumes the remainder!
     - Call `r.resumeSessionForHostReplacement(ctx, candidate, targetName, row.ReplacementID, *row.CompletedNewOperation)`.
     - Record `"resumed"`, `"skipped"`, or `"failed"` in `resumed_sessions_json` via CAS. On failure (including fallback-instance capacity refusal), persist a localized failure notice/fact only if the session is still in its fenced `Error` state (never overwriting a concurrent manual recovery!). On **both failure AND skip**, wake the sub-agent reconciler (lifting pending-resume suppression if it was a standalone child), and continue.
   - Once all candidates are settled, CAS advance to `phase = "cleaning_old_host"`.
7. **`cleaning_old_host` (no upgrade admission):**
   - Delegate every outcome to `core.Ec2CleanupAndTombstoneDecision`:
   - Under `Ec2LockTargetContext`:
     - **Check `<old_op>/resources.json` presence *before* STS:** if `<old_op>/resources.json` is already gone post-swap, treat cleanup as done (never touching `<new_op>`!) and advance directly to `completed`!
     - If `<old_op>/resources.json` already has `State == Ec2RecordStateCleanedUp` (for example user ran `mj ec2 destroy <old_op>` post-swap, which cleaned AWS/keys while preserving the tombstone JSON), skip AWS teardown and proceed directly to the tombstone GC check below!
     - Otherwise verify `sts get-caller-identity == row.Account` and run idempotent AWS cleanup of `<old_op>` (cancel spot request if open, release any leftover EIP, delete tagged SGs and key pairs), retire `host_snapshot_cache` via `controller.RetireHostSnapshotCacheForSSHIdentity`, delete `<old_op>/id_ed25519`, `<old_op>/id_ed25519.pub`, and `<old_op>/known_hosts`, and run key-guarded `ec2RemoveConfiguration` (no-op because config points to `<new_op>`).
     - **On `context.Canceled` or `core.ErrOperationCancelled`:** return cleanly leaving `phase = "cleaning_old_host"` resumable on the next daemon!
     - **On post-swap AWS or STS/auth failure:** halt all further cleanup immediately, leave `<old_op>/resources.json` intact in `State = Ec2RecordStateActive` with `InstanceTerminated = true` and `ReplacementTombstone = true` (do **NOT** mark `cleaned_up`, do **NOT** fall through to delete the retry record!), log WARN, emit localized cleanup warning naming `mj ec2 destroy <old_op> --region <region>`, and transition the row to terminal **`phase = "completed"`** with `last_error` set to the actionable cleanup warning (preserving `completed_new_operation` lineage for subsequent reaps and surfacing the warning while `<completed_new_operation>` remains installed!).
     - **On successful AWS cleanup:** check BOTH `store.HasActionableReferencesToEc2Identity(<old_op>/id_ed25519)` AND the daemon owner's `preSwapAdmissions[<old_op>/id_ed25519] > 0`. If both are false, remove `<ec2-root>/<old_op>/`; otherwise persist `<old_op>/resources.json` with `State = Ec2RecordStateCleanedUp`, `InstanceTerminated = true`, `ReplacementTombstone = true` for daemon tombstone GC to remove once skipped operations and pre-swap reservations settle.
   - CAS advance to `phase = "completed"`, run a lightweight sweep of any now-unreferenced `ReplacementTombstone` directories (only `cleaned_up` tombstones with zero actionable references and zero `preSwapAdmissions`), and emit a localized summary notice ("Replaced Spot host `<target>` (`<old_id>` → `<new_id>`) and resumed `<k>` of `<n>` sessions.").
8. **Startup recovery (`daemon_process_run.go`) — single `<ec2-root>/*/resources.json` owner for active cloud records:**
   - **Step A (before startup intent recovery at `:595-670`):** hydrate `deadConfiguredEc2Operations` from BOTH (1) persisted non-`completed` `ec2_host_replacements` rows whose `old_operation` still matches `config.Machines[targetName]`, AND (2) any configured EC2 machine whose `<op>/resources.json` already has `InstanceTerminated == true && ReplacementTombstone == true` (recovering the pre-claim crash window!) so queued `recoverCreates`/`recoverMoves`/`recoverRestarts` cannot place work onto a confirmed-dead operation; a blocked recovered create fails *that create* with a durable notice without aborting daemon startup (`daemon_create.go:1531-1540`).
   - **Step B (after `UpgradeStartupRecovery` and existing intent recoveries):**
     - Spawn `ec2ReplacementService` cloud runners and resume all rows from `ListInFlightEc2HostReplacements()`.
     - Scan `<config-dir>/ec2/*/resources.json` once as the single durable source of truth for un-claimed terminations and unconfigured active EC2 operations:
       1. For any configured `--auto-replace` Podman Spot machine whose `<op>/resources.json` has `InstanceTerminated == true && ReplacementTombstone == true && !DestroyRequested` and no `ec2_host_replacements` row for `<op>` yet: wake `ec2ReplacementService` to enter `fencing` directly from that persisted Spot confirmation (retaining all eligibility and disarm guards, with no live disconnect or second AWS confirm required!).
       2. Sweep any `State == Ec2RecordStateCleanedUp && ReplacementTombstone == true` directories with zero actionable references and zero `preSwapAdmissions`.
       3. For any active (non-`cleaned_up`) `<op>/resources.json` that is NOT currently configured on any `config.Machines[*]` AND is NOT currently owned by a live in-flight replacement row (`old_operation`, `current_attempt_operation`, or `completed_new_operation` of an `IsInFlight()` row): surface an actionable cleanup notice naming `mj ec2 destroy <op> --region <region>` (covering paused swap mismatches, disarmed ready swaps, uncertain launches, and post-swap cleanup failures even if `target_name` was later deleted, repointed, or overwritten by a new target lineage, and clearing automatically once `mj ec2 destroy <op>` finishes!).
     - Also surface non-resource-cleanup attention notices from `ListAttentionEc2HostReplacements()` whose `old_operation` still matches the currently configured operation on `target_name` (such as spend-cap pause, dry-capacity failure, or auth pause on the configured host).
   - Stop and `wg.Wait()` all `ec2ReplacementService` goroutines before store shutdown (`daemon_process_run.go:253-265`).

### Milestone 5: Event wiring, trigger scope, `l10n`, and end-to-end validation

The goal of this milestone is to connect live disconnect signals cleanly, translate all new user-facing text, and prove every crash, concurrency, same-IP, handoff, and reconciliation invariant in automated Go tests.

1. **Unreachable-actor trigger (`go/internal/sessionruntime/session_manager_actor.go`):** Around `:1484-1508`, where `sessionActor` publishes `ViewErrorUnreachable` (explicitly excluding deterministic projection-integrity/verification failures and not coupled to worker restart eligibility), invoke an optional injected callback `onSessionUnreachable func(sessionID string)` installed on `SessionManager`. In `go/internal/daemon`, wire this callback to inspect the session's recorded identity / `TargetTemplateID` and send a non-blocking wake to `ec2ReplacementService.NotifyTargetUnreachable(targetName)` (debounced to at most one AWS `describe-instances` probe every 30s per target while unreachable, resetting on reconnect, and re-evaluating any pending wake after a host runner exits). Document in logs and user docs that v1's automatic trigger requires at least one pollable active session (`Running`/`Disconnected`) on the host (`session_manager_pollable.go:45-60`); an idle host with zero active sessions is not replaced until used or until live-delta-checkpoints M5 adds host-side triggers.
2. **M5 spot-interruption hook:** Expose `(*RuntimeState).NotifySpotInterruptionHint(targetName string)` forwarding to `ec2ReplacementService.NotifySpotHint(targetName)`.
3. **Localization (`l10n`):** Run `go -C go/scripts/l10ncheck run . -update ../..` and translate every new `l10n.T`/`l10n.F`/`l10n.Msg`/`pushNoticef` entry across all catalogs in `go/internal/l10n` following `.agents/docs/translation-glossary.md`.
4. **Validation:** Run all targeted Go tests, `gofmt -l`, `go vet` for Linux/macOS/Windows, `go/scripts/sumcheck`, `golangci-lint run ./...`, and `./go/scripts/build.sh`.


## Concrete Steps

All commands run from the repository root except where `cd go` is shown. Per `AGENTS.md`, run `go test` outside the restricted sandbox because loopback TCP and Unix sockets require host networking.

Milestone 0 verification (pure decision machine + `modelcheck` invariants, `Recoverable`, `Acyclic`, and mutants):

    ./go/scripts/go-dev test ./internal/core -run 'TestEc2ReplaceMachine' -count=1

Milestone 1 verification:

    ./go/scripts/go-dev test ./internal/core ./internal/controller ./internal/cli -run 'TestEc2|TestEC2' -count=1

Milestone 2 verification:

    ./go/scripts/go-dev test ./internal/store -run 'TestSchema|TestMigration|TestEc2HostReplacement' -count=1
    ./go/scripts/go-dev test ./internal/controller -run 'TestConfirmSpotInterruption|TestIsEc2AuthError|TestReleaseEc2OperationEIPs|TestRecordedEc2Tombstone' -count=1

Milestone 3 verification:

    ./go/scripts/go-dev test ./internal/store ./internal/controller ./internal/daemon -run 'TestEc2ReplacementFencing|TestEc2ReplacementAdmissionBlock|TestEc2ReplacementParentReconciliation' -count=1

Milestone 4 verification:

    ./go/scripts/go-dev test ./internal/daemon -run 'TestEc2SpotReplacement|TestEc2Replacement' -count=1

Milestone 5 final checks:

    go -C go/scripts/l10ncheck run . -update ../..
    go -C go/scripts/l10ncheck run . ../..
    ./go/scripts/go-dev test ./internal/core ./internal/store ./internal/controller ./internal/daemon ./internal/sessionruntime ./internal/cli -run 'TestEc2|TestEC2|TestConfirmSpot|TestReleaseEc2OperationEIPs|TestRecordedEc2Tombstone|TestSchema|TestMigration' -count=1
    gofmt -l go/internal/core go/internal/store go/internal/controller go/internal/daemon go/internal/sessionruntime go/internal/cli
    ./go/scripts/go-dev vet ./internal/core ./internal/store ./internal/controller ./internal/daemon ./internal/sessionruntime ./internal/cli
    (cd go && GOOS=darwin go vet ./...)
    (cd go && GOOS=windows go vet ./...)
    (cd go && ../go/scripts/sumcheck ./...)
    (cd go && golangci-lint run ./...)
    ./go/scripts/build.sh

Verify every `-run` filter executed non-zero tests (Go prints `[no tests to run]` and still exits 0 on zero matches).

Optional live AWS validation (only when spending small Spot instance time is authorized, always in an isolated instance with session env vars cleared):

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID ./go/bin/mj --instance spot-replace-test ec2 create c8id.xlarge --zone us-east-1a,us-east-1b --cpus 2 --memory-gib 4 --spot --auto-replace --name spot-test-1
    # Launch a standalone session on spot-test-1, commit + edit so a mirror publishes,
    # inject a Spot interruption via AWS FIS (`aws:ec2:send-spot-instance-interruptions`),
    # verify replacement host appears under `spot-test-1` and session returns to running.
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID ./go/bin/mj --instance spot-replace-test ec2 destroy spot-test-1
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID ./go/bin/mj --instance spot-replace-test daemon stop


## Validation and Acceptance

Every added test protects an integration boundary or tricky condition (`AGENTS.md`, "Which tests to add") using a real daemon writer, session manager, reconciler, and `TurnReviewHost` with hand-written fake AWS/SSH executors:

1. **Migration and lineage CAS (`go/internal/store`):**
   - `TestMigration197AddsEc2HostReplacementsCompatible`: upgrades a rev-196 isolated database to rev 197, verifies `minimum_compatible_version` does not rise, verifies `ClaimEc2HostReplacement` carries `reap_timestamps` only when `prev.CompletedNewOperation == old_operation` (resetting on unrelated manual create lineage), and verifies `(target_name, replacement_id, expected_phase)` CAS rejects stale ABA updates.
2. **AWS Spot confirmation and EIP timing (`go/internal/controller`):**
   - `TestConfirmSpotInterruptionOnlyAcceptsDocumentedAwsSpotReasons`: verifies `running` (`NotTerminated`), `shutting-down` (`ShuttingDown`), `terminated` + `Client.UserInitiatedShutdown` (`UserOrOtherTermination`), `terminated` + `Server.SpotInstanceTermination` (`ConfirmedSpot`), `InvalidInstanceID.NotFound` + mismatched STS account (`AuthFailed`), `InvalidInstanceID.NotFound` + verified STS account + `describe-spot-instance-requests` exact `SpotRequestID` & `InstanceId` with `instance-terminated-no-capacity` / `instance-terminated-by-price` (`ConfirmedSpot`) vs `instance-terminated-by-user` / missing / mismatched (`UserOrOtherTermination`), and `ExpiredToken` / `AuthFailure` (`AuthFailed`).
   - `TestReleaseEc2OperationEIPsHandlesInUseBackoffAndRefusesUnrelatedAssociation`: proves stale association to another instance is refused, `InvalidIPAddress.InUse` refreshes ownership and retries with cancellable backoff until detached, and already-released allocation is idempotent.
3. **Same-IP tombstone proof across `ClassifyTargetLoss`, `StillMatches`, and `CleanupStoppedTarget` (`go/internal/controller` & `go/internal/daemon`):**
   - `TestRecordedEc2TombstoneSettlesSkippedCleanupAndMoveOnSameReusedIp`: assigns the exact released Elastic IP to a reachable `<new_op>` whose fake SSH fails the test on *any* SSH command carrying `<old_op>`'s placement. Runs deferred `CleanupStoppedTarget` on a `Stopped` session with pending target cleanup and `Resume` on a skipped mid-Move session that ended in `Error` — including after exact `mj ec2 destroy <old_op>` run **immediately after config commit before `cleaning_old_host`** — proving zero SSH calls hit `<new_op>`, `Stopped` cleanup settles locally while keeping `Stopped`, partial AWS cleanup failure with zero session references retains the active retryable record instead of deleting it, and daemon GC sweeps the tombstone only once all actionable references and `preSwapAdmissions` reservations clear.
4. **Per-attempt placement idempotency, attempt disposition, and `EipAllocationPending` (`go/internal/controller` & `go/internal/daemon`):**
   - `TestEc2ReplacementUncertainLaunchNeverCreatesDuplicatePaidVm`: 1st AZ returns `InsufficientInstanceCapacity`, 2nd AZ launches and crashes before response; on restart with empty 1st inventory and reordered AZs, replacement reconciles *only* the persisted `current_attempt_operation`, pauses cleanly with `mj ec2 destroy <op> --region <region>` instead of launching a 2nd VM, and asserts at most one paid instance across all zones.
   - `TestEc2ReplacementProvisioningCrashRecoveryAndAccountGuard`: tests restart kills after inert `preparing` file creation before row CAS (unlinked inert file cleaned safely without blocking create), after key import (existing `id_ed25519` preserved), after `EipAllocationPending` with empty inventory (pauses rather than double-allocating) vs persisted `EipAllocationID` / tagged EIP present (authoritative without double-allocating), after EIP associate, after `HostReady`, after failed-attempt cleanup before index/fail CAS (disposition prevents re-creating), after `ConfigUpdate` (rolls forward without destroying registered VM), and immediate `paused` halt when STS account changes on restart.
   - `TestEc2ReplacementReleasesOldEipBeforeAllocatingNewUnderFiveEipLimit`: fake AWS enforces a 5-EIP ceiling with 5 active hosts; replacement succeeds and cleans up `<old_op>` SG/keypair.
5. **Environment-grouped fencing replay and serialized admission blocking (`go/internal/daemon`):**
   - `TestEc2ReplacementFencingGroupReplayAndContestedLifecycles`: dead host holds mirrored `Running` standalone session, archive-only legacy session (not auto-resumed), unmirrored `Running` session, `AdditionalMount` session, `Stopped` nil-target session, `Stopped` pending-cleanup session, active borrowed child + nested reviewer child, `Parked` standalone child, mirrored standalone child, and an unresolved `session_moves` session + simultaneous Close/Move/Resume race. Kills daemon right after group 1 commits (before phase CAS), reloads, and proves: group 1 is NOT re-fenced (candidate `UpdatedAt` identical, exactly one notice, actual resume succeeds); contested Close/Move/Resume group is skipped before retirement (including exact environment lease-set recheck inside writer transaction); and `AdditionalMount` manual Podman Resume succeeds with explicit empty mounts.
   - `TestEc2ReplacementAdmissionBlockSerializedWithClaim`: inserts a barrier between destination validation and placement registration, claims and finishes fencing, then releases the barrier — covering (a) an alternate runtime template on the same machine, (b) a `paused`/`failed` replacement, (c) a daemon restart with a queued recovered create (blocked cleanly without aborting daemon startup — including a crash right between writing `InstanceTerminated`/`ReplacementTombstone` and committing `ClaimEc2HostReplacement`!), and (d) a delayed pre-swap controller snapshot released *after* swap — proving zero new placements slip onto `<old_op>`.
6. **Reconciler, `TurnReviewHost`, and `fromHostReplacement` Resume boundaries (`go/internal/daemon`):**
   - `TestEc2ReplacementParentReconciliationAndReviewHostReplay`: runs the real sub-agent reconciler and `TurnReviewHost` across daemon restart. Proves: active borrowed child produces exactly one parent failure report; `Parked -> Lost` child produces zero duplicate reports; mirrored standalone child pending auto-resume produces zero premature failure report when resumed (even if a stale `Error` snapshot raced with `Running` after resumption!) and delivers one failure report when replacement pauses/fails or child resume fails/skips; dead `SubagentKindReviewer` settles via `TurnReviewHost` restored-standing recovery across restart; and an orphaned active review whose initiating parent died on `<old_op>` while its reviewer lives elsewhere is cancelled cleanly even when the parent resumes rapidly before the refresher ticks.
   - `TestEc2ReplacementResumeOriginGuardsAndPostStartFailure`: proves `fromHostReplacement` skips a session manually suspended after fencing, does NOT wake a `Stopped` `ResumeWithParent` child, refuses silent legacy-archive fallback on mirror verification failure, preserves the newly attached `Target` when worker start acknowledgment is lost, never overwrites a concurrent manual recovery on failure notice write, and handles fallback-instance capacity overflow cleanly.
7. **Manual destroy races, swap guard, upgrade handoff, reap cap, and auth halt (`go/internal/daemon` & `go/internal/cli`):**
   - `TestEc2ReplacementManualDestroyLineageAndSwapGuard`: exercises stale wake, failed manual `mj ec2 destroy` setting `DestroyRequested = true` after claim, exact-op `mj ec2 destroy <new_op>` between provisioning and swap, `mj ec2 destroy <old_op>` post-swap (never harming `<new_op>` or its reap history), colliding raw target ID + preserved edited template customizations in `Ec2SwapTargetConfigLocked`, ambiguous swap mismatch after `ConfigUpdate` + crash + user delete/repoint of BOTH machine and template (pauses with `<new_op>` destroy instructions, NEVER destroys the VM!), post-swap STS/auth failure in `cleaning_old_host` (preserves `completed` lineage + surfaces cleanup warning matching `<new_op>` + keeps `<old_op>` active record intact), and recreate same name resetting lineage and filtering stale startup attention notices.
   - `TestEc2ReplacementUpgradeHandoffDuringProvisionLockAndResume`: proves upgrade drain cancels `provisioning`, `cleaning_old_host` (leaving it resumable, not failed — exercising actual `core.CancellableProcessExecutor` returning `core.ErrOperationCancelled`!), and contested `Ec2LockTargetContext` waits immediately, stops starting session $k+1$ while draining during `resuming_sessions` (completing cleanly after at most one already-accepted Resume), joins runners before store shutdown, and resumes remaining sessions on the next daemon.
   - `TestEc2ReplacementFencesBeforeReapCapPauseAndHaltsOnAuthError`: proves a 3rd Spot reap within 1 hour still fences `<old_op>` cleanly to `Error`/`Lost` and then pauses without launching a 3rd VM, proves `failed` and `cancelled` are terminal per `old_operation` on duplicate wakes, and proves `ExpiredToken` halts immediately without retrying.


## Idempotence and Recovery

Every phase is keyed by `(target_name, replacement_id)` and safe across daemon crash, restart, or upgrade handoff:

- **`fencing`:** Selects only non-reclaimed environments and non-nil matching targets, committing one environment group per single-writer SQLite transaction (rechecking exact environment binding and lease set, reclaiming environment, updating session state, expected-version resume candidates, and in-transaction notices). A crash after group $k$ never re-fences groups $1..k$ and finishes only remaining groups.
- **`releasing_old_eip`:** Verifies STS account and `!DestroyRequested`, verifies EIP association belongs to `old_instance_id`, refreshes ownership and retries `InvalidIPAddress.InUse` with cancellable backoff, and treats confirmed absence as already released.
- **`provisioning`:** Persists ordered placements, per-attempt `current_attempt_operation`, and `current_attempt_disposition` (with a deterministically linked `ReplacementJobID` inert `preparing` record written before linking), plus `EipAllocationPending` before `allocate-address` and authoritative `EipAllocationID` alongside `PublicIP`. Uncertain empty inventory or an unexpectedly missing linked record pauses with `mj ec2 destroy <attempt_op> --region <region>` rather than duplicating a paid VM or EIP. Never overwrites existing keys, reconciles tagged EIPs before allocating, and rolls forward immediately if `HostReady == true`.
- **`swapping_target`:** Loads `<completed_new_operation>/resources.json` inside `<target>.lock`, verifies both machine and Podman target template, preserves all user customizations, rolls forward idempotently if `<new_op>` is already installed, pauses with `<new_op>` cleanup instructions rather than auto-destroying on any swap mismatch, and clears `<old_op>` from `deadConfiguredEc2Operations` only after `ReloadController` completes.
- **`resuming_sessions`:** Serial 1-at-a-time resume via `fromHostReplacement`; restarts skip sessions recorded in `resumed_sessions_json` or modified since fencing, stops between sessions on upgrade drain, and never clears a target left live by an uncertain post-start failure.
- **`cleaning_old_host`:** Checks `<old_op>/resources.json` presence before STS, keeps phase resumable on shutdown cancellation (`context.Canceled` or `core.ErrOperationCancelled`), cleans AWS resources and private keys idempotently, preserves a `ReplacementTombstone` (set at claim time) while any actionable reference or `preSwapAdmissions` reservation remains, and on post-swap AWS/auth failure leaves `<old_op>`'s active retryable record intact while completing with a lineage-preserving cleanup warning naming `mj ec2 destroy <old_op> --region <region>`.
- **Manual escape hatches:** Every fenced mirrored session is immediately in `Error` with `Target = nil` and a ready Resume offer (even when paused on reap cap, dry spot capacity, or AWS auth failure), so the user can Resume sessions onto `localhost` or another host immediately or tear down/recreate the target with `mj ec2 destroy` / `mj ec2 create`.


## Artifacts and Notes

Phase transitions of one `ec2_host_replacements` row (keyed by `target_name`, CAS-versioned by `replacement_id`):

    [active Spot host with >=1 pollable session]
        |-- (unreachable wake or M5 spot hint -> AWS ConfirmSpotInterruption == ConfirmedSpot;
             set InstanceTerminated=true + ReplacementTombstone=true on old_op under lock) -->
    fencing                  (owner-serialized dead-op admission block; short UpgradeActivityUnlessDraining
                              per non-reclaimed env group; TryExclusive live-sync; single-writer commit of
                              reclaimed envs, Error/Lost, Target=nil, sessions_to_resume+versions, notices)
        |-- (reap_count_1h >= 2 for matching lineage) --> paused (fenced & safe; dead op stays blocked; no 3rd VM)
        |
        v
    releasing_old_eip        (no admission; verify STS account & !DestroyRequested; disassociate own EIP + release w/ InUse backoff)
        |
        v
    provisioning             (no admission; cancellable; persisted placements[] + current_attempt_operation +
                              attempt_disposition + ReplacementJobID + EipAllocationPending/EipAllocationID;
                              same region, deprioritize CreatedZone)
        |-- (uncertain empty / missing linked / auth) --> paused    (retain op, surface exact destroy command)
        |-- (all placements dry / setup failed)       --> failed    (settled cleanup first, terminal for old_op)
        |-- (manual destroy / DestroyRequested)       --> cancelled (cleanup never-published attempt, terminal for old_op)
        |
        v
    swapping_target          (lock outside admission; verify machine+Podman target & !DestroyRequested inside lock;
                              short UpgradeActivityUnlessDraining around ConfigUpdateToCancellable;
                              mismatch -> paused w/ manual destroy cmd; ReloadController FIRST, THEN clear dead-op block)
        |
        v
    resuming_sessions        (no outer admission; serial 1-by-1 fromHostReplacement Resume; stops between
                              sessions on drain; overflow/error/skip -> durable notice + wake reconciler + continue)
        |
        v
    cleaning_old_host        (no admission; check missing old_op before STS; cancel leaves resumable;
                              AWS/auth failure -> keep active retry record + completed w/ cleanup warning;
                              success -> keep cleaned_up ReplacementTombstone if refs/preSwapAdmissions remain, else rm old_op)
        |
        v
    completed                (retains completed_new_operation + reap_timestamps for matching lineage + optional cleanup warning)

New backward-compatible `omitempty` fields on `<config-dir>/ec2/<operation>/resources.json`:

    {
      "operation": "0123456789abcdef0123456789abcdef",
      "target": "spot-dev-1",
      "region": "us-east-1",
      "account": "123456789012",
      "aws_profile": "team",
      "instance_id": "i-0123456789abcdef0",
      "spot": true,
      "spot_request_id": "sir-01234567",
      "auto_replace": true,
      "destroy_requested": false,
      "eip_allocation_pending": false,
      "eip_allocation_id": "eipalloc-0123456789abcdef0",
      "replacement_tombstone": false,
      "replacement_job_id": "9f8e7d6c5b4a32109f8e7d6c5b4a3210:0",
      "public_ip": "203.0.113.42",
      "platform": "linux/amd64",
      "local_nvme": true,
      "host_ready": true,
      "launch_spec": {
        "instance_types": ["c8id.4xlarge", "c7i.4xlarge"],
        "zones": ["us-east-1a", "us-east-1b", "us-east-1c"],
        "runtime": "podman",
        "cpus": 4,
        "memory_gib": 8,
        "disk_gib": 200,
        "zfs_cache": true,
        "created_zone": "us-east-1a"
      },
      "state": "active",
      "attempts": [...]
    }


## Interfaces and Dependencies

No new external libraries or Go packages are introduced. All AWS and SSH calls use `core.CommandExecutor` (`core.CancellableProcessExecutor` for cancellable daemon work, handling both `context.Canceled` and `core.ErrOperationCancelled`), and all file/config locking uses `core.AcquireFileLockCancellable` (`go/internal/core/file_lock.go:86`) and `core.ConfigUpdateToCancellable` (`go/internal/core/config.go:2971-3001`).

In `go/internal/controller/ec2_record.go` (moved from `go/internal/cli/ec2_record.go`), define:

    type Ec2LaunchSpec struct {
        InstanceTypes []string   `json:"instance_types"`
        Zones         []string   `json:"zones,omitempty"`
        Runtime       Ec2Runtime `json:"runtime"`
        CPUs          uint32     `json:"cpus"`
        MemoryGiB     uint32     `json:"memory_gib"`
        DiskGiB       uint32     `json:"disk_gib"`
        DiskMbps      *uint32    `json:"disk_mbps,omitempty"`
        DiskIops      *uint32    `json:"disk_iops,omitempty"`
        ZFSCache      bool       `json:"zfs_cache,omitempty"`
        Subnet        *string    `json:"subnet,omitempty"`
        SSHCIDR       *string    `json:"ssh_cidr,omitempty"`
        SpotMaxPrice  *string    `json:"spot_max_price,omitempty"`
        CreatedZone   string     `json:"created_zone,omitempty"`
    }

    func Ec2LockTargetContext(ctx context.Context, root, target string) (*core.FileLock, error)
    func LoadEc2Record(root, operation string) (*Ec2Record, bool, error)
    func LoadActiveEc2RecordForTarget(root, targetName, identityPath string) (*Ec2Record, bool, error)

In `go/internal/controller/ec2_spot_confirm.go` and `go/internal/controller/controller_environment.go`, define:

    //sumtype:decl
    type SpotInterruptionVerdict interface{ isSpotInterruptionVerdict() }

    type SpotInterruptionVerdictNotTerminated struct{}
    type SpotInterruptionVerdictShuttingDown struct{}
    type SpotInterruptionVerdictConfirmedSpot struct{ ReasonCode string }
    type SpotInterruptionVerdictUserOrOtherTermination struct{ ReasonCode string }
    type SpotInterruptionVerdictAuthFailed struct {
        Code string
        Err  error
    }

    func ConfirmSpotInterruption(ctx context.Context, record *Ec2Record, cloud *Ec2Cloud) (SpotInterruptionVerdict, error)
    func IsEc2AuthError(err error) (string, bool)
    func RecordedEc2HostForSession(session *core.SessionRecord, recordsRoot string) (core.Ec2InstanceRef, bool)

In `go/internal/controller/ec2_create.go` and `go/internal/controller/ec2_destroy.go`, export locked helpers:

    var ErrEc2SwapTargetChanged = errors.New("EC2 target changed before swap")

    func Ec2ProvisionPlacementLocked(ctx context.Context, root string, cloud *Ec2Cloud, executor core.CommandExecutor, opts Ec2ProvisionPlacementOptions) (Ec2Record, error)
    func Ec2SwapTargetConfigLocked(ctx context.Context, root, configPath, targetName, expectedOldIdentity string, newRecord *Ec2Record) error
    func ReleaseEc2OperationEIPs(ctx context.Context, cloud *Ec2Cloud, operation, expectedInstanceID string) error
    func Ec2CleanupReplacedRecordLocked(ctx context.Context, root, configPath string, cloud *Ec2Cloud, record *Ec2Record, retainTombstone bool) error

In `go/internal/core/state_ec2_replace_machine.go` (shared by `store`, `controller`, and `daemon`), define:

    type Ec2HostReplacementPhase string

    const (
        Ec2ReplacementPhaseFencing          Ec2HostReplacementPhase = "fencing"
        Ec2ReplacementPhaseReleasingOldEIP  Ec2HostReplacementPhase = "releasing_old_eip"
        Ec2ReplacementPhaseProvisioning     Ec2HostReplacementPhase = "provisioning"
        Ec2ReplacementPhaseSwappingTarget   Ec2HostReplacementPhase = "swapping_target"
        Ec2ReplacementPhaseResumingSessions Ec2HostReplacementPhase = "resuming_sessions"
        Ec2ReplacementPhaseCleaningOldHost  Ec2HostReplacementPhase = "cleaning_old_host"
        Ec2ReplacementPhaseCompleted        Ec2HostReplacementPhase = "completed"
        Ec2ReplacementPhaseFailed           Ec2HostReplacementPhase = "failed"
        Ec2ReplacementPhasePaused           Ec2HostReplacementPhase = "paused"
        Ec2ReplacementPhaseCancelled        Ec2HostReplacementPhase = "cancelled"
    )

    type Ec2AttemptDisposition string

    const (
        Ec2AttemptPreparing       Ec2AttemptDisposition = "preparing"
        Ec2AttemptLaunching       Ec2AttemptDisposition = "launching"
        Ec2AttemptRefusedCleaning Ec2AttemptDisposition = "refused_cleaning"
        Ec2AttemptFailedCleaning  Ec2AttemptDisposition = "failed_cleaning"
        Ec2AttemptReady           Ec2AttemptDisposition = "ready"
    )

    type Ec2PlacementAttempt struct {
        Zone         string `json:"zone"`
        InstanceType string `json:"instance_type"`
    }

    type Ec2ResumeCandidate struct {
        SessionID         string `json:"session_id"`
        ExpectedUpdatedAt string `json:"expected_updated_at"`
    }

    type Ec2HostReplacementRecord struct {
        TargetName                string
        ReplacementID             string
        OldOperation              string
        OldInstanceID             string
        Region                    string
        Account                   string
        AwsProfile                *string
        CompletedNewOperation     *string
        CurrentAttemptIndex       int
        CurrentAttemptOperation   *string
        CurrentAttemptDisposition *Ec2AttemptDisposition
        Phase                     Ec2HostReplacementPhase
        StartedAt                 string
        UpdatedAt                 string
        Placements                []Ec2PlacementAttempt
        SessionsToResume          []Ec2ResumeCandidate
        ResumedSessions           map[string]string
        ReapTimestamps            []string
        LastError                 *string
    }

    func Ec2ClaimLineageDecision(prev *Ec2HostReplacementRecord, oldOp, newReplacementID, nowRFC3339 string) Ec2ClaimDecision
    func Ec2SpendCapDecision(reapTimestamps []string, nowRFC3339 string) (exceeded bool, updated []string)
    func Ec2ProvisionStepDecision(input Ec2ProvisionStepInput) Ec2ProvisionDecision
    func Ec2SwapDecision(input Ec2SwapInput) Ec2SwapEffect
    func Ec2FenceMemberDecision(input Ec2FenceMemberInput) Ec2FenceDecision
    func Ec2ResumeOriginDecision(input Ec2ResumeOriginInput) Ec2ResumeDecision
    func Ec2CleanupAndTombstoneDecision(input Ec2CleanupInput) Ec2CleanupDecision
    func Ec2CASAllowed(current *Ec2HostReplacementRecord, targetName, replacementID string, expectedPhase Ec2HostReplacementPhase) bool
    func Ec2AdmissionAllowed(selectedOpIdentity, ownerInstalledOpIdentity string, deadOps map[string]struct{}) bool
    func Ec2ShouldDeliverChildFinish(input Ec2ChildFinishDeliveryInput) bool

In `go/internal/store/database_ec2_replacements.go`, define:

    func LoadEc2HostReplacement(targetName string) (*core.Ec2HostReplacementRecord, error)
    func ListInFlightEc2HostReplacements() ([]core.Ec2HostReplacementRecord, error)
    func ListAttentionEc2HostReplacements() ([]core.Ec2HostReplacementRecord, error)
    func ClaimEc2HostReplacement(record core.Ec2HostReplacementRecord) (core.Ec2HostReplacementRecord, bool, error)
    func UpdateEc2HostReplacementCAS(targetName, replacementID string, expectedPhase core.Ec2HostReplacementPhase, mutate func(*core.Ec2HostReplacementRecord) error) (core.Ec2HostReplacementRecord, bool, error)
    func CommitEc2HostFenceGroup(input Ec2HostFenceGroupCommit) (Ec2HostFenceGroupOutcome, error)
    func HasActionableReferencesToEc2Identity(identityPath string) (bool, error)

In `go/internal/daemon/daemon_ec2_replace.go`, define:

    func spawnEc2ReplacementService(state *RuntimeState, cancellation context.Context) *ec2ReplacementService
    func (r *RuntimeState) NotifySpotInterruptionHint(targetName string)


## Revision Notes

- 2026-12-12 (rev 1 → rev 2): Revised the initial ExecPlan after the first Oracle architectural review against `d9b8af386`, resolving per-attempt placement idempotency, environment-grouped atomic fencing, CLI-free SQLite lineage and lock separation, old-identity tombstone preservation, dedicated `fromHostReplacement` Resume origin, cancellable locks/subprocesses, reconciler-owned parent settlement, customization-preserving target swap, AWS-documented Spot status codes and `mj:operation` tags, EIP disassociation backoff, and fencing before the spend-cap pause.
- 2026-12-12 (rev 2 → rev 3): Revised after the second Oracle verification pass to close every remaining boundary seam: (1) check un-refreshed recorded SSH identity via `RecordedEc2HostForSession` *before* SSH refresh, availability probing, or `CleanupStoppedTarget` (protecting skipped `Move`/`Error`/`Stopped`-cleanup sessions even under same-IP reuse) and keep CLI destroy/sweep from deleting confirmed `ReplacementTombstone` records (leaving GC solely to the daemon once zero actionable references remain); (2) restrict group fencing to non-reclaimed environments (`phase = 'reclaimed'`) and non-nil `Target` using `TryExclusive` live-sync checks and pure `tx`-scoped SQLite helpers without calling public `BeginEnvironmentRetirement`; (3) serialize dead-operation admission blocking with claim in the daemon owner across all runtimes on that machine (staying blocked on `paused`/`failed` while the dead identity stays configured) and revalidate loaded destinations before dispatch; (4) add durable `current_attempt_disposition`, inert `preparing` record creation before linking, `EipAllocationPending`, and under-lock `DestroyRequested`/record re-reads on every transition; (5) verify both `config.Machines[machineID]` and `config.Targets[targetName]` on swap without ever destroying an already-installed VM on post-swap config drift; (6) remove the redundant `ended_reviewers_json` outbox in favor of `TurnReviewHost`'s existing restored-standing recovery plus explicit orphaned-review settlement when the initiating parent dies, and revalidate pending-resume suppression transactionally inside `store/database_delegation.go`; (7) align subprocess cancellation on `core.CancellableProcessExecutor`, keep worker prestage best-effort matching CLI create, keep cloud cleanup outside upgrade admission, leave `cleaning_old_host` resumable on shutdown cancel, refresh EIP ownership on `InUse` retry, and filter obsolete predecessor lineages from startup attention notices.
- 2026-12-12 (rev 3 → rev 4): Added Milestone 0 extracting all pure replacement protocol types and decision functions into `go/internal/core/state_ec2_replace_machine.go`, model-checked with vendored `go/internal/modelcheck` (`Invariant`, `Recoverable`, `Acyclic`, and named mutants) so production calls the exact verified decision functions with no second path.
- 2026-12-12 (rev 4 → rev 5): Applied the third Oracle pass's final three crash/restart corrections and consistency edits before implementation: (1) pause with `<new_op>` destroy instructions instead of auto-cleaning on ambiguous swap mismatch (so a crash after `ConfigUpdate` followed by user delete/repoint can never destroy a published VM); (2) persist `ReplacementTombstone = true` + `InstanceTerminated = true` on `<old_op>` at claim time (honored for both `active` and `cleaned_up` records, including exact `mj ec2 destroy <old_op>` before `cleaning_old_host`), distinguish retained proof from AWS cleanup success so partial cloud failure keeps `<old_op>`'s active retry record intact, and transition post-swap AWS/auth cleanup failures to terminal `completed` with a lineage-preserving cleanup warning surfaced while `<completed_new_operation>` is installed; (3) hydrate `deadConfiguredEc2Operations` *before* startup recovery (without aborting startup on blocked creates), clear `<old_op>` only *after* `ReloadController` completes, guard pre-swap admissions with a short owner reservation checked by tombstone GC and `Ec2AdmissionAllowed`; (4) persist `EipAllocationID` alongside `PublicIP` and `ReplacementJobID` on inert `preparing` records, unify `cancelled` as terminal for `old_operation`, handle both `context.Canceled` and `core.ErrOperationCancelled`, recheck exact environment lease sets inside `CommitEc2HostFenceGroup`, add transactional stale-version child report rejection + direct parent-lost review cancellation via `review_host_dispatch.go:926-981`, and share `Ec2CASAllowed`, `Ec2AdmissionAllowed`, and `Ec2ShouldDeliverChildFinish` between production and Milestone 0's model.
- 2026-12-12 (rev 5 → rev 5.1): Fixed a crash-window ordering bug caught in before-push review: persist `InstanceTerminated = true` and `ReplacementTombstone = true` on `<old_op>/resources.json` under `<target>.lock` *before* calling `store.ClaimEc2HostReplacement` (and idempotently re-ensure them on `fencing` entry), so a crash between SQLite claim and file write can never leave `<old_op>` unprotected against CLI teardown; also explicitly name `mj ec2 destroy <target>` in the spend-cap pause notice.
- 2026-12-12 (rev 5.1 → rev 5.2): Closed the remaining startup-recovery edges caught in round 2 review: (1) hydrate `deadConfiguredEc2Operations` before startup recovery from configured `InstanceTerminated`/`ReplacementTombstone` records as well as `ec2_host_replacements` rows, and wake replacement for un-claimed confirmed-terminated auto-replace records on startup; (2) pause (never cancel) when replaying an already-installed swap whose `<new_op>` has `DestroyRequested`, and preserve startup attention notices for `paused` rows whose `current_attempt_operation` or `completed_new_operation` still has an active (non-`cleaned_up`) record on disk even if `target_name` was deleted or repointed.
- 2026-12-12 (rev 5.2 → rev 6): Applied the Oracle-verified single-source-of-truth simplification after Round 3 check-in: (1) startup scans `<config-dir>/ec2/*/resources.json` directly so unconfigured active operations (excluding live in-flight replacement attempts) always surface `mj ec2 destroy <op> --region <region>` regardless of `target_name` PK overwrites across target recreates; (2) configured `InstanceTerminated && ReplacementTombstone && !DestroyRequested` records enter `fencing` directly on startup recovery without needing a live disconnect or second AWS confirm; (3) in `swapping_target`, disarming `<old_op>` while `<new_op>` is live (`HostReady`) pauses naming `<new_op>` rather than silently cancelling with a billable VM or auto-cleaning an ambiguously rolled-back VM.
