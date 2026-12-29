// Port of mj-daemon/src/daemon/snapshot.rs.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// sleepUnlessDone waits for d and reports true, or reports false as soon as
// ctx ends. The daemon's retry loops back off with it, so shutdown ends them.
func sleepUnlessDone(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Derived worker facts, rebuilt on attachment. Records and configuration are
// read afresh when retrying work after gate contention or a policy deadline.
type backgroundPolicyState struct {
	quiet       bool
	workerBuild *string
	// unverified: the policy came from a disconnected unverified-events
	// view, whose snapshot carries the worker's hello build and Status.
	// Kept (not deleted) so the upgrade supervisor can replace the worker
	// once it reports idle.
	unverified bool
	// Why the worker is not replaceable while the session is otherwise idle;
	// empty otherwise. Kept to log a change once, not on every view.
	idleReplacementBlockers []string
}

type removedHostObservation struct {
	id        string
	updatedAt string
}

func (r *RuntimeState) removedHostObservations() []removedHostObservation {
	return withOwner(r, func(owner *runtimeStateOwner) []removedHostObservation {
		ctrl := owner.controller()
		var observed []removedHostObservation
		for session := range owner.activeRecords() {
			if _, retires := core.RemovedHostOutcome(session.State, ctrl.State.Subagents.ContainsKey(session.ID), session.HasRecoveryCopy()); !retires {
				continue
			}
			if owner.lifecycleOwnsPlacement(session.ID) {
				continue
			}
			if !core.PlacementNoLongerConfigured(session.Target, session.MachineID, session.TargetRuntime, &ctrl.Config) {
				continue
			}
			// An unresolved Move can wait indefinitely for manual recovery.
			// The store rechecks Moves that start after this snapshot.
			if committed := owner.committed(); (session.State == core.SessionStateParked || session.State == core.SessionStateError) && committed != nil {
				if move := committed.Moves.GetShared(session.ID); move != nil && !move.IsResolved() {
					continue
				}
			}
			observed = append(observed, removedHostObservation{id: session.ID, updatedAt: session.UpdatedAt})
		}
		return observed
	})
}

func (r *RuntimeState) observeBackgroundPolicy(session *core.SessionRecord, config *core.SharedSnapshot[core.Config], policy *backgroundPolicyState) {
	if policy.quiet {
		r.workerUpgradeObserver.Observe(WorkerUpgradeObservation{
			runtime:     r,
			Session:     *session,
			Config:      *config,
			WorkerBuild: policy.workerBuild,
			Quiet:       true,
			Unverified:  policy.unverified,
		})
	}
}

// Quiet workers need no new view to retry a skipped or delayed operation.
// This only queues observations; coordinators perform the actual I/O.
func (r *RuntimeState) refreshBackgroundPolicies(ctx context.Context, tasks *async.JoinSet[struct{}]) {
	discards := withOwner(r, func(owner *runtimeStateOwner) members {
		records := owner.controller().State.Sessions
		// The owner's shared snapshot: no copy of the configuration per refresh.
		config := owner.configSnapshot
		for sessionID, policy := range owner.backgroundPolicies {
			session := records.GetShared(sessionID)
			if session == nil || !session.State.HasLiveWorker() {
				delete(owner.backgroundPolicies, sessionID)
				continue
			}
			r.observeBackgroundPolicy(session, &config, &policy)
		}
		// A handoff drain would refuse each discard; keep them queued
		// until it lapses or the next daemon's startup sweep takes them.
		if core.UpgradeIsDraining() {
			return members{}
		}
		pending := owner.pendingDiscards
		owner.pendingDiscards = members{}
		return pending
	})
	for id := range discards.Keys() {
		tasks.Spawn(ctx, func(taskCtx context.Context) struct{} {
			r.discardLostSession(taskCtx, id)
			return struct{}{}
		})
	}
}

func (r *RuntimeState) ReloadController(ctx context.Context) error {
	_, err := r.reloadController(ctx)
	return err
}

func (r *RuntimeState) reloadController(ctx context.Context) (uint64, error) {
	// Serialize installs so an earlier phone publication cannot overwrite
	// a later completed lifecycle with the controller snapshot it loaded.
	ack, err := func() (*async.OneshotReceiver[async.Result[struct{}]], error) {
		inactivity := r.configMutation.Lock()
		defer r.configMutation.Unlock()
		if r.committed != nil {
			config, err := core.ConfigLoad()
			if err != nil {
				return nil, err
			}
			r.configureInactivity(inactivity, config.Advanced.AutoAfkMinutes)
			return withOwner(r, func(owner *runtimeStateOwner) *async.OneshotReceiver[async.Result[struct{}]] {
				if ack := owner.installConfig(config); ack != nil {
					return ack
				}
				return owner.roleSyncBarrier()
			}), nil
		}
		loaded, err := r.controllerLoader()
		if err != nil {
			return nil, err
		}
		r.configureInactivity(inactivity, loaded.Config.Advanced.AutoAfkMinutes)
		return withOwner(r, func(owner *runtimeStateOwner) *async.OneshotReceiver[async.Result[struct{}]] {
			if ack := owner.installController(loaded); ack != nil {
				return ack
			}
			return owner.roleSyncBarrier()
		}), nil
	}()
	if err != nil {
		return 0, err
	}
	if ack != nil {
		result, recvErr := ack.Recv(ctx)
		switch {
		case recvErr != nil:
			slog.Warn("role assignment sync acknowledgement lost")
		case result.Err != nil:
			slog.Warn("role assignment sync failed", "error", result.Err)
		}
	}
	return r.publishRevision(), nil
}

// gainsMachine is whether after has a machine before does not. A machine
// that changed counts too: what it runs was learned of another host.
func gainsMachine(before, after *core.Config) bool {
	for id, machine := range after.Machines {
		if previous, known := before.Machines[id]; !known || !reflect.DeepEqual(previous, machine) {
			return true
		}
	}
	return false
}

// Definitive missing-target evidence belongs to the daemon, including
// when no terminal is attached. Generic connection failures stay transient.
func (r *RuntimeState) missingTargetRecord(sessionID string, view *client.ManagedSessionView) (string, string, bool) {
	if view.Error == nil || view.Error.Kind != wiretypes.ViewErrorKindTargetMissing {
		return "", "", false
	}
	detail := view.Error.Detail()
	if view.Connected {
		return "", "", false
	}
	type record struct{ detail, updatedAt string }
	found := withOwner(r, func(owner *runtimeStateOwner) *record {
		if owner.lifecycleOwnsPlacement(sessionID) {
			return nil
		}
		session := owner.controller().State.Sessions.GetShared(sessionID)
		if session == nil || (session.State != core.SessionStateRunning && session.State != core.SessionStateDisconnected) {
			return nil
		}
		// A Move may have finished since the actor released its permit.
		// Never attach an old observation to the replacement placement.
		observed := view.ObservedRevision
		if observed == "" {
			observed = session.UpdatedAt
		} else if observed != session.UpdatedAt {
			return nil
		}
		return &record{detail: detail, updatedAt: observed}
	})
	if found == nil {
		return "", "", false
	}
	return found.detail, found.updatedAt, true
}

// lifecycleOwnsPlacement is whether a running lifecycle operation, or a
// container upgrade that will restart the session, owns the session's
// placement, so no observation may record its loss. A container upgrade owns
// it only once it has committed: before that it has not touched the
// container, and a pending upgrade can wait for a long time.
func (r *runtimeStateOwner) lifecycleOwnsPlacement(sessionID string) bool {
	active, ok := r.lifecycle[sessionID]
	if !ok {
		return false
	}
	if active.kind == lifecycleKindUpgradeContainer {
		return (active.isRunning() || active.restartIntent != nil) && active.control.isCommitted()
	}
	return active.isRunning()
}

// checkoutReadFailed is whether a read of a session's checkout ran into its
// target rather than being refused or cancelled: err from the read, or unread
// when the read ran and its command could not read the checkout.
func checkoutReadFailed(ctx context.Context, err error, unread bool) bool {
	if err == nil {
		return unread
	}
	return ctx.Err() == nil && isOperationalFailure(err)
}

// ObserveFailedCheckoutRead is observeFailedCheckoutRead for the API's
// exports and reads, which wait as long as their own commands do.
func (r *RuntimeState) ObserveFailedCheckoutRead(ctx context.Context, sessionID string) bool {
	return r.observeFailedCheckoutRead(ctx, sessionID, exportTimeout)
}

// observeFailedCheckoutRead records the loss of a failed session's managed
// target after a command sent to its checkout failed. A failed session has no
// relay actor to notice that its target is gone, and one that failed for a
// missing target before revision 236 was never marked; a read of its checkout
// is when the mark matters. No command runs unless such a read already failed,
// and only a confirmed missing target is recorded: an unreachable host or
// engine leaves the session as it is. The probe gets the failed read's own
// timeout, since that read's caller is waiting for it. It reports whether it
// recorded the loss and the daemon's sessions now show it.
func (r *RuntimeState) observeFailedCheckoutRead(ctx context.Context, sessionID string, timeout time.Duration) bool {
	confirm := func(cancelled *atomic.Bool, loaded *controller.Controller) (bool, error) {
		executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(timeout).WithCancellation(ctx)
		return loaded.ConfirmedTargetMissing(ctx, sessionID, &executor)
	}
	return r.observeTargetWith(ctx, sessionID, confirm, store.MarkErrorTargetMissingIfCurrent)
}

// observeTargetWith is observeFailedCheckoutRead with the check of the target
// and the store write it records the loss with.
//
// One task holds the session as background work from before it reads the
// session until its write returns, so the record, the check and the write
// fall in one window no lifecycle runs in. A lifecycle that arrives cancels
// the check (confirm gets the admission's cancel flag) and waits only for the
// task to leave, or for the write it already started; neither it nor a daemon
// handoff waits for a host that does not answer. The check holds no upgrade
// admission and no container lock; only the write holds upgrade admission,
// and none starts once a handoff drains. A caller that leaves does not end
// the admission before the write does.
func (r *RuntimeState) observeTargetWith(ctx context.Context, sessionID string,
	confirm func(cancelled *atomic.Bool, loaded *controller.Controller) (bool, error),
	mark func(sessionID, updatedAt, observedUpdatedAt string) (bool, error)) bool {
	type candidate struct {
		loaded    controller.Controller
		updatedAt string
	}
	eligible := func() *candidate {
		return withOwner(r, func(owner *runtimeStateOwner) *candidate {
			held := owner.controller()
			session := held.State.Sessions.GetShared(sessionID)
			if session == nil || session.State != core.SessionStateError || !session.HasLiveCheckout(&held.Config) ||
				owner.lifecycleOwnsPlacement(sessionID) {
				return nil
			}
			if _, closing := owner.inProgressCloseKind(sessionID); closing {
				return nil
			}
			return &candidate{loaded: controller.Controller{Config: held.Config, State: held.State}, updatedAt: session.UpdatedAt}
		})
	}
	if eligible() == nil {
		return false
	}
	marked, err := core.SpawnBlockingIn(ctx, func() bool {
		attempt, refusal := r.sessionGate().TryStart(sessionID, core.BackgroundWorkTargetObservation)
		if refusal != nil {
			slog.Debug("missing target observation deferred", "session_id", sessionID, "holders", refusal.Holders)
			return false
		}
		defer attempt.Release()
		found := eligible()
		if found == nil {
			return false
		}
		missing, err := confirm(attempt.Cancellation(), &found.loaded)
		if err != nil {
			slog.Debug("could not observe the target of a failed session", "session_id", sessionID, "error", err)
			return false
		}
		if !missing || ctx.Err() != nil || attempt.Cancelled() {
			return false
		}
		activity, err := core.UpgradeActivityUnlessDraining("missing target observation")
		if err != nil {
			return false
		}
		defer activity.Release()
		written, err := mark(sessionID, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), found.updatedAt)
		if err != nil {
			slog.Warn("could not record the missing target of a failed session; the next failed read checks again", "session_id", sessionID, "error", err)
			return false
		}
		return written
	}).Join(ctx)
	if err != nil || !marked {
		return false
	}
	slog.Info("recorded the missing target of a failed session", "session_id", sessionID)
	if err := r.ReloadController(ctx); err != nil {
		// The next reload shows the loss. Until then the sessions held here
		// still show a live checkout, so a retry of the read would fail again.
		slog.Warn("could not reload sessions after recording a missing target", "session_id", sessionID, "error", err)
		return false
	}
	return true
}

