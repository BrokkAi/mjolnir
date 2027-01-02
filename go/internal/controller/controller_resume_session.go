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
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
		nil,
		LifecycleWorker{},
		// Restart recovery finishes work already accepted.
		nil,
	)
}

// SizelessDefault is the allocation the caller already decided for a
// session with no requested or stored size — the daemon resume path
// resolves it once at capacity admission (clamped to the destination
// host's latest totals) and reserves exactly it, so provisioning here
// uses that decision instead of re-reading capacity and possibly
// resolving a larger size than the lease holds. Nil is only for callers
// that make no admission decision (restart recovery, tests): the resume
// then resolves the destination default itself, unclamped.
//
// Classification is what the daemon found when it classified the recorded
// target, or nil when it did not classify it. Only a confirmed loss lets a
// remote raw checkout convert; any other answer is refused in its own words.
func (c *Controller) ResumeSessionWithConfirmedLoss(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, classification TargetLossClassification, executor core.CommandExecutor, onAccepted func(), sizelessDefault core.SessionResourceAllocation, prep LifecycleWorker, accountHolds AccountHolds) (core.MaterializedSession, error) {
	return c.resumeSessionWithOrigin(
		ctx,
		sessionID,
		profileID,
		targetID,
		options,
		repositoryPreflight,
		nil,
		classification,
		executor,
		onAccepted,
		sizelessDefault,
		prep,
		accountHolds,
	)
}

func (c *Controller) resumeSessionForCrossTargetMove(ctx context.Context, operation *core.MoveOperation, machineFingerprint string, executor core.CommandExecutor) (core.MaterializedSession, error) {
	sessionID := operation.Selection.SessionID
	if operation.Selection.ProfileID == nil {
		return core.MaterializedSession{}, errors.New("move profile is unresolved")
	}
	profileID := *operation.Selection.ProfileID
	if operation.Selection.TargetTemplateID == nil {
		return core.MaterializedSession{}, errors.New("move target is unresolved")
	}
	targetID := *operation.Selection.TargetTemplateID
	// A Move's sealed selection already carries the size prepare resolved
	// (clamped when a reading was available then), so this resume needs no
	// host limits of its own.
	return c.resumeSessionWithOrigin(
		ctx,
		sessionID,
		profileID,
		targetID,
		store.SessionResumeOptions{
			MachineFingerprint: machineFingerprint,
			DiscardQueue:       true,
		},
		nil,
		operation,
		nil,
		executor,
		func() {},
		nil,
		LifecycleWorker{},
		// Move preparation and confirmation already asked.
		nil,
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
	// Aborting the fence can erase the evidence of a committed switch.
	// An unfenced terminal outcome already had its own settlement.
	notice := core.NoInPlaceMoveNotice
	if (operation.IsActive() || operation.InPlaceState.IsFenced()) && operation.InPlaceState.DestinationCommitted() {
		notice = core.InPlaceMoveEnvironmentLost
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindFenceAborted})
	if err := store.ClearPendingRetiredLogin(sessionID, operation.OperationID); err != nil {
		return err
	}
	core.MoveMachineStep(operation, core.MoveMachineEventDeadInPlaceRetired(reason))
	operation.UpdatedAt = now()
	if err := store.SaveMoveOperationWithNotice(operation, notice); err != nil {
		return err
	}
	RestoreMoveQueueHold(operation)
	return nil
}

func (c *Controller) resumeSessionWithOrigin(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, moveOperation *core.MoveOperation, classification TargetLossClassification, executor core.CommandExecutor, onAccepted func(), sizelessDefault core.SessionResourceAllocation, prep LifecycleWorker, accountHolds AccountHolds) (core.MaterializedSession, error) {
	if err := c.EnsureSupportedOnWindowsTarget(sessionID, &targetID, "resume"); err != nil {
		return core.MaterializedSession{}, err
	}
	return store.Run(ctx, sessionID, "resume session with origin", executor, func(ctx context.Context) (core.MaterializedSession, error) {
		return c.resumeSessionWithOriginUnderPermit(ctx, sessionID, profileID, targetID, options, repositoryPreflight, moveOperation, classification, executor, onAccepted, sizelessDefault, prep, accountHolds)
	})
}

// A Move source captured before the session record changes for the
// destination: where the source worker lives and its keep directory.
type directMoveSource struct {
	machineID  *core.MachineID
	backend    core.TargetsTargetLocator
	workerRoot string
	keepDir    *string
}

// Resume must not start or replace a worker to find out whether Move still
// owns it. Only a read-only confirmation of container loss ends the Move.
func (c *Controller) settleMissingMoveContainer(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	starting, err := store.StartingParkedMoveID(sessionID)
	if err != nil || starting == "" {
		return err
	}
	missing, err := c.confirmedContainerMissing(ctx, sessionID, executor)
	if err != nil || !missing {
		return err
	}
	return c.recordMissingMoveContainer(ctx, sessionID)
}

