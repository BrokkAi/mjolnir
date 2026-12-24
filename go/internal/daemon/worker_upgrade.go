// Port of mj-daemon/src/worker_upgrade.rs.

// Background worker-binary upgrade policy and coordination.
//
// A running session keeps the worker it started with, so a session that is
// never stopped never gains anything a newer daemon's worker learned. This
// coordinator watches session views and replaces a quiet worker whose
// compatibility identity differs from the one this controller would install.
//
// Quiet is the whole safety argument: stopping a worker tears down the ACP
// bridge with it, so an upgrade may only run when nothing would be lost.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// How long a failed upgrade waits before it is tried again, doubling per
// consecutive failure. The daemon periodically reobserves quiet sessions, so
// without this one broken target would be retried continuously.
const workerUpgradeRetryInterval time.Duration = 10 * 60 * time.Second

const workerUpgradeDeferredInterval time.Duration = 30 * time.Second

// Ceiling on the widening retry delay, so a target that is broken rather than
// blipping is still probed, just rarely.
const maxWorkerUpgradeRetryInterval time.Duration = 2 * 60 * 60 * time.Second

// Upper bound on one upgrade. Stopping, installing, starting and waiting for
// a recovered journal all happen inside it; past this the attempt is a
// reported failure rather than a session whose upgrade never ends.
const workerUpgradeTimeout time.Duration = 15 * 60 * time.Second

// One session view, reduced to what the upgrade decision reads.
type WorkerUpgradeObservation struct {
	runtime *RuntimeState
	Session core.SessionRecord
	Config  core.SharedSnapshot[core.Config]
	// Worker-input compatibility identity reported in hello, or `None` when
	// it is too old to report one. `None` counts as outdated.
	WorkerBuild *string
	// Whether replacing the worker now would destroy nothing. See
	// [`mj_core::relay::RelayOperationalState::is_quiet`].
	//
	// An observer may skip reporting a session that is working - the daemon
	// does, to keep the config clone off the streaming path - but the rule
	// lives here, so a busy observation that does arrive is still refused.
	Quiet bool
	// Unverified: the worker's events failed the daemon's verification, so
	// its session is disconnected with a hello build and Status instead of
	// a synced snapshot. The swap takes its idle reservation without
	// syncing (see Controller.UpgradeSessionWorkerUnverified).
	Unverified bool
}

// Reports session activity to the upgrade coordinator.
//
// This is a queued hand-off: the caller is an
// event loop and must never wait on an upgrade decision.
type WorkerUpgradeObserver struct {
	observations *core.ObservationSender[WorkerUpgradeObservation]
}

func (w *WorkerUpgradeObserver) Observe(observation WorkerUpgradeObservation) {
	w.observations.Send(observation.Session.ID, observation, func(WorkerUpgradeObservation, *WorkerUpgradeObservation) {})
}

type WorkerUpgradeResult struct {
	SessionID string
	Outcome   async.Result[controller.WorkerUpgradeOutcome]
	// Notice for a failure durably applied before this result was published.
	appliedPreparationFailure *string
	// The attempt was preempted by a lifecycle operation or by coordinator
	// shutdown. It judged nothing, so it is neither a success nor a failure.
	Cancelled bool
}

type WorkerUpgradeCoordinator struct {
	supervisor *core.JoinHandle[struct{}]
	observer   *WorkerUpgradeObserver
	results    *core.ObservationReceiver[WorkerUpgradeResult]
	gate       *core.RecoveryGate
}

// Rust: `Drop::drop`.
func (w *WorkerUpgradeCoordinator) Drop() {
	// Closing the shared gate prevents new attempts and cancels existing
	// ones atomically. The supervisor retains ownership until settlement.
	w.gate.Close()
}

// upgradeEvent is what the supervisor decides on, one at a time: the gate
// closing, an observation, the end of the observations, or an attempt
// finishing. Rust's `select!` over the same four sources becomes one
// serialized decision point.
//
//sumtype:decl
type upgradeEvent interface{ isUpgradeEvent() }

type upgradeGateClosed struct{}

type upgradeObserved struct {
	observation WorkerUpgradeObservation
}

type upgradeObservationsEnded struct{}

// upgradeAttemptFinished carries an attempt's result and the admission it
// still holds, which stays held until the result is recorded and published.
// A park runs after releasing admission and publishes its own result.
// Neither a park nor a panic produces a worker upgrade result.
type upgradeAttemptFinished struct {
	sessionID   string
	parkRefused bool
	result      *WorkerUpgradeResult
	admission   *core.RecoveryAttempt
}

