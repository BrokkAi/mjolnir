// Port of mj-session-runtime/src/session_manager/recovery.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// WorkerConnectNeedsRestart reports whether a relay failure means the
// transport to the worker is gone, so restarting that worker is the only
// recovery left.
//
// Every failure that proves it is marked with RelayTransportDead where it is
// produced, and this decision unwraps for that marker (errors.As). Message
// text is never read: a reworded diagnostic must not be able to disable
// auto-restart.
func WorkerConnectNeedsRestart(err error) bool {
	return RelayTransportDeadMarks(err)
}

func WorkerConnectAllowsLiveRestart(err error) bool {
	return RelayTransportDeadMarksFailedHandshake(err)
}

// WorkerRecoveryOutcomeKind names how a worker recovery attempt ended.
type WorkerRecoveryOutcomeKind int

const (
	WorkerRecoveryOutcomeKindAlive WorkerRecoveryOutcomeKind = iota
	WorkerRecoveryOutcomeKindStarting
	WorkerRecoveryOutcomeKindTargetMissing
	WorkerRecoveryOutcomeKindSuppressed
	WorkerRecoveryOutcomeKindAdmissionRefused
	WorkerRecoveryOutcomeKindWorkspaceMissing
	WorkerRecoveryOutcomeKindStorageFull
	// WorkerRecoveryOutcomeKindMoveOwnsBoot: Move recovery settles the pending
	// start of a parked session's Move. Nothing was changed.
	WorkerRecoveryOutcomeKindMoveOwnsBoot
	// Recovery committed Error for a failed harness start or a missing
	// container during a parked Move. The actor no longer owns recovery.
	WorkerRecoveryOutcomeKindHarnessStartupFailed
	WorkerRecoveryOutcomeKindOfferPark
	WorkerRecoveryOutcomeKindRestartedDead
	WorkerRecoveryOutcomeKindRestartedUnresponsive
	// WorkerRecoveryOutcomeKindRestartDeferred: the worker is dead (or alive
	// but not serving handshakes, when that allows a restart), but the caller
	// did not allow a restart yet. Its exit evidence was read as for a
	// restart, so a marked startup failure or a full disk is not delayed.
	WorkerRecoveryOutcomeKindRestartDeferred
	// WorkerRecoveryOutcomeKindRedispatchedPending: the launch recovery had
	// dispatched was never accepted and its worker is not running, so the
	// same launch was started again. It counts as a restart.
	WorkerRecoveryOutcomeKindRedispatchedPending
)

// unresponsiveWorkerCause is the ExitCause of a worker that was alive but not
// serving handshakes.
var unresponsiveWorkerCause = l10n.Msg("the relay worker stopped serving handshakes")

// pendingLaunchCause is the ExitCause of a launch the worker never accepted.
var pendingLaunchCause = l10n.Msg("the relay worker had not accepted its launch")

// DeadWorkerPark returns a park to attempt after recovery releases its
// admission, or nil to continue launching the replacement. The park answers
// whether the next recovery must launch it after all.
type DeadWorkerPark func(context.Context, string, core.TargetLocator, core.CommandExecutor) func(context.Context) (refused bool)

// WorkerRecoveryOutcome is how a worker recovery attempt ended.
type WorkerRecoveryOutcome struct {
	Kind WorkerRecoveryOutcomeKind
	park func(context.Context) bool
	// AdmissionRefused pairs the refusal with the work to retry.
	AdmissionRefused *recoveryWait
	// ObservedRevision identifies the placement checked under the worker
	// permit for a missing target or workspace.
	ObservedRevision string
	// TargetMissing says what happened to the target of the TargetMissing kind.
	TargetMissing string
	// WorkspaceMissing is the missing directory of the WorkspaceMissing kind.
	WorkspaceMissing string
	workspaceFailure string // worker diagnostic for the daemon log only
	// Host is the host of the StorageFull kind. The target's disk is full.
	// Nothing was restarted: a restart writes to the target, and a worker
	// started there would stop again at once.
	Host string
	// Problem is the sentence of the StorageFull kind.
	Problem string
	// ExitCause is why the RestartedDead, RestartedUnresponsive and
	// RestartDeferred kinds needed a restart, worded for a client: for a dead
	// launch the cause its exit record gives (zero when it left none).
	ExitCause l10n.Message
}

// deadWorkerExit reads the dead launch's exit record before restarting would
// replace it; nil when the launch left none (or none that is its own). A
// full-disk exit updates the storage owner; the caller ends recovery on the
// record's marked ACP startup failure and reports its cause.
func deadWorkerExit(plan *sessiontypes.WorkerRecoveryPlan, sessionID *string, executor core.CommandExecutor) (*workerstaging.WorkerExitRecord, error) {

	exitRecord := plan.ExitRecord
	if exitRecord == nil && !plan.ReadExitFromRoot && plan.WindowsProbeLocator == nil {

		return nil, nil
	}
	paths := plan.Storage
	host := paths.Host

	locator, root := &plan.LaunchLocator, plan.LaunchRoot
	if plan.WindowsProbeLocator != nil {
		locator, root = plan.WindowsProbeLocator, plan.WindowsProbeRoot
	}
	rootLayout, err := workerstaging.SettledWorkerRootLayout(executor, locator, root, "")
	if err != nil {
		return nil, fmt.Errorf("read worker evidence layout: %w", err)
	}
	layout := workerstaging.WorkerEvidenceLayout(rootLayout.RequireLaunchID)
	var data []byte
	if plan.WindowsProbeLocator != nil {
		var output core.CommandOutput
		output, err = workerstaging.RunWindowsWorkerProbeWithLayout(executor, plan.WindowsProbeLocator, plan.WindowsProbeRoot, "exit", rootLayout, true)
		data = output.Stdout
	} else if plan.ReadExitFromRoot {
		reader := workerstaging.WorkerExitRecordReadOf(&plan.LaunchLocator, plan.LaunchRoot, rootLayout)
		data, err = reader.Read(executor)
	} else if exitRecord.LocalRoot != "" {
		data, err = targets.LocalWorkerRecord(exitRecord.LocalRoot, layout.ExitFile)
	} else {
		data, err = exitRecord.Read(executor)
	}

	if err != nil {
		return nil, fmt.Errorf("read the dead worker's exit record on %s: %w", host, err)
	}
	record, err := workerstaging.ReadWorkerExitRecord(data)
	if err != nil {
		slog.Warn("dead worker left an unreadable exit record; continuing without its exit diagnostic",
			"host", host, "root", paths.WorkerRoot, "error", err.Error())
		return nil, nil
	}
	if record == nil {
		return nil, nil
	}
	if !layout.RequireLaunchID {
		observeDeadWorkerNoSpace(record, host, paths)
		return record, nil
	}
	if sessionID == nil {
		return nil, nil
	}
	expected, err := workerstaging.ExpectedWorkerLaunchID(executor, locator, root, *sessionID)
	if err != nil {
		return nil, fmt.Errorf("identify the dead worker's launch: %w", err)
	}
	if expected == "" || record.LaunchID != expected {
		return nil, nil
	}
	observeDeadWorkerNoSpace(record, host, paths)
	return record, nil
}

