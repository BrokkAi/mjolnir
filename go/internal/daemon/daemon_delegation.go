// Port of mj-daemon/src/daemon/delegation.rs.

// The daemon owns delegation; control surfaces only observe its effects.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

//sumtype:decl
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
// report, no park. Judged again when the worker publishes a change.
type childCompletionHeld struct{}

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
	if o.value == nil {
		o.value = map[string]uint64{}
	}
	o.value[session]++
}

// Rust: `Clone`.
func (o *observationVersions) clone() observationVersions {
	return observationVersions{value: maps.Clone(o.value)}
}

// Whether the child, or its parent when given, published an observation
// after `judged` was taken.
func (o *observationVersions) changedSince(judged *observationVersions, child string, parent *string) bool {
	moved := func(id string) bool {
		now, haveNow := o.value[id]
		then, haveThen := judged.value[id]
		return haveNow != haveThen || now != then
	}
	return moved(child) || (parent != nil && moved(*parent))
}

// First wait after a child completion fails or finds the child busy.
const completionRetryBase time.Duration = 1 * time.Second

// A completion that keeps failing is tried this rarely (#1456): reviewer
// completion reaches the worker restart queue, which a flat 1 s retry kept full.
const completionFailureCap time.Duration = 300 * time.Second

// A busy child is polled more often: it is working, not failing.
const completionBusyCap time.Duration = 30 * time.Second

// When one child outcome's completion may run again, and how it has been
// going. A settled child waits for its next observation; a later outcome
// starts afresh.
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
	var failures uint32
	var lastFailure *string
	if previous != nil && previous.ordinal == ordinal {
		failures, lastFailure = previous.failures, previous.lastFailure
	}
	if failures < math.MaxUint32 {
		failures++
	}
	var limit time.Duration
	var report bool
	if failure != nil {
		limit = completionFailureCap
		report = lastFailure == nil || *lastFailure != *failure
		lastFailure = failure
	} else {
		limit = completionBusyCap
	}
	delay := core.BackoffDelay(completionRetryBase, limit, failures)
	at := now.Add(delay)
	return completionRetry{
		ordinal:       ordinal,
		at:            &at,
		untilObserved: false,
		failures:      failures,
		lastFailure:   lastFailure,
	}, report
}

// A completion that is waiting on a fact, not failing: it runs again when an
// observation clears this entry.
// Rust: `CompletionRetry::waiting`.
func completionRetryWaiting(ordinal uint64) completionRetry {
	return completionRetry{ordinal: ordinal, untilObserved: true}
}

func (c *completionRetry) holds(ordinal uint64, now time.Time) bool {
	return c.ordinal == ordinal && (c.at == nil || c.at.After(now))
}

type delegationResult struct {
	result    core.SubagentToolResult
	persisted bool
}

// Rust: `From::from` for `DelegationResult`.
func delegationResultFromStoredDelegationResult(stored store.StoredDelegationResult) delegationResult {
	return delegationResult{result: stored.Result, persisted: true}
}

//sumtype:decl
type completed interface{ isCompleted() }

// The result, and how its first delivery attempt ended (a
// real failure carries its cause).
type completedExecuted struct {
	v0 delegationResult
	v1 async.Result[delivery]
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
	value quotaSources
}

func (completedExecuted) isCompleted()     {}
func (completedDelivered) isCompleted()    {}
func (completedStopped) isCompleted()      {}
func (completedUnaccepted) isCompleted()   {}
func (completedWithdrawn) isCompleted()    {}
func (completedQuotaSources) isCompleted() {}

type quotaSourceReader = func(controller.Controller) []accounts.QuotaRefreshRequest

func delegationSpawn(state *RuntimeState, manager sessionruntime.SessionManagerControl, updates sessionruntime.DelegationUpdates, cancellation context.Context) (services, *core.JoinHandle[async.Result[struct{}]]) {
	return spawnWithQuotaSourceReader(state, manager, updates, cancellation, func(held controller.Controller) []accounts.QuotaRefreshRequest {
		return QuotaRefreshProfiles(&held)
	})
}

func spawnWithQuotaSourceReader(state *RuntimeState, manager sessionruntime.SessionManagerControl, updates sessionruntime.DelegationUpdates, cancellation context.Context, quotaSourceReader quotaSourceReader) (services, *core.JoinHandle[async.Result[struct{}]]) {
	return spawnWithQuotaSourceRetry(state, manager, updates, cancellation, quotaSourceReader, quotaSourceRetryBase)
}

// spawnWithQuotaSourceRetry is spawnWithQuotaSourceReader with the first wait
// before a failed source scan runs again.
func spawnWithQuotaSourceRetry(state *RuntimeState, manager sessionruntime.SessionManagerControl, updates sessionruntime.DelegationUpdates, cancellation context.Context, quotaSourceReader quotaSourceReader, retryBase time.Duration) (services, *core.JoinHandle[async.Result[struct{}]]) {
	held := newPolicy(state, &manager, cancellation, quotaSourceReader)
	held.sourceRetryBase = retryBase
	services := held.Services
	task := core.Spawn(func() async.Result[struct{}] {
		return async.Result[struct{}]{Err: delegationRun(context.Background(), state, updates, held, cancellation)}
	})
	return services, task
}

// intervalTicks is tokio's `interval(period)` with
// `MissedTickBehavior::Skip`: a channel that holds a tick at once and gets
// one every period after, dropping a tick nobody took. The ticker ends with
// ctx.
func intervalTicks(ctx context.Context, period time.Duration) <-chan struct{} {
	ticks := make(chan struct{}, 1)
	ticks <- struct{}{}
	go func() {
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				select {
				case ticks <- struct{}{}:
				default:
				}
			}
		}
	}()
	return ticks
}

// notifySignals is `notify.notified()` in a select: a channel that holds one
// signal per notification, as many as the notify stores permits (at most
// one) while nobody takes them. The waiter ends with ctx.
func notifySignals(ctx context.Context, notify *async.Notify) <-chan struct{} {
	signals := make(chan struct{}, 1)
	go func() {
		for notify.Notified(ctx) == nil {
			select {
			case signals <- struct{}{}:
			default:
			}
		}
	}()
	return signals
}

