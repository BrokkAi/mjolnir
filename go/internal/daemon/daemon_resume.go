// Port of mj-daemon/src/daemon/resume.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const archiveHandoffRefusal = "archive_handoff_yield"

var resumeProvisioningTestHook atomic.Pointer[func(context.Context)]

//nolint:unused // The replacement reconciler calls this API in the next slice.
type ec2HostResumeOutcome string

type hostReplacementResume struct {
	replacementID, expectedUpdatedAt, expectedNewOperation string
}

// replacementResumeEligible runs on the controller snapshot held by the lifecycle.
// Mirror verification is enforced by the controller's pinned selection before provisioning.
func replacementResumeEligible(c *controller.Controller, sessionID, lineage string, origin *hostReplacementResume) (bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return false, nil
	}
	if core.Ec2ResumeOriginDecision(core.Ec2ResumeOriginInput{State: session.State, HasTarget: session.Target != nil, UpdatedAt: session.UpdatedAt, ExpectedUpdatedAt: origin.expectedUpdatedAt, PublishedMirrorAtMs: session.PublishedMirrorAtMs, OwnedCheckout: true, AdditionalMounts: len(session.AdditionalMounts), DestinationMatches: true, MirrorVerified: true}) != core.Ec2ResumeStart {
		return false, nil
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return false, err
	}
	_, borrowed := checkout.(core.CheckoutBorrowed)
	owner, known := c.State.EnvironmentOwnerID(sessionID)
	matches := ec2BoundToOperation(c.Config, core.Ec2RecordsDir(), lineage, origin.expectedNewOperation)
	d := core.Ec2ResumeOriginDecision(core.Ec2ResumeOriginInput{State: session.State, HasTarget: session.Target != nil, UpdatedAt: session.UpdatedAt, ExpectedUpdatedAt: origin.expectedUpdatedAt, PublishedMirrorAtMs: session.PublishedMirrorAtMs, OwnedCheckout: !borrowed && (!known || owner == sessionID), AdditionalMounts: len(session.AdditionalMounts), DestinationMatches: matches, MirrorVerified: true})
	return d == core.Ec2ResumeStart, nil
}

//nolint:unused // The replacement reconciler calls this API in the next slice.
func (r *RuntimeState) resumeSessionForHostReplacement(ctx context.Context, candidate core.Ec2ResumeCandidate, targetName, replacementID, expectedNewOp string) (ec2HostResumeOutcome, error) {
	session, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadDurableSessionRecord(candidate.SessionID) })
	if err != nil {
		return "failed", err
	}
	if session == nil {
		return "skipped", nil
	}
	request := client.ResumeSessionRequest{SessionID: session.ID, WorkspaceID: session.WorkspaceID, ProfileID: session.LastProfile, TargetTemplateID: targetName}
	origin := &hostReplacementResume{replacementID, candidate.ExpectedUpdatedAt, expectedNewOp}
	control := NewLifecycleControl()
	started, err := r.startResumeSessionInner(ctx, request, control, false, false, nil, origin, nil)
	if err != nil {
		return "failed", err
	}
	return waitHostReplacementResume(ctx, candidate, started, control)
}

func waitHostReplacementResume(ctx context.Context, candidate core.Ec2ResumeCandidate, started startedLifecycle, control LifecycleControl) (ec2HostResumeOutcome, error) {
	result, err := waitStartedLifecycle(ctx, started)
	if errors.Is(err, controller.ErrReplacementResumeHandedOff) {
		return "failed", err
	}
	if err != nil {
		current, loadErr := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadDurableSessionRecord(candidate.SessionID) })
		if loadErr != nil {
			return "failed", errors.Join(err, loadErr)
		}
		if current != nil && core.Ec2ResumeOriginDecision(core.Ec2ResumeOriginInput{FailedAfterStart: true, HasTarget: current.Target != nil}) == core.Ec2ResumePreserveAttachedTarget {
			// The controller retains the destination when startup might have succeeded.
			return "failed", err
		}
		// Shutdown before acceptance has no controller rollback to signal a retry.
		if control.StoppedForShutdown() && current != nil && current.State == core.SessionStateError && current.Target == nil && current.UpdatedAt == candidate.ExpectedUpdatedAt {
			return "failed", core.OperationCancelled(err.Error())
		}
		return "failed", err
	}
	if done, ok := result.(daemonLifecycleResultDone); ok && done.idleSkipped {
		return "skipped", nil
	}
	return "resumed", nil
}

//nolint:unused // The replacement reconciler records failures in the next slice.
func (r *RuntimeState) recordHostReplacementResumeFailure(ctx context.Context, candidate core.Ec2ResumeCandidate, words l10n.Message) (bool, error) {
	return blocking(ctx, func() (bool, error) {
		return store.RecordEc2ReplacementResumeFailureIfUnchanged(candidate.SessionID, candidate.ExpectedUpdatedAt, words.English(), &words)
	})
}

// One selection for both archive execution and its reclaimable preview.
// Rust: `RuntimeState::archive_selection`.
func runtimeStateArchiveSelection(controllerArg *controller.Controller, now time.Time, days uint32) (history.ArchiveSelection, error) {
	selection, err := history.SelectSessionsToArchiveFromState(&controllerArg.State, now, days)
	if err != nil {
		return history.ArchiveSelection{}, err
	}
	selection.Ready = slices.DeleteFunc(selection.Ready, func(id string) bool {
		return controllerArg.DeferredCleanupFailureUnchanged(id)
	})
	return selection, nil
}

// Reserve the host resources a resume would create before its potentially
// long preflight begins. The caller holds the lease until the resume finishes,
// which is after the resumed session is saved as `Provisioning`.
//
// The allocation decided here is the one decision for this resume: the
// caller carries it into the controller's resume as the sizeless default,
// so provisioning uses exactly the size reserved. A sizeless session's
// default is resolved inside admission from admission's own capacity
// sample, so it is clamped to the same totals the lease is checked against
// even when nothing was published beforehand. Requested and stored sizes are
// admitted as given.
//
// A stopped session that still holds its target after
// CleanupStoppedTargetForResume kept it restarts that container in place, so
// its lease is the size the container is charged at now
// (core.CountedContainerAllocation), whatever the request or the bundle
// says. When that size is unknown, the lease is sized like any other resume,
// as the repair of a failed session is, rather than refusing a sizeless
// lease and leaving the kept checkout with no way back.
func (r *RuntimeState) reserveResumeContainerCapacity(ctx context.Context, request *client.ResumeSessionRequest, reopenedKept bool) (containerAdmission, error) {
	launch, err := blocking(ctx, func() (containerLaunch, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return containerLaunch{}, err
		}
		session := loaded.State.Sessions.GetShared(request.SessionID)
		if session == nil {
			return containerLaunch{}, fmt.Errorf("unknown session %s", core.RustDebugString(request.SessionID))
		}
		launch := containerLaunch{
			targetID:         request.TargetTemplateID,
			allocation:       request.ResourceAllocation,
			defaultForBundle: &session.BundleID,
			sessionID:        &request.SessionID,
			// The session's own record may already charge a container (a
			// reopened target, a failed session kept in place); this resume
			// replaces that charge and must not be refused for sharing the
			// pool with itself.
			replaced: map[string]struct{}{request.SessionID: {}},
		}
		if launch.allocation == nil {
			launch.allocation = session.ResourceAllocation
		}
		if (session.State == core.SessionStateStopped || reopenedKept) && session.Target != nil {
			if counted := core.CountedContainerAllocation(session); counted != nil {
				launch.allocation = counted
				launch.defaultForBundle = nil
			}
		}
		return launch, nil
	})
	if err != nil {
		return containerAdmission{}, err
	}
	return r.admitContainerLaunch(ctx, launch)
}

func (r *RuntimeState) lossAffectedWorkerIsAttached(ctx context.Context, sessionID string) (bool, error) {
	workers, err := blocking(ctx, func() ([]string, error) { return controller.LossAffectedWorkers(sessionID) })
	if err != nil {
		return false, err
	}
	for _, worker := range workers {
		handle, err := r.sessionManager.FindSession(ctx, worker)
		if err != nil {
			return false, err
		}
		if handle != nil && handle.CurrentView().Connected {
			return true, nil
		}
	}
	return false, nil
}

func sessionConfirmedTerminatedEc2(session *core.SessionRecord) (bool, error) {
	return controller.SessionConfirmedTerminatedEc2(session)
}

// Inspect the actor's attachment before probing a target for explicit recovery.
// The answer is nil when an attached worker made probing unnecessary.
func (r *RuntimeState) classifyDisconnectedTarget(ctx context.Context, session *core.SessionRecord, control *LifecycleControl) (controller.TargetLossClassification, error) {
	terminatedEc2, err := blocking(ctx, func() (bool, error) { return sessionConfirmedTerminatedEc2(session) })
	if err != nil {
		return nil, err
	}
	var outage error
	// The daemon's first attach to the worker has not ended, for example just
	// after a daemon restart: the worker may be fine and needs no restoring.
	connecting := false
	// A relay can still publish Connected after AWS confirmed termination.
	if !terminatedEc2 {
		handle, err := r.sessionManager.FindSession(ctx, session.ID)
		if err != nil {
			return nil, err
		}
		if handle != nil {
			view := handle.CurrentView()
			if view.Connected {
				return nil, nil
			}
			outage = sessionruntime.StoreOutage(view.Error)
			connecting = view.Connectivity() == client.RelayConnecting
		}
		attached, err := r.lossAffectedWorkerIsAttached(ctx, session.ID)
		if err != nil {
			return nil, err
		}
		if attached {
			return nil, nil
		}
	}
	id := session.ID
	var executor core.CancellableProcessExecutor
	if control != nil {
		executor = control.executor()
	} else {
		executor = core.NewCancellableProcessExecutor(new(atomic.Bool))
	}
	loss, err := blocking(ctx, func() (controller.TargetLossClassification, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		return controller.ClassifyTargetLoss(&loaded, id, &executor)
	})
	if err != nil {
		return nil, err
	}
	switch loss.(type) {
	case controller.TargetLossClassificationLost, controller.TargetLossClassificationMissing:
		return loss, nil
	case controller.TargetLossClassificationReachable:
		if session.State != core.SessionStateError && session.State != core.SessionStateDisconnected && session.State != core.SessionStateStopped {
			if outage != nil {
				return nil, fmt.Errorf("Mjolnir cannot use its database: %w; run the command again once the database works", outage)
			}
			if connecting {
				return nil, errors.New("Mjolnir is still connecting to the session's worker; run the command again once it has connected")
			}
			return nil, errors.New("The host is reachable but its worker is disconnected. Restore the worker connection, then run the command again")
		}
		return loss, nil
	}
	return nil, fmt.Errorf("unknown target loss classification %T", loss)
}

