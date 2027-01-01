// Port of mj-controller/src/controller/worker_restart.rs.

// Replacing a session's worker process in place.
//
// Two things ask for this: a checkpoint whose ACP turn will not finish, and a
// session whose worker predates the controller now talking to it. Both stop
// the worker, install the binary this controller would provision, start it
// and reconnect, so the sequence lives here once and each caller supplies
// only what it tells the operator.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// How long a restarted worker has to recover its journal, bind `control.sock`
// and report a ready ACP session. Journal recovery over a long transcript
// runs before the socket exists, so this has to outlast it.
const workerRestartTimeout time.Duration = 300 * time.Second

// How long a quiet session's upgrade waits for its actor and its lease.
const upgradeLeaseTimeout time.Duration = 5 * time.Second

type workerSwap struct {
	heldSync  *core.ProjectMemorySyncGuard
	worker    *LifecycleWorker
	purpose   workerSwapPurpose
	interrupt bool
	// Only a top-level Restart owns the commit of its worker swap.
	grantCommit func() bool
	// accountHolds refuses the swap while the session's account is held. A
	// person's Restart passes them; recovery of a recorded Restart and a
	// suspend upgrade finish accepted work and pass none.
	accountHolds AccountHolds
}

// Check the account before cancellation because reading a login file can
// take time. Restart still has to win the commit race before the swap.
func (w workerSwap) checkHoldAndCancellation(executor core.CommandExecutor, profileID, cancelled string) error {
	held := w.accountHolds.Refusal(profileID)
	if executor.CancellationRequested() {
		return core.OperationCancelled(cancelled)
	}
	return held
}

type workerSwapPurpose int

const (
	workerSwapPurposeRestart workerSwapPurpose = iota
	workerSwapPurposeSuspendUpgrade
)

func (w workerSwapPurpose) actionPhrase() string {
	switch w {
	case workerSwapPurposeRestart:
		return "restart session worker"
	default:
		return "upgrade older worker before suspend"
	}
}

func (w workerSwapPurpose) swapAdmissionLabel() string {
	switch w {
	case workerSwapPurposeRestart:
		return "worker swap for restart"
	default:
		return "worker swap for suspend"
	}
}

func (w workerSwapPurpose) interruptCommandPrefix() string {
	switch w {
	case workerSwapPurposeRestart:
		return "worker-restart-interrupt"
	default:
		return "suspend-upgrade-interrupt"
	}
}

// busyRefusal is the refusal for a worker the swap found working: noLongerIdle
// is whether it was idle when the swap first looked.
func (w workerSwapPurpose) busyRefusal(sessionID string, noLongerIdle bool) core.Refusal {
	interrupt := core.MjCommand("interrupt-turn --session " + sessionID)
	switch {
	case w == workerSwapPurposeRestart && noLongerIdle:
		return core.RefusalPreconditionf("cannot restart session worker: worker is no longer idle; wait for active work to finish (or run `%s`) and retry `%s`", interrupt, core.MjCommand("restart --session "+sessionID))
	case w == workerSwapPurposeRestart:
		return core.RefusalPreconditionf("cannot restart session worker: worker is not idle; wait for active work to finish (or run `%s`) and retry `%s`", interrupt, core.MjCommand("restart --session "+sessionID))
	case noLongerIdle:
		return core.RefusalPreconditionf("cannot upgrade older worker before suspend: worker is no longer idle; wait for active work to finish (or run `%s`) and retry", interrupt)
	default:
		return core.RefusalPreconditionf("cannot upgrade older worker before suspend: worker is not idle; wait for active work to finish (or run `%s`) and retry", interrupt)
	}
}

func (w workerSwapPurpose) containerUpgradeRefusal() core.Refusal {
	if w == workerSwapPurposeRestart {
		return core.RefusalPreconditionf("cannot restart session worker: container upgrade owns target; wait for the container upgrade to finish and retry")
	}
	return core.RefusalPreconditionf("cannot upgrade older worker before suspend: container upgrade owns target; wait for the container upgrade to finish and retry")
}

func (w workerSwapPurpose) restartInProgressRefusal() core.Refusal {
	if w == workerSwapPurposeRestart {
		return core.RefusalPreconditionf("cannot restart session worker: another worker restart is already in progress; wait for it to finish and retry")
	}
	return core.RefusalPreconditionf("cannot upgrade older worker before suspend: another worker restart is already in progress; wait for it to finish and retry")
}

func (w workerSwapPurpose) drainingContext() string {
	return fmt.Sprintf("cannot %s while daemon is draining; wait for the daemon upgrade or restart to finish and retry", w.actionPhrase())
}

// The worker was stopped so it could be replaced, and no worker came back:
// the binary swap, start, connect, or ACP readiness after it failed. The
// session has no live worker until something restarts one.
type WorkerRestartLeftNoWorker struct{}

// Whether a failed operation left the session without a live worker.
//
// The marker is carried by the error, not by its text. Callers wrap
// restart errors in further context, and `anyhow`'s downcast walks those
// layers, so added context does not hide it.
// Rust: `WorkerRestartLeftNoWorker::marks`.
func WorkerRestartLeftNoWorkerMarks(errorArg error) bool {
	var marker *WorkerRestartLeftNoWorker
	return errors.As(errorArg, &marker)
}

// Rust: `Display::fmt`.
func (w *WorkerRestartLeftNoWorker) Error() string {
	return "the worker restart left the session without a live worker"
}

// workerRestartLeftNoWorkerContext is `error.context(WorkerRestartLeftNoWorker)`:
// the marker over the failure, which stays on the chain. Its text is the
// marker's, then the failure's, as a `{:#}` rendering of the chain reads.
type workerRestartLeftNoWorkerContext struct {
	source error
}

func (c *workerRestartLeftNoWorkerContext) Error() string {
	return (&WorkerRestartLeftNoWorker{}).Error() + ": " + c.source.Error()
}

func (c *workerRestartLeftNoWorkerContext) Unwrap() []error {
	return []error{&WorkerRestartLeftNoWorker{}, c.source}
}

// withWorkerRestartLeftNoWorker is Rust's `error.context(WorkerRestartLeftNoWorker)`.
func withWorkerRestartLeftNoWorker(errorArg error) error {
	return &workerRestartLeftNoWorkerContext{source: errorArg}
}

// After a restarted worker has answered once, only a dead transport proves
// the worker is gone again; any other failure leaves a live worker behind.
func markIfTransportDied(errorArg error) error {
	if sessionruntime.RelayTransportDeadMarks(errorArg) {
		return withWorkerRestartLeftNoWorker(errorArg)
	}
	return errorArg
}

// A worker that accepted the relay connection and then died while the
// harness started leaves only a closed pipe on the error. Ask the target why
// it exited, so the worker's own startup refusal leads the error chain. An
// error that already names the cause is left alone.
func enrichReadinessError(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot, sessionID string, errorArg error) error {
	var preparation sessiontypes.HarnessPreparationFailure
	var startup core.WorkerHarnessStartupFailure
	if executor.CancellationRequested() || errors.As(errorArg, &preparation) || errors.As(errorArg, &startup) {
		return errorArg
	}
	return workerstaging.WorkerProbeDiagnosis(executor, locator, workerRoot, sessionID, errorArg)
}

// Apply the same boot observation decision as reconnect recovery.
func workerRestartObservation(sessionID string, connection *sessionruntime.StandaloneSession, desiredBuild string) (core.WorkerRestartMachineEffect, error) {
	ready, failed := core.SnapshotReadiness(connection.OperationalState())
	phase, err := store.WorkerRestartPhaseOf(sessionID)
	if err != nil {
		return core.WorkerRestartMachineEffect{}, err
	}
	return core.WorkerRestartMachineStep(true, ready, failed, phase, desiredBuild, connection.Client.WorkerBuild()), nil
}

// Settle only a boot the same decision accepts on reconnect.
func ensureWorkerRestartReady(sessionID string, connection *sessionruntime.StandaloneSession, desiredBuild string) error {
	observation, err := workerRestartObservation(sessionID, connection, desiredBuild)
	if err != nil {
		return err
	}
	if observation != core.WorkerRestartMachineEffectActivateIntent {
		return errors.New("replacement worker did not report a ready session on the expected build")
	}
	return nil
}

// What one restart tells the operator at each step. The steps are identical;
// only the reason differs, and a diagnostic that named the wrong reason would
// send someone looking in the wrong place.
type workerRestartMessages struct {
	Stop          string
	Replace       string
	Start         string
	Connect       string
	ProjectMemory string
	NativeSession string
}