// Refresh the power-ranking table at startup and once an hour.
//
// The fetch is its own task so a five-second timeout cannot stall delegation.
// Daemon tests do not call the public host unless `MJ_POWER_RANKING_URL` is set.
func spawnPowerRankingRefresh(state *RuntimeState, cancellation context.Context) {
	if _, set := os.LookupEnv("MJ_POWER_RANKING_URL"); testing.Testing() && !set {
		return
	}
	ranking := state.powerRanking
	_ = core.Spawn(func() struct{} {
		tick := intervalTicks(cancellation, 60*time.Minute)
		for {
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-tick:
				if err := ranking.Refresh(cancellation, core.EpochSeconds()); err != nil {
					slog.Warn("power-ranking refresh task failed", "error", err)
				}
			}
		}
	})
}

func quotaAdvertisedModels(state *RuntimeState, config *core.Config) core.ModelCatalogs {
	var snapshot *core.ProfileCapabilitiesSnapshot
	if catalog, ok := state.profileCatalog.Get(); ok {
		snapshot = catalog.Snapshot().Get()
	}
	fallback := profilecatalog.AdvertisedModels()
	models := core.ModelCatalogs{}
	for id, profile := range config.Profiles {
		if !profile.Enabled {
			continue
		}
		var discovered []core.SessionConfigChoice
		found := false
		if snapshot != nil {
			if entry, listed := snapshot.Profiles[profile.CapabilitiesKey(id)]; listed && entry.Choices.Kind == core.CapabilityStateReady {
				discovered, found = slices.Clone(entry.Choices.Value.Models), true
			}
		}
		if !found {
			discovered, found = fallback[id]
			discovered = slices.Clone(discovered)
		}
		if found {
			models[id] = discovered
		}
	}
	return models
}

func spawnQuotaTelemetryRefresh(state *RuntimeState, reports *async.Mutex[map[string]accounts.QuotaReportPublication], quotasRx *async.WatchReceiver[map[string]accounts.QuotaReportPublication], cancellation context.Context) {
	_ = core.Spawn(func() struct{} {
		pollTick := intervalTicks(cancellation, 10*time.Minute)
		categoryTick := intervalTicks(cancellation, 60*time.Minute)
		reserveRefresh := notifySignals(cancellation, state.quotaReserveRefresh)
		quotasClosed := false
		for {
			triggerRefresh := false
			var quotasChanged <-chan struct{}
			if !quotasClosed {
				quotasChanged = quotasRx.ChangedReady()
			}
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-pollTick:
				triggerRefresh = true
			case <-quotasChanged:
				if err := quotasRx.Changed(cancellation); err != nil {
					quotasClosed = true
					continue
				}
				triggerRefresh = true
			case <-reserveRefresh:
				triggerRefresh = true
			case <-categoryTick:
				telemetry := state.quotaTelemetry
				powerRanking := state.powerRanking
				refreshed, joinErr := core.SpawnBlocking(func() error {
					if err := telemetry.RefreshCategoryStatsFromStore(); err != nil {
						return err
					}
					snapshot := powerRanking.Snapshot()
					telemetry.LogCellCostEstimates(&snapshot)
					return nil
				}).Join(cancellation)
				if joinErr == nil && refreshed != nil {
					slog.Warn("category burn observation refresh failed", "error", refreshed)
				}
			}
			if triggerRefresh {
				refreshQuotaTelemetry(state, reports, cancellation)
			}
		}
	})
}

// refreshQuotaTelemetry is one trigger of the quota telemetry task: it reads
// what the reserve planning needs, refreshes the telemetry off the task, and
// publishes the projections it produced.
func refreshQuotaTelemetry(state *RuntimeState, reports *async.Mutex[map[string]accounts.QuotaReportPublication], cancellation context.Context) {
	type owned struct {
		config core.Config
		pinned map[string]accounts.PinnedSession
	}
	held := withOwner(state, func(owner *runtimeStateOwner) owned {
		current := owner.controller()
		pinned := map[string]accounts.PinnedSession{}
		for record := range owner.activeRecords() {
			id := record.ID
			// Active top-level and orchestrator sessions keep
			// burning their current profile even after their role's
			// configured provider changed.
			switch record.State {
			case core.SessionStateProvisioning, core.SessionStateRunning,
				core.SessionStateDisconnected, core.SessionStateCheckpointing:
			default:
				continue
			}
			if metadata, found := current.State.Subagents.Get(id); found && !metadata.Orchestrator {
				continue
			}
			var model *string
			if view := owner.sessions.GetShared(id); view != nil && view.Operational != nil {
				operational := view.Operational.Get()
				model = core.EffectiveSessionConfigFromOperational(operational.Config, operational.ConfigOptions).Model
			}
			pinned[id] = accounts.PinnedSession{ProfileID: record.LastProfile, Model: model}
		}
		return owned{config: core.DeepClone(current.Config), pinned: pinned}
	})
	config, pinnedSessions := held.config, held.pinned
	now := int64(core.EpochSeconds())
	catalog, hasCatalog := state.profileCatalog.Get()
	advertisedModels := quotaAdvertisedModels(state, &config)
	// The effort lists each advertised launch value is known to
	// serve, from the same catalogue the subagent API consults. A
	// confirmed empty list means the model has no efforts; a
	// missing value means discovery has not answered yet.
	advertisedEfforts := map[string]map[string][]string{}
	if hasCatalog {
		for id, models := range advertisedModels {
			efforts := map[string][]string{}
			for _, choice := range models {
				known, ok := catalog.CachedModelEfforts(id, choice.Value)
				if !ok {
					continue
				}
				values := make([]string, 0, len(known))
				for _, effort := range known {
					values = append(values, effort.Value)
				}
				efforts[choice.Value] = values
			}
			if len(efforts) > 0 {
				advertisedEfforts[id] = efforts
			}
		}
	}
	var profiles [][2]string
	var projectionReports, reserveReports []accounts.QuotaProjectionInput
	func() {
		held := reports.Lock()
		defer reports.Unlock()
		for _, id := range slices.Sorted(maps.Keys(*held)) {
			publication := (*held)[id]
			profiles = append(profiles, [2]string{id, publication.CacheIdentity})
			if report, ok := activeProjectionReport(id, &publication, &config); ok {
				projectionReports = append(projectionReports, accounts.QuotaProjectionInput{ProfileID: id, Identity: publication.CacheIdentity, Report: report})
			}
			// Reserve planning keeps a schedulable `last_good` during
			// a transient probe error and API-billed profiles with no
			// windows, unlike the published projections.
			if publication.LoginError != nil {
				continue
			}
			scheduling := accounts.SchedulingReport(&publication, now)
			if scheduling == nil {
				continue
			}
			surfaced := accounts.SurfaceQuotaReport(scheduling)
			if profile, err := config.NamedProfile(id); err == nil {
				surfaced.RetainAntigravityPools(profile.AntigravityPools())
			}
			reserveReports = append(reserveReports, accounts.QuotaProjectionInput{ProfileID: id, Identity: publication.CacheIdentity, Report: surfaced})
		}
	}()
	telemetry := state.quotaTelemetry
	powerRanking := state.powerRanking.Snapshot()
	refreshed, joinErr := core.SpawnBlocking(func() error {
		if err := telemetry.RefreshFromStore(profiles, now); err != nil {
			return err
		}
		return telemetry.RefreshProjectionsAndReserves(projectionReports, now, accounts.ReserveRefreshInputs{
			Config:            &config,
			AdvertisedModels:  advertisedModels,
			AdvertisedEfforts: advertisedEfforts,
			PowerRanking:      &powerRanking,
			PinnedSessions:    pinnedSessions,
			ReserveReports:    reserveReports,
		})
	}).Join(cancellation)
	switch {
	case joinErr != nil:
		slog.Warn("quota telemetry refresh task failed", "error", joinErr)
	case refreshed != nil:
		slog.Warn("quota telemetry refresh failed", "error", refreshed)
	default:
		state.publishQuotaProjections()
	}
}