// inspectDisconnectedTarget reports the loss classifyDisconnectedTarget
// confirmed, if any.
func (r *RuntimeState) inspectDisconnectedTarget(ctx context.Context, session *core.SessionRecord, control *LifecycleControl) (controller.ConfirmedTargetLoss, bool, error) {
	classification, err := r.classifyDisconnectedTarget(ctx, session, control)
	if lost, confirmed := classification.(controller.TargetLossClassificationLost); err == nil && confirmed {
		return *lost.Value, true, nil
	}
	return controller.ConfirmedTargetLoss{}, false, err
}

// admitDisconnectedTargetLoss classifies the session's target and commits a
// confirmed loss before Resume uses it.
func (r *RuntimeState) admitDisconnectedTargetLoss(ctx context.Context, session *core.SessionRecord, control *LifecycleControl) (controller.TargetLossClassification, error) {
	classification, err := r.classifyDisconnectedTarget(ctx, session, control)
	lost, confirmed := classification.(controller.TargetLossClassificationLost)
	if err != nil || !confirmed {
		return classification, err
	}
	record := *session
	evidence := *lost.Value
	changed, err := blocking(ctx, func() (core.SessionState, error) {
		return controller.CommitConfirmedTargetLoss(&record, &evidence)
	})
	if err != nil {
		return nil, err
	}
	if err := r.ReloadController(ctx); err != nil {
		return nil, err
	}
	if changed != core.SessionStateError && changed != core.SessionStateStopped {
		return nil, errors.New("The target is gone and this session has no recovery copy")
	}
	return lost, nil
}

// Resume a session, and return nothing.
//
// This used to answer with the whole `MaterializedSession`. That reply
// travels as one JSON frame against `MAX_FRAME_BYTES`, so a session whose
// projection outgrew 8 MiB could not be resumed at all — it built a
// several-hundred-megabyte buffer and then refused to send it. The
// projection is already durable; a viewer reads it from the store.
func (r *RuntimeState) ResumeSession(ctx context.Context, request client.ResumeSessionRequest) error {
	started, err := r.startResumeSession(ctx, request, NewLifecycleControl())
	if err != nil {
		return err
	}
	_, err = waitStartedLifecycle(ctx, started)
	return err
}

// endWithLifecycle runs end once the lifecycle holds a result, or its task
// ended without one. What a lifecycle's work took is moved into the work's
// closure in Rust and goes when the closure does, including when the
// lifecycle never ran it (the request joined an identical operation already
// running, or its task ended first). Here the work releases what it took when
// it ends, and this releases it for a work that did not run.
func endWithLifecycle(what string, sessionID string, result lifecycleWatch, end func()) {
	watcher := result.Clone()
	goLogged(what, func() {
		defer watcher.Close()
		if _, err := runtimeStateWaitLifecycleResult(context.Background(), watcher); err != nil {
			slog.Debug("the lifecycle holding admission ended with a failure", "session_id", sessionID, "task", what, "error", errorChainText(err))
		}
		end()
	})
}

// acquireWorkspaceResumeGate takes the read side of a workspace's resume
// gate, or gives up when the resume is cancelled first (tokio's biased
// `select!` between `wait_until_cancelled` and `read_owned`). A read lock
// that arrives after the resume gave up is released at once.
func acquireWorkspaceResumeGate(ctx context.Context, gate *async.RwLock[struct{}], control *LifecycleControl) error {
	if control.Cancelled.Load() {
		return core.OperationCancelled("Resume cancelled before workspace admission")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cancelled, stopCancelled := watchCancelled(ctx, control)
	defer stopCancelled()
	acquired := make(chan struct{})
	go func() {
		gate.RLock()
		close(acquired)
	}()
	giveUp := func() {
		go func() {
			<-acquired
			gate.RUnlock()
		}()
	}
	select {
	case <-acquired:
		return nil
	case <-cancelled:
		giveUp()
		return core.OperationCancelled("Resume cancelled before workspace admission")
	case <-ctx.Done():
		giveUp()
		return ctx.Err()
	}
}

// borrowerResumeGuard is the registration gate's read side for a session that
// borrows its owner's checkout, or nil for a session that owns its
// environment.
func (r *RuntimeState) borrowerResumeGuard(sessionID string) (*restartWorkspaceHold, error) {
	borrower := withOwner(r, func(owner *runtimeStateOwner) bool {
		owns, known := owner.controller().State.OwnsEnvironment(sessionID)
		return known && !owns
	})
	if !borrower {
		return nil, nil
	}
	gate := r.borrowerRegistrationGate(sessionID)
	if gate == nil {
		return nil, nil
	}
	if _, acquired := gate.TryRLock(); !acquired {
		return nil, core.RefusalPrecondition(core.RepairRefusal(core.SubagentKindWorker).Error())
	}
	return &restartWorkspaceHold{gate: gate}, nil
}

func (r *RuntimeState) startResumeSession(ctx context.Context, request client.ResumeSessionRequest, control LifecycleControl) (startedLifecycle, error) {
	r.waitForPark(ctx, request.SessionID, &control)
	if control.Cancelled.Load() {
		return startedLifecycle{}, core.OperationCancelled("Resume cancelled before admission")
	}
	if err := ctx.Err(); err != nil {
		return startedLifecycle{}, err
	}
	parked, err := r.parkedForResume(request.SessionID, func(*core.SessionRecord) client.ResumeSessionRequest { return request })
	if err != nil {
		return startedLifecycle{}, err
	}
	if parked != nil {
		return r.admitLifecycleMode(ctx, request.SessionID, lifecycleKindUnpark, lifecycleStart{
			origin:       core.LifecycleOriginAutomatic,
			control:      &control,
			phase:        lifecyclePhaseExecuting{},
			parkedResume: &request,
		}, nil, admissionModeReplay, false, unparkWork)
	}
	return r.startResumeSessionWithParent(ctx, request, control, false)
}

func (r *RuntimeState) refuseHeldAccount(ctx context.Context, profileID string) error {
	_, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, r.accountHolds().Refusal(profileID)
	})
	return err
}

// parkedForResume takes the top-level wake and Move from one publication.
// A close or a parked sub-agent takes ordinary Resume. Joining an existing
// wake does not decide whether to launch again.
func (r *RuntimeState) parkedForResume(sessionID string, asked func(*core.SessionRecord) client.ResumeSessionRequest) (*core.SessionRecord, error) {
	var move *core.MoveOperation
	var joining bool
	record := withOwner(r, func(owner *runtimeStateOwner) *core.SessionRecord {
		record, _, waking := owner.unparkable(sessionID)
		if !waking || owner.controller().State.Subagents.ContainsKey(sessionID) {
			return nil
		}
		if current := owner.committed(); current != nil {
			move = current.Moves.GetShared(sessionID)
		}
		active := owner.lifecycle[sessionID]
		joining = active != nil && active.kind == lifecycleKindUnpark && active.isJoinable()
		return &record
	})
	if record == nil {
		return nil, nil
	}
	if joining {
		return record, validateParkedResumeRequest(asked(record), record, nil, nil)
	}
	return record, validateParkedResumeRequest(asked(record), record, move, r.accountHolds())
}

// A new parked Resume preserves a failed Move's source for retry. Input
// can still put it back into service and release the old capture (#2353).
func validateParkedResumeRequest(request client.ResumeSessionRequest, record *core.SessionRecord, move *core.MoveOperation, holds controller.AccountHolds) error {
	if request.ProjectDirectory != nil {
		return core.RefusalPreconditionf("This session is parked, so it wakes in the directory it already uses. Resume it without choosing another working directory.").Final()
	}
	if !keepsPlacement(request, record) {
		return core.RefusalPreconditionf("This session is parked, and Resume starts it where it is. Use `%s` to change its profile, target, mounts or size, or change its workspace once it runs.", core.MjCommand("move")).Final()
	}
	if err := controller.ValidateResumeMove(move); err != nil {
		return err
	}
	return holds.Refusal(record.LastProfile)
}

// keepsPlacement is whether the request leaves the session where record has it.
func keepsPlacement(request client.ResumeSessionRequest, record *core.SessionRecord) bool {
	return request.WorkspaceID == record.WorkspaceID &&
		request.ProfileID == record.LastProfile &&
		request.TargetTemplateID == record.TargetTemplateID &&
		(request.AdditionalMounts == nil || slices.Equal(*request.AdditionalMounts, record.AdditionalMounts)) &&
		(request.ResourceAllocation == nil || reflect.DeepEqual(request.ResourceAllocation, record.ResourceAllocation))
}

func validateFailedLaunchRequest(request client.ResumeSessionRequest, record *core.SessionRecord) error {
	if request.ProjectDirectory != nil {
		return core.RefusalPreconditionf("Retry launch uses the session's stored launch request. Retry without choosing another working directory.").Final()
	}
	if !keepsPlacement(request, record) ||
		request.RepositoryPreflight != nil || request.DiscardQueue {
		return core.RefusalPreconditionf("Retry launch uses the session's stored launch request. Retry without changing its settings.").Final()
	}
	return nil
}

func (r *RuntimeState) startResumeSessionWithParent(ctx context.Context, request client.ResumeSessionRequest, control LifecycleControl, fromParent bool) (startedLifecycle, error) {
	return r.startResumeSessionOrigin(ctx, request, control, fromParent, false)
}