type installedWorkerRestart struct {
	Backend              *core.TargetsTargetLocator
	WorkerRoot           string
	Reconnect            *core.CommandSpec
	Launch               *core.WorkerLaunchConfig
	Prepared             bool
	DiscardQueuedPrompts *string
	Settings             []byte
	StagedAwsProfile     **string // Rust: Option<Option<&str>>; nil is the outer None.
	// SwapAdmission is the restart's only admission: the caller gave up
	// lifecycle admission for it. The restart releases it after the durable
	// launch and waits for readiness holding nothing, so it leaves the
	// restart intent for the caller to retire after EndResumableWork.
	SwapAdmission *core.UpgradeWork
	// An interrupting Move commits to checkpoint-only recovery only when
	// the replacement is admitted, before stopping the source.
	CheckpointSource *core.MoveOperation
	// Checkout recovery publishes this private replacement only after stop.
	Replacement *PreparedWorker
	// Refresh restages the profile once the stop and the replacement install
	// have succeeded, so a failed stop changes no file of the live worker and
	// hel is updated before its settings (#2185). It sets Launch, Settings and
	// StagedAwsProfile, which the restart then reads.
	Refresh  func(restart *installedWorkerRestart) error
	Messages *workerRestartMessages
}

// A wedged ACP turn is being killed so a checkpoint barrier can be admitted.
var restartForCheckpoint = workerRestartMessages{Stop: "stop wedged Mjolnir worker before retrying checkpoint", Replace: "replace Mjolnir worker binary before retrying checkpoint", Start: "start Mjolnir worker after interrupting a wedged ACP turn", Connect: "connect to Mjolnir worker after restarting it for checkpoint", ProjectMemory: "project memory will not be synchronized after checkpoint worker restart", NativeSession: "wait for ACP session after restarting the worker for checkpoint"}

// A quiet session is being moved onto the worker binary this controller
// would install.
var restartForUpgrade = workerRestartMessages{Stop: "stop the Mjolnir worker before installing the current binary", Replace: "install the current Mjolnir worker binary", Start: "start Mjolnir worker on the current binary", Connect: "connect to Mjolnir worker after upgrading its binary", ProjectMemory: "project memory will not be synchronized after the worker upgrade", NativeSession: "wait for ACP session after upgrading the worker"}

// What an upgrade attempt found. Nothing here is a failure: a worker that is
// already current and a session that started working again are both ordinary.
//
//sumtype:decl
type WorkerUpgradeOutcome interface{ isWorkerUpgradeOutcome() }

// The worker was replaced and the managed session now speaks to one
// running this build.
type WorkerUpgradeOutcomeUpgraded struct {
	Build string
}

// The worker already runs the binary this controller would install.
type WorkerUpgradeOutcomeAlreadyCurrent struct {
	Build string
}

// The session was working, or its live sync was running, when the upgrade
// reached it. A worker restart would have killed that work, so nothing was
// touched.
type WorkerUpgradeOutcomeDeferred struct{}

func (WorkerUpgradeOutcomeUpgraded) isWorkerUpgradeOutcome()       {}
func (WorkerUpgradeOutcomeAlreadyCurrent) isWorkerUpgradeOutcome() {}
func (WorkerUpgradeOutcomeDeferred) isWorkerUpgradeOutcome()       {}

// The build the session's worker runs now, or `None` when the attempt
// stood down without establishing one.
// Rust: `WorkerUpgradeOutcome::build`.
func WorkerUpgradeOutcomeBuild(self WorkerUpgradeOutcome) (string, bool) {
	switch outcome := self.(type) {
	case WorkerUpgradeOutcomeUpgraded:
		return outcome.Build, true
	case WorkerUpgradeOutcomeAlreadyCurrent:
		return outcome.Build, true
	default:
		return "", false
	}
}

// Whether a worker that reported `reported` in hello has the compatibility
// identity of the binary this controller would provision.
//
// A missing or different identity cannot establish compatibility.
func WorkerRunsInstalledBuild(reported *string, installed string) bool {
	return reported != nil && *reported == installed
}

// workerLaunchConfigsEqual is `serde_json::to_value(a)? == serde_json::to_value(b)?`.
func workerLaunchConfigsEqual(left *core.WorkerLaunchConfig, right *core.WorkerLaunchConfig) (bool, error) {
	var values [2]any
	for index, launch := range []*core.WorkerLaunchConfig{left, right} {
		encoded, err := json.Marshal(launch)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(encoded, &values[index]); err != nil {
			return false, err
		}
	}
	return reflect.DeepEqual(values[0], values[1]), nil
}

// workerLivenessIsDead is `output.status == 0 && stdout.trim() == "dead"`.
func workerLivenessIsDead(output core.CommandOutput) bool {
	return output.Status == 0 && strings.TrimSpace(string(output.Stdout)) == "dead"
}

// A reconstructed pathname cannot repair a process's unlinked cwd.
// Reuse the upgrade reservation before replacing only this parent.
func (c *Controller) restartWorkerAfterCheckoutRecovery(ctx context.Context, sessionID string, resume resumeRepair, prepared *PreparedWorker, executor core.CommandExecutor) (core.MaterializedSession, error) {
	if err := store.RequireNoStartingParkedMove(sessionID); err != nil {
		return core.MaterializedSession{}, err
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.MaterializedSession{}, fmt.Errorf("session %s is missing", sessionID)
	}
	harness := session.HarnessKind
	if err := core.VerifyLocator(&backend, sessionID); err != nil {
		return core.MaterializedSession{}, err
	}
	// The installed proxy can be obsolete. Promotion consumes the pin, so
	// only this first connection uses it.
	executable := launchfence.InstalledWorker(&backend, root)
	if prepared != nil && prepared.Candidate != nil {
		executable, err = prepared.Candidate.Executable()
		if err != nil {
			return core.MaterializedSession{}, err
		}
	}
	reconnect := launchfence.Command(&backend, executable, "proxy", "--root", root).
		WithPurpose("connect to Mjolnir worker").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting})
	clearID, err := resume.clearQueueID(sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	for {
		repaired, result, err := c.restartParentAfterCheckoutRecoveryAttempt(ctx, sessionID, resume, prepared, executor, &backend, root, &reconnect, harness, clearID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if repaired {
			return result, nil
		}
		if err := waitForCheckoutSwap(ctx, executor, func(waitCtx context.Context) error {
			return sleepWithContext(waitCtx, time.Second)
		}); err != nil {
			return core.MaterializedSession{}, err
		}
	}
}

// waitForCheckoutSwap runs a wait of the checkout repair under the lifecycle's
// own cancellation. A person's Cancel sets the executor's flag, not ctx, so the
// wait would otherwise outlast it and the repair could reserve the worker once
// a drain lapsed. The flag is read again after the wait for a Cancel that
// landed between two polls of the cancellation context.
func waitForCheckoutSwap(ctx context.Context, executor core.CommandExecutor, wait func(context.Context) error) (err error) {
	if executor.CancellationRequested() {
		return core.OperationCancelled("operation cancelled")
	}
	waitCtx, finish := core.CommandExecutorCancellationContext(ctx, executor, "resume checkout worker swap")
	defer finish(&err)
	if err := wait(waitCtx); err != nil {
		return err
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled("operation cancelled")
	}
	return nil
}

// One pass of the loop in `restart_worker_after_checkout_recovery`: connect,
// and either take the idle reservation into the repair or report why the
// parent is still waiting. It reports whether the repair ran. The connection
// and the swap admission are given up on every exit, as the loop body's
// scope ends in Rust.
func (c *Controller) restartParentAfterCheckoutRecoveryAttempt(ctx context.Context, sessionID string, resume resumeRepair, prepared *PreparedWorker, executor core.CommandExecutor, backend *core.TargetsTargetLocator, root string, reconnect *core.CommandSpec, harness core.HarnessKind, clearID string) (bool, core.MaterializedSession, error) {
	connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, reconnect, sessionID, executor, backend, root, workerRestartTimeout)
	if err != nil {
		return false, core.MaterializedSession{}, err
	}
	defer connection.Close()
	if resume.discardQueue {
		if _, err := connection.Submit(ctx, clearID, core.RelayCommandClearQueuedPrompts{}); err != nil {
			return false, core.MaterializedSession{}, err
		}
	}
	// Keep the idle reservation and swap admission through stop. The
	// recovery that follows may yield while staging the replacement.
	recoverReboundParent := func(swap *core.UpgradeWork) (bool, core.MaterializedSession, error) {
		if swap == nil {
			if err := executor.EndResumableWork("stop parent with deleted working directory"); err != nil {
				return false, core.MaterializedSession{}, err
			}
		}
		if err := c.finishWorkerRestartIntent(ctx, sessionID); err != nil {
			return false, core.MaterializedSession{}, err
		}
		if err := prepared.stopCheckoutParent(executor, root); err != nil {
			return false, core.MaterializedSession{}, err
		}
		swap.Release()
		result, err := c.recoverMissingParentData(ctx, sessionID, resume.withoutQueueClear(), executor, LifecycleWorker{Prepared: prepared})
		return true, result, err
	}
	// As in repairExistingEnvironment, only a worker known to have no
	// harness can be replaced without waiting for a native session.
	if resume.replacement != nil && connection.OperationalState().CheckpointOnly {
		return recoverReboundParent(nil)
	}
	if _, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, harness); err != nil {
		var failed sessiontypes.HarnessPreparationFailure
		if resume.replacement != nil && errors.As(err, &failed) {
			return recoverReboundParent(nil)
		}
		return false, core.MaterializedSession{}, err
	}
	// A drain that lapses without a handoff is not a reason to abandon the
	// repair: wait for it to lapse or for the gate to close. Holding nothing
	// while waiting lets the handoff close.
	var swap *core.UpgradeWork
	if err := waitForCheckoutSwap(ctx, executor, func(waitCtx context.Context) error {
		var err error
		swap, err = core.UpgradeGate().EnterAfterDrainingContext(waitCtx, "resume checkout worker swap")
		return err
	}); err != nil {
		if swap != nil {
			swap.Release()
		}
		return false, core.MaterializedSession{}, err
	}
	defer swap.Release()
	commandID, cursor, reserved, err := idleWorkspaceLeaseReserveConnectionForUpgrade(ctx, connection, harness, core.WorkerReplacementOther)
	if err != nil {
		return false, core.MaterializedSession{}, err
	}
	if reserved {
		verified, err := idleWorkspaceLeaseVerifyReservedConnection(ctx, connection, harness, core.WorkerReplacementOther, commandID, &cursor)
		if err != nil {
			return false, core.MaterializedSession{}, err
		}
		if verified {
			if executor.CancellationRequested() {
				return false, core.MaterializedSession{}, core.OperationCancelled("operation cancelled")
			}
			// The swap is this lifecycle's only admission from the
			// reservation until the replacement launches durably. Taking
			// lifecycle admission again here would wait for a drain that
			// cannot end while the swap is held.
			if resume.replacement != nil {
				return recoverReboundParent(swap)
			}
			if err := c.finishWorkerRestartIntent(ctx, sessionID); err != nil {
				return false, core.MaterializedSession{}, err
			}
			// Keep the reservation connection through replacement; the
			// launch owner releases swap admission after durable launch.
			result, err := c.repairExistingEnvironment(ctx, sessionID, retainedWorkerReserved{swap}, resume.withoutQueueClear(), executor, LifecycleWorker{Prepared: prepared}, nil)
			if err != nil {
				return false, core.MaterializedSession{}, err
			}
			return true, result, nil
		}
	}
	swap.Release()
	snapshot, err := connection.Sync(ctx)
	if err != nil {
		return false, core.MaterializedSession{}, err
	}
	operational := snapshot.Operational.Get()
	var activePrompt any = l10n.Msg("none")
	if operational.ActivePrompt != nil {
		activePrompt = operational.ActivePrompt.CommandID
	}
	executor.NotifyNotice(l10n.Msg("Checkout restored. Waiting to restart the parent: active prompt %s, queued prompts: %d, tools: %d, terminals: %d, shells: %d; accepted work and children are kept.",
		activePrompt, len(operational.QueuedPrompts), len(operational.ToolsInFlight),
		len(operational.ActiveAgentTerminals), len(operational.ActiveUserShells)))
	return false, core.MaterializedSession{}, nil
}