// observeDeadWorkerNoSpace tells the storage owner about a full-disk exit.
func observeDeadWorkerNoSpace(record *workerstaging.WorkerExitRecord, host string, paths core.SessionStoragePaths) {
	if record.ReportsNoSpace() {
		// The record does not say which filesystem refused the write: the
		// journal is in the worker root, but the harness also writes the
		// workspace, its profile home and `/tmp`, which can be other mounts.
		// Hold each of them until a later measurement says which has room.
		at, hasTimestamp := record.Timestamp()
		if !hasTimestamp {
			at = uint64(max(time.Now().Unix(), 0))
		}
		targets.ObserveNoSpaceOn(host, paths.Connection, paths.All(), "the worker stopped: "+record.ClientCause(), at)
	}
}

// restartStorageProblem is the host and sentence while a filesystem a restart
// of plan's worker writes to is full. Recovery and the actor's storage wait
// both ask this.
func restartStorageProblem(plan *sessiontypes.WorkerRecoveryPlan) (host string, problem string, ok bool) {
	return targets.WorkerRestartProblem(&plan.Storage)
}

func storageForbidsRestart(plan *sessiontypes.WorkerRecoveryPlan) (WorkerRecoveryOutcome, bool) {
	host, problem, ok := restartStorageProblem(plan)
	if !ok {
		return WorkerRecoveryOutcome{}, false
	}
	return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindStorageFull, Host: host, Problem: problem}, true
}

func RefreshWorkerBinaryIfStale(executor core.CommandExecutor, refresh sessiontypes.WorkerBinaryRefresh) error {
	switch refresh := refresh.(type) {
	case nil:
		return nil
	case sessiontypes.WorkerBinaryRefreshPrepared:
		plan := refresh.Plan
		if err := core.VerifyWorkerBuild(plan.Source); err != nil {
			return err
		}
		expected, err := core.WorkerExecutableDigest(plan.Source)
		if err != nil {
			return err
		}
		if targets.InstalledDigestMatches(executor, &plan.InstalledDigest, expected) {
			return nil
		}
		if _, err := plan.Replace.Execute(executor); err != nil {
			return fmt.Errorf("replace stale relay worker binary: %w", err)
		}
		return nil
	case sessiontypes.WorkerBinaryRefreshDeferred:
		// Pick the binary for the target's architecture and copy only
		// if it differs. Runs here in the recovery task, never on the UI path.
		deferred := refresh.Refresh
		return workerstaging.RefreshTargetWorkerBinaryIfStale(executor, &deferred)
	}
	return fmt.Errorf("unknown worker binary refresh %T", refresh)
}

// allowRecoveryWithoutSession is Rust's `cfg!(test)` in
// recover_worker_admitted: only this package's own tests recover a worker
// that has no session.
var allowRecoveryWithoutSession bool

var errRecoveryWorkerNeedsPreparation = errors.New("recovery worker needs preparation")

// Only a control script that could not run (status 78) requests this pin.
// Keep the target from the probe, since recovery can rebuild the Move plan.
type recoveryControlNeeded struct {
	locator   core.TargetsTargetLocator
	sessionID string
}

func (*recoveryControlNeeded) Error() string { return "recovery control worker needs preparation" }

type recoveryControl struct {
	workerstaging.ControlWorker
	ctx context.Context
	pin *workerstaging.PreparedWorkerBinary
}

func (r recoveryControl) StageControlWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, root string) error {
	owner, err := store.Require(r.ctx, sessionID)
	if err != nil {
		return err
	}
	if r.pin == nil {
		return &recoveryControlNeeded{*locator, sessionID}
	}
	return r.pin.InstallControl(owner, executor, locator, root)
}

type windowsRecoveryBinaryState uint8

const (
	windowsRecoveryBinaryNotPrepared windowsRecoveryBinaryState = iota
	windowsRecoveryBinaryCurrent
	windowsRecoveryBinaryPinned
)

// RecoverWorkerForSession probes the session's worker and restarts it when it
// needs one. With allowRestart false it reads the same evidence but returns
// RestartDeferred instead of launching a replacement.
func RecoverWorkerForSession(ctx context.Context, gate *core.RecoveryGate, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive, allowRestart bool, sessionID *string, offer DeadWorkerPark, missingTarget MissingTargetHandler) (WorkerRecoveryOutcome, error) {
	return recoverWithPark(ctx, gate, plan, restartUnresponsive, allowRestart, sessionID, func(executor core.CancellableProcessExecutor) core.CommandExecutor { return executor }, offer, missingTarget)
}

type recoveryWait struct {
	kind    core.BackgroundWork
	refusal *core.RecoveryRefusal
}

func tryRecovery(gate *core.RecoveryGate, id string, kind core.BackgroundWork) (*core.RecoveryAttempt, *recoveryWait) {
	attempt, refusal := gate.TryStart(id, kind)
	if refusal != nil {
		return nil, &recoveryWait{kind: kind, refusal: refusal}
	}
	return attempt, nil
}

// eligibleRecoverySession returns nil when the admitted work no longer
// owns this target. A Move or Destroy can finish between recovery passes.
func eligibleRecoverySession(id string, target core.TargetLocator) (*core.SessionRecord, error) {
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		return nil, fmt.Errorf("read durable session before worker recovery: %w", err)
	}
	if session == nil || !SessionTargetIsPollable(session) || !reflect.DeepEqual(session.Target, target) || MoveOwnsSession(id) {
		return nil, nil
	}
	// A committed container upgrade owns the container and the worker it
	// starts. One that has not committed has touched neither, so this
	// worker's exit is recovery's, and the commit waits for this session.
	replacing, err := store.ContainerReplacementCommitted(id)
	if err != nil || replacing {
		return nil, err
	}
	return session, nil
}