func (upgradeGateClosed) isUpgradeEvent()        {}
func (upgradeObserved) isUpgradeEvent()          {}
func (upgradeObservationsEnded) isUpgradeEvent() {}
func (upgradeAttemptFinished) isUpgradeEvent()   {}

// Share lifecycle admission with all other work on the worker.
// Rust: `WorkerUpgradeCoordinator::spawn`.
func WorkerUpgradeCoordinatorSpawn(sessionManager sessionruntime.SessionManagerControl, recovery *core.RecoveryGate) *WorkerUpgradeCoordinator {
	observationsTx, observationsRx := core.NewObservationChannel[WorkerUpgradeObservation]()
	resultsTx, resultsRx := core.NewObservationChannel[WorkerUpgradeResult]()
	gate := recovery
	supervisor := core.Spawn(func() struct{} {
		superviseWorkerUpgrades(sessionManager, gate, observationsRx, resultsTx)
		return struct{}{}
	})
	return &WorkerUpgradeCoordinator{
		supervisor: supervisor,
		observer:   &WorkerUpgradeObserver{observations: observationsTx},
		results:    resultsRx,
		gate:       gate,
	}
}

// superviseWorkerUpgrades is the coordinator's one decision point: it owns
// the per-session policies and the attempts in flight, and ends once the
// gate is closed and every attempt has settled.
func superviseWorkerUpgrades(sessionManager sessionruntime.SessionManagerControl, gate *core.RecoveryGate, observations *core.ObservationReceiver[WorkerUpgradeObservation], results *core.ObservationSender[WorkerUpgradeResult]) {
	events := make(chan upgradeEvent)
	feed, stopFeeds := context.WithCancel(context.Background())
	var feeders sync.WaitGroup
	defer func() {
		stopFeeds()
		feeders.Wait()
	}()
	send := func(event upgradeEvent) bool {
		select {
		case events <- event:
			return true
		case <-feed.Done():
			return false
		}
	}
	feeders.Add(2)
	go func() {
		defer feeders.Done()
		if gate.Closed(feed) == nil {
			send(upgradeGateClosed{})
		}
	}()
	go func() {
		defer feeders.Done()
		for {
			observation, ok := observations.Recv(feed)
			if !ok {
				if feed.Err() == nil {
					send(upgradeObservationsEnded{})
				}
				return
			}
			if !send(upgradeObserved{observation: observation}) {
				return
			}
		}
	}()
	policies := map[string]*policyState{}
	policyOf := func(sessionID string) *policyState {
		policy := policies[sessionID]
		if policy == nil {
			policy = &policyState{}
			policies[sessionID] = policy
		}
		return policy
	}
	inFlight := 0
	closing := false
	for {
		if closing && inFlight == 0 {
			break
		}
		switch event := (<-events).(type) {
		case upgradeGateClosed:
			closing = true
		case upgradeObservationsEnded:
			if !closing {
				gate.Close()
				closing = true
			}
		case upgradeObserved:
			if closing {
				continue
			}
			observation := event.observation
			sessionID := observation.Session.ID
			policy := policyOf(sessionID)
			policy.observe(&observation)
			if policy.inFlight || !policy.due(&observation, time.Now()) {
				continue
			}
			// Preparation shares the session; the swap widens this admission (#1601).
			attempt, refusal := gate.TryStart(sessionID, core.BackgroundWorkWorkerPreparation)
			if refusal != nil {
				slog.Debug("worker upgrade deferred", "session_id", sessionID, "holders", refusal.Holders)
				continue
			}
			inFlight++
			policy.inFlight = true
			if policy.parkRefused {
				observation.runtime = nil
			}
			go runWorkerUpgradeAttempt(sessionManager, observation, attempt, func(finished upgradeAttemptFinished) {
				// The supervisor reads until every attempt has finished.
				finished.sessionID = sessionID
				events <- finished
			})
		case upgradeAttemptFinished:
			inFlight--
			policy := policyOf(event.sessionID)
			policy.inFlight = false
			policy.parkRefused = event.parkRefused
			if event.result == nil {
				if !event.parkRefused {
					// Parked, or not decided yet: look again as after a deferral.
					now := time.Now()
					policy.deferredAt = &now
				}
				continue
			}
			result := *event.result
			policy.record(&result, time.Now())
			if result.Outcome.Err != nil && !result.Cancelled {
				slog.Warn("background worker upgrade failed", "session_id", result.SessionID, "error", result.Outcome.Err.Error())
			}
			results.Send(result.SessionID, result, func(WorkerUpgradeResult, *WorkerUpgradeResult) {})
			// Keep the per-session slot through settlement: foreground
			// lifecycle work cancels us and waits for this slot before
			// changing placement or revision.
			event.admission.Release()
		}
	}
}

