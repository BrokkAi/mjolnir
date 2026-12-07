// Port of mj-daemon/src/daemon/delegation.rs.

// The daemon owns delegation; control surfaces only observe its effects.

package daemon

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type childCompletion interface{ isChildCompletion() }

type childCompletionSettled struct{}

type childCompletionRetryPark struct{}

// The child's own review is open, so its ended turn is not yet a missing
// handback. The verdict wakes the child; this checks again if the review
// ends without waking it (a cancel).
type childCompletionAwaitingReview struct{}

// The child is a orchestrator with live depth-2 workers or undelivered
// `SubagentFinished` mail; no handback reminder, no parent notice, no park.
type childCompletionAwaitingChildren struct{}

// The daemon began handing off before the completion could be admitted;
// the next daemon settles the child.
type childCompletionDraining struct{}

// The child ended its reminder turn waiting for processes it started: no
// report, no park. Judged again at `recheck_at_ms` (the give-up deadline,
// or sooner while a harness turn of the child's own may be about to
// open), or when the worker publishes a change.
type childCompletionHeld struct {
	recheckAtMs int64
}

// The reviewer's turn ended while its worker still holds a handback the
// daemon has not executed. The worker's queue owns that request, so the
// child is not yet missing a handback. Judged again when the handback
// executes or the child's next observation retires the request.
type childCompletionAwaitingHandback struct{}

// A hold follow-up was sent or is queued. Judged again at the child's
// next observation, which is how a follow-up the queue dropped is seen.
type childCompletionFollowUpSent struct{}

// The parent was told, but the child's processes are still running, so
// the park waits until the parent's turn that received the report ends.
// Judged again when the parent's observation changes.
type childCompletionParkAfterParentTurn struct {
	parent string
}

func (childCompletionSettled) isChildCompletion()             {}
func (childCompletionRetryPark) isChildCompletion()           {}
func (childCompletionAwaitingReview) isChildCompletion()      {}
func (childCompletionAwaitingChildren) isChildCompletion()    {}
func (childCompletionDraining) isChildCompletion()            {}
func (childCompletionHeld) isChildCompletion()                {}
func (childCompletionAwaitingHandback) isChildCompletion()    {}
func (childCompletionFollowUpSent) isChildCompletion()        {}
func (childCompletionParkAfterParentTurn) isChildCompletion() {}

// How many observations each session has published, so a completion can tell
// whether the sessions it judged have changed since.
//
// Rust derives: Clone, Default
type observationVersions struct {
	value map[string]uint64
}

func (o *observationVersions) bump(session string) {
	panic("unported: mj-daemon/src/daemon/delegation.rs ObservationVersions::bump")
}

// Whether the child, or its parent when given, published an observation
// after `judged` was taken.
func (o *observationVersions) changedSince(judged *observationVersions, child string, parent *string) bool {
	panic("unported: mj-daemon/src/daemon/delegation.rs ObservationVersions::changed_since")
}

// First wait after a child completion fails or finds the child busy.
const completionRetryBase time.Duration = 1 * time.Second

// A completion that keeps failing is tried this rarely (#1456): reviewer
// completion reaches the worker restart queue, which a flat 1 s retry kept full.
const completionFailureCap time.Duration = 300 * time.Second

// A busy child is polled more often: it is working, not failing.
const completionBusyCap time.Duration = 30 * time.Second

// When one child outcome's completion may run again, and how it has been
// going. Settling the child forgets it; a later outcome starts afresh.
type completionRetry struct {
	ordinal uint64
	// When to try again; `None` waits for an observation that clears it.
	at *time.Time
	// Any new observation of the child ends the wait.
	untilObserved bool
	failures      uint32
	lastFailure   *string
}

// Schedules the next attempt after `previous`. `failure` is the error of
// an attempt that failed, or `None` when the child was only busy. Returns
// whether the failure is news (the first, or a different cause), so a
// persistent failure is warned about once rather than at every retry.
// Rust: `CompletionRetry::schedule`.
func completionRetrySchedule(previous *completionRetry, ordinal uint64, now time.Time, failure *string) (completionRetry, bool) {
	panic("unported: mj-daemon/src/daemon/delegation.rs CompletionRetry::schedule")
}

