# SQLite-Backed EC2 Termination Proof and Resolver-Level VM Identity (#2430)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository keeps its ExecPlan standard in `.agents/PLANS.md` at the repository root. This document must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When an operator destroys a managed Amazon EC2 host with `mj ec2 destroy <host>` (or when AWS Spot reclaims a host and Mjolnir replaces it), Mjolnir previously stored proof that the virtual machine terminated only inside a JSON file on disk at `~/.config/mjolnir/ec2/<operation>/resources.json`. Manual `mj ec2 destroy` deleted that directory once AWS cleanup finished, even if stopped or lost sessions still referenced the old host. When the operator later reused that host name for a new EC2 machine, Mjolnir could no longer prove the old virtual machine had terminated, leaving automatic lost-session discard and stopped-session cleanup stuck on the error `"recorded SSH identity differs from configured host and its EC2 record cannot prove termination"`. Separately, Mjolnir's shared SSH option resolver (`core.TargetRuntimeSettingsFor` via `sameSSHPlace`) matched recorded placements to configured machines purely by `(host, user, port)`, so if AWS reassigned the same Elastic IP to a replacement EC2 host, the resolver could hand the new host's SSH key to an old host's placement.

After this change, two single-owner mechanisms replace both gaps without scattering per-caller guards across the codebase:

1. **Pure VM-identity matching in the single SSH resolver (`Slice A`):** Every managed EC2 host already embeds a random 128-bit provisioning identifier (`operation`, tagged `mj:operation` in AWS) in its SSH key path `<Ec2RecordsDir>/<operation>/id_ed25519`. Comparing that operation identifier inside `core.sameSSHPlace` prevents `FollowingMachine`, `WithCurrentSSHOptions`, `MachineHostsPlacement`, and `TargetRuntimeSettingsFor` from ever handing one EC2 host's SSH key to a different EC2 host's placement—even if the host name and Elastic IP both repeat—while preserving manual SSH key rotation on a live EC2 host and ordinary non-EC2 SSH hosts.
2. **Durable EC2 termination proof in SQLite (`Slice B`):** A compatible, append-only SQLite table `ec2_terminated_operations` (schema revision 227, compatibility floor unchanged at 215) records every confirmed EC2 VM termination keyed by immutable `operation`. Both manual `mj ec2 destroy` and automatic Spot confirmation write to this table before deleting local files, and every daemon imports existing terminated `resources.json` files on startup. Removing `ConfirmedTerminated` from `core.Ec2InstanceRef` makes the Go compiler move every consumer (`recordedPlacementLoss`, `ConfirmedTargetLoss.StillMatches`, `stopWorkersInEnvironmentsWithLoss`, `reclamationAcquireWithLoss`, `removeRawLaunchRecord`, `parkedTargetConfirmedEc2Terminated`, retained Move settlement, and EC2 admission) onto that single SQLite source of truth. Even after `mj ec2 destroy` deletes `resources.json` and the host name is reused, automatic cleanup and session teardown recognize confirmed termination without contacting AWS or the replacement host, while already-stuck legacy sessions whose old records were deleted before this change report an actionable error directing the operator to explicit `mj destroy --session <id>` (which removes them best-effort without adopting the replacement key).

## Progress

