// Port of mj-daemon/src/daemon/lifecycle.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type parkDeadEc2Host struct{}

func (*parkDeadEc2Host) Error() string { return "EC2 host was terminated" }

type parkDeferred struct{}

type idleAutoSuspendDeferred struct{}

func (*idleAutoSuspendDeferred) Error() string { return "idle parked auto-suspend deferred" }

// Rust: `Display::fmt`.
func (p *parkDeferred) Error() string {
	return "worker lifecycle is busy"
}

var errAutomaticQuotaRecoveryDisabled = errors.New("automatic quota recovery is disabled")

type lifecycleStart struct {
	// Idempotent cleanup for resources shared by every pass of this task.
	onExit func()
	// Suspend and Move can need a checkpoint worker after
	// stopping the source, when it is too late to replay their work.
	checkpointWorker       bool
	withoutCheckpoint      bool
	replayResumeID         *string
	idleAutoSuspend        bool
	automaticQuotaRecovery bool
	origin                 core.LifecycleOrigin
	resumeWorkspaceID      *string
	requestKey             *string
	// A fresh upgrade also admits retries of the intent it will record,
	// even before it publishes acceptance.
	upgradeRetryKey *string
	// The control the caller keeps to cancel or commit the operation; a new
	// one when the caller does not need it.
	control         *LifecycleControl
	phase           lifecyclePhase
	moveOperationID *string
	// Admit this operation only while no handoff drains, under this label.
	// Work nobody asked for, which the next daemon starts again, uses it;
	// anything a person asked for holds the handoff instead.
	deferrableAdmission *string
	// The requester was already answered "accepted" and holds handoff
	// admission for this operation, as an accepted destroy does (#1191). A
	// draining daemon answers a queued request "not started" so its client
	// retries; it must not say that to this one. It queues and preempts
	// through the drain, and the stop or handoff waits for it under the
	// bound of the admission it holds.
	holdsThroughDrain bool
	// Only the root of a recovered destroy can be skipped as settled.
	// It yields to a drain until registered under a bounded destroy hold.
	recoveringDestroy bool
	// Durable failure settlement must wait behind a person's queued action.
	queueAutomatic bool
	// A Restart becomes a wake when the session is parked, which has no worker
	// to replace, and joins a wake that is running (#2340). The admission
	// decides, under the owner lock, so that no park or wake can come between.
	wakesParked bool
	// A fresh wake must still match the placement Resume asked for after waiting.
	parkedResume *client.ResumeSessionRequest
}

// automatic and holdingThroughDrain take Rust's `self` by value: they return
// a changed copy and leave the receiver as it was.
func (l lifecycleStart) automatic() lifecycleStart {
	l.origin = core.LifecycleOriginAutomatic
	return l
}

func (l lifecycleStart) holdingThroughDrain() lifecycleStart {
	l.holdsThroughDrain = true
	return l
}

// Rust: `LifecycleStart::request`.
func lifecycleStartRequest(key string, workspace *string, control *LifecycleControl) lifecycleStart {
	return lifecycleStart{
		origin:              core.LifecycleOriginPerson,
		resumeWorkspaceID:   workspace,
		requestKey:          &key,
		control:             control,
		phase:               lifecyclePhaseExecuting{},
		moveOperationID:     nil,
		deferrableAdmission: nil,
		holdsThroughDrain:   false,
	}
}

type admissionMode int

const (
	// Identical selections join running work; a completed attempt may retry.
	admissionModeFreshRequest admissionMode = iota
	// Durable caller keys also identify a previously completed request.
	admissionModeReplay
	// A coordinator's finished-child park declines instead of preempting.
	admissionModeHousekeepingPark
)

type lifecycleAdmissionOptions struct {
	queued         bool
	mode           admissionMode
	acceptance     lifecycleAcceptance
	permanentClose bool
}

// A lifecycle's work with its closure and future types erased. The
// admission functions below are large, and as generic functions they were
// compiled again for each of the 109 closures passed to them; taking the work
// boxed, they are compiled once. The entry points box it.
//
// The work borrows its admission: the lifecycle releases it once the work
// returns. It runs under the context the lifecycle gives it, which carries
// the operation's worker permit, and not under the requester's.
type lifecycleWork = func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission, *controller.PreparedWorker) (daemonLifecycleResult, error)

func moveLifecycleRequest(kind lifecycleKind) core.LifecycleRequest {
	switch kind {
	case lifecycleKindMove:
		return core.LifecycleRequestMove
	case lifecycleKindSuspend:
		return core.LifecycleRequestSuspend
	case lifecycleKindRestart:
		return core.LifecycleRequestRestart
	case lifecycleKindForceDestroy:
		return core.LifecycleRequestForceDestroy
	case lifecycleKindDestroyStopped, lifecycleKindArchiveStopped:
		return core.LifecycleRequestDestroyStopped
	case lifecycleKindStopSubagent:
		return core.LifecycleRequestStopSubagent
	case lifecycleKindPark:
		return core.LifecycleRequestChildHandback
	default:
		return core.LifecycleRequestOther
	}
}

// Go has no generic closure types to erase: the work is already the boxed
// type.
func boxedLifecycleWork(work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) lifecycleWork {
	return func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, admission core.SessionAdmission, _ *controller.PreparedWorker) (daemonLifecycleResult, error) {
		return work(ctx, state, id, control, admission)
	}
}

func (r *RuntimeState) startOrJoinLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	return r.startOrJoinLifecycleForWorkspace(ctx, sessionID, kind, nil, work)
}

func (r *RuntimeState) startAutomaticLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	start := lifecycleStartRequest("", nil, nil)
	start.requestKey = nil
	start.origin = core.LifecycleOriginAutomatic
	return r.admitLifecycle(ctx, sessionID, kind, start, work)
}

func (r *RuntimeState) startOrJoinLifecycleForWorkspace(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	return r.startOrJoinLifecycleWithKey(ctx, sessionID, kind, resumeWorkspaceID, nil, work)
}

func (r *RuntimeState) startOrJoinLifecycleWithKey(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, requestKey *string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	return r.startOrJoinLifecycleControlled(ctx, sessionID, kind, resumeWorkspaceID, requestKey, nil, work)
}

func (r *RuntimeState) startOrJoinLifecycleControlled(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, requestKey *string, control *LifecycleControl, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	return r.startOrJoinLifecycleControlledWork(ctx, sessionID, kind, resumeWorkspaceID, requestKey, control, boxedLifecycleWork(work))
}

func (r *RuntimeState) startOrJoinLifecycleControlledWork(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, requestKey *string, control *LifecycleControl, work lifecycleWork) (lifecycleWatch, error) {
	origin := core.LifecycleOriginPerson
	switch kind {
	case lifecycleKindCleanup, lifecycleKindStartupCleanup, lifecycleKindPark, lifecycleKindUnpark, lifecycleKindStopSubagent:
		origin = core.LifecycleOriginAutomatic
	default:
	}
	var deferrable *string
	if kind == lifecycleKindArchiveStopped {
		label := "archive stopped session"
		deferrable = &label
	}
	started, err := r.admitLifecycleMode(ctx, sessionID, kind, lifecycleStart{
		origin:              origin,
		resumeWorkspaceID:   resumeWorkspaceID,
		requestKey:          requestKey,
		control:             control,
		phase:               lifecyclePhaseExecuting{},
		moveOperationID:     nil,
		deferrableAdmission: deferrable,
		holdsThroughDrain:   false,
	}, nil, admissionModeReplay, false, work)
	if err != nil {
		return nil, err
	}
	started.destroyAdmission.Release()
	return started.result, nil
}

func (r *RuntimeState) admitLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	started, err := r.admitLifecycleMode(ctx, sessionID, kind, start, nil, admissionModeReplay, false, boxedLifecycleWork(work))
	if err != nil {
		return nil, err
	}
	// Only the result is kept: a destroy's clone of its admission is
	// dropped here, as Rust drops the rest of the started lifecycle.
	started.destroyAdmission.Release()
	return started.result, nil
}

func (r *RuntimeState) admitPreparedLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, acceptance lifecycleAcceptance, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (startedLifecycle, error) {
	return r.admitLifecycleMode(ctx, sessionID, kind, start, acceptance, admissionModeFreshRequest, false, boxedLifecycleWork(work))
}

// admitPermanentCloseLifecycle admits a close of a sub-agent that is for good:
// it joins only another permanent close, and holds the Close intent from
// acceptance.
func (r *RuntimeState) admitPermanentCloseLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, acceptance lifecycleAcceptance, replay bool, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (startedLifecycle, error) {
	mode := admissionModeFreshRequest
	if replay {
		mode = admissionModeReplay
	}
	return r.admitLifecycleMode(ctx, sessionID, kind, start, acceptance, mode, true, boxedLifecycleWork(work))
}

// handoffNotStartedRefusal is what a queued request that yields to a waiting
// handoff is told; it has made no mutation and its client retries.
func handoffNotStartedRefusal() error {
	return core.RefusalPreconditionf("daemon upgrade handoff is waiting; the queued lifecycle request was not started").WithCode(core.HandoffRefusalCode)
}

// joinAcceptedChildClose reuses the lifecycle registry's existing join decision
// before a retry performs any target preparation.
func (r *RuntimeState) joinAcceptedChildClose(sessionID, key string) (*startedLifecycle, error) {
	return withOwner2(r, func(owner *runtimeStateOwner) (*startedLifecycle, error) {
		active := owner.lifecycle[sessionID]
		if active == nil || active.kind != lifecycleKindSuspend || !active.permanentClose {
			return nil, nil
		}
		if active.isRunning() {
			if !active.isJoinable() {
				return nil, nil
			}
		} else if !optionalStringsEqual(active.requestKey, &key) {
			return nil, nil
		}
		if active.checkRequest(sessionID, lifecycleKindSuspend, &key, nil, true, true) != nil {
			return nil, nil
		}
		start := lifecycleStartRequest(key, nil, nil).automatic()
		joined, err := r.admitLifecycleLocked(owner, sessionID, lifecycleKindSuspend, start, lifecycleAdmissionOptions{mode: admissionModeReplay, permanentClose: true}, nil)
		if err != nil {
			return nil, err
		}
		return &joined, nil
	})
}

// watchDraining reports on the returned channel once the daemon upgrade
// handoff starts draining. The watcher ends when stop is called, which also
// waits for it, so nothing keeps waiting on the gate after the caller moved
// on. Disabled, the channel is nil and never fires: such a request holds
// through the drain.
func watchDraining(ctx context.Context, enabled bool) (drained <-chan struct{}, stop func()) {
	if !enabled {
		return nil, func() {}
	}
	return core.UpgradeGate().CancelOnDrain(ctx, nil)
}

// cancelOnDrain cancels restartable preparation as soon as handoff drains.
func cancelOnDrain(ctx context.Context, cancel context.CancelFunc) (<-chan struct{}, func()) {
	return core.UpgradeGate().CancelOnDrain(ctx, cancel)
}

// waitPreparation keeps the blocking task owned until its work
// has stopped and reaped its subprocesses, even if the caller cancels.
func waitPreparation[T any](ctx context.Context, work func() T) (T, error) {
	return core.SpawnBlockingIn(ctx, work).Join(context.WithoutCancel(ctx))
}