// Replace a session's worker with the binary this controller would
// install, when the session is quiet and its worker is incompatible.
//
// `reported_build` is the compatibility identity the worker gave the
// observer that asked for this. It only saves work: a match returns
// before anything is leased.
// The decision that matters is taken again under the lease, against a
// snapshot read from the worker itself, because a session can start
// working between an observation and this call.
func (c *Controller) UpgradeSessionWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, reportedBuild *string) (WorkerUpgradeOutcome, error) {
	return c.upgradeSessionWorker(ctx, admission, sessionID, executor, manager, reportedBuild, false)
}

// UpgradeSessionWorkerUnverified is UpgradeSessionWorker for a worker whose
// events failed the daemon's verification: the idle reservation is taken
// without syncing (the actor's bare connection holds ReserveIdle), because
// syncing is exactly what fails. Everything after the reservation is the
// ordinary swap. Only an older build is ever replaced this way.
func (c *Controller) UpgradeSessionWorkerUnverified(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, reportedBuild *string) (WorkerUpgradeOutcome, error) {
	return c.upgradeSessionWorker(ctx, admission, sessionID, executor, manager, reportedBuild, true)
}

func (c *Controller) upgradeSessionWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, reportedBuild *string, unverified bool) (WorkerUpgradeOutcome, error) {
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	plan, err := targets.ReconnectPlan(&backend, sessionID)
	if err != nil {
		return nil, err
	}
	if len(plan.Commands) == 0 {
		return nil, errors.New("reconnect plan is empty")
	}
	reconnect := plan.Commands[0]
	installed := core.WorkerBuildID()
	// Worker-binary maintenance has no authority over the container or
	// its storage, regardless of the image a new session would use.
	if WorkerRunsInstalledBuild(reportedBuild, installed) {
		return WorkerUpgradeOutcomeAlreadyCurrent{Build: installed}, nil
	}
	owned, err := store.ContainerUpgradeRecorded(sessionID)
	if err != nil {
		return nil, err
	}
	if owned {
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	prepared := c.prepareWorkerReplacement(sessionID, &backend, executor)
	defer prepared.Close()
	if prepared.Err != nil {
		return nil, prepared.Err
	}
	launch := prepared.Launch
	// Preparation shared the session with other background work. The swap
	// shares it with nothing: widen this admission, waiting for that work
	// to finish rather than cancelling it, unless a lifecycle operation or
	// a daemon handoff takes the session first. The wait is for a slot, so
	// it does not count against the upgrade's deadline.
	if attempt, ok := admission.Background(); ok && attempt.Work() == core.BackgroundWorkWorkerPreparation {
		refusal, err := func() (*core.RecoveryRefusal, error) {
			slotWait := executor.PauseDeadline()
			defer slotWait.End()
			return attempt.WidenForSwap(ctx)
		}()
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			slog.Debug("worker upgrade swap deferred", "session_id", sessionID, "holders", refusal.Holders)
			return WorkerUpgradeOutcomeDeferred{}, nil
		}
	}
	owner, err := store.WorkerPermitAcquire(ctx, sessionID, admission)
	if err != nil {
		return nil, err
	}
	defer owner.Release()
	ctx = owner.Scope(ctx)

	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.Target == nil {
		return nil, errors.New("worker upgrade has no target")
	}
	target := session.Target
	if err := owner.VerifyTarget(target); err != nil {
		return nil, err
	}
	owned, err = store.ContainerUpgradeRecorded(sessionID)
	if err != nil {
		return nil, err
	}
	if owned {
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	current, err := ControllerLoad()
	if err != nil {
		return nil, err
	}
	currentLaunch, err := current.currentWorkerLaunchConfig(sessionID, &backend)
	if err != nil {
		return nil, err
	}
	sameLaunch, err := workerLaunchConfigsEqual(&currentLaunch, launch)
	if err != nil {
		return nil, err
	}
	if !sameLaunch {
		// A Move can change the harness without changing its root.
		// Prepared inputs are discarded; the next attempt prepares
		// the launch chosen by the current durable session.
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	existing, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return nil, err
	}
	if core.WorkerRestartMachineAdmission(false, existing != nil) == core.WorkerRestartMachineEffectRefuse {
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	handle, err := manager.WaitForSession(ctx, sessionID, upgradeLeaseTimeout)
	if err != nil {
		return nil, err
	}
	// Nobody asked for this upgrade now, and a busy worker can still refuse
	// it. Cancelling the running sync on every attempt could keep a long one
	// from ever finishing, so let it end and try again.
	syncExclusion, free := manager.SessionGate.ProjectMemorySyncSlot(sessionID).TryExclusive()
	if !free {
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	defer syncExclusion.Release()
	harness := session.HarnessKind
	// Reserve handoff admission before taking the worker's atomic idle
	// reservation. A draining daemon must not take a worker connection.
	swapLabel := "worker swap"
	if unverified {
		swapLabel = "worker swap (unverified)"
	}
	swap, err := core.UpgradeActivityUnlessDraining(swapLabel)
	if err != nil {
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	defer swap.Release()
	var lease IdleWorkspaceLease
	var acquired bool
	if unverified {
		lease, acquired, err = IdleWorkspaceLeaseAcquireUnverified(ctx, admission, handle, harness)
	} else {
		lease, acquired, err = IdleWorkspaceLeaseAcquireForUpgrade(ctx, admission, handle, harness)
	}
	if err != nil {
		return nil, err
	}
	if !acquired {
		return WorkerUpgradeOutcomeDeferred{}, nil
	}
	// The lease is dropped on every exit that has not handed it to its
	// replacement connection.
	defer dropIdleWorkspaceLease(&lease)
	var reserved core.ManagedSessionSnapshot
	if lease.unverified {
		// The actor's bare connection already holds ReserveIdle, and there
		// is no projection to sync a barrier snapshot from. The harness
		// can still start its own turn while dispatch is frozen, so
		// revalidate the reservation against a fresh Status from that
		// connection, with the same check the synced path applies to its
		// snapshot. The build check below reads the hello build.
		status, err := lease.lease.ConnectionMut().Client.Status(ctx)
		if err != nil {
			return nil, err
		}
		valid, err := reservedBarrierValid(&status, lease.harness, lease.replacement, lease.commandID, &lease.readyCursor)
		if err != nil {
			return nil, err
		}
		if !valid {
			return WorkerUpgradeOutcomeDeferred{}, nil
		}
		reserved = core.ManagedSessionSnapshot{WorkerBuild: lease.lease.ConnectionMut().Client.WorkerBuild()}
	} else {
		var idle bool
		reserved, idle, err = lease.reservedSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		if !idle {
			return WorkerUpgradeOutcomeDeferred{}, nil
		}
	}
	// Relay recovery may run beside preparation and restart the
	// worker onto this build; replacing it again would only reload
	// its native session.
	if WorkerRunsInstalledBuild(reserved.WorkerBuild, installed) {
		return WorkerUpgradeOutcomeAlreadyCurrent{Build: installed}, nil
	}
	// The accepted swap records its target before touching a process. Once
	// detached startup succeeds, the next daemon can resume observation.
	if err := owner.BeginRestart(ctx, session.Target, installed); err != nil {
		return nil, err
	}
	operationID := owner.BootID()
	preStop := func() error {
		if err := prepared.installReplacement(owner, executor); err != nil {
			return err
		}
		return store.AdvanceWorkerRestart(ctx, sessionID, operationID, store.WorkerRestartPhaseSwapping)
	}()
	switch effect := core.WorkerRestartMachinePreStop(preStop == nil); {
	case effect == core.WorkerRestartMachineEffectStopWorker && preStop == nil:
	case effect == core.WorkerRestartMachineEffectRetireIntent && preStop != nil:
		if cleanup := store.FinishWorkerRestart(ctx, sessionID, operationID); cleanup != nil {
			slog.Warn("could not clear worker restart intent after pre-stop failure", "session_id", sessionID, "cleanup", cleanup.Error())
		}
		return nil, preStop
	default:
		panic("pre-stop decision disagrees with preparation")
	}
	if err := workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, &backend, sessionID, workerRoot); err != nil {
		return nil, fmt.Errorf("%s: %w", restartForUpgrade.Stop, err)
	}
	slog.Debug("worker restart confirmed old process tree stopped", "session_id", sessionID, "worker_root", workerRoot)
	settings, err := workerstaging.EncodeWorkerLaunchSettings(launch)
	if err != nil {
		return nil, err
	}
	if err := workerstaging.StartWorkerDurably(ctx, owner, target, executor, &backend, workerRoot, &c.Config.Github, settings); err != nil {
		return nil, withWorkerRestartLeftNoWorker(fmt.Errorf("%s: %w", restartForUpgrade.Start, err))
	}
	// The process now owns boot/journal recovery. Waiting for its socket
	// is resumable, and must not hold daemon replacement for minutes.
	swap.Release()
	connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &reconnect, sessionID, executor, &backend, workerRoot, workerRestartTimeout)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", restartForUpgrade.Connect, err)
	}
	// The replacement connection is closed on every exit that has not handed
	// it to the lease.
	handedOn := false
	defer func() {
		if !handedOn {
			connection.Close()
		}
	}()
	if !WorkerRunsInstalledBuild(connection.Client.WorkerBuild(), installed) {
		return nil, errors.New("replacement worker reported an unexpected build")
	}
	if connection.OperationalState().CheckpointOnly != (launch.RunMode == core.WorkerRunModeCheckpointOnly) {
		return nil, errors.New("replacement worker reported an unexpected execution mode")
	}
	connection.SetProjectMemoryTarget(c.projectMemoryTargetAfterRestart(sessionID, "project memory will not be synchronized after worker upgrade"))
	opened, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, harness)
	if err != nil {
		return nil, enrichReadinessError(executor, &backend, workerRoot, sessionID, err)
	}
	if err := ensureWorkerRestartReady(sessionID, connection, installed); err != nil {
		return nil, err
	}
	receipt, err := connection.ParkedMoveReceipt(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := store.AdoptReplacementNativeSession(ctx, sessionID, opened); err != nil {
		return nil, err
	}
	if err := c.activateWorkerRestart(ctx, sessionID, operationID, connection.OperationalState(), receipt); err != nil {
		return nil, err
	}
	handedOn = true
	lease.finishReplacement(*connection)
	return WorkerUpgradeOutcomeUpgraded{Build: installed}, nil
}

// Publish the ready boot before handing the replacement connection back.
// A failed replacement only retires its intent and leaves the old pins intact.
func (c *Controller) activateWorkerRestart(ctx context.Context, sessionID, operationID string, operational *core.RelayOperationalState, receipt *store.ParkedMoveReceipt) error {
	aws, err := store.ActivateWorkerRestart(ctx, sessionID, operationID, operational, receipt)
	if err != nil {
		return err
	}
	aws.Apply(c.State.Sessions.IndexMut(sessionID))
	return nil
}

func (p *PreparedWorker) matchesLaunch(backend core.TargetsTargetLocator, launch *core.WorkerLaunchConfig) (bool, error) {
	if p == nil || p.Launch == nil || !reflect.DeepEqual(p.Backend, backend) {
		return false, nil
	}
	return workerLaunchConfigsEqual(launch, p.Launch)
}

// Prepare the harness and pin the replacement while the old worker is available.
// The launch configuration comes back with a later failure too, so the caller
// can tell whether the failure still applies. It is nil if it could not be read.
func (c *Controller) prepareWorkerReplacement(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) *PreparedWorker {
	p := &PreparedWorker{Backend: *backend}
	launch, err := c.currentWorkerLaunchConfig(sessionID, backend)
	if err != nil {
		p.Err = err
		return p
	}
	p.Launch = &launch
	worker, err := workerstaging.WorkerInstallForTarget(backend, executor)
	if err != nil {
		p.Err = fmt.Errorf("resolve the worker this controller would install: %w", err)
		return p
	}
	if p.Err = c.prepareReplacementLaunch(sessionID, p, worker, executor); p.Err != nil {
		return p
	}
	p.Candidate, err = workerstaging.StageWorkerBinaryForUpgrade(executor, backend, sessionID, worker)
	if err != nil {
		p.Err = fmt.Errorf("stage the current worker while the old worker remains available: %w", err)
		return p
	}
	// A profile refresh after the stop seeds project memory from the store
	// entry the candidate just published, so nothing more is prepared here.
	if c.windowsMemorySeedNeeded(sessionID, backend) {
		p.Seed = p.Candidate.WindowsStoreRunner()
	}
	return p
}

func (c *Controller) prepareReplacementLaunch(sessionID string, p *PreparedWorker, worker workerstaging.WorkerInstall, executor core.CommandExecutor) error {
	if session := c.State.Sessions.GetShared(sessionID); session != nil && session.BuildCache != nil {
		var err error
		p.cache, err = workerlaunch.PrepareBuildCacheShim(session, &p.Backend, p.Launch, executor)
		if err != nil {
			return fmt.Errorf("prepare shared machine cache configuration before worker upgrade: %w", err)
		}
	}
	if err := workerstaging.PrepareManagedHarnessForUpgrade(executor, &p.Backend, sessionID, worker, p.Launch); err != nil {
		return fmt.Errorf("prepare the current managed harness before replacing the worker: %w", err)
	}
	return nil
}

// Both replacement routes hold the idle reservation and have recorded the
// restart intent. Only now can the live worker's launchers change.
func (p *PreparedWorker) installReplacement(owner *store.WorkerPermit, executor core.CommandExecutor) error {
	if p.Candidate != nil {
		if err := p.Candidate.InstallWithExecutor(owner, executor); err != nil {
			return fmt.Errorf("install the prepared worker under its idle reservation: %w", err)
		}
	}
	p.cache.Publish(executor)
	return nil
}

// projectMemoryTargetAfterRestart is where the restarted worker's project
// memory is synchronized. A session whose target cannot be resolved goes
// without, and the log says `message`.
func (c *Controller) projectMemoryTargetAfterRestart(sessionID string, message string) *sessiontypes.ProjectMemorySyncTarget {
	target, present, err := c.ProjectMemorySyncTarget(sessionID)
	if err != nil {
		slog.Warn("project memory target unavailable after restart", "detail", message, "session_id", sessionID, "error", err.Error())
		return nil
	}
	if !present {
		return nil
	}
	return &target
}

// Upgrade an older worker in place before an OriginDelta suspend instead
// of falling back to version-2 capture. Unlike `upgrade_session_worker`,
// Explicit closes may interrupt a turn; automatic closes defer if busy.
func (c *Controller) upgradeSessionWorkerForSuspend(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, heldSync *core.ProjectMemorySyncGuard, interrupt bool, onAccepted func()) func(ctx context.Context) error {
	return c.replaceSessionWorkerFor(ctx, admission, sessionID, executor, manager, workerSwap{
		purpose:   workerSwapPurposeSuspendUpgrade,
		worker:    CheckpointWorker(ctx, sessionID),
		heldSync:  heldSync,
		interrupt: interrupt,
	}, onAccepted)
}

// syncHeldAdmissionLabel names the lifecycle admission a worker replacement
// takes back once it holds the session's sync slot.
const syncHeldAdmissionLabel = "replace worker after live sync"

// replaceSessionWorkerFor builds the replacement; nothing runs until the
// returned function is called, under the caller's worker permit. Rust builds
// the boxed future here because embedding it in checkpoint capture exhausted
// the daemon's debug thread stack during suspend.
func (c *Controller) replaceSessionWorkerFor(_ context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, swapOptions workerSwap, onAccepted func()) func(ctx context.Context) error {
	purpose, interrupt := swapOptions.purpose, swapOptions.interrupt
	return func(ctx context.Context) (result error) {
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return err
		}
		if len(plan.Commands) == 0 {
			return errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		installed := core.WorkerBuildID()
		owned, err := store.ContainerUpgradeRecorded(sessionID)
		if err != nil {
			return err
		}
		if owned {
			return purpose.containerUpgradeRefusal()
		}
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return err
		}
		session := c.State.Sessions.GetShared(sessionID)
		if session == nil || session.Target == nil {
			return errors.New("worker upgrade has no target")
		}
		target := session.Target
		if err := owner.VerifyTarget(target); err != nil {
			return err
		}
		existing, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return err
		}
		if core.WorkerRestartMachineAdmission(false, existing != nil) == core.WorkerRestartMachineEffectRefuse {
			return purpose.restartInProgressRefusal()
		}

		const cancelled = "cancelled before the worker was replaced"
		if executor.CancellationRequested() {
			return core.OperationCancelled(cancelled)
		}
		// Preparation preceded foreground admission. Check both the placement
		// and launch settings before interrupting a turn or taking a barrier.
		worker := swapOptions.worker
		var prepared *PreparedWorker
		if worker != nil {
			prepared = worker.Prepared
		}
		if purpose == workerSwapPurposeSuspendUpgrade && prepared != nil && prepared.Err != nil && prepared.Launch == nil {
			// A failed settlement still owns the accepted close. Returning a
			// request here would repeat a failed or cancelled preparation.
			return prepared.Err
		}
		current, err := c.currentWorkerLaunchConfig(sessionID, &backend)
		if err != nil {
			return err
		}
		matches, err := prepared.matchesLaunch(backend, &current)
		if err != nil {
			return err
		}
		if !matches {
			if worker != nil && worker.Request != nil {
				return worker.Request
			}
			// Restart fallback only stops missing or unreachable targets.
			// It has no live replacement request if the target reappears.
			if prepared == nil || prepared.Launch == nil {
				return errors.New("no replacement prepared for the live worker")
			}
			return errors.New("worker placement or launch settings changed during preparation")
		}
		if prepared.Err != nil {
			return prepared.Err
		}
		launch := &current

		handle, err := manager.WaitForSession(ctx, sessionID, upgradeLeaseTimeout)
		if err != nil {
			return err
		}
		if swapOptions.heldSync == nil {
			// How long the cancelled sync takes to end is not known here, and a
			// daemon handoff must not wait for it. This swap has changed nothing
			// yet, so a handoff that closes meanwhile refuses it as it does during
			// preparation.
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			syncExclusion, holdErr := holdLiveSyncForWorkerStop(ctx, executor, manager, sessionID)
			defer syncExclusion.Release()
			if err := executor.EndResumableWork(syncHeldAdmissionLabel); err != nil {
				return err
			}
			if holdErr != nil {
				return holdErr
			}
		}
		// The slot can become free just as the user cancels, and the wait then
		// succeeds. Stop here before interrupting or waiting for swap admission.
		if executor.CancellationRequested() {
			return core.OperationCancelled(cancelled)
		}
		// Interrupt any running turn before attempting the atomic idle lease.
		if interrupt {
			if err := interruptRunningTurn(ctx, admission, handle, executor, swapOptions, session.LastProfile); err != nil {
				return err
			}
		}

		harness := session.HarnessKind
		var swap *core.UpgradeWork
		// readmit takes lifecycle admission back after the swap, once. A
		// Restart keeps its admission during the swap and has nothing to take.
		readmit := func() error { return nil }
		if purpose == workerSwapPurposeSuspendUpgrade {
			swap, err = takeSuspendWorkerSwap(executor, purpose.swapAdmissionLabel())
			if err != nil {
				return err
			}
			readmitted := false
			readmit = func() error {
				if readmitted {
					return nil
				}
				readmitted = true
				return executor.EndResumableWork("finish worker upgrade for suspend")
			}
			// The caller continues the suspend under lifecycle admission.
			// Registered before the swap's release, so it runs after it.
			defer func() {
				if err := readmit(); err != nil {
					result = err
				}
			}()
		} else {
			swap, err = core.UpgradeActivityUnlessDraining(purpose.swapAdmissionLabel())
			if err != nil {
				return fmt.Errorf("%s: %w", purpose.drainingContext(), err)
			}
		}
		defer swap.Release()
		// The reservation and its verification wait under the executor's
		// cancellation, so a person's cancel ends them.
		var lease IdleWorkspaceLease
		var acquired, idle bool
		err = func() (err error) {
			reserve, finish := core.CommandExecutorCancellationContext(ctx, executor, "reserve the idle worker")
			defer finish(&err)
			if lease, acquired, err = idleWorkspaceLeaseAcquireForReplacement(reserve, admission, handle, harness, core.WorkerReplacementOther); err != nil || !acquired {
				return err
			}
			idle, err = lease.verifyForUpgrade(reserve)
			return err
		}()
		// The lease is dropped on every exit that has not handed it to its
		// replacement connection.
		if acquired {
			defer dropIdleWorkspaceLease(&lease)
		}
		if err != nil {
			return err
		}
		if !idle {
			if !interrupt {
				deferred := CheckpointDeferredHarnessBusy()
				return &deferred
			}
			return purpose.busyRefusal(sessionID, acquired)
		}
		if err := swapOptions.checkHoldAndCancellation(executor, session.LastProfile, cancelled); err != nil {
			return err
		}
		// A cancel can win before the executor sees its flag. Commit Restart
		// before recording the intent. Suspend commits later, during close.
		if purpose == workerSwapPurposeRestart && !swapOptions.grantCommit() {
			return core.OperationCancelled(cancelled)
		}
		if err := owner.BeginRestart(ctx, session.Target, installed); err != nil {
			return err
		}
		operationID := owner.BootID()
		onAccepted()
		preStop := func() error {
			if err := prepared.installReplacement(owner, executor); err != nil {
				return err
			}
			worker.installed()
			return store.AdvanceWorkerRestart(ctx, sessionID, operationID, store.WorkerRestartPhaseSwapping)
		}()
		switch effect := core.WorkerRestartMachinePreStop(preStop == nil); {
		case effect == core.WorkerRestartMachineEffectRetireIntent && preStop != nil:
			if cleanup := store.FinishWorkerRestart(ctx, sessionID, operationID); cleanup != nil {
				slog.Warn("could not clear worker restart intent after pre-stop failure", "session_id", sessionID, "cleanup", cleanup.Error())
			}
			return preStop
		case effect == core.WorkerRestartMachineEffectStopWorker && preStop == nil:
		default:
			panic("pre-stop decision disagrees with preparation")
		}
		if err := workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, &backend, sessionID, workerRoot); err != nil {
			return withWorkerRestartLeftNoWorker(fmt.Errorf("%s: %w", restartForUpgrade.Stop, err))
		}
		slog.Info("suspend worker upgrade confirmed old process tree stopped", "session_id", sessionID, "worker_root", workerRoot)
		settings, err := workerstaging.EncodeWorkerLaunchSettings(launch)
		if err != nil {
			return err
		}
		if err := workerstaging.StartWorkerDurably(ctx, owner, target, executor, &backend, workerRoot, &c.Config.Github, settings); err != nil {
			return withWorkerRestartLeftNoWorker(fmt.Errorf("%s: %w", restartForUpgrade.Start, err))
		}
		// The process now owns boot/journal recovery. Waiting for its socket
		// is resumable, and must not hold daemon replacement for minutes.
		swap.Release()

		connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &reconnect, sessionID, executor, &backend, workerRoot, workerRestartTimeout)
		if err != nil {
			return withWorkerRestartLeftNoWorker(fmt.Errorf("%s: %w", restartForUpgrade.Connect, err))
		}
		// The replacement connection is closed on every exit that has not
		// handed it to the lease.
		handedOn := false
		defer func() {
			if !handedOn {
				connection.Close()
			}
		}()
		if !WorkerRunsInstalledBuild(connection.Client.WorkerBuild(), installed) {
			return withWorkerRestartLeftNoWorker(errors.New("replacement worker reported an unexpected build"))
		}
		if connection.OperationalState().CheckpointOnly != (launch.RunMode == core.WorkerRunModeCheckpointOnly) {
			return withWorkerRestartLeftNoWorker(errors.New("replacement worker reported an unexpected execution mode"))
		}
		connection.SetProjectMemoryTarget(c.projectMemoryTargetAfterRestart(sessionID, "project memory will not be synchronized after worker upgrade"))
		opened, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, harness)
		if err != nil {
			return enrichReadinessError(executor, &backend, workerRoot, sessionID, withWorkerRestartLeftNoWorker(err))
		}
		if err := ensureWorkerRestartReady(sessionID, connection, installed); err != nil {
			return withWorkerRestartLeftNoWorker(err)
		}
		receipt, err := connection.ParkedMoveReceipt(ctx, sessionID)
		if err != nil {
			return err
		}
		// Readiness waited without admission. Publish the replacement under
		// it: if the handoff closed meanwhile, the restart intent stays and
		// the next daemon settles it.
		if err := readmit(); err != nil {
			return err
		}
		if err := store.AdoptReplacementNativeSession(ctx, sessionID, opened); err != nil {
			return err
		}
		if err := c.activateWorkerRestart(ctx, sessionID, operationID, connection.OperationalState(), receipt); err != nil {
			return err
		}
		handedOn = true
		lease.finishReplacement(*connection)
		return nil
	}
}

