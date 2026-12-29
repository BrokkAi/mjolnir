// Port of mj-controller/src/controller/move_session/recovery.rs.

// Ownership classification and startup recovery for current (rev 148+) and
// legacy (pre-148) `MoveOperation` records, plus EC2 grant and SSH key
// reconciliation.

package controller

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Durable ownership classification for an in-flight Move operation.
type MoveOwnership int

const (
	// Source still owns the session: tear down any partial destination first,
	// then restart the source agent in place.
	MoveOwnershipSource MoveOwnership = iota
	// Destination durably owns the session: finish forward (retire source if
	// not already gone, complete exactly-once queue admission, settle).
	MoveOwnershipDestination
)

// Classify ownership of a rev-148+ cross-target `MoveOperation`.
//
// The single commit point is `MovePhase::DestinationOwns`.
func ClassifyMoveOwnership(operation *core.MoveOperation) MoveOwnership {
	if operation.Phase.DestinationOwns() || operation.QueueAdmissionStarted {
		return MoveOwnershipDestination
	}
	return MoveOwnershipSource
}

// Classify ownership of a pre-148 `LegacyMoveOperation` across an upgrade.
//
// Preserves the existing classifier:
//   - `StartingQueue` or `queue_admission_started` -> Destination owns.
//   - Crash window: `ResumingDestination` while `session.state == Running` on
//     destination -> Destination owns.
//   - Otherwise -> Source still owns (roll back to source and notify user to
//     rerun the move).
func ClassifyLegacyMoveOwnership(operation *core.LegacyMoveOperation, session *core.SessionRecord) MoveOwnership {
	if operation.QueueAdmissionStarted || operation.Phase == core.LegacyMovePhaseStartingQueue {
		return MoveOwnershipDestination
	}
	if operation.Phase == core.LegacyMovePhaseResumingDestination &&
		session != nil &&
		session.State == core.SessionStateRunning &&
		operation.DestinationTarget != nil &&
		session.Target != nil &&
		reflect.DeepEqual(session.Target, operation.DestinationTarget) {
		return MoveOwnershipDestination
	}
	return MoveOwnershipSource
}

// Notice emitted when a legacy pre-148 source-owned Move is rolled back on
// startup after upgrading to rev 148+.
func LegacySourceRollbackNotice(operationID string) l10n.Message {
	return l10n.Msg("Move %s was interrupted before the destination took ownership and was rolled back to the source after upgrading. Run `%s` again.", operationID, core.MjCommand("move"))
}

// Best-effort local cleanup of ephemeral Move private key and known_hosts
// files recorded in `MoveOperation::granted_keys`.
func CleanupLocalMoveKeyFiles(keys []core.GrantedMoveKey) {
	for _, key := range keys {
		if key.PrivateKeyPath != nil {
			removeIfExists(*key.PrivateKeyPath)
		}
		if key.KnownHostsPath != nil {
			removeIfExists(*key.KnownHostsPath)
		}
	}
}

func removeIfExists(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("failed to remove ephemeral Move key/known_hosts file",
			"path", path,
			"error", err)
	}
}

// Prune dead pre-crash Move users from `ec2_move_grants` in one local SQLite
// transaction before live Move admission opens.
//
// Any `External` grant left with zero users is dropped immediately; any
// `Installed`/`Installing`/`Removing` grant left with zero users remains in
// the table with an empty user set so [`reconcile_ec2_grants_live`] can revoke
// it safely alongside live Move admissions.
func PruneStaleEC2GrantUsers(storeArg Ec2GrantStore, activeOperationIDs map[string]struct{}) (int, error) {
	pending, err := storeArg.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
		keys := make([]Ec2GrantKey, 0, len(records))
		for key := range records {
			keys = append(keys, key)
		}
		pending := 0
		for _, key := range keys {
			record, ok := records[key]
			remove := false
			if ok {
				for operation := range record.Users {
					if _, active := activeOperationIDs[operation]; !active {
						delete(record.Users, operation)
					}
				}
				records[key] = record
				if len(record.Users) == 0 && record.State == Ec2GrantStateExternal {
					remove = true
				} else if len(record.Users) == 0 ||
					record.State == Ec2GrantStateInstalling ||
					record.State == Ec2GrantStateRemoving {
					pending++
				}
			}
			if remove {
				delete(records, key)
			}
		}
		return pending, nil
	})
	if err != nil {
		return 0, err
	}
	return pending.(int), nil
}

// ec2GrantKeyCompare is `Ord` of `Ec2GrantKey`: its fields in declaration order.
func ec2GrantKeyCompare(a, b Ec2GrantKey) int {
	if a.SecurityGroupID != b.SecurityGroupID {
		if a.SecurityGroupID < b.SecurityGroupID {
			return -1
		}
		return 1
	}
	if a.CidrIP != b.CidrIP {
		if a.CidrIP < b.CidrIP {
			return -1
		}
		return 1
	}
	switch {
	case a.Port < b.Port:
		return -1
	case a.Port > b.Port:
		return 1
	}
	return 0
}