func (r *RuntimeState) startResumeSessionOrigin(ctx context.Context, request client.ResumeSessionRequest, control LifecycleControl, fromParent, fromAutoSuspended bool) (startedLifecycle, error) {
	// Once teardown begins, only Destroy can continue. Say so before a failed
	// first launch checks or prepares its hosts; admission asks again.
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, refuseAfterTeardown(request.SessionID)
	}); err != nil {
		return startedLifecycle{}, err
	}
	for {
		failed, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadFailedLaunchRecord(request.SessionID) })
		if err != nil {
			return startedLifecycle{}, err
		}
		var hosts *windowsCreateHostInventory
		if failed != nil {
			if err := validateFailedLaunchRequest(request, failed); err != nil {
				return startedLifecycle{}, err
			}
			// Retry relaunches the stored profile, which acceptance checks
			// is unchanged (store.BeginFailedLaunchRetry).
			if err := r.refuseHeldAccount(ctx, failed.LastProfile); err != nil {
				return startedLifecycle{}, err
			}
			inventory, err := windowsCreateHosts(ctx, request.SessionID)
			if err != nil {
				return startedLifecycle{}, err
			}
			inventory, err = prepareRecoveringCreateHosts(ctx, failed, inventory, &control)
			if err != nil {
				return startedLifecycle{}, err
			}
			hosts = &inventory
		}
		started, err := r.startResumeSessionInner(ctx, request, control, fromParent, fromAutoSuspended, hosts, nil, nil)
		if !errors.Is(err, errWindowsCreateDestinationChanged) {
			return started, err
		}
	}
}

func resumeOptions(request client.ResumeSessionRequest, rebindWorkspaceID *string, replacement *hostReplacementResume) store.SessionResumeOptions {
	return store.SessionResumeOptions{
		RequireVerifiedMirror:   replacement != nil,
		FromHostReplacement:     replacement != nil,
		AdditionalMounts:        request.AdditionalMounts,
		ResourceAllocation:      request.ResourceAllocation,
		DiscardQueue:            request.DiscardQueue,
		RebindWorkspaceID:       rebindWorkspaceID,
		ProjectDirectory:        request.ProjectDirectory,
		RestoreUncommittedEdits: request.RestoreUncommittedEdits,
	}
}

type resumeRoute int

const (
	resumeRestore resumeRoute = iota
	resumeAlreadyRunning
	resumeInspectLoss
)

// decideOrdinaryResume checks local launch prerequisites only for a restore.
// Preflight supplies published attachment evidence. Admission asks the live
// manager on every pass under the permit, including after preparation.
func (r *RuntimeState) decideOrdinaryResume(c *controller.Controller, session *core.SessionRecord, move *core.MoveOperation, profileID, targetID string, connected bool) (resumeRoute, error) {
	remote := core.LocatorNeedsConnection(session.Target)
	// A local container may have disappeared while Move awaited readiness.
	// An attached worker still makes Resume a no-op.
	inspect := remote || (move != nil && move.StartsParkedSession(session.State) && core.SessionOwnsContainer(session))
	running := session.State == core.SessionStateRunning && (!inspect || connected)
	if running && remote {
		// A relay can still publish Connected after AWS confirmed termination.
		terminated, err := sessionConfirmedTerminatedEc2(session)
		if err != nil {
			return 0, err
		}
		running = !terminated
	}
	if !running {
		// A held source must not be cleaned up or marked lost by Resume.
		if err := controller.ValidateResumeMove(move); err != nil {
			return 0, err
		}
	}
	if err := c.EnsureSupportedOnWindowsTarget(session.ID, &targetID, "resume"); err != nil {
		return 0, err
	}
	if running {
		return resumeAlreadyRunning, nil
	}
	if inspect && (session.State == core.SessionStateRunning || session.State == core.SessionStateDisconnected || session.State == core.SessionStateError) {
		return resumeInspectLoss, nil
	}
	// Only a mirror-backed conversion needs its retained host classified.
	if session.State == core.SessionStateStopped && session.Target == nil {
		checkout, err := c.State.Checkout(session.ID)
		if err != nil {
			return 0, err
		}
		plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
		if err == nil && plan == client.ResumePlanNeedsDaemonDecision {
			return resumeInspectLoss, nil
		}
	}
	return resumeRestore, c.ValidateResumeLaunch(session, profileID, targetID, r.accountHolds())
}