// takeSuspendWorkerSwap gives up the suspend's lifecycle admission and takes
// the worker swap in its place, so the swap is the lifecycle's only
// admission. Under it, a control command that stages its worker finds no
// admission to yield and never waits for a drain that waits for the swap. A
// draining or closed gate refuses the swap; the suspend then waits without
// admission until the drain lapses, or the gate closes and the next daemon
// resumes the suspend from its durable intent. The caller refills lifecycle
// admission with EndResumableWork after releasing the swap.
func takeSuspendWorkerSwap(executor core.CommandExecutor, label string) (*core.UpgradeWork, error) {
	for {
		if err := executor.BeginResumableWork(); err != nil {
			return nil, err
		}
		swap, err := core.UpgradeActivityUnlessDraining(label)
		if err == nil {
			return swap, nil
		}
		// The gate refuses only while draining or once closed.
		if err := executor.EndResumableWork(label); err != nil {
			return nil, err
		}
	}
}

// interruptRunningTurn asks a running turn to stop and waits up to five
// seconds for it to settle, so the atomic idle lease that follows can be
// taken. It leases the connection for that and gives it back.
func interruptRunningTurn(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, executor core.CommandExecutor, swap workerSwap, profileID string) error {
	wait, finish := core.CommandExecutorCancellationContext(ctx, executor, "interrupt the running turn")
	lease, err := handle.LeaseConnection(wait, admission)
	if err != nil {
		finish(&err)
		return err
	}
	// A lease that is not handed back is dropped, with its connection.
	defer lease.Close()
	snapshot, err := lease.ConnectionMut().Sync(wait)
	finish(&err)
	if err != nil {
		return err
	}
	if snapshot.Operational.Get().Execution == core.RelayExecutionStateRunning {
		commandID, err := core.NewCommandID(swap.purpose.interruptCommandPrefix())
		if err != nil {
			return err
		}
		// Submission cannot be undone, so this is the last place a cancel or
		// an account hold can stop it.
		if err := swap.checkHoldAndCancellation(executor, profileID, "cancelled before the running turn was interrupted"); err != nil {
			lease.Release()
			return err
		}
		if _, err := lease.ConnectionMut().Submit(ctx, commandID, core.RelayCommandCancelTurn{}); err != nil {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snapshot, err := lease.ConnectionMut().Sync(ctx)
			if err != nil {
				return err
			}
			if snapshot.Operational.Get().Execution != core.RelayExecutionStateRunning {
				break
			}
			if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
				return err
			}
		}
	}
	lease.Release()
	return nil
}

