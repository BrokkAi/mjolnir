// Port of mj-daemon/src/daemon/close.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type suspendInvocation string

const (
	suspendInvocationStandalone suspendInvocation = "Standalone"
	suspendInvocationParent     suspendInvocation = "Parent"
	// A close for good of a sub-agent or an orchestrator.
	suspendInvocationPermanentClose suspendInvocation = "PermanentClose"
	suspendInvocationRecovery       suspendInvocation = "Recovery"
	suspendInvocationIdleParked     suspendInvocation = "IdleParked"
)

// checkpointRetry is what the stop's refusal offers when the final checkpoint
// cannot be saved. Only a standalone Suspend carries the
// consent a person gave, and `mj suspend` takes --without-checkpoint for a
// sub-agent too; every other invocation stops with a consent the daemon
// fixed.
func (i suspendInvocation) checkpointRetry() controller.CheckpointRetry {
	switch i {
	case suspendInvocationStandalone:
		return controller.CheckpointRetryWithoutCheckpoint
	case suspendInvocationParent, suspendInvocationPermanentClose, suspendInvocationRecovery, suspendInvocationIdleParked:
		return controller.CheckpointRetryAfterRepair
	}
	panic(fmt.Sprintf("unclassified suspend invocation %q", string(i)))
}

// The in-process pauses the daemon's tests use to hold a suspend at a chosen
// step. Rust compiles them in under `cfg(all(test, unix))` from tests.rs; Go
// has no such call-site switch, so each is an atomic pointer that is nil
// outside a test that installs one. A hook returns once the test lets the
// suspend go on.
var (
	suspendReservationTestHook     atomic.Pointer[func(context.Context)]
	suspendPreparedTestHook        atomic.Pointer[func(context.Context)]
	suspendBeforeEnqueueTestHook   atomic.Pointer[func(context.Context)]
	suspendAfterClosingTestHook    atomic.Pointer[func(context.Context)]
	suspendAfterAcceptanceTestHook atomic.Pointer[func(context.Context)]
	// The hooks of the close of a child, held before and after its durable
	// close intent commits.
	childClosePreparedTestHook     atomic.Pointer[func(context.Context)]
	childCloseBeforeCommitTestHook atomic.Pointer[func(context.Context)]
	childCloseAfterCommitTestHook  atomic.Pointer[func(context.Context)]
)

func runSuspendTestHook(ctx context.Context, hook *atomic.Pointer[func(context.Context)]) {
	if pause := hook.Load(); pause != nil {
		(*pause)(ctx)
	}
}

func releaseIdleWorkspaceLeases(ctx context.Context, leases []controller.IdleWorkspaceLease) error {
	// Every lease is released at once and all of them are waited for; the
	// first failure in lease order is the answer.
	failures := make([]error, len(leases))
	var released sync.WaitGroup
	for index := range leases {
		released.Add(1)
		go func() {
			defer released.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					failures[index] = async.PanicAsError(recovered)
				}
			}()
			failures[index] = leases[index].Release(ctx)
		}()
	}
	released.Wait()
	for _, failure := range failures {
		if failure != nil {
			return failure
		}
	}
	return nil
}

// The precheck avoids contacting an ineligible target. Only the check
// under foreground admission can authorize the repair.
func suspendBlockerFence(record *core.SessionRecord, role core.FenceRole) (core.FenceKind, error) {
	var facts *core.RecordWithTarget
	if record != nil {
		facts = &core.RecordWithTarget{State: record.State, HasTarget: record.Target != nil}
	}
	fence, fenceRefusal := core.FenceKindOf(facts, role)
	if fenceRefusal == nil {
		return fence, nil
	}
	if notFenceable, isNotFenceable := fenceRefusal.(core.FenceRefusalNotFenceable); isNotFenceable && record != nil {
		if role == core.FenceRoleParent {
			return 0, core.RefusalPreconditionf(
				"Session must be running (idle) or parked to fix suspend blockers (current state: %s).",
				sessionStateVariantName(notFenceable.State))
		}
		return 0, core.RefusalPreconditionf(
			"Cannot fix suspend blockers while sub-agent %s (%s) is %s.",
			record.Title, record.ID, sessionStateVariantName(notFenceable.State))
	}
	return 0, core.RefusalPreconditionf("unknown session")
}

// Lease a running worker, or accept a session whose foreground admission alone
// keeps it still. `parent` keeps the original refusal text for the session
// being repaired. How a session is fenced is `core.FenceKindOf`.
func acquireSuspendBlockerLease(ctx context.Context, runtimeArg *RuntimeState, sessionID string, record *core.SessionRecord, admission *core.ForegroundAdmission, parent bool) (controller.IdleWorkspaceLease, bool, error) {
	// Every way out gives this handle on the admission back, as Rust drops it.
	defer admission.Release()
	refused := func(err error) error {
		if parent {
			return core.RefusalPrecondition(errorChainText(err))
		}
		return core.RefusalPreconditionf("Cannot fix suspend blockers while sub-agent %s (%s) is running: %s", record.Title, sessionID, errorChainText(err))
	}
	role := core.FenceRoleBorrower
	if parent {
		role = core.FenceRoleParent
	}
	fence, err := suspendBlockerFence(record, role)
	if err != nil || fence != core.FenceKindLease {
		return controller.IdleWorkspaceLease{}, false, err
	}
	handle, err := runtimeArg.sessionManager.WaitForSession(ctx, sessionID, 5*time.Second)
	if err != nil {
		return controller.IdleWorkspaceLease{}, false, refused(err)
	}
	sessionAdmission := admission.Admission()
	defer sessionAdmission.Release()
	lease, err := controller.IdleWorkspaceLeaseAcquire(ctx, &sessionAdmission, handle, record.HarnessKind)
	if err != nil {
		return controller.IdleWorkspaceLease{}, false, refused(err)
	}
	return lease, true, nil
}

// InProgressCloseKind is the close intent in progress for the session.
func (r *RuntimeState) InProgressCloseKind(sessionID string) (core.CloseKind, bool) {
	return withOwner2(r, func(owner *runtimeStateOwner) (core.CloseKind, bool) {
		return owner.inProgressCloseKind(sessionID)
	})
}

func (r *RuntimeState) CloseIsRequested(sessionID string) bool {
	_, requested := r.InProgressCloseKind(sessionID)
	return requested
}

func (r *RuntimeState) ResolveSuspendBlockers(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	// A disconnect or handoff can cancel the transfer. Once preparation
	// succeeds, the task owns the pin through the entire admitted edit.
	prepared, err := prepareBeforeAdmission(ctx, r.shutdown, nil, 0, func(_ context.Context, executor core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		if _, err := suspendBlockerFence(loaded.State.Sessions.GetShared(sessionID), core.FenceRoleParent); err != nil {
			return nil, err
		}
		return loaded.PrepareSuspendPreflightWorker(sessionID, &executor)
	})
	if err != nil {
		prepared.Close()
		return core.ResolveSuspendBlockersResponse{}, err
	}
	type outcome struct {
		response core.ResolveSuspendBlockersResponse
		err      error
	}
	// Own daemon admission, session gate, and worker idle barrier inside a
	// spawned task so client disconnect cannot drop guards while Git
	// mutations are still running.
	task := core.Spawn(func() outcome {
		defer prepared.Close()
		response, err := r.resolveSuspendBlockersOwned(context.Background(), sessionID, prepared)
		return outcome{response: response, err: err}
	})
	joined, err := task.Join(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The remediation goes on without its requester; its failure
			// still has to be said somewhere.
			goLogged("resolve suspend blockers outcome", func() {
				finished, joinErr := task.Join(context.Background())
				switch {
				case joinErr != nil:
					slog.Warn("resolve suspend blockers task failed after its caller left", "session_id", sessionID, "error", joinErr)
				case finished.err != nil:
					slog.Warn("resolve suspend blockers failed after its caller left", "session_id", sessionID, "error", errorChainText(finished.err))
				}
			})
			return core.ResolveSuspendBlockersResponse{}, ctx.Err()
		}
		return core.ResolveSuspendBlockersResponse{}, fmt.Errorf("resolve suspend blockers task panicked: %w", err)
	}
	return joined.response, joined.err
}