// delegationLoop is the state of `run`'s select loop, which Rust holds as
// locals of one function.
type delegationLoop struct {
	state   *RuntimeState
	backend *ApiBackend
	policy  *policy
	// ctx is the parent of the tasks the loop starts.
	ctx          context.Context
	dispatch     subagentDispatch
	jobs         *async.JoinSet[async.Result[completed]]
	identities   map[uint64]identity
	observations map[string]*sessionruntime.DelegationObservation
	completions  *async.JoinSet[async.Result[childCompletion]]
	// A request's durable execution, told before its delivery starts: a
	// reviewer's ended turn waits for the execution of its handback, never for
	// the delivery of the result.
	executed *async.Unbounded[string]
	// Each completion carries the observation versions it judged, so a change
	// that arrives while it runs is never lost behind the wait it ends in.
	completionIDs map[uint64]delegationJudgement
	versions      observationVersions
	retry         map[string]completionRetry
	// Children whose park waits for their parent's turn, by parent: the
	// parent's next observation ends the wait.
	parkedBehind map[string]string
	// complete judges one child's ended turn: completeChild, or a test's
	// stand-in.
	complete func(ctx context.Context, child string, observation sessionruntime.DelegationObservation) (childCompletion, error)
}

// newDelegationLoop is the loop's state before its first select.
func newDelegationLoop(ctx context.Context, state *RuntimeState, pol *policy) *delegationLoop {
	backend := pol.Services.Backend
	return &delegationLoop{
		state:         state,
		backend:       backend,
		policy:        pol,
		ctx:           ctx,
		jobs:          async.NewJoinSet[async.Result[completed]](),
		identities:    map[uint64]identity{},
		observations:  map[string]*sessionruntime.DelegationObservation{},
		completions:   async.NewJoinSet[async.Result[childCompletion]](),
		executed:      async.NewUnbounded[string](),
		completionIDs: map[uint64]delegationJudgement{},
		retry:         map[string]completionRetry{},
		parkedBehind:  map[string]string{},
		complete: func(ctx context.Context, child string, observation sessionruntime.DelegationObservation) (childCompletion, error) {
			return completeChild(ctx, state, backend, child, observation)
		},
	}
}

// delegationJudgement is what a running completion judged: its child, the
// turn it settles and the observation versions it saw.
type delegationJudgement struct {
	child   string
	ordinal uint64
	judged  observationVersions
}

// maxConcurrentCompletions is how many child completions run at once.
const maxConcurrentCompletions = 32

func delegationRun(ctx context.Context, state *RuntimeState, updates sessionruntime.DelegationUpdates, pol policy, cancellation context.Context) error {
	// This coordinator owns the quota refresher and is the only sender of
	// its batches. Closing the sender is what ends the refresher, which
	// then stops its `codex app-server` clients; nothing else would, and
	// they would keep writing to their profile homes.
	// Release senders blocked on a full queue when its sole consumer exits.
	defer pol.QuotaRx.Drop()
	defer pol.profilesTx.Close()
	spawnPowerRankingRefresh(state, cancellation)
	spawnQuotaTelemetryRefresh(state, pol.reports, pol.quotasTx.Subscribe(), cancellation)
	// Housekeeping for stores written by builds that kept acknowledged rows.
	pruned, err := core.SpawnBlocking(store.PruneAcknowledgedDelegations).Join(ctx)
	if err != nil {
		return err
	}
	if pruned != nil {
		slog.Warn("could not prune acknowledged delegation records", "error", pruned)
	}
	// Finished children whose reports are not yet in the mailbox are
	// rebuilt by the mailbox outbox, on its first sweep at startup and on
	// every sweep after it. It retries a parent whose delegation queue is
	// still connecting. A pass here would duplicate that work, and a failure
	// in it would stop this coordinator and so the daemon.
	revisions := state.revisions.subscribe()
	defer revisions.Close()
	loop := newDelegationLoop(ctx, state, &pol)
	tick := intervalTicks(cancellation, 250*time.Millisecond)
	quotaOpen := true
	refreshOpen := true
	blockedOpen := true
	for {
		if config, probed, started := pol.StartQuotaSourceScan(); started {
			held := controller.Controller{Config: config, State: core.NewStateState()}
			reader := pol.QuotaSourceReader
			task := loop.jobs.Spawn(ctx, func(ctx context.Context) async.Result[completed] {
				requests, err := delegationQuotaSourceScan(ctx, func() quotaSources {
					return scanQuotaSources(held, reader, probed)
				})
				if err != nil {
					return async.Result[completed]{Err: err}
				}
				return async.Result[completed]{Value: completedQuotaSources{value: requests}}
			})
			pol.QuotaSourceTaskStarted(task.ID())
		}
		if !core.UpgradeIsDraining() {
			loop.startReady()
			loop.startCompletions()
		}
		var quotaReady, refreshReady, blockedReady <-chan struct{}
		if blockedOpen {
			blockedReady = state.loginBlockedFeed.Ready()
		}
		if quotaOpen {
			quotaReady = pol.QuotaRx.Ready()
		}
		if refreshOpen {
			refreshReady = pol.RefreshRx.Ready()
		}
		select {
		case <-cancellation.Done():
			return loop.stop()
		case <-updates.Ready():
			id, observation, ok, closed := updates.TryRecv()
			if closed {
				_ = loop.stop()
				return errors.New("delegation observation feed stopped")
			}
			if ok {
				loop.observed(id, observation)
			}
		case <-loop.executed.Ready():
			if requester, ok, _ := loop.executed.TryRecv(); ok {
				// The execution is a version of what the requester's pending
				// completion judges: one still running sees it changed and
				// judges again, and one already waiting is woken.
				loop.versions.bump(requester)
				delete(loop.retry, requester)
			}
		case <-loop.jobs.Ready():
			if joined, ok := loop.jobs.TryJoinNext(); ok {
				loop.jobFinished(joined)
			}
		case <-loop.completions.Ready():
			if joined, ok := loop.completions.TryJoinNext(); ok {
				loop.completionFinished(joined)
			}
		case <-revisions.ChangedReady():
			if err := revisions.Changed(ctx); err != nil {
				_ = loop.stop()
				return fmt.Errorf("daemon revision feed stopped: %w", err)
			}
			pol.Sync(false)
		case <-refreshReady:
			intent, ok, closed := pol.RefreshRx.TryRecv()
			switch {
			case ok:
				pol.Refresh(intent)
			case closed:
				refreshOpen = false
				slog.Error("delegation quota refresh intent feed stopped")
			}
		case <-blockedReady:
			update, ok, closed := state.loginBlockedFeed.TryRecv()
			switch {
			case ok:
				pol.LoginBlocked(update)
			case closed:
				blockedOpen = false
			}
		case <-quotaReady:
			update, ok, closed := pol.QuotaRx.TryRecv()
			switch {
			case ok:
				pol.Quota(update)
			case closed:
				quotaOpen = false
				slog.Error("delegation quota service stopped")
			}
		case <-tick:
			pol.Tick()
		}
	}
}