// RefuseRestartOfState refuses a session whose state does not admit replacing
// its worker, and says what to do instead. A new container upgrade asks it too.
// Call it under the session's admission, so a suspend that finished while the
// request waited is seen.
func RefuseRestartOfState(session *core.SessionRecord) error {
	if session == nil || session.State.AdmitsRestart() {
		return nil
	}
	hold, err := store.SessionRecoveryHold(session.ID)
	if err != nil {
		return err
	}
	if refusal, ok := hold.Refusal(session.ID, nil); ok {
		return refusal
	}
	failedLaunch, err := store.ReadFailedLaunchRecord(session.ID)
	if err != nil {
		return err
	}
	owner, err := store.SessionEnvironmentOwner(session.ID)
	if err != nil {
		return err
	}
	return core.RestartRefusal(session.ID, session.State, failedLaunch != nil, session.HasResumeSource(owner))
}

// Replace the worker in its existing environment and retain its journal. A
// Restart whose account is held (accountHolds) is refused before it interrupts
// the turn or replaces the worker; recovery of a recorded Restart passes none.
func (c *Controller) RestartSessionWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, interrupt bool, grantCommit func() bool, onAccepted func(), worker LifecycleWorker, accountHolds AccountHolds) error {
	_, err := store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (struct{}, error) {
		if err := RefuseRestartOfState(c.State.Sessions.GetShared(sessionID)); err != nil {
			return struct{}{}, err
		}
		replace := c.replaceSessionWorkerFor(ctx, admission, sessionID, executor, manager, workerSwap{
			purpose:      workerSwapPurposeRestart,
			worker:       &worker,
			interrupt:    interrupt,
			accountHolds: accountHolds,
			grantCommit:  grantCommit,
		}, onAccepted)
		return struct{}{}, replace(ctx)
	})
	return err
}