func (r *RuntimeState) resolveSuspendBlockersOwned(ctx context.Context, sessionID string, prepared *controller.PreparedWorker) (core.ResolveSuspendBlockersResponse, error) {
	work, err := core.UpgradeActivityUnlessDraining("resolve suspend blockers")
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	defer work.Release()
	admission, refusal := r.sessionGate().TryEnterForeground(sessionID, "resolve suspend blockers", core.LifecycleOriginPerson)
	if refusal != nil {
		return core.ResolveSuspendBlockersResponse{}, core.RefusalPreconditionf("Session is busy: %s", refusal.HolderWords())
	}
	// Foreground admissions stay alive across remediation so a borrower
	// cannot unpark or start a turn underneath the checkout edit.
	admissions := []*core.ForegroundAdmission{admission}
	defer func() {
		for _, held := range admissions {
			held.Release()
		}
	}()
	// Serialize against concurrent borrower sub-agent/reviewer
	// registration on this workspace owner so no new borrower can
	// start while we scan borrowers and mutate the checkout.
	borrowerGate := r.borrowerRegistrationGate(sessionID)
	if borrowerGate == nil {
		return core.ResolveSuspendBlockersResponse{}, core.RefusalPreconditionf("unknown session")
	}
	if _, acquired := borrowerGate.TryLock(); !acquired {
		return core.ResolveSuspendBlockersResponse{}, core.RefusalPreconditionf("Cannot fix suspend blockers while a sub-agent is starting on this workspace.")
	}
	defer borrowerGate.Unlock()
	// Sync durable registrations committed just before we took the
	// write guard (including reviewer children registered directly in
	// the controller store) before enumerating active borrowers.
	if err := r.ReloadController(ctx); err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	type target struct {
		id        string
		record    *core.SessionRecord
		admission *core.ForegroundAdmission
		parent    bool
	}
	var parentRecord *core.SessionRecord
	if record, found := r.SessionRecord(sessionID); found {
		parentRecord = &record
	}
	// One owner key decides both the gate above and the fence set: the
	// workspace owner. Repairing a session that borrows its parent's checkout
	// fences the owner and every sibling as well.
	type fenceSet struct {
		ownerID     string
		borrowerIDs []string
		err         error
	}
	fenced := withOwner(r, func(owner *runtimeStateOwner) fenceSet {
		state := &owner.controller().State
		ownerRecord, err := state.WorkspaceOwner(sessionID)
		if err != nil {
			return fenceSet{err: core.RefusalPreconditionf("unknown session")}
		}
		ownerID := ownerRecord.ID
		durable := core.WorkspaceDurableOfOwner(state, ownerID, ownerID, math.MaxInt, nil)
		ids := core.BorrowersToFence(&durable)
		if ownerID != sessionID {
			ids = slices.Insert(ids, 0, ownerID)
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == sessionID })
		return fenceSet{ownerID: ownerID, borrowerIDs: ids}
	})
	if fenced.err != nil {
		return core.ResolveSuspendBlockersResponse{}, fenced.err
	}
	workspaceOwnerID, borrowerIDs := fenced.ownerID, fenced.borrowerIDs
	batch := []target{{id: sessionID, record: parentRecord, admission: admissions[0].Clone(), parent: true}}
	for _, borrowerID := range borrowerIDs {
		borrowerAdmission, refusal := r.sessionGate().TryEnterForeground(borrowerID, "resolve suspend blockers", core.LifecycleOriginPerson)
		if refusal != nil {
			label := borrowerID
			if record, found := r.SessionRecord(borrowerID); found {
				label = record.Title
			}
			// What was cloned for the batch so far goes back too.
			for _, queued := range batch {
				queued.admission.Release()
			}
			return core.ResolveSuspendBlockersResponse{}, core.RefusalPreconditionf(
				"Cannot fix suspend blockers while sub-agent %s (%s) is busy: %s", label, borrowerID, refusal.HolderWords())
		}
		// Read borrower state only after holding its foreground admission
		// so concurrent lifecycle transitions cannot race with the check.
		var record *core.SessionRecord
		if found, ok := r.SessionRecord(borrowerID); ok {
			record = &found
		}
		admissions = append(admissions, borrowerAdmission)
		// The workspace owner keeps the refusal text of the session being
		// repaired; the others are sub-agents.
		batch = append(batch, target{id: borrowerID, record: record, admission: borrowerAdmission.Clone(), parent: borrowerID == workspaceOwnerID})
	}
	// Acquire the parent and all active borrower idle barriers
	// concurrently so slow control connections do not multiply wait time.
	type acquired struct {
		lease   controller.IdleWorkspaceLease
		present bool
		err     error
	}
	results := make([]acquired, len(batch))
	var acquiring sync.WaitGroup
	for index := range batch {
		acquiring.Add(1)
		go func() {
			defer acquiring.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					results[index].err = async.PanicAsError(recovered)
				}
			}()
			item := batch[index]
			lease, present, err := acquireSuspendBlockerLease(ctx, r, item.id, item.record, item.admission, item.parent)
			results[index] = acquired{lease: lease, present: present, err: err}
		}()
	}
	acquiring.Wait()
	var leases []controller.IdleWorkspaceLease
	var firstError error
	for _, result := range results {
		switch {
		case result.err == nil && result.present:
			leases = append(leases, result.lease)
		case result.err != nil && firstError == nil:
			firstError = result.err
		}
	}
	if firstError != nil {
		if err := releaseIdleWorkspaceLeases(ctx, leases); err != nil {
			return core.ResolveSuspendBlockersResponse{}, fmt.Errorf("could not release worker idle barriers after refusing suspend-blocker remediation: %w", err)
		}
		return core.ResolveSuspendBlockersResponse{}, firstError
	}
	// Bound the remediation probe to 60s (matching ForceDestroy's
	// daemon-handoff admission bound in AGENTS.md) so a stalled target
	// cannot hold daemon replacement or the worker barrier open.
	probeBound := 60 * time.Second
	response, probeErr := processProbe(ctx, &probeBound, func(executor *core.CancellableProcessExecutor) (core.ResolveSuspendBlockersResponse, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.ResolveSuspendBlockersResponse{}, err
		}
		return loaded.ResolveSuspendBlockers(sessionID, prepared, executor)
	})
	if err := releaseIdleWorkspaceLeases(ctx, leases); err != nil {
		return core.ResolveSuspendBlockersResponse{}, fmt.Errorf("blocker remediation finished, but the worker idle barrier could not be released: %w", err)
	}
	for _, held := range admissions {
		held.Release()
	}
	if probeErr != nil {
		return core.ResolveSuspendBlockersResponse{}, probeErr
	}
	current, err := r.runtimePublication()
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	verdict := current.Verdicts.GetShared(response.Preflight.SessionID)
	response.Preflight.Interrupting = verdict != nil && verdict.ActiveWork
	response.Preflight.ChildrenNotHandedBack = unfinishedSuspendChildren(&current, response.Preflight.SessionID)
	return response, nil
}

func (r *RuntimeState) SuspendPreflight(ctx context.Context, sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool) (core.SuspendPreflight, error) {
	return r.stopPreflight(ctx, sessionID, func(c *controller.Controller, id string, executor core.CommandExecutor) (core.SuspendPreflight, error) {
		return c.SuspendPreflight(id, dryRun, withoutCheckpoint, historyOnly, executor)
	})
}

func (r *RuntimeState) ClosePreflight(ctx context.Context, sessionID string) (core.SuspendPreflight, error) {
	return r.stopPreflight(ctx, sessionID, (*controller.Controller).ClosePreflight)
}

func (r *RuntimeState) stopPreflight(ctx context.Context, sessionID string, probe func(*controller.Controller, string, core.CommandExecutor) (core.SuspendPreflight, error)) (core.SuspendPreflight, error) {
	loaded, err := blocking(ctx, controller.ControllerLoad)
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	if err := loaded.EnsureSupportedOnWindowsTarget(sessionID, nil, "checkpoint and suspend"); err != nil {
		return core.SuspendPreflight{}, err
	}
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (core.SuspendPreflight, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.SuspendPreflight{}, err
		}
		preflight, err := probe(&loaded, sessionID, executor)
		if err != nil {
			return core.SuspendPreflight{}, err
		}
		// Git inventory can take time. Read current work from the same
		// verdicts the dashboard uses when the preflight is ready.
		current, err := r.runtimePublication()
		if err != nil {
			return core.SuspendPreflight{}, err
		}
		verdict := current.Verdicts.GetShared(sessionID)
		preflight.Interrupting = verdict != nil && verdict.ActiveWork
		preflight.ChildrenNotHandedBack = unfinishedSuspendChildren(&current, sessionID)
		return preflight, nil
	})
}

// persistSuspensionIntent makes the close intent durable. commit is the
// lifecycle's control, which arbitrates the parked borrower transition.
func (r *RuntimeState) persistSuspensionIntent(ctx context.Context, sessionID string, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, requireIdleQueues bool, resumeWithParent *bool, closeKind core.CloseKind, commit *LifecycleControl) (store.SuspensionIntent, error) {
	var consentCopy *core.SuspendConsent
	if consent != nil {
		copied := *consent
		consentCopy = &copied
	}
	intent, err := blocking(ctx, func() (store.SuspensionIntent, error) {
		if sessionruntime.MoveHasPendingQueue(sessionID) {
			return store.SuspensionIntent{}, core.MoveQueueHeldRefusal()
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return store.SuspensionIntent{}, err
		}
		record := loaded.State.Sessions.GetMut(sessionID)
		if record == nil {
			return store.SuspensionIntent{}, fmt.Errorf("unknown session %s", sessionID)
		}
		readyMove, hasReadyMove, err := controller.MoveDestinationBeforeClose(record)
		if err != nil {
			return store.SuspensionIntent{}, err
		}
		var ready *core.MoveOperation
		if hasReadyMove {
			ready = &readyMove
		}
		return store.SaveSuspensionIntentWithOriginsWithCommit(record, ready, consentCopy, acceptedOrigins, requireIdleQueues, resumeWithParent, closeKind, func() error {
			return runtimeStateCommitClose(commit)
		})
	})
	if err != nil {
		return store.SuspensionIntent{}, err
	}
	if err := r.ReloadController(ctx); err != nil {
		return store.SuspensionIntent{}, err
	}
	r.publishRevision()
	return intent, nil
}

func (r *RuntimeState) SuspendSession(ctx context.Context, sessionID string) error {
	return r.SuspendSessionWithConsent(ctx, sessionID, core.SuspendConsent{})
}

func (r *RuntimeState) SuspendSessionWithConsent(ctx context.Context, sessionID string, consent core.SuspendConsent) error {
	started, err := r.startSuspendSession(ctx, sessionID, consent)
	if err != nil {
		return err
	}
	_, err = waitStartedLifecycle(ctx, started)
	return err
}

// waitStartedLifecycle is `wait_lifecycle_result(started.result)`: the rest of
// the started lifecycle is dropped, which gives its handles back.
func waitStartedLifecycle(ctx context.Context, started startedLifecycle) (daemonLifecycleResult, error) {
	defer started.dropDestroyAdmission()
	defer started.acceptance.Close()
	defer started.result.Close()
	return runtimeStateWaitLifecycleResult(ctx, started.result)
}

// closeLifecycleError puts the lifecycle reference on a close failure the
// caller reads: the failure value's own text is only the detail, and the
// `lifecycle-<hex>` reference otherwise reaches only the persisted public
// failure (recordLifecycleFailure) and the daemon log. The wording is the
// failure's public message — the same text the store records — wrapped
// around the original error, so the detail and its refusal/reason chain
// stay readable underneath it. A caller that already formatted the
// reference (the lifecycle-receipt wait) never passes through here, and
// the guard keeps a second formatting from repeating it.
func closeLifecycleError(err error, started startedLifecycle) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	reference := started.receipt.OperationID
	if reference == "" || strings.Contains(err.Error(), reference) {
		return err
	}
	failure := lifecycleFailureOf(err)
	return fmt.Errorf("%s: %w", failure.publicMessage(lifecycleKindSuspend.failurePrefix(), reference), err)
}

func (r *RuntimeState) startSuspendSession(ctx context.Context, sessionID string, consent core.SuspendConsent) (startedLifecycle, error) {
	return r.startSuspendSessionControlled(ctx, sessionID, consent, NewLifecycleControl())
}

func (r *RuntimeState) startSuspendSessionControlled(ctx context.Context, sessionID string, consent core.SuspendConsent, control LifecycleControl) (startedLifecycle, error) {
	if err := consent.Validate(); err != nil {
		return startedLifecycle{}, err
	}
	return r.startSuspendSessionOrigin(ctx, sessionID, consent, control, suspendInvocationStandalone)
}

// A direct child close can stop a busy child. A user Suspend of a child
// also settles as a permanent close, but has its own saved consent.
func permanentChildCloseConsent() core.SuspendConsent {
	return core.SuspendConsent{Interrupt: true}
}

var errNoPendingSuspension = errors.New("no pending stop to recover")

// recoverSuspension resumes an interrupted close from its durable Closing
// record. It returns true if preparation or admission found nothing to recover.
// startupHold is the startup admission the caller holds, or nil. It
// is given up once the suspend's lifecycle has registered, because from then
// on the lifecycle owns its own admission: it gives that up for resumable
// work and waits for a drain to end before it takes it back, so a hold kept
// while waiting for the suspend would keep the handoff waiting for the
// suspend that waits for the handoff (#2759). A handoff that closes before
// the lifecycle registers refuses the registration and leaves the Closing
// record for the next daemon.
func (r *RuntimeState) recoverSuspension(ctx context.Context, sessionID string, startupHold *core.UpgradeWork) (bool, error) {
	started, err := r.startSuspendSessionOrigin(ctx, sessionID, core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationRecovery)
	if errors.Is(err, errNoPendingSuspension) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	startupHold.Release()
	_, err = waitStartedLifecycle(ctx, started)
	if errors.Is(err, errNoPendingSuspension) {
		return true, nil
	}
	return false, err
}

// Older sessions store these refusal formats in their failure messages.
const (
	_ = l10n.Text("The session's interrupted close was settled before this suspension started; retry the suspension.")
	_ = l10n.Text("The session placement changed during suspension preparation; retry the suspension.")
)

// noPendingSuspension is how a recovery that finds, under session admission,
// that its close was already settled ends. Anyone who joined the recovery's
// lifecycle asked for a suspend that did not happen, so it is a refusal, not
// a success; the recovery itself reads errNoPendingSuspension.
func noPendingSuspension() error {
	return core.RefusalPreconditionf("The session's interrupted close finished before this request started. Try again.").Wrap(errNoPendingSuspension)
}