// startReady starts the jobs the dispatch has ready.
func (l *delegationLoop) startReady() {
	for _, ready := range l.dispatch.Ready(time.Now()) {
		id, work := ready.V0, ready.V1
		parent := id.V0
		deferral := l.dispatch.Deferral(id)
		slog.Debug("delegation dispatch", "parent_session_id", parent, "request_id", id.V1)
		task := l.jobs.Spawn(l.ctx, func(ctx context.Context) async.Result[completed] {
			done, err := l.runJob(ctx, parent, work, deferral)
			return async.Result[completed]{Value: done, Err: err}
		})
		l.identities[task.ID()] = id
	}
}

// runJob is the body of one dispatched job.
func (l *delegationLoop) runJob(ctx context.Context, parent string, work job, deferral *atomic.Bool) (completed, error) {
	switch work := work.(type) {
	case jobExecute:
		request, peerAccepted := work.v0, work.v1
		var peerEventKey *string
		peerEvidence := core.PeerEvidenceFor(peerAccepted, nil)
		// Claim at the single pending-to-executing
		// transition, before executing anything, a read
		// included. A withdrawn request is
		// retired without executing; a claim that failed
		// in transport stays retryable.
		claim, err := l.backend.claimSubagentRequests(ctx, parent, []string{request.RequestID})
		switch {
		case err != nil:
			// A busy relay connection is a refusal that ends with the
			// lifecycle operation, not a failure.
			if sessionruntime.RelayJobDeferredMarks(err) {
				slog.Debug("delegation claim deferred; retrying",
					"parent_session_id", parent, "request_id", request.RequestID, "error", err)
			} else {
				slog.Warn("could not claim a delegation request; retrying",
					"parent_session_id", parent, "request_id", request.RequestID, "error", err)
			}
			return completedUnaccepted{}, nil
		case claim.Unsupported:
		case !slices.Contains(claim.Claimed, request.RequestID):
			slog.Debug("delegation request was withdrawn before its claim; retiring",
				"parent_session_id", parent, "request_id", request.RequestID)
			return completedWithdrawn{}, nil
		default:
			// The claim reply is authoritative and
			// atomic with the queue lock, closing the
			// gap between a possibly stale queue page
			// and this execution.
			if key, found := claim.PeerEventKeys[request.RequestID]; found {
				peerEventKey = &key
			}
			var mayHaveDelivered *bool
			if claim.PeerMayHaveDeliveredRequestIDs != nil {
				delivered := slices.Contains(*claim.PeerMayHaveDeliveredRequestIDs, request.RequestID)
				mayHaveDelivered = &delivered
			}
			peerEvidence = core.PeerEvidenceFor(peerAccepted, &core.PeerClaimEvidence{
				Mailbox:  slices.Contains(claim.PeerAcceptedRequestIDs, request.RequestID),
				Evidence: mayHaveDelivered,
			})
		}
		var admission *core.UpgradeWork
		switch request.Action.(type) {
		case core.SubagentToolActionSendInput, core.SubagentToolActionSendMessage,
			core.SubagentToolActionSpawn, core.SubagentToolActionSpawnOrchestrator,
			core.SubagentToolActionRequestReview, core.SubagentToolActionAskOracle,
			core.SubagentToolActionOverrideReview, core.SubagentToolActionSetReviewBaseline,
			// Its lifecycle persists Closing before yielding
			// admission; the next daemon finishes the close.
			core.SubagentToolActionCloseAgent,
			// A temporary copy is safe to repeat after handoff.
			core.SubagentToolActionFetch,
			// A bounded remote read is safe to repeat after handoff.
			core.SubagentToolActionReadRemote,
			// Hydration and registration are idempotent and safe to repeat after handoff.
			core.SubagentToolActionSubscribeGithub:
		default:
			held, err := core.UpgradeActivityUnlessDraining("delegation execution")
			if err != nil {
				return completedUnaccepted{}, nil
			}
			admission = held
		}
		result, err := l.backend.executeSubagentToolDurableWithPeer(ctx, parent, request, peerEvidence, peerEventKey)
		if err != nil {
			admission.Release()
			var retryable *retryableDelegationError
			if errors.As(err, &retryable) && isUpgradeHandoffRefusal(err) {
				return completedUnaccepted{}, nil
			}
			return nil, err
		}
		// The requester is the session whose ended turn may
		// be waiting on this request.
		_ = l.executed.Send(parent)
		// Durable results can wait for the replacement daemon.
		admission.Release()
		delivered, err := deliverBackground(ctx, l.state, parent, result, deferral)
		outcome := async.Result[delivery]{Value: delivered}
		if err != nil {
			outcome.Err = alternateError(err)
		}
		return completedExecuted{v0: result, v1: outcome}, nil
	case jobDeliver:
		delivered, err := deliverBackground(ctx, l.state, parent, work.value, deferral)
		if err != nil {
			return nil, err
		}
		if delivered == deliveryDelivered {
			return completedDelivered{}, nil
		}
		return completedStopped{}, nil
	}
	panic(fmt.Sprintf("unknown delegation job %T", work))
}