// Every recorded security group with the route that reaches it. A group's
// records share one route; where a legacy record lacks a field another
// record has, the field is taken from that record.
func recordedSecurityGroups(storeArg Ec2GrantStore) (map[string]Ec2GrantRoute, error) {
	groups, err := storeArg.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
		// Records are visited in key order, as Rust's `BTreeMap` yields them,
		// because the first record to name a field decides it.
		keys := make([]Ec2GrantKey, 0, len(records))
		for key := range records {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, ec2GrantKeyCompare)
		groups := map[string]Ec2GrantRoute{}
		for _, key := range keys {
			record := records[key]
			route := groups[record.Key.SecurityGroupID]
			route.FillFrom(&record.Route)
			groups[record.Key.SecurityGroupID] = route
		}
		return groups, nil
	})
	if err != nil {
		return nil, err
	}
	return groups.(map[string]Ec2GrantRoute), nil
}

// sortedSecurityGroups is the group ids of groups in `BTreeMap` order.
func sortedSecurityGroups(groups map[string]Ec2GrantRoute) []string {
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// addReconcileReport is the field-wise sum Rust's callers write out.
func addReconcileReport(total *ReconcileReport, report ReconcileReport) {
	total.RevokedRules += report.RevokedRules
	total.DroppedRecords += report.DroppedRecords
	total.ResolvedInstalled += report.ResolvedInstalled
	total.RemainingPending += report.RemainingPending
}

type grantReconcileResult struct {
	report ReconcileReport
	err    error
}

// Live-safe EC2 grant reconciliation across every recorded security group.
//
// Uses [`Ec2GrantManager::reconcile_group`], which never prunes active users
// against an external snapshot, so concurrent Moves admitted after startup
// cannot have their active grants revoked.
func ReconcileEC2GrantsLive(storeArg Ec2GrantStore, clientArg Ec2SecurityGroupClient, daemonInstanceID string) (ReconcileReport, error) {
	securityGroups, err := recordedSecurityGroups(storeArg)
	if err != nil {
		return ReconcileReport{}, err
	}
	manager := NewEc2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient](storeArg, clientArg, daemonInstanceID, DefaultEc2GrantConfig())
	// A stalled profile must not block cleanup in another group. The store
	// serializes ownership changes and each group orders its own AWS calls.
	tasks := make([]*core.JoinHandle[grantReconcileResult], 0, len(securityGroups))
	for _, sg := range sortedSecurityGroups(securityGroups) {
		route := securityGroups[sg]
		tasks = append(tasks, core.Spawn(func() grantReconcileResult {
			report, err := manager.ReconcileGroup(sg, &route)
			return grantReconcileResult{report, err}
		}))
	}
	var total ReconcileReport
	var failures []error
	for _, task := range tasks {
		result, err := task.Join(context.Background())
		if err != nil {
			failures = append(failures, err)
		} else if result.err != nil {
			failures = append(failures, result.err)
		} else {
			addReconcileReport(&total, result.report)
		}
	}
	return total, errors.Join(failures...)
}

// The retry delays of both background loops: Rust starts at 5 seconds and
// doubles up to 300.
const (
	moveBackgroundInitialBackoff = 5 * time.Second
	moveBackgroundMaxBackoff     = 300 * time.Second
)

// spawnMoveBackground runs loop as a spawned task, like Rust's
// `mj_core::runtime::spawn`. The task's panic is reported by `core.Spawn`'s
// handle, which nothing awaits, so it is logged here instead of dropped.
func spawnMoveBackground(task string, loop func()) {
	core.Spawn(func() struct{} {
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("background task panicked", "task", task, "panic", p.Error(), "stack", p.Stack)
			}
		}()
		loop()
		return struct{}{}
	})
}