// rollbackRecoveredAutoSuspend puts an interrupted idle auto-suspend's child
// back in Parked after recovery refuses it, keeping its parked_at episode.
// It runs only in the recovery's admitted lifecycle work: the session
// admission that work holds is what keeps a person's close or wake of the
// same child from coming between the read and the write.
func (r *RuntimeState) rollbackRecoveredAutoSuspend(ctx context.Context, sessionID string, cause error) error {
	rolledBack, rollbackErr := blocking(ctx, func() (bool, error) {
		snapshot, e := store.ActorSubmissionCheck(sessionID, nil)
		if e != nil {
			return false, e
		}
		if !snapshot.AutoSuspended {
			return false, nil
		}
		record, e := store.ReadDurableSessionRecord(sessionID)
		if e != nil || record == nil {
			return false, e
		}
		record.State = core.SessionStateParked
		if e := store.RollbackAutoSuspendedClosing(record); e != nil {
			return false, e
		}
		return true, nil
	})
	if rollbackErr != nil {
		return errors.Join(cause, rollbackErr)
	}
	if rolledBack {
		if reloadErr := r.ReloadController(ctx); reloadErr != nil {
			return errors.Join(cause, reloadErr)
		}
		r.publishRevision()
	}
	return cause
}

func (r *RuntimeState) startSuspendSessionOrigin(ctx context.Context, sessionID string, consent core.SuspendConsent, control LifecycleControl, invocation suspendInvocation) (startedLifecycle, error) {
	return r.startSuspendSessionOriginEpisode(ctx, sessionID, consent, control, invocation, "")
}

func (r *RuntimeState) startIdleParkedSuspend(ctx context.Context, sessionID, episode string) (startedLifecycle, error) {
	return r.startSuspendSessionOriginEpisode(ctx, sessionID, core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationIdleParked, episode)
}

type suspensionRecovery struct {
	consent       core.SuspendConsent
	kind          core.CloseKind
	autoSuspended bool
}

// Preparation needs the request key and participants. Admission reads them
// again because the pending close may have changed during preparation.
func loadSuspensionRecovery(record *core.SessionRecord) (*suspensionRecovery, error) {
	if record == nil {
		return nil, nil
	}
	sessionID := record.ID
	if record.State != core.SessionStateClosing && record.State != core.SessionStateDestroying {
		pending, err := store.PendingMoveClose(sessionID)
		if err != nil || !pending {
			return nil, err
		}
	}
	snapshot, err := store.ActorSubmissionCheck(sessionID, nil)
	if err != nil {
		return nil, err
	}
	saved, err := store.LoadClosingConsent(sessionID)
	if err != nil {
		return nil, err
	}
	kind, permanent := core.RecoverySubagentCloseKind(snapshot.CloseKind, snapshot.IsSubagent, snapshot.ResumeWithParent, snapshot.AutoSuspended)
	recovery := &suspensionRecovery{kind: kind, autoSuspended: snapshot.AutoSuspended}
	if saved != nil {
		recovery.consent = *saved
	} else if permanent && snapshot.IsSubagent {
		// RecordPermanentChildCloseIntent stores no Suspend consent.
		recovery.consent = permanentChildCloseConsent()
	}
	return recovery, nil
}

func (r *RuntimeState) startSuspendSessionOriginEpisode(ctx context.Context, sessionID string, consent core.SuspendConsent, control LifecycleControl, invocation suspendInvocation, episode string) (startedLifecycle, error) {
	if control.Cancelled.Load() {
		return startedLifecycle{}, core.OperationCancelled("phone action cancelled")
	}
	// The refusal uses the same persisted controller as the admitted path
	// and must precede any target contact.
	loaded, err := blocking(ctx, controller.ControllerLoad)
	if err != nil {
		return startedLifecycle{}, err
	}
	record := loaded.State.Sessions.GetShared(sessionID)
	if invocation == suspendInvocationIdleParked && !idleParkedPlacementEligible(record, &loaded.Config) {
		return startedLifecycle{}, store.ErrIdleParkedNotEligible
	}
	var recovery *suspensionRecovery
	if invocation == suspendInvocationRecovery {
		recovery, err = blocking(ctx, func() (*suspensionRecovery, error) { return loadSuspensionRecovery(record) })
		if err != nil {
			return startedLifecycle{}, err
		}
		if recovery == nil {
			return startedLifecycle{}, errNoPendingSuspension
		}
		consent = recovery.consent
	}
	cascadeOwned := invocation == suspendInvocationStandalone || invocation == suspendInvocationPermanentClose || (recovery != nil && !recovery.autoSuspended)
	prepared, err := prepareSuspendBeforeAdmission(ctx, &loaded, sessionID, record, recovery, cascadeOwned, invocation, &control)
	// The recovery of an idle auto-suspend that preparation refuses puts the
	// child back in Parked. Preparation stays read-only and stops before any
	// target contact; the rollback is the admitted work's, under session
	// admission, so a person's close or wake cannot come between its read
	// and its write. A handoff refusal leaves the Closing record for the next
	// daemon.
	var refused error
	if err != nil {
		if recovery == nil || !recovery.autoSuspended || isUpgradeHandoffRefusal(err) || !isIdleSuspendRefusal(err) {
			return startedLifecycle{}, err
		}
		refused = err
	}
	runSuspendTestHook(ctx, &suspendPreparedTestHook)
	origin := core.LifecycleOriginPerson
	if invocation == suspendInvocationRecovery || invocation == suspendInvocationIdleParked {
		origin = core.LifecycleOriginAutomatic
	}
	var encoded []byte
	if invocation == suspendInvocationParent || invocation == suspendInvocationPermanentClose {
		encoded, err = core.SerdeJSON([]any{consent, invocation})
	} else {
		encoded, err = core.SerdeJSON(consent)
	}
	if err != nil {
		return startedLifecycle{}, err
	}
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	start := lifecycleStartRequest(string(encoded), nil, &control)
	start.origin = origin
	start.checkpointWorker = refused == nil
	if start.checkpointWorker && prepared == nil {
		_, err := checkPreparedSuspendParticipant(ctx, prepared, sessionID)
		start.checkpointWorker = err == nil
	}
	start.withoutCheckpoint = consent.WithoutCheckpoint
	if invocation == suspendInvocationIdleParked {
		label := "idle parked orchestrator auto-suspend"
		start.idleAutoSuspend = true
		start.deferrableAdmission = &label
		start.requestKey = nil
	}
	work := func(ctx context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
		ctx = context.WithValue(ctx, suspendPreparationKey{}, prepared)
		// The acceptance sender ends with the work, accepted or not.
		defer accepted.Close()
		if refused != nil {
			return nil, state.rollbackRefusedRecovery(ctx, sessionID, refused)
		}
		result, err := state.suspendOriginWork(ctx, sessionID, &sessionAdmission, control, consent, invocation, origin, accepted, episode)
		if isSuspendPreparationRequest(err) {
			return nil, err
		}
		// A refusal before acceptance leaves the durable Closing record for
		// this rollback. An accepted close already owns its durable cleanup
		// (for example a pending suspension) and must not be undone as
		// though its preparation had refused.
		if invocation == suspendInvocationRecovery && err != nil && !isUpgradeHandoffRefusal(err) && isIdleSuspendRefusal(err) && !errors.Is(err, errNoPendingSuspension) {
			if acceptance := accepted.Borrow(); acceptance == nil || acceptance.Err != nil {
				return nil, state.rollbackRecoveredAutoSuspend(ctx, sessionID, err)
			}
		}
		return state.finishSuspend(ctx, sessionID, invocation, result, err)
	}
	isSubagent := withOwner(r, func(owner *runtimeStateOwner) bool {
		return owner.controller().State.Subagents.ContainsKey(sessionID)
	})
	permanentClose := (recovery != nil && recovery.kind == core.CloseKindClose) || invocation == suspendInvocationPermanentClose ||
		(invocation == suspendInvocationStandalone && isSubagent)
	if permanentClose {
		return r.admitPermanentCloseLifecycle(ctx, sessionID, lifecycleKindSuspend, start, acceptance, false, work)
	}
	return r.admitPreparedLifecycle(ctx, sessionID, lifecycleKindSuspend, start, acceptance, work)
}

// prepareSuspendBeforeAdmission is a suspend's work before it is admitted:
// the support refusal, which must come before any target contact, then
// Windows preparation and the participant check. It writes nothing.
func prepareSuspendBeforeAdmission(ctx context.Context, loaded *controller.Controller, sessionID string, record *core.SessionRecord, recovery *suspensionRecovery, cascadeOwned bool, invocation suspendInvocation, control *LifecycleControl) (suspendPreparation, error) {
	if recovery != nil && recovery.autoSuspended {
		if err := idleParkedSupportRefusal(loaded, record); err != nil {
			return nil, err
		}
	} else if suspendNeedsPreparation(loaded, sessionID) {
		if err := loaded.EnsureSupportedOnWindowsTarget(sessionID, nil, "suspend"); err != nil {
			return nil, err
		}
	}
	// A parent's cascade brings the preparation it made for the whole tree.
	prepared, _ := ctx.Value(suspendPreparationKey{}).(suspendPreparation)
	if invocation != suspendInvocationParent {
		var err error
		if prepared, err = prepareWindowsSuspendTree(ctx, sessionID, cascadeOwned, control, &windowsPreparationCache{}); err != nil {
			return nil, err
		}
	}
	if prepared == nil {
		return nil, nil
	}
	entry, err := checkPreparedSuspendParticipant(ctx, prepared, sessionID)
	if err != nil {
		if errors.Is(err, errWindowsCreateDestinationChanged) {
			return nil, core.RefusalPreconditionf("The session placement changed while preparing to stop. Try again.")
		}
		return nil, err
	}
	return prepared, entry.err
}

// rollbackRefusedRecovery is the admitted work of a recovered idle
// auto-suspend that preparation refused: it rereads the close under session
// admission and rolls it back only while it is still pending.
func (r *RuntimeState) rollbackRefusedRecovery(ctx context.Context, sessionID string, refused error) error {
	pending, err := blocking(ctx, func() (*suspensionRecovery, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		return loadSuspensionRecovery(loaded.State.Sessions.GetShared(sessionID))
	})
	if err != nil {
		return err
	}
	if pending == nil {
		return noPendingSuspension()
	}
	return r.rollbackRecoveredAutoSuspend(ctx, sessionID, refused)
}

// resumableOffWorker runs work with the daemon's admission yielded around it:
// `begin_resumable_work`, the work off the async workers, then
// `end_resumable_work`, whose failure wins over the work's.
func resumableOffWorker[E core.CommandExecutor](executor *daemonStageReportingExecutor[E], label string, work func() error) error {
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	result := core.OffAsyncWorker(work)
	if err := executor.EndResumableWork(label); err != nil {
		return err
	}
	return result
}

// suspendRefusedByQueuedWork is the refusal of a suspend that was not asked to
// interrupt: queued startup prompts and undelivered mail are work a stop
// would lose.
func (r *RuntimeState) suspendRefusedByQueuedWork(ctx context.Context, sessionID string) error {
	pending, err := r.hasPendingStartupWork(ctx, sessionID)
	if err != nil {
		return err
	}
	if pending {
		return core.InterruptSuspendRefusalf("cannot suspend: session has queued startup prompts; retry later or pass --interrupt")
	}
	undelivered, err := blocking(ctx, func() (bool, error) { return store.SessionHasUndeliveredMailboxEvents(sessionID) })
	if err != nil {
		return err
	}
	if undelivered {
		return core.InterruptSuspendRefusalf("cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt")
	}
	return nil
}