// startCompletions starts the child completions that are due, at most
// maxConcurrentCompletions at a time.
func (l *delegationLoop) startCompletions() {
	for _, child := range slices.Sorted(maps.Keys(l.observations)) {
		if len(l.completionIDs) >= maxConcurrentCompletions {
			break
		}
		observation := l.observations[child]
		outcome := observation.Outcome
		if outcome == nil {
			continue
		}
		waiting, retrying := l.retry[child]
		if !core.DispatchCompletion(l.completing(child), retrying && waiting.holds(outcome.CompletedOrdinal, time.Now())) {
			continue
		}
		childID := child
		seen := *observation
		task := l.completions.Spawn(l.ctx, func(ctx context.Context) async.Result[childCompletion] {
			done, err := l.complete(ctx, childID, seen)
			return async.Result[childCompletion]{Value: done, Err: err}
		})
		l.completionIDs[task.ID()] = delegationJudgement{child: child, ordinal: outcome.CompletedOrdinal, judged: l.versions.clone()}
	}
}

// completing is whether a completion of the child is running.
func (l *delegationLoop) completing(child string) bool {
	for _, running := range l.completionIDs {
		if running.child == child {
			return true
		}
	}
	return false
}

// observed takes one session's published observation (nil: the session's
// observer ended).
func (l *delegationLoop) observed(id string, observation *sessionruntime.DelegationObservation) {
	// A change in the parent ends the wait of children whose park
	// follows its turn; a change in a held child's liveness ends
	// its hold.
	for child, parent := range l.parkedBehind {
		if parent == id {
			delete(l.retry, child)
		}
	}
	if waiting, found := l.retry[id]; found && waiting.untilObserved {
		delete(l.retry, id)
	}
	l.versions.bump(id)
	if observation != nil {
		l.policy.Observe(id, observation)
		l.dispatch.ObserveWithPeer(id, *observation.Requests.Get(), observation.PeerAccepted)
		l.observations[id] = observation
		return
	}
	l.dispatch.Retire(id)
	delete(l.observations, id)
	// A parked child loses its observer and gets a new one when input
	// starts it again. That observer first reports the turn already
	// settled: the child is judged again, the durable noticed turn and
	// report keep that from telling the parent twice, and the park
	// refuses while the waking input is in the outbox or the worker.
	delete(l.retry, id)
}

// taskError is the error a joined task ended with: its panic or abort, or
// what its work returned.
func taskError[T any](joined async.JoinResult[async.Result[T]]) error {
	if joined.Err != nil {
		return joined.Err
	}
	return joined.Value.Err
}

// taskCause is `error.to_string()`: the error's own message, without the
// causes it wraps.
func taskCause(err error) string {
	return core.ErrorChain(err)[0]
}

func (l *delegationLoop) jobFinished(joined async.JoinResult[async.Result[completed]]) {
	err := taskError(joined)
	if l.policy.IsQuotaSourceTask(joined.ID) {
		switch {
		case err != nil:
			l.policy.QuotaSourcesFinished(joined.ID, async.Result[quotaSources]{Err: err})
		default:
			if sources, ok := joined.Value.Value.(completedQuotaSources); ok {
				l.policy.QuotaSourcesFinished(joined.ID, async.Result[quotaSources]{Value: sources.value})
			} else {
				l.policy.QuotaSourcesFinished(joined.ID, async.Result[quotaSources]{Err: errors.New("quota source scan returned the wrong result")})
			}
		}
		return
	}
	id, found := l.identities[joined.ID]
	if !found {
		return
	}
	delete(l.identities, joined.ID)
	if err != nil {
		cause := taskCause(err)
		if l.dispatch.FailedTask(id, cause) {
			slog.Warn("delegation task failed", "parent_session_id", id.V0, "request_id", id.V1, "error", cause)
		} else {
			slog.Debug("delegation task failed", "parent_session_id", id.V0, "request_id", id.V1, "error", cause)
		}
		return
	}
	switch done := joined.Value.Value.(type) {
	case completedExecuted:
		slog.Debug("delegation execution completed", "parent_session_id", id.V0, "request_id", id.V1,
			"delivered", done.v1.Err == nil && done.v1.Value == deliveryDelivered,
			"is_error", done.v0.result.IsError)
		l.dispatch.Executed(id, done.v0)
		switch {
		case done.v1.Err == nil && done.v1.Value == deliveryDelivered:
			l.dispatch.Delivered(id, true, nil)
		case done.v1.Err == nil:
			// The exiting daemon keeps the durable result for the next one.
		default:
			cause := done.v1.Err.Error()
			if l.dispatch.Delivered(id, false, &cause) {
				slog.Warn("delegation delivery failed; retaining result for retry", "parent_session_id", id.V0, "request_id", id.V1, "error", cause)
			} else {
				slog.Debug("delegation delivery failed; retaining result for retry", "parent_session_id", id.V0, "request_id", id.V1, "error", cause)
			}
		}
	case completedDelivered:
		slog.Debug("delegation result delivered", "parent_session_id", id.V0, "request_id", id.V1)
		l.dispatch.Delivered(id, true, nil)
	case completedStopped:
		slog.Debug("delegation delivery stopped by shutdown", "parent_session_id", id.V0, "request_id", id.V1)
	case completedUnaccepted:
		l.dispatch.Unaccepted(id)
	case completedWithdrawn:
		l.dispatch.Withdrawn(id)
	case completedQuotaSources:
		slog.Error("untracked quota source scan completion")
	}
}