- [x] (2026-12-24 16:30Z) Completed read-only architectural reconnaissance across `cli`, `core`, `store`, `controller`, and `daemon` on clean `origin/master` (`61e7b6e5df`), and confirmed `-o IdentitiesOnly=yes` in `controller.Ec2ConnectionForUser`, CLI direct SQLite write precedent in `store.DeleteHostSnapshotCacheEntry`, and all five `ConfirmedTerminated` readers.
- [x] (2026-12-24 16:44Z) Consulted two independent blind oracles on the clean design (`Ec2OperationOf` in `sameSSHPlace` + SQLite `ec2_terminated_operations` table + removing `ConfirmedTerminated` from `Ec2InstanceRef`) and locked the two-slice delivery plan.
- [x] (2026-12-24 16:50Z) Implemented Slice A (`core.Ec2OperationOf`, `sameSSHPlace` EC2 operation check, and `core` resolver unit tests in `go/internal/core/state_test.go`).
- [x] (2026-12-24 16:51Z) Validated Slice A (`gofmt`, `git diff --check`, `vet ./internal/core`, `build ./cmd/...`, and `CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/core -run 'Test(TargetRuntimeSettings|Ec2|Machine|SameLocation|Ssh)'`, 1.179s); ready for review and push.
- [x] (2026-12-24 17:02Z) Implemented Slice B (`ec2_terminated_operations` schema 227 migration and store API, CLI + Spot + startup writers, compiler-driven consumer switch after removing `ConfirmedTerminated` from `core.Ec2InstanceRef`, reclaimed-environment shortcuts, and end-to-end tests).
- [x] (2026-12-24 17:13Z) Validated Slice B with the commands below. All five race selections passed, as did the additional parked-host and interrupted-retirement tests.
- [ ] Review and push Slice B to `origin/master`, file Slice C follow-up issue (retiring Spot replacement's `ReplacementTombstone` disk sweep onto `ec2_terminated_operations`), verify `#2430` closes, and install/restart the live daemon.

## Surprises & Discoveries

- Slice A landed at `7680e22c14` after merging notification words, which took revision 226. The next additive migration is 227. The compatibility floor stays at 215.
- The test reader can bootstrap a missing database in `openReader`. Checking for a missing path before opening a snapshot keeps reads and CLI writes side-effect free on an uninitialized store. The EC2 CLI fixture already sets `MJ_DATA_DIR` in its child process.

- Observation: `core.Ec2IdentityOperation(identity, recordsRoot)` in `go/internal/core/ec2_records.go` already performs pure path-component parsing (dropping `.` and rejecting `..`) with zero filesystem I/O, and `controller.Ec2ConnectionForUser` (`go/internal/controller/ec2_record.go:440-459`) already passes `-o IdentitiesOnly=yes` on every managed EC2 SSH connection.
  Evidence: Inspected `go/internal/core/ec2_records.go:193-216` and `go/internal/controller/ec2_record.go:440-460`. Because `IdentitiesOnly=yes` is pinned on every managed EC2 connection, preventing credential refresh across operations guarantees that even a legacy missing-record placement pointing at a deleted key file cannot authenticate to a reused Elastic IP using unrelated user keys.
- Observation: The original planning baseline (`61e7b6e5df`) had `schemaVersion = 225` (`pendingTreeRemovalsRevision`) and `minimumCompatibleVersion = 215` (`mirrorManifestRevision`), and `daemon/daemon_process_run.go:726` calls `state.hydrateDeadConfiguredEc2Operations(ctx)` unconditionally on every daemon startup.
  Evidence: Verified in `go/internal/store/database.go:60-76`, `go/internal/store/database_schema_test.go:5944-5954`, and `go/internal/daemon/daemon_process_run.go:726`. Importing pre-existing `InstanceTerminated` disk records at the start of `hydrateDeadConfiguredEc2Operations` covers every daemon build on upgrade, not only daemons with active Spot watchers.
- Observation: `go/internal/controller/controller_environment.go:570` (`stopWorkersInEnvironmentsWithLoss`) previously skipped an entire environment whenever the environment owner placement was confirmed terminated, even though `store/database_environments.go` and `daemon/windows_cleanup_phone_test.go:387-421` support mixed-host worker leases whose workers live on another host.
  Evidence: Checked `go/internal/controller/controller_environment.go:568-585`. Removing that environment-level skip and classifying each worker lease independently via `placementEc2Terminated` fixes mixed-host environments structurally.

## Decision Log

- On 2026-12-24 (Round 3–4):
  - Kept strict `core.sameSSHPlace` (`recOK != nowOK || recOp != nowOp`) and, per the Round-3 check-in decision (`key_path_only_r4`), kept `core.Ec2OperationOf` strictly on the managed `<Ec2RecordsDir>/<op>/id_ed25519` key path (no `UserKnownHostsFile` inference) so the resolver, admission, destroy, swap, replacement, and Settings share one exact definition of EC2 identity. Replacing the managed key file in place preserves EC2 management; pointing `identity_file` at a custom path detaches the machine as plain SSH; hand-added non-EC2 machines at a reused IP can never adopt or lend credentials across any resolver caller.
  - Moved `RecordEc2HostTermination(&progress)` in `controller/ec2_destroy.go` to run immediately after EC2 confirms termination (before Spot cancel / EIP release / SG delete / key-pair delete) so ancillary cleanup failures never leave the daemon unaware of a confirmed termination.
  - Fixed `CommitConfirmedTargetLoss` to choose `core.SessionFailureTargetMissing` when `loss.ec2Operation != ""` (SQLite-only termination), not only when `loss.ec2 != nil`.
  - Added a missing-record check in `removeRawLaunchRecord` so legacy EC2 sessions with deleted records never dial a reused host (best-effort `mj destroy` records a warning and finishes cleanly with zero SSH invocations).
  - Filed `BrokkAi/mjolnir#2515` for the pre-existing shared-`MJ_CONFIG_DIR` multi-instance assumption shared across EC2 state rather than introducing a second SQLite database under `MJ_CONFIG_DIR`.

- On 2026-12-24, Slice B used `Ec2RecordsTolerant` during startup. One damaged record produces a warning while the daemon still imports every readable termination. Both the CLI and daemon use `BeginWith(TransactionImmediate)` to serialize tuple checks and enrichment across processes.

- Decision: Use the existing EC2 `operation` UUID embedded in `SshConnection.IdentityFile` (`core.Ec2OperationOf`) rather than adding a new `ec2` metadata field to `config.toml` and `SshConnection`.
  Rationale: Five existing subsystems (`ec2_destroy.go`, `ec2_swap.go`, `daemon_ec2_admission.go`, `controller_move_session_settle.go`, `database_ec2_replacements.go`) already define managed EC2 host identity by `<Ec2RecordsDir>/<operation>/id_ed25519`. Adding a second copy in TOML/JSON creates drift risk across config editors and swaps, whereas `Ec2OperationOf` gives identical protection retroactively to every existing legacy session with zero config schema changes.
  Date/Author: 2026-12-24 / parent agent (incorporating Oracle 2's analysis and user direction for the clean design).
- Decision: Persist confirmed EC2 VM terminations in a dedicated append-only SQLite table `ec2_terminated_operations` (revision 227, compatibility floor unchanged at 215) instead of retaining `resources.json` tombstone files on disk for session cleanup.
  Rationale: A permanent SQLite row keyed by immutable `operation` (never deleted on session destroy and never overwritten by `ec2_host_replacements`) outlives local `resources.json` cleanup, works across host-name reuse without scanning every session/environment/move row, and gives one authoritative answer to all five termination readers once `ConfirmedTerminated` is deleted from `core.Ec2InstanceRef`.
  Date/Author: 2026-12-24 / parent agent (user-directed clean SQLite design on Round-7 check-in `dec_0f0940ec61503e4117a9c4b2c78be53e`).
- Decision: Let `store.RecordEc2Termination` use the installed daemon writer when inside the daemon and fall back to a short-lived `open(DatabasePath())` immediate transaction when invoked from the local CLI (`mj ec2 destroy`), skipping cleanly when no database file exists yet.
  Rationale: CLI `mj ec2 destroy` already writes directly to SQLite through `store.DeleteHostSnapshotCacheEntry` (`go/internal/store/database_host_snapshot_cache.go:146`), which enforces `EnsureMayControlStore`, `store_fence`, and schema compatibility. Because `ec2_terminated_operations` is an independent append-only table read fresh via `openReadSnapshot` (not cached in daemon projections), a CLI write is immediately visible to a running daemon over SQLite WAL with no second HTTP path or stopped-daemon fallback split.
  Date/Author: 2026-12-24 / parent agent.
- Decision: Keep Spot replacement's internal disk-tombstone flags (`ReplacementTombstone`, `sweepUnreferencedEc2ReplacementTombstones`, `HasActionableReferencesToEc2Identity`) untouched in Slice B and file a separate Slice C tracking issue to migrate them onto `ec2_terminated_operations`.
  Rationale: Writing to `ec2_terminated_operations` first and then setting the existing disk flags preserves the Spot pre-provisioning state machine's invariants without reopening an 11-round state machine inside `#2430`.
  Date/Author: 2026-12-24 / parent agent.

## Outcomes & Retrospective

Slice A is on master. Slice B now stores termination evidence independently of local EC2 files. Tests exercise the manual destroy paths, startup import alongside a corrupt record, automatic discard of a raw checkout after host reuse, and explicit removal of a legacy session with no proof. The CLI also preserves the local keys, record, and configuration when SQLite refuses conflicting evidence. The Spot replacement sweep remains in place for Slice C. The daemon race selection passed in 599.085 seconds, close to the default Go test timeout of ten minutes.

## Context and Orientation

Mjolnir is a Go workspace under `go/` with two main binaries: `mj` (CLI, daemon, and TUI) and `mj-worker` (per-session worker). The relevant internal packages are:

- `go/internal/core`: pure domain types, configuration loading, EC2 record path parsing (`ec2_records.go`), and SSH target runtime resolution (`state.go`, `state_target_runtime.go`). Code in `core` must not import `store`, `controller`, or `daemon`, and `TargetRuntimeSettingsFor` must perform zero disk, SQLite, or network I/O because UI/API read paths call it.
- `go/internal/store`: SQLite schema, forward migrations (`database.go`, `database_schema.go`), single-writer daemon serialization (`database_writer.go`), and durable tables (`database_ec2_replacements.go`, `database_host_snapshot_cache.go`, `database_tree_removals.go`).
- `go/internal/controller`: lifecycle control, environment retirement (`controller_environment.go`), session teardown and raw-checkout cleanup (`controller_lifecycle.go`), parked-worker start (`controller_subagent_park.go`), Move source settlement (`controller_move_session_settle.go`), and EC2 AWS provisioning/teardown (`ec2_record.go`, `ec2_destroy.go`, `ec2_swap.go`).
- `go/internal/cli`: local `mj ec2` commands (`ec2.go`, `ec2_destroy.go`, `ec2_test.go`).
- `go/internal/daemon`: daemon lifecycle, startup hydration (`daemon_process_run.go`), EC2 admission (`daemon_ec2_admission.go`), and Spot host replacement (`daemon_ec2_replace*.go`).

Key terms used throughout this plan:

- **EC2 operation ID (`operation`):** A 32-hex-character random identifier created by `controller.Ec2NewRecord` for each managed EC2 VM provisioning attempt. Mjolnir tags the EC2 instance with `mj:operation=<operation>` and stores its SSH key at `<Ec2RecordsDir>/<operation>/id_ed25519`.
- **Recorded placement (`TargetRuntimeSettings`):** The frozen SSH connection settings stored with a session (`sessions.target_runtime_json`), environment (`environments.placement_json`), worker lease (`environment_workers.runtime_json`), or Move record (`session_moves.operation_json`) when the session launched.
- **Reclaimed environment:** An `environments` row in SQLite whose `phase` is `'reclaimed'`, meaning its remote containers and workers were already retired.

## Milestones

### Milestone 1 (Slice A): Pure EC2 operation identity guard in the shared SSH resolver

At the end of Milestone 1, `core.Ec2OperationOf` extracts the immutable EC2 operation identifier from an `SshConnection` purely by inspecting its `IdentityFile` path components against `core.Ec2RecordsDir()`, and `core.sameSSHPlace` returns `false` whenever both compared SSH connections name different EC2 operations. Because `FollowingMachine`, `WithCurrentSSHOptions`, and `MachineHostsPlacement` all call `sameSSHPlace`, `core.TargetRuntimeSettingsFor` and `targets.RecordedBackendLocator` refuse to substitute a replacement EC2 host's SSH key onto an older EC2 host's placement—even when both share the same host IP, user, and port—while leaving same-operation option updates, manual key rotation to a non-managed key path, and plain SSH hosts unaffected.

Milestone 1 is verified by unit tests in `go/internal/core/state_test.go` and the full `./internal/core` `-race` suite, then committed, reviewed, and pushed independently to `origin/master`.

### Milestone 2 (Slice B): SQLite `ec2_terminated_operations` table, writers, and compiler-verified consumer switch

At the end of Milestone 2, SQLite schema revision 227 adds the strictly additive, backward-compatible table `ec2_terminated_operations` (`minimum_compatible_version` remains 215). Every confirmed EC2 host termination—manual `mj ec2 destroy` (both active termination and accepted legacy/discovered empty-inventory cleanup, never `--forget-uncertain`), daemon Spot confirmation, daemon startup import of pre-existing terminated `resources.json` records, and AWS `ec2InstanceGone` confirmation—writes an idempotent proof row to `ec2_terminated_operations`. Deleting `ConfirmedTerminated` from `core.Ec2InstanceRef` and restricting `LookupEc2HostForIdentityChecked` to active records ensures the Go compiler moves every termination consumer (`recordedPlacementLoss`, `ConfirmedTargetLoss.StillMatches`, `stopWorkersInEnvironmentsWithLoss`, `reclamationAcquireWithLoss`, `removeRawLaunchRecord`, `forceDestroySessionSteps`, `parkedTargetConfirmedEc2Terminated`, retained Move settlement, and `acquireEc2IdentityGuard`) onto the SQLite table. In addition, `retireOwnedEnvironmentWithLoss` and `cleanupStoppedTargetWith` skip unnecessary loss checks on already-reclaimed environments without managed worktrees, `stopWorkersInEnvironmentsWithLoss` evaluates each worker lease independently of the owner placement, and `recordedPlacementLoss` emits an actionable `mj destroy --session <id>` error for legacy stuck sessions whose old records were deleted before this change.

Milestone 2 is verified by forward-migration and cross-connection SQLite tests in `store`, controller/CLI/daemon `-race` regressions covering manual destroy + name reuse + raw checkout auto-discard + nil-loss rollback + mixed-host workers + legacy explicit `mj destroy`, before-push review, push to `origin/master`, filing the Slice C follow-up issue, and installing the live build.

## Plan of Work

### Slice A edits (`go/internal/core`)

1. In `go/internal/core/ec2_records.go`, add exported pure helper `Ec2OperationOf(ssh SshConnection) (string, bool)` that checks `ssh.IdentityFile != nil && *ssh.IdentityFile != ""` and delegates to `Ec2IdentityOperation(*ssh.IdentityFile, Ec2RecordsDir())`.
2. In `go/internal/core/state_target_runtime.go`, update `sameSSHPlace(recorded, now SshConnection) bool`: if `Ec2OperationOf(recorded)` and `Ec2OperationOf(now)` both succeed and return different operations, return `false` before checking `ManagedWorktreeTargetSsh.SameLocation`.
3. In `go/internal/core/state_test.go`, add `TestTargetRuntimeSettingsForDoesNotCrossEc2Operations` testing `TargetRuntimeSettingsFor` (machine binding and template fallback) and `MachineHostsPlacement` for: (a) two different EC2 operations at the same host/user/port, (b) the same EC2 operation with updated `ExtraArgs`, (c) manual key rotation from a managed EC2 key path to an ordinary SSH key path at the same host/user/port, and (d) ordinary non-EC2 SSH key rotation.

### Slice B edits (`go/internal/store`, `core`, `controller`, `cli`, `daemon`)

1. In `go/internal/store/database.go`, add `const ec2TerminatedOperationsRevision int64 = notificationWordsRevision + 1` and set `schemaVersion = ec2TerminatedOperationsRevision` (leaving `minimumCompatibleVersion` at `mirrorManifestRevision` = 215).
2. In `go/internal/store/database_schema.go`, add the migration step `if version < ec2TerminatedOperationsRevision` creating `ec2_terminated_operations (operation TEXT PRIMARY KEY, instance_id TEXT NOT NULL, region TEXT NOT NULL, account TEXT NOT NULL, target_name TEXT NOT NULL, recorded_at TEXT NOT NULL) STRICT` inside a transaction that records `schema_migrations` and updates `PRAGMA user_version`, matching `pending_tree_removals`.
3. Create `go/internal/store/database_ec2_terminations.go` with `Ec2TerminatedOperationRecord`, `RecordEc2Termination(record Ec2TerminatedOperationRecord) error`, `LoadEc2TerminatedOperation(operation string) (Ec2TerminatedOperationRecord, bool, error)`, and `IsEc2OperationTerminated(operation string) (bool, error)`. `RecordEc2Termination` uses the installed `DatabaseWriter` when running inside the daemon and otherwise opens `DatabasePath()` directly via `open(path)` inside `BeginWith(TransactionImmediate)` (returning `nil` if the database file does not exist yet). Conflicting non-empty `(instance_id, region, account)` tuples for the same `operation` return an error; matching or enriching sparse legacy rows succeeds idempotently.
4. Add migration and cross-connection visibility tests in `go/internal/store/database_schema_test.go` (`TestEc2TerminatedOperationsForwardMigration`) and `go/internal/store/database_ec2_terminations_test.go`.
5. In `go/internal/core/ec2_records.go`, remove `ConfirmedTerminated` from `Ec2InstanceRef` and restrict `LookupEc2HostForIdentityChecked` to `record.state == ec2StoredStateActive` so disk lookup represents active hosts only; update `go/internal/core/ec2_records_test.go` accordingly.
6. In `go/internal/controller/ec2_destroy.go` and `go/internal/cli/ec2_destroy.go`:
   - In `Ec2CleanupReplacedRecordLocked`, persist `progress.InstanceTerminated = true` on the legacy/discovered empty-inventory acceptance branch, and record confirmed termination via `store.RecordEc2Termination` before removing config/keys/directory whenever `progress.InstanceTerminated` is true (never on `--forget-uncertain` and never for an inert create attempt without termination evidence).
   - In `cli/ec2_destroy.go` and `controller/ec2_destroy.go:Ec2Destroy` non-active cleanup (`State != Ec2RecordStateActive`), call `store.RecordEc2Termination` if `InstanceTerminated` is true before deleting local files.
7. In `go/internal/daemon/daemon_ec2_replace_claim_eip.go`, `daemon_ec2_replace_fencing.go`, and `daemon_ec2_replace_preprovision.go`, route confirmed Spot termination writes through one helper `recordSpotHostTerminatedLocked` that writes `store.RecordEc2Termination` first and then saves `InstanceTerminated = true; ReplacementTombstone = true` on disk.
8. In `go/internal/daemon/daemon_ec2_admission.go`, import all existing disk records with `InstanceTerminated == true` into `ec2_terminated_operations` at the start of `hydrateDeadConfiguredEc2Operations` (before hydrating dead configured ops), and update `acquireEc2IdentityGuard` line 179 to check `store.IsEc2OperationTerminated(op)`.
9. In `go/internal/controller/controller_environment.go`, `controller_lifecycle.go`, `controller_subagent_park.go`, and `controller_move_session_settle.go`:
   - Add `placementEc2Terminated(runtime *core.TargetRuntimeSettings) (store.Ec2TerminatedOperationRecord, bool, error)` in `controller_environment.go`.
   - Switch `recordedPlacementLoss` to check `placementEc2Terminated` first (returning `ConfirmedTargetLoss` keyed by `ec2Operation` when confirmed), then active `RecordedEc2HostForSession` (persisting to `RecordEc2Termination` best-effort when AWS `ec2InstanceGone` confirms `gone`), and returning an error naming `mj destroy --session <id>` when a managed EC2 identity has neither proof nor an active record while its configured machine key differs.
   - Update `ConfirmedTargetLoss.StillMatches` to validate SQLite-backed loss via `store.IsEc2OperationTerminated(c.ec2Operation)` when `c.ec2Operation != ""` instead of requiring `resources.json` on disk.
   - In `retireOwnedEnvironmentWithLoss` and `cleanupStoppedTargetWith`, skip `recordedPlacementLoss` when `environment.Phase == store.EnvironmentPhaseReclaimed && environment.Placement.ManagedWorktree == nil`.
   - In `stopWorkersInEnvironmentsWithLoss`, drop the environment-level termination skip so every worker lease is classified independently via `placementEc2Terminated(workers[i].Runtime)`.
   - In `reclamationAcquireWithLoss`, check `placementEc2Terminated` for both `placement.Runtime` (when `removedPlacement` is false) and each `worker.Runtime` (when `workerRemoved` is false), preventing nil-loss callers (`removeRuntimePreservingWorkspace`, `quiesceSessionEnvironment`) and mixed-host workers from contacting confirmed-terminated EC2 placements.
   - In `controller_lifecycle.go`, update `forceDestroySessionSteps` (`placementGone`) and `removeRawLaunchRecord` (checking the resolved raw-checkout placement: `environment.Placement.Runtime` if present, else `session.TargetRuntime`) to skip remote cleanup cleanly when `placementEc2Terminated` is true.
   - Update `controller_subagent_park.go:parkedTargetConfirmedEc2Terminated` and `controller_move_session_settle.go` to check `placementEc2Terminated`.
10. Update `go/internal/cli/ec2_test.go` and add targeted `-race` regressions in `go/internal/controller/controller_environment_test.go` and `go/internal/daemon/daemon_ec2_replace_swap_clean_test.go` covering: manual `mj ec2 destroy` deleting `resources.json` followed by host-name and EIP reuse (automatic discard, stopped-session cleanup, raw-checkout auto-discard, nil-loss rollback, mixed-host worker stop, legacy disk tombstone import on startup, and legacy missing-record explicit `mj destroy` with warning and zero credentials from the new host).

## Concrete Steps

All commands run from the repository root `/home/jonathan/Projects/mjolnir/.mj/clones/dbb3a9efc865069e8d1cc4833cf299fd`.

Slice A validation:

    gofmt -l go/internal/core/ec2_records.go go/internal/core/state_target_runtime.go go/internal/core/state_test.go
    git diff --check
    go/scripts/go-dev vet ./internal/core
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/core -run 'Test(TargetRuntimeSettings|Ec2Identity|MachineHostsPlacement)'

Slice B validation includes the migration from revision 226 to 227 and comparison with a fresh store.

    gofmt -l <changed files>
    git diff --check
    go/scripts/go-dev vet ./internal/core ./internal/store ./internal/controller ./internal/cli ./internal/daemon
    go/scripts/go-dev build ./cmd/...
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/core -run 'Ec2|TargetRuntime'
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/store -run 'Ec2|PendingTreeRemovals|NotificationWords|Schema'
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/cli -run 'Ec2|Destroy'
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/controller -run 'Test(RecordedPlacementLoss|RecordedEc2|ForceDestroy|Ec2|RawLaunch|IdlePark|MoveSession|.*Reclaimed)'
    CGO_ENABLED=1 go/scripts/go-dev test -race -count=1 ./internal/daemon -run 'Test(Ec2|WindowsCleanup|LostSession)'

## Validation and Acceptance

- **Slice A acceptance:** `TestTargetRuntimeSettingsForDoesNotCrossEc2Operations` fails before the change (because `TargetRuntimeSettingsFor` refreshes the replacement operation's key at the same address) and passes after, with zero regressions in `./internal/core`.
- **Slice B acceptance:**
  1. Migrating a revision-226 store upgrades cleanly to revision 227 with `minimum_compatible_version = 215` and matches a fresh revision-227 schema via `schemaTestObjects`.
  2. Writing a termination row from a separate SQLite connection (simulating CLI `mj ec2 destroy`) is immediately visible to `store.LoadEc2TerminatedOperation` in the running daemon process.
  3. After `mj ec2 destroy` deletes `resources.json` and the operator creates a new EC2 host with the same name and even the same Elastic IP, a Lost session (including raw Git checkouts) is discarded cleanly with zero SSH or AWS calls, and a live mixed-host borrowed worker still receives its stop command.
  4. A pre-existing legacy session whose `resources.json` was deleted before this change (no SQLite row) is retained by automatic discard with an actionable `mj destroy --session <id>` message and removed cleanly by explicit `mj destroy --session <id>` without adopting the new host's SSH key.
  5. `--forget-uncertain` never writes an `ec2_terminated_operations` row.

## Idempotence and Recovery

- Schema migration 226 -> 227 uses `CREATE TABLE IF NOT EXISTS ec2_terminated_operations` inside a single SQLite transaction and keeps `minimum_compatible_version = 215`, so interrupted upgrades retry cleanly and older builds remain compatible.
- `store.RecordEc2Termination` is idempotent for identical `(operation, instance_id, region, account)` tuples and refuses conflicting tuples for the same `operation`.
- `Ec2CleanupReplacedRecordLocked` persists `progress.InstanceTerminated = true` on disk and commits `store.RecordEc2Termination` before deleting `resources.json` or configuration. A crash or failed store write leaves `resources.json` intact so re-running `mj ec2 destroy` or restarting the daemon imports the proof cleanly.

## Interfaces and Dependencies

In `go/internal/core/ec2_records.go`:

    func Ec2OperationOf(ssh SshConnection) (string, bool)

In `go/internal/store/database_ec2_terminations.go`:

    type Ec2TerminatedOperationRecord struct {
        Operation  string
        InstanceID string
        Region     string
        Account    string
        TargetName string
        RecordedAt string
    }

    func RecordEc2Termination(record Ec2TerminatedOperationRecord) error
    func LoadEc2TerminatedOperation(operation string) (Ec2TerminatedOperationRecord, bool, error)
    func IsEc2OperationTerminated(operation string) (bool, error)