// attemptWork is what an upgrade attempt's blocking part reports: either its
// outcome and the preparation failure that came with it, or the message of
// the failure that kept it from running (Rust's
// `Result<(Result<Outcome, String>, Option<HarnessPreparationFailure>), String>`).
type attemptWork struct {
	park               func(context.Context) bool
	outcome            async.Result[controller.WorkerUpgradeOutcome]
	preparationFailure *sessiontypes.HarnessPreparationFailure
	err                error
}

// runWorkerUpgradeAttempt is one attempt, on its own goroutine. Whatever
// happens, finish is called once, so the supervisor's count of attempts in
// flight ends; a panic is logged and releases the admission the attempt held.
func runWorkerUpgradeAttempt(sessionManager sessionruntime.SessionManagerControl, observation WorkerUpgradeObservation, upgrade *core.RecoveryAttempt, finish func(upgradeAttemptFinished)) {
	var finished upgradeAttemptFinished
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("worker upgrade attempt supervisor failed", "panic", fmt.Sprint(recovered))
			upgrade.Release()
			finished = upgradeAttemptFinished{}
		}
		finish(finished)
	}()
	sessionID := observation.Session.ID
	taskCancelled := upgrade.Cancellation()
	observedUpdatedAt := observation.Session.UpdatedAt
	work, admission, joinErr := core.RecoveryRunBlocking(upgrade, context.Background(), func(cancelled *core.RecoveryAttempt) attemptWork {
		session, err := store.CurrentBackgroundSession(&observation.Session, observation.Unverified)
		if err != nil {
			return attemptWork{err: fmt.Errorf("read current upgrade placement: %s", alternateText(err))}
		}
		if session == nil {
			return attemptWork{outcome: async.Result[controller.WorkerUpgradeOutcome]{Value: controller.WorkerUpgradeOutcomeDeferred{}}}
		}
		state, err := store.LoadState()
		if err != nil {
			return attemptWork{err: fmt.Errorf("load worker upgrade ownership: %s", alternateText(err))}
		}
		if current := state.Sessions.GetShared(sessionID); current == nil || !reflect.DeepEqual(current, session) {
			return attemptWork{outcome: async.Result[controller.WorkerUpgradeOutcome]{Value: controller.WorkerUpgradeOutcomeDeferred{}}}
		}
		upgradeController := controller.Controller{
			Config: *observation.Config.Get(),
			State:  state,
		}
		executor := core.NewCancellableProcessExecutor(cancelled.Cancellation()).WithDeadline(workerUpgradeTimeout)
		if observation.runtime != nil && !observation.Unverified && !controller.WorkerRunsInstalledBuild(observation.WorkerBuild, core.WorkerBuildID()) {
			if park := observation.runtime.offerReplacementPark(context.Background(), &upgradeController, sessionID, session.Target, controller.IdleParkInsteadOfUpgrade, executor); park != nil {
				return attemptWork{park: park}
			}
		}
		held := cancelled.Admission()
		defer held.Release()
		var outcome controller.WorkerUpgradeOutcome
		if observation.Unverified {
			outcome, err = upgradeController.UpgradeSessionWorkerUnverified(context.Background(), &held, sessionID, executor, &sessionManager, observation.WorkerBuild)
		} else {
			outcome, err = upgradeController.UpgradeSessionWorker(context.Background(), &held, sessionID, executor, &sessionManager, observation.WorkerBuild)
		}
		var preparationFailure *sessiontypes.HarnessPreparationFailure
		var failure sessiontypes.HarnessPreparationFailure
		if err != nil && errors.As(err, &failure) {
			preparationFailure = &failure
		}
		if err != nil {
			return attemptWork{
				outcome:            async.Result[controller.WorkerUpgradeOutcome]{Err: errors.New(alternateText(err))},
				preparationFailure: preparationFailure,
			}
		}
		return attemptWork{outcome: async.Result[controller.WorkerUpgradeOutcome]{Value: outcome}}
	})
	if joinErr == nil && work.park != nil {
		admission.Release()
		finished.parkRefused = work.park(context.Background())
		return
	}
	var outcome async.Result[controller.WorkerUpgradeOutcome]
	var preparationFailure *sessiontypes.HarnessPreparationFailure
	switch {
	case joinErr != nil:
		outcome.Err = fmt.Errorf("worker upgrade task failed: %w", joinErr)
	case work.err != nil:
		outcome.Err = work.err
	default:
		outcome = work.outcome
		preparationFailure = work.preparationFailure
	}
	// Keep the per-session slot through settlement: foreground lifecycle
	// work cancels us and waits for this slot before changing placement or
	// revision.
	var appliedPreparationFailure *string
	if preparationFailure != nil {
		appliedPreparationFailure, admission = settlePreparationFailureExclusively(context.Background(), admission, sessionID, *preparationFailure, observedUpdatedAt)
	}
	result := WorkerUpgradeResult{
		SessionID:                 sessionID,
		Outcome:                   outcome,
		appliedPreparationFailure: appliedPreparationFailure,
		Cancelled:                 taskCancelled.Load(),
	}
	finished = upgradeAttemptFinished{result: &result, admission: admission}
}