// prepareBeforeAdmission owns restartable work until its subprocesses exit.
func prepareBeforeAdmission[T any](ctx context.Context, shutdown context.Context, cancelled *atomic.Bool, timeout time.Duration, step func(context.Context, core.CancellableProcessExecutor) (T, error)) (T, error) {
	prepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if shutdown != nil {
		defer context.AfterFunc(shutdown, cancel)()
	}
	draining, stop := cancelOnDrain(prepCtx, cancel)
	defer stop()
	if cancelled == nil {
		cancelled = new(atomic.Bool)
	}
	executor := core.NewCancellableProcessExecutor(cancelled).WithCancellation(prepCtx).WithShutdownCancellation(shutdown)
	if timeout > 0 {
		executor = executor.WithDeadline(timeout)
	}
	result, joinErr := waitPreparation(prepCtx, func() async.Result[T] {
		value, err := step(prepCtx, executor)
		return async.Result[T]{Value: value, Err: err}
	})
	handoff := core.UpgradeIsDraining()
	select {
	case <-draining:
		handoff = true
	default:
	}
	if handoff {
		return result.Value, core.UpgradeHandoffWaitingRefusal()
	}
	if joinErr != nil {
		return result.Value, joinErr
	}
	if prepCtx.Err() != nil {
		return result.Value, prepCtx.Err()
	}
	return result.Value, result.Err
}