func (r *RuntimeState) startResumeSessionInner(ctx context.Context, request client.ResumeSessionRequest, control LifecycleControl, fromParent, fromAutoSuspended bool, hosts *windowsCreateHostInventory, replacement *hostReplacementResume, replay *store.SessionResumeIntent) (startedLifecycle, error) {
	gate := r.workspaceResumeGate(request.WorkspaceID)
	if err := acquireWorkspaceResumeGate(ctx, gate, &control); err != nil {
		return startedLifecycle{}, err
	}
	hold := &restartWorkspaceHold{gate: gate}
	holdTransferred := false
	defer func() {
		if !holdTransferred {
			hold.release()
		}
	}()
	// Resuming a borrower attaches it to its owner's checkout, as a
	// registration does, so it takes the registration gate's read side for as
	// long as the resume runs. It is refused only while a suspend-blocker
	// repair holds the gate.
	borrowerHold, err := r.borrowerResumeGuard(request.SessionID)
	if err != nil {
		return startedLifecycle{}, err
	}
	releaseBorrowerHold := func() {
		if borrowerHold != nil {
			borrowerHold.release()
		}
	}
	borrowerHoldTransferred := false
	defer func() {
		if !borrowerHoldTransferred {
			releaseBorrowerHold()
		}
	}()
	retry, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadFailedLaunchRecord(request.SessionID) })
	if err != nil {
		return startedLifecycle{}, err
	}
	if retry != nil && replacement == nil && replay == nil {
		record := *retry
		if err := validateFailedLaunchRequest(request, &record); err != nil {
			return startedLifecycle{}, err
		}
		if hosts == nil {
			return startedLifecycle{}, errWindowsCreateDestinationChanged
		}
		encoded, err := core.SerdeJSON(request)
		if err != nil {
			return startedLifecycle{}, err
		}
		return r.startFailedLaunchRetry(ctx, record, string(encoded), control, *hosts)
	}
	sessionID := request.SessionID
	profileID := request.ProfileID
	targetTemplateID := request.TargetTemplateID
	workspaceID := request.WorkspaceID
	operationSessionID := sessionID
	requestJSON, err := json.Marshal(request)
	if err != nil {
		return startedLifecycle{}, err
	}
	var encodedKey []byte
	if fromParent || fromAutoSuspended {
		encodedKey, err = core.SerdeJSON([]any{request, fromParent, fromAutoSuspended})
	} else {
		encodedKey, err = core.SerdeJSON(request)
	}
	if err != nil {
		return startedLifecycle{}, err
	}
	key := string(encodedKey)
	if replacement != nil {
		key = "host-replacement:" + replacement.replacementID
	}
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	accept := sync.OnceFunc(func() { accepted.SendReplace(&async.Result[struct{}]{}) })
	var preparedDestination *core.TargetsTargetLocator
	destinationChecked := false
	start := lifecycleStartRequest(key, &workspaceID, &control)
	mode := admissionModeFreshRequest
	if replay != nil {
		start.replayResumeID = &replay.OperationID
		mode = admissionModeReplay
		if replay.ReopenedKept {
			control.GrantCommit()
		}
		accept()
	}
	origin := store.SessionResumeOriginOrdinary
	if fromParent {
		origin = store.SessionResumeOriginParent
	} else if fromAutoSuspended {
		origin = store.SessionResumeOriginAutoSuspended
	}
	fanOut := origin == store.SessionResumeOriginOrdinary && replacement == nil
	result, err := r.admitLifecycleMode(ctx, sessionID, lifecycleKindResume, start, acceptance, mode, false,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission, prepared *controller.PreparedWorker) (_ daemonLifecycleResult, passErr error) {
			// Check local refusals under admission, then take the running no-op.
			// Provisioning prepares its helper, rechecks the prepared destination
			// after cleanup, and rebinds the workspace with its first durable
			// resume write.
			// The holds and the acceptance sender end with the work, accepted or
			// not. A pass that only asks for preparation keeps them for the next.
			defer func() {
				var request *lifecyclePreparation
				if !errors.As(passErr, &request) {
					releaseBorrowerHold()
					hold.release()
					accepted.Close()
				}
			}()
			if replay != nil && replay.Phase == store.SessionResumePhasePostRunning {
				loaded, err := blocking(ctx, controller.ControllerLoad)
				if err != nil {
					return nil, err
				}
				executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
				if err := loaded.FinishPublishedResume(ctx, sessionID, request.DiscardQueue, &executor); err != nil {
					return nil, err
				}
				return state.finishResume(ctx, sessionID, &control, fanOut)
			}
			session, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadDurableSessionRecord(sessionID) })
			if err != nil {
				return nil, err
			}
			if replacement != nil {
				eligible, err := blocking(ctx, func() (bool, error) {
					loaded, err := controller.ControllerLoad()
					if err != nil {
						return false, err
					}
					return replacementResumeEligible(&loaded, sessionID, targetTemplateID, replacement)
				})
				if err != nil {
					return nil, err
				}
				if !eligible {
					accept()
					return daemonLifecycleResultDone{idleSkipped: true}, nil
				}
			}
			if fromAutoSuspended && replay == nil {
				if session == nil {
					return nil, errors.New("child session no longer exists")
				}
				if session.State != core.SessionStateRunning {
					snapshot, err := blocking(ctx, func() (store.ActorSubmissionSnapshot, error) { return store.ActorSubmissionCheck(sessionID, nil) })
					if err != nil {
						return nil, err
					}
					if !core.IsAutoSuspendedChild(session, snapshot.CloseKind, snapshot.AutoSuspended) {
						return nil, core.RefusalPreconditionf("child session is closing or stopped; queued message was not delivered")
					}
				}
			}
			if fromParent && replay == nil {
				scheduled, err := blocking(ctx, func() (bool, error) {
					child, err := store.LoadSubagent(sessionID)
					if err != nil {
						return false, err
					}
					return child != nil && child.ResumeWithParent, nil
				})
				if err != nil {
					return nil, err
				}
				if !scheduled || session == nil || session.State != core.SessionStateStopped {
					accept()
					return daemonLifecycleResultDone{}, nil
				}
			}
			checked, err := blocking(ctx, controller.ControllerLoad)
			if err != nil {
				return nil, err
			}
			// The original request remains the join key. Replay uses the placement
			// currently bound to the session, including any adopted Move.
			request := request
			if replay != nil && session != nil {
				request.ProfileID, request.TargetTemplateID = session.LastProfile, session.TargetTemplateID
			}
			effectiveTarget := request.TargetTemplateID
			if effectiveTarget == "" {
				if current := checked.State.Sessions.GetShared(sessionID); current != nil {
					effectiveTarget = current.TargetTemplateID
				}
			}
			if effectiveTarget != "" {
				releaseEc2Guard, err := state.acquireEc2AdmissionGuard(&checked.Config, effectiveTarget)
				if err != nil {
					return nil, err
				}
				defer releaseEc2Guard()
			}
			route := resumeRestore
			if replay == nil && replacement == nil && session != nil {
				var connected bool
				if session.State == core.SessionStateRunning {
					handle, err := state.sessionManager.FindSession(ctx, sessionID)
					if err != nil {
						return nil, err
					}
					connected = handle != nil && handle.CurrentView().Connected
				}
				route, err = blocking(ctx, func() (resumeRoute, error) {
					move, err := store.LoadMoveOperation(sessionID)
					if err != nil {
						return 0, err
					}
					return state.decideOrdinaryResume(&checked, session, move, request.ProfileID, effectiveTarget, connected)
				})
				if err != nil {
					return nil, err
				}
			}
			if replay == nil && route == resumeRestore && effectiveTarget != "" {
				if _, err := blocking(ctx, func() (struct{}, error) {
					return struct{}{}, store.Ec2PlacementRefusal(checked.Config.Ec2TargetOperation(effectiveTarget), effectiveTarget)
				}); err != nil {
					return nil, err
				}
			}
			if route == resumeAlreadyRunning && replay == nil {
				// A running session already has its directory; a replacement
				// only stands in for one that was deleted.
				if request.ProjectDirectory != nil {
					return nil, core.RefusalPreconditionf("This session is already running in its working directory. Another working directory applies only when a stopped session resumes.").Final()
				}
				accept()
				if fanOut {
					if err := state.resumeOwnedChildren(ctx, sessionID, &control); err != nil {
						return nil, err
					}
				}
				return daemonLifecycleResultDone{}, nil
			}
			if replacement == nil && prepared == nil && !destinationChecked && windowsResumeDestination(&checked, sessionID, request.TargetTemplateID) != nil {
				return nil, &lifecyclePreparation{prepare: func(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
					control.Cancelled = cancelled
					destination, err := prepareWindowsResumeDestination(ctx, sessionID, request.TargetTemplateID, &control)
					if err == nil {
						preparedDestination = destination
						destinationChecked = true
					}
					return nil, err
				}}
			}
			var loss controller.TargetLossClassification
			if route == resumeInspectLoss {
				admitted, err := state.admitDisconnectedTargetLoss(ctx, session, &control)
				if err != nil {
					return nil, err
				}
				loss = admitted
			}
			// Suspend may have produced this stopped placement while
			// Resume waited. The admitted owner finishes its cleanup;
			// a second lifecycle cannot acquire this session now. A
			// target that keeps a checkout no recovery copy covers stays,
			// and Resume restarts it in place.
			if replay == nil && session != nil && session.State == core.SessionStateStopped && session.Target != nil {
				syncExclusion, err := state.sessionManager.HoldLiveSync(ctx, sessionID)
				if err != nil {
					return nil, err
				}
				// The exclusion goes with the cleanup, whether or not it ran.
				defer syncExclusion.Release()
				if _, err := blocking(ctx, func() (struct{}, error) {
					defer syncExclusion.Release()
					loaded, err := controller.ControllerLoad()
					if err != nil {
						return struct{}{}, err
					}
					executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
					return struct{}{}, loaded.CleanupStoppedTargetForResume(ctx, sessionID, &executor, syncExclusion)
				}); err != nil {
					return nil, err
				}
				if err := state.ReloadController(ctx); err != nil {
					return nil, err
				}
			}
			capacity, err := state.reserveResumeContainerCapacity(ctx, &request, replay != nil && replay.ReopenedKept)
			if err != nil {
				return nil, err
			}
			defer capacity.Drop()
			runSuspendTestHook(ctx, &resumeProvisioningTestHook)
			loaded, err := blocking(ctx, controller.ControllerLoad)
			if err != nil {
				return nil, err
			}
			if replacement == nil {
				if _, found := loaded.Config.Targets[request.TargetTemplateID]; !found {
					return nil, fmt.Errorf("unknown target %s", core.RustDebugString(request.TargetTemplateID))
				}
			}
			if err := capacity.validateDestination(&loaded.Config, request.TargetTemplateID); err != nil {
				return nil, err
			}
			// The held EC2 admission belongs to the config checked before preparation.
			// Do not provision a different identity if the configuration changed.
			if state.ec2IdentityForTargetInConfig(&checked.Config, effectiveTarget) != state.ec2IdentityForTargetInConfig(&loaded.Config, effectiveTarget) {
				return nil, ec2TerminatedRefusal(effectiveTarget)
			}
			if replacement == nil && (!sameWindowsResumeDestination(preparedDestination, &checked, sessionID, request.TargetTemplateID) ||
				!sameWindowsResumeDestination(preparedDestination, &loaded, sessionID, request.TargetTemplateID)) {
				return nil, core.RefusalPreconditionf("The target's connection settings changed since the session was suspended; restore them to resume, or destroy the session")
			}
			if replacement == nil {
				if err := loaded.EnsureSupportedOnWindowsTarget(sessionID, &request.TargetTemplateID, "resume"); err != nil {
					return nil, err
				}
				// Check after loss inspection, or recheck a restore against
				// the configuration loaded after preparation and capacity waits.
				if _, err := blocking(ctx, func() (struct{}, error) {
					current := loaded.State.Sessions.GetShared(sessionID)
					return struct{}{}, loaded.ValidateResumeLaunch(current, request.ProfileID, effectiveTarget, state.accountHolds())
				}); err != nil {
					return nil, err
				}
			}
			if replacement != nil {
				eligible, err := replacementResumeEligible(&loaded, sessionID, targetTemplateID, replacement)
				if err != nil {
					return nil, err
				}
				if !eligible {
					accept()
					return daemonLifecycleResultDone{idleSkipped: true}, nil
				}
			}
			var rebindWorkspaceID *string
			if replacement == nil {
				rebind := workspaceID
				rebindWorkspaceID = &rebind
			}
			// The replacement request retains the session's workspace, so no rebind is needed.
			executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
			prep := controller.LifecycleWorker{
				Prepared:        prepared,
				CheckoutRequest: state.restartWorker(&loaded, sessionID, control, prepared).Request,
			}
			if prepared == nil {
				prep.Request = &lifecyclePreparation{prepare: func(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
					return prepareBeforeAdmission(ctx, control.shutdown, cancelled, 0, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
						executor := newDaemonStageReportingExecutor(inner, state, sessionID)
						return loaded.PrepareResumeWorker(ctx, sessionID, &executor), nil
					})
				}}
			}
			options := resumeOptions(request, rebindWorkspaceID, replacement)
			options.MachineFingerprint = capacity.machineFingerprint
			// A cancel that wins the race before the reopen of a kept target
			// commits stops the Resume; after it, the repair finishes.
			if replacement == nil {
				active := withOwner(state, func(owner *runtimeStateOwner) *activeLifecycle { return owner.lifecycle[sessionID] })
				options.Durable = &store.SessionResumeDurable{
					OperationID: active.operationID, Origin: origin, RequestJSON: requestJSON,
				}
				options.CommitGrant = func() bool {
					// Publish before reading the control. Cancel reads the ID
					// after changing the control, so either it sees our ID and
					// queues deletion behind this write, or this grant fails.
					active.resumeIntent.Store(&active.operationID)
					if session != nil && session.State == core.SessionStateStopped {
						return control.GrantCommit() || control.isCommitted()
					}
					return control.isCancellable()
				}
			}
			if _, err := loaded.ResumeSessionWithConfirmedLoss(
				ctx,
				sessionID,
				request.ProfileID,
				request.TargetTemplateID,
				options,
				request.RepositoryPreflight,
				loss,
				&executor,
				accept,
				capacity.allocation,
				prep,
				state.accountHolds(),
			); err != nil {
				// Checkout preparation follows acceptance. Replay the committed
				// intent so a reconnect cannot skip the repair and a settled
				// Move supplies the current profile.
				if replay == nil && options.Durable != nil && errors.Is(err, prep.CheckoutRequest) {
					row, loadErr := store.LoadSessionResumeIntent(sessionID)
					if loadErr != nil {
						return nil, loadErr
					}
					if row == nil || row.OperationID != options.Durable.OperationID {
						return nil, store.ErrSessionResumeIntentStale
					}
					replay = row
				}
				return nil, err
			}
			return state.finishResume(ctx, sessionID, &control, fanOut)
		})
	if err != nil {
		accepted.Close()
		return startedLifecycle{}, err
	}
	// The work gives the hold up when it ends. A request that joined an
	// identical Resume already running, or whose task ended before it ran
	// the work, never runs it; the hold then ends with the lifecycle's result.
	holdTransferred = true
	borrowerHoldTransferred = true
	endWithLifecycle("resume workspace admission", sessionID, result.result, func() {
		hold.release()
		releaseBorrowerHold()
		accepted.Close()
	})
	r.setLifecycleResumeDestination(operationSessionID, profileID, targetTemplateID)
	return result, nil
}