// alternateText is anyhow's `{error:#}`: the whole chain on one line.
func alternateText(err error) string {
	return strings.Join(core.ErrorChain(err), ": ")
}

// Close admission and wait for every admitted executor and durable
// settlement. The daemon applies its shared shutdown watchdog outside.
func (w *WorkerUpgradeCoordinator) Shutdown(ctx context.Context) error {
	w.gate.Close()
	if supervisor := w.supervisor; supervisor != nil {
		w.supervisor = nil
		if _, err := supervisor.Join(ctx); err != nil {
			return fmt.Errorf("background coordinator supervisor failed: %w", err)
		}
	}
	return nil
}

func (w *WorkerUpgradeCoordinator) Observer() *WorkerUpgradeObserver {
	return w.observer
}

func (w *WorkerUpgradeCoordinator) TryResult() (WorkerUpgradeResult, bool) {
	return w.results.TryRecv()
}

// Settle a harness-preparation failure under the attempt's own admission.
// Failing the session is a lifecycle write, so the admission is widened first:
// it waits for work admitted beside preparation and then shares the session
// with nothing. A lifecycle operation or handoff that takes the session first
// leaves the unusable worker for the next attempt.
func settlePreparationFailureExclusively(ctx context.Context, admission *core.RecoveryAttempt, sessionID string, failure sessiontypes.HarnessPreparationFailure, observedUpdatedAt string) (*string, *core.RecoveryAttempt) {
	refusal, err := admission.WidenForSwap(ctx)
	if err != nil {
		return nil, admission
	}
	if refusal != nil {
		slog.Debug("worker harness failure settlement stood down", "session_id", sessionID, "holders", refusal.Holders)
		return nil, admission
	}
	type settled struct {
		notice string
		has    bool
		err    error
	}
	value, admission, joinErr := core.RecoveryRunBlocking(admission, ctx, func(attempt *core.RecoveryAttempt) settled {
		notice, has, err := settlePreparationFailure(sessionID, &failure, observedUpdatedAt, attempt.Cancellation())
		return settled{notice: notice, has: has, err: err}
	})
	var notice *string
	switch {
	case joinErr != nil:
		slog.Error("worker harness failure settlement task failed", "session_id", sessionID, "error", joinErr.Error())
	case value.err != nil:
		slog.Warn("could not persist worker harness preparation failure", "session_id", sessionID, "error", alternateText(value.err))
	case value.has:
		notice = &value.notice
	}
	return notice, admission
}

// Preparation is disposable; once failure settlement is accepted its short
// durable write holds daemon admission as well as the session's recovery slot.
func settlePreparationFailure(sessionID string, failure *sessiontypes.HarnessPreparationFailure, observedUpdatedAt string, cancelled *atomic.Bool) (string, bool, error) {
	if cancelled.Load() {
		return "", false, nil
	}
	settling, err := core.UpgradeActivityUnlessDraining("worker harness failure settlement")
	if err != nil {
		// Nothing accepted: the next daemon reobserves the unusable worker.
		return "", false, nil
	}
	defer settling.Release()
	// This transition only reads records. Use the writer's committed snapshot
	// so settlement never waits for unrelated configuration filesystem reads.
	state, err := store.LoadState()
	if err != nil {
		return "", false, err
	}
	failing := controller.Controller{Config: core.DefaultConfig(), State: state}
	if cancelled.Load() {
		return "", false, nil
	}
	cause := failure.Error()
	failed, err := failing.FailUnreadySession(sessionID, cause, observedUpdatedAt)
	if err != nil {
		return "", false, err
	}
	if !failed {
		return "", false, nil
	}
	return cause, true, nil
}