// watchCancelled reports on the returned channel once the control's cancel
// flag is set. No control means no cancellation: the channel is nil. The
// flag is a plain atomic its setters do not signal, so the watcher polls it.
func watchCancelled(ctx context.Context, control *LifecycleControl) (cancelled <-chan struct{}, stop func()) {
	if control == nil {
		return nil, func() {}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	fired := make(chan struct{})
	var joined sync.WaitGroup
	joined.Add(1)
	go func() {
		defer joined.Done()
		if core.WaitUntilCancelled(watchCtx, control.Cancelled) == nil {
			close(fired)
		}
	}()
	return fired, func() {
		cancel()
		joined.Wait()
	}
}

// lifecycleResultReady is closed once the lifecycle holds a result. result
// is a receiver nobody else reads from.
func lifecycleResultReady(result lifecycleWatch) <-chan struct{} {
	if result == nil {
		return nil
	}
	if result.Borrow() != nil {
		ready := make(chan struct{})
		close(ready)
		return ready
	}
	return result.ChangedReady()
}

// admissionStep is what one pass over the lifecycle registry decided while
// the owner was locked.
type admissionStep struct {
	// admitted: the request was admitted (or refused) under the lock, and
	// started and the error are its answer.
	admitted bool
	started  startedLifecycle
	// result is the running operation to wait for, and holder names it.
	result lifecycleWatch
	holder *lifecycleHolder
	// preemption is the operation a destroy has begun to cancel.
	preemption *lifecyclePreemption
}

type lifecycleHolder struct {
	operationID string
	kind        lifecycleKind
}

// lifecycleAdmissionPassStarted, when a test sets it, runs at the start of
// each admission pass, before the pass takes the owner lock. It lets a test
// order a cancel and the predecessor's completion against that decision.
var lifecycleAdmissionPassStarted func(sessionID string)

// lifecycleCommitDecided, when a test sets it, runs under the owner lock just
// before a new lifecycle decides whether it starts committed. It lets a test
// cancel a caller-held control after admission's own cancel check.
var lifecycleCommitDecided func(sessionID string)

// Arrival order lives with the lifecycle registry (`lifecycle_intents`): a
// request queues its ticket, the first ticket may be admitted, and a
// destroy goes ahead of ordinary first-come requests.
func (r *RuntimeState) admitLifecycleMode(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, acceptance lifecycleAcceptance, mode admissionMode, permanentClose bool, work lifecycleWork) (startedLifecycle, error) {
	started, err := r.admitLifecycleModeInner(ctx, sessionID, kind, start, acceptance, mode, permanentClose, work)
	// A suspend refused here never reaches the lifecycle task, whose
	// completion logs the refusals that happen after admission.
	if err != nil && kind == lifecycleKindSuspend {
		slog.Info("suspend refused", "session_id", sessionID, "kind", kind.logLabel(), "error", errorChainText(err))
	}
	return started, err
}

func (r *RuntimeState) admitLifecycleModeInner(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, acceptance lifecycleAcceptance, mode admissionMode, permanentClose bool, work lifecycleWork) (startedLifecycle, error) {
	revisions := r.revisions.subscribe()
	defer revisions.Close()
	ticket := &lifecycleTicket{origin: start.origin}
	// The queue holds exactly the requests that wait: this one joins it only
	// when its first decision is to wait, and leaves it under the lock of the
	// decision that ends the wait. Dropping a cancelled request removes its
	// intent; either way its successor is woken.
	queued := &lifecycleIntent{state: r, sessionID: sessionID, ticket: ticket}
	defer queued.Drop()
	request := moveLifecycleRequest(kind)
	preempt := core.LifecyclePreempts(start.origin == core.LifecycleOriginPerson, request)
	// arrive refuses what may not queue at all. It runs in the lock of the
	// first decision.
	arrive := func(owner *runtimeStateOwner) error {
		active := owner.lifecycle[sessionID]
		if start.idleAutoSuspend {
			if owner.inputRouting[sessionID] > 0 || len(owner.lifecycleIntents[sessionID]) > 0 || (active != nil && active.isRunning()) {
				return &idleAutoSuspendDeferred{}
			}
		}
		queue := owner.lifecycleIntents[sessionID]
		if start.origin == core.LifecycleOriginAutomatic {
			if mode == admissionModeHousekeepingPark {
				if owner.sessionOnDeadEc2Host(sessionID) {
					return &parkDeadEc2Host{}
				}
				admission := core.ParkAdmissionOf(&core.ParkAdmissionInput{
					Owner: &core.OwnerFacts{
						IntentQueued:     len(queue) > 0,
						LifecycleRunning: active != nil && active.isRunning(),
					},
				})
				if _, admitted := admission.(core.ParkAdmissionAdmit); !admitted {
					return &parkDeferred{}
				}
			}
			personWaiting := slices.ContainsFunc(queue, func(pending *lifecycleTicket) bool {
				return pending.origin == core.LifecycleOriginPerson
			})
			if personWaiting && !start.queueAutomatic {
				return fmt.Errorf("a person's lifecycle request is waiting for session %s", sessionID)
			}
		}
		return nil
	}
	yieldsToDrain := !start.holdsThroughDrain
	previous := ""
	waited := false
	for {
		if lifecycleAdmissionPassStarted != nil {
			lifecycleAdmissionPassStarted(sessionID)
		}
		decide := func(owner *runtimeStateOwner) (admissionStep, error) {
			// Whether the caller withdrew is read under the lock that admits,
			// so a cancel accepted before the running lifecycle released the
			// session always refuses this request. A cancel accepted after
			// this read finds the admitted lifecycle and cancels it instead.
			if start.control != nil && start.control.Cancelled.Load() {
				return admissionStep{}, core.OperationCancelled("operation cancelled while waiting for lifecycle admission")
			}
			if err := ctx.Err(); err != nil {
				return admissionStep{}, err
			}
			if err := owner.ensureAvailable(); err != nil {
				return admissionStep{}, err
			}
			queue := owner.lifecycleIntents[sessionID]
			first := len(queue) > 0 && queue[0] == ticket
			// Every pass after the first has waited, in the queue.
			if !waited {
				if err := arrive(owner); err != nil {
					return admissionStep{}, err
				}
				// Where it would queue: a destroy goes first.
				first = preempt || len(queue) == 0
			}
			if start.idleAutoSuspend {
				active := owner.lifecycle[sessionID]
				if !first || owner.inputRouting[sessionID] > 0 || (active != nil && active.isRunning()) {
					return admissionStep{}, &idleAutoSuspendDeferred{}
				}
			}
			if start.wakesParked {
				active := owner.lifecycle[sessionID]
				running := active != nil && active.isRunning()
				joins := running && active.kind == lifecycleKindUnpark && active.isJoinable()
				durable, known := durableSessionState(owner.controller(), sessionID)
				starts := !running && first && known && durable == core.SessionStateParked
				if starts {
					// The wake prepares its target before it holds the session.
					if err := refuseRestartDuringMove(sessionID); err != nil {
						return admissionStep{}, err
					}
				}
				if joins || starts {
					// Automatic, as every wake is: a person's close cancels it.
					started, err := r.admitLifecycleLocked(owner, sessionID, lifecycleKindUnpark, lifecycleStart{
						origin:  core.LifecycleOriginAutomatic,
						control: start.control,
						phase:   lifecyclePhaseExecuting{},
					}, lifecycleAdmissionOptions{mode: admissionModeReplay}, unparkWork)
					return admissionStep{admitted: true, started: started}, err
				}
			}
			childClose := kind == lifecycleKindSuspend && owner.controller().State.Subagents.ContainsKey(sessionID)
			if active, ok := owner.lifecycle[sessionID]; ok && active.isRunning() {
				identical := !start.queueAutomatic && active.isJoinable() &&
					active.checkRequest(sessionID, kind, start.requestKey, start.resumeWorkspaceID, childClose, permanentClose) == nil
				decision := core.MoveMachineAdmit(core.AdmissionInput{
					Request:         request,
					Identical:       identical,
					Person:          start.origin == core.LifecycleOriginPerson,
					First:           first,
					ActiveAutomatic: active.origin == core.LifecycleOriginAutomatic,
					ActiveCommitted: active.control.isCommitted(),
				})
				if decision == core.ContendedAdmissionJoin {
					started, err := r.admitLifecycleLocked(owner, sessionID, kind, start, lifecycleAdmissionOptions{
						queued:         waited && yieldsToDrain,
						mode:           mode,
						acceptance:     acceptance,
						permanentClose: permanentClose,
					}, work)
					return admissionStep{admitted: true, started: started}, err
				}
				// A cancelled attempt cannot satisfy this request, even
				// after its result is retained for durable replay.
				if active.control.cancelAccepted() {
					mode = admissionModeFreshRequest
				}
				if decision == core.ContendedAdmissionRefuse && !start.queueAutomatic {
					return admissionStep{}, fmt.Errorf("another lifecycle operation is already running for session %s", sessionID)
				}
				if decision == core.ContendedAdmissionPreempt {
					preemption := lifecyclePreemptionBegin(active, sessionID)
					return admissionStep{preemption: &preemption}, nil
				}
				if decision == core.ContendedAdmissionCancelAutomaticAndWait {
					active.requestCancel(sessionID, "person's lifecycle request superseded automatic work")
				}
				return admissionStep{
					result: active.result.Clone(),
					holder: &lifecycleHolder{operationID: active.operationID, kind: active.kind},
				}, nil
			}
			if first {
				started, err := r.admitLifecycleLocked(owner, sessionID, kind, start, lifecycleAdmissionOptions{
					queued:         waited && yieldsToDrain,
					mode:           mode,
					acceptance:     acceptance,
					permanentClose: permanentClose,
				}, work)
				return admissionStep{admitted: true, started: started}, err
			}
			return admissionStep{}, nil
		}
		step, err := withOwner2(r, func(owner *runtimeStateOwner) (admissionStep, error) {
			step, err := decide(owner)
			if step.admitted || err != nil {
				queued.removeLocked(owner)
			} else if !waited {
				queued.enqueueLocked(owner, preempt)
			}
			return step, err
		})
		if step.admitted || err != nil {
			return step.started, err
		}
		if step.preemption != nil {
			waited = true
			if err := r.waitLifecyclePreemption(ctx, yieldsToDrain, step.preemption, sessionID); err != nil {
				return startedLifecycle{}, err
			}
			continue
		}
		waited = true
		if step.holder != nil {
			detail := (&lifecycleHold{state: r, sessionID: sessionID, operationID: step.holder.operationID, kind: step.holder.kind}).Describe()
			notice := l10n.Msg("Waiting for %s", detail.Subject)
			if detail.Stage != nil {
				notice = l10n.Msg("Waiting for %s: %s", detail.Subject, *detail.Stage)
			}
			if english := notice.English(); english != previous {
				r.pushNoticeMsg(sessionID, notice)
				previous = english
			}
		}
		err = r.waitLifecycleAdmissionChange(ctx, yieldsToDrain, step.result, revisions, start.control)
		if step.result != nil {
			step.result.Close()
		}
		if err != nil {
			return startedLifecycle{}, err
		}
	}
}

// waitLifecycleAdmissionChange waits for what can change the admission
// decision: a draining handoff (for a request that yields to it), the
// running operation's result, a registry revision, or the caller's cancel.
// Rust's biased `select!` takes the handoff first, and so does this.
func (r *RuntimeState) waitLifecycleAdmissionChange(ctx context.Context, yieldsToDrain bool, result lifecycleWatch, revisions *async.WatchReceiver[uint64], control *LifecycleControl) error {
	drained, stopDrain := watchDraining(ctx, yieldsToDrain)
	defer stopDrain()
	cancelled, stopCancelled := watchCancelled(ctx, control)
	defer stopCancelled()
	select {
	case <-drained:
		return handoffNotStartedRefusal()
	case <-lifecycleResultReady(result):
	case <-revisions.ChangedReady():
		select {
		case <-drained:
			return handoffNotStartedRefusal()
		default:
		}
		return revisions.Changed(ctx)
	case <-cancelled:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-drained:
		return handoffNotStartedRefusal()
	default:
	}
	return nil
}

// waitLifecyclePreemption waits for the operation a destroy cancelled, and
// gives the wait up when a handoff starts draining and this request yields.
func (r *RuntimeState) waitLifecyclePreemption(ctx context.Context, yieldsToDrain bool, preemption *lifecyclePreemption, sessionID string) error {
	drained, stopDrain := watchDraining(ctx, yieldsToDrain)
	defer stopDrain()
	waitCtx, stopWait := context.WithCancel(ctx)
	defer stopWait()
	finished := make(chan error, 1)
	go func() { finished <- preemption.wait(waitCtx, r, sessionID) }()
	select {
	case <-drained:
		stopWait()
		<-finished //nolint:errcheck // the wait this stopped; the refusal is the outcome
		return handoffNotStartedRefusal()
	case err := <-finished:
		select {
		case <-drained:
			return handoffNotStartedRefusal()
		default:
		}
		return err
	}
}

// Check the durable decision under the owner lock. A preflight can predate
// a failed Destroy, and a completed lifecycle can be evicted before a retry.
func refuseRecoveryHold(sessionID string, kind lifecycleKind) error {
	if kind == lifecycleKindForceDestroy || kind == lifecycleKindDestroyStopped {
		return nil
	}
	hold, err := store.SessionRecoveryHold(sessionID)
	if err != nil {
		return err
	}
	if kind == lifecycleKindUpgradeContainer && !hold.DestroyOnly() {
		return nil
	}
	// StopSubagent also calls BeginSessionDestroy and must be retryable.
	if kind == lifecycleKindStopSubagent && hold == core.RecoveryHoldFailedDestroy {
		return nil
	}
	if refusal, ok := hold.Refusal(sessionID, nil); ok {
		return refusal
	}
	return nil
}

// settledLifecycleWatch has one final value and no producer left to wait for.
func settledLifecycleWatch[T any](value T) *async.WatchReceiver[*async.Result[T]] {
	sender, receiver := async.NewWatch(&async.Result[T]{Value: value})
	sender.Close()
	return receiver
}

// admitLifecycleLocked registers the lifecycle and starts it, under the
// owner lock the caller holds, or joins the identical one already running.
func (r *RuntimeState) admitLifecycleLocked(lifecycleOwner *runtimeStateOwner, sessionID string, kind lifecycleKind, start lifecycleStart, options lifecycleAdmissionOptions, work lifecycleWork) (startedLifecycle, error) {
	queued, mode, acceptance, permanentClose := options.queued, options.mode, options.acceptance, options.permanentClose
	origin, resumeWorkspaceID, requestKey, control := start.origin, start.resumeWorkspaceID, start.requestKey, start.control
	phase, moveOperationID, deferrableAdmission, holdsThroughDrain := start.phase, start.moveOperationID, start.deferrableAdmission, start.holdsThroughDrain
	// Shutdown closes the session gate before snapshotting this registry
	// under the same owner lock. Cleanup must be registered before that
	// snapshot or stay pending for the replacement daemon.
	if (kind == lifecycleKindCleanup || kind == lifecycleKindStartupCleanup) && r.sessionGate().IsClosed() {
		return startedLifecycle{}, core.RefusalPreconditionf("daemon is shutting down; deferred cleanup remains pending").WithCode(core.HandoffRefusalCode)
	}
	var supersededRestartIntent *string
	if err := lifecycleOwner.ensureAvailable(); err != nil {
		return startedLifecycle{}, err
	}
	// A durable resize may be waiting for the new daemon's first foreground
	// slot. Do not let a fresh lifecycle change its placement in that gap.
	if mode == admissionModeFreshRequest && (kind == lifecycleKindMove || kind == lifecycleKindSuspend || kind == lifecycleKindResume || kind == lifecycleKindRestart || kind == lifecycleKindUpgradeContainer) {
		if err := lifecycleOwner.controller().State.Sessions.GetShared(sessionID).RequireNoPendingResize(); err != nil {
			return startedLifecycle{}, err
		}
	}
	if start.automaticQuotaRecovery && !lifecycleOwner.controller().Config.QuotaRecoveryEnabled() {
		return startedLifecycle{}, errAutomaticQuotaRecoveryDisabled
	}
	// The wake is decided here, under the lock that orders it against a
	// close's registration. The caller's earlier snapshot is only an early
	// answer: a close can register between the two.
	if kind == lifecycleKindUnpark {
		_, closing := lifecycleOwner.inProgressCloseKind(sessionID)
		if core.UnparkAdmissionOf(&core.UnparkAdmissionInput{CloseRequested: closing}) != core.UnparkAdmissionAdmit {
			return startedLifecycle{}, core.RefusalPreconditionf("session %s is closing; its worker was not started", sessionID)
		}
	}
	if kind == lifecycleKindMove {
		if committed := lifecycleOwner.committed(); committed != nil {
			if operation := committed.Moves.GetShared(sessionID); operation != nil &&
				moveOperationID != nil && *moveOperationID == operation.OperationID &&
				operation.QueueAdmissionIncomplete() {
				phase = lifecyclePhaseMovingDestination{}
			}
		}
	}

	var durable *core.SessionState
	if state, ok := durableSessionState(lifecycleOwner.controller(), sessionID); ok {
		durable = &state
	}
	if kind == lifecycleKindResume {
		if _, closing := lifecycleOwner.inProgressCloseKind(sessionID); closing {
			return startedLifecycle{}, core.RefusalPreconditionf("session is closing; retry Resume after close completes")
		}
	}
	// Every close of a child has the same effect. Startup recovery
	// has no caller key, while a replay has its durable MCP key; they
	// must join the same owner under this lock rather than compete.
	childClose := kind == lifecycleKindSuspend && lifecycleOwner.controller().State.Subagents.ContainsKey(sessionID)
	// Review children borrow an existing workspace. Other creates can
	// spend longer than the stall bound cloning or pulling an image.
	watchCreateStall := false
	if kind == lifecycleKindCreate {
		if child := lifecycleOwner.controller().State.Subagents.GetShared(sessionID); child != nil {
			watchCreateStall = child.Kind == core.SubagentKindReviewer
		}
	}
	lifecycle := lifecycleOwner.lifecycle
	// Completion releases ownership under this same lock. Retained
	// results answer identical retries; they cannot block a fresh
	// request just because its original waiter disappeared.
	// An Unpark has no replay key. A later wake of a parked child
	// retries even when the previous caller dropped its result.
	existing := lifecycle[sessionID]
	completedOtherRequest := existing != nil && core.CompletedReceiptIsSuperseded(
		existing.isRunning(),
		mode == admissionModeFreshRequest || start.idleAutoSuspend || (existing != nil && existing.idleAutoSuspend),
		existing.kind == kind,
		optionalStringsEqual(existing.requestKey, requestKey) && (!permanentClose || existing.permanentClose),
		kind == lifecycleKindUnpark || kind == lifecycleKindUpgradeContainer,
	)
	if existing == nil || completedOtherRequest {
		// Check before replacing a completed receipt. The owner lock keeps
		// another lifecycle from settling the destroy before registration.
		if start.recoveringDestroy {
			if err := checkPendingDestroy(sessionID); err != nil {
				return startedLifecycle{}, err
			}
		}
		if err := refuseRecoveryHold(sessionID, kind); err != nil {
			return startedLifecycle{}, err
		}
	}
	if active := lifecycle[sessionID]; active != nil && !completedOtherRequest {
		if err := active.checkRequest(sessionID, kind, requestKey, resumeWorkspaceID, childClose, permanentClose); err != nil {
			return startedLifecycle{}, err
		}
		var destroyAdmission *core.UpgradeWork
		if kind == lifecycleKindForceDestroy {
			slot := active.upgradeWork.Lock()
			if *slot != nil {
				destroyAdmission = (*slot).Clone()
			}
			active.upgradeWork.Unlock()
		}
		return startedLifecycle{
			receipt:          client.LifecycleReceipt{SessionID: sessionID, OperationID: active.operationID},
			result:           active.result.Clone(),
			acceptance:       active.acceptance.Clone(),
			destroyAdmission: destroyAdmission,
		}, nil
	}

	// A replay resumes the owner of a dormant in-place reload. The queue
	// remains held against new work throughout that reconciliation.
	if start.replayResumeID == nil && !core.LifecycleAllowedWithPendingMoveQueue(moveLifecycleRequest(kind)) && sessionruntime.MoveHasPendingQueue(sessionID) {
		return startedLifecycle{}, core.MoveQueueHeldRefusal()
	}

	// A new lifecycle. What it takes before it is registered is released on
	// every way out of this function that does not register it.
	var held lifecycleReleases
	defer held.releaseAll()
	// A destroy is waited for by a stop or handoff, up to a bound;
	// other lifecycles hold the handoff until they finish.
	// The operation's own id is also what a failure reports as its
	// reference, so a person holding "the suspension did not finish"
	// can find the daemon-log entry that says why.
	operationReference, err := core.NewCommandID("lifecycle")
	if err != nil {
		return startedLifecycle{}, err
	}
	if start.replayResumeID != nil {
		operationReference = *start.replayResumeID
	}
	// The wait notice asks the lifecycle registry for the stage
	// when it renders; the gate keeps no copy.
	describer := &lifecycleHold{state: r, sessionID: sessionID, operationID: operationReference, kind: kind}
	// Create, deferred cleanup and failed-startup cleanup restart from durable
	// state, so a handoff interrupts them instead of waiting. Shutdown still
	// joins them before the store closes.
	resumable := kind == lifecycleKindCreate || kind == lifecycleKindCleanup || kind == lifecycleKindStartupCleanup
	admit := func() (*core.UpgradeWork, error) {
		switch {
		case deferrableAdmission != nil:
			return core.UpgradeActivityUnlessDrainingDescribed(*deferrableAdmission, describer)
		case kind == lifecycleKindForceDestroy:
			if queued || start.recoveringDestroy || (origin == core.LifecycleOriginPerson && !holdsThroughDrain) {
				return core.UpgradeDestroyActivityUnlessDraining(sessionID)
			}
			return core.UpgradeDestroyActivity(sessionID)
		case mode == admissionModeHousekeepingPark:
			work, err := core.UpgradeActivityUnlessDrainingDescribed("session park admission", describer)
			if err != nil {
				return nil, &parkDeferred{}
			}
			return work, nil
		case kind == lifecycleKindUnpark:
			return core.UpgradeActivityUnlessDrainingDescribed("session unpark admission", describer)
		}
		label := "session lifecycle"
		if childClose {
			label = "subagent close admission"
		}
		if queued || (origin == core.LifecycleOriginPerson && !holdsThroughDrain) {
			return core.UpgradeActivityUnlessDrainingDescribed(label, describer)
		}
		return core.UpgradeActivityDescribed(label, describer)
	}
	if kind == lifecycleKindCreate && (queued || deferrableAdmission != nil) {
		label := "queued create admission"
		if deferrableAdmission != nil {
			label = *deferrableAdmission
		}
		createAdmission, err := core.UpgradeActivityUnlessDraining(label)
		if err != nil {
			return startedLifecycle{}, err
		}
		// A resumable create holds admission only through registration.
		defer createAdmission.Release()
	}
	// The registry lock and the admission decision together serialize Park
	// against lifecycle operations and worker replacement. A park never
	// preempts a worker owner, it defers. `ParkAdmissionOf` decides after each
	// fact, and a fact is read only once the earlier ones passed: the gate,
	// then the durable intent, then the memory slot, then handoff admission.
	var parkAdmission *core.ForegroundAdmission
	var parkMemory *core.ProjectMemorySyncGuard
	var admitted *core.UpgradeWork
	switch {
	case resumable:
	case mode == admissionModeHousekeepingPark:
		defers := func(worker core.WorkerOwnerFacts) bool {
			_, admits := core.ParkAdmissionOf(&core.ParkAdmissionInput{Worker: worker}).(core.ParkAdmissionAdmit)
			return !admits
		}
		var facts core.WorkerOwnerFacts
		gate, refusal := r.sessionGate().TryEnterForeground(sessionID, "park", origin)
		gateAdmits := refusal == nil
		facts.GateAdmits = &gateAdmits
		if gateAdmits {
			held.add(gate.Release)
		}
		if defers(facts) {
			return startedLifecycle{}, &parkDeferred{}
		}
		restart, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return startedLifecycle{}, err
		}
		restartIntent := restart != nil
		facts.RestartIntent = &restartIntent
		if defers(facts) {
			return startedLifecycle{}, &parkDeferred{}
		}
		memory, memoryFree := r.sessionGate().ProjectMemorySyncSlot(sessionID).TryExclusive()
		facts.MemorySlotFree = &memoryFree
		if memoryFree {
			held.add(memory.Release)
		}
		if defers(facts) {
			return startedLifecycle{}, &parkDeferred{}
		}
		work, workErr := admit()
		draining := workErr != nil
		facts.Draining = &draining
		if workErr == nil {
			held.add(work.Release)
		}
		if defers(facts) || workErr != nil {
			return startedLifecycle{}, &parkDeferred{}
		}
		parkAdmission, parkMemory, admitted = gate, memory, work
	default:
		work, err := admit()
		if err != nil {
			return startedLifecycle{}, err
		}
		held.add(work.Release)
		admitted = work
	}
	var destroyAdmission *core.UpgradeWork
	if kind == lifecycleKindForceDestroy && admitted != nil {
		destroyAdmission = admitted.Clone()
		held.add(destroyAdmission.Release)
	}
	upgradeWork := async.NewMutex(admitted)
	var moveGuard *sessionruntime.MoveMutationGuard
	if kind == lifecycleKindMove {
		guard, err := sessionruntime.ReserveMoveMutation(sessionID)
		if err != nil {
			return startedLifecycle{}, err
		}
		moveGuard = guard
		held.add(guard.Close)
	}
	var operationControl LifecycleControl
	if control != nil {
		operationControl = *control
	} else {
		operationControl = NewLifecycleControl()
	}
	// The last refusal: past this point the lifecycle is registered. A
	// caller that holds its control can cancel at any time without the
	// owner lock, so the commit is what decides between the two. A cancel
	// accepted first refuses admission, as one accepted before `decide`'s
	// check does, and nothing has been changed for it.
	if lifecycleCommitDecided != nil {
		lifecycleCommitDecided(sessionID)
	}
	_, retiring := phase.(lifecyclePhaseRetiringContainer)
	if lifecycleStartsCommitted(kind, durable) ||
		// Automatic teardown completes an already accepted stop;
		// there is no rollback once it owns the environment.
		(origin == core.LifecycleOriginAutomatic && kind.isTeardown()) ||
		(kind == lifecycleKindUpgradeContainer && retiring) {
		if !(operationControl.GrantCommit() || operationControl.isCommitted()) {
			return startedLifecycle{}, core.OperationCancelled("operation cancelled while waiting for lifecycle admission")
		}
	}
	if completedOtherRequest {
		// Superseded only now, so a refusal above leaves the old result
		// and its durable Restart owner intact.
		removed := lifecycle[sessionID]
		delete(lifecycle, sessionID)
		if kind != lifecycleKindUpgradeContainer && !kind.isTeardown() {
			supersededRestartIntent = removed.restartIntent
		}
	}
	cancelled := operationControl.Cancelled
	resultTx, resultRx := async.NewWatch[*lifecycleResult](nil)
	immediateAcceptance := acceptance == nil
	var wakeAccepted *async.WatchSender[*async.Result[struct{}]]
	switch {
	case acceptance != nil:
	case kind == lifecycleKindUnpark:
		wakeAccepted, acceptance = async.NewWatch[*async.Result[struct{}]](nil)
	default:
		acceptance = settledLifecycleWatch(struct{}{})
	}
	var stallProgressChanged *async.Notify
	if watchCreateStall || kind == lifecycleKindUnpark {
		stallProgressChanged = async.NewNotify()
	}
	progress := newLifecycleProgress()
	progress.stallProgressChanged = stallProgressChanged
	var closeHold *core.CloseKindGuard
	if kind == lifecycleKindSuspend && permanentClose && immediateAcceptance {
		closeHold = r.sessionGate().AcquireCloseKind(sessionID, core.CloseKindClose)
	}
	lifecycle[sessionID] = &activeLifecycle{
		idleAutoSuspend:       start.idleAutoSuspend,
		closeHold:             closeHold,
		permanentClose:        permanentClose,
		origin:                origin,
		moveOperationID:       moveOperationID,
		restartIntent:         nil,
		retireRefusedRestart:  false,
		upgradeWork:           upgradeWork,
		phase:                 phase,
		operationID:           operationReference,
		control:               operationControl,
		kind:                  kind,
		startedAtEpochSeconds: epochSeconds(),
		activeStages: map[core.ProvisionStage]struct {
			V0 int
			V1 uint64
		}{},
		progress:          progress,
		resumeWorkspaceID: resumeWorkspaceID,
		resumeDestination: nil,
		notice:            nil,
		requestKey:        requestKey,
		upgradeRetryKey:   start.upgradeRetryKey,
		moveGuard:         moveGuard,
		result:            resultRx.Clone(),
		acceptance:        acceptance.Clone(),
		wakeAccepted:      wakeAccepted,
	}
	lifecycle[sessionID].resumeIntent.Store(start.replayResumeID)
	r.wakeMailboxSessionLocked(lifecycleOwner, sessionID)
	r.publishRevision()
	receipt := client.LifecycleReceipt{SessionID: sessionID, OperationID: operationReference}
	// The task owns what was taken above from here on, and releases it.
	held.disarm()
	task := &lifecycleTask{
		onExit:                  start.onExit,
		checkpointWorker:        start.checkpointWorker,
		withoutCheckpoint:       start.withoutCheckpoint,
		state:                   r,
		parkedResume:            start.parkedResume,
		sessionID:               sessionID,
		kind:                    kind,
		origin:                  origin,
		operationReference:      operationReference,
		startedAt:               time.Now(),
		operationControl:        operationControl,
		cancelled:               cancelled,
		work:                    work,
		upgradeWork:             upgradeWork,
		parkAdmission:           parkAdmission,
		parkMemory:              parkMemory,
		watchCreateStall:        watchCreateStall,
		stallProgressChanged:    stallProgressChanged,
		supersededRestartIntent: supersededRestartIntent,
		moveOperationID:         moveOperationID,
		resultTx:                resultTx,
		completedChannel:        resultRx.Clone(),
	}
	goLogged("lifecycle operation", task.run)
	return startedLifecycle{
		receipt:          receipt,
		result:           resultRx,
		acceptance:       acceptance,
		destroyAdmission: destroyAdmission,
	}, nil
}