func recoverWorkerForSession(ctx context.Context, gate *core.RecoveryGate, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, wrap func(core.CancellableProcessExecutor) core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	return recoverWithPark(ctx, gate, plan, restartUnresponsive, true, sessionID, wrap, nil, nil)
}

func recoverWithPark(ctx context.Context, gate *core.RecoveryGate, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive, allowRestart bool, sessionID *string, wrap func(core.CancellableProcessExecutor) core.CommandExecutor, offer DeadWorkerPark, missingTarget MissingTargetHandler) (WorkerRecoveryOutcome, error) {
	if !allowRecoveryWithoutSession && sessionID == nil {
		return WorkerRecoveryOutcome{}, errors.New("worker recovery requires a session identity")
	}
	// Publication may transfer a large executable. Prepare it before taking
	// recovery admission or the session's worker permit. Cancellation stops
	// this preparation when the recovery caller goes away.
	return relayBlocking(ctx, "worker recovery task failed", func() (WorkerRecoveryOutcome, error) {
		var staged, control *workerstaging.PreparedWorkerBinary
		state := windowsRecoveryBinaryNotPrepared
		windowsLocator := plan.WindowsProbeLocator
		localWindows := false
		if windowsLocator == nil {
			if refresh, ok := plan.BinaryRefresh.(sessiontypes.WorkerBinaryRefreshDeferred); ok {
				if target, ok := targets.WindowsTargetOf(&refresh.Refresh.Locator); ok && target.Local() {
					windowsLocator = &refresh.Refresh.Locator
					localWindows = true
				}
			}
		}
		defer func() {
			if staged != nil {
				staged.Close()
			}
			if control != nil {
				control.Close()
			}
		}()
		prepare := func(executor core.CommandExecutor, checkStorage bool, probe *recoveryControlNeeded) (WorkerRecoveryOutcome, bool, error) {
			if checkStorage {
				if full, forbidden := storageForbidsRestart(&plan); forbidden {
					return full, true, nil
				}
			}
			var attempt *core.RecoveryAttempt
			if sessionID != nil {
				kind := core.BackgroundWorkWorkerPreparation
				if probe != nil {
					kind = core.BackgroundWorkRelayPreparation
				}
				var wait *recoveryWait
				attempt, wait = tryRecovery(gate, *sessionID, kind)
				if wait != nil {
					return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAdmissionRefused, AdmissionRefused: wait}, true, nil
				}
				defer attempt.Release()
				session, err := eligibleRecoverySession(*sessionID, plan.SourceTarget)
				if err != nil {
					return WorkerRecoveryOutcome{}, false, err
				}
				if session == nil {
					return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, true, nil
				}
				stop := context.AfterFunc(ctx, func() { attempt.Cancellation().Store(true) })
				defer stop()
				executor = wrap(core.NewCancellableProcessExecutor(attempt.Cancellation()))
			}
			if probe != nil {
				// Even a matching digest does not prove hel can run. Keep
				// this pin separate from any later restart of a dead worker.
				worker, err := workerstaging.WorkerInstallForTarget(&probe.locator, executor)
				if err == nil {
					control, err = workerstaging.StageWorkerBinaryForUpgrade(executor, &probe.locator, probe.sessionID, worker)
				}
				return WorkerRecoveryOutcome{}, false, err
			}
			if staged != nil {
				staged.Close()
				staged = nil
			}
			state = windowsRecoveryBinaryNotPrepared
			if windowsLocator == nil {
				if refresh, ok := plan.BinaryRefresh.(sessiontypes.WorkerBinaryRefreshDeferred); ok {
					var err error
					staged, err = workerstaging.PrepareRecoveryWorkerBinary(executor, &refresh.Refresh)
					if err == nil {
						state = windowsRecoveryBinaryCurrent
						if staged != nil {
							state = windowsRecoveryBinaryPinned
						}
					}
					return WorkerRecoveryOutcome{}, false, err
				}
				return WorkerRecoveryOutcome{}, false, nil
			}
			source, err := workerstaging.WindowsRecoveryWorkerSource(windowsLocator, executor)
			if err == nil && !localWindows {
				err = workerstaging.EnsureWindowsRecoverySource(executor, windowsLocator, source)
			}
			if err == nil {
				if refresh, ok := plan.BinaryRefresh.(sessiontypes.WorkerBinaryRefreshDeferred); ok {
					staged, err = workerstaging.PrepareRecoveryWorkerBinaryWithSource(executor, &refresh.Refresh, source)
					if err == nil {
						if staged == nil {
							state = windowsRecoveryBinaryCurrent
						} else {
							state = windowsRecoveryBinaryPinned
						}
					}
				}
			}
			return WorkerRecoveryOutcome{}, false, err
		}
		var preparationError error
		if windowsLocator != nil && !localWindows {
			cancelled := new(atomic.Bool)
			stop := context.AfterFunc(ctx, func() { cancelled.Store(true) })
			executor := wrap(core.NewCancellableProcessExecutor(cancelled))
			probeExecutor := wrap(core.NewCancellableProcessExecutor(cancelled).WithDeadline(workerRestartTimeout))
			// An already-running or starting worker needs no evidence build.
			// Ask its frozen control before considering a potentially large upload.
			output, err := workerstaging.ProbeWorkerLiveness(probeExecutor, windowsLocator, "", plan.WindowsProbeRoot)
			probeFailed := err != nil
			// A deferred restart launches nothing, so it stages no binary.
			// If reading the dead worker's exit needs the host helper, the
			// read reports ErrWindowsWorkerNeedsPreparation and the loop
			// below prepares once and reads again.
			if probeFailed || (allowRestart && strings.TrimSpace(core.LossyUTF8(output.Stdout)) == "dead") {
				var outcome WorkerRecoveryOutcome
				var blocked bool
				outcome, blocked, err = prepare(executor, true, nil)
				if blocked {
					if outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
						stop()
						return outcome, nil
					}
					err = nil
				}
			}
			stop()
			if cancelled := ctx.Err(); cancelled != nil {
				return WorkerRecoveryOutcome{}, cancelled
			}
			if err != nil {
				if probeFailed {
					err = fmt.Errorf("%w %w", workerstaging.ErrWindowsWorkerLivenessUnknown, err)
				}
				preparationError = fmt.Errorf("prepare Windows recovery worker: %w", err)
			}
		}
		retriedPreparation, retriedControl := false, false
		for {
			var finish func()
			outcome, err := func() (WorkerRecoveryOutcome, error) {
				var attempt *core.RecoveryAttempt
				if sessionID != nil {
					started, wait := tryRecovery(gate, *sessionID, core.BackgroundWorkRelayRecovery)
					if wait != nil {
						slog.Debug("relay recovery deferred", "session_id", *sessionID, "holders", wait.refusal.Holders)
						return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAdmissionRefused, AdmissionRefused: wait}, nil
					}
					attempt = started
				}
				work := context.WithValue(context.WithoutCancel(ctx), legacyRecoveryContextKey{}, ctx)
				cancelled := new(atomic.Bool)
				var admission *core.SessionAdmission
				var probe *recoveryControl
				if attempt != nil {
					probe = &recoveryControl{pin: control}
					defer attempt.Release()
					cancelled = attempt.Cancellation()
					held := attempt.Admission()
					defer held.Release()
					admission = &held
				}
				executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(workerRestartTimeout)
				result, err := recoverWorkerWithAdmission(work, plan, restartUnresponsive, allowRestart, sessionID, admission, wrap(executor), state, staged, probe, &offer)
				if err != nil || sessionID == nil || (result.Kind != WorkerRecoveryOutcomeKindTargetMissing && result.Kind != WorkerRecoveryOutcomeKindWorkspaceMissing) {
					return result, err
				}
				// The worker permit is released, but Move still cannot replace
				// this placement until the conditional write has finished.
				if attempt != nil && attempt.Cancelled() {
					return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
				}
				if missingTarget == nil {
					return WorkerRecoveryOutcome{}, errors.New("missing target handler is missing")
				}
				recorded, postCommit, err := missingTarget(work, *sessionID, MissingTargetObservation{
					WorkspaceMissing: result.Kind == WorkerRecoveryOutcomeKindWorkspaceMissing,
					Detail:           result.TargetMissing,
					ObservedRevision: result.ObservedRevision,
				})
				if err != nil {
					return WorkerRecoveryOutcome{}, err
				}
				if !recorded {
					return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
				}
				finish = postCommit
				return result, nil
			}()
			if finish != nil {
				finish()
			}
			var needsInstall *launchfence.WorkerInstallRequired
			probe, needsControl := errors.AsType[*recoveryControlNeeded](err)
			if needsControl {
				if retriedControl {
					return outcome, err
				}
				retriedControl = true
			} else {
				if retriedPreparation || !(errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) || errors.Is(err, errRecoveryWorkerNeedsPreparation) || errors.As(err, &needsInstall)) {
					return outcome, err
				}
				retriedPreparation = true
			}
			if preparationError == nil {
				cancelled := new(atomic.Bool)
				stop := context.AfterFunc(ctx, func() { cancelled.Store(true) })
				full, blocked, prepareErr := prepare(wrap(core.NewCancellableProcessExecutor(cancelled)), needsInstall != nil, probe)
				stop()
				if err := ctx.Err(); err != nil {
					return WorkerRecoveryOutcome{}, err
				}
				if blocked {
					return full, nil
				}
				if prepareErr == nil {
					continue
				}
				preparationError = fmt.Errorf("prepare recovery worker: %w", prepareErr)
			}
			// The admitted probe can identify a missing pin whether
			// preparation failed before or after the probe.
			if _, ok := workerstaging.WindowsWorkerPinRefusal(err); ok {
				preparationError = errors.Join(preparationError, err)
			}
			return WorkerRecoveryOutcome{}, preparationError
		}
	})
}