// Only wait for a boot on this source. A parked Move owns its own receipt
// and the settings it may need to restore.
func (c *Controller) pendingSourceBoot(id string) (bool, error) {
	pending, err := store.LoadWorkerRestart(id)
	if err != nil || pending == nil {
		return false, err
	}
	session := c.State.Sessions.GetShared(id)
	if session == nil || !executeTargetsEqual(session.Target, pending.Target) {
		return false, nil
	}
	if err := store.RequireNoStartingParkedMove(id); err != nil {
		return false, err
	}
	return true, nil
}

// connectPendingWorker runs inside the caller's resumable interval. Journal
// recovery precedes the socket. A dead boot still needs the launch fence at
// replacement, and a live one may answer before its harness is ready.
func (c *Controller) connectPendingWorker(ctx context.Context, id string, executor core.CommandExecutor, backend *core.TargetsTargetLocator, root string, reconnect *core.CommandSpec) (bool, error) {
	if _, err := store.Require(ctx, id); err != nil {
		return false, err
	}
	dead := func() (bool, error) {
		output, err := workerstaging.ProbeWorkerLiveness(executor, backend, id, root)
		return workerLivenessIsDead(output), err
	}
	if gone, err := dead(); err != nil || gone {
		return false, err
	}
	connection, err := sessionruntime.ConnectStartedWorkerStatusWithTimeout(ctx, reconnect, id, executor, backend, root, workerRestartTimeout)
	if err == nil {
		return true, connection.Detach(ctx)
	}
	if gone, probeErr := dead(); probeErr == nil && gone {
		return false, nil
	}
	return false, fmt.Errorf("wait for the worker that is still booting: %w", err)
}

