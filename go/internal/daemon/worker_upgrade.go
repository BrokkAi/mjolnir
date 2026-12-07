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
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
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
}

// Reports session activity to the upgrade coordinator.
//
// This is a queued hand-off: the caller is an
// event loop and must never wait on an upgrade decision.
type WorkerUpgradeObserver struct {
	observations *core.ObservationSender[WorkerUpgradeObservation]
}

func (w *WorkerUpgradeObserver) Observe(observation WorkerUpgradeObservation) {
	panic("unported: mj-daemon/src/worker_upgrade.rs WorkerUpgradeObserver::observe")
}

type WorkerUpgradeResult struct {
	SessionID string
	Outcome   sessionruntime.Result[controller.WorkerUpgradeOutcome]
	// Notice for a failure durably applied before this result was published.
	appliedPreparationFailure *string
	// The attempt was preempted by a lifecycle operation or by coordinator
	// shutdown. It judged nothing, so it is neither a success nor a failure.
	Cancelled bool
}

type WorkerUpgradeCoordinator struct {
	supervisor *core.JoinHandle[struct{}]
	observer   *WorkerUpgradeObserver
	results    core.ObservationReceiver[WorkerUpgradeResult]
	gate       *core.RecoveryGate
}

// Rust: `Drop::drop`.
func (w *WorkerUpgradeCoordinator) Drop() {
	panic("unported: mj-daemon/src/worker_upgrade.rs WorkerUpgradeCoordinator::drop")
}

// Share lifecycle admission with all other work on the worker.
// Rust: `WorkerUpgradeCoordinator::spawn`.
func WorkerUpgradeCoordinatorSpawn(sessionManager sessionruntime.SessionManagerControl, recovery *core.RecoveryGate) *WorkerUpgradeCoordinator {
	panic("unported: mj-daemon/src/worker_upgrade.rs WorkerUpgradeCoordinator::spawn")
}

// Close admission and wait for every admitted executor and durable
// settlement. The daemon applies its shared shutdown watchdog outside.
func (w *WorkerUpgradeCoordinator) Shutdown(ctx context.Context) error {
	panic("unported: mj-daemon/src/worker_upgrade.rs WorkerUpgradeCoordinator::shutdown")
}

func (w *WorkerUpgradeCoordinator) Observer() *WorkerUpgradeObserver {
	panic("unported: mj-daemon/src/worker_upgrade.rs WorkerUpgradeCoordinator::observer")
}

func (w *WorkerUpgradeCoordinator) TryResult() (WorkerUpgradeResult, bool) {
	panic("unported: mj-daemon/src/worker_upgrade.rs WorkerUpgradeCoordinator::try_result")
}

// Settle a harness-preparation failure under the attempt's own admission.
// Failing the session is a lifecycle write, so the admission is widened first:
// it waits for work admitted beside preparation and then shares the session
// with nothing. A lifecycle operation or handoff that takes the session first
// leaves the unusable worker for the next attempt.
func settlePreparationFailureExclusively(ctx context.Context, admission *core.RecoveryAttempt, sessionID string, failure sessiontypes.HarnessPreparationFailure, observedUpdatedAt string) (*string, *core.RecoveryAttempt) {
	panic("unported: mj-daemon/src/worker_upgrade.rs settle_preparation_failure_exclusively")
}

// Preparation is disposable; once failure settlement is accepted its short
// durable write holds daemon admission as well as the session's recovery slot.
func settlePreparationFailure(sessionID string, failure *sessiontypes.HarnessPreparationFailure, observedUpdatedAt string, cancelled *atomic.Bool) (string, bool, error) {
	panic("unported: mj-daemon/src/worker_upgrade.rs settle_preparation_failure")
}

// What the coordinator remembers about one session between observations.
//
// Rust derives: Debug, Default, PartialEq, Eq
type policyState struct {
	// The build proved current for this coordinator. While the observed
	// build still matches it, no attempt is needed and nothing is hashed.
	currentBuild        *string
	failedAt            *time.Time
	deferredAt          *time.Time
	consecutiveFailures uint32
}

// Whether an upgrade attempt should start for this observation.
func (p *policyState) due(observation *WorkerUpgradeObservation, now time.Time) bool {
	panic("unported: mj-daemon/src/worker_upgrade.rs PolicyState::due")
}

// Whether a previous attempt proved this exact build current. A worker
// reporting no build is never current: it predates the field, so it
// predates this controller.
func (p *policyState) workerIsKnownCurrent(workerBuild *string) bool {
	panic("unported: mj-daemon/src/worker_upgrade.rs PolicyState::worker_is_known_current")
}

// Fold in what one observation proves, before deciding whether to act.
//
// The one thing it can prove is that the last upgrade took: the worker
// now reports the build that upgrade installed. That releases the
// cooldown an upgrade leaves behind.
func (p *policyState) observe(observation *WorkerUpgradeObservation) {
	panic("unported: mj-daemon/src/worker_upgrade.rs PolicyState::observe")
}

func (p *policyState) record(result *WorkerUpgradeResult, now time.Time) {
	panic("unported: mj-daemon/src/worker_upgrade.rs PolicyState::record")
}

// Whether `now` is at least `window` past `since`. A timestamp in the future -
// a clock that moved backwards, a target whose clock runs ahead - is not
// elapsed.
func elapsedAtLeast(since time.Time, now time.Time, window time.Duration) bool {
	panic("unported: mj-daemon/src/worker_upgrade.rs elapsed_at_least")
}