func RecoverWorkerAdmitted(ctx context.Context, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, admission *core.SessionAdmission, executor core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	if !allowRecoveryWithoutSession && sessionID == nil {
		return WorkerRecoveryOutcome{}, errors.New("worker recovery requires a session identity")
	}
	return recoverWorkerWithAdmission(ctx, plan, restartUnresponsive, true, sessionID, admission, executor, windowsRecoveryBinaryNotPrepared, nil, nil, nil)
}

func recoverWorkerWithAdmission(ctx context.Context, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive, allowRestart bool, sessionID *string, admission *core.SessionAdmission, executor core.CommandExecutor, state windowsRecoveryBinaryState, staged *workerstaging.PreparedWorkerBinary, control *recoveryControl, offer *DeadWorkerPark) (WorkerRecoveryOutcome, error) {
	if sessionID != nil {
		if admission == nil {
			return WorkerRecoveryOutcome{}, errors.New("relay recovery has no session admission")
		}
		owner, err := store.WorkerPermitAcquire(ctx, *sessionID, *admission)
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		defer owner.Release()
		ctx = owner.ScopeBlocking(ctx)
	}
	var observedState *core.SessionState
	var observedRevision string
	if sessionID != nil {
		id := *sessionID
		session, err := eligibleRecoverySession(id, plan.SourceTarget)
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		if session == nil {
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
		}
		state := session.State
		observedState, observedRevision = &state, session.UpdatedAt
	}
	// A failed Move can leave this actor with a plan from before recovery.
	// Never overwrite the durable checkpoint-only launch with that old plan.
	if sessionID != nil {
		operation, err := store.LoadMoveOperation(*sessionID)
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		if operation != nil && operation.SourceCheckpointOnly && operation.DestinationTarget == nil {
			config, state, err := store.LoadConfigAndState()
			if err != nil {
				return WorkerRecoveryOutcome{}, err
			}
			plan, err = workerlaunch.WorkerRecoveryPlan(ctx, &config, &state, *sessionID, operation)
			if err != nil {
				return WorkerRecoveryOutcome{}, err
			}
		}
	}
	recovered, err := targets.EnsureRecoveryTargetRunning(executor, plan.Target)
	if errors.Is(err, targets.ErrContainerRemovalInterrupted) {
		return containerMissing(ctx, &plan, sessionID, observedRevision, err.Error())
	}
	if err != nil {
		return WorkerRecoveryOutcome{}, fmt.Errorf("restore relay worker target: %w", err)
	}
	// Preparation can release admission and re-enter with this container
	// now running. Finish the recovery that started it on either pass.
	if recovered == core.TargetRecoveryOutcomeStarted && offer != nil {
		*offer = nil
	}
	if recovered == core.TargetRecoveryOutcomeMissing {
		return containerMissing(ctx, &plan, sessionID, observedRevision, "the managed Podman session container no longer exists")
	}
	if sessionID != nil {
		// This admission also excludes Move recovery, so the answer holds
		// until this recovery ends.
		owned, err := store.ParkedMoveOwnsBoot(*sessionID)
		if err != nil {
			return WorkerRecoveryOutcome{}, fmt.Errorf("read who owns the pending worker start: %w", err)
		}
		if owned {
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindMoveOwnsBoot}, nil
		}
		var ready bool
		_, ready, err = waitForLegacyRecoveryLaunch(ctx, &plan, *sessionID, executor)
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		if ready {
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindStarting}, nil
		}
	}
	// Recheck the installed control before publishing any prepared fallback.
	var outputs []core.CommandOutput
	if plan.WindowsProbeLocator != nil {
		var output core.CommandOutput
		output, err = workerstaging.ProbeWorkerLivenessForRecovery(executor, plan.WindowsProbeLocator, "", plan.WindowsProbeRoot)
		if err == nil && output.Status != 0 {
			err = fmt.Errorf("Windows liveness failed: %s", output.Stderr)
		}
		outputs = []core.CommandOutput{output}
	} else {
		// Only session recovery can unwind admission and retry a missing control.
		var stager targets.ControlWorkerStager = workerstaging.ControlWorker{}
		if control != nil {
			control.ctx = ctx
			stager = control
		}
		outputs, err = plan.LivenessProbe.Execute(executor, stager)
	}
	if err != nil {
		if _, needsControl := errors.AsType[*recoveryControlNeeded](err); needsControl || errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
			if _, forbidden := storageForbidsRestart(&plan); forbidden {
				return WorkerRecoveryOutcome{}, fmt.Errorf("worker liveness is unknown while storage is full: %v", err)
			}
		}
		return WorkerRecoveryOutcome{}, fmt.Errorf("probe relay worker liveness: %w", err)
	}
	if len(outputs) == 0 {
		return WorkerRecoveryOutcome{}, errors.New("the liveness probe produced no output")
	}
	output := outputs[len(outputs)-1]
	liveness := strings.TrimSpace(core.LossyUTF8(output.Stdout))
	if sessionID != nil {
		outcome, err := resumeRecoveryLaunch(ctx, &plan, *sessionID, observedRevision, executor, liveness, allowRestart, staged)
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		if outcome != nil {
			return *outcome, nil
		}
	}
	// A replacement may still be replaying its journal after the daemon
	// that launched it has exited. A lost handshake is not permission to kill
	// that live process; only a liveness probe proving death permits restart.
	restartPending := false
	if sessionID != nil {
		intent, err := store.LoadWorkerRestart(*sessionID)
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		restartPending = intent != nil && reflect.DeepEqual(intent.Target, plan.SourceTarget)
	}
	switch core.WorkerRestartMachineRecoveryOf(liveness, restartPending, restartUnresponsive) {
	case core.WorkerRestartMachineRecoveryStarting:
		return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindStarting}, nil
	case core.WorkerRestartMachineRecoveryAlive:
		return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
	case core.WorkerRestartMachineRecoveryRestartUnresponsive:
		if full, forbidden := storageForbidsRestart(&plan); forbidden {
			return full, nil
		}
		if missing, err := workspaceMissing(executor, &plan, observedRevision); err != nil {
			return WorkerRecoveryOutcome{}, err
		} else if missing != nil {
			return *missing, nil
		}
		if !allowRestart {
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindRestartDeferred, ExitCause: unresponsiveWorkerCause}, nil
		}
		if err := restartOwnedWorkerWithPrepared(ctx, &plan, sessionID, executor, false, state, staged); err != nil {
			if errors.Is(err, workerstaging.ErrWorkerLaunchOccupied) {
				return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
			}
			return WorkerRecoveryOutcome{}, err
		}
		return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindRestartedUnresponsive, ExitCause: unresponsiveWorkerCause}, nil
	case core.WorkerRestartMachineRecoveryDead:
		// Reading the exit record tells the storage owner about a full disk.
		// Check that first: a harness that failed to open for lack of space
		// waits and restarts once space returns, as any other no-space exit
		// does. A marked failure on a target with space ends recovery.
		exit, err := deadWorkerExit(&plan, sessionID, executor)
		if err != nil && plan.WindowsProbeLocator == nil {
			return WorkerRecoveryOutcome{}, err
		}
		if full, forbidden := storageForbidsRestart(&plan); forbidden {
			return full, nil
		}
		if err != nil {
			return WorkerRecoveryOutcome{}, err
		}
		startupFailure := exit.HarnessFailedToOpen()
		var probe startupDirectoryProbe
		if startupFailure == nil {
			if missing, err := workspaceMissing(executor, &plan, observedRevision); err != nil {
				return WorkerRecoveryOutcome{}, err
			} else if missing != nil {
				return *missing, nil
			}
		} else if startupFailure.WorkingDirectoryUnavailable() && plan.Workspace != nil {
			// The launch record can outlive a missing directory. A restored
			// checkout needs ordinary recovery without the obsolete cause.
			present, err := workerstaging.DirectoryAvailable(&plan.LaunchLocator, plan.Workspace.Directory, executor)
			switch {
			case errors.Is(err, core.ErrPathNotDirectory):
				// The entry blocks startup but still belongs to the session.
				probe.obstruction = err
			case err != nil:
				return WorkerRecoveryOutcome{}, err
			case present:
				exit, startupFailure = nil, nil
			default:
				probe.confirmedAbsent = true
			}
		}
		if startupFailure != nil {
			if sessionID != nil && observedState != nil {
				outcome, err := settleStartupFailure(ctx, &plan, *sessionID, executor, startupFailure, *observedState, observedRevision, probe)
				if err != nil {
					return WorkerRecoveryOutcome{}, err
				}
				if outcome != nil {
					return *outcome, nil
				}
			}
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindHarnessStartupFailed}, nil
		}
		if offer != nil && *offer != nil && !restartPending && observedState != nil && *observedState == core.SessionStateRunning {
			check := *offer
			*offer = nil
			if park := check(ctx, *sessionID, plan.SourceTarget, executor); park != nil {
				return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindOfferPark, park: park}, nil
			}
		}
		var cause l10n.Message
		if detail := exit.ClientCause(); detail != "" {
			cause = l10n.Msg("%s", detail)
		}
		if !allowRestart {
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindRestartDeferred, ExitCause: cause}, nil
		}
		if err := restartOwnedWorkerWithPrepared(ctx, &plan, sessionID, executor, true, state, staged); err != nil {
			if errors.Is(err, workerstaging.ErrWorkerLaunchOccupied) {
				return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
			}
			return WorkerRecoveryOutcome{}, err
		}
		return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindRestartedDead, ExitCause: cause}, nil
	case core.WorkerRestartMachineRecoveryUnknown:
		return WorkerRecoveryOutcome{}, fmt.Errorf("worker liveness probe returned unexpected output %s", core.RustDebugString(liveness))
	}
	panic(fmt.Sprintf("unclassified worker restart recovery %d", core.WorkerRestartMachineRecoveryOf(liveness, restartPending, restartUnresponsive)))
}

