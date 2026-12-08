// Port of mj-controller/src/controller/resume.rs (resume itself).

// Resume brings a stopped, lost or retryable session back from its recovery
// copy on any configured profile and target, and rolls the attempt back when
// it fails.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Resume a stopped logical session on any configured profile and
// target. Cross-harness resume restores Git and canonical history, starts
// a fresh native session, and supplies the prior transcript as its first
// context turn.
func (c *Controller) ResumeSessionWithOptions(ctx context.Context, sessionID string, profileID string, targetID string, additionalMounts *[]core.AdditionalMount, resourceAllocation core.SessionResourceAllocation) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_options")
}

func (c *Controller) ResumeSessionWithOptionsAndQueueDisposition(ctx context.Context, sessionID string, profileID string, targetID string, additionalMounts *[]core.AdditionalMount, resourceAllocation core.SessionResourceAllocation, discardQueue bool) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_options_and_queue_disposition")
}

func (c *Controller) ResumeSessionControlled(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_controlled")
}

func (c *Controller) ResumeSessionControlledWithRepositoryPreflight(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_controlled_with_repository_preflight")
}

func (c *Controller) ResumeSessionControlledWithRepositoryPreflightAndAdmission(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_controlled_with_repository_preflight_and_admission")
}

func (c *Controller) ResumeSessionWithConfirmedLoss(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, loss *ConfirmedTargetLoss, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_confirmed_loss")
}

func (c *Controller) resumeSessionForCrossTargetMove(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_for_cross_target_move")
}

// Retire the store fence of an in-place Move whose environment is gone
// or has been replaced by a full restore. A fresh target cannot carry the
// old worker's hold.
func (c *Controller) retireDeadInPlaceMove(sessionID string, reason string) error {
	panic("unported: mj-controller/src/controller/resume.rs Controller::retire_dead_in_place_move")
}

func (c *Controller) resumeSessionWithOrigin(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, moveOperation *core.MoveOperation, loss *ConfirmedTargetLoss, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_origin")
}

func (c *Controller) resumeRuntimeHasBootOwner(sessionID string) (bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_runtime_has_boot_owner")
}

func (c *Controller) recordFreshManagedCloneHead(sessionID string, freshHead string) error {
	panic("unported: mj-controller/src/controller/resume.rs Controller::record_fresh_managed_clone_head")
}

func (c *Controller) keepStartedResumeAfterFailure(sessionID string, errorArg error) (error, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::keep_started_resume_after_failure")
}

func (c *Controller) RollbackFailedResume(sessionID string, previous *core.SessionRecord, sourceEnvironment *store.EnvironmentRecord, recreatedManagedWorktree bool, errorArg error, executor core.CommandExecutor) (error, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::rollback_failed_resume")
}

func worktreeCleanupNotice(worktreeRoot string, errorArg error) string {
	panic("unported: mj-controller/src/controller/resume.rs worktree_cleanup_notice")
}

func applyFailedResumeRollbackWithOwnership(current *core.SessionRecord, previous *core.SessionRecord, currentOwnsManagedCheckout bool, originalError string, cleanupError *string) error {
	panic("unported: mj-controller/src/controller/resume.rs apply_failed_resume_rollback_with_ownership")
}

// Put the durable projection back to the archived one after a failed resume
// or in-place swap.
//
// The attempt can have changed it two ways: a rebuild from the archive, and
// the events of the worker it started, which the controller projects while it
// waits for the harness. Either leaves the stored frontier somewhere other
// than the archive's, so the frontier decides, and the failed attempt leaves
// no lines in the transcript for the next one to add to. A projection still
// at the archived frontier only needs its queue back when the attempt
// discarded it.
func restoreProjectionAfterFailedResume(sessionID string, canonicalSession *core.CanonicalSessionSnapshot, discardQueuedPrompts bool) {
	panic("unported: mj-controller/src/controller/resume.rs restore_projection_after_failed_resume")
}

// Whether a resume has to rebuild the durable projection from its archive.
//
// The projection is a deterministic fold of the relay event chain, so a stored
// projection standing at the archive's frontier *and* carrying the archive's
// frontier digest already holds the archived content: same chain, same
// ordinal, same result. Anything else - no stored row, a different ordinal, a
// different digest, or a frontier that could not be read - rebuilds.
func projectionRebuildRequired(stored *struct {
	V0 uint64
	V1 string
}, archiveFrontier uint64, archiveFrontierDigest string) bool {
	panic("unported: mj-controller/src/controller/resume.rs projection_rebuild_required")
}

func restoreArchivePath(backend *core.TargetsTargetLocator, verifiedArchive string, remoteArchive string) string {
	panic("unported: mj-controller/src/controller/resume.rs restore_archive_path")
}

func shouldUploadRestoreArchive(backend *core.TargetsTargetLocator) bool {
	panic("unported: mj-controller/src/controller/resume.rs should_upload_restore_archive")
}