// checkPreparedSuspendParticipant needs preparation only for a current Windows host.
func checkPreparedSuspendParticipant(ctx context.Context, prepared suspendPreparation, sessionID string) (suspendPreparationEntry, error) {
	hosts, err := suspendPreparationHosts(ctx, sessionID)
	if err != nil {
		return suspendPreparationEntry{}, err
	}
	if len(hosts) == 0 {
		return suspendPreparationEntry{}, nil
	}
	entry, found := prepared[sessionID]
	if !found || !reflect.DeepEqual(entry.hosts, hosts) {
		return suspendPreparationEntry{}, errWindowsCreateDestinationChanged
	}
	return entry, nil
}

// Check under session admission, before either Suspend or permanent child
// close records an intent that would take the wake away from Move recovery.
func checkSuspendPreparation(ctx context.Context, sessionID string, cascadeOwned bool, invocation suspendInvocation) error {
	prepared, _ := ctx.Value(suspendPreparationKey{}).(suspendPreparation)
	ids, err := blocking(ctx, func() ([]string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		ids := suspendParticipantIDs(&loaded, sessionID, cascadeOwned)
		for _, id := range ids {
			// An accepted parent must finish. The cascade checks each child
			// under its own admission and reports any refusal to the parent.
			if invocation == suspendInvocationRecovery && id != sessionID {
				continue
			}
			if err := store.RequireNoStartingParkedMove(id); err != nil {
				return nil, err
			}
		}
		return ids, nil
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := checkPreparedSuspendParticipant(ctx, prepared, id); err != nil {
			return err
		}
	}
	return nil
}

// suspendOriginWork is the lifecycle work of a Suspend: it decides the
// suspend's admission, makes its intent durable, tells its caller it was
// accepted, and runs the close. Everything it takes before the close is
// given back on every way out.
func (r *RuntimeState) suspendOriginWork(ctx context.Context, sessionID string, sessionAdmission *core.SessionAdmission, control LifecycleControl, consent core.SuspendConsent, invocation suspendInvocation, origin core.LifecycleOrigin, accepted *async.WatchSender[*async.Result[struct{}]], episode string) (daemonLifecycleResult, error) {
	state := r
	loaded, err := blocking(ctx, controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	record := loaded.State.Sessions.GetShared(sessionID)
	var recovery *suspensionRecovery
	acceptedOrigins := map[string]core.AcceptedOrigin{}
	if invocation == suspendInvocationRecovery {
		recovery, err = blocking(ctx, func() (*suspensionRecovery, error) { return loadSuspensionRecovery(record) })
		if err != nil {
			return nil, err
		}
		if recovery == nil {
			return nil, noPendingSuspension()
		}
		consent = recovery.consent
		recovered, err := blocking(ctx, func() (map[string]core.AcceptedOrigin, error) { return store.LoadClosingAcceptedOrigins(sessionID) })
		if err != nil {
			return nil, err
		}
		acceptedOrigins = recovered
	}
	if invocation == suspendInvocationIdleParked && !idleParkedPlacementEligible(record, &loaded.Config) {
		return nil, store.ErrIdleParkedNotEligible
	}
	if record == nil {
		return nil, errors.New("unknown session")
	}
	cascadeOwned := invocation == suspendInvocationStandalone || invocation == suspendInvocationPermanentClose || (recovery != nil && !recovery.autoSuspended)
	if err := checkSuspendPreparation(ctx, sessionID, cascadeOwned, invocation); err != nil {
		if errors.Is(err, errWindowsCreateDestinationChanged) {
			return nil, core.RefusalPreconditionf("The session placement changed while preparing to stop. Try again.").Final()
		}
		return nil, err
	}
	// Recheck the support decision against the admitted session snapshot.
	if invocation == suspendInvocationIdleParked || (recovery != nil && recovery.autoSuspended) {
		if err := idleParkedSupportRefusal(&loaded, record); err != nil {
			return nil, err
		}
	} else if suspendNeedsPreparation(&loaded, sessionID) {
		if err := loaded.EnsureSupportedOnWindowsTarget(sessionID, nil, "suspend"); err != nil {
			return nil, err
		}
	}
	ownsEnvironment, known := loaded.State.OwnsEnvironment(sessionID)
	if !known {
		if invocation == suspendInvocationIdleParked {
			return nil, store.ErrIdleParkedNotEligible
		}
		return nil, errors.New("session has no environment binding")
	}
	isSubagent := loaded.State.Subagents.ContainsKey(sessionID)
	if invocation == suspendInvocationIdleParked {
		meta := loaded.State.Subagents.GetShared(sessionID)
		if !ownsEnvironment || meta == nil {
			return nil, store.ErrIdleParkedNotEligible
		}
		_, currentEpisode, ok := core.ParkedSince(record, meta.ParkedAt)
		if !ok || currentEpisode != episode {
			return nil, store.ErrIdleParkedNotEligible
		}
		if len(loaded.State.ActiveBorrowers(sessionID)) > 0 {
			return nil, store.ErrIdleParkedNotEligible
		}
		for _, id := range loaded.State.BorrowedMembers(sessionID) {
			if err := state.suspendRefusedByQueuedWork(ctx, id); err != nil {
				if isIdleSuspendRefusal(err) {
					return nil, store.ErrIdleParkedNotEligible
				}
				return nil, err
			}
		}
	}
	if invocation == suspendInvocationParent && !loaded.State.CanSuspendOwnedChild(sessionID) {
		accepted.SendReplace(&async.Result[struct{}]{})
		return daemonLifecycleResultDone{}, nil
	}
	if record.State == core.SessionStateError {
		operation, err := blocking(ctx, func() (*core.MoveOperation, error) { return store.LoadMoveOperation(sessionID) })
		if err != nil {
			return nil, err
		}
		if operation != nil && controller.IsUnsealedCancelledMove(operation) {
			executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
			if err := executor.BeginResumableWork(); err != nil {
				return nil, err
			}
			settlement := controller.SuspendSettlementSuspend
			if invocation == suspendInvocationPermanentClose || (isSubagent && invocation == suspendInvocationStandalone) {
				settlement = controller.SuspendSettlementPermanentClose
			}
			_, preflight := loaded.SettleSupersededMoveForClose(ctx, sessionAdmission, sessionID, &executor, &state.sessionManager, nil, settlement)
			if err := executor.EndResumableWork("preflight cancelled Move before close"); err != nil {
				return nil, err
			}
			if preflight != nil {
				return nil, preflight
			}
			// Settlement can replace the destination with a stopped source.
			record = loaded.State.Sessions.GetShared(sessionID)
			if record == nil {
				return nil, errors.New("unknown session")
			}
		}
	}
	retry := invocation.checkpointRetry()
	// History-only skips the live Git inventory. Reject it before recording
	// Closing, but let an interrupted close choose among its existing copies.
	if consent.HistoryOnly && controller.CloseRouteFor(record, ownsEnvironment) == controller.CloseRouteGraceful {
		executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
		if err := resumableOffWorker(&executor, "check history-only suspend", func() error {
			return retry.ValidateHistoryOnlySuspend(record, &loaded.Config, &executor)
		}); err != nil {
			return nil, err
		}
	}
	// Closing durably records admission; recovery finishes teardown without
	// re-running fresh idle admission.
	freshAdmission := !consent.Interrupt && invocation != suspendInvocationRecovery &&
		record.State != core.SessionStateClosing && record.State != core.SessionStateStopped
	var heldReservation *controller.SuspendRelayReservation
	// A reservation nobody consumed is dropped with the work, which
	// disconnects its lease and cancels the worker's barrier.
	defer func() {
		if heldReservation != nil {
			heldReservation.Close()
		}
	}()
	if freshAdmission {
		if err := state.suspendRefusedByQueuedWork(ctx, sessionID); err != nil {
			if invocation == suspendInvocationIdleParked && isIdleSuspendRefusal(err) {
				return nil, store.ErrIdleParkedNotEligible
			}
			return nil, err
		}
		recordState := record.State
		needsWorker := record.Target != nil && (recordState == core.SessionStateRunning || recordState == core.SessionStateDisconnected ||
			recordState == core.SessionStateCheckpointing || recordState == core.SessionStateError)
		if needsWorker {
			// This path needs the existing worker; resolve its target before
			// waiting for an actor that cannot be contacted.
			if _, err := targets.BackendLocator(record.Target, record, &loaded.Config); err != nil {
				return nil, err
			}
			reservation, err := controller.ReserveSuspendIdle(ctx, sessionAdmission, &state.sessionManager, sessionID,
				recordState == core.SessionStateDisconnected || recordState == core.SessionStateError)
			if err == nil {
				heldReservation = &reservation
			} else {
				confirmedDead := false
				var unavailable *controller.SuspendActorUnavailable
				if sessionruntime.WorkerConnectNeedsRestart(err) || errors.As(err, &unavailable) {
					executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
					var dead bool
					probe := resumableOffWorker(&executor, "check suspend worker liveness", func() error {
						var probeErr error
						dead, probeErr = loaded.WorkerConfirmedDead(sessionID, &executor)
						return probeErr
					})
					switch {
					case probe == nil:
						confirmedDead = dead
					case !executor.CancellationRequested():
						confirmedDead = false
					default:
						return nil, probe
					}
				}
				if !confirmedDead {
					return nil, err
				}
			}
		}
		if heldReservation != nil {
			runSuspendTestHook(ctx, &suspendReservationTestHook)
			if err := state.suspendRefusedByQueuedWork(ctx, sessionID); err != nil {
				return nil, err
			}
		}
	}
	record = loaded.State.Sessions.GetShared(sessionID)
	if record == nil {
		return nil, errors.New("unknown session")
	}
	// Offline owners may have no relay. Even history-only
	// needs a running target to record acceptance in that case.
	offline := record.State == core.SessionStateParked || record.State == core.SessionStateError || record.State == core.SessionStateLost
	inventoryOrigins := (origin == core.LifecycleOriginPerson || invocation == suspendInvocationIdleParked) &&
		!consent.WithoutCheckpoint && ownsEnvironment && record.Target != nil &&
		(offline || !consent.HistoryOnly && (record.State == core.SessionStateRunning ||
			record.State == core.SessionStateDisconnected || record.State == core.SessionStateCheckpointing))
	if inventoryOrigins {
		executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
		// Both the inventory and the acceptance record
		// read and write the target, so both run with
		// admission yielded: a handoff must not wait on a
		// stalled target. The record is written whole or
		// not at all, so a person's cancel must not cut it
		// short (shutdown-only view); shutdown still does,
		// and the next daemon recovers a leftover record.
		origins, preflightErr := loaded.PreflightOriginDeltaSuspension(ctx, sessionAdmission, sessionID, &consent, retry, &executor)
		if preflightErr != nil {
			return nil, preflightErr
		}
		acceptedOrigins = origins
	} else if consent.WithoutCheckpoint && !consent.ConfirmNoCheckpoint {
		executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
		syncExclusion, err := state.sessionManager.HoldLiveSync(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		// The exclusion goes with the check, whether or not the check ran.
		defer syncExclusion.Release()
		if _, err := blocking(ctx, func() (struct{}, error) {
			defer syncExclusion.Release()
			current, err := controller.ControllerLoad()
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, current.EnsureWithoutCheckpointAllowed(sessionID, false, &executor, syncExclusion)
		}); err != nil {
			return nil, err
		}
	}
	runSuspendTestHook(ctx, &suspendBeforeEnqueueTestHook)
	state.startupEnqueue.Lock()
	releaseStartupEnqueue := sync.OnceFunc(state.startupEnqueue.Unlock)
	defer releaseStartupEnqueue()
	if freshAdmission {
		if err := state.suspendRefusedByQueuedWork(ctx, sessionID); err != nil {
			if invocation == suspendInvocationIdleParked && isIdleSuspendRefusal(err) {
				return nil, store.ErrIdleParkedNotEligible
			}
			return nil, err
		}
	}
	var resumeWithParent *bool
	switch {
	case invocation == suspendInvocationParent:
		resume := true
		resumeWithParent = &resume
	case invocation == suspendInvocationPermanentClose || (isSubagent && invocation == suspendInvocationStandalone):
		resume := false
		resumeWithParent = &resume
	}
	if freshAdmission && heldReservation != nil {
		if err := heldReservation.ConfirmIdle(ctx); err != nil {
			return nil, err
		}
	}
	closeKind := core.CloseKindSuspend
	if invocation == suspendInvocationRecovery {
		closeKind = recovery.kind
	} else if resumeWithParent != nil && !*resumeWithParent {
		closeKind = core.CloseKindClose
	}
	var intent store.SuspensionIntent
	var alreadyClosed bool
	if invocation == suspendInvocationIdleParked || invocation == suspendInvocationPermanentClose {
		type intentResult struct {
			intent  store.SuspensionIntent
			already bool
		}
		result, saveErr := blocking(ctx, func() (intentResult, error) {
			if sessionruntime.MoveHasPendingQueue(sessionID) {
				return intentResult{}, core.MoveQueueHeldRefusal()
			}
			commit := func() error { return runtimeStateCommitClose(&control) }
			if invocation == suspendInvocationIdleParked {
				// Serialize the last eligibility check and intent with host removal.
				config, guard, e := core.ConfigLoadLocked()
				if e != nil {
					return intentResult{}, e
				}
				defer releasePlacementConfig(guard, sessionID)
				rec, e := store.LoadSessionRecord(sessionID)
				if e != nil {
					return intentResult{}, e
				}
				if !idleParkedPlacementEligible(rec, &config) {
					return intentResult{}, store.ErrIdleParkedNotEligible
				}
				saved, e := store.SaveIdleParkedSuspensionIntentWithCommit(rec, &consent, acceptedOrigins, episode, commit)
				return intentResult{intent: saved}, e
			}
			current, e := controller.ControllerLoad()
			if e != nil {
				return intentResult{}, e
			}
			rec := current.State.Sessions.GetMut(sessionID)
			if rec == nil {
				return intentResult{}, fmt.Errorf("unknown session %s", sessionID)
			}
			move, hasMove, e := controller.MoveDestinationBeforeClose(rec)
			if e != nil {
				return intentResult{}, e
			}
			var ready *core.MoveOperation
			if hasMove {
				ready = &move
			}
			saved, already, e := store.SaveSuspensionIntentWithOriginsWithCommitPromoted(rec, ready, &consent, acceptedOrigins, freshAdmission, resumeWithParent, closeKind, commit)
			return intentResult{saved, already}, e
		})
		err = saveErr
		intent, alreadyClosed = result.intent, result.already
		if err == nil {
			err = state.ReloadController(ctx)
			state.publishRevision()
		}
	} else {
		intent, err = state.persistSuspensionIntent(ctx, sessionID, &consent, acceptedOrigins, freshAdmission, resumeWithParent, closeKind, &control)
	}
	if err != nil {
		return nil, err
	}
	if closeKind == core.CloseKindClose {
		// This close is accepted only now. As with an immediately accepted
		// child close, lifecycle completion releases the hold and wakes the
		// parent, even if preparation takes several admission passes.
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.lifecycle[sessionID].closeHold = state.sessionGate().AcquireCloseKind(sessionID, closeKind)
			return struct{}{}
		})
		state.publishRevision()
	}
	releaseStartupEnqueue()
	runSuspendTestHook(ctx, &suspendAfterClosingTestHook)
	acceptedRecord := intent.Previous
	// The saved Closing intent accepts the Suspend: from here a handoff
	// leaves it to the next daemon's recovery, so it cannot be "not started".
	accepted.SendReplace(&async.Result[struct{}]{})
	// Owners still in Error or Lost record acceptance during the close.
	if inventoryOrigins && intent.EnteredClosing {
		executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
		// The accepted origins must survive a crash after the
		// target records ACCEPTED, so the durable row comes first.
		recorded := resumableOffWorker(&executor, "record managed clone suspend acceptance", func() error {
			return loaded.RecordOriginDeltaSuspendAcceptance(sessionID, acceptedRecord.State, &consent, core.NewShutdownOnly(&executor))
		})
		if recorded != nil {
			if !executor.ShutdownInterrupted() {
				cleared := resumableOffWorker(&executor, "clear failed suspend acceptance", func() error {
					return loaded.ClearOriginDeltaSuspendAcceptance(sessionID, core.NewShutdownOnly(&executor))
				})
				if cleared != nil {
					return nil, fmt.Errorf("failed to clear target checkpoint acceptance; session remains Closing: %s: %w", errorChainText(cleared), recorded)
				}
				if executor.ShutdownInterrupted() {
					return nil, recorded
				}
				previous := acceptedRecord
				if _, rollback := blocking(ctx, func() (struct{}, error) {
					if invocation == suspendInvocationIdleParked {
						return struct{}{}, store.RollbackAutoSuspendedClosing(&previous)
					}
					return struct{}{}, store.RollbackSuspensionAcceptance(&previous, invocation == suspendInvocationParent)
				}); rollback != nil {
					return nil, fmt.Errorf("failed to restore session after checkpoint acceptance failed: %s: %w", errorChainText(rollback), recorded)
				}
				if err := state.ReloadController(ctx); err != nil {
					return nil, err
				}
				state.publishRevision()
			}
			return nil, recorded
		}
	}
	runSuspendTestHook(ctx, &suspendAfterAcceptanceTestHook)
	return state.withSuspendUpgrade(ctx, sessionAdmission, sessionID, control, heldReservation, func(ctx context.Context, admission *core.SessionAdmission, reservation *controller.SuspendRelayReservation, settling bool) (daemonLifecycleResult, error) {
		outcome, outcomeErr := state.suspendAdmitted(ctx, admission, sessionID, control, consent, &acceptedRecord,
			cascadeOwned, reservation, closeKind, retry)
		if isSuspendPreparationRequest(outcomeErr) {
			return nil, outcomeErr
		}
		if invocation == suspendInvocationPermanentClose && outcomeErr == nil {
			if _, ok := outcome.(daemonLifecycleResultDone); ok {
				outcome = daemonLifecycleResultDone{alreadyPermanentlyClosed: alreadyClosed}
			}
		}
		if invocation == suspendInvocationParent {
			stopped, readErr := blocking(ctx, func() (bool, error) {
				durable, err := store.ReadDurableSessionRecord(sessionID)
				if err != nil {
					return false, err
				}
				return durable != nil && durable.State == core.SessionStateStopped, nil
			})
			if readErr != nil {
				slog.Debug("could not read the parent-invoked suspend's durable state", "session_id", sessionID, "error", errorChainText(readErr))
				stopped = false
			}
			if !stopped {
				if _, clearErr := blocking(ctx, func() (struct{}, error) {
					return struct{}{}, store.SetSubagentResumeWithParent(sessionID, false)
				}); clearErr != nil {
					slog.Warn("could not clear the resume-with-parent flag of a child its parent's suspend did not stop", "session_id", sessionID, "error", errorChainText(clearErr))
				}
			}
		}
		if settling {
			return state.finishSuspend(ctx, sessionID, invocation, outcome, outcomeErr)
		}
		return outcome, outcomeErr
	})
}

// Both close paths have already committed their intent. Repeat only the
// admitted close, with a fresh permit and no reservation from the first pass.
func (r *RuntimeState) withSuspendUpgrade(ctx context.Context, admission *core.SessionAdmission, sessionID string, control LifecycleControl, reservation *controller.SuspendRelayReservation, work func(context.Context, *core.SessionAdmission, *controller.SuspendRelayReservation, bool) (daemonLifecycleResult, error)) (daemonLifecycleResult, error) {
	request := &lifecyclePreparation{
		prepare: func(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
			return prepareBeforeAdmission(ctx, control.shutdown, cancelled, 0, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
				current, err := controller.ControllerLoad()
				if err != nil {
					return nil, err
				}
				executor := newDaemonStageReportingExecutor(inner, r, sessionID)
				return current.PrepareSuspendUpgradeWorker(ctx, sessionID, &executor), nil
			})
		},
	}
	bind := func(ctx context.Context, prepared *controller.PreparedWorker) context.Context {
		return controller.WithCheckpointLifecycleWorker(ctx, sessionID, controller.LifecycleWorker{Prepared: prepared, Request: request})
	}
	participants, _ := ctx.Value(suspendPreparationKey{}).(suspendPreparation)
	request.settle = func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, admission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
		ctx = context.WithValue(ctx, suspendPreparationKey{}, participants)
		return work(bind(ctx, prepared), &admission, nil, true)
	}
	var prepared *controller.PreparedWorker
	if checkpoint := controller.CheckpointWorker(ctx, sessionID); checkpoint != nil {
		prepared = checkpoint.Prepared
	}
	return work(bind(ctx, prepared), admission, reservation, false)
}