// A failed dispatch can still have reached the target. Keep probing for
// evidence while the actor backs off further starts.
func workerStartFailure(err error) *workerstaging.StartCommandError {
	var failure *workerstaging.StartCommandError
	if errors.As(err, &failure) {
		return failure
	}
	return nil
}

// resumeRecoveryLaunch continues a dispatch whose acknowledgement was lost
// with the daemon. The target record, not the new permit's ID, owns the boot.
//
// Starting the pending launch again is a restart: with allowRestart false it
// returns RestartDeferred instead.
func resumeRecoveryLaunch(ctx context.Context, plan *sessiontypes.WorkerRecoveryPlan, sessionID, observedRevision string, executor core.CommandExecutor, liveness string, allowRestart bool, staged *workerstaging.PreparedWorkerBinary) (*WorkerRecoveryOutcome, error) {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil || intent == nil || !reflect.DeepEqual(intent.Target, plan.SourceTarget) {
		return nil, err
	}
	phase, err := store.WorkerRestartPhaseOf(sessionID)
	if err != nil || phase == nil || *phase != store.WorkerRestartPhaseAwaitingReadiness {
		return nil, err
	}
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	executable := launchfence.InstalledWorker(&plan.LaunchLocator, plan.LaunchRoot)
	record, fenced, err := workerstaging.ReadWorkerRootFence(executor, &plan.LaunchLocator, plan.LaunchRoot)
	var needsInstall *launchfence.WorkerInstallRequired
	preparedControl := false
	if errors.As(err, &needsInstall) && staged != nil {
		executable, err = staged.Executable()
		if err == nil {
			preparedControl = true
			record, fenced, err = workerstaging.ReadWorkerRootFenceWithPrepared(executor, &plan.LaunchLocator, plan.LaunchRoot, executable)
		}
	}
	if err != nil {
		return nil, err
	}
	if !fenced || record.State == worker.LaunchCutover {
		return nil, nil // No published launch: the recovery path publishes it.
	}
	if !preparedControl && (liveness == "dead" || liveness == "starting") {
		_, capable, err := workerstaging.ReadInstalledLaunchFence(executor, &plan.LaunchLocator, plan.LaunchRoot)
		if err != nil {
			return nil, err
		}
		if !capable {
			if staged == nil {
				return nil, &launchfence.WorkerInstallRequired{Root: plan.LaunchRoot}
			}
			executable, err = staged.Executable()
			if err != nil {
				return nil, err
			}
			preparedControl = true
			record, err = workerstaging.ReadLaunchFence(executor, &plan.LaunchLocator, plan.LaunchRoot, executable)
			if err != nil {
				return nil, err
			}
		}
	}
	swap, err := core.UpgradeActivityUnlessDraining("worker recovery swap")
	if err != nil {
		return nil, err
	}
	defer swap.Release()
	if record.State == worker.LaunchPending && record.OperationID == intent.OperationID && (liveness == "dead" || liveness == "starting") {
		result, err := workerstaging.SettleLaunchFence(executor, &plan.LaunchLocator, plan.LaunchRoot, executable)
		if err != nil {
			return nil, err
		}
		if result == worker.LaunchOccupied {
			return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
		}
		record, err = workerstaging.ReadLaunchFence(executor, &plan.LaunchLocator, plan.LaunchRoot, executable)
		if err != nil {
			return nil, err
		}
	}
	if record.OperationID == intent.OperationID {
		switch record.State {
		case worker.LaunchPending:
			if liveness != "dead" && liveness != "starting" {
				if liveness == "alive" {
					return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindStarting}, nil
				}
				return nil, fmt.Errorf("worker liveness probe returned unexpected output %s", core.RustDebugString(liveness))
			}
			build := ""
			if !preparedControl {
				build, err = workerstaging.InstalledWorkerBuildID(executor, &plan.LaunchLocator, executable)
				if err != nil {
					return nil, err
				}
			}
			if build != record.BuildID || build != core.WorkerBuildID() {
				result, err := workerstaging.RevokeLaunchFence(ctx, owner, executor, &plan.LaunchLocator, plan.LaunchRoot, executable, record)
				if err != nil {
					return nil, err
				}
				switch result {
				case worker.LaunchOccupied, worker.LaunchAlreadyAccepted:
					return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
				case worker.LaunchDidRevoke, worker.LaunchAlreadyRevoked:
					return nil, store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
				default:
					return nil, fmt.Errorf("worker launch revocation: %s", result)
				}
			}
			if record.BootInputs == "" {
				return nil, errors.New("pending recovery launch has no boot inputs")
			}
			if full, forbidden := storageForbidsRestart(plan); forbidden {
				return &full, nil
			}
			if missing, err := workspaceMissing(executor, plan, observedRevision); err != nil || missing != nil {
				return missing, err
			}
			// The launch was never accepted, so it has no exit record and
			// no marked startup failure to read: whatever the liveness probe
			// said, it needs starting again, and that waits for the backoff.
			if !allowRestart {
				return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindRestartDeferred, ExitCause: pendingLaunchCause}, nil
			}
			if err := owner.VerifyTarget(plan.SourceTarget); err != nil {
				return nil, err
			}
			if err := workerstaging.VerifyLaunchPlacement(ctx, owner, &plan.LaunchLocator, plan.LaunchRoot); err != nil {
				return nil, err
			}
			// AwaitingReadiness is durable before admission, so every pending
			// redispatch must repeat admission, including credential installation.
			config, admissionErr := core.ConfigLoad()
			if admissionErr == nil {
				admissionErr = workerstaging.AdmitWorkerStart(owner, executor, &plan.LaunchLocator, plan.LaunchRoot, &config.Github)
			}
			if admissionErr != nil {
				result, err := workerstaging.RevokeLaunchFence(ctx, owner, executor, &plan.LaunchLocator, plan.LaunchRoot, executable, record)
				if err != nil {
					return nil, errors.Join(admissionErr, err)
				}
				switch result {
				case worker.LaunchOccupied, worker.LaunchAlreadyAccepted:
					return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
				case worker.LaunchDidRevoke, worker.LaunchAlreadyRevoked:
					return nil, errors.Join(admissionErr, store.FinishWorkerRestart(ctx, sessionID, intent.OperationID))
				default:
					return nil, errors.Join(admissionErr, fmt.Errorf("worker launch revocation: %s", result))
				}
			}
			command := workerstaging.StartFencedWorkerCommand(&plan.LaunchLocator, plan.LaunchRoot, record.BootInputs, record.OperationID, record.Revision)
			if _, err := targets.ExecuteChecked(executor, command); err != nil {
				return nil, &workerstaging.StartCommandError{Err: err}
			}
			return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindRedispatchedPending, ExitCause: pendingLaunchCause}, nil
		case worker.LaunchAccepted:
			if liveness == "dead" {
				result, err := workerstaging.RevokeLaunchFence(ctx, owner, executor, &plan.LaunchLocator, plan.LaunchRoot, executable, record)
				if err != nil {
					return nil, err
				}
				switch result {
				case worker.LaunchOccupied:
					return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
				case worker.LaunchAlreadyAccepted:
					return nil, store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
				default:
					return nil, fmt.Errorf("check accepted worker launch: %s", result)
				}
			}
			if liveness == "alive" || liveness == "starting" {
				return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindStarting}, nil
			}
			return nil, fmt.Errorf("worker liveness probe returned unexpected output %s", core.RustDebugString(liveness))
		case worker.LaunchRevoked:
			return nil, store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
		case worker.LaunchCutover:
			return nil, errors.New("cutover has a launch identity")
		}
	}
	if record.State == worker.LaunchPending {
		result, err := workerstaging.RevokeLaunchFence(ctx, owner, executor, &plan.LaunchLocator, plan.LaunchRoot, executable, record)
		if err != nil {
			return nil, err
		}
		switch result {
		case worker.LaunchOccupied, worker.LaunchAlreadyAccepted:
			return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindAlive}, nil
		case worker.LaunchDidRevoke, worker.LaunchAlreadyRevoked:
			return nil, store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
		default:
			return nil, fmt.Errorf("worker launch revocation: %s", result)
		}
	}
	return nil, fmt.Errorf("worker launch %s does not match recovery intent %s", record.OperationID, intent.OperationID)
}