func (r *RuntimeState) persistMissingTarget(ctx context.Context, sessionID string, detail string, observedUpdatedAt string) {
	r.persistMissingTargetInner(ctx, sessionID, detail, nil, observedUpdatedAt, false)
}

// Repeat the remedy the store recorded with the missing working directory.
func (r *RuntimeState) persistMissingWorkspace(ctx context.Context, sessionID string, observedUpdatedAt string) {
	r.persistMissingTargetInner(ctx, sessionID, "", func(recovery store.WorkspaceRecovery) string {
		return sessionruntime.RecordedWorkspaceMissingDetail(sessionID, recovery)
	}, observedUpdatedAt, false)
}

func releasePlacementConfig(guard *core.ConfigReadGuard, sessionID string) {
	if err := guard.Close(); err != nil {
		slog.Warn("could not release the configuration lock", "session_id", sessionID, "error", err)
	}
}

func (r *RuntimeState) persistRemovedHost(ctx context.Context, sessionID string, detail string, observedUpdatedAt string) {
	r.persistMissingTargetInner(ctx, sessionID, detail, nil, observedUpdatedAt, true)
}

// persistMissingTargetInner records detail, or, when wordDetail is set, the
// detail the store words with it from the workspace recovery decision.
func (r *RuntimeState) persistMissingTargetInner(ctx context.Context, sessionID string, detail string, wordDetail func(recovery store.WorkspaceRecovery) string, observedUpdatedAt string, checkRemoved bool) {
	var admission *core.ForegroundAdmission
	if checkRemoved {
		held, refusal := r.sessionGateField.TryEnterForeground(sessionID, "removed host observation", core.LifecycleOriginAutomatic)
		if refusal != nil {
			return
		}
		admission = held
		defer admission.Release()
		attached, err := r.lossAffectedWorkerIsAttached(ctx, sessionID)
		if err != nil {
			slog.Warn("could not inspect worker attachment", "session_id", sessionID, "error", err)
			return
		}
		if attached {
			return
		}
	}
	type missingTargetWrite struct {
		state   core.SessionState
		changed bool
		detail  string
	}
	failureReported := false
	var changed missingTargetWrite
	var committedAt string
	for {
		// This timestamp is the optimistic revision of this exact write.
		updatedAt := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
		result, err := blocking(ctx, func() (missingTargetWrite, error) {
			if checkRemoved {
				config, guard, err := core.ConfigLoadLocked()
				if err != nil {
					return missingTargetWrite{}, err
				}
				defer releasePlacementConfig(guard, sessionID)
				session, err := store.ReadDurableSessionRecord(sessionID)
				if err != nil {
					return missingTargetWrite{}, err
				}
				if session == nil {
					return missingTargetWrite{}, nil
				}
				if _, lost := controller.RemovedPlacementLoss(session, &config); !lost {
					return missingTargetWrite{}, nil
				}
				state, written, err := store.MarkRemovedHostSessionMissingIfCurrent(sessionID, detail, updatedAt, observedUpdatedAt)
				return missingTargetWrite{state: state, changed: written, detail: detail}, err
			}
			if wordDetail != nil {
				state, recorded, written, err := store.MarkSessionWorkspaceMissingIfCurrent(sessionID, wordDetail, updatedAt, observedUpdatedAt)
				if err != nil {
					return missingTargetWrite{}, err
				}
				return missingTargetWrite{state: state, changed: written, detail: recorded}, nil
			}
			state, written, err := store.MarkSessionTargetMissingIfCurrent(sessionID, detail, updatedAt, observedUpdatedAt)
			if err != nil {
				return missingTargetWrite{}, err
			}
			return missingTargetWrite{state: state, changed: written, detail: detail}, nil
		})
		if err == nil {
			changed, committedAt = result, updatedAt
			break
		}
		if checkRemoved {
			slog.Warn("removed-host observation deferred until configuration refresh", "session_id", sessionID, "error", err)
			return
		}
		r.reportMissingTargetRetry(sessionID, err, &failureReported)
		if !sleepUnlessDone(ctx, 10*time.Second) {
			return
		}
	}
	admission.Release()
	// Keep the committed outcome through reload retries. Rewriting would
	// now return None and lose the one-time notice or Lost cleanup.
	for {
		err := r.ReloadController(ctx)
		if err == nil {
			break
		}
		r.reportMissingTargetRetry(sessionID, err, &failureReported)
		if !sleepUnlessDone(ctx, 10*time.Second) {
			return
		}
	}
	// The loss was recorded as dismissed when the child had already reported its
	// end, so it is not news.
	alreadyTold := false
	notify := withOwner(r, func(owner *runtimeStateOwner) bool {
		session := owner.controller().State.Sessions.GetShared(sessionID)
		if session == nil || !changed.changed || session.State != changed.state || session.UpdatedAt != committedAt {
			return false
		}
		// A removed configuration entry leaves the worker's fate unknown.
		if changed.state == core.SessionStateLost && !checkRemoved {
			owner.queueLeafDiscard(sessionID)
			return false
		}
		alreadyTold = session.DismissedFailure != nil
		return true
	})
	if notify {
		if alreadyTold {
			slog.Info("retired finished sub-agent on removed host", "session_id", sessionID)
		} else {
			r.pushNotice(sessionID, changed.detail)
		}
	}
}