// Rust: the body of `resume_session_with_origin`, run under the session's
// worker permit (`worker_lifecycle::run`).
// A Resume that launches a profile whose account is held (accountHolds) is
// refused before it is accepted. A live worker it reattaches launches nothing.
func (c *Controller) resumeSessionWithOriginUnderPermit(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, moveOperation *core.MoveOperation, classification TargetLossClassification, executor core.CommandExecutor, onAccepted func(), sizelessDefault core.SessionResourceAllocation, prep LifecycleWorker, accountHolds AccountHolds) (core.MaterializedSession, error) {
	var none core.MaterializedSession
	var loss *ConfirmedTargetLoss
	if lost, confirmed := classification.(TargetLossClassificationLost); confirmed {
		loss = lost.Value
	}
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return none, err
	}
	if err := owner.VerifyCachedTarget(&c.State); err != nil {
		return none, err
	}
	gate, _ := owner.Admission().GateAndSession()
	slot := gate.ProjectMemorySyncSlot(sessionID)
	syncExclusion, err := slot.Checkpoint(ctx)
	if err != nil {
		return none, err
	}
	defer syncExclusion.Release()
	// An in-place Move may settle in the middle of this Resume, which then
	// accepts earlier than its dispatch does; accept once.
	accepted := false
	accept := func() {
		if !accepted {
			accepted = true
			onAccepted()
		}
	}
	durable, err := loadDurableRepair(sessionID, &options)
	if err != nil {
		return none, err
	}
	// acceptRepair is the one place a Resume of a retained environment is
	// acknowledged. A durable Resume first records its row, so a daemon that
	// stops during the repair leaves it for the next daemon, and refuses
	// without acknowledging when the row cannot be recorded: a cancel won, or
	// the session no longer holds the environment this repair owns.
	acceptRepair := func() error {
		if accepted {
			return nil
		}
		if durable != nil {
			if err := durable.accept(sessionID); err != nil {
				return err
			}
		}
		accept()
		return nil
	}
	transferringWorkspace := moveOperation != nil
	if _, missing := classification.(TargetLossClassificationMissing); missing && !transferringWorkspace {
		if err := c.settleMissingMoveContainer(ctx, sessionID, executor); err != nil {
			return none, err
		}
	}
	storedMove, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return none, err
	}
	if !transferringWorkspace {
		if err := ValidateResumeMove(storedMove); err != nil {
			return none, err
		}
		if err := store.RequireNoStartingParkedMove(sessionID); err != nil {
			return none, err
		}
	}
	additionalMounts := options.AdditionalMounts
	resourceAllocation := options.ResourceAllocation
	discardQueue := options.DiscardQueue
	previousShared := c.State.Sessions.GetShared(sessionID)
	if previousShared == nil {
		return none, fmt.Errorf("unknown session %s", sessionID)
	}
	previous := *previousShared
	if durable.replaying() {
		// A committed in-place Move may have changed placement since acceptance.
		profileID, targetID = previous.LastProfile, previous.TargetTemplateID
	}
	// A disconnected Running session can repair its container without moving
	// workspaces. A replay already passed admission and the publication
	// transaction still validates the destination.
	if options.RebindWorkspaceID != nil && *options.RebindWorkspaceID != previous.WorkspaceID && !durable.replaying() {
		if err := store.ValidateResumableSessionWorkspaceAssignment(sessionID, *options.RebindWorkspaceID); err != nil {
			return none, err
		}
	}
	// A Move restores from the checkpoint it captured, not the record's own.
	withMoveCheckpoint := func(record core.SessionRecord) core.SessionRecord {
		if moveOperation != nil && moveOperation.Checkpoint != nil {
			checkpointCopy := *moveOperation.Checkpoint
			record.Checkpoint = &checkpointCopy
		}
		return record
	}
	// Validate before even a kept-target reopen can acknowledge the request.
	var replacement *PreparedDirectoryProject
	var edits *replacementEdits
	var selection restoreSelection
	if options.RestoreUncommittedEdits && options.ProjectDirectory == nil {
		return none, core.RefusalPreconditionf("--restore-uncommitted-edits requires --project-directory.")
	}
	var directoryChange *core.ResumeDirectoryLaunch
	published := durable.replaying() && durable.intent.Phase == store.SessionResumePhaseCheckoutPublished
	if options.ProjectDirectory != nil && !published {
		if transferringWorkspace || options.FromHostReplacement || options.RequireVerifiedMirror || loss != nil {
			return none, directoryReplacementRefusal()
		}
		original := c.MissingResumeDirectory(sessionID, targetID, executor)
		if original == "" {
			return none, directoryReplacementRefusal()
		}
		destination, _, err := c.ResolveAndClassifyProjectDirectory(targetID, *options.ProjectDirectory, executor)
		if err != nil {
			return none, err
		}
		replacement, err = PrepareDirectoryProject(c.Config.Targets[targetID], destination, executor)
		if err != nil {
			return none, err
		}
		var operationID string
		if durable != nil {
			operationID = durable.intent.OperationID
		} else {
			operationID, err = core.NewSessionID()
			if err != nil {
				return none, err
			}
		}
		if options.RestoreUncommittedEdits {
			// Select once, before even reopening a kept target. The rest of Resume
			// consumes this same native history, regardless of Git availability.
			source := withMoveCheckpoint(previous)
			selection, err = selectRestoreSourceContext(ctx, &source, &c.Config, restoreScopeNativeHistory, nil)
			if err != nil {
				return none, err
			}
			edits, err = c.prepareReplacementEdits(ctx, &source, targetID, replacement, &selection, executor)
			if err != nil {
				return none, err
			}
		}
		directoryChange = resumeDirectoryNotice(operationID, original, destination, edits)
	}
	// A stopped session whose target keeps a checkout no verified recovery
	// copy covers (StoppedCheckoutKept) resumes in that target, through the
	// repair of a failed session that keeps its environment. Any other
	// stopped target is retired before Resume restores a recovery copy.
	// A replay finds the kept target already reopened, in Error.
	reopenedKeptTarget := durable.reopenedKept()
	if !transferringWorkspace && previous.State == core.SessionStateStopped && previous.Target != nil {
		kept, err := c.StoppedCheckoutKept(ctx, &previous)
		if err != nil {
			return none, err
		}
		if kept {
			// Reopening acknowledges the request. Offer a choice first.
			if replacement == nil {
				if path := c.MissingResumeDirectory(sessionID, targetID, executor); path != "" {
					return none, missingResumeDirectoryRefusal(sessionID, path, nil)
				}
			}
			if err := c.reopenKeptTarget(&previous, profileID, targetID, executor, durable, options.CommitGrant); err != nil {
				return none, err
			}
			durable.reopened()
			accept()
			previous = *c.State.Sessions.GetShared(sessionID)
			reopenedKeptTarget = true
		}
	}
	if reopenedKeptTarget {
		// Ordinary kept-target repair stays in this pass. A surviving
		// parent with a missing checkout still needs a private replacement.
		prep.Request = nil
	}
	sourceRecord := withMoveCheckpoint(previous)
	var condition resumeEnvironment
	if !transferringWorkspace {
		condition = c.resumeRetainedEnvironment(ctx, &previous, targetID, loss, executor)
	}
	if durable.replaying() {
		switch condition.(type) {
		case resumeEnvironmentLiveWorker, resumeEnvironmentWorkerMissing, resumeEnvironmentParentDataMissing, resumeEnvironmentRetainedContainerMissing, resumeEnvironmentCheckoutMissing, resumeEnvironmentUnknown:
		default:
			// The accepted repair owns the retained environment it recorded.
			// One that is gone or replaced is not restored over or placed
			// afresh behind the person's back.
			return none, changedRetainedEnvironment()
		}
	}
	if reopenedKeptTarget {
		// The record is now a failed session that keeps its environment, so
		// only a repair of that environment may follow. Anything that would
		// restore a recovery copy over the kept target is a target that
		// changed under this Resume: say so and let the next Resume decide.
		switch condition.(type) {
		case resumeEnvironmentLiveWorker, resumeEnvironmentWorkerMissing, resumeEnvironmentParentDataMissing, resumeEnvironmentCheckoutMissing, resumeEnvironmentUnknown:
		default:
			return none, c.settleRepairFailure(sessionID, executor, errors.New("the kept target changed while Resume reopened it; Resume again"))
		}
	}
	resume := resumeRepair{edits: edits, discardQueue: discardQueue, rebindWorkspaceID: options.RebindWorkspaceID, durable: durable, replacement: replacement, directoryChange: directoryChange}
	parent, _ := condition.(resumeEnvironmentParentDataMissing)
	liveParent, _ := condition.(resumeEnvironmentLiveWorker)
	if (parent.partial || liveParent.partial) && previous.ProjectDirectory != nil {
		// A fresh Resume after a failed start has no original intent. The
		// receipt belongs to this binding only after the rebind committed.
		backend, root, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return none, err
		}
		resume.directoryChange, err = parentDirectoryHandoff(&previous, &backend, root, executor)
		if err != nil {
			return none, err
		}
	}
	if published {
		switch environment := condition.(type) {
		case resumeEnvironmentUnknown:
			return none, retainedEnvironmentUnknownError(sessionID, environment.value)
		case resumeEnvironmentLiveWorker, resumeEnvironmentWorkerMissing, resumeEnvironmentParentDataMissing, resumeEnvironmentCheckoutMissing:
		default:
			return none, changedRetainedEnvironment()
		}
		if err := acceptRepair(); err != nil {
			return none, err
		}
		return c.continueCheckoutRepair(ctx, sessionID, resume, durable.intent.CheckoutSwapBootID, prep, executor, accountHolds)
	}
	if replacement != nil {
		// A confirmed-absent environment holds nothing to repair, so a
		// replacement restores from the recovery copy as a stopped session's
		// does; without a copy it refuses below before writing anything.
		switch condition.(type) {
		case nil, resumeEnvironmentCheckoutMissing, resumeEnvironmentUnknown, resumeEnvironmentAbsent:
		default:
			return none, directoryReplacementRefusal()
		}
	}
	if checkout, missing := condition.(resumeEnvironmentCheckoutMissing); missing && durable.replaying() && replacement == nil {
		ready, err := c.readyCheckoutRecovery(ctx, sessionID, executor)
		if err != nil {
			return none, err
		}
		if ready != nil {
			if err := acceptRepair(); err != nil {
				return none, err
			}
			return c.completeReadyCheckoutRecovery(ctx, sessionID, resume, *ready, checkout.worker(prep), executor, accountHolds)
		}
	}
	var pinnedGeneration *int64
	if moveOperation != nil && moveOperation.SourceSnapshot == nil && moveOperation.Checkpoint == nil {
		generation, err := store.LoadSuspendGeneration(sessionID)
		if err != nil {
			return none, err
		}
		if generation == nil {
			return none, errors.New("Move generation intent is missing")
		}
		published := generation.Generation
		pinnedGeneration = &published
	}
	if options.RequireVerifiedMirror {
		mirror, err := store.LoadMirrorPublication(sessionID)
		if err != nil {
			return none, err
		}
		if mirror == nil {
			return none, errors.New("verified mirror is required for host replacement resume")
		}
		generation := mirror.Generation
		pinnedGeneration = &generation
	}
	observation := resumeObservationOf(condition)
	scope := observation.restoreScope(replacement != nil)
	if edits == nil {
		selection, err = selectRestoreSource(&sourceRecord, &c.Config, scope, pinnedGeneration)
		if err != nil {
			return none, err
		}
	}
	if scope != restoreScopeNativeHistory && selection.Mirror != nil && len(selection.Mirror.Manifest().RetainedCheckouts) > 0 {
		recoveryOwner := &sourceRecord
		if moveOperation != nil && moveOperation.RecoverySession != nil {
			recoveryOwner = moveOperation.RecoverySession
		}
		if err := validateMirrorRestoreLocation(recoveryOwner, &c.Config, targetID, &selection, executor); err != nil {
			return none, err
		}
	}
	selectedSource := selection.Source
	if ownerID, found := c.State.EnvironmentOwnerID(sessionID); found && ownerID != sessionID && !c.State.Sessions.ContainsKey(ownerID) {
		if err := c.ensureRecoveryCopyOwned(selectedSource, sessionID); err != nil {
			return none, err
		}
	}
	previousCheckout, err := c.State.Checkout(sessionID)
	if err != nil {
		return none, err
	}
	var previousProjectDirectory *string
	if directory, found := previousCheckout.ProjectDirectory(); found {
		previousProjectDirectory = &directory
	}
	var previousManagedWorktree *core.ManagedWorktree
	if managed, ok := previousCheckout.(core.CheckoutManagedWorktree); ok {
		worktree := *managed.Worktree
		previousManagedWorktree = &worktree
	}
	if err := validateResumeSourceState(&previous, moveOperation, pinnedGeneration != nil); err != nil {
		return none, err
	}
	if repositoryPreflight != nil && repositoryPreflight.CheckpointSha256 != "" {
		id := resumeRestoreSourceId(selectedSource)
		if id == nil || restoreSourceIdReceiptKey(id) != repositoryPreflight.CheckpointSha256 {
			return none, errors.New("the session's checkpoint changed; run Resume again")
		}
	}

	if condition != nil {
		_, retainedContainerMissing := condition.(resumeEnvironmentRetainedContainerMissing)
		if !retainedContainerMissing && !durable.replaying() {
			if err := refuseRunningResume(&previous); err != nil {
				return none, err
			}
		}
		if observation.repairsInPlace() {
			if err := resumeRepairRefusal(&previous, profileID, targetID); err != nil {
				return none, err
			}
			// An in-place Move whose reload may have committed decides the
			// profile the worker launches. A binary refresh can precede
			// settlement. A live checkout replacement must prepare
			// the adopted profile, after settlement and reclassification.
			_, live := condition.(resumeEnvironmentLiveWorker)
			settledReload := false
			awaitingReload := storedMove != nil && storedMove.AwaitsWorkerReload()
			if awaitingReload && !retainedContainerMissing {
				if err := acceptRepair(); err != nil {
					return none, err
				}
				checkout, _ := condition.(resumeEnvironmentCheckoutMissing)
				if !live && !checkout.live && prep.Request != nil {
					return none, prep.Request
				}
				if live {
					// Observation precedes any yield: a healthy live worker
					// reconnects with no preparation. Only a full replacement
					// request may follow it (see repairExistingEnvironment).
					prep.Request = nil
				}
				settledReload = true
				changed, err := c.settleCommittedInPlaceReload(sessionID, executor)
				if err != nil {
					return none, c.settleRepairFailure(sessionID, executor, err)
				}
				if changed {
					previous = *c.State.Sessions.GetShared(sessionID)
					sourceRecord = previous
					targetID = previous.TargetTemplateID
					profileID = previous.LastProfile
					condition = c.resumeRetainedEnvironment(ctx, &previous, targetID, loss, executor)
					_, live = condition.(resumeEnvironmentLiveWorker)
					observation = resumeObservationOf(condition)
					selection, err = selectRestoreSource(&sourceRecord, &c.Config, observation.restoreScope(replacement != nil), pinnedGeneration)
					if err != nil {
						return none, c.settleRepairFailure(sessionID, executor, err)
					}
					selectedSource = selection.Source
				}
			}
			// Repair checks account holds if a live worker needs replacement.
			// A refusal after this Resume was accepted is recorded on the session.
			if observation.repairsInPlace() && !live && !(awaitingReload && retainedContainerMissing) {
				if err := accountHolds.Refusal(previous.LastProfile); err != nil {
					if settledReload {
						return none, c.settleRepairFailure(sessionID, executor, err)
					}
					return none, err
				}
			}
			if observation.repairsInPlace() && ((additionalMounts != nil && !slices.EqualFunc(*additionalMounts, previous.AdditionalMounts, func(left, right core.AdditionalMount) bool {
				return reflect.DeepEqual(left, right)
			})) || (resourceAllocation != nil && !reflect.DeepEqual(resourceAllocation, previous.ResourceAllocation))) {
				executor.NotifyNotice(l10n.Msg("Resume keeps the existing container resources and attached directories. Use Move after repair to change them."))
			}
		}
		// A repair of the retained environment reads the copy this Resume
		// selected, unless a pinned generation or a Move's own archive made that
		// selection answer a different question.
		if observation == observationRetained && pinnedGeneration == nil && (moveOperation == nil || moveOperation.Checkpoint == nil) {
			resume.selection = &selection
		}
		switch environment := condition.(type) {
		case resumeEnvironmentLiveWorker, resumeEnvironmentWorkerMissing:
			if err := acceptRepair(); err != nil {
				return none, err
			}
			var worker retainedWorker = retainedWorkerMissing{}
			if _, live := environment.(resumeEnvironmentLiveWorker); live {
				// Observation precedes any yield: a healthy live worker
				// reconnects with no preparation. Only a full replacement
				// request may follow it (see repairExistingEnvironment).
				prep.Request = nil
				worker = retainedWorkerLive{}
			}
			return c.repairExistingEnvironment(ctx, sessionID, worker, resume, executor, prep, accountHolds)
		case resumeEnvironmentParentDataMissing:
			if err := c.ensureRecoveryCopyOwned(selectedSource, sessionID); err != nil {
				return none, err
			}
			if err := acceptRepair(); err != nil {
				return none, err
			}
			return c.recoverMissingParentData(ctx, sessionID, resume, executor, prep)
		case resumeEnvironmentRetainedContainerMissing:
			if err := c.ensureRecoveryCopyOwned(selectedSource, sessionID); err != nil {
				return none, err
			}
			if err := acceptRepair(); err != nil {
				return none, err
			}
			if err := c.recoverRemovedResumeContainer(ctx, sessionID, resume, executor, accountHolds); err != nil {
				return none, err
			}
			restored, err := store.LoadMaterializedSession(sessionID)
			if err != nil {
				return none, err
			}
			if restored == nil {
				return none, errors.New("restored parent projection is missing")
			}
			return *restored, nil
		case resumeEnvironmentCheckoutMissing:
			if replacement == nil && !durable.replaying() {
				if path := c.MissingResumeDirectory(sessionID, targetID, executor); path != "" {
					return none, c.missingCheckoutRestoreError(sessionID, &selection, path)
				}
			}
			if err := c.ensureRecoveryCopyOwned(selection.Source, sessionID); err != nil {
				return none, err
			}
			if !durable.replaying() {
				backend, root, err := c.workerPlacement(ctx, sessionID)
				if err != nil {
					return none, err
				}
				pending, err := c.pendingCheckoutRecovery(sessionID, &backend, root, executor)
				if err != nil {
					if errors.Is(err, errCheckoutIdentityChanged) {
						return none, err
					}
					return none, fmt.Errorf("%w: %w", errCheckoutIdentityChanged, err)
				}
				if pending != nil && !checkoutSourceMatches(pending, selection.Source, c.State.Sessions.Index(sessionID).Checkpoint) {
					return none, errCheckoutIdentityChanged
				}
			}
			if err := acceptRepair(); err != nil {
				return none, err
			}
			if replacement != nil {
				resume.selection = &selection
				return c.continueCheckoutRepair(ctx, sessionID, resume, nil, prep, executor, accountHolds)
			}
			return c.recoverMissingCheckout(ctx, sessionID, resume, executor, &selection, environment.worker(prep), accountHolds)
		case resumeEnvironmentUnknown:
			return none, retainedEnvironmentUnknownError(sessionID, environment.value)
		case resumeEnvironmentAbsent:
			if _, err := selection.intoSource(); err != nil {
				return none, err
			}
			if replacement != nil {
				if _, noCopy := selectedSource.(restoreSourceNone); noCopy {
					return none, absentNoCheckpointRefusal(sessionID)
				}
			}
			if _, mirror := selectedSource.(restoreSourceMirror); mirror {
				// A published mirror is a recovery copy even when no legacy
				// archive exists; continue into the full restore.
			} else {
				record := c.State.Sessions.GetMut(sessionID)
				if record == nil {
					return none, errors.New("session disappeared")
				}
				// Presentation loses the absent target; the environment
				// ledger retains all physical ownership for explicit Destroy.
				record.Target = nil
				record.State = core.SessionStateLost
				record.UpdatedAt = now()
				refusal := absentNoCheckpointRefusal(sessionID)
				reason := refusal.Message()
				record.LastError = &reason
				saved, err := store.SaveLostIfNoCheckpoint(record)
				if err != nil {
					return none, err
				}
				if !saved {
					*record = previous
				} else {
					if err := c.retireDeadInPlaceMove(
						sessionID,
						"The target is confirmed absent and this session has no checkpoint, so its in-place Move was cancelled.",
					); err != nil {
						return none, err
					}
					return none, refusal
				}
			}
		}
	}
	if moveOperation == nil || moveOperation.SourceSnapshot == nil {
		if _, err := selection.intoSource(); err != nil {
			return none, err
		}
	}
	if err := c.ensureRecoveryCopyOwned(selectedSource, sessionID); err != nil {
		return none, err
	}
	var historyConversion *rawToWorkspaceConversion
	var transientArchive *checkpoint.TransientArchive
	var mirrorMailbox *struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}
	defer func() {
		if transientArchive != nil {
			if err := transientArchive.Close(); err != nil {
				slog.Warn("could not remove the transient mirror archive", "session_id", sessionID, "error", alternateErrorText(err))
			}
		}
	}()
	var preparedContinuationID string
	var preparedResults mirrorProjectedResults
	projectionInstalled := false
	profile, err := c.Config.NamedProfile(profileID)
	if err != nil {
		return none, err
	}
	targetTemplate, err := c.Config.EnsureTargetEnabled(targetID)
	if err != nil {
		return none, err
	}
	// Decide the representation before the record changes, so an
	// incompatible target fails here instead of during provisioning.
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return none, err
	}
	// A session with no size of its own, such as an imported one, takes the
	// size a Move would give it; a container target refuses a launch without
	// one. The daemon resume path passes the allocation it already reserved
	// capacity for (SizelessDefault), so this never re-resolves against a
	// fresher capacity reading than the lease holds. Callers that made no
	// admission decision pass nil and resolve here, unclamped.
	inheritedSize := previous.ResourceAllocation
	if inheritedSize == nil {
		inheritedSize = sizelessDefault
	}
	if inheritedSize == nil {
		inheritedSize = DefaultContainerAllocation(&c.State, targetTemplate, c.Config.BundleContainerSize(previous.BundleID), nil)
	}
	destinationResourceAllocation, destinationMounts, dropped := destinationSettings(
		targetTemplate, inheritedSize, previous.AdditionalMounts, resourceAllocation, additionalMounts,
	)
	bundle, _ := previous.WorkspaceRoots(checkout, &c.Config)
	attached := core.AttachesDirectories(targetTemplate, len(destinationMounts) != 0)
	if words, refused := core.WorkspaceLaunchRefusal(profile.Kind, bundle, attached); refused {
		return none, core.RefusalUnusableMsg(words)
	}
	if err := accountHolds.Refusal(profileID); err != nil {
		return none, err
	}
	// The plan also decides whether a history-only recovery copy is
	// rebuilt below for a raw checkout that converts.
	plan, err := client.ResumeCompatibilityWithCheckout(&previous, checkout, &c.Config, targetID)
	if err != nil {
		return none, err
	}
	// Move owns the pinned final capture. Ordinary Resume still requires
	// confirmed host loss before leaving a remote attached checkout.
	pinnedMove := moveOperation != nil && pinnedGeneration != nil
	if plan == client.ResumePlanNeedsDaemonDecision && loss == nil && !pinnedMove {
		if _, noSource := selectedSource.(restoreSourceNone); noSource && moveOperation == nil {
			return none, noRecoveryCopyRefusal()
		}
		return none, remoteRawRecoveryRefusal(&previous, classification)
	}
	// For a direct cross-target Move whose archive remains on the source
	// target, capture source placement & keep directory BEFORE the session
	// record is updated for the destination.
	var directSource *directMoveSource
	if moveOperation != nil && (moveOperation.SourceSnapshot != nil || moveOperation.Checkpoint == nil) {
		moveSourceRecord := &previous
		if moveOperation.RecoverySession != nil {
			moveSourceRecord = moveOperation.RecoverySession
		}
		sourceLocator := moveOperation.SourceTarget
		if sourceLocator == nil {
			sourceLocator = moveSourceRecord.Target
		}
		if sourceLocator == nil {
			return none, errors.New("cross-target Move source target is missing")
		}
		sourceBackend, err := targets.BackendLocator(sourceLocator, moveSourceRecord, &c.Config)
		if err != nil {
			return none, err
		}
		sourceWorkerRoot, err := core.WorkerRoot(&sourceBackend, sessionID)
		if err != nil {
			return none, err
		}
		var keepDir string
		if plan == client.ResumePlanNeedsDaemonDecision {
			// The worker verified a whole checkout before capture. Do not
			// ask the live checkout to choose a different root on retry.
			directory, ok := checkout.ProjectDirectory()
			if !ok {
				return none, errors.New("a raw session has no project directory")
			}
			keepDir, err = checkpoint.SessionKeepDir(directory, sessionID)
		} else {
			keepDir, err = c.moveSourceKeepDir(moveSourceRecord, &sourceBackend, executor)
		}
		if err != nil {
			return none, err
		}
		// A recovery_session reloaded from JSON omits MachineID. Its
		// accepted source environment still owns the original placement,
		// even if the session is already bound to another machine.
		sourceMachineID := moveSourceRecord.MachineID
		if sourceMachineID == nil && moveOperation.RecoverySession != nil {
			source, err := store.MoveSourceEnvironment(moveOperation.OperationID)
			if err != nil {
				return none, err
			}
			if source != nil && executeTargetsEqual(source.Placement.Target, sourceLocator) {
				sourceMachineID = source.Placement.MachineID
			}
		}
		directSource = &directMoveSource{machineID: sourceMachineID, backend: sourceBackend, workerRoot: sourceWorkerRoot, keepDir: &keepDir}
	}
	_, isAttachedCheckout := checkout.Effective().(core.CheckoutAttached)
	sourceToken := c.lazySessionGithubToken(ctx, sessionID)
	var verifiedArchive verifiedResumeArchive
	if moveOperation != nil && moveOperation.SourceSnapshot != nil {
		snapshot := moveOperation.SourceSnapshot
		if snapshot.Manifest == nil {
			return none, errors.New("cross-target Move snapshot is missing its archive manifest")
		}
		materialized, err := store.LoadMaterializedSession(sessionID)
		if err != nil {
			return none, err
		}
		if materialized == nil {
			return none, errors.New("cross-target Move session projection is missing")
		}
		canonical, err := transcript.CanonicalSessionFromMaterializedOwned(*materialized)
		if err != nil {
			return none, err
		}
		applyMoveSourceSnapshot(&canonical, snapshot)
		verifiedArchive = verifiedResumeArchive{
			ArchivePath:      snapshot.ArchivePath,
			Manifest:         *snapshot.Manifest,
			CanonicalSession: &canonical,
		}
	} else {
		// A repository receipt identifies the snapshot, not the destination.
		// Recheck an attached checkout's host and any move to raw execution.
		movingToRaw := previousProjectDirectory == nil && core.IsBareProjectTarget(targetTemplate)
		if !transferringWorkspace &&
			(movingToRaw || isAttachedCheckout || repositoryPreflight == nil || !c.repositorySourceReceiptIsCurrent(sessionID, repositoryPreflight, selectedSource)) {
			err := func() error {
				phase := newResumePhaseTimer(sessionID, "preflight repository sources")
				defer phase.Drop()
				preflightToken := sourceToken
				if loss != nil && previousProjectDirectory != nil {
					preflightToken = core.FixedGithubToken(nil)
				}
				preflight, err := c.preflightRepositorySourcesWithSource(sessionID, targetID, false, preflightToken, executor, &selection)
				if err != nil {
					return err
				}
				if moved, ok := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved); ok {
					mismatch := moved.Value
					return fmt.Errorf(
						"checkpoint base commit %s is missing from configured source %s for repository %s; the repository may have moved (archived origin: %s)",
						mismatch.MissingCommit,
						core.RustDebugString(mismatch.ConfiguredOrigin),
						core.RustDebugString(mismatch.RepositoryID),
						core.RustDebugString(mismatch.ArchivedOrigin),
					)
				}
				return nil
			}()
			if err != nil {
				return none, err
			}
		}
		switch generation := selectedSource.(type) {
		case restoreSourceLegacyArchive:
			archive := selection.Archive
			selection.Archive = nil
			if archive == nil {
				return none, errors.New("selected archive was not verified")
			}
			verifiedArchive = *archive
		case restoreSourceMirror:
			// Every raw checkout the plan converts, attached or managed, is
			// rebuilt for its workspace. A lost host's checkout reaches here
			// only once the daemon has confirmed the loss (resolved below).
			convertingRaw := plan == client.ResumePlanRawToWorkspace ||
				plan == client.ResumePlanNeedsDaemonDecision
			if convertingRaw && selection.Mirror != nil && selection.Mirror.Manifest().HistoryOnly {
				conversion, err := planHistoryOnlyRawConversion(&previous, checkout, plan, &c.Config, executor)
				if err != nil {
					return none, err
				}
				historyConversion = &conversion
			}
			var conversionSource *core.NetworkGitSource
			if historyConversion != nil {
				conversionSource = &historyConversion.source.Network
			}
			// A full mirror of a managed checkout keeps its repository IDs.
			remapRaw := historyConversion != nil || (convertingRaw && isAttachedCheckout)
			prepared, err := c.prepareMirrorArchive(&previous, &selection, remapRaw, conversionSource, syncExclusion, options.FromHostReplacement)
			if err != nil {
				return none, err
			}
			preparedContinuationID = prepared.ContinuationID
			preparedResults = prepared.Results
			archive := prepared.Archive
			transientArchive = &archive
			metadata := core.CheckpointMetadata{
				ArchivePath:   archive.Path,
				Sha256:        archive.Sha256,
				CreatedAt:     generation.value.PublishedAt,
				EventFrontier: prepared.Frontier,
			}
			verified, err := verifyResumeCheckpoint(sessionID, &metadata)
			if err != nil {
				return none, err
			}
			mirrorMailbox = &struct {
				V0 core.CanonicalMailbox
				V1 uint64
			}{prepared.Mailbox, prepared.WorkerFieldsOrdinal}
			verifiedArchive = verified
		default:
			return none, noRecoveryCopyRefusal()
		}
	}
	archivePath := verifiedArchive.ArchivePath
	archiveManifest := &verifiedArchive.Manifest
	canonicalSession := verifiedArchive.CanonicalSession
	_, selectedIsMirror := selectedSource.(restoreSourceMirror)
	_, selectedIsLegacy := selectedSource.(restoreSourceLegacyArchive)
	markedHistoryOnly := selectedIsMirror && selection.Mirror != nil && selection.Mirror.Manifest().HistoryOnly
	historyOnlyArchive := slices.ContainsFunc(archiveManifest.Repositories, func(repository core.RepositoryManifest) bool {
		return repository.Metadata.ReviewRefsMetadataOnly
	}) && !slices.ContainsFunc(archiveManifest.Repositories, func(repository core.RepositoryManifest) bool {
		return !(repository.Metadata.ReviewRefsMetadataOnly || repository.Metadata.PlainDirectory)
	})
	originDelta := checkpoint.ManifestUsesOriginDelta(archiveManifest)
	if plan == client.ResumePlanNeedsDaemonDecision {
		if pinnedMove && (!selectedIsMirror || !originDelta) {
			return none, errors.New("the pinned Move mirror contains no Git delta for the attached checkout")
		}
		if selectedIsLegacy {
			if _, err := lostRawLegacyRepository(archiveManifest); err != nil {
				return none, err
			}
		} else if !selectedIsMirror {
			return none, noRecoveryCopyRefusal()
		}
		plan = client.ResumePlanRawToWorkspace
	}
	cutoff, hasCutoff, err := sessionHistoryCutoff(&previous)
	if err != nil {
		return none, err
	}
	isHistoryCutoffOriginDelta := hasCutoff && manifestHasHistoryCutoffOriginDelta(archiveManifest)
	rawHistoryOnly := isAttachedCheckout && plan == client.ResumePlanRawToWorkspace &&
		(markedHistoryOnly || (loss != nil && historyOnlyArchive && selectedIsLegacy))
	lostRawHistoryOnly := loss != nil && rawHistoryOnly
	if loss != nil && isAttachedCheckout && plan == client.ResumePlanRawToWorkspace &&
		!originDelta && !lostRawHistoryOnly {
		return none, lostCheckoutWithoutGitError(&sourceRecord)
	}

	if originDelta && plan != client.ResumePlanInPlace {
		originless := slices.ContainsFunc(archiveManifest.Repositories, func(repository core.RepositoryManifest) bool {
			delta := repository.Metadata.OriginDelta
			return delta != nil && !delta.HistoryCutoff && delta.OriginURL == nil
		})
		if originless {
			return none, client.OriginlessRawRefusal()
		}
		if isHistoryCutoffOriginDelta && plan == client.ResumePlanWorkspaceToRaw {
			return none, core.RefusalPreconditionf("A history-cutoff session cannot be resumed into a bare checkout.").Final()
		}
		if _, localBare := targetTemplate.(core.TargetTemplateLocalBare); plan == client.ResumePlanWorkspaceToRaw && !localBare {
			return none, core.RefusalPreconditionf("Resuming an OriginDelta checkpoint onto an SSH bare target is not supported yet; resume on a local bare or container target.").Final()
		}
	}
	if !originDelta && !historyOnlyArchive && !transferringWorkspace &&
		plan == client.ResumePlanRawToWorkspace && previousManagedWorktree != nil {
		if loss == nil {
			exists, err := managedWorktreeCheckoutExists(executor, previousManagedWorktree)
			if err != nil {
				return none, err
			}
			if exists {
				return none, core.RefusalPreconditionf("This older session still has a local managed checkout on disk; resume it on its original target first, then suspend or move it.").Final()
			}
		}
		if err := ensureLegacyWorktreeCrossTargetBaseOnOrigin(&previous, previousManagedWorktree, archivePath, archiveManifest, executor, sourceToken); err != nil {
			return none, err
		}
	}
	// A worktree that stays put is reached with the machine's current ssh
	// options; only its location had to match (J-21).
	if plan == client.ResumePlanInPlace && previousManagedWorktree != nil && previous.ManagedWorktree != nil {
		if current, err := client.ManagedWorktreeTarget(targetTemplate); err == nil {
			worktree := *previous.ManagedWorktree
			worktree.Target = current
			previous.ManagedWorktree = &worktree
			refreshedCheckout, err := c.State.CheckoutForRecord(sessionID, &previous)
			if err != nil {
				return none, err
			}
			previousManagedWorktree = nil
			if refreshed := refreshedCheckout.Effective().ManagedWorktree(); refreshed != nil {
				copied := *refreshed
				previousManagedWorktree = &copied
			}
		}
	}
	var upgradedLegacyWorktree *core.ManagedWorktree
	if !originDelta && !transferringWorkspace && plan == client.ResumePlanInPlace &&
		len(archiveManifest.Repositories) > 0 && previousManagedWorktree != nil &&
		previousManagedWorktree.Kind.Equal(core.ManagedCheckoutKindWorktree) {
		if _, local := previousManagedWorktree.Target.(core.ManagedWorktreeTargetLocal); local {
			exists, err := managedWorktreeCheckoutExists(executor, previousManagedWorktree)
			if err != nil {
				return none, err
			}
			if !exists {
				upgradedClone := upgradeLegacyWorktreeToClone(previousManagedWorktree, sessionID)
				if err := ensureManagedWorktreeAvailable(executor, &upgradedClone); err != nil {
					return none, err
				}
				upgradedLegacyWorktree = &upgradedClone
			}
		}
	}
	// A converting resume writes its own archive below, from the accepted
	// repository's selected network source, and provisioning reads that
	// one. Every other isolated resume clones what its stored archive names.
	if !core.IsBareProjectTarget(targetTemplate) && plan != client.ResumePlanRawToWorkspace && !isHistoryCutoffOriginDelta {
		if _, err := bundleFromManifestForSession(archiveManifest, &previous, &c.Config); err != nil {
			return none, err
		}
	}
	if replacement == nil && plan == client.ResumePlanInPlace && isAttachedCheckout {
		if err := c.validateExistingProjectDirectory(&previous, targetID, *previousProjectDirectory, executor); err != nil {
			if path := c.MissingResumeDirectory(sessionID, targetID, executor); path != "" {
				return none, missingResumeDirectoryRefusal(sessionID, path, selection.Mirror)
			}
			return none, fmt.Errorf("raw project is unavailable for resume: %w", err)
		}
	}
	var conversion resumeConversion
	switch plan {
	case client.ResumePlanInPlace:
	case client.ResumePlanRawToWorkspace:
		var planned rawToWorkspaceConversion
		var planErr error
		switch {
		case historyConversion != nil:
			planned = *historyConversion
		case originDelta || lostRawHistoryOnly:
			planned, planErr = planRawToWorkspaceFromOriginDelta(&previous, archiveManifest, &c.Config, executor)
		default:
			planned, planErr = planRawToWorkspaceForSession(&previous, checkout, &c.Config, executor)
		}
		if planErr != nil {
			return none, fmt.Errorf("prepare the raw checkout for its new target: %w", planErr)
		}
		conversion = resumeConversionRawToWorkspace{value: &planned}
	case client.ResumePlanWorkspaceToRaw:
		planned, err := c.planWorkspaceToRaw(&previous, targetID, originDelta, executor)
		if err != nil {
			return none, fmt.Errorf("prepare a checkout for this session: %w", err)
		}
		conversion = resumeConversionWorkspaceToRaw{value: planned}
	default:
		panic("daemon decision resolved above")
	}
	var requests store.SessionResumeOptions
	if moveOperation == nil {
		requests = store.SessionResumeOptions{
			AdditionalMounts:   additionalMounts,
			ResourceAllocation: resourceAllocation,
			DiscardQueue:       discardQueue,
			RebindWorkspaceID:  options.RebindWorkspaceID,
		}
	} else {
		requests = store.SessionResumeOptions{
			AdditionalMounts:   nil,
			ResourceAllocation: nil,
			DiscardQueue:       discardQueue,
			RebindWorkspaceID:  options.RebindWorkspaceID,
		}
	}
	if err := targets.ValidateResourceAllocation(core.ResourceAllocationKindFrom(targetTemplate), destinationResourceAllocation); err != nil {
		return none, err
	}
	historyHost, historyHostFound := core.MountHistoryHost(targetTemplate)
	if len(destinationMounts) != 0 && !historyHostFound {
		return none, errors.New("attached resources are unsupported for this target")
	}
	if err := core.ValidateRequestedAdditionalMounts(targetTemplate, previous.AdditionalMounts, destinationMounts); err != nil {
		return none, err
	}
	historyMounts := slices.Clone(destinationMounts)
	// A Resume leaves the settings saved and says so. A Move removes them when
	// its destination takes over, and commitMoveDestinationOwns queues the line.
	var resumeNotices []l10n.Message
	if moveOperation == nil {
		if notice, ok := dropped.resumeNotice(); ok {
			resumeNotices = append(resumeNotices, notice)
		}
	}
	if generation, isMirror := selectedSource.(restoreSourceMirror); transientArchive != nil && isMirror {
		if notice, ok := mirrorRestoreNotice(&generation.value); ok {
			resumeNotices = append(resumeNotices, notice)
		}
		if notice, ok := mirrorMissingRepositoriesNotice(selection.MissingRepositories); ok {
			resumeNotices = append(resumeNotices, notice)
		}
	} else if selectedIsLegacy && len(selection.MissingRepositories) > 0 {
		resumeNotices = append(resumeNotices, l10n.Msg(
			"The recovery copy did not restore these repositories: %s.",
			strings.Join(selection.MissingRepositories, ", "),
		))
	}
	if loss != nil && originDelta && plan == client.ResumePlanRawToWorkspace && isAttachedCheckout {
		resumeNotices = append(resumeNotices, l10n.Msg("The original checkout was lost with its host. Restored captured Git, including any captured tracked edits; untracked files and submodule changes were not captured."))
	}
	if lostRawHistoryOnly {
		resumeNotices = append(resumeNotices, l10n.Msg("The original checkout was lost with its host, and its local changes cannot be recovered. Resumed the conversation in a fresh checkout of the origin's default branch."))
	}
	if rawHistoryOnly && !lostRawHistoryOnly {
		resumeNotices = append(resumeNotices, l10n.Msg("Resumed from a history-only checkpoint into a fresh workspace checkout; prior workspace Git changes were not saved."))
	}
	if historyOnlyArchive && !isAttachedCheckout {
		resumeNotices = append(resumeNotices, l10n.Msg("Resumed from a history-only checkpoint into a fresh workspace checkout; prior workspace Git changes were not saved."))
	}
	var recorded *core.RepositoryMetadata
	if len(archiveManifest.Repositories) > 0 {
		recorded = &archiveManifest.Repositories[0].Metadata
	}
	// The raw-to-workspace notice is written where the conversion snapshot
	// is taken, because it reports the branch the container arrives on.
	if workspaceToRaw := worktreeResumeConversionWorkspaceToRaw(conversion); workspaceToRaw != nil {
		if recorded != nil && recorded.Branch != nil {
			resumeNotices = append(resumeNotices, l10n.Msg(
				"This session moved out of its %s target and into %s. Its branch %s is now %s.",
				previous.TargetTemplateID,
				workspaceToRaw.worktree.WorktreeRoot,
				*recorded.Branch,
				workspaceToRaw.worktree.Branch,
			))
		} else {
			resumeNotices = append(resumeNotices, l10n.Msg(
				"This session moved out of its %s target and into %s. Its detached head is now branch %s.",
				previous.TargetTemplateID,
				workspaceToRaw.worktree.WorktreeRoot,
				workspaceToRaw.worktree.Branch,
			))
		}
	}
	sourceEnvironment, err := store.SessionEnvironment(sessionID)
	if err != nil {
		return none, err
	}
	if previousManagedWorktree != nil {
		physicalSource := previous
		worktree := *previousManagedWorktree
		physicalSource.ManagedWorktree = &worktree
		reserved, err := store.ReserveOwnedCheckout(&physicalSource)
		if err != nil {
			return none, err
		}
		sourceEnvironment = &reserved
	}
	managedCheckoutPresent := true
	if loss != nil && previousManagedWorktree != nil {
		managedCheckoutPresent = false
	} else if previousManagedWorktree != nil {
		managedCheckoutPresent, err = managedWorktreeCheckoutExists(executor, previousManagedWorktree)
		if err != nil {
			return none, err
		}
	}
	// A checkout Mjolnir did not retire remains the truth for a raw session.
	// A retired checkout is recreated from the branch and archive below.
	if replacement == nil && managedCheckoutPresent &&
		!(originDelta && plan == client.ResumePlanRawToWorkspace) &&
		!rawHistoryOnly &&
		previousProjectDirectory != nil {
		liveCheckout, err := c.State.Checkout(sessionID)
		if err != nil {
			return none, err
		}
		live, err := rawCheckoutPositionWithCheckout(
			&previous,
			liveCheckout,
			&c.Config,
			*previousProjectDirectory,
			executor,
		)
		if err == nil {
			if notice, ok := rawCheckoutDivergenceNotice(*previousProjectDirectory, recorded, &live); ok {
				resumeNotices = append(resumeNotices, notice)
			}
		} else {
			// Informational only: a resume must not fail because Mjolnir could
			// not read where the checkout stands.
			slog.Warn("could not read the raw checkout position for a resume notice",
				"session_id", sessionID, "error", alternateErrorText(err))
		}
	}
	// Resolve the worker before compaction costs minutes and paid model
	// requests, including probing the platform of an existing SSH host. A resume
	// that could never install a worker fails here rather than after all
	// that work has been thrown away.
	if err := c.preflightLaunchWorker(targetID, previous.BundleID, executor); err != nil {
		return none, err
	}
	nativeContinuity, err := c.Config.NativeContinuity(archiveManifest.Session.HarnessKind, archiveManifest.Session.ProfileID, profileID)
	if err != nil {
		return none, err
	}
	nativeContinuity, err = verifiedArchive.resolveNativeContinuity(nativeContinuity, transientArchive != nil)
	if err != nil {
		return none, err
	}
	contextBytes := mjimport.ProfileHandoffBytes(&profile)
	// Cross-harness compaction is started alongside destination
	// provisioning below. Clone only the configuration it reads so the
	// controller can continue owning and mutating its session record.
	var utilityConfig *core.Config
	if !nativeContinuity {
		configCopy := c.Config
		utilityConfig = &configCopy
	}
	var nativePrior *mjimport.PriorCompaction
	if utilityConfig != nil {
		var prior mjimport.PriorCompaction
		var found bool
		if directSource != nil && moveOperation != nil && moveOperation.SourceSnapshot != nil {
			nativeSessionID := archiveManifest.Session.NativeSessionID
			prior, found, err = nativePriorFromTargetWhileCancellable(
				ctx,
				sessionID,
				&directSource.backend,
				archiveManifest.Session.HarnessKind,
				&nativeSessionID,
				canonicalSession,
				executor,
			)
		} else {
			prior, found, err = nativePriorWhileCancellable(ctx, sessionID, &verifiedArchive, executor)
		}
		if err != nil {
			return none, err
		}
		if found {
			nativePrior = &prior
		}
	}
	discardQueuedPrompts := discardQueue || !nativeContinuity
	// When this controller archived the session, its durable projection is
	// already the archive's content. Reading one row decides that; a read
	// failure or any mismatch rebuilds as before.
	var storedFrontier *struct {
		V0 uint64
		V1 string
	}
	if ordinal, digest, found, err := store.MaterializedEventFrontier(sessionID); err != nil {
		slog.Warn("could not read the stored projection frontier; rebuilding it from the archive",
			"session_id", sessionID, "error", alternateErrorText(err))
	} else if found {
		storedFrontier = &struct {
			V0 uint64
			V1 string
		}{ordinal, digest}
	}
	rebuildProjection := transientArchive != nil ||
		projectionRebuildRequired(storedFrontier, canonicalSession.EventFrontier, canonicalSession.EventFrontierDigest)
	// Rebuilding the projection is a pure function of the archive and costs
	// seconds on a long session. Start it now so it runs while the target is
	// being provisioned; its result is awaited where it was consumed
	// before, and the writes it feeds have not moved.
	//
	// A resume that fails before the result is needed never reads the handle.
	// The computation still finishes on the blocking pool and its result is
	// discarded; it owns nothing but its own inputs, so nothing leaks beyond
	// that CPU.
	var projectionBuild *core.JoinHandle[async.Result[core.MaterializedSession]]
	if rebuildProjection {
		results := preparedResults
		projectionBuild = core.SpawnBlocking(func() async.Result[core.MaterializedSession] {
			materialized, err := transcript.MaterializedSessionFromCanonical(sessionID, canonicalSession)
			if err == nil {
				results.applyTo(&materialized)
			}
			return async.Result[core.MaterializedSession]{Value: materialized, Err: err}
		})
	}
	var credentialState core.StateState
	if raw := worktreeResumeConversionRawToWorkspace(conversion); raw != nil && (loss != nil || raw.remoteAttached) {
		credentialState, err = rawRecoveryCredentialState(&previous, raw)
		if err != nil {
			return none, err
		}
	} else {
		credentialState = credentialStateForSession(*c.State.Sessions.GetShared(sessionID))
	}
	githubToken := snapshotSessionGithubToken(ctx, c.Config, credentialState, sessionID)
	checkoutToken := ManagedCheckoutGithubToken(c.Config.Github, githubToken)

	// A session that leaves a non-container target for a container one is
	// built a container it never had, so it starts using the per-session
	// workspace path here if it predates them. A session that already ran
	// in a container keeps its path: the harness's recorded working
	// directory has to survive the resume.
	movingIntoFirstContainer := false
	if template, ok := c.Config.Targets[targetID]; ok && core.IsContainerTarget(template) {
		previousTemplate, found := c.Config.Targets[previous.TargetTemplateID]
		movingIntoFirstContainer = !(found && core.IsContainerTarget(previousTemplate))
	}
	var upgradedOriginDeltaClone *core.ManagedWorktree
	if originDelta && plan == client.ResumePlanInPlace {
		if worktree := previousManagedWorktree; worktree != nil && worktree.Kind.Equal(core.ManagedCheckoutKindWorktree) {
			if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); local {
				upgraded := upgradeLegacyWorktreeToClone(worktree, sessionID)
				if err := ensureManagedWorktreeAvailable(executor, &upgraded); err != nil {
					return none, err
				}
				upgradedOriginDeltaClone = &upgraded
			}
		}
	}
	// The sync slot remains held and no destination worker exists yet.
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return none, fmt.Errorf("unknown session %s", sessionID)
	}
	if record.ContainerWorkspace == nil && movingIntoFirstContainer {
		workspace, err := core.NewContainerWorkspace(sessionID)
		if err != nil {
			return none, err
		}
		record.ContainerWorkspace = &workspace
	}
	record.HarnessKind = profile.Kind
	record.LastProfile = profileID
	record.TargetTemplateID = targetID
	resumeTemplate, found := c.Config.Targets[targetID]
	if !found {
		return none, errors.New("resume target disappeared")
	}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplateWithGuardian(resumeTemplate, c.Config.Guardian)
	runtimeSettings.MachineFingerprint = options.MachineFingerprint
	record.TargetRuntime = &runtimeSettings
	if machineID, ok := c.Config.TemplateMachineID(targetID); ok {
		record.MachineID = &machineID
	} else {
		record.MachineID = nil
	}
	destinationMachineID := record.MachineID
	record.ResourceAllocation = destinationResourceAllocation
	record.AdditionalMounts = destinationMounts
	record.Target = nil
	// Releasing the target releases its recorded loss (the store clears it
	// in the same save).
	record.PlacementLoss = ""
	record.NativeSessionID = nil
	if native, ok := verifiedArchive.nativeSessionToLoad(nativeContinuity); ok {
		record.NativeSessionID = &native
	}
	record.State = core.SessionStateProvisioning
	record.UpdatedAt = now()
	record.LastError = nil
	switch converted := conversion.(type) {
	case resumeConversionRawToWorkspace:
		if err := applyRawToWorkspace(record, converted.value); err != nil {
			return none, err
		}
	case resumeConversionWorkspaceToRaw:
		applyWorkspaceToRaw(record, &converted.value)
	default:
		upgraded := upgradedOriginDeltaClone
		if upgraded == nil {
			upgraded = upgradedLegacyWorktree
		}
		if upgraded != nil {
			// The clone's path derives from its descriptor.
			worktree := *upgraded
			record.ManagedWorktree = &worktree
			record.ProjectDirectory = nil
		} else if record.ManagedWorktree != nil && previousManagedWorktree != nil {
			worktree := *record.ManagedWorktree
			worktree.Target = previousManagedWorktree.Target
			record.ManagedWorktree = &worktree
		}
	}
	if replacement != nil {
		applyResumeDirectory(record, replacement)
	}
	if replacement != nil || (isAttachedCheckout && plan == client.ResumePlanInPlace && sourceEnvironment != nil &&
		sourceEnvironment.Placement.Target != nil && sourceEnvironment.Placement.ManagedWorktree == nil) {
		// The session already ran in its project directory. Its work is there,
		// so a commit made since must not move it into a clean managed clone.
		useProjectDirectory := false
		record.CreateManagedWorktree = &useProjectDirectory
	}
	resumedContainerWorkspace := cloneOptionalString(record.ContainerWorkspace)
	if historyHostFound {
		c.State.RememberMountSources(historyHost, historyMounts)
		if err := store.RememberMountSources(historyHost, historyMounts); err != nil {
			return none, err
		}
	}
	// Resume changes target resources, while titles and drafts remain
	// owned by their independent writers throughout provisioning. It does
	// not save its size as the host's remembered one: only a new session's
	// "remember this size" choice does, and a resumed size is often
	// inherited or a default.
	if err := edits.apply(); err != nil {
		*c.State.Sessions.GetMut(sessionID) = previous
		return none, err
	}
	if err := store.AcceptResumedSession(c.State.Sessions.GetShared(sessionID), &requests); err != nil {
		*c.State.Sessions.GetMut(sessionID) = previous
		return none, err
	}
	if requests.RebindWorkspaceID != nil {
		record := c.State.Sessions.GetMut(sessionID)
		if record == nil {
			return none, errors.New("resumed session disappeared")
		}
		record.WorkspaceID = *requests.RebindWorkspaceID
	}
	accept()

	recreatedManagedWorktree := false
	// Ephemeral temp directory holding an origin-delta archive for legacy
	// raw-to-workspace conversion (deleted when this resume finishes; never
	// replaces `record.checkpoint`).
	ephemeralConversionDirectory := ""
	ephemeralConversionArchive := ""
	restoredArchiveManifest := &verifiedArchive.Manifest
	directAlreadyTransferred := false
	remoteOriginDeltaCloneRestore := false
	result, resultErr := func() (core.MaterializedSession, error) {
		if originDelta {
			switch {
			case plan == client.ResumePlanRawToWorkspace:
				// Provisioning clones from the origin/bundle; restore_into_target
				// then applies the origin-delta snapshot into the workspace.
			case plan == client.ResumePlanWorkspaceToRaw:
				// Handled in the WorkspaceToRaw conversion block below.
			case upgradedOriginDeltaClone != nil:
				outcome, err := restoreManagedCloneOriginDelta(executor, upgradedOriginDeltaClone, archivePath, archiveManifest, checkoutToken)
				if err != nil {
					return none, err
				}
				switch outcome := outcome.(type) {
				case managedCloneRestoreOutcomeRestoredLocally:
					resumeNotices = append(resumeNotices, verbatimNotices(outcome.value)...)
				case managedCloneRestoreOutcomeSeededForRemoteRestore:
					remoteOriginDeltaCloneRestore = true
				}
			case previousManagedWorktree != nil:
				var roots []string
				if hasCutoff {
					roots = cutoff.Commits()
				}
				outcome, err := restoreManagedCloneOriginDelta(executor, previousManagedWorktree, archivePath, archiveManifest, checkoutToken, roots...)
				if err != nil {
					return none, err
				}
				switch outcome := outcome.(type) {
				case managedCloneRestoreOutcomeRestoredLocally:
					resumeNotices = append(resumeNotices, verbatimNotices(outcome.value)...)
				case managedCloneRestoreOutcomeSeededForRemoteRestore:
					remoteOriginDeltaCloneRestore = true
				}
				recreatedManagedWorktree = true
			case isAttachedCheckout:
				// Raw checkout resuming in place: the existing checkout is authoritative.
			default:
				// ManagedWorkspace resuming in place: provisioning clones from origin;
				// restore_into_target applies the origin-delta snapshot.
			}
		} else if upgradedLegacyWorktree != nil {
			if historyOnlyArchive {
				freshHead, restored, err := restoreManagedCloneFreshHead(executor, upgradedLegacyWorktree, checkoutToken)
				if err != nil {
					return none, err
				}
				if restored {
					if err := c.recordFreshManagedCloneHead(sessionID, freshHead); err != nil {
						return none, err
					}
					recreatedManagedWorktree = true
				}
			} else {
				notices, err := restoreLegacyWorktreeAsManagedClone(executor, upgradedLegacyWorktree, archivePath, archiveManifest, nil)
				if err != nil {
					return none, err
				}
				resumeNotices = append(resumeNotices, verbatimNotices(notices)...)
			}
		} else if worktree := previousManagedWorktree; worktree != nil {
			if !transferringWorkspace && plan == client.ResumePlanRawToWorkspace && len(archiveManifest.Repositories) > 0 {
				// Legacy managed checkout (Worktree or Clone) already
				// retired: base commit was verified on origin before
				// acceptance; provisioning clones origin and
				// restore_into_target applies the original legacy archive
				// directly (preserving archived untracked files & stashes).
			} else {
				if historyOnlyArchive && worktree.Kind == core.ManagedCheckoutKindClone && previous.Checkout == nil {
					freshHead, restored, err := restoreManagedCloneFreshHead(executor, worktree, checkoutToken)
					if err != nil {
						return none, err
					}
					recreatedManagedWorktree = false
					if restored {
						if err := c.recordFreshManagedCloneHead(sessionID, freshHead); err != nil {
							return none, err
						}
						recreatedManagedWorktree = true
					}
				} else {
					recreatedManagedWorktree, err = restoreManagedWorktreeAt(executor, sessionID, worktree, checkoutToken, previous.Checkout)
					if err != nil {
						return none, err
					}
				}
				if !transferringWorkspace && recreatedManagedWorktree && plan == client.ResumePlanRawToWorkspace {
					var notices []string
					if worktree.Kind == core.ManagedCheckoutKindClone {
						notices, err = checkpoint.RestoreSingleRepositoryIntoCheckout(archivePath, worktree.WorktreeRoot, checkpoint.SystemGit{})
					} else {
						notices, err = checkpoint.RestoreSingleRepositoryOntoBranch(archivePath, worktree.WorktreeRoot, worktree.Branch, checkpoint.SystemGit{})
					}
					if err != nil {
						return none, err
					}
					resumeNotices = append(resumeNotices, verbatimNotices(notices)...)
				}
			}
		}
		// The record already names the worktree, so a failure here rolls
		// back through the same path that cleans up a new session's.
		if workspaceToRaw := worktreeResumeConversionWorkspaceToRaw(conversion); workspaceToRaw != nil {
			if originDelta {
				receivedLocalKeep := false
				localRestoreArchive := archivePath
				_, localTarget := workspaceToRaw.worktree.Target.(core.ManagedWorktreeTargetLocal)
				if localTarget && moveOperation != nil && directSource != nil && moveOperation.SourceSnapshot != nil {
					// Moving into LocalBare: stream the archive + `.mj/keep/`
					// straight into the local destination worker root first so
					// `restore_managed_clone_origin_delta` reads it locally.
					localWorkerRoot := core.CurrentDataLayout().WorkerRoot(sessionID)
					if err := c.reserveProvisioningTarget(sessionID, core.TargetLocatorLocalBare{WorkerRoot: localWorkerRoot}); err != nil {
						return none, err
					}
					localDestLocator, localWorkerRootString, err := c.workerPlacement(ctx, sessionID)
					if err != nil {
						return none, err
					}
					// This bootstrap makes receive-move-stream available. The
					// final staging pass owns the profile published at cutover.
					if _, err := c.prepareWorkerFiles(
						ctx,
						sessionID,
						&localDestLocator,
						localWorkerRootString,
						executor,
						workerstaging.LaunchHistoryRestored{Snapshot: canonicalSession},
					); err != nil {
						return none, err
					}
					localArchive := core.Join(localWorkerRoot, "restore.hel.zip")
					// The clone path must stay absent until Git restore
					// publishes it. Stage keep on the same filesystem.
					stagedKeep := managedCloneMoveKeepStage(&workspaceToRaw.worktree)
					core.MoveMachineStep(moveOperation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCapturePublished})
					moveOperation.UpdatedAt = now()
					if err := store.SaveMoveOperation(moveOperation); err != nil {
						return none, err
					}
					receipt, err := c.transferMoveSnapshotToDestination(
						ctx,
						moveOperation,
						directSource,
						destinationMachineID,
						&localDestLocator,
						localWorkerRootString,
						localArchive,
						&stagedKeep,
						executor,
					)
					if err != nil {
						return none, err
					}
					receivedLocalKeep = receipt.KeepBytes > 0
					directAlreadyTransferred = true
					localRestoreArchive = localArchive
				}
				outcome, err := restoreManagedCloneOriginDelta(executor, &workspaceToRaw.worktree, localRestoreArchive, archiveManifest, checkoutToken)
				if err != nil {
					return none, err
				}
				switch outcome := outcome.(type) {
				case managedCloneRestoreOutcomeRestoredLocally:
					resumeNotices = append(resumeNotices, verbatimNotices(outcome.value)...)
				case managedCloneRestoreOutcomeSeededForRemoteRestore:
					remoteOriginDeltaCloneRestore = true
				}
				if receivedLocalKeep {
					if err := publishManagedCloneMoveKeep(&workspaceToRaw.worktree, sessionID); err != nil {
						return none, err
					}
				}
			} else {
				if workspaceToRaw.reuseExistingBranch {
					recoveryRef, err := preserveRetainedManagedWorktreeBranch(executor, &workspaceToRaw.worktree)
					if err != nil {
						return none, err
					}
					if _, err := restoreManagedWorktree(executor, sessionID, &workspaceToRaw.worktree, checkoutToken); err != nil {
						return none, err
					}
					resumeNotices = append(resumeNotices, l10n.Msg(
						"Before restoring this session's retained branch, Mjolnir preserved its tip at %s.",
						recoveryRef,
					))
				} else {
					if err := createManagedWorktree(executor, &workspaceToRaw.worktree, nil, primaryCheckoutRequirementAny, checkoutToken); err != nil {
						return none, err
					}
				}
				if transferringWorkspace {
					// Move installs its separately verified Git/file transfer below.
				} else if workspaceToRaw.worktree.Kind == core.ManagedCheckoutKindClone {
					notices, err := checkpoint.RestoreSingleRepositoryIntoCheckout(archivePath, workspaceToRaw.worktree.WorktreeRoot, checkpoint.SystemGit{})
					if err != nil {
						return none, err
					}
					resumeNotices = append(resumeNotices, verbatimNotices(notices)...)
				} else {
					notices, err := checkpoint.RestoreSingleRepositoryOntoBranch(archivePath, workspaceToRaw.worktree.WorktreeRoot, workspaceToRaw.worktree.Branch, checkpoint.SystemGit{})
					if err != nil {
						return none, err
					}
					resumeNotices = append(resumeNotices, verbatimNotices(notices)...)
				}
			}
		}
		// A legacy local raw checkout becomes an isolated workspace by
		// capturing an origin-delta snapshot directly from the untouched
		// raw checkout, without replacing `record.checkpoint`.
		if rawToWorkspace := worktreeResumeConversionRawToWorkspace(conversion); rawToWorkspace != nil &&
			!transferringWorkspace && !originDelta && !rawHistoryOnly && previousManagedWorktree == nil {
			if rawToWorkspace.retire != nil {
				return none, errors.New("cannot run raw-checkout conversion when retiring a managed checkout")
			}
			if err := func() error {
				captured, err := captureLegacyRawCheckoutSnapshot(
					rawToWorkspace.checkout,
					rawToWorkspace.repositoryID,
					&rawToWorkspace.source.Network,
					rawToWorkspace.destination,
					checkpoint.SystemGit{},
				)
				if err != nil {
					return fmt.Errorf("snapshot the host checkout for its new target: %w", err)
				}
				// The snapshot's pack lives in a temporary directory that the
				// conversion archive reads below.
				defer func() {
					if err := captured.cleanup(); err != nil {
						slog.Warn("could not remove the raw conversion snapshot", "session_id", sessionID, "error", alternateErrorText(err))
					}
				}()
				conversionCheckout := rawToWorkspace.checkout
				if previousProjectDirectory != nil {
					conversionCheckout = *previousProjectDirectory
				}
				resumeNotices = append(resumeNotices, conversionNotice(
					targetID,
					conversionCheckout,
					captured.repository.Metadata.Branch,
					rawToWorkspace.retire,
				))
				if rawToWorkspace.retire == nil && len(captured.untrackedPaths) > 0 {
					resumeNotices = append(resumeNotices, l10n.Msg(
						"Untracked files were not copied and remain in %s: %s",
						rawToWorkspace.checkout,
						strings.Join(captured.untrackedPaths, ", "),
					))
				}
				tempDirectory, err := os.MkdirTemp("", ".tmp*")
				if err != nil {
					return fmt.Errorf("create temporary directory for legacy raw conversion: %w", err)
				}
				ephemeralConversionDirectory = tempDirectory
				ephemeralConversionArchive = filepath.Join(tempDirectory, "conversion.hel.zip")
				ephemeralMetadata, ephemeralManifest, err := conversionCheckpoint(archivePath, captured.repository, ephemeralConversionArchive)
				if err != nil {
					return err
				}
				restoredArchiveManifest = &ephemeralManifest
				c.State.Sessions.GetMut(sessionID).Checkpoint = &ephemeralMetadata
				return nil
			}(); err != nil {
				return none, err
			}
		}
		var utilityHandoff *string
		if err := func() error {
			provisioning := newResumePhaseTimer(sessionID, "provision destination")
			defer provisioning.Drop()
			var moveManifest *core.ArchiveManifest
			if transferringWorkspace || (transientArchive != nil && ephemeralConversionDirectory == "") {
				moveManifest = archiveManifest
			}
			if utilityConfig != nil {
				handoff, err := provisionWithCrossHarnessHandoff(
					ctx,
					c,
					sessionID,
					executor,
					githubToken,
					utilityConfig,
					canonicalSession,
					nativePrior,
					contextBytes,
					moveManifest,
				)
				if err != nil {
					return fmt.Errorf("prepare the cross-harness destination: %w", err)
				}
				utilityHandoff = &handoff
				return nil
			}
			return c.provisionSessionWithFailureDisposition(
				ctx,
				sessionID,
				executor,
				githubToken,
				provisioningFailureDispositionPreserve,
				repositorySeedRestore{value: moveManifest},
			)
		}(); err != nil {
			return none, err
		}
		if ephemeralConversionDirectory != "" {
			// Provisioning has read the ephemeral conversion metadata;
			// restore the durable checkpoint on the in-memory record
			// before restore_into_target or any later persistence runs.
			c.State.Sessions.GetMut(sessionID).Checkpoint = previous.Checkpoint
		}
		// Provisioning decides whether a raw session runs in a managed clone,
		// so only the record it leaves names the directory to restore into.
		var resumedProjectDirectory *string
		if session := c.State.Sessions.GetShared(sessionID); session != nil {
			if directory, found := session.RecordCheckout().ProjectDirectory(); found {
				resumedProjectDirectory = &directory
			}
		}
		var restoreRepositories bool
		switch {
		case lostRawHistoryOnly:
			restoreRepositories = false
		case originDelta:
			restoreRepositories = plan == client.ResumePlanRawToWorkspace ||
				remoteOriginDeltaCloneRestore ||
				(plan == client.ResumePlanInPlace &&
					resumedProjectDirectory == nil &&
					previousManagedWorktree == nil &&
					!isAttachedCheckout)
		default:
			restoreRepositories = upgradedLegacyWorktree == nil &&
				((resumedProjectDirectory == nil && conversion == nil) ||
					plan == client.ResumePlanRawToWorkspace ||
					(recreatedManagedWorktree && plan == client.ResumePlanInPlace))
		}
		// A legacy raw-to-workspace conversion restores the ephemeral
		// origin-delta archive captured from the untouched raw checkout.
		restoredArchive := archivePath
		if ephemeralConversionDirectory != "" {
			restoredArchive = ephemeralConversionArchive
		}
		var moveTransfer *moveDirectTransfer
		if moveOperation != nil && directSource != nil {
			var destKeepDir *string
			if workspaceToRaw := worktreeResumeConversionWorkspaceToRaw(conversion); workspaceToRaw != nil {
				keepDir, err := checkpoint.SessionKeepDir(workspaceToRaw.worktree.WorktreeRoot, sessionID)
				if err != nil {
					return none, err
				}
				destKeepDir = &keepDir
			}
			moveTransfer = &moveDirectTransfer{
				Operation:          moveOperation,
				Source:             directSource,
				DestMachineID:      destinationMachineID,
				DestKeepDir:        destKeepDir,
				AlreadyTransferred: directAlreadyTransferred,
			}
		}
		queuePolicyOverride := QueuePolicyImport
		if transferringWorkspace {
			queuePolicyOverride = QueuePolicySuppress
		}
		var retireAfterReady *store.EnvironmentRecord
		if raw := worktreeResumeConversionRawToWorkspace(conversion); !transferringWorkspace && raw != nil && raw.retire != nil {
			retireAfterReady = sourceEnvironment
		}
		return c.restoreIntoTarget(
			ctx,
			sessionID,
			syncExclusion,
			restoreIntoTarget{
				Profile:                   &profile,
				Archive:                   &verifiedArchive,
				RestoredArchive:           restoredArchive,
				RestoredArchiveManifest:   restoredArchiveManifest,
				DirectoryChange:           directoryChange,
				ResumedProjectDirectory:   resumedProjectDirectory,
				ResumedContainerWorkspace: resumedContainerWorkspace,
				RestoreRepositories:       restoreRepositories,
				RestoreKeepFromS3:         moveTransfer == nil,
				NativeContinuity:          nativeContinuity,
				DiscardQueuedPrompts:      discardQueuedPrompts,
				ReplayQueue:               !discardQueue,
				QueuePolicyOverride:       queuePolicyOverride,
				MoveTransfer:              moveTransfer,
				UtilityHandoff:            utilityHandoff,
				ProjectionBuild:           projectionBuild,
				ProjectionInstalled:       &projectionInstalled,
				MirrorMailbox:             mirrorMailbox,
				MirrorResults:             preparedResults,
				ResumeNotices:             resumeNotices,
				IncludeInPlaceSubagents:   false,
				InstallAttachedResources:  true,
				WorkerRootReset:           workerRootResetFreshTarget{},
				RetireAfterReady:          retireAfterReady,
			},
			executor,
		)
	}()
	if ephemeralConversionDirectory != "" {
		if record := c.State.Sessions.GetMut(sessionID); record != nil {
			// Restore the durable checkpoint on every exit path (including a
			// provisioning error before the post-provision restore above) so
			// failure handlers never persist the deleted temp archive path.
			record.Checkpoint = previous.Checkpoint
		}
		if err := os.RemoveAll(ephemeralConversionDirectory); err != nil {
			slog.Warn("could not remove the temporary conversion archive",
				"session_id", sessionID, "path", ephemeralConversionDirectory, "error", alternateErrorText(err))
		}
	}
	if resultErr == nil {
		if loss != nil && sourceEnvironment != nil {
			if _, _, err := retireOwnedEnvironmentWithLoss(
				ctx,
				*sourceEnvironment,
				&c.Config,
				executor,
				BranchDispositionKeep,
				CheckoutDispositionRemove,
				cloneRetirementPrerequisiteNone,
				loss,
			); err != nil {
				return none, err
			}
		}
		// A full restore recreated the environment on a fresh target;
		// any in-place Move that named the old worker is dead.
		if err := c.retireDeadInPlaceMove(
			sessionID,
			"Resume restored the session from its recovery copy, so its in-place Move was cancelled.",
		); err != nil {
			return none, err
		}
		latest, err := store.LoadSessionRecord(sessionID)
		if err != nil {
			return none, err
		}
		if latest == nil {
			return none, errors.New("resumed session disappeared")
		}
		record := c.State.Sessions.GetMut(sessionID)
		record.Checkpoint = latest.Checkpoint
		record.ResourceAllocation = latest.ResourceAllocation
		record.AdditionalMounts = latest.AdditionalMounts
		return result, nil
	}
	if moveOperation == nil {
		hasBootOwner, err := c.resumeRuntimeHasBootOwner(sessionID)
		if err != nil {
			return none, err
		}
		if hasBootOwner {
			failure, err := c.keepStartedResumeAfterFailure(sessionID, resultErr)
			if err != nil {
				return none, err
			}
			return none, failure
		}
	}
	// Put back whatever this resume wrote to the durable
	// projection, including the failed worker's own lines.
	rollbackSession := canonicalSession
	if preparedContinuationID != "" {
		rollbackSession = withoutHostReplacementContinuation(canonicalSession, preparedContinuationID)
	}
	restoreQueue := discardQueuedPrompts || (preparedContinuationID != "" && projectionInstalled)
	restoreProjectionAfterFailedResumeWithResults(sessionID, rollbackSession, restoreQueue, preparedResults)
	if moveOperation != nil {
		CleanupLocalMoveKeyFiles(moveOperation.GrantedKeys)
	}
	// Only host replacement requires a verified mirror. Its pending retry
	// is fenced by the timestamp on the detached source.
	preserveSourceOnShutdown := options.RequireVerifiedMirror && executor.ShutdownInterrupted()
	failure, err := c.RollbackFailedResume(
		ctx,
		sessionID,
		&previous,
		sourceEnvironment,
		recreatedManagedWorktree,
		resultErr,
		preserveSourceOnShutdown,
		func(notice l10n.Message) { core.NotifySessionNotice(executor, notice) },
	)
	if err != nil {
		return none, err
	}
	return none, failure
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
	var refusal *string
	if missingNativeHistory {
		if line, ok := harnessStartupRefusalLine(errorArg); ok {
			refusal = &line
		}
	}
	var detail string
	if refusal != nil {
		// The worker's own refusal, not the relay error that surfaced it.
		detail = *refusal
	} else if missingNativeHistory {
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
	if refusal != nil {
		return newMissingNativeHistoryError(detail), nil
	}
	if missingNativeHistory {
		return errorArg, nil
	}
	return fmt.Errorf("%s: %w", detail, errorArg), nil
}

