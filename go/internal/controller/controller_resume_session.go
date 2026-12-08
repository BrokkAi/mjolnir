// Port of mj-controller/src/controller/resume.rs (resume itself).

// Resume brings a stopped, lost or retryable session back from its recovery
// copy on any configured profile and target, and rolls the attempt back when
// it fails.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Resume a stopped logical session on any configured profile and
// target. Cross-harness resume restores Git and canonical history, starts
// a fresh native session, and supplies the prior transcript as its first
// context turn.
func (c *Controller) ResumeSessionWithOptions(ctx context.Context, sessionID string, profileID string, targetID string, additionalMounts *[]core.AdditionalMount, resourceAllocation core.SessionResourceAllocation) (core.MaterializedSession, error) {
	return c.ResumeSessionWithOptionsAndQueueDisposition(ctx, sessionID, profileID, targetID, additionalMounts, resourceAllocation, false)
}

func (c *Controller) ResumeSessionWithOptionsAndQueueDisposition(ctx context.Context, sessionID string, profileID string, targetID string, additionalMounts *[]core.AdditionalMount, resourceAllocation core.SessionResourceAllocation, discardQueue bool) (core.MaterializedSession, error) {
	return c.ResumeSessionControlled(
		ctx,
		sessionID,
		profileID,
		targetID,
		store.SessionResumeOptions{
			AdditionalMounts:   additionalMounts,
			ResourceAllocation: resourceAllocation,
			DiscardQueue:       discardQueue,
		},
		core.ProcessExecutor{},
	)
}

func (c *Controller) ResumeSessionControlled(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, executor core.CommandExecutor) (core.MaterializedSession, error) {
	return c.ResumeSessionControlledWithRepositoryPreflight(ctx, sessionID, profileID, targetID, options, nil, executor)
}

func (c *Controller) ResumeSessionControlledWithRepositoryPreflight(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, executor core.CommandExecutor) (core.MaterializedSession, error) {
	return c.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
		ctx,
		sessionID,
		profileID,
		targetID,
		options,
		repositoryPreflight,
		executor,
		func() {},
	)
}

func (c *Controller) ResumeSessionControlledWithRepositoryPreflightAndAdmission(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	return c.ResumeSessionWithConfirmedLoss(
		ctx,
		sessionID,
		profileID,
		targetID,
		options,
		repositoryPreflight,
		nil,
		executor,
		onAccepted,
	)
}

func (c *Controller) ResumeSessionWithConfirmedLoss(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, loss *ConfirmedTargetLoss, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	return c.resumeSessionWithOrigin(
		ctx,
		sessionID,
		profileID,
		targetID,
		options,
		repositoryPreflight,
		nil,
		loss,
		executor,
		onAccepted,
	)
}

func (c *Controller) resumeSessionForCrossTargetMove(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) (core.MaterializedSession, error) {
	sessionID := operation.Selection.SessionID
	if operation.Selection.ProfileID == nil {
		return core.MaterializedSession{}, errors.New("move profile is unresolved")
	}
	profileID := *operation.Selection.ProfileID
	if operation.Selection.TargetTemplateID == nil {
		return core.MaterializedSession{}, errors.New("move target is unresolved")
	}
	targetID := *operation.Selection.TargetTemplateID
	return c.resumeSessionWithOrigin(
		ctx,
		sessionID,
		profileID,
		targetID,
		store.SessionResumeOptions{
			AdditionalMounts:   nil,
			ResourceAllocation: nil,
			DiscardQueue:       true,
		},
		nil,
		operation,
		nil,
		executor,
		func() {},
	)
}