func (r *RuntimeState) reportMissingTargetRetry(sessionID string, errorArg error, reported *bool) {
	slog.Warn("could not persist missing worker target; retrying", "session_id", sessionID, "error", errorArg)
	if !*reported {
		r.pushNoticef(sessionID, "Could not record missing session target: %s; retrying", errorChainWords(errorArg))
		*reported = true
	}
}

// harnessFailureCurrent is whether a reported harness failure still describes
// the session: no lifecycle or close owns it, and its record is the one the
// actor observed. The store decides which states the failure may settle.
func (r *RuntimeState) harnessFailureCurrent(id string, failure sessionruntime.HarnessStartupFailure) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		if active, ok := owner.lifecycle[id]; ok && active.isRunning() {
			return false
		}
		if _, closing := owner.inProgressCloseKind(id); closing {
			return false
		}
		record := owner.controller().State.Sessions.GetShared(id)
		return record != nil && record.State == failure.ObservedState && record.UpdatedAt == failure.ObservedUpdatedAt
	})
}

// Fail one session whose harness never became usable, so it stops looking
// like a session a driver can wait for. It holds handoff admission, so it
// reads the configuration in use, never the file: a slow or broken one must
// not hold up a handoff or keep the failure from being recorded. The record
// reaches the owner through the committed-state feed.
func (r *RuntimeState) failUnreadySession(ctx context.Context, sessionID string, failure sessionruntime.HarnessStartupFailure) (bool, error) {
	activity, err := core.UpgradeActivityUnlessDraining("harness failure record")
	if err != nil {
		return false, err
	}
	defer activity.Release()
	cause := failure.CauseText()
	config := withOwner(r, func(owner *runtimeStateOwner) core.SharedSnapshot[core.Config] { return owner.configSnapshot })
	applied, err := blocking(ctx, func() (*core.SessionRecord, error) {
		// A lifecycle publishes itself before it asks the gate for the
		// session. Taking the session first means the check below sees that
		// lifecycle, or the lifecycle waits until this write is done. The work
		// owns the admission, because it outlives a cancelled caller.
		admission, refusal := r.sessionGate().TryStart(sessionID, core.BackgroundWorkRelayRecovery)
		if refusal != nil {
			slog.Debug("harness failure record deferred", "session_id", sessionID, "holders", refusal.Holders)
			return nil, nil
		}
		defer admission.Release()
		if !r.harnessFailureCurrent(sessionID, failure) {
			return nil, nil
		}
		state, err := store.LoadState()
		if err != nil {
			return nil, err
		}
		loaded := controller.Controller{Config: *config.Get(), State: state}
		handled, err := loaded.FailUnreadySession(sessionID, cause, failure.ObservedState, failure.ObservedUpdatedAt)
		if err != nil {
			return nil, err
		}
		if !handled {
			return nil, nil
		}
		return loaded.State.Sessions.GetShared(sessionID), nil
	})
	if err != nil || applied == nil {
		return false, err
	}
	if applied.State != core.SessionStateError {
		// End this actor's readiness watch without disqualifying its worker
		// from sync or an automatic upgrade.
		r.pushNoticef(sessionID, "The sub-agent’s harness has not started. Its startup work remains queued. %s", cause)
	} else {
		slog.Warn("runtime snapshot failed", "session_id", sessionID, "detail", cause)
		r.pushNotice(sessionID, *applied.LastError)
	}
	return true, nil
}