func isSuspendPreparationRequest(err error) bool {
	var request *lifecyclePreparation
	return errors.As(err, &request)
}

func (state *RuntimeState) finishSuspend(ctx context.Context, sessionID string, invocation suspendInvocation, result daemonLifecycleResult, err error) (daemonLifecycleResult, error) {
	if invocation == suspendInvocationIdleParked && (errors.Is(err, store.ErrIdleParkedNotEligible) || errors.Is(err, core.ErrOperationCancelled) || errors.Is(err, context.Canceled)) {
		return daemonLifecycleResultDone{idleSkipped: true}, nil
	}
	// A skipped recovery stopped nothing: its session may be running again.
	if err != nil && invocation != suspendInvocationIdleParked && !errors.Is(err, errNoPendingSuspension) {
		state.tellLiveParentAboutStoppedSubagents(ctx, sessionID)
	}
	return result, err
}

// Stop every active Mjolnir sub-agent of a parent whose suspend or
// discard is about to close it, so only the parent is checkpointed.
//
// A close calls this after the parent's checkpoint is verified and
// recorded, and before the parent's relay is sealed: the children do not
// have to stop for the checkpoint, and a close that fails at its
// checkpoint (a full disk, an archive directory it cannot write, a dirty
// submodule) then leaves them running, with nothing to tell anyone.
//
// A child's durable output is the report it hands back, so a child is
// stopped and removed the way a destroy removes one, with no checkpoint
// of its own; sub-agents are excluded from SessionWiki. The children are
// listed on the parent's record before any
// of them is stopped, so the parent's model can be told about them when
// the parent resumes, or at once when the close fails after this and
// leaves the parent live.
//
// Every child must be stopped before the parent can retire shared files.
// A failed stop leaves its logical and physical ownership available for retry.
func (r *RuntimeState) stopBorrowedWorkers(ctx context.Context, parentSessionID string) error {
	// Liveness can change while probing. Only the second durable read
	// decides the stops and notices. New children have unknown liveness.
	bound, err := blocking(ctx, func() ([]core.BoundSubagent, error) {
		return store.BoundSubagents(parentSessionID)
	})
	if err != nil {
		return fmt.Errorf("list sub-agents for liveness probes: %w", err)
	}
	_, probes := core.BorrowerStops(parentSessionID, bound)
	liveness := make(map[string]core.Liveness, len(probes))
	for _, child := range probes {
		liveness[child.ID] = r.workLiveness(ctx, child.ID)
	}
	type listing struct {
		roots         []string
		notHandedBack int
	}
	listed, err := blocking(ctx, func() (listing, error) {
		bound, err := store.BoundSubagents(parentSessionID)
		if err != nil {
			return listing{}, err
		}
		roots, notices := core.BorrowerStops(parentSessionID, bound)
		poolChildren, err := store.OraclePoolChildren(parentSessionID)
		if err != nil {
			return listing{}, err
		}
		pooled := make(map[string]bool, len(poolChildren))
		for _, child := range poolChildren {
			pooled[child.Relation.ChildSessionID] = true
		}
		result := listing{roots: roots}
		var announced []core.StoppedSubagent
		var announceOracle bool
		for _, child := range notices {
			probe := liveness[child.ID]
			one, err := controller.StoppedSubagent(child.ID, child.Title, &probe)
			if err != nil {
				return listing{}, err
			}
			if !one.HandedBack {
				result.notHandedBack++
			}
			if child.Kind == core.SubagentKindOracle {
				announceOracle = announceOracle || !pooled[child.ID]
			} else {
				announced = append(announced, one)
			}
		}
		// Never expose an oracle's ID or prompt to the primary.
		if announceOracle {
			announced = append(announced, core.StoppedSubagentOracle())
		}
		if len(announced) > 0 {
			if err := store.RecordStoppedSubagents(parentSessionID, announced); err != nil {
				return listing{}, err
			}
		}
		return result, nil
	})
	if err != nil {
		return fmt.Errorf("list the sub-agents to stop: %w", err)
	}
	if len(listed.roots) == 0 {
		return nil
	}
	slog.Info("stopping sub-agents before suspending their parent", "session_id", parentSessionID, "child_roots", len(listed.roots), "not_handed_back", listed.notHandedBack)
	if err := r.stopSubagents(ctx, listed.roots, lifecycleKindStopSubagent, nil); err != nil {
		return fmt.Errorf("stop sub-agents before stopping their parent: %w", err)
	}
	return nil
}