// Go: ctx carries the worker permit that Rust reads from its task-local
// owner; the target teardown below requires it. The first result is Rust's
// `Ok(error)`, the second its `Err`.
func (c *Controller) RollbackFailedResume(ctx context.Context, sessionID string, previous *core.SessionRecord, sourceEnvironment *store.EnvironmentRecord, recreatedManagedWorktree bool, errorArg error, preserveSourceOnShutdown bool, notify func(l10n.Message)) (error, error) {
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
	cleanupExecutor := func() core.CancellableProcessExecutor {
		e := core.CancellableProcessExecutorWithTimeout(15 * time.Second)
		e.OnNotice = notify
		return e
	}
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
				cleanupExecutor(),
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
				cleanupExecutor(),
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
		// The lifecycle line reports the failure's severity with this
		// first line; the full diagnostic stays visible at the default
		// level here.
		slog.Info("resume failed", "session_id", sessionID, "error", detail)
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
	failure := applyFailedResumeRollbackWithOwnership(record, previous, currentOwnsManagedCheckout, original, cleanupErrorText, preserveSourceOnShutdown)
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

// A parked source may be restored only by the Move that retained its
// environment and captured it. Ordinary Resume cannot unpark it here.
// refuseRunningResume refuses a fresh Resume of a session that is running.
func refuseRunningResume(previous *core.SessionRecord) error {
	if previous.State == core.SessionStateRunning {
		return fmt.Errorf("session %s is not stopped, lost, or retryable", previous.ID)
	}
	return nil
}

func validateResumeSourceState(previous *core.SessionRecord, move *core.MoveOperation, hasPinnedGeneration bool) error {
	transferring := move != nil
	parkedMove := transferring && move.HoldsSourceEnvironment() && previous.Target != nil &&
		(move.CheckpointRetained() || hasPinnedGeneration)
	if previous.State == core.SessionStateStopped || previous.State == core.SessionStateLost ||
		previous.State == core.SessionStateError ||
		(previous.State == core.SessionStateRunning && !transferring && previous.Target != nil) ||
		(transferring && previous.State == core.SessionStateClosing) ||
		(parkedMove && previous.State == core.SessionStateParked) {
		return nil
	}
	return fmt.Errorf("session %s is not stopped, lost, or retryable", previous.ID)
}

func worktreeCleanupNotice(worktreeRoot string, errorArg error) l10n.Message {
	return l10n.Msg(
		"Mjolnir could not remove the worktree at %s: %s. Remove it with `git worktree remove --force %s`.",
		worktreeRoot,
		alternateErrorText(errorArg),
		worktreeRoot,
	)
}

// ErrReplacementResumeHandedOff tells the lifecycle that shutdown left the
// detached source ready for the next daemon to retry.
var ErrReplacementResumeHandedOff = core.OperationCancelled("host replacement resume handed off to the next daemon")

func applyFailedResumeRollbackWithOwnership(current *core.SessionRecord, previous *core.SessionRecord, currentOwnsManagedCheckout bool, originalError string, cleanupError *string, preserveSourceOnShutdown bool) error {
	if cleanupError == nil {
		// A resume that was accepted already moved the session to the
		// destination workspace; rolling back target resources must not
		// undo that confirmed move.
		workspaceID := current.WorkspaceID
		*current = *previous
		current.WorkspaceID = workspaceID
		if preserveSourceOnShutdown && previous.State == core.SessionStateError && previous.Target == nil {
			return ErrReplacementResumeHandedOff
		}
		if (previous.State == core.SessionStateClosing || previous.State == core.SessionStateParked) && previous.Target != nil {
			// Cross-target Move retained the source environment across
			// destination provisioning: preserve the source state and target
			// so the Move failure handler can restart the source agent in
			// place.
			current.State = previous.State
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
	restoreProjectionAfterFailedResumeWithResults(sessionID, canonicalSession, discardQueuedPrompts, mirrorProjectedResults{})
}

func restoreProjectionAfterFailedResumeWithResults(sessionID string, canonicalSession *core.CanonicalSessionSnapshot, discardQueuedPrompts bool, results mirrorProjectedResults) {
	var queue *[]core.MaterializedQueuedPrompt
	if discardQueuedPrompts || canonicalSession.UncertainSteering != nil {
		prompts := transcript.MaterializedQueuedPromptsFromCanonical(canonicalSession.QueuedPrompts)
		queue = &prompts
	}
	var cut *store.MirrorMailboxSeed
	if canonicalSession.Mailbox != nil {
		cut = &store.MirrorMailboxSeed{Mailbox: canonicalSession.Mailbox, Ordinal: canonicalSession.EventFrontier}
	}
	advanced, err := store.AdvanceProjectionGenerationIfFrontierWithMirror(
		sessionID, canonicalSession.EventFrontier, canonicalSession.EventFrontierDigest, queue, cut, canonicalSession.UncertainSteering.Operation(),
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
			"session_id", sessionID, "operation", "resume", "error", alternateErrorText(err))
		return
	}
	results.applyTo(&previousProjection)
	if err := store.SaveRestoredMaterializedSession(&previousProjection, false, cut, canonicalSession.UncertainSteering.Operation()); err != nil {
		slog.Error("could not restore the durable projection after a failed resume",
			"session_id", sessionID, "operation", "resume", "error", alternateErrorText(err))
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

// MissingResumeDirectory returns the original directory only when a direct
// attachment can be replaced on its own bare target. Probe errors, including
// an unreachable SSH host, never prove absence.
func (c *Controller) MissingResumeDirectory(sessionID, targetID string, executor core.CommandExecutor) string {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.TargetTemplateID != targetID ||
		(session.State != core.SessionStateStopped && !(session.State == core.SessionStateError && session.Target != nil)) {
		return ""
	}
	checkout, err := c.State.Checkout(sessionID)
	attached, ok := checkout.(core.CheckoutAttached)
	if err != nil || !ok {
		return ""
	}
	target, err := c.Config.EnsureTargetEnabled(targetID)
	if err != nil || !core.IsBareProjectTarget(target) {
		return ""
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
	if err != nil || plan != client.ResumePlanInPlace {
		return ""
	}
	if session.Target != nil {
		backend, err := targets.BackendLocator(session.Target, session, &c.Config)
		if err != nil || backend.HostOS() != target.HostOS() || !templateNamesRetainedPlacement(target, session.Target, &backend) {
			return ""
		}
	} else if runtime := session.TargetRuntime; runtime != nil {
		if runtime.HostOS() != target.HostOS() {
			return ""
		}
		if ssh, remote := target.(core.TargetTemplateSshBare); remote {
			recorded, ok := runtime.Connection.(core.TargetConnectionSsh)
			if !ok {
				return ""
			}
			current := core.SshTargetFromSshConnection(&ssh.SSH)
			prior := core.SshTargetFromSshConnection(&recorded.SSH)
			if !core.SameSshPlace(&prior, &current) {
				return ""
			}
		}
	}
	if !c.resumeDirectoryMissing(session, targetID, target, attached.Path, executor) {
		return ""
	}
	return attached.Path
}

// MissingResumeDirectoryOffer is what a client needs to ask for another
// directory: the confirmed-missing original, the target it belongs to, whether
// the recovery copy may hold tracked edits Resume can apply, and the receipt
// that a launch into the replacement carries.
type MissingResumeDirectoryOffer struct {
	OriginalDirectory        string
	TargetID                 string
	HasSavedUncommittedEdits bool
	Receipt                  core.ResumeRepositorySourceReceipt
}

// PreflightMissingResumeDirectory is the only preflight answer for a missing
// attached directory; both resume preflights and their words come from it. It
// is nil unless MissingResumeDirectory confirms the absence. It selects the
// copy a replacement launch would select (restoreScopeNativeHistory), as
// admission does, and refuses as admission does when no copy verifies, since
// another directory would not help. Saved edits are read from that selection;
// the answer is advisory, because only deriving the patch against the chosen
// directory can say whether the edits apply. A copy whose edits cannot be
// inspected offers none, and Resume reports the cause if the person asks for
// them. repair holds the answers this preflight already has about the kept
// environment (PreflightResumeRepair); they are not asked again.
func (c *Controller) PreflightMissingResumeDirectory(ctx context.Context, sessionID, targetID string, repair ResumeRepairPreflight, executor core.CommandExecutor) (*MissingResumeDirectoryOffer, error) {
	original := c.MissingResumeDirectory(sessionID, targetID, executor)
	if original == "" {
		return nil, nil
	}
	session := *c.State.Sessions.GetShared(sessionID)
	offer := &MissingResumeDirectoryOffer{OriginalDirectory: original, TargetID: targetID, Receipt: AdvisoryResumeRepositoryReceipt(&session)}
	// Admission decides from the same facts: a retained checkout without a
	// native conversation recovers without a copy (parentRecoverySelection),
	// and anything else needs a verified one. An environment observed absent
	// retains nothing, as admission's resumeEnvironmentAbsent route finds;
	// only that positive evidence counts, so an unknown one stays retained.
	absent := resumeClassifiesEnvironment(&session) && repair.observe != nil && repair.observe() == observationAbsent
	retained := session.Target != nil && !absent && (session.State != core.SessionStateStopped || repair.keptTarget)
	selection, err := selectRestoreSourceContext(ctx, &session, &c.Config, restoreScopeNativeHistory, nil)
	if err != nil {
		return nil, err
	}
	source := selection.Source
	if !retained || session.NativeSessionID != nil {
		source, err = selection.intoSource()
		if err != nil {
			return nil, err
		}
	}
	if !retained {
		if _, none := source.(restoreSourceNone); none {
			if absent {
				return nil, absentNoCheckpointRefusal(sessionID)
			}
			return nil, noRecoveryCopyRefusal()
		}
	}
	if id := resumeRestoreSourceId(source); id != nil {
		offer.Receipt.CheckpointSha256 = restoreSourceIdReceiptKey(id)
	}
	_, err = selection.HasSavedUncommittedEdits(ctx, &session, &c.Config)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	_, deliberate := savedEditsReason(err)
	switch {
	case err == nil:
		offer.HasSavedUncommittedEdits = true
	case !deliberate:
		slog.Warn("could not inspect saved edits; offering the replacement directory without them", "session_id", sessionID, "error", err)
	}
	return offer, nil
}

// The relay applies the launch prefix once, before it promotes queued work.
// Installing context on the controller connection would be too late.
func resumeDirectoryNotice(operationID, original, destination string, edits *replacementEdits) *core.ResumeDirectoryLaunch {
	note := fmt.Sprintf("Your original working directory %q was deleted. This session resumed in %q.", original, destination)
	if edits == nil {
		note += " Uncommitted edits from the old directory were not restored."
	} else {
		note += " Saved tracked edits are in the working tree. Staging was not preserved. New files are intent-to-add."
		if edits.stagingDiffers {
			note += " The saved index differed from the working tree."
		}
	}
	return &core.ResumeDirectoryLaunch{OperationID: operationID, PromptContext: note}
}

// absentNoCheckpointRefusal is the final answer for a session whose target is
// confirmed absent and that has no recovery copy to restore.
func absentNoCheckpointRefusal(sessionID string) core.Refusal {
	return core.RefusalPreconditionf("The target is confirmed absent and this session has no checkpoint to restore. Run `%s` to clean up its remaining resources.", core.MjCommand("destroy --session "+sessionID)).Final()
}

func directoryReplacementRefusal() error {
	return core.RefusalPreconditionf("Use --project-directory only when the original attached directory is missing and you are resuming on the same bare target.")
}

// MissingResumeDirectoryWords gives preflight and admission the same recovery command.
func MissingResumeDirectoryWords(sessionID, path string) l10n.Message {
	return l10n.Msg("The working directory %s no longer exists. Choose another directory with `%s`, or recreate the original directory (for a Git worktree, run `git worktree add`).",
		path, core.MjCommand("resume --session "+sessionID+" --project-directory <path>"))
}

func missingResumeDirectoryRefusal(sessionID, path string, mirror *checkpoint.VerifiedPublishedMirror) error {
	words := MissingResumeDirectoryWords(sessionID, path)
	if mirror != nil && holdsCopiedGit(mirror.Manifest()) {
		words = l10n.Msg("%s %s", words, attachedGitGuidance(sessionID))
	}
	return core.RefusalPreconditionMsg(words)
}

// Keep the session filed under its original bundle. Only its attached
// checkout and source snapshot change. Legacy sessions derive identity from the path.
func applyResumeDirectory(record *core.SessionRecord, replacement *PreparedDirectoryProject) {
	record.ProjectDirectory = &replacement.Directory
	if record.Project != nil {
		record.Project = replacement.Project
	}
}

func (c *Controller) resumeDirectoryMissing(previous *core.SessionRecord, targetID string, target core.TargetTemplate, path string, executor core.CommandExecutor) bool {
	var backend core.TargetsTargetLocator
	if locator, ok := previous.Target.(core.TargetLocatorSshHostBare); ok && targetID == previous.TargetTemplateID {
		var err error
		backend, err = targets.BackendLocator(locator, previous, &c.Config)
		if err != nil {
			return false
		}
	} else {
		switch template := target.(type) {
		case core.TargetTemplateLocalBare:
			present, err := core.DirectoryPresent(path)
			return err == nil && !present
		case core.TargetTemplateSshBare:
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			backend = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
		default:
			return false
		}
	}
	present, err := workerstaging.DirectoryAvailable(&backend, path, executor)
	return err == nil && !present
}

// An attached Resume uses the files already in the directory.
func attachedGitGuidance(sessionID string) l10n.Message {
	return l10n.Msg("Resume does not restore these Git changes. Before resuming, export uncommitted edits with `%s` and unpushed commits with `%s`.",
		core.MjCommand("export --session "+sessionID+" --kind patch --out edits.patch"),
		core.MjCommand("export --session "+sessionID+" --kind bundle --out edits.bundle"))
}

// Keep translations for stored guidance from before instance-aware commands.
var _ = []l10n.Message{
	l10n.Msg("Resume does not restore these Git changes. Before resuming, export uncommitted edits with `mj export --session %s --kind patch --out edits.patch` and unpushed commits with `mj export --session %s --kind bundle --out edits.bundle`.", "", ""),
	l10n.Msg("The target is confirmed absent and this session has no checkpoint to restore. Run `mj destroy --session %s` to clean up its remaining resources.", ""),
}

// A failed replacement must not offer the synthetic prompt to a later manual resume.
func withoutHostReplacementContinuation(snapshot *core.CanonicalSessionSnapshot, id string) *core.CanonicalSessionSnapshot {
	cloned := *snapshot
	cloned.QueuedPrompts = slices.DeleteFunc(slices.Clone(snapshot.QueuedPrompts), func(q core.CanonicalQueuedPrompt) bool { return q.CommandID == id })
	return &cloned
}