func (r *RuntimeState) finishResume(ctx context.Context, sessionID string, control *LifecycleControl, fanOut bool) (daemonLifecycleResult, error) {
	// The projection stays where it was written. A viewer reads
	// it from the store; shipping it back through the daemon
	// reply put a whole transcript in one IPC frame.

	if _, err := blocking(ctx, func() (struct{}, error) {
		child, err := store.LoadSubagent(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if child != nil && child.ResumeWithParent {
			if err := store.SetSubagentResumeWithParent(sessionID, false); err != nil {
				return struct{}{}, err
			}
		}
		operation, err := store.LoadMoveOperation(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if operation != nil && core.MayRetireAfterExplicitResume(operation) {
			core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindExplicitResumeRetired})
			operation.UpdatedAt = core.FormatChronoRFC3339(time.Now())
			if err := store.SaveMoveOperation(operation); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}); err != nil {
		return nil, err
	}
	if fanOut {
		if err := r.resumeOwnedChildren(ctx, sessionID, control); err != nil {
			return nil, err
		}
	}
	return daemonLifecycleResultDone{}, nil
}

func (r *RuntimeState) resumeOwnedChildren(ctx context.Context, parentID string, control *LifecycleControl) error {
	children, err := blocking(ctx, func() (map[string]client.ResumeSessionRequest, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		state := &loaded.State
		requests := map[string]client.ResumeSessionRequest{}
		relations, err := store.ListSubagents(parentID)
		if err != nil {
			return nil, err
		}
		for _, relation := range relations {
			id := relation.ChildSessionID
			owns, known := state.OwnsEnvironment(id)
			if relation.ResumeWithParent && known && owns && state.Sessions.Index(id).State == core.SessionStateStopped {
				record := state.Sessions.Index(id)
				requests[id] = client.ResumeSessionRequest{
					SessionID:           id,
					WorkspaceID:         record.WorkspaceID,
					ProfileID:           record.LastProfile,
					TargetTemplateID:    record.TargetTemplateID,
					AdditionalMounts:    nil,
					ResourceAllocation:  nil,
					DiscardQueue:        false,
					RepositoryPreflight: nil,
				}
			}
		}
		return requests, nil
	})
	if err != nil {
		return err
	}
	if len(children) == 0 {
		return nil
	}
	executor := newDaemonStageReportingExecutor(control.executor(), r, parentID)
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	// A BTreeMap iterates by key.
	ids := make([]string, 0, len(children))
	for id := range children {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	failures := pmapSessions(ctx, ids,
		func(ctx context.Context, id string) error {
			request := children[id]
			started, err := r.startResumeSessionWithParent(ctx, request, NewLifecycleControl(), true)
			if err != nil {
				return err
			}
			_, err = waitStartedLifecycle(ctx, started)
			return err
		},
		func() {},
		func(ctx context.Context) struct{} {
			<-ctx.Done()
			return struct{}{}
		})
	if err := executor.EndResumableWork("finish parent resume after children"); err != nil {
		return err
	}
	if len(failures) > 0 {
		r.pushPublicNoticef(parentID, "Some child sessions could not resume. %s", strings.Join(failures, "; "))
	}
	return nil
}

func (r *RuntimeState) startDestroyStoppedSession(ctx context.Context, sessionID string, branch controller.BranchDisposition) (startedLifecycle, error) {
	return r.startDestroySession(ctx, sessionID, branch, lifecycleKindForceDestroy, destroyRequestAwaitingReceipt)
}

// Configuration removal does not prove physical loss.
func shouldKeepLostSession(loaded *controller.Controller, sessionID string) (bool, error) {
	session := loaded.State.Sessions.GetShared(sessionID)
	if !isTombstone(session) || core.PlacementNoLongerConfigured(session.Target, session.MachineID, session.TargetRuntime, &loaded.Config) {
		return true, nil
	}
	return store.LostSessionBlocksDiscard(sessionID)
}

// Discard a lost session only when its target is gone.
// The branch stays, and so does a checkout that holds uncommitted
// changes: nothing here was confirmed by a person, so nothing here may
// discard work. A teardown that fails leaves the row where it is, with
// its cause, and says so.
func (r *RuntimeState) discardLostSession(ctx context.Context, sessionID string) {
	short := core.ShortID(sessionID)
	keep, err := blocking(ctx, func() (bool, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return false, err
		}
		return shouldKeepLostSession(&loaded, sessionID)
	})
	if err != nil {
		if r.lostDiscardYielded(ctx, sessionID, err) {
			return
		}
		slog.Warn("could not check removed host before lost-session cleanup", "session_id", sessionID, "error", errorChainText(err))
		return
	}
	if keep {
		return
	}
	attached, err := r.lossAffectedWorkerIsAttached(ctx, sessionID)
	if err != nil {
		if r.lostDiscardYielded(ctx, sessionID, err) {
			return
		}
		slog.Warn("could not inspect worker attachment before lost-session cleanup", "session_id", sessionID, "error", errorChainText(err))
		return
	}
	if attached {
		return
	}
	type ownedClone struct {
		path  string
		found bool
	}
	owned, err := blocking(ctx, func() (ownedClone, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return ownedClone{}, err
		}
		if keep, err := shouldKeepLostSession(&loaded, sessionID); err != nil {
			return ownedClone{}, err
		} else if keep {
			return ownedClone{}, errors.New("lost session or its children must be retained")
		}
		checkoutRecord, err := loaded.State.Checkout(sessionID)
		if err != nil {
			return ownedClone{}, err
		}
		managed, isManaged := checkoutRecord.(core.CheckoutManagedWorktree)
		if !isManaged || managed.Worktree == nil || managed.Worktree.Kind != core.ManagedCheckoutKindClone {
			return ownedClone{}, nil
		}
		checkout := managed.Worktree
		if !loaded.State.Sessions.ContainsKey(sessionID) {
			return ownedClone{}, nil
		}
		exists, err := targets.PathExistsOnManagedTarget(core.ProcessExecutor{}, checkout.Target, checkout.WorktreeRoot)
		if err != nil {
			return ownedClone{}, err
		}
		if exists {
			return ownedClone{path: checkout.WorktreeRoot, found: true}, nil
		}
		return ownedClone{}, nil
	})
	if err != nil {
		if r.lostDiscardYielded(ctx, sessionID, err) {
			return
		}
		slog.Warn("could not inspect owned clone before lost-session cleanup", "session_id", sessionID, "error", errorChainText(err))
		return
	}
	loss := l10n.Msg("Session %s was lost because its target or working directory no longer exists.", short)
	if owned.found {
		slog.Warn("kept the lost session's owned clone and record for inspection", "session_id", sessionID, "path", owned.path)
		r.pushNoticeMsg(sessionID, joinNotices([]l10n.Message{loss, l10n.Msg("Its owned clone still exists, so the session record was kept for inspection. Check the daemon log for the clone's location.")}))
		return
	}
	retained, kept, err := r.tearDownStoppedSession(ctx, sessionID, lifecycleKindDestroyStopped, controller.BranchDispositionKeep, controller.CheckoutDispositionKeepWhenDirty, nil, nil)
	if err != nil {
		if r.lostDiscardYielded(ctx, sessionID, err) {
			return
		}
		slog.Warn("could not discard the record of a lost session", "session_id", sessionID, "error", errorChainText(err))
		r.pushNoticef(sessionID, "Session %s was lost, but its record could not be removed: %s", short, errorChainWords(err))
		return
	}
	notice := []l10n.Message{loss, l10n.Msg("Its record was removed.")}
	if kept {
		slog.Warn("kept the lost session's checkout after removing its record", "session_id", sessionID, "path", retained)
		notice = append(notice, l10n.Msg("Its checkout was kept because it has uncommitted changes or a submodule has commits or stashes that are nowhere else. Check the daemon log for its location."))
	}
	r.pushNoticeMsg(sessionID, joinNotices(notice))
}

// Shutdown and a daemon handoff stop a discard without failing it, so
// neither is logged above DEBUG or reported. The row stays a tombstone.
// A handoff refusal queues it again: the background tick holds the queue
// while the drain lasts and retries it if the drain lapses, and if the
// handoff closes the gate, the next daemon's startup sweep discards it.
func (r *RuntimeState) lostDiscardYielded(ctx context.Context, sessionID string, err error) bool {
	if isUpgradeHandoffRefusal(err) {
		withOwner(r, func(owner *runtimeStateOwner) struct{} {
			owner.queueLeafDiscard(sessionID)
			return struct{}{}
		})
	} else if ctx.Err() == nil && !core.IsRuntimeShuttingDown(err) {
		return false
	}
	slog.Debug("lost-session discard yielded to shutdown or daemon handoff", "session_id", sessionID, "error", errorChainText(err))
	return true
}

// A pre-upgrade stopped session can have only a checkpoint. Verify
// those archives on a background task without holding upgrade admission.
func (r *RuntimeState) retainCheckpointHistory(ctx context.Context) {
	stored, err := store.LoadState()
	if err != nil {
		slog.Error("could not load checkpoint history candidates", "error", err)
		return
	}
	cancelled := func() bool { return ctx.Err() != nil || core.UpgradeIsDraining() }
	for rec := range stored.Sessions.Values() {
		if cancelled() {
			return
		}
		if rec.State == core.SessionStateStopped && rec.Checkpoint != nil {
			if err := controller.RetainCheckpointHistory(rec.ID, rec.Checkpoint, cancelled); err != nil && !cancelled() {
				slog.Error("could not retain checkpoint history", "session_id", rec.ID, "error", err)
			}
		}
	}
}

// Keep the original four concurrent checks, refilling each slot as it
// finishes. Each index in this pass's snapshot is handed out exactly once.
func runPublicationChecks(ctx context.Context, count int, check func(context.Context, int) (bool, error)) (bool, error) {
	drained, stop := watchDraining(ctx, true)
	defer stop()
	checks := async.NewJoinSet[async.Result[bool]]()
	defer checks.AbortAll()
	refreshed := false
	next := 0
	for next < count || !checks.IsEmpty() {
		for next < count && checks.Len() < 4 {
			if ctx.Err() != nil || core.UpgradeIsDraining() {
				return refreshed, ctx.Err()
			}
			i := next
			next++
			checks.Spawn(ctx, func(ctx context.Context) async.Result[bool] {
				updated, err := check(ctx, i)
				return async.Result[bool]{Value: updated, Err: err}
			})
		}
		select {
		case <-ctx.Done():
			return refreshed, ctx.Err()
		case <-drained:
			return refreshed, nil
		case <-checks.Ready():
			done, _ := checks.TryJoinNext()
			if done.Err != nil {
				return refreshed, fmt.Errorf("publication refresh task failed: %w", done.Err)
			}
			if done.Value.Err != nil {
				return refreshed, done.Value.Err
			}
			refreshed = refreshed || done.Value.Value
		}
	}
	return refreshed, nil
}

type archiveCandidate struct {
	session *core.SessionRecord
	ownerID string
	child   bool
}