// workspaceMissing is the WorkspaceMissing outcome when the plan's workspace
// directory is gone from its target; nil when it is there or the plan has no
// workspace.
func workspaceMissing(executor core.CommandExecutor, plan *sessiontypes.WorkerRecoveryPlan, revision string) (*WorkerRecoveryOutcome, error) {
	if plan.Workspace == nil {
		return nil, nil
	}
	if plan.WindowsProbeLocator != nil {
		if _, windows := targets.WindowsTargetOf(plan.WindowsProbeLocator); windows {
			// On Windows the worker checks at startup. Recovery verifies
			// a reported failure with the Windows directory probe.
			return nil, nil
		}
	}
	exists, err := targets.PathExistsOnManagedTarget(executor, plan.Workspace.Target, plan.Workspace.Directory)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, nil
	}
	return &WorkerRecoveryOutcome{
		Kind:             WorkerRecoveryOutcomeKindWorkspaceMissing,
		WorkspaceMissing: plan.Workspace.Directory,
		ObservedRevision: revision,
	}, nil
}

// Settle a parked Move under the actor's permit. The daemon can miss a
// later TargetMissing observation if another lifecycle has taken ownership.
func containerMissing(ctx context.Context, plan *sessiontypes.WorkerRecoveryPlan, sessionID *string, revision, detail string) (WorkerRecoveryOutcome, error) {
	missing := WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindTargetMissing, TargetMissing: detail, ObservedRevision: revision}
	if sessionID == nil || plan.SourceTarget == nil || !plan.SourceTarget.OwnsContainer() {
		return missing, nil
	}
	moveID, err := store.StartingParkedMoveID(*sessionID)
	if err != nil {
		return WorkerRecoveryOutcome{}, fmt.Errorf("read the pending parked Move: %w", err)
	}
	if moveID == "" {
		return missing, nil
	}
	settling, err := core.UpgradeActivityUnlessDraining("parked Move container loss settlement")
	if err != nil {
		return WorkerRecoveryOutcome{}, err
	}
	defer settling.Release()
	failed, err := store.FailParkedMoveForMissingContainer(ctx, *sessionID, plan.SourceTarget, revision)
	if err != nil {
		return WorkerRecoveryOutcome{}, fmt.Errorf("fail the parked Move whose container is gone: %w", err)
	}
	if !failed {
		return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
	}
	slog.Info("parked Move failed: the session container is gone", "session_id", *sessionID, "move_id", moveID)
	return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindHarnessStartupFailed}, nil
}