// An actor may have attached during journal replay. Reserve the relay before
// checking: even opening a standalone session updates the durable projection.
// An actor takes its own reservation in LeaseConnection. Otherwise keep ours
// until the standalone connection is closed.
func reservePendingWorkerRelay(ctx context.Context, admission *core.SessionAdmission, id string, manager *sessionruntime.SessionManagerControl) (*core.RelayLeaseAdmission, *sessionruntime.ManagedSessionHandle, error) {
	reservation, err := admission.Lease(ctx, id)
	if err != nil || manager == nil {
		return reservation, nil, err
	}
	handle, err := manager.FindSession(ctx, id)
	if err != nil || handle != nil {
		reservation.Release()
		return nil, handle, err
	}
	return reservation, nil, nil
}

func (c *Controller) settlePendingCheckpointBoot(ctx context.Context, admission *core.SessionAdmission, id string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, backend *core.TargetsTargetLocator, root string, reconnect *core.CommandSpec) (*core.ManagedSessionSnapshot, error) {
	if pending, err := c.pendingSourceBoot(id); err != nil || !pending {
		return nil, err
	}
	var snapshot *core.ManagedSessionSnapshot
	err := suspendResumableWork(executor, "settle the pending worker boot", func() error {
		ready, err := c.connectPendingWorker(ctx, id, executor, backend, root, reconnect)
		if err != nil || !ready {
			return err
		}
		if admission == nil {
			owner, err := store.Require(ctx, id)
			if err != nil {
				return err
			}
			held := owner.Admission()
			admission = &held
		}
		reservation, handle, err := reservePendingWorkerRelay(ctx, admission, id, manager)
		if err != nil {
			return err
		}
		if handle != nil {
			lease, err := handle.LeaseConnection(ctx, admission)
			if err != nil {
				if !sessionruntime.RelayTransportDeadMarks(err) {
					return err
				}
				// The actor still owns the projection. A direct Status and
				// hello build suffice to settle the boot without touching it.
				snapshot, err = probeMoveWorkerStatus(ctx, reconnect, id)
				return err
			}
			defer lease.Close()
			observed, err := lease.ConnectionMut().Sync(ctx)
			if err != nil {
				return err
			}
			lease.Release()
			snapshot = &observed
			return nil
		}
		defer reservation.Release()
		connection, err := sessionruntime.ConnectCommand(ctx, reconnect, id)
		if err != nil {
			return err
		}
		defer connection.Close()
		observed := connection.Snapshot()
		snapshot = &observed
		return nil
	})
	if err != nil || snapshot == nil {
		return nil, err
	}
	return snapshot, c.observePendingWorker(ctx, id, *snapshot)
}

// The permit spans the observation and its publication, including waits
// outside daemon admission. Recheck the placement before adopting anything.
func (c *Controller) observePendingWorker(ctx context.Context, id string, snapshot core.ManagedSessionSnapshot) error {
	owner, err := store.Require(ctx, id)
	if err != nil {
		return err
	}
	return c.settleWorkerRestart(owner, snapshot, nil)
}

// Recovery can observe a retired boot as well as a ready replacement.
// Publish only the selection accepted by the restart state machine.
func (c *Controller) settleWorkerRestart(owner *store.WorkerPermit, snapshot core.ManagedSessionSnapshot, receipt *store.ParkedMoveReceipt) error {
	id := owner.SessionID()
	session := c.State.Sessions.GetShared(id)
	if session == nil {
		return errors.New("session disappeared while observing worker restart")
	}
	if err := owner.VerifyTarget(session.Target); err != nil {
		return err
	}
	activation, err := store.ObserveWorkerRestartOutcome(owner, session.Target, &snapshot, receipt)
	if activation != nil {
		activation.Apply(c.State.Sessions.IndexMut(id))
	}
	return err
}

// The reservation proves the target is running. Use the private executable
// to stop this boot so an old control interface cannot trigger a transfer.
func (p *PreparedWorker) stopCheckoutParent(executor core.CommandExecutor, root string) error {
	if p == nil || p.Candidate == nil {
		return errors.New("missing prepared checkout worker")
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled("operation cancelled")
	}
	executable, err := p.Candidate.Executable()
	if err != nil {
		return err
	}
	command := launchfence.Command(&p.Backend, executable, "stop", "--root", root).WithPurpose("stop Mjolnir worker daemon")
	_, err = targets.ExecuteChecked(executor, command)
	return err
}

// Stop the worker, install the binary this controller would provision,
// start it and reconnect to the session it recovers.
func (c *Controller) restartWorkerWithInstalledBinary(ctx context.Context, sessionID string, executor core.CommandExecutor, restart installedWorkerRestart) (sessionruntime.StandaloneSession, error) {
	// The swap admission goes with this restart on every exit, as dropping
	// `restart` gives it up in Rust.
	defer restart.SwapAdmission.Release()
	return store.Run(ctx, sessionID, "restart worker with installed binary", executor, func(ctx context.Context) (sessionruntime.StandaloneSession, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		var target core.TargetLocator
		if session := c.State.Sessions.GetShared(sessionID); session != nil {
			target = session.Target
		}
		if target == nil {
			return sessionruntime.StandaloneSession{}, errors.New("session has no recorded target; cannot start its worker")
		}
		if err := owner.VerifyTarget(target); err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		pending, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		if pending != nil {
			if err := workerstaging.SettleDeadWorkerForRepair(ctx, owner, target, executor, restart.Backend, restart.WorkerRoot); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
		}
		if restart.DiscardQueuedPrompts == nil {
			if err := owner.BeginRestart(ctx, target, ""); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
			if move := restart.CheckpointSource; move != nil {
				if err := store.SwapMoveSourceForCheckpoint(ctx, sessionID, owner.BootID(), move); err != nil {
					return sessionruntime.StandaloneSession{}, err
				}
				executor.NotifyNotice(l10n.Msg("Recovering source data without starting its old harness"))
			} else if err := store.AdvanceWorkerRestart(ctx, sessionID, owner.BootID(), store.WorkerRestartPhaseSwapping); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
		}
		// A failed stop may leave the old worker alive, so it stays outside the
		// marker the start below applies: only steps after a successful stop
		// can leave the session with no worker at all.
		if restart.Replacement != nil {
			err = restart.Replacement.stopCheckoutParent(executor, restart.WorkerRoot)
		} else {
			err = workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, restart.Backend, sessionID, restart.WorkerRoot)
		}
		if err != nil {
			return sessionruntime.StandaloneSession{}, fmt.Errorf("%s: %w", restart.Messages.Stop, err)
		}
		return c.startInstalledWorker(ctx, sessionID, executor, restart)
	})
}