// A completion that is waiting on a fact, not failing: it runs again at
// `at`, or when an observation clears this entry.
// Rust: `CompletionRetry::waiting`.
func completionRetryWaiting(ordinal uint64, at *time.Time) completionRetry {
	panic("unported: mj-daemon/src/daemon/delegation.rs CompletionRetry::waiting")
}

func (c *completionRetry) holds(ordinal uint64, now time.Time) bool {
	panic("unported: mj-daemon/src/daemon/delegation.rs CompletionRetry::holds")
}

type delegationResult struct {
	result    core.SubagentToolResult
	persisted bool
}

// Rust: `From::from` for `DelegationResult`.
func delegationResultFromStoredDelegationResult(stored store.StoredDelegationResult) delegationResult {
	panic("unported: mj-daemon/src/daemon/delegation.rs DelegationResult::from")
}

type completed interface{ isCompleted() }

// The result, and how its first delivery attempt ended (a
// real failure carries its cause).
type completedExecuted struct {
	v0 delegationResult
	v1 sessionruntime.Result[delivery]
}

type completedDelivered struct{}

// The owner closed during a deferral; the entry stays with the daemon
// that is exiting.
type completedStopped struct{}

type completedUnaccepted struct{}

// The worker no longer holds the request (it was withdrawn before the
// claim arrived), so nothing was executed and nothing is owed.
type completedWithdrawn struct{}

type completedQuotaSources struct {
	value []accounts.QuotaRefreshRequest
}

func (completedExecuted) isCompleted()     {}
func (completedDelivered) isCompleted()    {}
func (completedStopped) isCompleted()      {}
func (completedUnaccepted) isCompleted()   {}
func (completedWithdrawn) isCompleted()    {}
func (completedQuotaSources) isCompleted() {}

type quotaSourceReader = func(controller.Controller) []accounts.QuotaRefreshRequest

func delegationSpawn(state *RuntimeState, manager sessionruntime.SessionManagerControl, updates sessionruntime.DelegationUpdates, cancellation context.Context) (services, *core.JoinHandle[sessionruntime.Result[struct{}]]) {
	panic("unported: mj-daemon/src/daemon/delegation.rs spawn")
}

func spawnWithQuotaSourceReader(state *RuntimeState, manager sessionruntime.SessionManagerControl, updates sessionruntime.DelegationUpdates, cancellation context.Context, quotaSourceReader quotaSourceReader) (services, *core.JoinHandle[sessionruntime.Result[struct{}]]) {
	panic("unported: mj-daemon/src/daemon/delegation.rs spawn_with_quota_source_reader")
}

// Refresh the power-ranking table at startup and once an hour.
//
// The fetch is its own task so a five-second timeout cannot stall delegation.
// Daemon tests do not call the public host unless `MJ_POWER_RANKING_URL` is set.
func spawnPowerRankingRefresh(state *RuntimeState, cancellation context.Context) {
	panic("unported: mj-daemon/src/daemon/delegation.rs spawn_power_ranking_refresh")
}

func spawnQuotaTelemetryRefresh(state *RuntimeState, reports *controller.Mutex[map[string]accounts.QuotaReportPublication], quotasRx *sessionruntime.WatchReceiver[map[string]accounts.QuotaReportPublication], cancellation context.Context) {
	panic("unported: mj-daemon/src/daemon/delegation.rs spawn_quota_telemetry_refresh")
}

func delegationRun(ctx context.Context, state *RuntimeState, updates sessionruntime.DelegationUpdates, policy policy, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/delegation.rs run")
}

func delegationQuotaSourceScan(ctx context.Context, read func() []accounts.QuotaRefreshRequest) ([]accounts.QuotaRefreshRequest, error) {
	panic("unported: mj-daemon/src/daemon/delegation.rs quota_source_scan")
}

