// Port of mj-controller/src/controller/move_session/recovery.rs.

// Ownership classification and startup recovery for current (rev 148+) and
// legacy (pre-148) `MoveOperation` records, plus EC2 grant and SSH key
// reconciliation.

package controller

import (
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	panic("unported: mj-controller/src/controller/move_session/recovery.rs classify_move_ownership")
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
	panic("unported: mj-controller/src/controller/move_session/recovery.rs classify_legacy_move_ownership")
}

// Notice emitted when a legacy pre-148 source-owned Move is rolled back on
// startup after upgrading to rev 148+.
func LegacySourceRollbackNotice(operationID string) string {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs legacy_source_rollback_notice")
}

// Best-effort local cleanup of ephemeral Move private key and known_hosts
// files recorded in `MoveOperation::granted_keys`.
func CleanupLocalMoveKeyFiles(keys []core.GrantedMoveKey) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs cleanup_local_move_key_files")
}

func removeIfExists(path string) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs remove_if_exists")
}

// Prune dead pre-crash Move users from `ec2_move_grants` in one local SQLite
// transaction before live Move admission opens.
//
// Any `External` grant left with zero users is dropped immediately; any
// `Installed`/`Installing`/`Removing` grant left with zero users remains in
// the table with an empty user set so [`reconcile_ec2_grants_live`] can revoke
// it safely alongside live Move admissions.
func PruneStaleEC2GrantUsers(storeArg Ec2GrantStore, activeOperationIDs map[string]struct{}) (int, error) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs prune_stale_ec2_grant_users")
}

// Every recorded security group with the route that reaches it. A group's
// records share one route; where a legacy record lacks a field another
// record has, the field is taken from that record.
func recordedSecurityGroups(storeArg Ec2GrantStore) (map[string]Ec2GrantRoute, error) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs recorded_security_groups")
}

// Live-safe EC2 grant reconciliation across every recorded security group.
//
// Uses [`Ec2GrantManager::reconcile_group`], which never prunes active users
// against an external snapshot, so concurrent Moves admitted after startup
// cannot have their active grants revoked.
func ReconcileEC2GrantsLive(storeArg Ec2GrantStore, clientArg Ec2SecurityGroupClient, daemonInstanceID string) (ReconcileReport, error) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs reconcile_ec2_grants_live")
}

// Reconcile EC2 Move security-group grants at daemon startup against the set
// of still-active Move operation IDs.
func ReconcileEC2GrantsStartup(storeArg Ec2GrantStore, clientArg Ec2SecurityGroupClient, daemonInstanceID string, activeOperationIDs map[string]struct{}) (ReconcileReport, error) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs reconcile_ec2_grants_startup")
}

// Synchronously prune stale pre-crash Move users from `ec2_move_grants` (pure
// local SQLite, before live Move admission opens), then spawn a background
// exponential-backoff retry task running live-safe reconciliation
// (`reconcile_ec2_grants_live`) for any unresolved grants.
//
// Per `AGENTS.md`, the background task does NOT hold daemon handoff admission
// and never prunes users against a startup snapshot, so new Moves admitted
// concurrently keep their grants intact.
func SpawnEC2GrantReconcileBackground(activeOperationIDs map[string]struct{}) {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs spawn_ec2_grant_reconcile_background")
}

// unported value: std::sync::atomic::AtomicBool::new(false)
var moveKeyCleanupRunning atomic.Bool

type moveKeyCleanupGuard struct{}

// Rust: `Drop::drop`.
func (m *moveKeyCleanupGuard) Drop() {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs MoveKeyCleanupGuard::drop")
}

// Spawn a non-admitted background exponential-backoff retry task that revokes
// any ephemeral Move SSH credentials (`granted_keys`) left behind on finished
// or failed moves when a remote host was transiently unreachable.
//
// Only non-active (`Completed | Failed | Cancelled`) moves are touched so an
// in-flight transfer's keys are never revoked mid-stream. At most one loop
// runs per daemon; it exits once no non-active move has remaining keys.
func SpawnMoveKeyCleanupBackground() {
	panic("unported: mj-controller/src/controller/move_session/recovery.rs spawn_move_key_cleanup_background")
}