// Suspend independently owned children after the parent has a verified checkpoint.
func (r *RuntimeState) suspendOwnedChildren(ctx context.Context, sessionID string) error {
	children, err := blocking(ctx, func() ([]string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		return loaded.State.SuspendableOwnedChildIDs(sessionID), nil
	})
	if err != nil {
		return err
	}
	failures := pmapSessions(ctx, children,
		func(ctx context.Context, childID string) error {
			consent := core.SuspendConsent{
				Interrupt:        true,
				DiscardUntracked: true,
			}
			started, err := r.startSuspendSessionOrigin(ctx, childID, consent, NewLifecycleControl(), suspendInvocationParent)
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
	if len(failures) > 0 {
		r.pushPublicNoticef(sessionID, "Some child sessions could not stop. %s", strings.Join(failures, "; "))
	}
	return nil
}

// [`Self::stop_borrowed_workers`] as the step a close runs once the
// parent's checkpoint is verified. With `commit`, the close first commits
// through its lifecycle control (see [`Self::commit_close`]).
func (r *RuntimeState) stopSubagentsBeforeClose(parentSessionID string, commit *LifecycleControl, cascadeOwned bool) controller.BeforeClose {
	return func(ctx context.Context) error {
		if commit != nil {
			if err := runtimeStateCommitClose(commit); err != nil {
				return err
			}
			if cascadeOwned {
				executor := newDaemonStageReportingExecutor(commit.executor(), r, parentSessionID)
				if err := executor.BeginResumableWork(); err != nil {
					return err
				}
				result := r.suspendOwnedChildren(ctx, parentSessionID)
				if err := executor.EndResumableWork("continue parent suspend after children"); err != nil {
					return err
				}
				if result != nil {
					return result
				}
			}
		}
		return r.stopBorrowedWorkers(ctx, parentSessionID)
	}
}

// A close's point of no return: the step before it stops sub-agents,
// seals the relay or tears down the target, none of which a cancel can
// undo. The commit and a cancel race through the operation's control and
// exactly one wins. When the cancel won, the close stops here and unwinds
// the way a close that cannot proceed past its checkpoint does: the
// session keeps running, with the checkpoint it just verified.
//
// A close admitted on a record already past this point started
// committed; a commit never reverts, so that one goes on.
// Rust: `RuntimeState::commit_close`.
func runtimeStateCommitClose(control *LifecycleControl) error {
	if !(control.GrantCommit() || control.isCommitted()) {
		if control.cancelledForShutdown() {
			return core.OperationCancelled("daemon shutdown interrupted the session close")
		}
		return controller.ErrCloseCancelledBeforeCommit
	}
	return nil
}

// Tell a parent that is still live which of its sub-agents a suspend or
// a discard stopped before it failed.
//
// The list otherwise waits for the parent's next resume, and a parent
// that never stopped may not resume for a long time; meanwhile its model
// would wait on children that are gone, and the person would not know
// why. So the relay takes the note for the parent's next prompt now, and
// the conversation gets the line a resume records. A parent that is not
// live keeps the list for its resume, and so does one whose relay
// refuses the note.
func (r *RuntimeState) tellLiveParentAboutStoppedSubagents(ctx context.Context, parentSessionID string) {
	stopped, err := blocking(ctx, func() ([]core.StoppedSubagent, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		session := loaded.State.Sessions.GetShared(parentSessionID)
		if session == nil || (session.State != core.SessionStateRunning && session.State != core.SessionStateDisconnected) {
			return nil, nil
		}
		return store.LoadStoppedSubagents(parentSessionID)
	})
	if err != nil {
		slog.Warn("could not read the sub-agents a failed suspend stopped", "session_id", parentSessionID, "error", errorChainText(err))
		return
	}
	promptContext, hasContext := core.StoppedSubagentsPromptContext(stopped)
	if !hasContext {
		return
	}
	delivered := func() error {
		handle, err := r.sessionManager.Session(ctx, parentSessionID)
		if err != nil {
			return err
		}
		if err := handle.InstallPromptContext(ctx, promptContext); err != nil {
			return err
		}
		if words, hasNotice := core.StoppedSubagentsNotice(stopped); hasNotice {
			commandID, err := core.NewCommandID("stopped-subagents")
			if err != nil {
				return err
			}
			if _, err := handle.Submit(ctx, commandID, core.RecordNoticeOf(words)); err != nil {
				return err
			}
		}
		return nil
	}()
	if delivered != nil {
		slog.Warn("could not tell a live parent which sub-agents a failed suspend stopped; its next resume will", "session_id", parentSessionID, "error", errorChainText(delivered))
		return
	}
	told := make([]string, 0, len(stopped))
	for _, child := range stopped {
		told = append(told, child.ChildSessionID)
	}
	// The relay owns the note now. Failing to forget the list only means
	// a later resume tells the model again.
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.ClearStoppedSubagents(parentSessionID, told)
	}); err != nil {
		slog.Warn("could not clear the stopped sub-agents after telling the live parent", "session_id", parentSessionID, "error", errorChainText(err))
	}
}

func (r *RuntimeState) closeOrchestrator(ctx context.Context, sessionID string) (any, error) {
	before, err := blocking(ctx, func() (*core.SessionRecord, error) {
		record, err := store.ReadDurableSessionRecord(sessionID)
		if err != nil {
			return nil, err
		}
		if record == nil {
			return nil, errors.New("unknown orchestrator")
		}
		return record, nil
	})
	if err != nil {
		return nil, err
	}
	consent := core.SuspendConsent{
		Interrupt:        true,
		DiscardUntracked: true,
	}
	started, err := r.startSuspendSessionOrigin(ctx, sessionID, consent, NewLifecycleControl(), suspendInvocationPermanentClose)
	if err != nil {
		return nil, err
	}
	result, err := waitStartedLifecycle(ctx, started)
	if err != nil {
		return nil, closeLifecycleError(err, started)
	}
	_, deferred := result.(daemonLifecycleResultDeferredCleanup)
	after, err := blocking(ctx, func() (*core.SessionRecord, error) {
		record, err := store.ReadDurableSessionRecord(sessionID)
		if err != nil {
			return nil, err
		}
		if record == nil {
			return nil, errors.New("closed orchestrator disappeared")
		}
		return record, nil
	})
	if err != nil {
		return nil, err
	}
	var droppedUntracked []string
	if installed := after.Checkpoint; installed != nil && (before.Checkpoint == nil || *before.Checkpoint != *installed) {
		archivePath := installed.ArchivePath
		droppedUntracked, err = blocking(ctx, func() ([]string, error) {
			manifest, err := checkpoint.ReadCheckpointManifest(archivePath)
			if err != nil {
				return nil, err
			}
			var dropped []string
			for _, repository := range manifest.Repositories {
				metadata := repository.Metadata
				if metadata.OriginDelta == nil {
					continue
				}
				for _, notice := range metadata.OriginDelta.Notices {
					if strings.HasPrefix(notice, checkpoint.DroppedUntrackedNoticePrefix) {
						dropped = append(dropped, fmt.Sprintf("%s: %s", metadata.ID, notice))
						break
					}
				}
			}
			return dropped, nil
		})
		if err != nil {
			return nil, err
		}
	}
	status := "closed"
	switch {
	case deferred:
		status = "cleanup_pending"
	case func() bool {
		done, ok := result.(daemonLifecycleResultDone)
		return ok && done.alreadyPermanentlyClosed
	}():
		status = "already_stopped"
	}
	response := map[string]any{
		"child_session_id": sessionID,
		"closed":           !deferred && after.State == core.SessionStateStopped,
		"status":           status,
	}
	if len(droppedUntracked) > 0 {
		response["dropped_untracked"] = droppedUntracked
	}
	return response, nil
}

