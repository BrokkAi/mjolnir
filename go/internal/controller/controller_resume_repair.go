// Port of mj-controller/src/controller/resume/repair.rs.

// Resume never restores an archive over a retained environment.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func recoveryNoticeID(prefix string, source restoreSourceId) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs recovery_notice_id")
}

// Installation is a completed action under the lifecycle owner, not another
// platform/build probe against a second snapshot of the same target.
type retainedWorker interface{ isRetainedWorker() }

type retainedWorkerLive struct{}

type retainedWorkerMissing struct{}

type retainedWorkerInstalled struct {
	value *string
}

type retainedWorkerReserved struct {
	v0 *core.UpgradeWork
	v1 *string
}

func (retainedWorkerLive) isRetainedWorker()      {}
func (retainedWorkerMissing) isRetainedWorker()   {}
func (retainedWorkerInstalled) isRetainedWorker() {}
func (retainedWorkerReserved) isRetainedWorker()  {}

var repair = workerRestartMessages{Stop: "stop the failed session worker for repair", Replace: "install the worker for repair", Start: "start the repaired session worker", Connect: "reconnect the retained session journal", ProjectMemory: "project memory sync unavailable after repair", NativeSession: "wait for the retained native session"}

// The target kept this session's files but its harness no longer holds the
// native conversation, and no recovery copy can replace it.
//
// The message is the operator's next step; a caller that persists it must
// keep the whole sentence, because retrying Resume cannot make it succeed.
type missingNativeHistoryError struct {
	value string
}

// Rust: `MissingNativeHistoryError::new`.
func newMissingNativeHistoryError(message string) missingNativeHistoryError {
	panic("unported: mj-controller/src/controller/resume/repair.rs MissingNativeHistoryError::new")
}

// Rust: `Display::fmt`.
func (m *missingNativeHistoryError) Error() string {
	panic("unported: mj-controller/src/controller/resume/repair.rs MissingNativeHistoryError::fmt")
}

// Whether `error` says the harness lost this session's native conversation.
// A worker reports it on startup, so it can arrive wrapped in the command or
// lifecycle context that carried it here.
func isMissingNativeHistoryError(errorArg error) bool {
	panic("unported: mj-controller/src/controller/resume/repair.rs is_missing_native_history_error")
}

func harnessDisplayName(controller *Controller, record *core.SessionRecord) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs harness_display_name")
}

func survivingCheckout(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (string, bool) {
	panic("unported: mj-controller/src/controller/resume/repair.rs surviving_checkout")
}

func withoutCheckpointMessage(controller *Controller, record *core.SessionRecord, backend *core.TargetsTargetLocator) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs without_checkpoint_message")
}

func mismatchedCheckpointMessage(controller *Controller, record *core.SessionRecord, backend *core.TargetsTargetLocator, archivedNative string) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs mismatched_checkpoint_message")
}

// Release a dispatch hold that no fenced Move owns, after a Move or a
// settled failure left it behind. A hold whose record is missing or settled
// is dropped; a started hold no Move names stays for its real owner.
func releaseOrphanedInPlaceHold(ctx context.Context, sessionID string, relay *sessionruntime.StandaloneSession) (bool, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs release_orphaned_in_place_hold")
}

// Reopen the worker's sub-agent queue after a Move left it closed. An older
// worker started without the queue answers `InvalidRequest`; there is no gate
// to reopen, so that answer is success.
func reopenSubagentAdmissionForRepair(ctx context.Context, relay *sessionruntime.StandaloneSession) error {
	panic("unported: mj-controller/src/controller/resume/repair.rs reopen_subagent_admission_for_repair")
}

// Whether this repaired relay exposes the sub-agent request queue and can
// reopen it.
func (c *Controller) repairCanReopenSubagentAdmission(sessionID string, relay *sessionruntime.StandaloneSession) bool {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::repair_can_reopen_subagent_admission")
}

// Reconcile one in-place Move against a retained worker before publishing
// it as ready. Resume is the person's explicit repair, so it settles what
// the Move left behind instead of leaving a fence no lifecycle owns.
func (c *Controller) reconcileInPlaceMoveForRepair(ctx context.Context, sessionID string, relay *sessionruntime.StandaloneSession, executor core.CommandExecutor) (core.ManagedSessionSnapshot, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::reconcile_in_place_move_for_repair")
}

func (c *Controller) repairExistingEnvironment(ctx context.Context, sessionID string, workerState retainedWorker, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::repair_existing_environment")
}

// Record a missing-native-history refusal before its caller returns it,
// so `mj sessions`, the TUI, and Web show the operator instruction even
// when the error stops here.
func (c *Controller) persistMissingNativeHistory(sessionID string, message string) (error, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::persist_missing_native_history")
}

func (c *Controller) recoverMissingParentData(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::recover_missing_parent_data")
}

func (c *Controller) finishParentRecoveryNotice(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, root string, discardQueue bool, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession) (bool, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::finish_parent_recovery_notice")
}

func (c *Controller) recoverMissingCheckout(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor, selection *restoreSelection) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::recover_missing_checkout")
}

// The parent's queue and frontier, from the daemon's projection when it has
// one, with the queued mailbox wakes it could not restore. The projection
// keeps no payload for a queued wake, and the worker that held it is gone:
// take it from the recovery copy when that holds it, and otherwise leave the
// wake out. The caller reports those once its restore has succeeded.
func currentParentProjection(sessionID string, archived *core.CanonicalSessionSnapshot, queuePolicy checkpoint.QueueRestorePolicy) (core.CanonicalSessionSnapshot, []string, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs current_parent_projection")
}

// Tell the person which queued mailbox wakes a recovered parent left out.
func reportLostWakes(executor core.CommandExecutor, sessionID string, lost []string) {
	panic("unported: mj-controller/src/controller/resume/repair.rs report_lost_wakes")
}

func (c *Controller) recoverParentRuntimeFromStore(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::recover_parent_runtime_from_store")
}