// Retire the store fence of an in-place Move whose environment is gone
// or has been replaced by a full restore. A fresh target cannot carry the
// old worker's hold.
func (c *Controller) retireDeadInPlaceMove(sessionID string, reason string) error {
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return err
	}
	if operation == nil {
		return nil
	}
	if !core.MayRetireDeadInPlace(operation) {
		return nil
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindFenceAborted})
	if err := store.ClearPendingRetiredLogin(sessionID, operation.OperationID); err != nil {
		return err
	}
	core.MoveMachineStep(operation, core.MoveMachineEventDeadInPlaceRetired(reason))
	operation.UpdatedAt = now()
	if err := store.SaveMoveOperation(operation); err != nil {
		return err
	}
	RestoreMoveQueueHold(operation)
	return nil
}

func (c *Controller) resumeSessionWithOrigin(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, moveOperation *core.MoveOperation, loss *ConfirmedTargetLoss, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_origin")
}

func (c *Controller) resumeRuntimeHasBootOwner(sessionID string) (bool, error) {
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return false, errors.New("resume session disappeared")
	}
	if record.State == core.SessionStateRunning {
		return true, nil
	}
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return false, err
	}
	return intent != nil && record.Target != nil && reflect.DeepEqual(record.Target, intent.Target), nil
}

func (c *Controller) recordFreshManagedCloneHead(sessionID string, freshHead string) error {
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	if record.ManagedWorktree == nil {
		return errors.New("fresh managed clone has no worktree record")
	}
	if record.ManagedWorktree.Kind != core.ManagedCheckoutKindClone {
		return errors.New("fresh managed clone head belongs to a non-clone checkout")
	}
	// Copy on write: the checkout descriptor may be shared with a snapshot.
	worktree := *record.ManagedWorktree
	worktree.BaseCommit = &freshHead
	record.ManagedWorktree = &worktree
	// accept_resumed_session persisted the old checkout before the clone
	// was recreated; publish the new baseline in the same durable record.
	return store.SaveResumedSession(record, nil)
}

func (c *Controller) keepStartedResumeAfterFailure(sessionID string, errorArg error) (error, error) {
	// The durable boot owner is admitted before launch. An unacknowledged
	// start can already be serving work, so its files are no longer a
	// disposable archive reconstruction, even before Running is published.
	missingNativeHistory := isMissingNativeHistoryError(errorArg)
	var detail string
	if missingNativeHistory {
		// The worker kept the session, checkout, and transcript. Retrying
		// Resume cannot restore a native conversation the harness no
		// longer has, so keep the operator instruction whole.
		detail = workerstaging.FailureLine(errorArg)
	} else {
		detail = fmt.Sprintf(
			"Resume failed after parent startup: %s. The current environment and history were kept; retry Resume to reconnect it.",
			workerstaging.FailureLine(errorArg),
		)
	}
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return nil, errors.New("resume session disappeared")
	}
	record.State = core.SessionStateError
	record.UpdatedAt = now()
	lastError := detail
	record.LastError = &lastError
	if err := store.SaveLifecycleSession(record); err != nil {
		return nil, err
	}
	if missingNativeHistory {
		return errorArg, nil
	}
	return fmt.Errorf("%s: %w", detail, errorArg), nil
}