func (r *RuntimeState) publishSession(ctx context.Context, sessionID string, view client.ManagedSessionView) error {
	connected := view.Connected
	hasSnapshot := view.Snapshot != nil
	slog.Debug("daemon received a session view", "session_id", sessionID, "connected", connected, "has_snapshot", hasSnapshot)
	type publication struct {
		recoveredFailure   *string
		legacyWorkerNotice *string
		published          bool
	}
	result := withOwner(r, func(owner *runtimeStateOwner) publication {
		ctrl := owner.controller()
		session := ctrl.State.Sessions.GetShared(sessionID)
		if session == nil || !owner.runsRelayActor(sessionID) {
			return publication{}
		}
		// All prompt sources and harness-initiated turns reach this
		// projection publication. Compare start positions with the last
		// observed frontier, not activity: a running turn predating the
		// failure cannot retire it, nor can its completion. The window
		// retains starts even when a whole turn coalesces into one update.
		// The first attachment establishes a baseline; replay is not a
		// newly observed turn start.
		var recoveredFailure *string
		if snapshot := view.Snapshot; snapshot != nil {
			previous := owner.sessions.GetShared(sessionID)
			if previous != nil && previous.Operational != nil && snapshot.Window.LatestTurnStartPosition != nil {
				if recorded, ok := session.PublicError(); ok && *snapshot.Window.LatestTurnStartPosition > previous.ProjectionOrdinal {
					recoveredFailure = &recorded
				}
			}
		}
		var legacyWorkerNotice *string
		if snapshot := view.Snapshot; view.Connected && snapshot != nil && session.State.HasLiveWorker() {
			operational := snapshot.Operational.Get()
			quiet := operational.Quiet()
			if !quiet.IsYes() {
				slog.Debug("session is not quiet; upgrade, checkpoint and move wait", "session_id", sessionID, "reason", quiet.Reason())
			}
			facts := operational.Facts()
			legacy := func(known *bool) bool {
				return core.LegacyAntigravityWorker(session.HarnessKind, known)
			}
			legacyBefore := false
			if previousView := owner.sessions.GetShared(sessionID); previousView != nil && previousView.Operational != nil {
				legacyBefore = legacy(previousView.Operational.Get().BackgroundWorkKnown)
			}
			if !operational.HarnessPreparationFailed() && legacy(facts.BackgroundWorkKnown) && !legacyBefore {
				var recovery string
				if ctrl.State.IsSubagentSession(sessionID) {
					recovery = "Once its work is done, its parent can close it and spawn a new sub-agent on the current build."
				} else {
					recovery = fmt.Sprintf("Once its work is done, use Suspend and then Resume in the session actions, or run `%s` followed by `%s`.", core.MjCommand("suspend --session "+sessionID), core.MjCommand("resume --session "+sessionID))
				}
				notice := fmt.Sprintf("This legacy Antigravity worker cannot track native background tasks. Automatic upgrades leave it running on this build. %s", recovery)
				legacyWorkerNotice = &notice
			}
			replacement := core.WorkerReplacementAutomaticUpgrade
			// One verdict answers both questions: whether the
			// worker is quiet and, when it is not, why.
			idleContext := core.NewIdleContext(session.HarnessKind, replacement)
			verdict := operational.IdleFor(&idleContext)
			upgradeQuiet := verdict.IsIdle()
			// A busy session is not replaced, and that needs no comment.
			// An idle one that is still not replaceable would otherwise
			// be skipped without a trace (B-5).
			var idleReplacementBlockers []string
			if core.CanSubmit(&facts) && !upgradeQuiet {
				idleReplacementBlockers = verdict.Reasons()
			}
			if len(idleReplacementBlockers) > 0 {
				previous, known := owner.backgroundPolicies[sessionID]
				if !known || !slices.Equal(previous.idleReplacementBlockers, idleReplacementBlockers) {
					slog.Info("an idle worker is not replaced",
						"session_id", sessionID,
						"harness", session.HarnessKind,
						"worker_build", snapshot.WorkerBuild,
						"reasons", idleReplacementBlockers)
				}
			}
			policy := backgroundPolicyState{
				idleReplacementBlockers: idleReplacementBlockers,
				quiet:                   upgradeQuiet,
				workerBuild:             snapshot.WorkerBuild,
			}
			config := owner.configSnapshot
			r.observeBackgroundPolicy(session, &config, &policy)
			owner.backgroundPolicies[sessionID] = policy
		} else if snapshot := view.Snapshot; !view.Connected && snapshot != nil && view.Error != nil &&
			view.Error.Kind == wiretypes.ViewErrorKindUnverifiedEvents && session.State.HasLiveWorker() {
			// The worker answered but its events failed verification. The
			// view's snapshot carries the hello build and an operational
			// state (the failed connect's Status, or an established
			// connection's last synced state), so the supervisor can
			// replace the worker once it is idle. The policy stays
			// (never deleted for this kind) and each actor retry
			// refreshes it. A view carrying no snapshot has unknown
			// quiet: never send an observation for it.
			operationalKnown := !snapshot.Operational.PtrEq(core.SharedSnapshot[core.RelayOperationalState]{})
			quiet := false
			if operationalKnown {
				operational := snapshot.Operational.Get()
				idleContext := core.NewIdleContext(session.HarnessKind, core.WorkerReplacementAutomaticUpgrade)
				quiet = operational.IdleFor(&idleContext).IsIdle()
			}
			policy := backgroundPolicyState{
				quiet:       quiet,
				workerBuild: snapshot.WorkerBuild,
				unverified:  true,
			}
			config := owner.configSnapshot
			r.observeBackgroundPolicy(session, &config, &policy)
			owner.backgroundPolicies[sessionID] = policy
		} else {
			delete(owner.backgroundPolicies, sessionID)
		}
		owner.publishView(sessionID, view)
		profileID := owner.controller().State.Sessions.Index(sessionID).LastProfile
		var workerPublication *core.WorkerPublication
		if published := owner.sessions.GetShared(sessionID); published != nil && published.Connected && published.Operational != nil {
			state := published.Operational.Get()
			observed := core.NewWorkerPublication(state.HeldLoginFingerprint, state.AuthenticationRetryIntent, published.ProjectionOrdinal)
			workerPublication = &observed
		}
		// The runtime owner serializes view publication and retirement.
		// The registry serializes this observation with delivery starts.
		rejected := r.rejectedLogins.Lock()
		rejected.ObserveWorker(profileID, sessionID, workerPublication)
		r.rejectedLogins.Unlock()
		return publication{recoveredFailure: recoveredFailure, legacyWorkerNotice: legacyWorkerNotice, published: true}
	})
	if !result.published {
		return nil
	}
	if result.legacyWorkerNotice != nil {
		r.pushPublicNotice(sessionID, *result.legacyWorkerNotice)
	}
	if recordedError := result.recoveredFailure; recordedError != nil {
		upgradeTask, err := core.UpgradeActivity("lifecycle failure clear")
		if err != nil {
			slog.Warn("could not admit lifecycle failure clear", "session_id", sessionID, "error", err)
		} else {
			goLogged("lifecycle failure clear", func() {
				defer upgradeTask.Release()
				r.ClearRecordedLifecycleFailure(ctx, sessionID, *recordedError)
			})
		}
	}
	if err := reachTestHook(ctx, "relay_projection_before_revision_publication"); err != nil {
		return err
	}
	r.publishRevision()
	// The next worker view may already have cleared a reply, resolved
	// a form or recovered a disconnect. Let the common projection decide
	// what arrived before the session loop can overwrite this view.
	if r.activity.current.Load() != nil {
		_, err := r.captureRuntime()
		return err
	}
	return nil
}