func (r *RuntimeState) archiveAgedSessions(ctx context.Context, olderThanDays uint32) (int, error) {
	r.retainCheckpointHistory(ctx)
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return 0, ctx.Err()
	}
	type refreshable struct {
		session   *core.SessionRecord
		checkout  core.Checkout
		config    *core.Config
		checkedAt time.Time
	}
	candidates, err := blocking(ctx, func() ([]refreshable, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		cutoff := now.AddDate(0, 0, -int(olderThanDays))
		var sessions []refreshable
		for session := range loaded.State.Sessions.Values() {
			updated, ok := core.ParseChronoRFC3339(session.UpdatedAt)
			if !ok || updated.After(cutoff) {
				continue
			}
			checkout, err := loaded.State.CheckoutForRecord(session.ID, session)
			if err != nil || !controller.NeedsPublicationCheck(session, checkout, now) {
				continue
			}
			candidate := refreshable{session: session, checkout: checkout, config: &loaded.Config}
			if evidence := session.CurrentPublication(); evidence != nil {
				candidate.checkedAt, _ = core.ParseChronoRFC3339(evidence.CheckedAt)
			}
			sessions = append(sessions, candidate)
		}
		// Missing or superseded assessments sort before every prior attempt.
		slices.SortStableFunc(sessions, func(a, b refreshable) int {
			return a.checkedAt.Compare(b.checkedAt)
		})
		return sessions, nil
	})
	if err != nil {
		return 0, err
	}
	// An archive scan and Git queries can take minutes. Only the
	// conditional write needs to hold daemon upgrade admission.
	refreshed, err := runPublicationChecks(ctx, len(candidates), func(ctx context.Context, i int) (bool, error) {
		candidate := candidates[i]
		assessment, err := controller.AssessPublication(ctx, candidate.session, candidate.checkout, candidate.config)
		if err != nil || ctx.Err() != nil {
			return false, err
		}
		write, err := core.UpgradeActivityUnlessDraining("save archive publication check")
		if err != nil {
			return false, nil
		}
		defer write.Release()
		return store.SetPublicationAssessmentIfCurrent(candidate.session.ID, &assessment)
	})
	if err != nil {
		return 0, err
	}
	preparation, err := core.UpgradeActivityUnlessDraining("SessionWiki archive preparation")
	if err != nil {
		slog.Debug("a daemon upgrade is waiting; the SessionWiki archive pass waits for the next daemon")
		return 0, nil
	}
	releasePreparation := sync.OnceFunc(preparation.Release)
	defer releasePreparation()
	if refreshed {
		if err := r.ReloadController(ctx); err != nil {
			return 0, err
		}
		r.publishRevision()
	}
	ready, err := blocking(ctx, func() ([]archiveCandidate, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		selection, err := runtimeStateArchiveSelection(&loaded, time.Now().UTC(), olderThanDays)
		if err != nil {
			return nil, err
		}
		for _, sessionID := range selection.Unindexed {
			slog.Warn("The history index holds no conversation for this stopped session; keeping it", "session_id", sessionID)
		}
		ready := make([]archiveCandidate, 0, len(selection.Ready))
		for _, id := range selection.Ready {
			_, child := selection.Children[id]
			ownerID, known := loaded.State.EnvironmentOwnerID(id)
			if known {
				ready = append(ready, archiveCandidate{session: loaded.State.Sessions.GetShared(id), ownerID: ownerID, child: child})
			}
		}
		return ready, nil
	})
	if err != nil {
		return 0, fmt.Errorf("select the stopped sessions old enough to archive: %w", err)
	}
	// Each archive takes its own admission after entering the lifecycle
	// queue. The batch must not hold admission while queued behind cleanup.
	releasePreparation()
	archived := 0
archiving:
	for _, candidate := range ready {
		sessionID := candidate.session.ID
		err := r.archiveStoppedSession(ctx, candidate)
		if err == nil {
			remains, err := blocking(ctx, func() (bool, error) {
				record, err := store.ReadDurableSessionRecord(sessionID)
				return record != nil, err
			})
			if err != nil {
				return 0, err
			}
			if remains {
				continue
			}
			archived++
			slog.Info("archived a stopped session; top-level conversations are retained in session history",
				"session_id", sessionID, "older_than_days", olderThanDays, "child", candidate.child)
			continue
		}
		refusal, refused := core.RefusalOf(err)
		if code, coded := refusal.Code(); refused && coded && code == archiveHandoffRefusal {
			slog.Debug("archive yielded to daemon handoff", "session_id", sessionID)
			break archiving
		}
		if refused {
			slog.Debug("archive refused", "session_id", sessionID, "error", errorChainText(err))
			continue
		}
		slog.Warn("could not archive a stopped session", "session_id", sessionID, "error", errorChainText(err))
	}
	return archived, nil
}

// Destroy a stopped session the way the archive job wants: the record,
// the checkpoint, and the attachments go, and the session's git branch
// goes only when another branch already contains all of its commits.
// A top-level conversation stays searchable and restorable through
// SessionWiki; child conversations are excluded.
func (r *RuntimeState) archiveStoppedSession(ctx context.Context, selected archiveCandidate) error {
	_, _, err := r.tearDownStoppedSession(ctx, selected.session.ID, lifecycleKindArchiveStopped, controller.BranchDispositionDeleteIfMerged, controller.CheckoutDispositionRemove, nil, &selected)
	return err
}

// Answers with the managed checkout the teardown kept, if it kept one.
func (r *RuntimeState) tearDownStoppedSession(ctx context.Context, sessionID string, kind lifecycleKind, branch controller.BranchDisposition, checkout controller.CheckoutDisposition, loss *controller.ConfirmedTargetLoss, selected *archiveCandidate) (string, bool, error) {
	// Automatic cleanup never destroys descendants. Each lost child must
	// pass its own discard checks, even if host removal races this teardown.

	exists, err := blocking(ctx, func() (bool, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return false, err
		}
		return loaded.State.Sessions.ContainsKey(sessionID), nil
	})
	if err != nil {
		return "", false, err
	}
	if !exists {
		return "", false, nil
	}
	// The retained path is produced inside the lifecycle task, which can
	// only answer with a `DaemonLifecycleResult`, so it comes back here.
	type keptCheckout struct {
		mu   sync.Mutex
		path string
		kept bool
	}
	retained := &keptCheckout{}
	if _, err := r.runLifecycle(ctx, sessionID, kind,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			liveSync, err := state.sessionManager.HoldLiveSync(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			defer liveSync.Release()
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return nil, err
			}
			if kind == lifecycleKindDestroyStopped {
				session := loaded.State.Sessions.GetShared(sessionID)
				if session == nil {
					return nil, errors.New("session disappeared before lost cleanup")
				}
				if keep, err := shouldKeepLostSession(&loaded, sessionID); err != nil {
					return nil, err
				} else if keep {
					return nil, errors.New("lost session or its children must be retained")
				}
			}
			if loss != nil {
				attached, err := state.lossAffectedWorkerIsAttached(ctx, sessionID)
				if err != nil {
					return nil, err
				}
				if attached {
					return nil, errors.New("a worker on the removed placement reconnected")
				}
				session := loaded.State.Sessions.GetShared(sessionID)
				if session == nil {
					return nil, errors.New("session disappeared before lost cleanup")
				}
				if session.State != core.SessionStateLost || !loss.StillMatches(session, &loaded.Config) {
					return nil, errors.New("session placement changed before lost cleanup")
				}
			}
			borrowed := kind == lifecycleKindArchiveStopped && selected.ownerID != sessionID
			if kind == lifecycleKindArchiveStopped {
				// The selection proved the age of this exact stopped record.
				// A queued teardown may have waited through a resume or a new
				// recovery copy. Revalidate under both lifecycle and sync exclusion.
				current := loaded.State.Sessions.GetShared(sessionID)
				ownerID, known := loaded.State.EnvironmentOwnerID(sessionID)
				if !known || ownerID != selected.ownerID || current == nil || current.State != core.SessionStateStopped ||
					current.UpdatedAt != selected.session.UpdatedAt || current.PublicationSHA256() != selected.session.PublicationSHA256() ||
					!reflect.DeepEqual(current.ManagedWorktree, selected.session.ManagedWorktree) {
					return daemonLifecycleResultDone{}, nil
				}
				children, err := store.ListSubagents(sessionID)
				if err != nil {
					return nil, err
				}
				if len(children) > 0 {
					slog.Debug("archive deferred until children are archived", "session_id", sessionID)
					return daemonLifecycleResultDone{}, nil
				}
				protected, err := history.ArchiveProtectsOwnedSessions(&loaded.State, sessionID)
				if err != nil {
					return nil, err
				}
				if protected {
					if borrowed {
						return daemonLifecycleResultDone{}, nil
					}
					return nil, errors.New("stopped session has an owning child to preserve")
				}
				resolved, err := loaded.State.CheckoutForRecord(sessionID, current)
				if err != nil {
					return nil, err
				}
				if core.RequiresPublication(resolved) && !current.CanArchivePublishedWork() {
					return daemonLifecycleResultDone{}, nil
				}
			}
			executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
			// If archive won the queue before automatic cleanup, finish
			// the stopped target's checkpoint-preserving retirement
			// without holding daemon handoff admission.
			// A borrower's cleanup stops only this child's worker. Target
			// retirement and checkout recovery belong to the owner.
			if session := loaded.State.Sessions.GetShared(sessionID); session != nil &&
				session.State == core.SessionStateStopped && session.Target != nil {
				if err := executor.BeginResumableWork(); err != nil {
					return nil, err
				}
				if err := loaded.CleanupStoppedTargetBeforeDestroy(ctx, sessionID, &executor, liveSync); err != nil {
					return nil, err
				}
			}
			if kind == lifecycleKindArchiveStopped && !borrowed {
				if err := loaded.GuardStoppedArchiveRecovery(sessionID, &executor); err != nil {
					return nil, err
				}
				// Tags covered only by a separate source checkout can move
				// while this archive is waiting. Do one last read before deletion.
				current := loaded.State.Sessions.GetShared(sessionID)
				if evidence := current.CurrentPublication(); evidence != nil && evidence.SourceTags != nil && !controller.RevalidateSourceTags(ctx, current) {
					invalid := *evidence
					invalid.SourceTags = nil
					invalid.State = core.PublicationStateUnknown
					reason := "could not revalidate source tags before archive"
					invalid.Reason = &reason
					_, err := store.SetPublicationAssessmentIfCurrent(sessionID, &invalid)
					return daemonLifecycleResultDone{}, err
				}
			}
			path, kept, err := loaded.DestroySessionControlledWithCheckoutAndLoss(ctx, sessionID, &executor, branch, checkout, loss)
			if err != nil {
				return nil, err
			}
			retained.mu.Lock()
			retained.path, retained.kept = path, kept
			retained.mu.Unlock()
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		return "", false, err
	}
	retained.mu.Lock()
	defer retained.mu.Unlock()
	return retained.path, retained.kept, nil
}

// Permanently destroy a session from any state, cancelling whatever
// lifecycle operation holds it first. Data loss is the caller's confirmed
// decision; see [`Controller::force_destroy_session`]. The session's git
// branch survives unless `branch` says to delete it.
func (r *RuntimeState) ForceDestroySession(ctx context.Context, sessionID string, branch controller.BranchDisposition) error {
	started, err := r.startDestroySession(ctx, sessionID, branch, lifecycleKindForceDestroy, destroyRequestAccepted)
	if err != nil {
		return err
	}
	_, err = waitStartedLifecycle(ctx, started)
	return err
}