func completeChild(ctx context.Context, state *RuntimeState, backend *ApiBackend, childID string, observation sessionruntime.DelegationObservation) (childCompletion, error) {
	panic("unported: mj-daemon/src/daemon/delegation.rs complete_child")
}

// Persist the handbacks a child's worker recorded directly, before the
// daemon judges a finished turn.
//
// A plain borrowed child records its `handback` in its own relay journal and
// only syncs through the daemon later. Judging the turn from SQLite first
// would send a bogus `HandbackReminder`, or report the following turn while
// an offline turn's handback was never stored. `record_subagent_handback`
// keys each report by its carried turn and never lets a newer turn overwrite
// an older one.
func syncChildHandbacksFromView(ctx context.Context, childID string, operational *core.RelayOperationalState) error {
	panic("unported: mj-daemon/src/daemon/delegation.rs sync_child_handbacks_from_view")
}

// Whether `child_id`'s worker queue holds a handback the daemon has not
// executed yet. The queue owns a handback until then, so neither the child's
// completion nor its parent's report sweep may judge the ended turn first;
// both ask here. A handback the daemon already executed is no longer the
// queue's: its durable result says what happened (a rejected one recorded no
// report), even while the worker still lists it until the result is
// delivered.
func handbackPending(ctx context.Context, childID string, observation *sessionruntime.DelegationObservation) (bool, error) {
	panic("unported: mj-daemon/src/daemon/delegation.rs handback_pending")
}

// What the worker published beside a child's ended turn.
type childSeen struct {
	// The worker's queue still holds a handback request from this child that
	// has no completion yet: the request, not the turn, decides its report.
	handbackQueued bool
	// Commands queued or running on the child.
	inFlight []string
	// Whether the processes the turn left running are still alive.
	liveness *core.WorkLiveness
	// When a harness turn of the child's own may be about to open. A held
	// child's "processes exited" wake waits for it rather than racing it.
	turnImminentUntilMs *int64
}

func settleChild(ctx context.Context, state *RuntimeState, backend *ApiBackend, work *core.UpgradeWork, relation core.SubagentRecord, seen childSeen, outcome core.MaterializedTurnOutcome, reviewOpen bool) (childCompletion, error) {
	panic("unported: mj-daemon/src/daemon/delegation.rs settle_child")
}

// The dispatch snapshot and the atomic claim reply both say whether a
// request is committed to the mailbox route. The claim reply is newer, so it
// can only add the route, never take it away.
func claimMailboxRoute(dispatchPeerAccepted bool, peerAcceptedRequestIDs []string, requestID string) bool {
	panic("unported: mj-daemon/src/daemon/delegation.rs claim_mailbox_route")
}

func deliverBackground(ctx context.Context, runtimeArg *RuntimeState, parent string, result delegationResult, deferral *atomic.Bool) (delivery, error) {
	panic("unported: mj-daemon/src/daemon/delegation.rs deliver_background")
}

// How a delivery attempt ended when it did not fail.
type delivery int

const (
	deliveryDelivered delivery = iota
	// The gate or the daemon closed while the delivery waited. The next
	// daemon rebuilds the delivery from the durable result.
	deliveryStopped
)

// A refusal is a deferral, not a failure: the delivery waits on the gate's
// own publications for the holder to release the session (or for a drain to
// lapse) and tries again. It holds no admission while it waits and blocks no
// other session's delivery, which runs in its own task. `None` means the
// owner closed. Failures are not handled here, so they keep their WARN and
// backoff.
func admitDelivery(ctx context.Context, gate *core.RecoveryGate, parent string, deferral *atomic.Bool) *core.RecoveryAttempt {
	panic("unported: mj-daemon/src/daemon/delegation.rs admit_delivery")
}

// Dispatch keeps per-request ownership while foreground Move yields to the
// delivery it needs. Check the durable completion under that admission so
// a cached retry after acknowledgement sends no duplicate completion RPC.
func delegationDeliver(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, admission *core.RecoveryAttempt, result delegationResult, reconcileReports func(ctx context.Context)) error {
	panic("unported: mj-daemon/src/daemon/delegation.rs deliver")
}