// Persist before publishing; the mutex orders concurrent operator toggles.
func (r *RuntimeState) SetOperatorAway(ctx context.Context, away bool) error {
	ids, err := func() ([]string, error) {
		inactivity := r.configMutation.Lock()
		defer r.configMutation.Unlock()
		ids, err := r.persistOperatorAway(ctx, away)
		if err != nil {
			return nil, err
		}
		inactivity.reset()
		r.inactivityChanged.NotifyOne()
		return ids, nil
	}()
	if err != nil {
		return err
	}
	r.deliverOperatorAway(ctx, ids)
	return nil
}

func (r *RuntimeState) persistOperatorAway(ctx context.Context, away bool) ([]string, error) {
	autoAfkWindow := WithConfigOf(r, func(config *core.Config) time.Duration {
		return time.Duration(config.Advanced.AutoAfkMinutes) * 60 * time.Second
	})
	changed, err := store.SetOperatorAway(away, autoAfkWindow)
	if err != nil {
		return nil, err
	}
	if !changed {
		return nil, nil
	}
	// The committed owner is refreshed on access; bootstrap tests have no
	// committed feed and install the freshly loaded controller instead.
	if r.committed == nil {
		loaded, err := r.controllerLoader()
		if err != nil {
			return nil, err
		}
		withOwner(r, func(owner *runtimeStateOwner) struct{} {
			owner.installController(loaded)
			return struct{}{}
		})
		store.Wake()
	}
	r.publishRevision()
	return withOwner(r, func(owner *runtimeStateOwner) []string {
		var ids []string
		for id, view := range owner.sessions.All() {
			if !view.Connected || view.Operational == nil {
				continue
			}
			if version := view.Operational.Get().RelayProtocolVersion; version != nil && *version >= core.RelayOperatorAwayProtocol {
				ids = append(ids, id)
			}
		}
		return ids
	}), nil
}

func (r *RuntimeState) deliverOperatorAway(ctx context.Context, ids []string) {
	var deliveries sync.WaitGroup
	for _, id := range ids {
		deliveries.Add(1)
		goLogged("operator away delivery", func() {
			defer deliveries.Done()
			delivered := func() error {
				timeout, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				handle, err := r.sessionManager.FindSession(timeout, id)
				if err != nil {
					return err
				}
				if handle != nil {
					return handle.SyncNow(timeout)
				}
				return nil
			}()
			if delivered != nil {
				slog.Warn("could not synchronize operator away setting; reconnect will retry", "session_id", id, "result", delivered)
			}
		})
	}
	deliveries.Wait()
}

func syncRoleAssignments(config *core.Config) {
	snapshot := core.RoleAssignmentSnapshotFromConfig(config)
	if _, err := store.SyncRoleAssignmentSnapshot(&snapshot, core.EpochMillis()); err != nil {
		slog.Warn("could not persist role assignments", "error", err)
	}
}