var errNoPendingDestroy = errors.New("no pending destroy to recover")

func checkPendingDestroy(sessionID string) error {
	// A deferred recovery may have waited while a fresh Destroy failed.
	// Recheck the record and its hold together under lifecycle admission.
	committed, err := recoverySnapshot()
	if err != nil {
		return err
	}
	// The projection includes every upgrade intent, even pending ones,
	// and every accepted Destroy. Neither authorizes automatic deletion.
	if committed.RecoveryHolds.ContainsKey(sessionID) {
		return errNoPendingDestroy
	}
	// Retired harnesses have no typed session record.
	session := committed.State.Sessions.GetShared(sessionID)
	if session == nil || (session.State != core.SessionStateDestroying && !isInterruptedDestroy(session)) {
		return errNoPendingDestroy
	}
	return nil
}

// recoverDestruction finishes a destroy an earlier daemon began. startupHold
// is the startup admission the caller holds, or nil. It is given up once the
// destroy has registered: the destroy took its own "session destroy" hold
// before that, and a handoff waits for that hold only up to
// core.DestroyWaitBound, so a startup hold kept for the rest of the destroy
// would make the handoff wait for all of it (#3374).
func (r *RuntimeState) recoverDestruction(ctx context.Context, sessionID string, startupHold *core.UpgradeWork) (bool, error) {
	var started startedLifecycle
	err := startRecoveryUnlessDraining(ctx, func(ctx context.Context) error {
		var err error
		started, err = r.startDestroySession(ctx, sessionID, controller.BranchDispositionKeep, lifecycleKindForceDestroy, destroyRequestRecovery)
		return err
	})
	if errors.Is(err, errNoPendingDestroy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	startupHold.Release()
	_, err = waitStartedLifecycle(ctx, started)
	return false, err
}

func (r *RuntimeState) startDestroySession(ctx context.Context, sessionID string, branch controller.BranchDisposition, kind lifecycleKind, request destroyRequest) (startedLifecycle, error) {
	if err := prepareWindowsCleanupTree(ctx, sessionID); err != nil {
		return startedLifecycle{}, err
	}
	return r.startDestroyIndexedTree(ctx, sessionID, branch, kind, sessionID, request, nil, nil)
}

// Destroys one finished reviewer child the way a parent's suspend stops
// its sub-agents. The review host's closer owns the decision that the
// review is over and retries this with backoff; a child already gone is
// the caller's business, not an error here.
func (r *RuntimeState) destroyReviewerChild(ctx context.Context, child string) error {
	started, err := r.startDestroySession(ctx, child, controller.BranchDispositionKeep, lifecycleKindStopSubagent, destroyRequestAccepted)
	if err != nil {
		return err
	}
	_, err = waitStartedLifecycle(ctx, started)
	return err
}

// Destroy a parent's sub-agents, each with its own subtree, all at once.
// Each child has its own lifecycle entry, worker and record, so nothing
// orders them; one after another, a tree of a few hundred descendants
// took minutes. Every child settles before this returns, so the caller
// never tears down the parent under a child still stopping, and every
// failure is reported. `requested_session_id` names the session the user
// acted on, for notices; without it each child is its own request.
func (r *RuntimeState) stopSubagents(ctx context.Context, children []string, kind lifecycleKind, requestedSessionID *string) error {
	return r.stopSubagentsWithLoss(ctx, children, kind, requestedSessionID, nil)
}

func (r *RuntimeState) stopSubagentsWithLoss(ctx context.Context, children []string, kind lifecycleKind, requestedSessionID *string, loss *controller.ConfirmedTargetLoss) error {
	// Bound fan-out to the host's logical parallelism: a tree with 1,700+
	// subagents otherwise spawns that many concurrent lifecycle threads,
	// `Controller::load()` copies and worker-stop subprocesses at once (#1640).
	concurrency := max(runtime.NumCPU(), 1)
	pending := make(chan string)
	outcomes := make(chan *string, len(children))
	var workers sync.WaitGroup
	for range min(concurrency, len(children)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for childID := range pending {
				requested := childID
				if requestedSessionID != nil {
					requested = *requestedSessionID
				}
				var failure *string
				func() {
					// A task that panics is a failure of its child, never a lost one.
					defer func() {
						if recovered := recover(); recovered != nil {
							text := fmt.Sprintf("stop sub-agent %s: %s", childID, async.PanicAsError(recovered))
							failure = &text
						}
					}()
					// A sub-agent borrows its parent's worker and never owns a
					// managed worktree, so it has no branch of its own to keep.
					if err := r.destroyIndexedTree(ctx, childID, controller.BranchDispositionKeep, kind, requested, loss); err != nil {
						text := errorChainText(fmt.Errorf("stop sub-agent %s: %w", childID, err))
						failure = &text
					}
				}()
				outcomes <- failure
			}
		}()
	}
	for _, childID := range children {
		pending <- childID
	}
	close(pending)
	workers.Wait()
	close(outcomes)
	var failures []string
	for failure := range outcomes {
		if failure != nil {
			failures = append(failures, *failure)
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

// [`Self::force_destroy_session`] for `session_id` and, first, its
// sub-agents. `kind` is `ForceDestroy`, or `StopSubagent` for a sub-agent
// its parent's suspend stops; its own sub-agents go the same way.
func (r *RuntimeState) destroyIndexedTree(ctx context.Context, sessionID string, branch controller.BranchDisposition, kind lifecycleKind, requestedSessionID string, loss *controller.ConfirmedTargetLoss) error {
	started, err := r.startDestroyIndexedTree(ctx, sessionID, branch, kind, requestedSessionID,
		destroyRequestAccepted, loss, nil)
	if err != nil {
		return err
	}
	_, err = waitStartedLifecycle(ctx, started)
	return err
}

// startDestroyIndexedTree never prepares. Cascades and phone/web Destroy
// already hold admission and call it directly. Other roots must go through
// startDestroySession to prepare before admission.
func (r *RuntimeState) startDestroyIndexedTree(ctx context.Context, sessionID string, branch controller.BranchDisposition, kind lifecycleKind, requestedSessionID string, request destroyRequest, inheritedLoss *controller.ConfirmedTargetLoss, control *LifecycleControl) (startedLifecycle, error) {

	encodedKey, err := core.SerdeJSON([]any{kind.label(), branch == controller.BranchDispositionDelete, request == destroyRequestRecovery})
	if err != nil {
		return startedLifecycle{}, err
	}
	key := string(encodedKey)
	joined, found, err := r.joinLifecycle(sessionID, kind, key)
	if err != nil {
		return startedLifecycle{}, err
	}
	if found {
		return joined, nil
	}
	var acceptedWork *core.UpgradeWork
	switch request {
	case destroyRequestRecovery:
		acceptedWork, err = core.UpgradeDestroyActivityUnlessDraining(requestedSessionID)
	case destroyRequestAccepted:
		acceptedWork, err = core.UpgradeDestroyActivity(requestedSessionID)
	case destroyRequestAwaitingReceipt:
		// The client still owns retries until it receives acceptance.
	}
	if err != nil {
		return startedLifecycle{}, err
	}
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	started, err := r.admitPreparedLifecycle(ctx, sessionID, kind, request.lifecycleStart(key, control), acceptance,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			// The acceptance sender and the accepted-work hold end with the
			// work, accepted or not.
			defer accepted.Close()
			defer acceptedWork.Release()
			loss := inheritedLoss
			if inheritedLoss == nil && kind == lifecycleKindForceDestroy && requestedSessionID == sessionID {
				loaded, err := blocking(ctx, controller.ControllerLoad)
				if err != nil {
					return nil, err
				}
				session := loaded.State.Sessions.GetShared(sessionID)
				if session != nil {
					if removed, found := controller.RemovedPlacementLoss(session, &loaded.Config); found {
						attached, err := state.lossAffectedWorkerIsAttached(ctx, sessionID)
						if err != nil {
							return nil, err
						}
						if !attached {
							loss = &removed
						}
					}
				}
			}
			retired, err := blocking(ctx, func() (bool, error) {
				session, err := store.LoadRetiredHarnessSession(sessionID)
				return session != nil, err
			})
			if err != nil {
				return nil, err
			}
			if retired && kind != lifecycleKindStopSubagent {
				accepted.SendReplace(&async.Result[struct{}]{})
			} else {
				children, err := blocking(ctx, func() ([]string, error) {
					if retired {
						peers, err := store.BoundEnvironmentMemberIDs(sessionID)
						if err != nil {
							return nil, err
						}
						relations, err := store.ListSubagentsAmong(sessionID, peers)
						if err != nil {
							return nil, err
						}
						ids := make([]string, 0, len(relations))
						for _, child := range relations {
							ids = append(ids, child.ChildSessionID)
						}
						return ids, nil
					}
					children, err := store.BeginSessionDestroy(sessionID)
					if err != nil {
						return nil, err
					}
					if kind == lifecycleKindStopSubagent {
						peers, err := store.BoundEnvironmentMemberIDs(sessionID)
						if err != nil {
							return nil, err
						}
						children = slices.DeleteFunc(children, func(id string) bool { return !slices.Contains(peers, id) })
					}
					return children, nil
				})
				if err != nil {
					return nil, err
				}
				accepted.SendReplace(&async.Result[struct{}]{})
				if err := state.stopSubagentsWithLoss(ctx, children, kind, &requestedSessionID, loss); err != nil {
					_, settleErr := blocking(ctx, func() (struct{}, error) {
						loaded, loadErr := controller.ControllerLoad()
						if loadErr != nil {
							return struct{}{}, loadErr
						}
						loaded.SettleFailedDestroy(sessionID)
						return struct{}{}, nil
					})
					if settleErr != nil {
						slog.Warn("could not settle failed destroy after child cleanup", "session_id", sessionID, "error", settleErr)
					}
					return nil, err
				}
				if !retired {
					exists, err := blocking(ctx, func() (bool, error) {
						record, err := store.ReadDurableSessionRecord(sessionID)
						return record != nil, err
					})
					if err != nil {
						return nil, err
					}
					if !exists {
						return daemonLifecycleResultDone{}, nil
					}
				}
			}
			// The teardown runs here, on the lifecycle's own goroutine, under
			// the destroy admission this lifecycle already holds. A handoff
			// waits for that admission only up to core.DestroyWaitBound, and
			// shutdown then joins this goroutine, so the teardown must end
			// when shutdown interrupts it: its waits that stop only for ctx
			// (the live sync slot, the relay) stop with the lifecycle's
			// shutdown as well as its commands (#3374).
			teardownCtx, stopTeardown := contextEndedBy(ctx, control.shutdown)
			defer stopTeardown()
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return nil, err
			}
			executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
			executor.requestedSessionID = requestedSessionID
			var outcome controller.DestroyOutcome
			if kind == lifecycleKindStopSubagent {
				outcome, err = loaded.StopSubagent(teardownCtx, sessionID, &executor)
			} else {
				outcome, err = loaded.ForceDestroySessionWithLoss(teardownCtx, sessionID, &executor, branch, loss)
			}
			if err != nil {
				return nil, err
			}
			for _, warning := range outcome.Warnings {
				for _, id := range executor.cleanupNoticeSessions() {
					state.pushPublicNotice(id, warning)
				}
			}
			sessionruntime.ReleaseMoveQueueHold(sessionID)
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		accepted.Close()
		acceptedWork.Release()
		return startedLifecycle{}, err
	}
	// The work gives these up when it ends. A request that joined an
	// identical destroy already running, or whose task ended before it ran
	// the work, never runs it; they then end with the lifecycle's result.
	endWithLifecycle("destroy acceptance", sessionID, started.result, func() {
		acceptedWork.Release()
		accepted.Close()
	})
	return started, nil
}

// How a destroy reached the daemon, which decides what a draining daemon may
// still do with it.
type destroyRequest int

const (
	// Its requester was answered "accepted" before it ran, or it tears down
	// part of a tree under such a request. Nothing about it is durable, so a
	// stop or handoff waits for it instead of refusing it (#1191).
	destroyRequestAccepted destroyRequest = iota
	// A client still waits for the receipt, and retries a refusal.
	destroyRequestAwaitingReceipt
	// Startup recovery of a destroy an earlier daemon began. The next daemon
	// starts it again.
	destroyRequestRecovery
)

func (d destroyRequest) lifecycleStart(key string, control *LifecycleControl) lifecycleStart {
	start := lifecycleStartRequest(key, nil, control)
	switch d {
	case destroyRequestAccepted:
		return start.holdingThroughDrain()
	case destroyRequestRecovery:
		start.recoveringDestroy = true
		return start.automatic()
	case destroyRequestAwaitingReceipt:
		return start
	default:
		panic(fmt.Sprintf("unclassified destroy request %d", d))
	}
}

// Selected under lifecycle ownership, while the destroy's priority intent
// prevents queued operations from taking over during this bounded wait.
type lifecyclePreemption struct {
	result      lifecycleWatch
	tearingDown bool
	label       string
	operationID string
}

// Rust: `LifecyclePreemption::begin`.
func lifecyclePreemptionBegin(active *activeLifecycle, sessionID string) lifecyclePreemption {
	// A committed close is a teardown too: its checkpoint is sealed or
	// about to be, and cancelling it only strands the target (#1218).
	_, retiringContainer := active.phase.(lifecyclePhaseRetiringContainer)
	tearingDown := !core.PreemptionCancelsOwner(active.kind.isTeardown(), retiringContainer, active.control.isCommitted())
	// A teardown already under way is the fact this destroy wants, so
	// it is waited for, not cancelled half way: cancelling it is what
	// left a sub-agent's destroy "cancelled before its parent" when
	// the parent's destroy and the person's own destroy of the child
	// overlapped. Only one that outlives the wait is cancelled below.
	if !tearingDown {
		active.requestCancel(sessionID, "destroy preempted the operation")
	}
	return lifecyclePreemption{
		result:      active.result.Clone(),
		tearingDown: tearingDown,
		label:       active.kind.label(),
		operationID: active.operationID,
	}
}

// wait waits for the operation the destroy preempted. One that outlives the
// wait is interrupted when it only cleans up from a durable record, or
// cancelled when it is a teardown that can still be cancelled, and then gets
// one more wait. A context that ends first ends the wait with its error.
func (l *lifecyclePreemption) wait(ctx context.Context, state *RuntimeState, sessionID string) error {
	result := l.result
	defer result.Close()
	finished, err := waitForLifecycleResult(ctx, result, state.forceDestroyPreemptTimeout)
	if err != nil {
		return err
	}
	if finished == lifecycleResultWaitTimedOut {
		acted := withOwner(state, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle[sessionID]
			if !ok || active.operationID != l.operationID {
				return false
			}
			return active.interruptForDestroy(sessionID) ||
				(l.tearingDown && active.requestCancel(sessionID, "destroy timed out waiting for teardown"))
		})
		switch {
		case acted || result.Borrow() != nil:
			finished, err = waitForLifecycleResult(ctx, result, state.forceDestroyPreemptTimeout)
			if err != nil {
				return err
			}
		case l.tearingDown:
			return fmt.Errorf("session %s is still finishing its %s, which can no longer be cancelled; try again when it ends", sessionID, l.label)
		}
	}
	// The wait only returns once the watch holds a result or its
	// sender died; distinguish those two, and the timeout separately.
	switch finished {
	case lifecycleResultWaitPublished:
		// The admitted destroy needs the intent to find a renamed source.
		return nil
	case lifecycleResultWaitEnded:
		return fmt.Errorf("daemon lifecycle operation stopped without a result for session %s", sessionID)
	default:
		return fmt.Errorf("session %s still has an operation that did not stop after cancellation; try again", sessionID)
	}
}

// How a wait for a lifecycle's result ended: Rust's
// `Result<Result<(), ()>, Elapsed>` as three names.
type lifecycleResultWait int

const (
	// The lifecycle published its result.
	lifecycleResultWaitPublished lifecycleResultWait = iota
	// The task ended without publishing one (`Ok(Err(()))`).
	lifecycleResultWaitEnded
	// The wait outlived `forceDestroyPreemptTimeout` (`Err(Elapsed)`).
	lifecycleResultWaitTimedOut
)

// Wait up to [`forceDestroyPreemptTimeout`] for a lifecycle to publish its
// result. The error is the context's, when it ends first.
func waitForLifecycleResult(ctx context.Context, result lifecycleWatch, timeout time.Duration) (lifecycleResultWait, error) {
	if timeout == 0 {
		timeout = forceDestroyPreemptTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := result.WaitFor(waitCtx, func(published *lifecycleResult) bool { return published != nil })
	switch {
	case err == nil:
		return lifecycleResultWaitPublished, nil
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case errors.Is(err, async.ErrChannelClosed):
		return lifecycleResultWaitEnded, nil
	default:
		return lifecycleResultWaitTimedOut, nil
	}
}

// autoSuspendedResumeRequest is the stored placement the mailbox wake uses.
func autoSuspendedResumeRequest(record *core.SessionRecord) client.ResumeSessionRequest {
	return client.ResumeSessionRequest{SessionID: record.ID, WorkspaceID: record.WorkspaceID, ProfileID: record.LastProfile, TargetTemplateID: record.TargetTemplateID}
}

func (r *RuntimeState) resumeAutoSuspendedChild(ctx context.Context, childSessionID string) error {
	request, err := blocking(ctx, func() (*client.ResumeSessionRequest, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		if _, found := loaded.State.Subagents.Get(childSessionID); !found {
			return nil, errors.New("child relationship no longer exists")
		}
		record := loaded.State.Sessions.GetShared(childSessionID)
		if record == nil {
			return nil, errors.New("child session no longer exists")
		}
		if record.State == core.SessionStateRunning {
			return nil, nil
		}
		request := autoSuspendedResumeRequest(record)
		return &request, nil
	})
	if err != nil || request == nil {
		return err
	}
	started, err := r.startResumeSessionOrigin(ctx, *request, NewLifecycleControl(), false, true)
	if err != nil {
		return err
	}
	_, err = waitStartedLifecycle(ctx, started)
	if err == nil {
		r.publishRevision()
	}
	return err
}

// recoverResumes partitions ownership before any replay begins. A dormant
// in-place Move left its worker reload to Resume, including its queue hold.
func (r *RuntimeState) recoverResumes(ctx context.Context, moves []core.MoveOperation, skip map[string]struct{}) (map[string]struct{}, []core.MoveOperation, error) {
	intents, err := store.LoadSessionResumeIntents()
	if err != nil {
		return nil, nil, err
	}
	owned := map[string]struct{}{}
	var pending []store.SessionResumeIntent
	for _, intent := range intents {
		id := intent.SessionID
		if _, ok := skip[id]; ok {
			owned[id] = struct{}{}
			continue
		}
		session, err := store.ReadDurableSessionRecord(id)
		if err != nil {
			return nil, nil, err
		}
		env, err := store.SessionEnvironment(id)
		if err != nil {
			return nil, nil, err
		}
		if session == nil || session.Archived || session.State == core.SessionStateDestroying || session.State == core.SessionStateClosing || session.State == core.SessionStateDestroyedWithDataLoss ||
			session.State == core.SessionStateStopped || session.State == core.SessionStateParked || session.State == core.SessionStateLost ||
			env == nil || env.ID != intent.BindingEnvironmentID {
			if err := store.DeleteSessionResumeIntent(id, intent.OperationID); err != nil {
				return nil, nil, err
			}
			slog.Info("retired stale Resume intent", "session_id", id, "reference", intent.OperationID)
			continue
		}
		owned[id] = struct{}{}
		pending = append(pending, intent)
	}
	moves = slices.DeleteFunc(moves, func(move core.MoveOperation) bool {
		if _, ok := owned[move.Selection.SessionID]; ok && !move.IsActive() && move.AwaitsWorkerReload() {
			controller.RestoreMoveQueueHold(&move)
			return true
		}
		return false
	})
	for _, intent := range pending {
		var request client.ResumeSessionRequest
		if err := json.Unmarshal(intent.RequestJSON, &request); err != nil {
			return nil, nil, fmt.Errorf("decode Resume intent request for %s: %w", intent.SessionID, err)
		}
		started, err := r.startResumeSessionInner(ctx, request, NewLifecycleControl(), intent.Origin == store.SessionResumeOriginParent, intent.Origin == store.SessionResumeOriginAutoSuspended, nil, nil, &intent)
		if err != nil {
			return nil, nil, err
		}
		started.acceptance.Close()
		endWithLifecycle("resume recovery", intent.SessionID, started.result, func() {
			r.removeCompletedLifecycle(started.result)
			started.result.Close()
		})
	}
	return owned, moves, nil
}