// A parent's close request, admitted once per (parent, request) so a
// replay after a daemon restart joins the close already in flight
// instead of starting another.
func (r *RuntimeState) CloseSubagentRequest(ctx context.Context, sessionID string, parentSessionID string, requestID string) error {
	encoded, err := core.SerdeJSON([]string{parentSessionID, requestID})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		joined, err := r.joinAcceptedChildClose(sessionID, string(encoded))
		if err != nil {
			return err
		}
		if joined != nil {
			retry, err := r.waitChildClose(ctx, *joined)
			if retry {
				continue
			}
			return err
		}
		loaded, err := blocking(ctx, controller.ControllerLoad)
		if err != nil {
			return err
		}
		if suspendNeedsPreparation(&loaded, sessionID) {
			if err := loaded.EnsureSupportedOnWindowsTarget(sessionID, nil, "suspend"); err != nil {
				return err
			}
		}
		control := NewLifecycleControl()
		prepared, err := prepareWindowsSuspendTree(ctx, sessionID, false, &control, &windowsPreparationCache{})
		if err != nil {
			return err
		}
		if err := prepared[sessionID].err; err != nil {
			return err
		}
		runSuspendTestHook(ctx, &childClosePreparedTestHook)
		start := lifecycleStartRequest(string(encoded), nil, &control).automatic()
		start.checkpointWorker = true
		label := "subagent close admission"
		start.deferrableAdmission = &label
		started, err := r.admitPermanentCloseLifecycle(ctx, sessionID, lifecycleKindSuspend,
			start,
			nil,
			true,
			func(ctx context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
				ctx = context.WithValue(ctx, suspendPreparationKey{}, prepared)
				if control.Cancelled.Load() {
					return nil, core.OperationCancelled("operation cancelled before the session began to stop")
				}
				runSuspendTestHook(ctx, &childCloseBeforeCommitTestHook)
				if err := checkSuspendPreparation(ctx, sessionID, false, suspendInvocationPermanentClose); err != nil {
					if errors.Is(err, errWindowsCreateDestinationChanged) {
						return daemonLifecycleResultDone{retryPreparation: true}, nil
					}
					return nil, err
				}
				id := sessionID
				commitControl := &control
				previous, err := blocking(ctx, func() (core.SessionRecord, error) {
					return store.RecordPermanentChildCloseIntentWithCommit(id, func() error { return runtimeStateCommitClose(commitControl) })
				})
				if err != nil {
					return nil, err
				}
				runSuspendTestHook(ctx, &childCloseAfterCommitTestHook)
				if err := state.ReloadController(ctx); err != nil {
					return nil, err
				}
				state.publishRevision()
				var acceptedRecord *core.SessionRecord
				if previous.State == core.SessionStateParked {
					acceptedRecord = &previous
				}
				return state.withSuspendUpgrade(ctx, &sessionAdmission, sessionID, control, nil, func(ctx context.Context, admission *core.SessionAdmission, _ *controller.SuspendRelayReservation, _ bool) (daemonLifecycleResult, error) {
					return state.suspendAdmitted(ctx, admission, sessionID, control, permanentChildCloseConsent(), acceptedRecord, false, nil, core.CloseKindClose, controller.CheckpointRetryAfterRepair)
				})
			})
		if err != nil {
			return err
		}
		retry, err := r.waitChildClose(ctx, started)
		if !retry {
			return err
		}
	}
}

func (r *RuntimeState) waitChildClose(ctx context.Context, started startedLifecycle) (bool, error) {
	completed := started.result.Clone()
	defer completed.Close()
	result, outcomeErr := waitStartedLifecycle(ctx, started)
	r.removeCompletedLifecycle(completed)
	done, ok := result.(daemonLifecycleResultDone)
	return ok && done.retryPreparation, closeLifecycleError(outcomeErr, started)
}

// `control` is the operation's own: its executor reads the cancel flag
// it holds, and the close commits through it.
func (r *RuntimeState) suspendAdmitted(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, control LifecycleControl, consent core.SuspendConsent, acceptedRecord *core.SessionRecord, cascadeOwned bool, heldReservation *controller.SuspendRelayReservation, closeKind core.CloseKind, retry controller.CheckpointRetry) (daemonLifecycleResult, error) {
	type loadedController struct {
		controller controller.Controller
		err        error
	}
	load, err := core.SpawnBlocking(func() loadedController {
		loaded, err := controller.ControllerLoad()
		return loadedController{controller: loaded, err: err}
	}).Join(ctx)
	if err == nil {
		err = load.err
	} else {
		err = fmt.Errorf("load controller for daemon close task: %w", err)
	}
	if err != nil {
		// The close never began: its reservation goes back.
		if heldReservation != nil {
			heldReservation.Close()
		}
		return nil, err
	}
	loaded := load.controller
	executor := newDaemonStageReportingExecutor(control.executor(), r, sessionID)
	result, err := r.suspendWithLoadedControllerReserved(ctx, sessionAdmission, sessionID, &loaded, &executor, &consent, &control, cascadeOwned, heldReservation, closeKind, retry)
	if err != nil && acceptedRecord != nil && !isSuspendPreparationRequest(err) && !executor.ShutdownInterrupted() {
		var reason sessiontypes.LifecycleFailureReason
		pending := errors.As(err, &reason) && reason == sessiontypes.LifecycleFailureReasonSuspendPending
		accepted := *acceptedRecord
		_, restored := blocking(ctx, func() (struct{}, error) {
			if pending {
				return struct{}{}, nil
			}
			durable, err := store.ReadDurableSessionRecord(sessionID)
			if err != nil {
				return struct{}{}, err
			}
			if durable == nil {
				return struct{}{}, nil
			}
			if durable.State == core.SessionStateClosing && reflect.DeepEqual(durable.Target, accepted.Target) && reflect.DeepEqual(durable.Checkpoint, accepted.Checkpoint) {
				if (accepted.State == core.SessionStateParked || accepted.State == core.SessionStateClosing) && closeKind == core.CloseKindSuspend {
					snapshot, e := store.ActorSubmissionCheck(sessionID, nil)
					if e != nil {
						return struct{}{}, e
					}
					if snapshot.AutoSuspended {
						restoredRecord := accepted
						restoredRecord.State = core.SessionStateParked
						if rbErr := store.RollbackAutoSuspendedClosing(&restoredRecord); rbErr == nil {
							return struct{}{}, nil
						} else if accepted.State == core.SessionStateParked {
							return struct{}{}, rbErr
						}
					}
				}
				durable.State = accepted.State
				durable.UpdatedAt = core.FormatChronoRFC3339(time.Now())
				return struct{}{}, store.SaveSession(durable)
			}
			return struct{}{}, nil
		})
		if restored != nil {
			slog.Warn("could not roll back accepted suspension state", "session_id", sessionID, "error", errorChainText(restored))
		} else if !pending {
			if reloadErr := r.ReloadController(ctx); reloadErr != nil {
				slog.Warn("could not reload controller after suspension rollback", "session_id", sessionID, "error", errorChainText(reloadErr))
			} else {
				r.publishRevision()
			}
		}
	}
	return result, err
}

// `commit` is the control a daemon close commits through at its point of
// no return. A Restart's fallback passes none: it holds its own teardown
// phase for the whole stop instead.
func (r *RuntimeState) suspendWithLoadedController(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor, consent *core.SuspendConsent, commit *LifecycleControl, cascadeOwned bool) (daemonLifecycleResult, error) {
	return r.suspendWithLoadedControllerReserved(ctx, sessionAdmission, sessionID, controllerArg, executor, consent, commit, cascadeOwned, nil, core.CloseKindSuspend, controller.CheckpointRetryAfterRepair)
}

func (r *RuntimeState) suspendWithLoadedControllerReserved(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor, consent *core.SuspendConsent, commit *LifecycleControl, cascadeOwned bool, heldReservation *controller.SuspendRelayReservation, closeKind core.CloseKind, retry controller.CheckpointRetry) (daemonLifecycleResult, error) {
	// A reservation no step consumed is dropped when the close ends.
	defer func() {
		if heldReservation != nil {
			heldReservation.Close()
		}
	}()
	settlement := controller.SuspendSettlementTemporaryStop
	if commit != nil {
		if closeKind == core.CloseKindClose {
			settlement = controller.SuspendSettlementPermanentClose
		} else {
			settlement = controller.SuspendSettlementSuspend
		}
	}
	settled, err := controllerArg.SettleSupersededMoveForClose(ctx, sessionAdmission, sessionID, executor, &r.sessionManager,
		r.stopSubagentsBeforeClose(sessionID, commit, cascadeOwned), settlement)
	if err != nil {
		return nil, err
	}
	if settled {
		if settlement.IsSuspendLike() && r.reviewHost.Events != nil {
			if notifyErr := r.reviewHost.NotifySessionSuspended(ctx, sessionID); notifyErr != nil {
				slog.Warn("failed to notify review host of settled suspend", "session_id", sessionID, "error", notifyErr)
			}
		}
		return daemonLifecycleResultDone{}, nil
	}
	session := controllerArg.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("unknown session")
	}
	ownsEnvironment, known := controllerArg.State.OwnsEnvironment(sessionID)
	if !known {
		return nil, errors.New("session has no environment binding")
	}
	route := controller.CloseRouteFor(session, ownsEnvironment)
	if route == controller.CloseRouteDone || route == controller.CloseRouteDeferredCleanup {
		if err := r.stopSubagentsBeforeClose(sessionID, commit, cascadeOwned)(ctx); err != nil {
			return nil, err
		}
		if settlement.IsSuspendLike() {
			if _, err := blocking(ctx, func() (struct{}, error) { return struct{}{}, store.SettleStoppedSuspend(sessionID) }); err != nil {
				return nil, err
			}
			if r.reviewHost.Events != nil {
				if notifyErr := r.reviewHost.NotifySessionSuspended(ctx, sessionID); notifyErr != nil {
					slog.Warn("failed to notify review host of stopped suspend", "session_id", sessionID, "error", notifyErr)
				}
			}
			r.wakeKeepS3Cleanup()
		}
		if route == controller.CloseRouteDeferredCleanup {
			return daemonLifecycleResultDeferredCleanup{}, nil
		}
		return daemonLifecycleResultDone{}, nil
	}
	var deferred bool
	switch route {
	case controller.CloseRouteBorrower:
		deferred, err = controllerArg.SuspendSubagentControlledReserved(ctx, sessionAdmission, sessionID, executor, &r.sessionManager,
			r.stopSubagentsBeforeClose(sessionID, commit, cascadeOwned), heldReservation, closeKind)
	// `prepare_suspension` marks a live session `Closing`,
	// so this is also the route of every live workspace-owning suspend.
	case controller.CloseRouteRecoverInterrupted:
		deferred, err = controllerArg.RecoverInterruptedCloseManagedReserved(ctx, sessionAdmission, sessionID, executor, &r.sessionManager, consent,
			r.stopSubagentsBeforeClose(sessionID, commit, cascadeOwned), settlement, retry, heldReservation)
	// Nothing to archive and no relay to latch, so this
	// close only tears down and settles. The route was
	// decided after `wait_before_close` let any live
	// create or resume finish, so a session that is still
	// genuinely provisioning is not caught here.
	case controller.CloseRouteSettleWithoutCheckpoint:
		deferred, err = r.settleWithoutCheckpoint(ctx, sessionID, controllerArg, executor, commit, cascadeOwned, settlement, heldReservation)
	default:
		deferred, err = controllerArg.SuspendSessionManagedControlledReserved(ctx, sessionAdmission, sessionID, executor, &r.sessionManager, consent,
			r.stopSubagentsBeforeClose(sessionID, commit, cascadeOwned), settlement, retry, heldReservation)
	}
	if err != nil {
		return nil, err
	}
	if settlement.IsSuspendLike() && r.reviewHost.Events != nil {
		if notifyErr := r.reviewHost.NotifySessionSuspended(ctx, sessionID); notifyErr != nil {
			slog.Warn("failed to notify review host of suspend", "session_id", sessionID, "error", notifyErr)
		}
	}
	if deferred {
		return daemonLifecycleResultDeferredCleanup{}, nil
	}
	return daemonLifecycleResultDone{}, nil
}