func (l *delegationLoop) completionFinished(joined async.JoinResult[async.Result[childCompletion]]) {
	judgement, found := l.completionIDs[joined.ID]
	if !found {
		return
	}
	delete(l.completionIDs, joined.ID)
	id, ordinal, judged := judgement.child, judgement.ordinal, judgement.judged
	if err := taskError(joined); err != nil {
		failure := errorChainText(err)
		next, report := completionRetrySchedule(l.takeRetry(id), ordinal, time.Now(), &failure)
		if report {
			var connecting *delegationQueueConnecting
			if errors.As(err, &connecting) {
				slog.Debug("child completion deferred while delegation queue connects", "child_session_id", id)
			} else {
				retryIn := time.Duration(0)
				if next.at != nil {
					retryIn = max(time.Until(*next.at), 0)
				}
				slog.Warn("delegation child completion failed; retrying with backoff",
					"child_session_id", id, "error", failure, "retry_in_seconds", uint64(retryIn/time.Second))
			}
		}
		l.retry[id] = next
		return
	}
	switch done := joined.Value.Value.(type) {
	case childCompletionSettled:
		delete(l.parkedBehind, id)
		// Whether this turn was reported is the durable record's answer,
		// asked again by every judgement; it never stops the child being
		// judged for parking. A child left running and idle (a wake that
		// failed into actor recovery, or input refused before it opened a
		// turn) is judged at its next observation, and at once when one
		// arrived while this completion ran.
		if l.versions.changedSince(&judged, id, nil) {
			delete(l.retry, id)
			return
		}
		l.retry[id] = completionRetryWaiting(ordinal)
	case childCompletionRetryPark, childCompletionAwaitingReview, childCompletionAwaitingChildren, childCompletionDraining:
		delete(l.parkedBehind, id)
		next, _ := completionRetrySchedule(l.takeRetry(id), ordinal, time.Now(), nil)
		l.retry[id] = next
	case childCompletionAwaitingHandback, childCompletionFollowUpSent, childCompletionHeld:
		// A wait ends at the next observation. One that arrived
		// while this completion ran has already been seen, so
		// the child is judged again at once instead of waiting.
		if l.versions.changedSince(&judged, id, nil) {
			return
		}
		l.retry[id] = completionRetryWaiting(ordinal)
	case childCompletionParkAfterParentTurn:
		if l.versions.changedSince(&judged, id, &done.parent) {
			return
		}
		l.parkedBehind[id] = done.parent
		l.retry[id] = completionRetryWaiting(ordinal)
	}
}

// takeRetry is `retry.remove(&id)`.
func (l *delegationLoop) takeRetry(id string) *completionRetry {
	held, found := l.retry[id]
	if !found {
		return nil
	}
	delete(l.retry, id)
	return &held
}

// stop aborts the running jobs and completions and waits for each, as `run`
// does when its cancellation fires: Rust awaits join_next to completion
// after abort_all, and every task here runs under the per-task context
// AbortAll cancels, so each unwinds and its result is collected before
// stop returns. Joining under the already-cancelled loop context would
// instead abandon tasks still unwinding, touching the store after `run`
// has returned.
func (l *delegationLoop) stop() error {
	l.jobs.AbortAll()
	l.completions.AbortAll()
	for !l.jobs.IsEmpty() {
		joined, ok := l.jobs.JoinNext(context.Background())
		if !ok {
			break
		}
		if joined.Err != nil && !errors.Is(joined.Err, async.ErrAborted) {
			slog.Error("delegation task failed during shutdown", "error", joined.Err)
		}
	}
	for !l.completions.IsEmpty() {
		joined, ok := l.completions.JoinNext(context.Background())
		if !ok {
			break
		}
		if joined.Err != nil && !errors.Is(joined.Err, async.ErrAborted) {
			slog.Error("delegation completion failed during shutdown", "error", joined.Err)
		}
	}
	return nil
}

func delegationQuotaSourceScan(ctx context.Context, read func() quotaSources) (quotaSources, error) {
	requests, err := core.SpawnBlocking(read).Join(ctx)
	if err != nil {
		return quotaSources{}, fmt.Errorf("quota source scan blocking task failed: %w", err)
	}
	return requests, nil
}

func completeChild(ctx context.Context, state *RuntimeState, backend *ApiBackend, childID string, observation sessionruntime.DelegationObservation) (childCompletion, error) {
	relation, err := joinBlocking(ctx, func() (*core.SubagentRecord, error) { return store.LoadSubagent(childID) })
	if err != nil {
		return nil, err
	}
	if relation == nil {
		return childCompletionSettled{}, nil
	}
	// The worker may have recorded a handback without the daemon. Store it
	// before the review decision and the reminder logic read the report.
	var operational *core.RelayOperationalState
	if handle, err := state.sessionManager.Session(ctx, childID); err == nil {
		if snapshot := handle.View.Borrow().Snapshot; snapshot != nil {
			held := *snapshot.Operational.Get()
			operational = &held
		}
	}
	if err := syncChildHandbacksFromView(ctx, childID, operational); err != nil {
		return nil, err
	}
	if observation.Outcome == nil {
		return nil, errors.New("child completion has no outcome")
	}
	outcome := *observation.Outcome
	// The review host owns whether a session's review is open. Asked once,
	// before anything is decided about the ended turn, and before taking the
	// handoff admission: during startup the host defers the answer until its
	// interrupted-review sweep ends, and a handoff must not wait on reviews.
	reviewOpen := state.childReview(ctx, childID).holds()
	handbackQueued, err := handbackPending(ctx, childID, &observation)
	if err != nil {
		return nil, err
	}
	work, err := core.UpgradeActivityUnlessDraining("delegation child completion")
	if err != nil {
		return childCompletionDraining{}, nil
	}
	return settleChild(ctx, state, backend, work, *relation, childSeen{
		handbackQueued: handbackQueued,
		inFlight:       observation.InFlight,
		liveness:       observation.WorkLiveness,
		turnImminent:   observation.TurnImminent,
	}, outcome, reviewOpen)
}

// Persist the handbacks a child's worker recorded directly, before the
// daemon judges a finished turn.
//
// A plain borrowed child records its `handback` in its own relay journal and
// only syncs through the daemon later. Judging the turn from SQLite first
// would send a bogus `HandbackReminder`, or report the following turn while
// an offline turn's handback was never stored. `record_subagent_handback`
// keys each report by its carried turn; the journal owns the report for
// each turn, including when an older daemon stored a conflicting report.
func syncChildHandbacksFromView(ctx context.Context, childID string, operational *core.RelayOperationalState) error {
	var handbacks []core.SubagentHandback
	if operational != nil {
		handbacks = slices.Clone(operational.RecordedHandbacks)
	}
	if len(handbacks) == 0 {
		return nil
	}
	stored, err := joinBlocking(ctx, func() (map[string]core.SubagentHandback, error) {
		return store.LoadSubagentTurnHandbacks(childID, handbacks)
	})
	if err != nil {
		return err
	}
	var changed []core.SubagentHandback
	for _, kept := range handbacks {
		old, found := stored[core.CarriedCommand(kept.CommandID)]
		if !found || old.Message != kept.Message || old.RecordedAtMs != kept.RecordedAtMs {
			changed = append(changed, kept)
		}
	}
	if len(changed) != 0 {
		if _, err := joinBlocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.MirrorSubagentHandbacks(childID, changed)
		}); err != nil {
			return err
		}
	}

	return nil
}