// lifecycleReleases is what a lifecycle admission has taken so far, with
// the way to give each back. Rust releases these by dropping them on every
// early return; here the admitting function defers releaseAll and disarms
// it once the lifecycle's task owns them.
type lifecycleReleases struct {
	releases []func()
}

// reserveFenceGroup serializes fencing with lifecycle admission for the whole
// environment. IDs must be in owner-before-descendant order.
func (r *RuntimeState) reserveFenceGroup(ids []string) (map[string]*core.ForegroundAdmission, func(), bool) {
	type reservation struct {
		gates    map[string]*core.ForegroundAdmission
		previous map[string]*activeLifecycle
		entries  map[string]*activeLifecycle
		senders  []*async.WatchSender[*lifecycleResult]
	}
	res := withOwner(r, func(owner *runtimeStateOwner) *reservation {
		if owner.ensureAvailable() != nil {
			return nil
		}
		for _, id := range ids {
			active := owner.lifecycle[id]
			_, closing := owner.inProgressCloseKind(id)
			if len(owner.lifecycleIntents[id]) != 0 || closing || (active != nil && (active.isRunning() || active.restartIntent != nil)) {
				return nil
			}
		}
		v := &reservation{gates: make(map[string]*core.ForegroundAdmission), previous: make(map[string]*activeLifecycle), entries: make(map[string]*activeLifecycle)}
		for _, id := range ids {
			if _, duplicate := v.gates[id]; duplicate {
				for _, held := range v.gates {
					held.Release()
				}
				return nil
			}
			gate, refusal := owner.sessionGate.TryEnterForeground(id, "ec2 spot host fencing", core.LifecycleOriginAutomatic)
			if refusal != nil {
				for _, held := range v.gates {
					held.Release()
				}
				return nil
			}
			v.gates[id] = gate
		}
		for _, id := range ids {
			tx, rx := async.NewWatch[*lifecycleResult](nil)
			control := NewLifecycleControl()
			control.GrantCommit()
			entry := &activeLifecycle{kind: lifecycleKindFence, origin: core.LifecycleOriginAutomatic, idleAutoSuspend: true, phase: lifecyclePhaseExecuting{}, control: control, result: rx, upgradeWork: async.NewMutex[*core.UpgradeWork](nil), progress: newLifecycleProgress()}
			v.previous[id] = owner.lifecycle[id]
			v.entries[id] = entry
			v.senders = append(v.senders, tx)
			owner.lifecycle[id] = entry
		}
		return v
	})
	if res == nil {
		return nil, nil, false
	}
	return res.gates, func() {
		withOwner(r, func(owner *runtimeStateOwner) struct{} {
			for _, id := range ids {
				if owner.lifecycle[id] == res.entries[id] {
					if prior := res.previous[id]; prior != nil {
						owner.lifecycle[id] = prior
					} else {
						delete(owner.lifecycle, id)
					}
				}
			}
			for _, gate := range res.gates {
				gate.Release()
			}
			return struct{}{}
		})
		for _, tx := range res.senders {
			tx.SendReplace(&lifecycleResult{Value: daemonLifecycleResultDone{}})
			tx.Close()
		}
		for _, entry := range res.entries {
			entry.result.Close()
		}
		r.publishRevision()
	}, true
}

func (l *lifecycleReleases) add(release func()) {
	l.releases = append(l.releases, release)
}

func (l *lifecycleReleases) releaseAll() {
	for index := len(l.releases) - 1; index >= 0; index-- {
		l.releases[index]()
	}
	l.releases = nil
}

func (l *lifecycleReleases) disarm() {
	l.releases = nil
}

// lifecycleCleanup owns resources across preparation and settlement. During
// shutdown Join can return while work is still acquiring a resource.
type lifecycleCleanup struct {
	mu      sync.Mutex
	closed  bool
	actions lifecycleReleases
}

func (c *lifecycleCleanup) add(fn func()) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		fn()
		return
	}
	c.actions.add(fn)
	c.mu.Unlock()
}

