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
	"strings"
	"sync"
	"time"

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
	return l10n.Msg("Move %s was interrupted before the destination took ownership and was rolled back to the source after upgrading. Run `mj move` again.", operationID)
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
			if recovered := recover(); recovered != nil {
				slog.Error("background task panicked", "task", task, "panic", recovered)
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

// moveKeyCleanupLoop is the daemon's one credential cleanup loop. A request
// that arrives while it runs makes it look once more before it ends, so a
// request is never lost to a loop that is just ending.
type moveKeyCleanupLoop struct {
	mu        sync.Mutex
	running   bool
	requested bool
	// Only the running loop uses cleanup.
	cleanup moveKeyCleanup
}

var daemonMoveKeyCleanup moveKeyCleanupLoop

// request reports whether the caller must start the loop.
func (l *moveKeyCleanupLoop) request() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running {
		l.requested = true
		return false
	}
	l.running = true
	l.cleanup.failures = core.FailureLog{}
	return true
}

// settle ends the loop unless there was another request.
func (l *moveKeyCleanupLoop) settle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running, l.requested = l.requested, false
	return !l.running
}

// moveKeyCleanup is what the credential cleanup remembers between passes.
type moveKeyCleanup struct {
	// failures is what this run of the loop reported.
	failures core.FailureLog
	// tried is the grants this daemon tried on hosts outside the configuration.
	tried []core.GrantedMoveKey
}

// pass tries to revoke every pending grant and returns how many to retry.
//
// A grant is forgotten only when it was revoked, or when its EC2 instance is
// confirmed terminated. A host that left the configuration may still be running
// with the key installed, so it is tried once and its grant stays in the store
// until the host is configured again or the next daemon starts.
//
// Recording a termination does not start a pass. A grant whose host left the
// configuration first can outlive its instance until the next pass, Move or
// daemon start; until then nothing contacts the host or logs about it.
func (m *moveKeyCleanup) pass(executor core.CommandExecutor) (int, error) {
	operations, err := store.LoadMoveOperations()
	if err != nil {
		return 0, err
	}
	operations = slices.DeleteFunc(operations, func(operation core.MoveOperation) bool {
		return operation.IsActive() || len(operation.GrantedKeys) == 0
	})
	if len(operations) == 0 {
		return 0, nil
	}
	controller, err := ControllerLoad()
	if err != nil {
		return 0, err
	}
	retry := 0
	for index := range operations {
		operation := &operations[index]
		attempt := moveKeyAttempt{cleanup: m, config: &controller.Config, sessionID: operation.Selection.SessionID}
		controller.CleanupMoveGrantedKeys(operation, executor, &attempt)
		retry += attempt.retry
	}
	return retry, nil
}

// moveKeyAttempt is what the cleanup loop decides about the grants of one Move.
// A foreground caller has none: it tries every grant and reports every failure.
type moveKeyAttempt struct {
	cleanup   *moveKeyCleanup
	config    *core.Config
	sessionID string
	// cause is the last failure reported.
	cause string
	// retry is how many grants the loop must try again.
	retry int
}

func (a *moveKeyAttempt) alreadyTried(key *core.GrantedMoveKey) bool {
	return a != nil && !moveKeyHostConfigured(key, a.config) &&
		slices.ContainsFunc(a.cleanup.tried, func(tried core.GrantedMoveKey) bool { return reflect.DeepEqual(tried, *key) })
}

// level is how loudly one failure to clean up key is logged.
func (a *moveKeyAttempt) level(key *core.GrantedMoveKey, message, failure string) slog.Level {
	if a == nil {
		return slog.LevelWarn
	}
	a.cause = failure
	if !moveKeyHostConfigured(key, a.config) {
		// failed reports it once, with the way to act on it.
		return slog.LevelDebug
	}
	return a.cleanup.failures.Level(strings.Join([]string{message, key.Host, key.Comment, failure}, "\n"))
}

// failed settles what happens to a grant whose host did not confirm its removal.
func (a *moveKeyAttempt) failed(key *core.GrantedMoveKey) {
	if a == nil {
		return
	}
	if moveKeyHostConfigured(key, a.config) {
		a.retry++
		return
	}
	a.cleanup.tried = append(a.cleanup.tried, *key)
	destination, authorizedKeys := key.Host, ""
	if key.SSHTarget != nil {
		destination = key.SSHTarget.Destination
	}
	if key.AuthorizedKeysPath != nil {
		authorizedKeys = *key.AuthorizedKeysPath
	}
	slog.Warn("could not confirm that a temporary Move SSH grant was removed from a host that left the configuration; it is tried again when the host is configured again or the daemon restarts. To remove it by hand, delete the line that ends with key_comment",
		"session_id", a.sessionID, "host", destination, "authorized_keys", authorizedKeys, "key_comment", key.Comment, "error", a.cause)
}

func moveKeyHostConfigured(key *core.GrantedMoveKey, config *core.Config) bool {
	if key.SSHTarget == nil {
		return sshHostConfigured(key.Host, config)
	}
	// Host can be the private address one EC2 host reaches another at.
	return sshTargetConfigured(key.SSHTarget, config)
}

// Spawn a non-admitted background exponential-backoff retry task that revokes
// any ephemeral Move SSH credentials (`granted_keys`) left behind on finished
// or failed moves when a remote host was transiently unreachable.
//
// Only non-active (`Completed | Failed | Cancelled`) moves are touched so an
// in-flight transfer's keys are never revoked mid-stream. At most one loop
// runs per daemon; it exits once no configured host has remaining keys, and
// starts again when the configuration gains a machine.
func SpawnMoveKeyCleanupBackground() {
	if !daemonMoveKeyCleanup.request() {
		return
	}
	spawnMoveBackground("ephemeral Move SSH credential cleanup", func() {
		cleanup := &daemonMoveKeyCleanup.cleanup
		backoff := moveBackgroundInitialBackoff
		for {
			type outcome struct {
				retry int
				err   error
			}
			joined, joinErr := core.SpawnBlocking(func() outcome {
				retry, err := cleanup.pass(core.ProcessExecutor{})
				return outcome{retry, err}
			}).Join(context.Background())
			switch {
			case joinErr != nil:
				slog.Warn("ephemeral Move SSH credential cleanup task panicked", "error", joinErr)
				if daemonMoveKeyCleanup.settle() {
					return
				}
			case joined.err == nil && joined.retry == 0:
				if daemonMoveKeyCleanup.settle() {
					slog.Debug("ephemeral Move SSH credential cleanup settled")
					return
				}
				continue
			case joined.err == nil:
				slog.Debug("ephemeral Move SSH credential cleanup has unreachable hosts; retrying",
					"remaining_keys", joined.retry,
					"backoff_secs", int64(backoff/time.Second))
			default:
				slog.Log(context.Background(), cleanup.failures.Level(joined.err.Error()), "ephemeral Move SSH credential cleanup error; retrying",
					"error", joined.err,
					"backoff_secs", int64(backoff/time.Second))
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, moveBackgroundMaxBackoff)
		}
	})
}