// Go: ctx carries the worker permit that Rust reads from its task-local
// owner; the target teardown below requires it. The first result is Rust's
// `Ok(error)`, the second its `Err`.
func (c *Controller) RollbackFailedResume(ctx context.Context, sessionID string, previous *core.SessionRecord, sourceEnvironment *store.EnvironmentRecord, recreatedManagedWorktree bool, errorArg error, executor core.CommandExecutor) (error, error) {
	hasBootOwner, err := c.resumeRuntimeHasBootOwner(sessionID)
	if err != nil {
		return nil, err
	}
	if hasBootOwner {
		return c.keepStartedResumeAfterFailure(sessionID, errorArg)
	}
	shared := c.State.Sessions.GetShared(sessionID)
	if shared == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	current := *shared
	// An environment that still has its original runtime is not owned by
	// this attempt. A new generation or a previously empty placement is.
	var cleanup error
	if current.Target != nil {
		attemptOwnsTarget := sourceEnvironment == nil ||
			sourceEnvironment.Placement.Target == nil ||
			sourceEnvironment.Phase == store.EnvironmentPhaseReclaimed ||
			!reflect.DeepEqual(current.Target, previous.Target)
		if !attemptOwnsTarget {
			environment, err := store.SessionEnvironment(sessionID)
			if err != nil {
				return nil, err
			}
			attemptOwnsTarget = environment == nil || environment.ID != sourceEnvironment.ID
		}
		if attemptOwnsTarget {
			cleanup = removeRuntimePreservingWorkspace(
				ctx,
				&current,
				&c.Config,
				core.CancellableProcessExecutorWithTimeout(15*time.Second),
			)
		}
	}
	// A failed target teardown may leave its harness writing. Keep its
	// checkout intact until a later retry proves the process is stopped.
	var worktreeCleanup error
	if cleanup == nil {
		currentCheckout, err := c.State.Checkout(sessionID)
		if err != nil {
			return nil, err
		}
		currentWorktree := currentCheckout.ManagedWorktree()
		previousCheckout, err := c.State.CheckoutForRecord(sessionID, previous)
		if err != nil {
			return nil, err
		}
		previousWorktree := previousCheckout.ManagedWorktree()
		var cleanupCheckout *core.ManagedWorktree
		var branch BranchDisposition
		switch {
		case previousWorktree != nil && recreatedManagedWorktree:
			cleanupCheckout, branch = previousWorktree, BranchDispositionKeep
		case currentWorktree != nil && previousWorktree != nil && reflect.DeepEqual(currentWorktree, previousWorktree):
		case currentWorktree != nil:
			cleanupCheckout, branch = currentWorktree, BranchDispositionDelete
		}
		if cleanupCheckout != nil {
			environments, err := store.CheckoutEnvironments(cleanupCheckout)
			if err != nil {
				return nil, err
			}
			var owners []store.EnvironmentRecord
			for _, environment := range environments {
				if environment.OwnerSessionID == sessionID && environment.Phase != store.EnvironmentPhaseReclaimed {
					owners = append(owners, environment)
				}
			}
			if len(owners) != 1 {
				return nil, errors.New("resume rollback lost its exact checkout owner")
			}
			_, _, worktreeCleanup = retireOwnedEnvironment(
				ctx,
				owners[0],
				&c.Config,
				core.CancellableProcessExecutorWithTimeout(15*time.Second),
				branch,
				CheckoutDispositionRemove,
			)
		}
	}
	var cleanupFailures []string
	for _, failure := range []error{cleanup, worktreeCleanup} {
		if failure != nil {
			cleanupFailures = append(cleanupFailures, alternateErrorText(failure))
		}
	}
	cleanupError := strings.Join(cleanupFailures, "; ")
	if cleanupError != "" {
		slog.Warn("resume rollback cleanup reported failures", "session_id", sessionID, "error", cleanupError)
	}
	// The session's error is one line; a worker's diagnostic dump goes to
	// the log (R8-2).
	original := workerstaging.FailureLine(errorArg)
	detail := alternateErrorText(errorArg)
	if detail != original {
		slog.Warn("resume failed", "session_id", sessionID, "error", detail)
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	currentOwnsManagedCheckout := checkout.ManagedWorktree() != nil
	rollbackClean := cleanupError == ""
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	var cleanupErrorText *string
	if cleanupError != "" {
		cleanupErrorText = &cleanupError
	}
	failure := applyFailedResumeRollbackWithOwnership(record, previous, currentOwnsManagedCheckout, original, cleanupErrorText)
	// Rollback restores only resources owned by this attempt, preserving
	// client edits committed while provisioning was in flight.
	if rollbackClean && sourceEnvironment != nil {
		if err := store.RestoreResumedSession(c.State.Sessions.GetShared(sessionID), sourceEnvironment.ID); err != nil {
			return nil, err
		}
	} else {
		if err := store.SaveResumedSession(c.State.Sessions.GetShared(sessionID), nil); err != nil {
			return nil, err
		}
	}
	latest, err := store.LoadSessionRecord(sessionID)
	if err != nil {
		return nil, err
	}
	if latest == nil {
		return nil, errors.New("resumed session disappeared")
	}
	record = c.State.Sessions.GetMut(sessionID)
	record.ResourceAllocation = latest.ResourceAllocation
	record.AdditionalMounts = latest.AdditionalMounts
	return failure, nil
}

func worktreeCleanupNotice(worktreeRoot string, errorArg error) string {
	return fmt.Sprintf(
		"Mjolnir could not remove the worktree at %s: %s. Remove it with `git worktree remove --force %s`.",
		worktreeRoot,
		alternateErrorText(errorArg),
		worktreeRoot,
	)
}

func applyFailedResumeRollbackWithOwnership(current *core.SessionRecord, previous *core.SessionRecord, currentOwnsManagedCheckout bool, originalError string, cleanupError *string) error {
	if cleanupError == nil {
		*current = *previous
		if previous.State == core.SessionStateClosing && previous.Target != nil {
			// Cross-target Move retained the source environment across
			// destination provisioning: preserve `Closing` + source target
			// so the Move failure handler can restart the source agent in
			// place.
			current.State = core.SessionStateClosing
		} else {
			current.State = core.SessionStateStopped
			current.Target = nil
		}
		current.UpdatedAt = now()
		lastError := "resume failed: " + originalError
		current.LastError = &lastError
		return errors.New(originalError)
	}
	failure := fmt.Sprintf("%s; cleanup of the partial resume target failed: %s", originalError, *cleanupError)
	// Keep the exact partial target and checkout ownership until
	// cleanup succeeds; the harness may still be writing there.
	// A container conversion has no new managed host checkout, so
	// retain the original host checkout that it has not retired yet.
	if !currentOwnsManagedCheckout {
		// Restore the persisted fields as a snapshot. The State-level
		// checkout derivation decides whether this record owns them.
		current.ProjectDirectory = cloneOptionalString(previous.ProjectDirectory)
		if previous.ManagedWorktree == nil {
			current.ManagedWorktree = nil
		} else {
			worktree := *previous.ManagedWorktree
			current.ManagedWorktree = &worktree
		}
		current.BundleID = previous.BundleID
		current.Project = previous.Project
	}
	current.State = core.SessionStateError
	current.UpdatedAt = now()
	lastError := "resume failed: " + failure
	current.LastError = &lastError
	return errors.New(failure)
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
	var queue *[]core.MaterializedQueuedPrompt
	if discardQueuedPrompts {
		prompts := transcript.MaterializedQueuedPromptsFromCanonical(canonicalSession.QueuedPrompts)
		queue = &prompts
	}
	advanced, err := store.AdvanceProjectionGenerationIfFrontier(
		sessionID,
		canonicalSession.EventFrontier,
		canonicalSession.EventFrontierDigest,
		queue,
	)
	if err != nil {
		slog.Warn("could not advance projection generation after a failed resume; rebuilding it from the archive",
			"session_id", sessionID, "error", alternateErrorText(err))
	} else if advanced {
		return
	}
	previousProjection, err := transcript.MaterializedSessionFromCanonical(sessionID, canonicalSession)
	if err != nil {
		slog.Error("could not rebuild the durable projection after a failed resume",
			"session_id", sessionID, "error", alternateErrorText(err))
		return
	}
	if err := store.SaveMaterializedSession(&previousProjection); err != nil {
		slog.Error("could not restore the durable projection after a failed resume",
			"session_id", sessionID, "error", alternateErrorText(err))
	}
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
	return stored == nil || stored.V0 != archiveFrontier || stored.V1 != archiveFrontierDigest
}

func restoreArchivePath(backend *core.TargetsTargetLocator, verifiedArchive string, remoteArchive string) string {
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		return verifiedArchive
	}
	return remoteArchive
}

func shouldUploadRestoreArchive(backend *core.TargetsTargetLocator) bool {
	return backend.Kind != core.TargetsTargetLocatorLocalBare
}