func (c *lifecycleCleanup) release() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	actions := c.actions
	c.actions.disarm()
	c.mu.Unlock()
	actions.releaseAll()
}

// optionalStringsEqual is `Option<String> == Option<String>`.
func optionalStringsEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// lifecycleOutcome is what a lifecycle's work answered.
type lifecycleOutcome struct {
	value daemonLifecycleResult
	err   error
}

// lifecycleTask is the task a lifecycle runs under: it takes the session's
// foreground admission, runs the work, settles the durable records around
// it, and publishes the result. It is owned by the daemon, not by whoever
// requested the lifecycle, so the operation finishes if the requester leaves.
type lifecycleTask struct {
	onExit                  func()
	checkpointWorker        bool
	withoutCheckpoint       bool
	parkedResume            *client.ResumeSessionRequest
	state                   *RuntimeState
	sessionID               string
	kind                    lifecycleKind
	origin                  core.LifecycleOrigin
	operationReference      string
	startedAt               time.Time
	operationControl        LifecycleControl
	cancelled               *atomic.Bool
	work                    lifecycleWork
	upgradeWork             *async.Mutex[*core.UpgradeWork]
	parkAdmission           *core.ForegroundAdmission
	parkMemory              *core.ProjectMemorySyncGuard
	watchCreateStall        bool
	stallProgressChanged    *async.Notify
	supersededRestartIntent *string
	moveOperationID         *string
	// settling is set once an earlier pass handed over to its settle step.
	settling         bool
	resultTx         *async.WatchSender[*lifecycleResult]
	completedChannel lifecycleWatch
}

func failedLifecycleResult(failure lifecycleFailure) lifecycleResult {
	return lifecycleResult{Err: &failure}
}

// Called under the lifecycle owner lock. Both callers run the write outside
// the lock. Completion joins it before releasing the session, even if the
// Cancel request disconnected or shutdown interrupted target cleanup.
func (a *activeLifecycle) suspendCancellation(record *core.SessionRecord) func() error {
	if a.recordSuspendCancel == nil && record != nil && record.State == core.SessionStateClosing {
		a.recordSuspendCancel = sync.OnceValue(func() error {
			return store.RecordClosingCancelRequested(record)
		})
	}
	return a.recordSuspendCancel
}