// settleWithoutCheckpoint is the close of a session with nothing to archive.
// The reservation it was handed is held until the stop is done.
func (r *RuntimeState) settleWithoutCheckpoint(ctx context.Context, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor, commit *LifecycleControl, cascadeOwned bool, settlement controller.SuspendSettlement, heldReservation *controller.SuspendRelayReservation) (bool, error) {
	if heldReservation != nil {
		defer heldReservation.Close()
	}
	// No checkpoint can fail after the sub-agents stop.
	if err := r.stopSubagentsBeforeClose(sessionID, commit, cascadeOwned)(ctx); err != nil {
		return false, err
	}
	syncExclusion, err := r.sessionManager.HoldLiveSync(ctx, sessionID)
	if err != nil {
		return false, err
	}
	defer syncExclusion.Release()
	outcome, err := controllerArg.StopWithoutCheckpoint(ctx, sessionID, true, executor, settlement, syncExclusion)
	if err != nil {
		return false, err
	}
	for _, warning := range outcome.Warnings {
		slog.Warn("suspend without checkpoint warning", "session_id", sessionID, "warning", warning.English())
		r.pushSurfaceNoticeWords(sessionID, warning, &warning)
	}
	return outcome.Deferred, nil
}

func (r *RuntimeState) startDeferredCleanup(ctx context.Context, sessionID string) (lifecycleWatch, error) {
	result, err := r.startAutomaticLifecycle(ctx, sessionID, lifecycleKindCleanup,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return nil, err
			}
			syncExclusion, err := state.sessionManager.HoldLiveSync(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			defer syncExclusion.Release()
			executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
			if err := loaded.CleanupStoppedTargetResumable(ctx, sessionID, &executor, syncExclusion); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		return nil, err
	}
	callerResult := result.Clone()
	channel := result.Clone()
	state := r
	goLogged("deferred cleanup", func() {
		defer result.Close()
		defer channel.Close()
		// A failure is the lifecycle's to report: it logs it and tells the
		// conversation, unless it yielded to a handoff, whose replacement
		// owns the retained target.
		_, _ = runtimeStateWaitLifecycleResult(context.Background(), result)
		state.removeCompletedLifecycle(channel)
	})
	return callerResult, nil
}

const cleanupRetryDelay = 30 * time.Second

// cleanupRetry paces and reports the automatic cleanup attempts of one
// session. An attempt can fail before anything is saved, so the durable
// record's own timestamp does not always show when it was last tried.
type cleanupRetry struct {
	// tried is when the last attempt was selected or, once it ended, when it
	// ended.
	tried    time.Time
	failures core.FailureLog
}

// cleanupAttemptEnded restarts the retry delay at the end of an attempt. The
// attempt calls it while its lifecycle still counts as running, so no
// selection sees the attempt over with only its start time.
func (r *RuntimeState) cleanupAttemptEnded(retry *cleanupRetry) {
	withOwner(r, func(*runtimeStateOwner) struct{} {
		retry.tried = time.Now()
		return struct{}{}
	})
}

// Recovery is teardown only: never reconnect or reprovision a failed worker.
func (r *RuntimeState) resumeStartupCleanups(ctx, shutdown context.Context, immediately bool) {
	r.resumeMoveDestinationCleanups(ctx, immediately)
	attempts := withOwner(r, func(owner *runtimeStateOwner) map[string]*cleanupRetry {
		attempts := map[string]*cleanupRetry{}
		pending := make(map[string]*cleanupRetry, len(owner.startupCleanups))
		for id := range owner.indexes.startupCleanup.Keys() {
			retry := owner.startupCleanups[id]
			if retry == nil {
				retry = &cleanupRetry{}
			}
			pending[id] = retry
			session := owner.controller().State.Sessions.Index(id)
			if operation, ok := owner.lifecycle[session.ID]; ok && operation.isRunning() {
				continue
			}
			if !immediately {
				if time.Since(retry.tried) < cleanupRetryDelay {
					continue
				}
				// An unparseable time counts as old enough.
				if updated, err := time.Parse(time.RFC3339Nano, session.UpdatedAt); err == nil && time.Since(updated) < cleanupRetryDelay {
					continue
				}
			}
			retry.tried = time.Now()
			attempts[session.ID] = retry
		}
		owner.startupCleanups = pending
		return attempts
	})
	// The records are keyed, and a BTreeMap iterates by key.
	for _, sessionID := range slices.Sorted(maps.Keys(attempts)) {
		retry := attempts[sessionID]
		failures := &retry.failures
		windows := withOwner(r, func(owner *runtimeStateOwner) bool {
			session := owner.controller().State.Sessions.GetShared(sessionID)
			if session == nil {
				return false
			}
			if session.TargetRuntime != nil {
				return session.TargetRuntime.HostOS().IsWindows()
			}
			template, ok := owner.controller().Config.Targets[session.TargetTemplateID]
			return ok && template.HostOS().IsWindows()
		})
		if !windows {
			_ = r.startStartupCleanup(ctx, sessionID, retry)
			continue
		}
		attempt, refusal := r.sessionGate().TryStart(sessionID, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			continue
		}
		goLogged("prepare Windows startup cleanup", func() {
			defer attempt.Release()
			// Runs before the release above: a failed preparation is paced from its end.
			defer r.cleanupAttemptEnded(retry)
			err := afterStartupWindowsCleanupRecovery(ctx, shutdown, func(recoveryCtx context.Context) error {
				hosts, err := windowsCleanupHosts(recoveryCtx, sessionID)
				if err != nil {
					return err
				}
				executor := core.NewCancellableProcessExecutor(attempt.Cancellation()).WithCancellation(recoveryCtx)
				if err := prepareWindowsCleanupHostsReporting(recoveryCtx, hosts, executor, failures); err != nil {
					return err
				}
				if attempt.Cancelled() || recoveryCtx.Err() != nil || shutdown.Err() != nil {
					return context.Canceled
				}
				attempt.Release()
				return r.startStartupCleanup(recoveryCtx, sessionID, retry)
			})
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, core.ErrOperationCancelled) && !attempt.Cancelled() && shutdown.Err() == nil {
				slog.Log(ctx, failures.Level(err), "Windows startup cleanup preparation failed; retry in 30s", "session_id", sessionID, "error", err)
			}
		})
	}
}

// Both automatic cleanup and Retry launch already own the session lifecycle.
// Remote teardown runs without upgrade admission and can yield to shutdown.
func (r *RuntimeState) cleanupFailedStartup(ctx context.Context, loaded *controller.Controller, sessionID string, control LifecycleControl, failures *core.FailureLog) (err error) {
	executor := newDaemonStageReportingExecutor(control.executor(), r, sessionID)
	ctx, finish := core.CommandExecutorCancellationContext(ctx, &executor, "failed startup cleanup")
	defer finish(&err)
	return loaded.CleanupFailedStartupControlled(ctx, sessionID, &executor, failures)
}

func (r *RuntimeState) startStartupCleanup(ctx context.Context, sessionID string, retry *cleanupRetry) error {
	failures := &retry.failures
	// The controller warns on a changed cause and queues one notice per pending cleanup.
	var reported atomic.Bool
	result, err := r.startAutomaticLifecycle(ctx, sessionID, lifecycleKindStartupCleanup,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			defer state.cleanupAttemptEnded(retry)
			// The durable record remains until cleanup succeeds and is retried.
			// Nothing here may take upgrade admission: a command can hang, and
			// a handoff must not wait for it.
			archived, err := func() (_ bool, err error) {
				loaded, err := controller.ControllerLoad()
				if err != nil {
					return false, err
				}
				// The decision follows lifecycle admission, so a competing
				// close or destroy cannot settle this snapshot under us.
				if current := loaded.State.Sessions.GetShared(sessionID); current == nil || current.State != core.SessionStateStartupCleanup {
					return false, nil
				}
				if err := state.cleanupFailedStartup(ctx, &loaded, sessionID, control, failures); err != nil {
					reported.Store(errors.Is(err, core.ErrRetryScheduled))
					return false, err
				}
				current := loaded.State.Sessions.GetShared(sessionID)
				return current != nil && current.Archived, nil
			}()
			if err == nil && archived && state.reviewHost.Events != nil {
				if notifyErr := state.reviewHost.NotifySessionSuspended(ctx, sessionID); notifyErr != nil {
					slog.Warn("failed to notify review host of archived session", "session_id", sessionID, "error", notifyErr)
				}
			}
			return daemonLifecycleResultDone{}, core.RetryScheduled(err)
		})
	if err != nil {
		slog.Debug("startup cleanup admission deferred", "session_id", sessionID, "error", errorChainText(err))
		return err
	}
	state := r
	completed := result.Clone()
	goLogged("startup cleanup", func() {
		defer result.Close()
		defer completed.Close()
		if _, err := runtimeStateWaitLifecycleResult(context.Background(), result); err != nil && !reported.Load() {
			pending, checkErr := startupCleanupPending(sessionID)
			switch {
			case checkErr != nil:
				slog.Warn("could not check whether the failed startup cleanup remains pending", "session_id", sessionID, "error", errorChainText(err), "check_error", errorChainText(checkErr))
			case pending:
				slog.Log(context.Background(), failures.Level(err), "failed startup cleanup remains pending; retry in 30s", "session_id", sessionID, "error", errorChainText(err))
			}
		}
		state.removeCompletedLifecycle(completed)
	})
	return nil

}

// startupCleanupPending reports whether the durable session record still
// awaits startup cleanup. A lifecycle error after the durable outcome was
// saved (a controller reload failure, for example) does not schedule a retry.
func startupCleanupPending(sessionID string) (bool, error) {
	session, err := store.LoadSessionRecord(sessionID)
	if err != nil {
		return false, err
	}
	return session != nil && session.State == core.SessionStateStartupCleanup, nil
}

// retainedCleanupIsDue is whether a daemon may retry, unasked, the cleanup of
// a stopped session's retained target.
func retainedCleanupIsDue(loaded *controller.Controller, sessionID string) bool {
	return !sessionruntime.MoveOwnsSession(sessionID) && !loaded.DeferredCleanupFailureUnchanged(sessionID)
}

func (r *RuntimeState) resumeRetainedCleanups(ctx context.Context) {
	sessionIDs, err := blocking(ctx, func() ([]string, error) {
		config, err := core.ConfigLoad()
		if err != nil {
			return nil, core.RefusalPrecondition(err.Error()).Wrap(err)
		}
		snapshot, err := r.indexedState()
		if err != nil {
			return nil, err
		}
		loaded := controller.Controller{Config: config, State: snapshot.state}
		var ids []string
		for id := range snapshot.indexes.retainedCleanup.Keys() {
			if retainedCleanupIsDue(&loaded, id) {
				ids = append(ids, id)
			}
		}
		// A BTreeMap iterates by key.
		slices.Sort(ids)
		return ids, nil
	})
	if err != nil {
		slog.Warn("could not select retained cleanups at startup", "error", errorChainText(err))
		return
	}
	for _, sessionID := range sessionIDs {
		restarting := withOwner(r, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle[sessionID]
			return ok && (active.kind == lifecycleKindRestart || active.kind == lifecycleKindUpgradeContainer) && active.isRunning()
		})
		if restarting {
			continue
		}
		cleanup, err := r.startDeferredCleanup(ctx, sessionID)
		if err != nil {
			if !isUpgradeHandoffRefusal(err) {
				slog.Warn("could not resume deferred target cleanup", "session_id", sessionID, "error", errorChainText(err))
				r.pushNoticef(sessionID, "Could not resume container storage cleanup: %s", errorChainWords(err))
			}
			continue
		}
		cleanup.Close()
	}
}

func isIdleSuspendRefusal(err error) bool {
	_, ok := core.RefusalOf(err)
	return ok
}