// Only a positive absence permits loss. A zero probe keeps the placement.
type startupDirectoryProbe struct {
	confirmedAbsent bool
	obstruction     error
}

// settleStartupFailure fences a dead launch before reporting a missing
// workspace or recording a harness failure. A changed record suppresses it.
func settleStartupFailure(ctx context.Context, plan *sessiontypes.WorkerRecoveryPlan, sessionID string, executor core.CommandExecutor, failure *core.WorkerHarnessStartupFailure, state core.SessionState, revision string, probe startupDirectoryProbe) (*WorkerRecoveryOutcome, error) {
	settling, err := core.UpgradeActivityUnlessDraining("worker startup failure settlement")
	if err != nil {
		return nil, err
	}
	defer settling.Release()
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := workerstaging.FenceDeadWorker(ctx, owner, executor, &plan.LaunchLocator, plan.LaunchRoot); err != nil {
		return nil, err
	}
	if err := owner.SettleDeadRestart(ctx, plan.SourceTarget); err != nil {
		return nil, err
	}
	detail := failure.Message
	if failure.WorkingDirectoryUnavailable() {
		if state != core.SessionStateRunning && state != core.SessionStateDisconnected {
			return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
		}
		switch {
		case probe.obstruction != nil:
			detail = workerstaging.WorkspaceObstructedDetail(sessionID)
		case probe.confirmedAbsent:
			// The live probe confirmed absence and the launch is settled.
			// The store chooses the remedy from the recovery copy.
			return &WorkerRecoveryOutcome{
				Kind:             WorkerRecoveryOutcomeKindWorkspaceMissing,
				WorkspaceMissing: plan.Workspace.Directory,
				workspaceFailure: failure.Message,
				ObservedRevision: revision,
			}, nil
		default:
			detail = workerstaging.WorkspaceMissingDetail(sessionID)
		}
	}
	// Only a live record fails here. A `Closing` record belongs to its close,
	// which finishes from a worker started without its harness
	// (`recover_interrupted_close_managed`, #1619).
	failed, err := store.FailDeadWorkerStartup(sessionID, detail, state, revision)
	if err != nil {
		return nil, err
	}
	if failed == nil {
		return &WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
	}
	log := slog.With("session_id", sessionID, "failure", failure.Error())
	if probe.obstruction != nil {
		log = log.With("current_obstruction", probe.obstruction.Error())
	}
	log.Warn("worker failed before configuring its harness")
	return nil, nil
}