func (t *lifecycleTask) run() {
	ctx := context.Background()
	state := t.state
	sessionID := t.sessionID
	kind := t.kind
	// A task that ends without a result drops these: the admission is
	// released and the waiters see the sender gone.
	defer t.resultTx.Close()
	if t.onExit != nil {
		defer t.onExit()
	}
	admissionGuard := lifecycleAdmission{value: t.upgradeWork}
	defer admissionGuard.Drop()
	defer t.parkMemory.Release()
	defer t.parkAdmission.Release()

	// The operation waits synchronously for target commands, archive
	// copies and similar I/O. It runs on its own goroutine, off the
	// scheduler's accounting, so those waits never hold one of the workers
	// that serve every other request. This task keeps the admission and
	// publishes the result; the daemon's `blocking` helper is not used
	// because it would add an admission hold of its own.
	executor := newDaemonStageReportingExecutor(t.operationControl.executor(), state, sessionID)
	var prepared *controller.PreparedWorker
	defer func() { prepared.Close() }()
	var foregroundHold *core.ForegroundAdmission
	defer func() { foregroundHold.Release() }()
	var result lifecycleResult
	for {
		var admission *core.ForegroundAdmission
		var foregroundErr error
		if t.parkAdmission != nil {
			admission = t.parkAdmission
		} else {
			if prepared == nil && t.checkpointWorker && !t.settling {
				prepared, foregroundErr = t.prepareBetweenPasses(ctx, &executor, &lifecyclePreparation{prepare: t.prepareCheckpointWorker})
			} else if kind == lifecycleKindUnpark {
				foregroundErr = executor.BeginResumableWork()
				if foregroundErr == nil {
					watchCtx, stopWatch := context.WithCancel(ctx)
					stalled := t.watchStall(watchCtx)
					prepared, foregroundErr = t.prepareUnparkWorker(ctx, unparkTimeout)
					stopWatch()
					if stall := <-stalled; stall != nil {
						foregroundErr = errors.New(*stall)
					}
				}
			}
			if foregroundErr == nil {
				label := kind.labelText()
				if kind == lifecycleKindMove && t.origin == core.LifecycleOriginAutomatic {
					label = "automatic Move"
				}
				if t.settling {
					// Only admission ignores the cancel. The work retains its real control.
					settlement := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, sessionID)
					admission, foregroundErr = state.sessionGate().EnterForeground(ctx, sessionID, label, t.origin, new(atomic.Bool), &settlement)
				} else {
					admission, foregroundErr = state.sessionGate().EnterForeground(ctx, sessionID, label, t.origin, t.cancelled, &executor)
				}
			}
		}
		switch {
		// A Move cancelled before it owned the session did no source work. It
		// ends as it does when the cancel lands in the startup delivery wait
		// below: cancelled, not failed.
		case foregroundErr != nil && kind == lifecycleKindMove && !t.settling && t.cancelled.Load():
			result = lifecycleResult{Value: daemonLifecycleResultDone{}}
		case foregroundErr != nil:
			result = failedLifecycleResult(lifecycleFailureOf(foregroundErr))
		default:
			if t.watchCreateStall {
				withOwner(state, func(owner *runtimeStateOwner) struct{} {
					if active, ok := owner.lifecycle[sessionID]; ok {
						active.progress.lastStageChange = time.Now()
					}
					return struct{}{}
				})
			}
			foregroundHold = admission
			sessionAdmission := admission.Admission()
			owned := prepared
			prepared = nil
			var request *lifecyclePreparation
			result, request = t.execute(ctx, sessionAdmission, owned)
			if request == nil {
				break
			}
			foregroundHold.Release()
			foregroundHold = nil
			if request.settle != nil {
				t.work, t.settling = request.settle, true
			}
			prepared, foregroundErr = t.prepareBetweenPasses(ctx, &executor, request)
			if t.settling && foregroundErr != nil {
				prepared = &controller.PreparedWorker{Err: foregroundErr}
				continue
			}
			if foregroundErr == nil {
				continue
			}
			result = failedLifecycleResult(lifecycleFailureOf(foregroundErr))
		}
		break
	}
	// Release resources before publishing a result, even if admission
	// failed before a requested settlement could run.
	if t.onExit != nil {
		t.onExit()
	}
	if kind == lifecycleKindRestart || kind == lifecycleKindUpgradeContainer {
		// End cancellation and decide durable release under the same owner
		// lock, before another lifecycle can enter.
		releaseIntent := withOwner(state, func(owner *runtimeStateOwner) *string {
			active, ok := owner.lifecycle[sessionID]
			if !ok {
				panic("Restart owns its lifecycle until completion")
			}
			userCancelled := active.cancelledRestartReleasesIntent()
			active.phase = lifecyclePhaseCompletingRestart{}
			if userCancelled && active.restartIntent != nil {
				intent := *active.restartIntent
				return &intent
			}
			return nil
		})
		if releaseIntent != nil {
			if err := state.releaseRestartIntent(ctx, sessionID, *releaseIntent); err != nil {
				result = failedLifecycleResult(lifecycleFailureOf(err))
			}
		}
	}
	// Cancelling a pending upgrade changes no environment.
	// Once its durable intent is released, cancellation is a
	// successful outcome rather than a session failure.
	if kind == lifecycleKindUpgradeContainer && withOwner(state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[sessionID]
		return ok && active.control.cancelAccepted() && active.restartIntent == nil
	}) {
		result = lifecycleResult{Value: daemonLifecycleResultDone{}}
	}
	// One read of the control: which cancel won, and whether shutdown has
	// stopped the work's commands.
	var resumeIntent *string
	var cancelCause any
	var recordSuspendCancel func() error
	var cancelled, cancelledForFailure, shutdownCancel, stopped, deadHostInterrupted bool
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok {
			if resumeIntent = active.resumeIntent.Load(); resumeIntent != nil {
				active.control.GrantCommit() // End cancellation before deciding who owns the row.
			}
			if kind == lifecycleKindSuspend {
				// Finish the race with direct phone cancellation too. The
				// control retains the winning cause even if shutdown later
				// interrupts a person's rollback.
				active.control.GrantCommit()
			}
			cancelled, cancelledForFailure, shutdownCancel = active.control.cancelState()
			if kind == lifecycleKindSuspend && cancelled && !shutdownCancel {
				recordSuspendCancel = active.suspendCancellation(owner.controller().State.Sessions.GetShared(sessionID))
			}
			stopped = active.control.StoppedForShutdown()
			deadHostInterrupted = active.control.interruptedForDeadHost()
			if shutdownCancel {
				cancelled = false
			}
			if cause, found := active.control.cancelCause(); found {
				cancelCause = cause
			}
		}
		return struct{}{}
	})
	var suspendCancelErr error
	if recordSuspendCancel != nil {
		if suspendCancelErr = recordSuspendCancel(); suspendCancelErr != nil {
			result = failedLifecycleResult(lifecycleFailureOf(fmt.Errorf("record Suspend cancellation: %w", suspendCancelErr)))
		}
	}
	var handedOff bool
	stoppedForShutdown := func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle[sessionID]
			return ok && active.control.StoppedForShutdown()
		})
	}
	switch kind {
	case lifecycleKindSuspend, lifecycleKindRestart, lifecycleKindUpgradeContainer, lifecycleKindCleanup, lifecycleKindArchiveStopped:
		handedOff = suspendCancelErr == nil && stoppedForShutdown()
	case lifecycleKindCreate:
		// A create a person cancelled ends here, even when shutdown stopped
		// its cleanup.
		handedOff = t.operationControl.cancelledForShutdown()
	case lifecycleKindResume:
		// Shutdown can also leave a partial or already started destination.
		// Only a clean replacement rollback transfers the retry.
		failure, failed := lifecycleFailureOfResult(result)
		handedOff = failed && failure.replacementResumeHandedOff
		if resumeIntent != nil {
			var err error
			if failed && !cancelled && !cancelledForFailure && !deadHostInterrupted &&
				(stopped || shutdownCancel || isUpgradeHandoffRefusal(lifecycleResultError(result.Err))) {
				var row *store.SessionResumeIntent
				row, err = store.LoadSessionResumeIntent(sessionID)
				handedOff = row != nil && row.OperationID == *resumeIntent
			} else {
				err = store.DeleteSessionResumeIntent(sessionID, *resumeIntent)
			}
			if err != nil {
				result = failedLifecycleResult(lifecycleFailureOf(err))
			}
		}
	case lifecycleKindPark, lifecycleKindStartupCleanup:
		// One that finished anyway left nothing for the replacement.
		handedOff = result.Err != nil && stopped
	case lifecycleKindMove:
		// A Move that failed once shutdown stopped it left its durable row
		// unsettled, and the next daemon's recovery resumes it. One that a
		// person or a failure cancelled first failed on its own, even when
		// shutdown then stopped its cleanup.
		handedOff = result.Err != nil && stopped && !cancelled && !cancelledForFailure
	case lifecycleKindUnpark:
		// Unpark's last gate check is EndResumableWork("session unpark
		// launch"), before BeginUnpark and StartWorkerDurably, so a handoff
		// refusal means no launch was committed. When shutdown's cancel won
		// the control, the wake did not fail if all it ended with is a
		// cancellation: no step that settles a wake's failure for good ends
		// so, and whoever asked for the wake asks the next daemon (#3014).
		// Nor did it fail if the controller left its launched boot pending:
		// the next daemon's actor settles that boot (#2937). Every other
		// failure is reported, whenever shutdown arrives, and so is any
		// failure of a wake a person or a failure cancelled first.
		failure, failed := lifecycleFailureOfResult(result)
		handedOff = failed && (isUpgradeHandoffRefusal(lifecycleResultError(result.Err)) ||
			(shutdownCancel && (failure.cancellationOnly || failure.wakeBootPending)))
	default:
	}
	// The replacement owns the retained locator. This is
	// neither a teardown failure nor a caller refusal.
	replacementOwnsCleanup := handedOff && (kind == lifecycleKindCleanup || kind == lifecycleKindStartupCleanup)
	if replacementOwnsCleanup {
		result = lifecycleResult{Value: daemonLifecycleResultDone{}}
	}
	if handedOff && kind == lifecycleKindArchiveStopped && result.Err != nil {
		yieldReason := core.RefusalPreconditionf("archive yielded to daemon handoff").WithCode(archiveHandoffRefusal)
		result = failedLifecycleResult(lifecycleFailureOf(yieldReason))
	}
	// The outcome lines below describe the work: its result as it stands
	// here and its control as read above, before the controller reload. The reload
	// is reported on its own, so neither can hide or repeat the other.
	outcome := result
	if err := state.ReloadController(ctx); err != nil {
		reloadError := fmt.Sprintf("reload daemon state after lifecycle operation for %s: %s", sessionID, errorChainText(err))
		slog.Error("could not reload the controller after a lifecycle operation", "session_id", sessionID, "reference", t.operationReference, "error", typedDetailError{reloadError, err})
		// The caller learns that the daemon's state may be stale. A
		// cleanup that yielded stays done: its waiters read an error as a
		// retry this daemon still owns, and the replacement owns it.
		if result.Err == nil && !replacementOwnsCleanup {
			reloadFailure := lifecycleFailureInternal(reloadError)
			reloadFailure.loggedReference = t.operationReference
			result = failedLifecycleResult(reloadFailure)
		}
	}
	failure, failed := lifecycleFailureOfResult(result)
	// A create or resume that failed owns its record. If it did
	// not get as far as rolling that record back, the stored
	// error is applied here, because nothing else will.
	if failed && !handedOff {
		switch kind {
		case lifecycleKindCreate, lifecycleKindResume, lifecycleKindRestart, lifecycleKindUpgradeContainer:
			state.failUnfinishedProvisioning(ctx, sessionID, failure.detail)
		default:
		}
	}
	// A close is accepted asynchronously: its caller has been
	// answered and the CLI has already printed `closing <id>`
	// and exited. A failure puts the record back in the state
	// it had, so without this the person is never told (#1081).
	// When the request was refused synchronously BEFORE
	// acceptance (e.g. suspend preflight refusing untracked
	// files or an unconfirmed `--without-checkpoint`), the
	// caller already received the refusal and the session was
	// never touched, so do not stamp `last_error` onto the
	// live session.
	lifecycleWasAccepted := withOwner(state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[sessionID]
		if !ok {
			return true
		}
		accepted := active.acceptance.Borrow()
		return accepted != nil && accepted.Err == nil
	})
	// Input can be waiting on a wake without a receipt, so the conversation
	// hears of every failed one, except one that the daemon's store stopped. A
	// refusal or a cancellation decides instead when there is one. Before its
	// start is saved, whoever asked for such a wake is still waiting: queued
	// input and mail try again and report that themselves, and anyone else gets
	// the error. After that, the controller returns the store's failure only
	// while the boot is still the store's to settle, never once the worker is
	// known to have failed: the session stays Running with its boot, and the
	// session's actor finishes it.
	savedWake := lifecycleWasAccepted
	storeStoppedWake := false
	if failure, failed := lifecycleFailureOfResult(outcome); failed {
		storeStoppedWake = failure.localStore && kind == lifecycleKindUnpark &&
			failure.refusal == nil && !cancelled && !cancelledForFailure && !stopped
		// Every reader of the result gets this decision, not only this report.
		failure.localStore = storeStoppedWake
		// A policy refusal before BeginUnpark is returned to the caller.
		// Only an actual wake failure also needs a conversation notice.
		if kind == lifecycleKindUnpark && !failure.wakeRefused {
			lifecycleWasAccepted = true
		}
	}
	failureRecorded := false
	if failed && !handedOff && lifecycleWasAccepted {
		switch kind {
		case lifecycleKindSuspend, lifecycleKindRestart, lifecycleKindUpgradeContainer:
			failureRecorded = state.recordLifecycleFailure(ctx, sessionID, t.operationReference, failure, kind.failureKind())
		default:
		}
	}
	// A destroy is accepted once BeginSessionDestroy (or a retired-harness
	// destroy's own acceptance) committed. One that failed before then left
	// the session as it was, so startup must not finish it as a destroy.
	if failed && lifecycleWasAccepted && (kind == lifecycleKindForceDestroy || kind == lifecycleKindDestroyStopped) {
		state.recordLifecycleFailure(ctx, sessionID, t.operationReference, failure, kind.failureKind())
	}
	if err := reachTestHook(ctx, "lifecycle_reservation_before_result_publication"); err != nil {
		result = failedLifecycleResult(lifecycleFailureInternal(fmt.Sprintf("test lifecycle publication hook failed: %s", errorChainText(err))))
		failure, failed = lifecycleFailureOfResult(result)
	}
	outcomeFailure, outcomeFailed := lifecycleFailureOfResult(outcome)
	if kind == lifecycleKindCreate {
		elapsed := time.Since(t.startedAt).Milliseconds()
		switch {
		case handedOff:
			// Shutdown stopped the create. Whether the replacement daemon
			// continues it or it was rolled back is decided by the create
			// path; the error, when there is one, says which.
			attrs := []any{"session_id", sessionID, "elapsed_ms", elapsed, "outcome", "stopped_by_shutdown"}
			if outcomeFailed {
				attrs = append(attrs, "error", outcomeFailure.detail)
			}
			slog.Info("session launch finished", attrs...)
		case outcomeFailed && cancelled && !cancelledForFailure:
			slog.Info("session launch finished", "session_id", sessionID, "elapsed_ms", elapsed, "outcome", "cancelled", "error", outcomeFailure.detail)
		case outcomeFailed:
			slog.Info("session launch finished", "session_id", sessionID, "elapsed_ms", elapsed, "outcome", "failed", "error", outcomeFailure.detail)
		default:
			slog.Info("session launch finished", "session_id", sessionID, "elapsed_ms", elapsed, "outcome", "succeeded")
		}
	}
	_, deferredCleanup := result.Value.(daemonLifecycleResultDeferredCleanup)
	deferredCleanup = deferredCleanup && result.Err == nil
	// Only an ERROR gives the viewer a log reference. Archive batches
	// and unsaved store-stopped wakes leave reporting to the requester.
	if handedOff {
		attrs := []any{"session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference}
		if outcomeFailed {
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("the server is shutting down"))
			attrs = append(attrs, "error", outcomeFailure.detail)
		}
		slog.Info("lifecycle operation yielded to the replacement daemon", attrs...)
	} else if outcomeFailed {
		switch {
		case !lifecycleWasAccepted && outcomeFailure.refusal != nil && kind == lifecycleKindSuspend:
			// Every suspend refusal, whether the daemon's own checks or the
			// worker's idle reservation refused it, so its reason can be read
			// from the log afterward.
			slog.Info("suspend refused", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "error", outcomeFailure.detail)
		case !lifecycleWasAccepted && outcomeFailure.refusal != nil:
			slog.Debug("lifecycle operation refused", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "error", outcomeFailure.detail)
		case kind == lifecycleKindArchiveStopped:
			// The archive batch reports errors, including those
			// raised before a lifecycle operation is started.
			slog.Debug("lifecycle operation failed", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "cancel_cause", cancelCause, "error", outcomeFailure.detail)
		case cancelledForFailure || suspendCancelErr != nil:
			outcomeFailure.loggedReference = t.operationReference
			slog.Error("lifecycle operation failed", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "cancel_cause", cancelCause, "error", outcomeFailure.logError())
		case deadHostInterrupted && outcomeFailure.cancellationOnly:
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("operation cancelled"))
			slog.Debug("lifecycle operation cancelled", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "cancel_cause", cancelCause, "error", outcomeFailure.detail)
		case outcomeFailure.retryScheduled:
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("Cleanup after the failed launch did not finish. Mjolnir will retry it automatically."))
			slog.Debug("lifecycle cleanup will retry", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "error", outcomeFailure.detail)
		case outcomeFailure.reason != nil && *outcomeFailure.reason == sessiontypes.LifecycleFailureReasonSuspendPending:
			// The suspension stays pending and recovery reconciles it,
			// whether or not a cancel preceded it.
			outcomeFailure.refuseViewer(core.RefusalPreconditionMsg(outcomeFailure.reason.Words()))
			slog.Warn("lifecycle operation left a suspension pending", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "reason", *outcomeFailure.reason, "error", outcomeFailure.detail)
		case cancelled && outcomeFailure.cancellationOnly:
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("operation cancelled"))
			slog.Debug("lifecycle operation cancelled", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "cancel_cause", cancelCause, "error", outcomeFailure.detail)
		case cancelled:
			// A person's cancellation stays below ERROR even if cleanup failed (#1989, #2050).
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("operation cancelled"))
			slog.Info("lifecycle operation cancelled", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "cancel_cause", cancelCause, "error", outcomeFailure.detail)
		case stopped:
			// Daemon exit stopped the work. Whatever the work returned is
			// an expected interruption here, even when a rollback turned
			// the cancellation into text (#2050).
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("the server is shutting down"))
			slog.Info("lifecycle operation stopped by daemon exit", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "error", outcomeFailure.detail)
		case storeStoppedWake && savedWake:
			outcomeFailure.refuseViewer(core.RefusalPreconditionf("operation observation is unavailable; check session status"))
			slog.Warn("a started session wake could not use the daemon's store; the session's actor finishes it", "session_id", sessionID, "reference", t.operationReference, "error", outcomeFailure.detail)
		case storeStoppedWake:
			slog.Debug("a session wake could not use the daemon's store; its requester retries or is told", "session_id", sessionID, "reference", t.operationReference, "error", outcomeFailure.detail)
		default:
			outcomeFailure.loggedReference = t.operationReference
			slog.Error("lifecycle operation failed", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "cancel_cause", cancelCause, "error", outcomeFailure.logError())
		}
	}
	if moved, ok := outcome.Value.(daemonLifecycleResultMove); !outcomeFailed && ok {
		moved = t.reportMoveOutcome(moved, handedOff, stopped, cancelled, cancelledForFailure, cancelCause)
		// A controller reload failure may have replaced the work's result.
		if _, stillMove := result.Value.(daemonLifecycleResultMove); result.Err == nil && stillMove {
			result.Value = moved
		}
	}
	// The retry owner reports the failure once across attempts.
	var failureNotice *l10n.Message
	deadHostCancelled := failed && deadHostInterrupted && failure.cancellationOnly
	if moved, isMove := result.Value.(daemonLifecycleResultMove); failed && !deadHostCancelled && !failure.retryScheduled && !handedOff && lifecycleWasAccepted && !storeStoppedWake {
		notice := failure.publicWords(kind.failurePrefixWords(), t.operationReference)
		failureNotice = &notice
	} else if result.Err == nil && isMove {
		failureNotice = publishedMoveFailure(moved.value)
	}
	// Serialize final Move refusal disposition against any late
	// startup enqueue, including cancellation before source work.
	releaseStartupEnqueue := func() {}
	if kind == lifecycleKindMove {
		state.startupEnqueue.Lock()
		releaseStartupEnqueue = sync.OnceFunc(state.startupEnqueue.Unlock)
		defer releaseStartupEnqueue()
	}
	restoreFailedMove := kind == lifecycleKindMove && withOwner(state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[sessionID]
		return ok && !active.control.StoppedForShutdown() && (result.Err != nil || active.control.cancelAccepted())
	})
	if restoreFailedMove && t.moveOperationID != nil {
		moveOrigin := *t.moveOperationID
		words := l10n.Msg("Move was cancelled before destination delivery")
		reason := words.English()
		if failed {
			reason = "Move failed before destination delivery: " + failure.detail
			detail := refusalOrDetail(failure.refusal, failure.detail)
			words = l10n.Msg("Move failed before destination delivery: %s", detail)
		}
		// The store tells the conversation in the same transaction; the
		// completion below publishes the draft and delivers that notice.
		_, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.RefusePendingMoveStartupPrompts(sessionID, moveOrigin, reason, words)
		})
		switch {
		case err == nil:
		case errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) || core.IsRuntimeShuttingDown(err):
			slog.Debug("Move prompt disposition remains saved", "session_id", sessionID, "error", errorChainText(err))
		default:
			slog.Warn("could not return the Move's queued prompts; startup delivery will", "session_id", sessionID, "error", errorChainText(err))
		}
	}
	// The notice's command identity is committed before the
	// result becomes visible. Delivery after publication can
	// therefore lose the worker without losing the sentence.
	var pendingNotice *store.SessionNotice
	if failureNotice != nil {
		words := *failureNotice
		notice, err := blocking(ctx, func() (store.SessionNotice, error) {
			return store.EnqueueSessionNoticeOf(sessionID, words)
		})
		if err == nil {
			pendingNotice = &notice
		} else {
			slog.Warn("could not persist failed session action notice", "session_id", sessionID, "error", errorChainText(err))
		}
	}
	// A Restart refused for good retires its intent only after its refusal
	// is saved. Until then the intent stays, and the next daemon start
	// replays it and tells the person again.
	if failureRecorded && pendingNotice != nil {
		refused := withOwner(state, func(owner *runtimeStateOwner) *string {
			if active, ok := owner.lifecycle[sessionID]; ok && active.retireRefusedRestart && active.restartIntent != nil {
				intent := *active.restartIntent
				return &intent
			}
			return nil
		})
		if refused != nil {
			if err := state.releaseRestartIntent(ctx, sessionID, *refused); err != nil {
				slog.Warn("could not retire a refused Restart; the next daemon start replays it", "session_id", sessionID, "error", errorChainText(err))
			}
		}
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.completeLifecycle(sessionID, t.operationReference, result)
		state.wakeMailboxSessionLocked(owner, sessionID)
		// Waiters and state readers cross the same completion boundary.
		t.parkMemory.Release()
		foregroundHold.Release()
		published := result
		t.resultTx.SendReplace(&published)
		if active := owner.lifecycle[sessionID]; active != nil && active.wakeAccepted != nil {
			active.wakeAccepted.Close()
		}
		return struct{}{}
	})
	state.publishRevision()
	state.wakeKeepS3Cleanup()
	state.wakeDeadHostRetirementForSession(sessionID)
	releaseStartupEnqueue()
	// Keep the notice under upgrade admission, but publish the
	// result first: the relay actor can queue submissions
	// behind a lease. A durable row survives a worker that is
	// already gone; this task only shortens the wait for one
	// that is still attached.
	if pendingNotice == nil && failureNotice != nil {
		if err := state.recordLifecycleNotice(ctx, sessionID, *failureNotice); err != nil {
			slog.Warn("could not record failed session action in conversation", "session_id", sessionID, "error", errorChainText(err))
		}
	}
	// Also flushes notices left by an earlier failure: this
	// operation started a new worker or left the one that
	// still owes the notice.
	spawnPendingNoticeDelivery(state, sessionID)
	// Hand off under daemon ownership even if the requesting
	// client disconnects. The completed close remains visible
	// until the cleanup replaces it in the lifecycle map.
	if deferredCleanup {
		if _, err := state.startDeferredCleanup(ctx, sessionID); err != nil {
			if !isUpgradeHandoffRefusal(err) {
				slog.Warn("could not start retained cleanup", "session_id", sessionID, "error", errorChainText(err))
				state.pushNoticef(sessionID, "Container cleanup could not start; retry cleanup from the stopped session.")
			}
			withOwner(state, func(owner *runtimeStateOwner) struct{} {
				for id, active := range owner.lifecycle {
					if active.result.SameChannel(t.completedChannel) {
						delete(owner.lifecycle, id)
					}
				}
				return struct{}{}
			})
		}
	}
	state.publishRevision()
}