// Synchronously prune stale pre-crash Move users from `ec2_move_grants` (pure
// local SQLite, before live Move admission opens), then spawn a background
// exponential-backoff retry task running live-safe reconciliation
// (`reconcile_ec2_grants_live`) for any unresolved grants.
//
// Per `AGENTS.md`, the background task does NOT hold daemon handoff admission
// and never prunes users against a startup snapshot, so new Moves admitted
// concurrently keep their grants intact.
func SpawnEC2GrantReconcileBackground(ctx context.Context, activeOperationIDs map[string]struct{}) {
	if _, err := PruneStaleEC2GrantUsers(&SqliteEc2GrantStore{}, activeOperationIDs); err != nil {
		slog.Warn("could not prune stale EC2 Move grant users at startup", "error", err)
	}
	daemonInstanceID, err := store.DaemonInstanceID()
	if err != nil {
		slog.Warn("could not load daemon_instance_id for EC2 Move grant reconciliation", "error", err)
		return
	}
	spawnMoveBackground("EC2 Move grant reconciliation", func() {
		backoff := moveBackgroundInitialBackoff
		for {
			joined, joinErr := core.SpawnBlocking(func() grantReconcileResult {
				client := NewAwsEc2Client(ctx)
				report, err := ReconcileEC2GrantsLive(&SqliteEc2GrantStore{}, &client, daemonInstanceID)
				return grantReconcileResult{report, err}
			}).Join(ctx)
			if ctx.Err() != nil {
				return
			}
			switch {
			case joinErr != nil:
				slog.Warn("EC2 Move grant reconciliation task panicked", "error", joinErr)
				return
			case joined.err == nil && joined.report.RemainingPending == 0:
				slog.Debug("EC2 Move grant reconciliation settled",
					"revoked", joined.report.RevokedRules,
					"dropped", joined.report.DroppedRecords)
				return
			case joined.err == nil:
				slog.Info("EC2 Move grant reconciliation has unresolved grants; retrying",
					"remaining_pending", joined.report.RemainingPending,
					"backoff_secs", int64(backoff/time.Second))
			default:
				slog.Warn("EC2 Move grant reconciliation error; retrying",
					"error", joined.err,
					"backoff_secs", int64(backoff/time.Second))
			}
			if sleepWithContext(ctx, backoff) != nil {
				return
			}
			backoff = min(backoff*2, moveBackgroundMaxBackoff)
		}
	})
}

var moveKeyCleanupRunning atomic.Bool

type moveKeyCleanupGuard struct{}

// Rust: `Drop::drop`.
func (m *moveKeyCleanupGuard) Drop() {
	moveKeyCleanupRunning.Store(false)
}

// cleanupPendingMoveKeys tries once to revoke every key left on a finished Move
// and returns how many remain. A key is forgotten only when it was revoked, or
// when its EC2 instance is confirmed terminated. A host that left the
// configuration can still be running with the key installed, so it is retried.
func cleanupPendingMoveKeys(executor core.CommandExecutor, failures *core.FailureLog) (int, error) {
	operations, err := store.LoadMoveOperations()
	if err != nil {
		return 0, err
	}
	var pending []core.MoveOperation
	for _, operation := range operations {
		if !operation.IsActive() && len(operation.GrantedKeys) != 0 {
			pending = append(pending, operation)
		}
	}
	if len(pending) == 0 {
		return 0, nil
	}
	controller, err := ControllerLoad()
	if err != nil {
		return 0, err
	}
	remaining := 0
	for index := range pending {
		controller.CleanupMoveGrantedKeys(&pending[index], executor, failures)
		remaining += len(pending[index].GrantedKeys)
	}
	return remaining, nil
}

// Spawn a non-admitted background exponential-backoff retry task that revokes
// any ephemeral Move SSH credentials (`granted_keys`) left behind on finished
// or failed moves when a remote host was transiently unreachable.
//
// Only non-active (`Completed | Failed | Cancelled`) moves are touched so an
// in-flight transfer's keys are never revoked mid-stream. At most one loop
// runs per daemon; it exits once no non-active move has remaining keys.
func SpawnMoveKeyCleanupBackground() {
	if !moveKeyCleanupRunning.CompareAndSwap(false, true) {
		return
	}
	spawnMoveBackground("ephemeral Move SSH credential cleanup", func() {
		guard := moveKeyCleanupGuard{}
		defer guard.Drop()
		var failures core.FailureLog
		backoff := moveBackgroundInitialBackoff
		for {
			type outcome struct {
				remaining int
				err       error
			}
			joined, joinErr := core.SpawnBlocking(func() outcome {
				remaining, err := cleanupPendingMoveKeys(core.ProcessExecutor{}, &failures)
				return outcome{remaining, err}
			}).Join(context.Background())
			switch {
			case joinErr != nil:
				slog.Warn("ephemeral Move SSH credential cleanup task panicked", "error", joinErr)
				return
			case joined.err == nil && joined.remaining == 0:
				slog.Debug("ephemeral Move SSH credential cleanup settled")
				return
			case joined.err == nil:
				slog.Debug("ephemeral Move SSH credential cleanup has unreachable hosts; retrying",
					"remaining_keys", joined.remaining,
					"backoff_secs", int64(backoff/time.Second))
			default:
				slog.Log(context.Background(), failures.Level(joined.err), "ephemeral Move SSH credential cleanup error; retrying",
					"error", joined.err,
					"backoff_secs", int64(backoff/time.Second))
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, moveBackgroundMaxBackoff)
		}
	})
}