// What the coordinator remembers about one session between observations.
//
// Rust derives: Debug, Default, PartialEq, Eq
type policyState struct {
	// Parking releases the preparation slot. Keep the attempt single until
	// it finishes, and let a refused park through to the ordinary upgrade.
	inFlight, parkRefused bool
	// The build proved current for this coordinator. While the observed
	// build still matches it, no attempt is needed and nothing is hashed.
	currentBuild        *string
	failedAt            *time.Time
	deferredAt          *time.Time
	consecutiveFailures uint32
}

// Whether an upgrade attempt should start for this observation.
func (p *policyState) due(observation *WorkerUpgradeObservation, now time.Time) bool {
	// Killing a worker mid-turn destroys the turn, and a session that is
	// shutting down or already stopped has no worker worth replacing. The
	// swap's own idle reservation on the worker still decides.
	if !observation.Quiet || !observation.Session.State.AdmitsWorkerUpgrade(observation.Unverified) {
		return false
	}
	if p.workerIsKnownCurrent(observation.WorkerBuild) {
		return false
	}
	if p.deferredAt != nil && !elapsedAtLeast(*p.deferredAt, now, workerUpgradeDeferredInterval) {
		return false
	}
	if p.failedAt == nil {
		return true
	}
	return elapsedAtLeast(*p.failedAt, now,
		core.BackoffDelay(workerUpgradeRetryInterval, maxWorkerUpgradeRetryInterval, p.consecutiveFailures))
}

// Whether a previous attempt proved this exact build current. A worker
// reporting no build is never current: it predates the field, so it
// predates this controller.
func (p *policyState) workerIsKnownCurrent(workerBuild *string) bool {
	if workerBuild == nil || p.currentBuild == nil {
		return false
	}
	return *workerBuild == *p.currentBuild
}

// Fold in what one observation proves, before deciding whether to act.
//
// The one thing it can prove is that the last upgrade took: the worker
// now reports the build that upgrade installed. That releases the
// cooldown an upgrade leaves behind.
func (p *policyState) observe(observation *WorkerUpgradeObservation) {
	if p.currentBuild != nil && observation.WorkerBuild != nil && *observation.WorkerBuild == *p.currentBuild {
		p.failedAt = nil
		p.deferredAt = nil
		p.consecutiveFailures = 0
	}
}

func (p *policyState) record(result *WorkerUpgradeResult, now time.Time) {
	if result.Cancelled {
		// A preempted attempt judged nothing: it must neither be counted
		// as a failure nor suppress the next observation.
		return
	}
	p.deferredAt = nil
	if result.Outcome.Err != nil {
		p.consecutiveFailures = saturatingIncrement(p.consecutiveFailures)
		p.failedAt = &now
		return
	}
	switch outcome := result.Outcome.Value.(type) {
	case controller.WorkerUpgradeOutcomeDeferred:
		// A busy worker or target recovery can refuse the swap. Do not
		// repeat preparation on every unchanged quiet observation.
		p.deferredAt = &now
	case controller.WorkerUpgradeOutcomeAlreadyCurrent:
		p.failedAt = nil
		p.consecutiveFailures = 0
		build := outcome.Build
		p.currentBuild = &build
	case controller.WorkerUpgradeOutcomeUpgraded:
		// The worker this session runs now, so the next observation
		// reporting it needs no attempt - and, through `observe`,
		// clears the cooldown below.
		build := outcome.Build
		p.currentBuild = &build
		// An upgrade that did not take would otherwise restart this
		// worker on every sync tick, forever. The same widening
		// cooldown a failure gets bounds that; a worker that comes
		// back reporting the installed build releases it immediately,
		// so a healthy upgrade pays nothing.
		p.consecutiveFailures = saturatingIncrement(p.consecutiveFailures)
		p.failedAt = &now
	}
}

// saturatingIncrement is `u32::saturating_add(1)`.
func saturatingIncrement(count uint32) uint32 {
	if count == ^uint32(0) {
		return count
	}
	return count + 1
}

// Whether `now` is at least `window` past `since`. A timestamp in the future -
// a clock that moved backwards, a target whose clock runs ahead - is not
// elapsed.
func elapsedAtLeast(since time.Time, now time.Time, window time.Duration) bool {
	elapsed := now.Sub(since)
	return elapsed >= 0 && elapsed >= window
}