// restartOwnedWorker: preparation runs without daemon admission. Only the
// bounded process swap holds admission; its durable intent protects journal
// replay after handoff.
func restartOwnedWorkerWithPrepared(ctx context.Context, plan *sessiontypes.WorkerRecoveryPlan, sessionID *string, executor core.CommandExecutor, provedDead bool, state windowsRecoveryBinaryState, staged *workerstaging.PreparedWorkerBinary) error {
	var owner *store.WorkerPermit
	if sessionID != nil {
		required, err := store.Require(ctx, *sessionID)
		if err != nil {
			return err
		}
		owner = required
		if err := owner.VerifyTarget(plan.SourceTarget); err != nil {
			return err
		}
	}
	var deferred *sessiontypes.DeferredWorkerBinaryRefresh
	if refresh, ok := plan.BinaryRefresh.(sessiontypes.WorkerBinaryRefreshDeferred); ok {
		copied := refresh.Refresh
		deferred = &copied
	}
	_, windowsTarget := func() (targets.WindowsTarget, bool) {
		if deferred == nil {
			return targets.WindowsTarget{}, false
		}
		return targets.WindowsTargetOf(&deferred.Locator)
	}()
	if deferred != nil && !windowsTarget && state == windowsRecoveryBinaryNotPrepared {
		return errRecoveryWorkerNeedsPreparation
	}
	if deferred != nil && windowsTarget {
		switch state {
		case windowsRecoveryBinaryNotPrepared:
			return workerstaging.ErrWindowsWorkerNeedsPreparation
		case windowsRecoveryBinaryCurrent:
			staged = nil
		case windowsRecoveryBinaryPinned:
			if staged == nil {
				return errors.New("prepared Windows recovery pin is missing")
			}
		default:
			return errors.New("invalid Windows recovery preparation state")
		}
	}
	swap, err := core.UpgradeActivityUnlessDraining("worker recovery swap")
	if err != nil {
		return err
	}
	defer swap.Release()
	if owner != nil {
		if provedDead {
			if err := workerstaging.FenceDeadWorkerUsingCandidate(ctx, owner, executor, &plan.LaunchLocator, plan.LaunchRoot, staged); err != nil {
				return err
			}
			if err := owner.SettleDeadRestart(ctx, plan.SourceTarget); err != nil {
				return err
			}
		}
		if err := owner.BeginRestart(ctx, plan.SourceTarget, ""); err != nil {
			return err
		}
		if err := store.AdvanceWorkerRestart(ctx, owner.SessionID(), owner.BootID(), store.WorkerRestartPhaseSwapping); err != nil {
			return err
		}
	}
	if staged != nil {
		if owner == nil {
			return errors.New("prepared recovery has no worker owner")
		}
		if err := staged.InstallWithExecutor(owner, executor); err != nil {
			return err
		}
	} else if deferred == nil {
		if err := RefreshWorkerBinaryIfStale(executor, plan.BinaryRefresh); err != nil {
			return err
		}
	}
	if owner == nil || plan.LaunchRefresh == nil || plan.LaunchRefresh.Settings == nil {
		return errors.New("worker recovery requires an owner and launch settings")
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	err = workerstaging.StartWorkerDurably(ctx, owner, plan.SourceTarget, executor, &plan.LaunchLocator, plan.LaunchRoot, &config.Github, plan.LaunchRefresh.Settings)
	if errors.Is(err, workerstaging.ErrWorkerLaunchOccupied) {
		// Publication did not create this intent's launch. Release it so the
		// incumbent can reconnect and go through the normal idle swap.
		if settleErr := owner.FinishRestart(ctx); settleErr != nil {
			return settleErr
		}
	}
	return err
}

func RecoverWorkerControlled(ctx context.Context, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, executor core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	var admission *core.SessionAdmission
	if sessionID != nil {
		attempt, refusal := store.WorkerTestGate().TryStart(*sessionID, core.BackgroundWorkRelayRecovery)
		if refusal != nil {
			return WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindSuppressed}, nil
		}
		held := attempt.Admission()
		attempt.Release()
		defer held.Release()
		admission = &held
	}
	return recoverWorkerWithAdmission(ctx, plan, restartUnresponsive, true, sessionID, admission, executor, windowsRecoveryBinaryNotPrepared, nil, nil, nil)
}

// RecoverWorkerControlledPrepared runs the production preparation loop with a test executor.
func RecoverWorkerControlledPrepared(ctx context.Context, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, executor core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	return recoverWorkerForSession(ctx, store.WorkerTestGate(), plan, restartUnresponsive, sessionID, func(core.CancellableProcessExecutor) core.CommandExecutor { return executor })
}