// Whether `child_id`'s worker queue holds a handback the daemon has not
// executed yet. The queue owns a handback until then, so neither the child's
// completion nor its parent's report sweep may judge the ended turn first;
// both ask here. A handback the daemon already executed is no longer the
// queue's: its durable result says what happened (a rejected one recorded no
// report), even while the worker still lists it until the result is
// delivered.
func handbackPending(ctx context.Context, childID string, observation *sessionruntime.DelegationObservation) (bool, error) {
	queued := observation.QueuedHandbacks()
	return joinBlocking(ctx, func() (bool, error) {
		for _, request := range queued {
			prepared, stored, err := store.LoadDelegation(childID, request)
			if err != nil {
				return false, err
			}
			if prepared == nil || stored == nil {
				return true, nil
			}
		}
		return false, nil
	})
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
	// Whether a harness turn of the child's own may be about to open. A held
	// child's "processes exited" wake waits for it rather than racing it.
	turnImminent bool
}

func settleChild(ctx context.Context, state *RuntimeState, backend *ApiBackend, work *core.UpgradeWork, relation core.SubagentRecord, seen childSeen, outcome core.MaterializedTurnOutcome, reviewOpen bool) (childCompletion, error) {
	// `work` is dropped where Rust drops it, and on every earlier return.
	defer func() { work.Release() }()
	handbackQueued, inFlight, liveness := seen.handbackQueued, seen.inFlight, seen.liveness
	childID := relation.ChildSessionID
	if relation.Kind == core.SubagentKindReviewer {
		report, err := joinBlocking(ctx, func() (core.SubagentReport, error) { return store.LoadSubagentReport(childID) })
		if err != nil {
			return nil, err
		}
		var answer *string
		if report.Handback != nil && report.Handback.Answers(outcome.CommandID) {
			message := report.Handback.Message
			answer = &message
		}
		// The worker's queue owns a handback until the daemon has executed
		// it. A turn can end first, when the worker answered its caller after
		// its reply budget with the request still unexecuted (#1580), so a
		// turn end alone never decides that a reviewer did not hand back.
		if core.ReviewerWaitsForHandback(answer != nil, handbackQueued) {
			return childCompletionAwaitingHandback{}, nil
		}
		if answer != nil {
			err = state.ReviewHost().ReviewerFinished(ctx, relation.ParentSessionID, childID, answer)
		} else {
			err = state.ReviewHost().ReviewerEndedWithoutHandback(ctx, relation.ParentSessionID, childID,
				l10n.Msg("the reviewer's turn ended (%s) without a handback", core.TurnOutcomeWords(outcome.Outcome)))
		}
		if err != nil {
			return nil, err
		}
		// The review host owns reviewer closes and retries a failing one with
		// backoff; closing here as well resubmitted it every second (#1456).
		state.ReviewHost().CloseChild(childID)
		return childCompletionSettled{}, nil
	}
	image := core.ChildFinishImage{
		NoticedTurn:      relation.NoticedTurn,
		CompletedOrdinal: outcome.CompletedOrdinal,
		ReviewOpen:       reviewOpen,
		Orchestrator:     relation.Orchestrator,
		HandbackQueued:   handbackQueued,
		ReminderTurn:     core.IsHandbackReminder(outcome.CommandID),
	}
	effects := core.Recover(&image)
	if hasChildEffect(effects, core.ChildEffectOf(core.ChildEffectKindCheckChildren)) {
		report, err := joinBlocking(ctx, func() (core.SubagentReport, error) { return store.LoadSubagentReport(childID) })
		if err != nil {
			return nil, err
		}
		handedBack := report.Handback != nil && report.Handback.Answers(outcome.CommandID)
		waits, err := backend.orchestratorWaits(ctx, childID, handedBack)
		if err != nil {
			return nil, err
		}
		image.ActiveChildren = &waits
		effects = core.Recover(&image)
	}
	if hasChildEffect(effects, core.ChildEffectOf(core.ChildEffectKindSettled)) {
		return childCompletionSettled{}, nil
	}
	if hasChildEffect(effects, core.ChildEffectWait(core.WaitReasonReview)) {
		return childCompletionAwaitingReview{}, nil
	}
	if hasChildEffect(effects, core.ChildEffectWait(core.WaitReasonChildren)) {
		return childCompletionAwaitingChildren{}, nil
	}
	if hasChildEffect(effects, core.ChildEffectWait(core.WaitReasonHandback)) {
		return childCompletionAwaitingHandback{}, nil
	}
	if hasChildEffect(effects, core.ChildEffectOf(core.ChildEffectKindRemind)) {
		nudge, err := backend.RemindSubagentToHandBack(ctx, childID, relation.HandbackTool, &outcome,
			&core.Liveness{Known: true, Liveness: liveness}, inFlight, seen.turnImminent)
		if err != nil {
			return nil, err
		}
		if _, followUp := nudge.(ReportNudgeFollowUpSent); followUp {
			return childCompletionFollowUpSent{}, nil
		}
		if _, held := nudge.(ReportNudgeHolding); held {
			return childCompletionHeld{}, nil
		}
		ordinal := outcome.CompletedOrdinal
		if _, err := joinBlocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.MarkSubagentTurnNoticed(childID, ordinal)
		}); err != nil {
			return nil, err
		}
		if _, pending := nudge.(ReportNudgePending); pending {
			return childCompletionSettled{}, nil
		}
	}
	// Reconciliation asks the review host about sibling children, which can
	// wait on the startup sweep: it runs outside the handoff admission, which
	// is taken again for the park.
	work.Release()
	// Park only once the parent has been told, or when this ending is not news.
	// The report and the marker that covers this ending are written together,
	// so the marker, read after the reconcile, says which it is. A finish that
	// is news but not yet covered is asked again: the readers' snapshot may not
	// have caught up with the observation (the session actor runs ahead of it).
	// The retry backs off and ends when the report is enqueued; no path parks a
	// child whose parent has not heard of it.
	report, err := backend.reconcileChildReport(ctx, relation.ParentSessionID, childID, outcome.CompletedOrdinal)
	if err != nil {
		return nil, err
	}
	switch report := report.(type) {
	case childReportTold:
		image.ReportFact = core.ReportFactTold{}
	case childReportNotNews:
		slog.Debug("a child's ending is not news; it is not parked for it", "child_session_id", childID, "why", report.value)
		image.ReportFact = core.ReportFactNotNews{}
	case childReportNotFinished:
		last, active, err := joinBlocking2(ctx, func() (*uint64, bool, error) { return loadChildTurns(childID) })
		if err != nil {
			return nil, err
		}
		image.ReportFact = core.ReportFactNotFinished{NewerOrActive: (last != nil && *last > outcome.CompletedOrdinal) || active}
	case childReportAwaiting:
		image.ReportFact = core.ReportFactAwaiting{}
	}
	effects = core.SettleChildStep(&image)
	if hasChildEffect(effects, core.ChildEffectOf(core.ChildEffectKindSettled)) {
		return childCompletionSettled{}, nil
	}
	if hasChildEffect(effects, core.ChildEffectOf(core.ChildEffectKindRetryPark)) {
		return childCompletionRetryPark{}, nil
	}
	// A told child waits for the receiving parent turn before its processes stop.
	waits, err := backend.ParkWaitsForParentTurn(ctx, relation.ParentSessionID, childID, outcome.CompletedOrdinal, liveness)
	if err != nil {
		return nil, err
	}
	image.ParentWait = &waits
	effects = core.SettleChildStep(&image)
	switch {
	case len(effects) == 1 && effects[0] == core.ChildEffectOf(core.ChildEffectKindParkAfterParentTurn):
		return childCompletionParkAfterParentTurn{parent: relation.ParentSessionID}, nil
	case len(effects) == 1 && effects[0] == core.ChildEffectOf(core.ChildEffectKindPark):
	default:
		return nil, fmt.Errorf("unexpected child park decision: %v", effects)
	}
	parking, err := core.UpgradeActivityUnlessDraining("delegation child park")
	if err != nil {
		return childCompletionDraining{}, nil
	}
	defer parking.Release()
	// The park checks, under the worker's idle reservation, that this is
	// still the child's last completed turn: one that started and ended
	// since is judged, and reported, on its own.
	parked, err := backend.ParkSubagent(ctx, childID, outcome.CompletedOrdinal)
	if err != nil {
		return nil, err
	}
	if parked == core.ParkOutcomeBusy {
		return childCompletionRetryPark{}, nil
	}
	return childCompletionSettled{}, nil
}