// reportMoveOutcome keeps the viewer response with the decision to log a
// Move failure. The operation ID alone does not imply an ERROR was logged.
func (t *lifecycleTask) reportMoveOutcome(moved daemonLifecycleResultMove, handedOff, stopped, cancelled, cancelledForFailure bool, cancelCause any) daemonLifecycleResultMove {
	if handedOff {
		refusal, _ := server.ExpectedFailureRefusal(server.ApiFailureHandoff())
		moved.viewerRefusal = &refusal
		return moved
	}
	// A Move that yields to daemon exit reports "interrupted" with no error.
	// An in-place Move interrupted while awaiting reconciliation in ordinary
	// operation also reports "interrupted"; only the first is logged here.
	if moved.value.Outcome != "failed" && moved.value.Outcome != "cancelled" && !(moved.value.Outcome == "interrupted" && stopped) {
		return moved
	}
	sessionID, kind := t.sessionID, t.kind
	// The public sentence when the Move has one; otherwise the error
	// text it stored, so the line says what needs attention. This is
	// the local log only: the notice uses the public sentence alone,
	// and telemetry never sends error text.
	var detail string
	if moved.value.PublicError != nil {
		detail = *moved.value.PublicError
	} else if moved.value.Error != nil {
		detail = *moved.value.Error
	}
	switch {
	case stopped && !cancelledForFailure:
		refusal := core.RefusalPreconditionf("the server is shutting down")
		moved.viewerRefusal = &refusal
		slog.Info("lifecycle operation stopped by daemon exit", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "move_operation_id", moved.value.OperationID, "error", detail)
	case cancelledForFailure || (moved.value.Outcome == "failed" && !cancelled):
		moved.loggedReference = t.operationReference
		slog.Error("lifecycle operation failed", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "move_operation_id", moved.value.OperationID, "cancel_cause", cancelCause, "error", detail)
	case moved.value.Outcome == "cancelled" || cancelled:
		refusal := core.RefusalPreconditionf("operation cancelled")
		moved.viewerRefusal = &refusal
		// A cancelled Move keeps only the error's text, so include its
		// raw diagnostic in this local INFO line even for pure cancellation.
		if moved.value.Outcome == "cancelled" {
			detail = ""
			if moved.value.Error != nil {
				detail = *moved.value.Error
			}
		}
		slog.Info("lifecycle operation cancelled", "session_id", sessionID, "kind", kind.logLabel(), "reference", t.operationReference, "move_operation_id", moved.value.OperationID, "cancel_cause", cancelCause, "error", detail)
	}
	return moved
}

// wakeExecutionLease gives the callback sole ownership even if runtime shutdown
// returns from Join before the callback has unwound.
type wakeExecutionLease struct {
	claimed  atomic.Bool
	prepared *controller.PreparedWorker
}

func (l *wakeExecutionLease) claim() (*controller.PreparedWorker, bool) {
	if !l.claimed.CompareAndSwap(false, true) {
		return nil, false
	}
	return l.prepared, true
}
func (l *wakeExecutionLease) closeUnclaimed() {
	if l.claimed.CompareAndSwap(false, true) {
		l.prepared.Close()
	}
}

// watchStall cancels the lifecycle if its work stops making progress. The
// channel answers once: the stall it cancelled for, or nil when ctx ended or
// this lifecycle has no stall clock.
func (t *lifecycleTask) watchStall(ctx context.Context) <-chan *string {
	stalled := make(chan *string, 1)
	if t.stallProgressChanged == nil {
		stalled <- nil
		return stalled
	}
	go func() {
		detail, ok := t.state.watchLifecycleStall(ctx, t.sessionID, t.kind, t.stallProgressChanged)
		if ok {
			stalled <- &detail
		} else {
			stalled <- nil
		}
	}()
	return stalled
}

// lifecyclePreparation ends only this admission pass. The lifecycle keeps
// its registry entry and waiters while the session is free.
type lifecyclePreparation struct {
	prepare workerPreparation
	// settle replaces the lifecycle's work for the next pass. That pass always
	// runs: an accepted Move still has to record a cancel, failure or handoff.
	// nil runs the same work again, and only once a worker is prepared.
	settle lifecycleWork
}

func (*lifecyclePreparation) Error() string { return "lifecycle needs preparation" }

func (t *lifecycleTask) prepareCheckpointWorker(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
	return prepareBeforeAdmission(ctx, t.operationControl.shutdown, cancelled, 0, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return &controller.PreparedWorker{Err: err}, nil
		}
		if t.kind == lifecycleKindSuspend {
			// A Move can fence while Close waits for registration. Even
			// without an archive, its settlement may need a dead relay.
			if owns, _ := loaded.State.OwnsEnvironment(t.sessionID); t.withoutCheckpoint && owns {
				move, err := store.LoadMoveOperation(t.sessionID)
				if err != nil {
					return &controller.PreparedWorker{Err: err}, nil
				}
				if move == nil || !move.AwaitsWorkerReload() {
					return nil, nil
				}
			}
			if err := loaded.EnsureSupportedOnWindowsTarget(t.sessionID, nil, "suspend"); err != nil {
				return &controller.PreparedWorker{Err: err}, nil
			}
		}
		executor := newDaemonStageReportingExecutor(inner, t.state, t.sessionID)
		return loaded.PrepareCheckpointWorker(t.sessionID, t.moveOperationID, &executor), nil
	})
}

// A handoff interrupts preparation. If the drain lapses instead of closing
// the gate, the accepted operation still owns the request and must retry.
func (t *lifecycleTask) prepareBetweenPasses(ctx context.Context, executor core.CommandExecutor, request *lifecyclePreparation) (*controller.PreparedWorker, error) {
	for {
		if err := executor.BeginResumableWork(); err != nil {
			return nil, err
		}
		prepared, err := t.prepareWorker(ctx, request.prepare)
		if endErr := executor.EndResumableWork(t.kind.label()); endErr != nil {
			prepared.Close()
			return nil, endErr
		}
		if !isUpgradeHandoffRefusal(err) {
			return prepared, err
		}
		if t.cancelled.Load() {
			return nil, core.OperationCancelled("worker preparation interrupted")
		}
	}
}

