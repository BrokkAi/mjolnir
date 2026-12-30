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
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
	runtime  *RuntimeState
	skipPark bool
	Session  core.SessionRecord
	Config   core.SharedSnapshot[core.Config]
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
	// Completed turn with tracked background commands in the quiet view.
	stopAt *uint64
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
// An attempt that offered to park the session instead is a deferred upgrade.
type upgradeAttemptFinished struct {
	result      WorkerUpgradeResult
	parkRefused bool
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
		superviseWorkerUpgrades(attemptWorkerUpgrade(sessionManager), gate, observationsRx, resultsTx)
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
func superviseWorkerUpgrades(attemptUpgrade workerUpgradeAttempt, gate *core.RecoveryGate, observations *core.ObservationReceiver[WorkerUpgradeObservation], results *core.ObservationSender[WorkerUpgradeResult]) {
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
			observation.skipPark = policy.parkRefused
			// The supervisor reads until every attempt has finished.
			go func() { events <- runWorkerUpgradeAttempt(attemptUpgrade, observation, attempt) }()
		case upgradeAttemptFinished:
			inFlight--
			result := event.result
			policy := policyOf(result.SessionID)
			policy.inFlight, policy.parkRefused = false, event.parkRefused
			policy.record(&result, time.Now())
			// Logged here, not where results are published: this loop still
			// runs after the serving loop has read its last result.
			if result.Outcome.Err != nil && !result.Cancelled {
				slog.Warn("could not upgrade the session worker; retrying after a delay", "session_id", result.SessionID, "error", alternateText(result.Outcome.Err))
			}
			results.Send(result.SessionID, result, func(WorkerUpgradeResult, *WorkerUpgradeResult) {})
			// Keep the per-session slot through settlement: foreground
			// lifecycle work cancels us and waits for this slot before
			// changing placement or revision.
			event.admission.Release()
		}
	}
}

// workerUpgradeAttempt is the blocking part of one upgrade attempt, run under
// the attempt's admission. A park it answers with takes the session's place in
// the upgrade, and runs only after that admission is released.
type workerUpgradeAttempt func(observation WorkerUpgradeObservation, attempt *core.RecoveryAttempt) (outcome controller.WorkerUpgradeOutcome, park func(context.Context) (refused bool), err error)

// runWorkerUpgradeAttempt runs one attempt to its result. RecoveryRunBlocking
// reports a panic as an error, so every attempt has a result to record and a
// failure of any kind starts the retry delay.
func runWorkerUpgradeAttempt(attemptUpgrade workerUpgradeAttempt, observation WorkerUpgradeObservation, attempt *core.RecoveryAttempt) upgradeAttemptFinished {
	var park func(context.Context) bool
	outcome, admission, joinErr := core.RecoveryRunBlocking(attempt, context.Background(), func(attempt *core.RecoveryAttempt) async.Result[controller.WorkerUpgradeOutcome] {
		value, offered, err := attemptUpgrade(observation, attempt)
		park = offered
		return async.Result[controller.WorkerUpgradeOutcome]{Value: value, Err: err}
	})
	if joinErr != nil {
		outcome.Err = fmt.Errorf("worker upgrade task failed: %w", joinErr)
	}
	finished := upgradeAttemptFinished{
		result: WorkerUpgradeResult{
			SessionID: observation.Session.ID,
			Outcome:   outcome,
			Cancelled: admission.Cancelled(),
		},
		admission: admission,
	}
	if park != nil {
		admission.Release()
		finished.parkRefused = park(context.Background())
	}
	return finished
}

// attemptWorkerUpgrade upgrades the observed worker, unless its session moved
// on since the observation. A replacement whose harness cannot be prepared is
// only a failed attempt here: the session's actor reads that from the worker
// and fails the session.
func attemptWorkerUpgrade(sessionManager sessionruntime.SessionManagerControl) workerUpgradeAttempt {
	return func(observation WorkerUpgradeObservation, attempt *core.RecoveryAttempt) (controller.WorkerUpgradeOutcome, func(context.Context) bool, error) {
		sessionID := observation.Session.ID
		session, err := store.CurrentBackgroundSession(&observation.Session, observation.Unverified)
		if err != nil {
			return nil, nil, fmt.Errorf("read current upgrade placement: %w", err)
		}
		if session == nil {
			return controller.WorkerUpgradeOutcomeDeferred{}, nil, nil
		}
		state, err := store.LoadState()
		if err != nil {
			return nil, nil, fmt.Errorf("load worker upgrade ownership: %w", err)
		}
		if current := state.Sessions.GetShared(sessionID); current == nil || !reflect.DeepEqual(current, session) {
			return controller.WorkerUpgradeOutcomeDeferred{}, nil, nil
		}
		upgradeController := controller.Controller{
			Config: *observation.Config.Get(),
			State:  state,
		}
		executor := core.NewCancellableProcessExecutor(attempt.Cancellation()).WithDeadline(workerUpgradeTimeout)
		if observation.runtime != nil {
			executor.OnNotice = observation.runtime.sessionNotices(sessionID)
		}
		outdated := observation.runtime != nil && !observation.Unverified && !controller.WorkerRunsInstalledBuild(observation.WorkerBuild, core.WorkerBuildID())
		// Both the alternative park and the swap scan for live processes.
		// Stop unneeded commands before either reservation, including on
		// the retry after a refused park.
		if outdated && observation.stopAt != nil {
			ctx, finish := core.CommandExecutorCancellationContext(context.Background(), executor, "automatic worker upgrade")
			idle := core.NewIdleContext(session.HarnessKind, core.WorkerReplacementAutomaticUpgrade)
			observation.runtime.stopIdleBackgroundTasks(ctx, sessionID, *observation.stopAt, &idle)
			finish(&err)
			if err != nil {
				return nil, nil, err
			}
		}
		if outdated && !observation.skipPark {
			park := observation.runtime.offerReplacementPark(context.Background(), &upgradeController, sessionID, session.Target, controller.IdleParkInsteadOfUpgrade, executor)
			if attempt.Cancelled() {
				// What needs the session now decides about it: a check that was
				// stopped is no reason to park it or to replace its worker.
				return nil, nil, core.OperationCancelled("worker upgrade cancelled while checking whether to park the session instead")
			}
			if park != nil {
				return controller.WorkerUpgradeOutcomeDeferred{}, park, nil
			}
		}
		held := attempt.Admission()
		defer held.Release()
		upgrade := upgradeController.UpgradeSessionWorker
		if observation.Unverified {
			upgrade = upgradeController.UpgradeSessionWorkerUnverified
		}
		outcome, err := upgrade(context.Background(), &held, sessionID, executor, &sessionManager, observation.WorkerBuild)
		return outcome, nil, err
	}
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