// hasChildEffect is Rust's `effects.contains(&effect)`.
func hasChildEffect(effects []core.ChildEffect, wanted core.ChildEffect) bool {
	return slices.Contains(effects, wanted)
}

// joinBlocking2 is joinBlocking for work that answers two values and an
// error.
func joinBlocking2[A, B any](ctx context.Context, work func() (A, B, error)) (A, B, error) {
	type pair struct {
		first  A
		second B
	}
	joined, err := joinBlocking(ctx, func() (pair, error) {
		first, second, err := work()
		return pair{first, second}, err
	})
	return joined.first, joined.second, err
}

// Results are durable and request-ID keyed. The dispatch phase owns one attempt
// until it settles, with backoff on failure. Handoff must not wait for actor
// queues or relay traffic: coordinator cancellation aborts these jobs and the
// next daemon rebuilds them from the worker queue and stored results.
func deliverBackground(ctx context.Context, runtimeArg *RuntimeState, parent string, result delegationResult, deferral *atomic.Bool) (delivery, error) {
	admission := admitDelivery(ctx, runtimeArg.sessionGate(), parent, deferral)
	if admission == nil {
		return deliveryStopped, nil
	}
	defer admission.Release()
	handle, err := runtimeArg.WorkspaceSessionHandle(ctx, parent)
	if err != nil {
		return deliveryDelivered, err
	}
	if err := delegationDeliver(ctx, &handle, admission, result, func(ctx context.Context) {
		if err := runtimeArg.reconcileParentReports(ctx, parent); err != nil {
			slog.Warn("could not enqueue the parent's finished child reports after result delivery",
				"parent_session_id", parent, "error", errorChainText(err))
		}
	}); err != nil {
		return deliveryDelivered, err
	}
	return deliveryDelivered, nil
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
	kind := core.BackgroundWorkDelegationDelivery
	changed := gate.Subscribe()
	var deferredBy []string
	deferredSet := false
	for {
		admission, refusal := gate.TryStart(parent, kind)
		if refusal == nil {
			deferral.Store(false)
			return admission
		}
		// While deferred, the attempt gives its dispatch slot to other sessions.
		deferral.Store(true)
		holders := refusal.EnglishHolders()
		if !deferredSet || !slices.Equal(deferredBy, holders) {
			slog.Debug("delegation delivery deferred", "parent_session_id", parent, "holders", strings.Join(holders, " and "))
			deferredBy = holders
			deferredSet = true
		}
		var proceed bool
		switch refusal.Cause {
		case core.RefusalCauseClosed:
			proceed = false
		case core.RefusalCauseDaemonDraining:
			proceed = core.UpgradeGate().WaitAfterDraining(ctx)
		case core.RefusalCauseSessionHeld:
			proceed = gate.WaitForBackgroundRelease(ctx, parent, kind, changed)
		}
		if !proceed {
			return nil
		}
	}
}

// Dispatch keeps per-request ownership while foreground Move yields to the
// delivery it needs. Check the durable completion under that admission so
// a cached retry after acknowledgement sends no duplicate completion RPC.
func delegationDeliver(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, admission *core.RecoveryAttempt, result delegationResult, reconcileReports func(ctx context.Context)) error {
	persisted := result.persisted
	completedResult := result.result
	parent := handle.SessionID
	requestID := completedResult.RequestID
	if persisted {
		prepared, stored, err := joinBlocking2(ctx, func() (*store.PreparedDelegation, *store.StoredDelegationResult, error) {
			return store.LoadDelegation(parent, requestID)
		})
		if err != nil {
			return err
		}
		if prepared == nil {
			return nil
		}
		if stored == nil {
			return errors.New("delegation delivery has no durable result")
		}
		completedResult = stored.Result
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		return err
	}
	// The call ends early when the admission is preempted, which drops the
	// leased connection (the lease is not released) as Rust's select does.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	preempted := make(chan struct{})
	go func() {
		if core.WaitUntilCancelled(callCtx, admission.Cancellation()) == nil {
			close(preempted)
			cancel()
		}
	}()
	_, delivered := lease.ConnectionMut().CompleteSubagentRequest(callCtx, completedResult)
	if delivered != nil {
		select {
		case <-preempted:
			lease.Close()
			return errors.New("delegation delivery preempted")
		default:
		}
	}
	lease.Release()
	if delivered != nil {
		return delivered
	}
	if persisted {
		reconcileReports(ctx)
		if _, err := joinBlocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.AcknowledgeDelegation(parent, requestID)
		}); err != nil {
			return err
		}
	}
	return nil
}