// execute runs the lifecycle's work under the session's foreground admission
// and answers how it ended. The work runs off the async workers (see run).
func (t *lifecycleTask) execute(ctx context.Context, sessionAdmission core.SessionAdmission, prepared *controller.PreparedWorker) (lifecycleResult, *lifecyclePreparation) {
	var lease *wakeExecutionLease
	if prepared != nil {
		lease = &wakeExecutionLease{prepared: prepared}
		defer lease.closeUnclaimed()
	}
	state := t.state
	sessionID := t.sessionID
	kind := t.kind
	var begun atomic.Bool
	executing := core.SpawnOffAsyncWorkers(func(ctx context.Context) lifecycleOutcome {
		begun.Store(true)
		defer sessionAdmission.Release()
		var wake *controller.PreparedWorker
		if lease != nil {
			var claimed bool
			wake, claimed = lease.claim()
			if !claimed {
				return lifecycleOutcome{err: core.OperationCancelled("wake execution was abandoned")}
			}
			defer wake.Close()
		}
		if t.supersededRestartIntent != nil {
			if err := state.releaseRestartIntent(ctx, sessionID, *t.supersededRestartIntent); err != nil {
				return lifecycleOutcome{err: err}
			}
			t.supersededRestartIntent = nil
		}
		// Move was already published under the lifecycle owner.
		// Any earlier startup submit must settle before source
		// sealing; later startup submits see that same owner.
		if kind == lifecycleKindMove && !t.settling {
			gate := state.startupDeliveryGate(sessionID)
			held, cancelled := t.lockStartupDelivery(ctx, gate)
			if cancelled {
				return lifecycleOutcome{value: daemonLifecycleResultDone{}}
			}
			if !held {
				return lifecycleOutcome{err: ctx.Err()}
			}
			defer gate.Unlock()
		}
		workerOwner, err := store.WorkerPermitAcquire(ctx, sessionID, sessionAdmission)
		if err != nil {
			return lifecycleOutcome{err: err}
		}
		defer workerOwner.Release()
		if t.checkpointWorker && !t.settling {
			checkpoint := wake
			wake = nil
			if checkpoint != nil && checkpoint.Err == nil {
				ctx = controller.WithCheckpointWorker(ctx, sessionID, checkpoint)
			} else if checkpoint != nil {
				slog.Warn("checkpoint worker preparation did not stage a binary; installing under worker permit if needed",
					"session_id", sessionID, "error", errorChainText(checkpoint.Err))
			}
		}
		value, err := t.work(workerOwner.Scope(ctx), state, sessionID, t.operationControl, sessionAdmission, wake)
		return lifecycleOutcome{value: value, err: err}
	})
	var completed lifecycleOutcome
	var joinErr error
	var stall *string
	if t.stallProgressChanged != nil {
		// The same task supervises the command and its stall check. The
		// caller may drop its waiter.
		watchCtx, stopWatch := context.WithCancel(ctx)
		stalled := t.watchStall(watchCtx)
		select {
		case <-executing.Done():
			stopWatch()
			// Rust's watch future cancels and returns in one poll, so a work
			// that ends on that cancel is never seen before the stall that
			// caused it. Here the watcher runs on its own goroutine and can
			// cancel just before the work's failure is selected: the stall
			// still names that failure. A work that completed keeps its result.
			watched := <-stalled
			completed, joinErr = executing.Join(ctx)
			if watched != nil && (joinErr != nil || completed.err != nil) {
				stall = watched
			}
		case stall = <-stalled:
			stopWatch()
			finishedFirst := false
			select {
			case <-executing.Done():
				finishedFirst = true
			default:
			}
			// Cancellation owns process teardown; retain admission until
			// the work unwinds.
			completed, joinErr = executing.Join(ctx)
			// Completion is polled first: a stall that lands as the work
			// ends does not replace its result. The watcher has already
			// cancelled by the time it reports, though, so a work that ended
			// in failure keeps the stall that cancelled it.
			if finishedFirst && joinErr == nil && completed.err == nil {
				stall = nil
			}
		}
	} else {
		completed, joinErr = executing.Join(ctx)
	}
	if joinErr != nil && !begun.Load() {
		// The runtime refused to start the work, so nothing else will give
		// its handle on the admission back.
		sessionAdmission.Release()
	}
	var request *lifecyclePreparation
	if joinErr == nil && errors.As(completed.err, &request) {
		if stall != nil {
			return failedLifecycleResult(lifecycleFailureInternal(*stall)), nil
		}
		return lifecycleResult{}, request
	}
	var result lifecycleResult
	switch {
	case joinErr == nil && completed.err == nil:
		result = lifecycleResult{Value: completed.value}
	case joinErr == nil:
		result = failedLifecycleResult(lifecycleFailureOf(completed.err))
	case core.IsRuntimeShuttingDown(joinErr):
		result = failedLifecycleResult(lifecycleFailureInternal(fmt.Sprintf("daemon lifecycle stopped: %s", errorChainText(joinErr))))
	default:
		failure := lifecycleFailureInternal(fmt.Sprintf("daemon lifecycle task failed: %s", joinErr))
		failure.raw = joinErr
		result = failedLifecycleResult(failure)
	}
	if stall != nil {
		detail := *stall
		if failure, failed := lifecycleFailureOfResult(result); failed {
			detail = fmt.Sprintf("%s: %s", *stall, failure.detail)
		}
		return failedLifecycleResult(lifecycleFailureInternal(detail)), nil
	}
	return result, nil
}

// lockStartupDelivery takes the session's startup delivery gate, polling the
// cancel flag every 100 ms while it waits. It answers whether the gate is
// held and whether the cancel ended the wait first.
func (t *lifecycleTask) lockStartupDelivery(ctx context.Context, gate *async.Mutex[struct{}]) (held bool, cancelled bool) {
	lockCtx, stopLock := context.WithCancel(ctx)
	defer stopLock()
	acquired := make(chan bool, 1)
	go func() {
		_, ok := lockUnlessDone(lockCtx, gate)
		acquired <- ok
	}()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if t.cancelled.Load() {
			stopLock()
			if <-acquired {
				gate.Unlock()
			}
			return false, true
		}
		select {
		case ok := <-acquired:
			return ok, false
		case <-poll.C:
		}
	}
}

// recordLifecycleNotice puts the failed action's sentence in the session's
// conversation through its live worker.
func (r *RuntimeState) recordLifecycleNotice(ctx context.Context, sessionID string, words l10n.Message) error {
	handle, err := r.sessionManager.Session(ctx, sessionID)
	if err != nil {
		return err
	}
	commandID, err := core.NewCommandID("action-notice")
	if err != nil {
		return err
	}
	_, err = handle.Submit(ctx, commandID, core.RecordNoticeOf(words))
	return err
}

// Rust: `RuntimeState::wait_lifecycle_result`.
func runtimeStateWaitLifecycleResult(ctx context.Context, result lifecycleWatch) (daemonLifecycleResult, error) {
	for {
		if published := result.BorrowAndUpdate(); published != nil {
			if published.Err != nil {
				return nil, lifecycleResultError(published.Err)
			}
			return published.Value, nil
		}
		waitStarted := time.Now()
		err := result.Changed(ctx)
		server.RecordRequestWait(ctx, time.Since(waitStarted))
		if err != nil {
			// A waiter that gave up is not a lifecycle that stopped; Rust's
			// waiter is dropped instead of told.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("daemon lifecycle operation stopped without a result: %w", err)
		}
	}
}

// lifecycleResultError is `LifecycleFailure::into_error` for the error a
// result carries.
func lifecycleResultError(err error) error {
	if failure, ok := lifecycleFailureOfResult(lifecycleResult{Err: err}); ok {
		return failure.intoError()
	}
	return err
}

func (r *RuntimeState) runLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (daemonLifecycleResult, error) {
	result, err := r.startOrJoinLifecycle(ctx, sessionID, kind, work)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	outcome, outcomeErr := runtimeStateWaitLifecycleResult(ctx, result)
	r.removeCompletedLifecycle(result)
	return outcome, outcomeErr
}

func (r *RuntimeState) runHousekeepingPark(ctx context.Context, sessionID string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (daemonLifecycleResult, error) {
	start := lifecycleStartRequest("", nil, nil)
	start.requestKey = nil
	start.origin = core.LifecycleOriginAutomatic
	wrapped := func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
		outcome, err := work(ctx, state, sessionID, control, sessionAdmission)
		if err != nil && control.interruptedForDeadHost() && core.CancellationOnlyError(err) {
			return daemonLifecycleResultPark{value: core.ParkOutcomeNotRunning, refused: idleParkNotRunning}, nil
		}
		return outcome, err
	}
	started, err := r.admitLifecycleMode(ctx, sessionID, lifecycleKindPark, start, nil, admissionModeHousekeepingPark, false, boxedLifecycleWork(wrapped))
	if err != nil {
		return nil, err
	}
	result := started.result
	defer result.Close()
	outcome, outcomeErr := runtimeStateWaitLifecycleResult(ctx, result)
	r.removeCompletedLifecycle(result)
	return outcome, outcomeErr
}

// Release the session slot so another unkeyed request can run. This does
// not consume the outcome kept for callers holding a receipt.
func (r *RuntimeState) removeCompletedLifecycle(channel lifecycleWatch) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		for id, active := range owner.lifecycle {
			if !active.result.SameChannel(channel) || active.isVisible() {
				continue
			}
			if completed, ok := active.phase.(lifecyclePhaseCompleted); ok && active.restartIntent != nil && completed.value.Err != nil {
				continue
			}
			delete(owner.lifecycle, id)
		}
		return struct{}{}
	})
}

// CancelOrWaitIdleAutoSuspend lets input observe the state after housekeeping.
func (r *RuntimeState) CancelOrWaitIdleAutoSuspend(ctx context.Context, sessionID string) {
	pending, ok := withOwner2(r, func(owner *runtimeStateOwner) (lifecycleWatch, bool) {
		active := owner.lifecycle[sessionID]
		if active == nil || !active.isRunning() || !active.idleAutoSuspend {
			return nil, false
		}
		if !active.control.isCommitted() {
			active.requestCancel(sessionID, "parent input cancelled idle auto-suspend")
		}
		return active.result.Clone(), true
	})
	if !ok {
		return
	}
	defer pending.Close()
	_, _ = runtimeStateWaitLifecycleResult(ctx, pending)
	if ctx.Err() == nil {
		r.removeCompletedLifecycle(pending)
	}
}

// Names a lifecycle's hold on the upgrade gate. It reads the session, kind and
// stage from the lifecycle registry each time, so it can never disagree with it.
type lifecycleHold struct {
	state       *RuntimeState
	sessionID   string
	operationID string
	kind        lifecycleKind
}

// Rust: `Describe::describe`.
func (l *lifecycleHold) Describe() core.HoldDetail {
	stages := l.state.lifecycleStageLabels(l.sessionID, l.operationID)
	detail := core.HoldDetail{Subject: fmt.Sprintf("%s %s", l.kind.label(), core.ShortID(l.sessionID))}
	if len(stages) > 0 {
		stage := strings.Join(stages, " + ")
		detail.Stage = &stage
	}
	return detail
}

type lifecycleAdmission struct {
	value *async.Mutex[*core.UpgradeWork]
}

// Rust: `Drop::drop`.
func (l *lifecycleAdmission) Drop() {
	takeUpgradeWork(l.value).Release()
}

// Arrival order lives with the lifecycle registry. Dropping a cancelled
// request removes its intent and wakes its successor.
type lifecycleTicket struct {
	origin core.LifecycleOrigin
}

type lifecycleIntent struct {
	state     *RuntimeState
	sessionID string
	ticket    *lifecycleTicket
	// removed: the ticket has left the queue, or never entered it.
	removed bool
}

// enqueueLocked queues the ticket, under the owner lock. Destroy is the
// escape hatch, ahead of ordinary FIFO intents.
func (l *lifecycleIntent) enqueueLocked(owner *runtimeStateOwner, front bool) {
	queue := owner.lifecycleIntents[l.sessionID]
	if front {
		queue = append([]*lifecycleTicket{l.ticket}, queue...)
	} else {
		queue = append(queue, l.ticket)
	}
	owner.lifecycleIntents[l.sessionID] = queue
}

// removeLocked takes the ticket out of the queue, under the owner lock.
func (l *lifecycleIntent) removeLocked(owner *runtimeStateOwner) {
	l.removed = true
	queue, ok := owner.lifecycleIntents[l.sessionID]
	if !ok {
		return
	}
	kept := queue[:0]
	for _, ticket := range queue {
		if ticket != l.ticket {
			kept = append(kept, ticket)
		}
	}
	if len(kept) == 0 {
		delete(owner.lifecycleIntents, l.sessionID)
	} else {
		owner.lifecycleIntents[l.sessionID] = kept
	}
}

// Drop removes the ticket if it is still queued and wakes its successor.
func (l *lifecycleIntent) Drop() {
	if !l.removed {
		withOwner(l.state, func(owner *runtimeStateOwner) struct{} {
			l.removeLocked(owner)
			return struct{}{}
		})
	}
	l.state.wakeDeadHostRetirementForSession(l.sessionID)
	l.state.publishRevision()
}