// The part of a restart after its stop: install the binary unless it is
// `prepared`, start the worker on the existing worker root, connect with
// the long restart timeout, and wait until its harness has loaded its
// native session. A worker may already be executing durable work when
// its native session becomes ready.
func (c *Controller) startInstalledWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, restart installedWorkerRestart) (sessionruntime.StandaloneSession, error) {
	// The swap admission goes with this restart on every exit, as dropping
	// `restart` gives it up in Rust; the success path gives it up earlier.
	defer restart.SwapAdmission.Release()
	return store.Run(ctx, sessionID, "start installed worker", executor, func(ctx context.Context) (sessionruntime.StandaloneSession, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		var target core.TargetLocator
		if session := c.State.Sessions.GetShared(sessionID); session != nil {
			target = session.Target
		}
		if target == nil {
			return sessionruntime.StandaloneSession{}, errors.New("session has no recorded target; cannot start its worker")
		}
		if target != nil {
			if err := owner.VerifyTarget(target); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
			intent, err := store.LoadWorkerRestart(sessionID)
			if err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
			if intent != nil {
				// The checkpoint-only fallback may retry after a proved dead
				// boot. Never stop or overwrite a still-live replacement.
				phase, err := store.WorkerRestartPhaseOf(sessionID)
				if err != nil {
					return sessionruntime.StandaloneSession{}, err
				}
				if core.WorkerRestartMachineLaunch(phase, intent.OperationID == owner.BootID(), true) == core.WorkerRestartMachineEffectProbeDeadAndSettle {
					if err := workerstaging.SettleDeadWorkerForRepair(ctx, owner, target, executor, restart.Backend, restart.WorkerRoot); err != nil {
						return sessionruntime.StandaloneSession{}, err
					}
				}
			}
		}
		admitStart := func() error {
			if target == nil {
				return nil
			}
			pending, err := store.LoadWorkerRestart(sessionID)
			if err != nil {
				return err
			}
			if pending != nil {
				return nil
			}
			if err := owner.BeginRestart(ctx, target, ""); err != nil {
				return err
			}
			return store.AdvanceWorkerRestart(ctx, sessionID, owner.BootID(), store.WorkerRestartPhaseSwapping)
		}
		if restart.DiscardQueuedPrompts == nil {
			if err := admitStart(); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
		}
		// Everything up to the first successful connection either fails with no
		// worker running or cannot tell: the marker covers all of it.
		if err := func() error {
			if restart.Replacement != nil {
				if err := restart.Replacement.installReplacement(owner, executor); err != nil {
					return err
				}
				if restart.Refresh != nil {
					if err := restart.Refresh(&restart); err != nil {
						return err
					}
				}
			} else if !restart.Prepared {
				worker := CheckpointWorker(ctx, sessionID)
				prepared := worker != nil && worker.Prepared != nil && worker.Prepared.Err == nil
				if prepared && reflect.DeepEqual(worker.Prepared.Backend, *restart.Backend) {
					if pin := worker.Prepared.Candidate; pin != nil {
						if err := pin.InstallWithExecutor(owner, executor); err != nil {
							return fmt.Errorf("%s: %w", restart.Messages.Replace, err)
						}
						worker.installed()
					}
				} else {
					if prepared {
						slog.Warn("checkpoint worker placement changed after preparation; installing under worker permit", "session_id", sessionID)
					}
					worker, err := workerstaging.WorkerInstallForTarget(restart.Backend, executor)
					if err != nil {
						return err
					}
					if err := workerstaging.ReplaceInstalledWorkerBinary(ctx, executor, restart.Backend, sessionID, worker); err != nil {
						return fmt.Errorf("%s: %w", restart.Messages.Replace, err)
					}
				}
				if restart.Launch != nil {
					if err := c.prepareLaunchConfig(ctx, sessionID, restart.Backend, restart.Launch, executor); err != nil {
						return err
					}
				}
			}
			if restart.DiscardQueuedPrompts != nil {
				var command core.CommandSpec
				arguments := []string{"discard-queued-prompts", "--root", restart.WorkerRoot, "--session-id", sessionID, "--command-id", *restart.DiscardQueuedPrompts}
				if ssh := workerstaging.WindowsHost(restart.Backend); ssh != nil {
					command = targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, targets.WindowsWorkerBinary(restart.WorkerRoot), arguments).WithPurpose("discard queued prompts before repaired worker startup")
				} else {
					argv := append([]string{restart.WorkerRoot + "/hel", "worker"}, arguments...)
					var err error
					command, err = core.CommandOnLocator(core.SshTrafficClassControl, restart.Backend, sessionID, argv, "discard queued prompts before repaired worker startup")
					if err != nil {
						return err
					}
				}

				if _, err := targets.ExecuteChecked(executor, command); err != nil {
					return err
				}
				// Recovery may launch any recorded boot intent. Establish
				// queue disposition before making that restart possible.
				if err := admitStart(); err != nil {
					return err
				}
			}
			if restart.Settings == nil && restart.Launch != nil {
				var err error
				restart.Settings, err = workerstaging.EncodeWorkerLaunchSettings(restart.Launch)
				if err != nil {
					return err
				}
			}
			started := workerstaging.StartWorkerDurablyWithAwsProfile(ctx, owner, target, executor, restart.Backend, restart.WorkerRoot, &c.Config.Github, restart.StagedAwsProfile, restart.Settings)
			if started != nil {
				return fmt.Errorf("%s: %w", restart.Messages.Start, started)
			}
			return nil
		}(); err != nil {
			return sessionruntime.StandaloneSession{}, withWorkerRestartLeftNoWorker(err)
		}
		swapped := restart.SwapAdmission != nil
		if swapped && executor.HoldsUpgradeAdmission() {
			// Boot/journal recovery is durable and resumable. Match the
			// upgrade path: readiness cannot hold daemon handoff.
			if err := executor.BeginResumableWork(); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
		}
		restart.SwapAdmission.Release()
		connection, err := c.observeStartedWorker(ctx, sessionID, executor, installedWorkerRestart{
			Backend:              restart.Backend,
			WorkerRoot:           restart.WorkerRoot,
			Reconnect:            restart.Reconnect,
			Launch:               restart.Launch,
			StagedAwsProfile:     restart.StagedAwsProfile,
			Prepared:             restart.Prepared,
			Messages:             restart.Messages,
			DiscardQueuedPrompts: nil,
			SwapAdmission:        nil,
		})
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		// A restart that took a swap waited holding no admission; its caller
		// retires the intent once admitted again. A staged AWS profile is
		// published, with the intent, by the caller.
		if !swapped && restart.StagedAwsProfile == nil {
			receipt, err := connection.ParkedMoveReceipt(ctx, sessionID)
			if err == nil {
				err = c.settleWorkerRestart(owner, connection.Snapshot(), receipt)
			}
			if err != nil {
				connection.Close()
				return sessionruntime.StandaloneSession{}, err
			}
		}
		return connection, nil
	})
}

// Observe a detached launch without requiring accepted work to finish.
// The durable intent lets another daemon continue this observation. It
// writes nothing: callers may wait here without admission, so the one that
// holds admission afterwards retires the restart intent.
func (c *Controller) observeStartedWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, restart installedWorkerRestart) (sessionruntime.StandaloneSession, error) {
	// The swap admission goes with this restart on every exit, as dropping
	// the rest of `restart` gives it up in Rust.
	defer restart.SwapAdmission.Release()
	if _, err := store.Require(ctx, sessionID); err != nil {
		return sessionruntime.StandaloneSession{}, err
	}
	session := c.State.Sessions.GetShared(sessionID)
	harness := core.HarnessKindCodex
	if session != nil {
		harness = session.HarnessKind
	} else if restart.Launch != nil {
		harness = restart.Launch.Harness
	}
	// Journal recovery runs before control.sock exists and can take minutes.
	connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, restart.Reconnect, sessionID, executor, restart.Backend, restart.WorkerRoot, workerRestartTimeout)
	if err != nil {
		failure := withWorkerRestartLeftNoWorker(fmt.Errorf("%s: %w", restart.Messages.Connect, err))
		return sessionruntime.StandaloneSession{}, workerstaging.WorkerProbeDiagnosis(executor, restart.Backend, restart.WorkerRoot, sessionID, failure)
	}
	// The connection is closed on every exit that does not return it.
	returned := false
	defer func() {
		if !returned {
			connection.Close()
		}
	}()
	connection.SetProjectMemoryTarget(c.projectMemoryTargetAfterRestart(sessionID, restart.Messages.ProjectMemory))
	readiness := func() error {
		if restart.DiscardQueuedPrompts != nil {
			if _, err := connection.Submit(ctx, *restart.DiscardQueuedPrompts, core.RelayCommandClearQueuedPrompts{}); err != nil {
				return err
			}
		}
		snapshot, err := connection.Sync(ctx)
		if err != nil {
			return err
		}
		checkpointOnly := snapshot.Operational.Get().CheckpointOnly
		if restart.Launch != nil {
			if checkpointOnly != (restart.Launch.RunMode == core.WorkerRunModeCheckpointOnly) {
				return errors.New("restarted worker did not enter the requested execution mode")
			}
		}
		if !checkpointOnly {
			if _, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, harness); err != nil {
				return fmt.Errorf("%s: %w", restart.Messages.NativeSession, err)
			}
		}
		return nil
	}()
	if readiness != nil {
		readiness = markIfTransportDied(readiness)
		readiness = enrichReadinessError(executor, restart.Backend, restart.WorkerRoot, sessionID, readiness)
		// The caller owns this failure: a resume repair replaces the worker, and
		// a wake settles its own launch. A failure nobody handles is recorded by
		// the session actor.
		return sessionruntime.StandaloneSession{}, readiness
	}
	if restart.StagedAwsProfile == nil && session != nil && session.Target != nil {
		desiredBuild := ""
		intent, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		if intent != nil {
			desiredBuild = intent.DesiredBuild
		}
		outcome, err := workerRestartObservation(sessionID, connection, desiredBuild)
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		if outcome != core.WorkerRestartMachineEffectActivateIntent && outcome != core.WorkerRestartMachineEffectRetireIntent {
			return sessionruntime.StandaloneSession{}, errors.New("restarted worker did not finish preparation")
		}
	}
	returned = true
	return *connection, nil
}
