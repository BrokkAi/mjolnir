// Port of mj-daemon/src/daemon/views.rs.

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// projectionStamps is the stamps of the published reports in the shape the
// quota telemetry store matches its projections against.
func projectionStamps(stamps map[string]struct {
	V0 string
	V1 uint64
}) map[string]accounts.ProjectionStamp {
	converted := make(map[string]accounts.ProjectionStamp, len(stamps))
	for profile, stamp := range stamps {
		converted[profile] = accounts.ProjectionStamp{CacheIdentity: stamp.V0, RefreshedAtEpochSeconds: stamp.V1}
	}
	return converted
}

// quotaSnapshotsEqual is Rust's derived equality of the published quota
// snapshot: an absent set or list and an empty one are the same.
func quotaSnapshotsEqual(a, b *wiretypes.QuotaSnapshot) bool {
	normalize := func(snapshot wiretypes.QuotaSnapshot) wiretypes.QuotaSnapshot {
		if len(snapshot.PreferredProfiles) == 0 {
			snapshot.PreferredProfiles = nil
		}
		if len(snapshot.Probing) == 0 {
			snapshot.Probing = nil
		}
		if len(snapshot.QuotaProjections) == 0 {
			snapshot.QuotaProjections = nil
		}
		if len(snapshot.Reports) == 0 {
			snapshot.Reports = nil
		}
		return snapshot
	}
	return reflect.DeepEqual(normalize(*a), normalize(*b))
}

// Whether an automatic lifecycle has stopped making progress.
//
//sumtype:decl
type lifecycleStallProgress interface{ isLifecycleStallProgress() }

type lifecycleStallProgressNotRunning struct{}

// The next possible stall, if the operation currently has a clock.
type lifecycleStallProgressRunning struct {
	value *time.Time
}

type lifecycleStallProgressStalled struct {
	idle time.Duration
	// The stages it is in; empty between stages.
	stages []string
	// The stalled stream, when a transfer owns the idle clock.
	stream *string
	phase  stalledLifecycle
}

func (lifecycleStallProgressNotRunning) isLifecycleStallProgress() {}
func (lifecycleStallProgressRunning) isLifecycleStallProgress()    {}
func (lifecycleStallProgressStalled) isLifecycleStallProgress()    {}

// The lifecycle phase when the stall check asked it to cancel.
type stalledLifecycle int

const (
	stalledLifecycleCancelled stalledLifecycle = iota
	stalledLifecycleAlreadyCancelling
	stalledLifecycleCommitted
)

func (r *RuntimeState) sessionGate() *core.RecoveryGate {
	return r.sessionGateField
}

// acceptedLifecycleCancel is a cancel that the lifecycle registry took.
type acceptedLifecycleCancel struct {
	resumeIntent        *string
	recordSuspendCancel func() error
	restart             bool
	intent              *string
	hold                *core.UpgradeWork
	// pending is the result of the operation that ends the work: the cancelled
	// one, or the retirement of an upgrade that had already failed.
	pending lifecycleWatch
	retires bool
}

// requestLifecycleCancel answers nil when no operation is there to cancel.
func (r *RuntimeState) requestLifecycleCancel(sessionID string, expectedKind *lifecycleKind, expectedMoveOperationID *string) (*acceptedLifecycleCancel, error) {
	result, err := func() (*acceptedLifecycleCancel, error) {
		owner := r.owner()
		defer r.ownerField.Unlock()
		durable, hasDurable := durableSessionState(owner.controller(), sessionID)
		var durablePtr *core.SessionState
		if hasDurable {
			durablePtr = &durable
		}
		active, ok := owner.lifecycle[sessionID]
		// A finished operation is kept only to answer for its outcome.
		if !ok || !active.isVisible() {
			return nil, nil
		}
		if expectedKind != nil && *expectedKind != active.kind {
			if *expectedKind == lifecycleKindMove {
				return nil, fmt.Errorf("this session has no running Move; its %s was left running", active.kind.label())
			}
			return nil, errors.New("this session has no pending container upgrade; its other operation was left running")
		}
		if active.kind == lifecycleKindMove && expectedMoveOperationID != nil &&
			(active.moveOperationID == nil || *active.moveOperationID != *expectedMoveOperationID) {
			return nil, fmt.Errorf("Move %s is no longer the running Move for session %s; its newer operation was left running", *expectedMoveOperationID, sessionID)
		}
		if !active.personMayCancelKind(durablePtr) {
			label := active.kind.label()
			if durablePtr != nil && *durablePtr == core.SessionStateStartupCleanup {
				label = lifecycleKindStartupCleanup.label()
			}
			return nil, fmt.Errorf("the %s of %s cannot be cancelled on its own", label, sessionID)
		}
		if active.pendingUpgradeFailed() {
			// Its lifecycle has ended, so another one has to end the upgrade. It is
			// registered under this lock: no operation can come between.
			started, err := r.retireCancelledUpgradeLocked(owner, sessionID, *active.restartIntent)
			if err != nil {
				return nil, err
			}
			return &acceptedLifecycleCancel{restart: true, pending: started.result, retires: true}, nil
		}
		// A handoff must not close between cancelling a Restart or Resume in
		// memory and recording the cancellation for the next daemon.
		restart := active.kind == lifecycleKindRestart || active.kind == lifecycleKindUpgradeContainer
		var hold *core.UpgradeWork
		if restart && active.restartIntent != nil || active.kind == lifecycleKindResume {
			var err error
			hold, err = core.UpgradeActivity(active.kind.label() + " cancellation")
			if err != nil {
				return nil, err
			}
		}
		// The control decides: a close that committed first refuses this.
		if !active.requestCancel(sessionID, "person cancel from dashboard") {
			hold.Release()
			if active.control.isCommitted() && (active.kind == lifecycleKindSuspend || active.kind == lifecycleKindRestart) {
				return nil, fmt.Errorf("stop of %s has begun closing and cannot be cancelled; wait for it to finish", sessionID)
			}
			return nil, errors.New("lifecycle operation is no longer cancellable")
		}
		if active.kind == lifecycleKindSuspend {
			record := owner.controller().State.Sessions.GetShared(sessionID)
			return &acceptedLifecycleCancel{recordSuspendCancel: active.suspendCancellation(record)}, nil
		}
		if restart {
			active.phase = lifecyclePhaseCancellingRestart{}
		}
		return &acceptedLifecycleCancel{resumeIntent: active.resumeIntent.Load(), restart: restart, intent: active.restartIntent, hold: hold, pending: active.result}, nil
	}()
	if err != nil || result == nil {
		return nil, err
	}
	r.publishRevision()
	return result, nil
}

func (r *RuntimeState) persistLifecycleCancellation(ctx context.Context, sessionID string, cancel *acceptedLifecycleCancel) error {
	defer cancel.hold.Release()
	if cancel.recordSuspendCancel != nil {
		_, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, cancel.recordSuspendCancel()
		})
		return err
	}
	if cancel.resumeIntent != nil {
		// The same writer checks the grant and inserts the intent. If
		// insertion won, our deletion necessarily follows its commit.
		return store.DeleteSessionResumeIntent(sessionID, *cancel.resumeIntent)
	}
	if !cancel.restart {
		return nil
	}
	if cancel.retires {
		defer cancel.pending.Close()
		_, err := runtimeStateWaitLifecycleResult(ctx, cancel.pending)
		r.removeCompletedLifecycle(cancel.pending)
		return err
	}
	if cancel.intent == nil {
		// Cancellation may precede durable admission. Wait for that owner
		// to reject admission or release its intent before acknowledging.
		if _, err := runtimeStateWaitLifecycleResult(ctx, cancel.pending.Clone()); err != nil {
			slog.Debug("Restart stopped before cancellation acknowledgment", "session_id", sessionID, "error", err)
		}
		r.removeCompletedLifecycle(cancel.pending)
		return nil
	}
	// The cancelled lifecycle releases its intent as it ends. The record is for
	// the next daemon, in case this one stops first.
	intent := *cancel.intent
	_, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.RequestSessionRestartCancel(sessionID, intent)
	})
	return err
}

func (r *RuntimeState) CancelLifecycleWithIntent(ctx context.Context, sessionID string) error {
	return r.cancelSelectedLifecycle(ctx, sessionID, nil, nil)
}

func (r *RuntimeState) CancelContainerUpgrade(ctx context.Context, sessionID string) error {
	kind := lifecycleKindUpgradeContainer
	return r.cancelSelectedLifecycle(ctx, sessionID, &kind, nil)
}

func (r *RuntimeState) cancelSelectedLifecycle(ctx context.Context, sessionID string, expectedKind *lifecycleKind, expectedMoveOperationID *string) error {
	cancel, err := r.requestLifecycleCancel(sessionID, expectedKind, expectedMoveOperationID)
	if err != nil {
		return err
	}
	if cancel == nil {
		return fmt.Errorf("no lifecycle operation is running for session %s", sessionID)
	}
	return r.persistLifecycleCancellation(ctx, sessionID, cancel)
}

func (r *RuntimeState) CancelLifecycleIfActive(ctx context.Context, sessionID string) (bool, error) {
	cancel, err := r.requestLifecycleCancel(sessionID, nil, nil)
	if err != nil {
		return false, err
	}
	if cancel == nil {
		return false, nil
	}
	if err := r.persistLifecycleCancellation(ctx, sessionID, cancel); err != nil {
		return false, err
	}
	return true, nil
}

// Interrupt and join lifecycle owners before closing the session manager
// and database writer. An owner still writes to both, so nothing here gives
// up on one: the shutdown watchdog is the only bound.
func (r *RuntimeState) cancelAndWaitLifecycles(ctx context.Context) error {
	type interrupted struct {
		sessionID   string
		operationID string
		kind        lifecycleKind
		stage       string
		result      lifecycleWatch
	}
	pending := withOwner(r, func(owner *runtimeStateOwner) []interrupted {
		var pending []interrupted
		for _, sessionID := range slices.Sorted(maps.Keys(owner.lifecycle)) {
			active := owner.lifecycle[sessionID]
			if !active.isRunning() {
				continue
			}
			active.interruptForShutdown()
			stage := active.kind.label()
			if labels := active.stageLabels(); len(labels) > 0 {
				stage = labels[len(labels)-1]
			}
			pending = append(pending, interrupted{
				sessionID:   sessionID,
				operationID: active.operationID,
				kind:        active.kind,
				stage:       stage,
				result:      active.result.Clone(),
			})
		}
		return pending
	})
	// The watchdog names only its shutdown step, so these lines name the
	// operations that step waits for.
	for _, operation := range pending {
		slog.Info("daemon shutdown is joining a lifecycle operation", "session_id", operation.sessionID, "kind", operation.kind.logLabel(), "stage", operation.stage)
	}
	for _, operation := range pending {
		r.interruptOperation(operation.sessionID, operation.operationID)
		for operation.result.BorrowAndUpdate() == nil {
			if err := operation.result.Changed(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("lifecycle owner stopped without a result for session %s: %w", operation.sessionID, err)
			}
		}
	}
	return nil
}

// Every lifecycle operation running now.
//
// The dashboard receives these through a watch channel built by its own
// poller, which the phone server does not have; rather than plumb that
// channel through the session-manager handle, the phone loop reads the
// same state directly. The read is a mutex acquisition over a small map,
// and it happens once per published snapshot, so it never blocks the
// loop the way an await on the async snapshot path would.
func (r *RuntimeState) ActiveLifecycles() []wiretypes.RuntimeLifecycleView {
	views, _ := withOwner2(r, runtimeStateActiveLifecyclesWith)
	return views
}

// projectedLifecycleKind is the transition visible to clients. A top-level
// session still answers during park, and input can join its wake.
func (owner *runtimeStateOwner) projectedLifecycleKind(sessionID string) (kind *wiretypes.RuntimeLifecycleKind, waking bool) {
	active := owner.lifecycle[sessionID]
	if active == nil || !active.isVisible() {
		return nil, false
	}
	if (active.kind == lifecycleKindPark || active.kind == lifecycleKindUnpark) &&
		!owner.controller().State.Subagents.ContainsKey(sessionID) {
		return nil, active.kind == lifecycleKindUnpark
	}
	projected := fromRuntimeLifecycleKindFrom(active.kind)
	return &projected, false
}

// Project records and ownership from the same transition boundary.
// Rust: `RuntimeState::active_lifecycles_with`.
func runtimeStateActiveLifecyclesWith(owner *runtimeStateOwner) ([]wiretypes.RuntimeLifecycleView, wiretypes.SortedStringSet) {
	var waking wiretypes.SortedStringSet
	ctrl := owner.controller()
	var views []wiretypes.RuntimeLifecycleView
	for _, sessionID := range slices.Sorted(maps.Keys(owner.lifecycle)) {
		kind, isWaking := owner.projectedLifecycleKind(sessionID)
		if isWaking {
			if waking == nil {
				waking = wiretypes.SortedStringSet{}
			}
			waking[sessionID] = struct{}{}
		}
		if kind == nil {
			continue
		}
		active := owner.lifecycle[sessionID]
		var durablePtr *core.SessionState
		if durable, ok := durableSessionState(ctrl, sessionID); ok {
			durablePtr = &durable
		}
		stages := make([]core.ProvisionStage, 0, len(active.activeStages))
		for stage := range active.activeStages {
			stages = append(stages, stage)
		}
		slices.SortFunc(stages, func(left, right core.ProvisionStage) int { return left.Compare(right) })
		activeStages := make([]wiretypes.DaemonPair[core.ProvisionStage, uint64], 0, len(stages))
		for _, stage := range stages {
			activeStages = append(activeStages, wiretypes.DaemonPair[core.ProvisionStage, uint64]{First: stage, Second: active.activeStages[stage].V1})
		}
		view := wiretypes.RuntimeLifecycleView{
			OperationID:           active.operationID,
			MoveOperationID:       active.moveOperationID,
			Cancellable:           active.cancellableByPerson(durablePtr),
			SessionID:             sessionID,
			Kind:                  *kind,
			StartedAtEpochSeconds: active.startedAtEpochSeconds,
			ActiveStages:          activeStages,
			ResumeDestination:     active.resumeDestination,
			Words:                 active.notice,
		}
		if active.notice != nil {
			view.Notice = new(active.notice.English())
		}
		views = append(views, view)
	}
	return views, waking
}

// The lifecycle state of one in-memory record, or `None` when the daemon
// holds no record for it. Reading one field costs one lock rather than a
// clone of every record, which is what a poll wants.
func (r *RuntimeState) SessionState(sessionID string) (core.SessionState, bool) {
	return withOwner2(r, func(owner *runtimeStateOwner) (core.SessionState, bool) {
		return owner.sessionState(sessionID)
	})
}

func (r *runtimeStateOwner) sessionState(sessionID string) (core.SessionState, bool) {
	record := r.controller().State.Sessions.GetShared(sessionID)
	if record == nil {
		return "", false
	}
	closeKind, closing := r.inProgressCloseKind(sessionID)
	if closing {
		return projectedSessionState(record.State, &closeKind), true
	}
	return record.State, true
}

// CheckPushLifecycle reads the verdict's inputs under the owner lock
// without capturing the viewer feed.
func (r *RuntimeState) CheckPushLifecycle(sessionID string) error {
	return withOwner(r, func(owner *runtimeStateOwner) error {
		if err := owner.ensureAvailable(); err != nil {
			return err
		}
		record, found := owner.controller().State.Sessions.Get(sessionID)
		if !found {
			return core.RefusalPreconditionf("unknown session %s", sessionID)
		}
		// Include a close admitted before the record itself changes.
		record.State, _ = owner.sessionState(sessionID)
		lifecycle, _ := owner.projectedLifecycleKind(sessionID)
		var move *core.MoveOperation
		var hold core.RecoveryHold
		if committed := owner.committed(); committed != nil {
			move = committed.Moves.GetShared(sessionID)
			hold, _ = committed.RecoveryHolds.Get(sessionID)
		}
		_, transitioning := transitionKind(&record, lifecycle, move, hold)
		switch pushLifecycleOffer(transitioning, move, hold) {
		case wiretypes.SessionOfferTransitioning:
			return core.RefusalPreconditionMsg(wiretypes.SessionTransitionReason())
		case wiretypes.SessionOfferHidden:
			refusal, _ := hold.Refusal(sessionID, nil)
			return refusal
		default:
			return nil
		}
	})
}

// One in-memory session record, or `None` when the daemon holds none.
func (r *RuntimeState) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	return withOwner2(r, func(owner *runtimeStateOwner) (core.SessionRecord, bool) {
		return owner.controller().State.Sessions.Get(sessionID)
	})
}

func (r *RuntimeState) CheckoutRecord(sessionID string) (core.SessionRecord, bool, bool) {
	type answer struct {
		record      core.SessionRecord
		live, found bool
	}
	read := withOwner(r, func(owner *runtimeStateOwner) answer {
		held := owner.controller()
		record, found := held.State.Sessions.Get(sessionID)
		return answer{record, found && record.HasLiveCheckout(&held.Config), found}
	})
	return read.record, read.live, read.found
}

func (r *RuntimeState) WorkspaceSessionHandle(ctx context.Context, sessionID string) (sessionruntime.ManagedSessionHandle, error) {
	record, ok := r.SessionRecord(sessionID)
	if !ok {
		return sessionruntime.ManagedSessionHandle{}, core.RefusalPreconditionf("unknown session")
	}
	if record.Target == nil || record.State != core.SessionStateRunning || r.CloseIsRequested(sessionID) {
		return sessionruntime.ManagedSessionHandle{}, core.RefusalPreconditionf("session must have a live running target for file injection")
	}
	handle, err := r.sessionManager.Session(ctx, sessionID)
	if err != nil {
		return sessionruntime.ManagedSessionHandle{}, err
	}
	return *handle, nil
}

// The lifecycle operation this specific session is running, if any, named
// along with its age. A checkpoint conflicts only with its own session's
// operations, never with another session's (#1010).
func (r *RuntimeState) sessionLifecycleBusy(sessionID string) (sessionLifecycleBusy, bool) {
	return withOwner2(r, func(owner *runtimeStateOwner) (sessionLifecycleBusy, bool) {
		active, ok := owner.lifecycle[sessionID]
		if !ok || !active.isRunning() {
			return sessionLifecycleBusy{}, false
		}
		return describeLifecycleBusy(sessionID, active), true
	})
}

// Any session's running lifecycle operation, named the same way. The
// config-rename guard reports this, so its refusal says which operation
// stands in the way rather than only that one does (#1010).
func (r *RuntimeState) anyLifecycleBusy() (sessionLifecycleBusy, bool) {
	return withOwner2(r, func(owner *runtimeStateOwner) (sessionLifecycleBusy, bool) {
		for _, sessionID := range slices.Sorted(maps.Keys(owner.lifecycle)) {
			if active := owner.lifecycle[sessionID]; active.isRunning() {
				return describeLifecycleBusy(sessionID, active), true
			}
		}
		return sessionLifecycleBusy{}, false
	})
}

// In-memory records and ownership sampled with the same lock order as
// completion. A web publish must not pair old records with a new absence
// of ownership, even while its background database reload is in flight.
func (r *RuntimeState) SessionProjection() (core.SnapshotMap[string, core.SessionRecord], []wiretypes.RuntimeLifecycleView) {
	type projection struct {
		records    core.SnapshotMap[string, core.SessionRecord]
		operations []wiretypes.RuntimeLifecycleView
	}
	projected := withOwner(r, func(owner *runtimeStateOwner) projection {
		operations, _ := runtimeStateActiveLifecyclesWith(owner)
		return projection{records: owner.projectedRecords(), operations: operations}
	})
	return projected.records, projected.operations
}

// What the resume dialog lists: every inactive session that is not a
// sub-agent, with the import de-duplication data from the store and from
// every record. Only shared map handles cross the owner lock; the copies
// are made after.
func (r *RuntimeState) resumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	type snapshot struct {
		records            core.SnapshotMap[string, core.SessionRecord]
		subagents          core.SnapshotMap[string, core.SubagentMetadata]
		moves              core.SnapshotMap[string, core.MoveOperation]
		config             core.Config
		localCheckoutRoots []string
	}
	taken := withOwner(r, func(owner *runtimeStateOwner) snapshot {
		ctrl := owner.controller()
		records := owner.projectedRecords()
		roots := core.LocalCheckoutRoots(&ctrl.State, records)
		var moves core.SnapshotMap[string, core.MoveOperation]
		if committed := owner.committed(); committed != nil {
			moves = committed.Moves
		}
		return snapshot{records: records, subagents: ctrl.State.Subagents, moves: moves, config: ctrl.Config, localCheckoutRoots: roots}
	})
	// Read after the owner lock, from the store's own connection: nothing
	// under the lock may wait on it. One statement, so the rows and the
	// log come from one snapshot, and taken after the records, so every
	// identity a park or Move replaced between the two reads is in it: the
	// overwrite that committed has already logged what it replaced.
	adopted, err := adoptedNativeSessions(ctx, taken.records)
	if err != nil {
		return client.ResumeCandidates{}, err
	}
	candidates := client.ResumeCandidates{LocalCheckoutRoots: taken.localCheckoutRoots}
	for id, record := range taken.records.All() {
		if record.State.IsActive() || taken.subagents.ContainsKey(id) || core.IsViewID(id) {
			continue
		}
		if operation := taken.moves.GetShared(id); operation != nil {
			candidates.Moves = append(candidates.Moves, *operation)
		}
		candidates.Candidates = append(candidates.Candidates, client.ResumeCandidateOf(record, &taken.config))
	}
	keys := slices.SortedFunc(maps.Keys(adopted), func(left, right core.NativeIdentity) int {
		if byHarness := cmp.Compare(core.HarnessKindOrdinal(left.Harness), core.HarnessKindOrdinal(right.Harness)); byHarness != 0 {
			return byHarness
		}
		return cmp.Compare(left.NativeSessionID, right.NativeSessionID)
	})
	for _, key := range keys {
		candidates.AdoptedNativeSessions = append(candidates.AdoptedNativeSessions, wiretypes.DaemonPair[core.HarnessKind, string]{First: key.Harness, Second: key.NativeSessionID})
	}
	return candidates, nil
}

// adoptedNativeSessions combines durable adoption with identities projected
// in memory before their rows have been saved.
func adoptedNativeSessions(ctx context.Context, records core.SnapshotMap[string, core.SessionRecord]) (map[core.NativeIdentity]struct{}, error) {
	adopted, err := blocking(ctx, store.AdoptedNativeSessions)
	if err != nil {
		return nil, err
	}
	canonical := map[core.NativeIdentity]struct{}{}
	for key := range adopted {
		k := core.NativeIdentityKey(key.Harness, key.NativeSessionID)
		canonical[k] = struct{}{}
	}

	for _, record := range records.All() {
		if record.NativeSessionID != nil {
			k := core.NativeIdentityKey(record.HarnessKind, *record.NativeSessionID)
			canonical[k] = struct{}{}
		}
	}
	return canonical, nil
}

// The session `mj go` opens in `workspace_id`: `last_session_id` while it
// is still eligible, otherwise the most recently updated eligible one.
func (r *RuntimeState) goStartupSession(workspaceID string, lastSessionID *string) (core.SessionRecord, bool) {
	type taken struct {
		records   core.SnapshotMap[string, core.SessionRecord]
		subagents core.SnapshotMap[string, core.SubagentMetadata]
	}
	held := withOwner(r, func(owner *runtimeStateOwner) taken {
		return taken{records: owner.projectedRecords(), subagents: owner.controller().State.Subagents}
	})
	eligible := func(session *core.SessionRecord) bool {
		return session.WorkspaceID == workspaceID && !session.Archived &&
			!held.subagents.ContainsKey(session.ID) && !core.IsViewID(session.ID) &&
			session.State != core.SessionStateDestroyedWithDataLoss
	}
	if lastSessionID != nil {
		if session := held.records.GetShared(*lastSessionID); session != nil && eligible(session) {
			return *session, true
		}
	}
	// `max_by_key` keeps the last of equal keys, and the records are walked in id order.
	var newest *core.SessionRecord
	for _, session := range held.records.All() {
		if eligible(session) && (newest == nil || session.UpdatedAt >= newest.UpdatedAt) {
			newest = session
		}
	}
	if newest == nil {
		return core.SessionRecord{}, false
	}
	return *newest, true
}

func (r *RuntimeState) workerControllerProjection() controller.Controller {
	return withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		return owner.pollableWorkerInputs().controller()
	})
}

func (r *RuntimeState) controllerProjection() controller.Controller {
	return withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		state := owner.controller().State
		state.Sessions = owner.projectedRecords()
		return controller.Controller{Config: owner.controller().Config, State: state}
	})
}

func (r *RuntimeState) activeControllerProjection() controller.Controller {
	return withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		source := &owner.controller().State
		state := core.NewStateState()
		for record := range owner.activeRecords() {
			state.Sessions.Insert(record.ID, *record)
		}
		// Each session's environment binding and its owner's record travel
		// with it: the checkout a session writes to is its owner's.
		for _, id := range slices.Collect(state.Sessions.Keys()) {
			state.CopyEnvironmentOf(source, id)
		}
		return controller.Controller{Config: owner.controller().Config, State: state}
	})
}

func (r *RuntimeState) setLifecycleResumeDestination(sessionID string, profileID string, targetID string) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok {
			active.resumeDestination = &[2]string{profileID, targetID}
			r.publishRevision()
		}
		return struct{}{}
	})
}

// The stages the running lifecycle `operation_id` of `session_id` is in
// now. A waiting upgrade handoff reads this when it names its blockers.
// Empty once that operation has ended or has reported no stage.
func (r *RuntimeState) lifecycleStageLabels(sessionID string, operationID string) []string {
	return withOwner(r, func(owner *runtimeStateOwner) []string {
		active, ok := owner.lifecycle[sessionID]
		if !ok || active.operationID != operationID || !active.isRunning() {
			return nil
		}
		return active.stageLabels()
	})
}

func (r *RuntimeState) changeLifecycleStage(sessionID string, operationID string, stage core.ProvisionStage, active bool) {
	changed := withOwner(r, func(owner *runtimeStateOwner) bool {
		operation, ok := owner.lifecycle[sessionID]
		if !ok || operation.operationID != operationID || !operation.isRunning() {
			return false
		}
		operation.progress.lastStageChange = time.Now()
		if changed := operation.progress.stallProgressChanged; changed != nil {
			changed.NotifyOne()
		}
		entry, present := operation.activeStages[stage]
		if active {
			if !present {
				startedAt, known := stage.StartedAtEpochSeconds()
				if !known {
					startedAt = epochSeconds()
				}
				entry.V1 = startedAt
			}
			entry.V0++
			operation.activeStages[stage] = entry
			return entry.V0 == 1
		}
		if !present {
			return false
		}
		entry.V0--
		if entry.V0 == 0 {
			delete(operation.activeStages, stage)
			return true
		}
		operation.activeStages[stage] = entry
		return false
	})
	if changed {
		r.publishRevision()
	}
}

func (r *RuntimeState) allocateLifecycleStreamID(sessionID string, operationID string) (uint64, bool) {
	return withOwner2(r, func(owner *runtimeStateOwner) (uint64, bool) {
		operation, ok := owner.lifecycle[sessionID]
		if !ok || operation.operationID != operationID ||
			(operation.kind != lifecycleKindCreate && operation.kind != lifecycleKindUnpark) || !operation.isRunning() {
			return 0, false
		}
		streamID := operation.progress.nextStream
		operation.progress.nextStream++
		return streamID, true
	})
}

// endLifecycleStream retires a stream once its command has returned,
// whatever the command reported on the way.
func (r *RuntimeState) endLifecycleStream(sessionID string, operationID string, streamID uint64) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		operation, ok := owner.lifecycle[sessionID]
		if !ok || operation.operationID != operationID {
			return struct{}{}
		}
		if _, ok := operation.progress.streams[streamID]; ok {
			delete(operation.progress.streams, streamID)
			operation.progress.lastStageChange = time.Now()
		}
		return struct{}{}
	})
}

func (r *RuntimeState) recordLifecycleCommandActivity(sessionID string, operationID string, streamID uint64, purpose string, activity core.CommandActivity) {
	switch activity.Kind {
	case core.CommandActivityStageStarted:
		r.changeLifecycleStage(sessionID, operationID, activity.Stage, true)
		return
	case core.CommandActivityStageFinished:
		r.changeLifecycleStage(sessionID, operationID, activity.Stage, false)
		return
	default:
	}
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		operation, ok := owner.lifecycle[sessionID]
		if !ok || operation.operationID != operationID || !operation.isRunning() {
			return struct{}{}
		}
		progress := &operation.progress
		now := time.Now()
		switch activity.Kind {
		case core.CommandActivityStdinStarted:
			progress.streams[streamID] = activeStream{purpose: purpose, lastByte: now}
			if started := progress.stallProgressChanged; started != nil {
				started.NotifyOne()
			}
		case core.CommandActivityStdinBytes:
			if stream, ok := progress.streams[streamID]; ok && activity.Bytes != 0 {
				stream.lastByte = now
				progress.streams[streamID] = stream
			}
		case core.CommandActivityStdinFinished:
			stream, ok := progress.streams[streamID]
			switch {
			case !ok:
			case operation.kind == lifecycleKindUnpark:
				// Local EOF is not the end of the command: the target can
				// still be extracting or publishing what was sent. Unpark's
				// stall clock has no stage to fall back on, so the stream
				// stays armed from here until the command returns
				// (endLifecycleStream); without it a remote hang after EOF
				// held the session's lifecycle admission with no bound
				// (#1840).
				stream.lastByte = now
				progress.streams[streamID] = stream
			default:
				// The stage clock bounds the rest of the command.
				delete(progress.streams, streamID)
				progress.lastStageChange = now
			}
		case core.CommandActivityStageStarted, core.CommandActivityStageFinished:
			panic("stage activity was handled above")
		default:
			panic(fmt.Sprintf("unclassified command activity %v", activity.Kind))
		}
		return struct{}{}
	})
}

// A stage change or stream start wakes a paused clock. Byte progress
// can only postpone a stream's deadline, so it needs no notification.
func (r *RuntimeState) watchLifecycleStall(ctx context.Context, sessionID string, kind lifecycleKind, progressChanged *async.Notify) (string, bool) {
	for {
		switch progress := r.cancelStalledLifecycle(sessionID, kind, lifecycleStallBound).(type) {
		case lifecycleStallProgressRunning:
			if progress.value != nil {
				if !sleepUnlessDone(ctx, time.Until(*progress.value)) {
					return "", false
				}
			} else if err := progressChanged.Notified(ctx); err != nil {
				return "", false
			}
		case lifecycleStallProgressStalled:
			if progress.phase != stalledLifecycleCancelled {
				return "", false
			}
			var detail string
			switch {
			case progress.stream != nil && kind == lifecycleKindUnpark:
				detail = fmt.Sprintf("%s made no progress for %d minutes", *progress.stream, uint64(lifecycleStallBound/time.Second)/60)
			case progress.stream != nil:
				detail = fmt.Sprintf("%s moved no bytes for %d s", *progress.stream, uint64(progress.idle/time.Second))
			default:
				stage := "between stages"
				if len(progress.stages) > 0 {
					stage = strings.Join(progress.stages, " + ")
				}
				detail = fmt.Sprintf("no stage started or finished for %d s (stalled in: %s)", uint64(progress.idle/time.Second), stage)
			}
			return fmt.Sprintf("%s stalled for %s: %s", kind.label(), sessionID, detail), true
		default:
			return "", false
		}
	}
}

// Decide and cancel a stall under the same owner lock that records
// provisioning stages and bytes written. An active stream owns the
// clock, even if another stage is waiting for a slot.
func (r *RuntimeState) cancelStalledLifecycle(sessionID string, kind lifecycleKind, bound time.Duration) lifecycleStallProgress {
	var cancelCause string
	switch kind {
	case lifecycleKindCreate:
		cancelCause = "create stalled"
	case lifecycleKindUnpark:
		cancelCause = "unpark stream stalled"
	default:
		return lifecycleStallProgressNotRunning{}
	}
	return withOwner(r, func(owner *runtimeStateOwner) lifecycleStallProgress {
		operation, ok := owner.lifecycle[sessionID]
		if !ok || operation.kind != kind || !operation.isRunning() {
			return lifecycleStallProgressNotRunning{}
		}
		progress := &operation.progress
		var since time.Time
		var stream *string
		// The earliest stream wins; equal bytes times keep the lowest stream id.
		var oldest *activeStream
		for _, id := range slices.Sorted(maps.Keys(progress.streams)) {
			candidate := progress.streams[id]
			if oldest == nil || candidate.lastByte.Before(oldest.lastByte) {
				held := candidate
				oldest = &held
			}
		}
		if oldest != nil {
			since = oldest.lastByte
			purpose := oldest.purpose
			stream = &purpose
		} else {
			// Unpark already bounds its other work. Before stdin starts,
			// including while queued for SSH, there is no stream to cancel.
			if kind == lifecycleKindUnpark {
				return lifecycleStallProgressRunning{}
			}
			for stage := range operation.activeStages {
				if stage.PausesStallClock() {
					return lifecycleStallProgressRunning{}
				}
			}
			since = progress.lastStageChange
		}
		idle := time.Since(since)
		if idle < bound {
			next := since.Add(bound)
			return lifecycleStallProgressRunning{value: &next}
		}
		stages := operation.stageLabels()
		var phase stalledLifecycle
		if operation.requestCancelWith(sessionID, cancelCause, func(control *LifecycleControl) bool { return control.RequestCancelForFailure(cancelCause) }) {
			phase = stalledLifecycleCancelled
		} else if _, cancelling := operation.phase.(lifecyclePhaseCancelling); cancelling {
			phase = stalledLifecycleAlreadyCancelling
		} else {
			phase = stalledLifecycleCommitted
		}
		return lifecycleStallProgressStalled{idle: idle, stages: stages, stream: stream, phase: phase}
	})
}

// Record something the daemon did on its own, for every attached surface
// to report once.
func (r *RuntimeState) pushNotice(sessionID string, text string) {
	r.pushSurfaceNotice(sessionID, text, nil)
}

// Command diagnostics can include private paths and stderr.
func (r *RuntimeState) sessionNotices(sessionID string) func(l10n.Message) {
	return func(words l10n.Message) { r.pushNoticeMsg(sessionID, words) }
}

func (r *RuntimeState) cleanupExecutor(sessionID string) *core.ProcessExecutor {
	executor := &core.ProcessExecutor{}
	executor.OnNotice = r.sessionNotices(sessionID)
	return executor
}

// Only safe, deliberately public text may cross the browser boundary.
func (r *RuntimeState) pushPublicNotice(sessionID string, text string) {
	r.pushSurfaceNotice(sessionID, text, &text)
}

// sessionWait reports gate blockers for requests without a lifecycle view.
// Only operation labels from the gate are public.
func (r *RuntimeState) sessionWait(sessionID string) func(l10n.Message) {
	return func(blocker l10n.Message) {
		r.pushPublicNoticef(sessionID, "Waiting for %s", blocker)
	}
}

// pushNoticef is pushNotice for a notice each client's language words: format
// and args are what l10n.F takes.
func (r *RuntimeState) pushNoticef(sessionID string, format l10n.Text, args ...any) {
	words := l10n.Msg(format, args...)
	r.pushSurfaceNoticeWords(sessionID, words, nil)
}

// pushPublicNoticef is pushPublicNotice for a notice each client's language
// words.
func (r *RuntimeState) pushPublicNoticef(sessionID string, format l10n.Text, args ...any) {
	words := l10n.Msg(format, args...)
	r.pushSurfaceNoticeWords(sessionID, words, &words)
}

// pushNoticeMsg is pushNoticef for a message made beforehand, when the code
// chooses between whole sentences.
func (r *RuntimeState) pushNoticeMsg(sessionID string, words l10n.Message) {
	r.pushSurfaceNoticeWords(sessionID, words, nil)
}

// joinNotices is several whole notices as one, separated by a space, for a
// surface that shows a single notice. Each keeps its own words, so a reader
// sees every sentence in its language.
func joinNotices(notices []l10n.Message) l10n.Message {
	joined := notices[0]
	for _, notice := range notices[1:] {
		joined = l10n.Msg("%s %s", joined, notice)
	}
	return joined
}

// warnAtStartup records a warning startup found before clients could attach.
// Every snapshot of this daemon carries it, and each surface reports it once
// (wiretypes.RuntimeNoticeCursor.TakeStartupDiagnostics). It never reaches
// the browser: like an ordinary notice it can name private paths.
func (r *RuntimeState) warnAtStartup(words l10n.Message) {
	r.startupDiagnostics.With(func(diagnostics *[]l10n.Message) { *diagnostics = append(*diagnostics, words) })
	r.publishRevision()
}

// pushNoticeWithPublicTextf pushes a notice that belongs to no session, in
// the words each client's language gives it: words is the notice and public
// the text a browser may see in its place.
func (r *RuntimeState) pushNoticeWithPublicTextf(words l10n.Message, public l10n.Message) {
	r.pushSurfaceNoticeWords("", words, &public)
}

func (r *RuntimeState) pushSurfaceNotice(sessionID string, text string, publicText *string) {
	r.recordSurfaceNotice(surfaceNotice{notice: wiretypes.RuntimeNotice{SessionID: sessionID, Text: text}, publicText: publicText})
}

// pushSurfaceNoticeWords is pushSurfaceNotice for a notice made in pieces;
// public, when set, is the words a browser may see.
func (r *RuntimeState) pushSurfaceNoticeWords(sessionID string, words l10n.Message, public *l10n.Message) {
	entry := wordedNotice(sessionID, words)
	if public != nil {
		text := public.English()
		entry.publicText = &text
		entry.publicWords = public
	}
	r.recordSurfaceNotice(entry)
}

func wordedNotice(sessionID string, words l10n.Message) surfaceNotice {
	return surfaceNotice{notice: wiretypes.RuntimeNotice{SessionID: sessionID, Text: words.English(), Words: &words}}
}

// pushCreationNoticeMsg is pushNoticeMsg for the one notice that reports
// what a session's creation changed; the feed lists its id in
// RuntimeMetadata.CreationNoticeIDs so a launch can show it again.
func (r *RuntimeState) pushCreationNoticeMsg(sessionID string, words l10n.Message) {
	entry := wordedNotice(sessionID, words)
	entry.creation = true
	r.recordSurfaceNotice(entry)
}

func (r *RuntimeState) recordSurfaceNotice(entry surfaceNotice) {
	notices := r.notices.Lock()
	entry.notice.ID = r.nextNoticeID.Add(1) - 1
	*notices = append(*notices, entry)
	if excess := len(*notices) - pushSurfaceNoticeRetainedNotices; excess > 0 {
		*notices = slices.Delete(*notices, 0, excess)
	}
	r.notices.Unlock()
	r.publishRevision()
}

// Nested in `push_surface_notice` in Rust.
const pushSurfaceNoticeRetainedNotices int = 32

// Connect the quota poller's wake-up channel. The poller is the daemon's
// only prober; a surface that wants a fresh reading asks the daemon, and
// this is how the ask reaches the poller.
func (r *RuntimeState) attachQuotaRefresh(refresh *async.Unbounded[quotaRefreshIntent]) {
	board := r.quota.Lock()
	defer r.quota.Unlock()
	board.refresh = refresh
}

// The sentence for each poller that is not running, written once for every
// surface that asks it for a refresh or a reading (#3040). The dashboard's
// setup operations answer with serviceStopped, the web viewer's actions with
// server.ActionOutcomeUnavailable: both a 503, worded in the reader's
// language.
var (
	quotaServiceStopped    = l10n.Msg("the daemon's quota service is not running")
	capacityServiceStopped = l10n.Msg("the daemon's capacity service is not running")
)

// serviceStopped is the failure for a request that needs the poller words
// names, which is not running.
func serviceStopped(words l10n.Message) error {
	return server.NewApiFailureMsg(http.StatusServiceUnavailable, words)
}

// Ask the quota poller to probe now. The owner coalesces queued intents.
// A request that carries the ID of one already taken in is a repeat: the
// client could not tell that it arrived. It is dropped here, under the same
// lock that admits it, so the daemon is the one place that decides. The
// answer is the receipt of the first admission: this daemon's identity as
// the runtime feed names it, and the cycles it had finished then, which the
// client needs to know when the refresh is done. A request without an ID
// gets none.
func (r *RuntimeState) requestQuotaRefresh(requestID string) (*client.QuotaRefreshReceipt, error) {
	board := r.quota.Lock()
	defer r.quota.Unlock()
	if board.refresh == nil {
		return nil, serviceStopped(quotaServiceStopped)
	}
	if receipt, taken := board.refreshReceipts[requestID]; requestID != "" && taken {
		return &receipt, nil
	}
	if err := board.refresh.Send(quotaRefreshIntentForce{}); err != nil {
		return nil, serviceStopped(quotaServiceStopped)
	}
	if requestID == "" {
		return nil, nil
	}
	// Only a request that was taken in is remembered, so a refused one can be
	// repeated.
	receipt := client.QuotaRefreshReceipt{Incarnation: r.activity.incarnation, Cycles: board.snapshot.Get().Cycles}
	if board.refreshReceipts == nil {
		board.refreshReceipts = map[string]client.QuotaRefreshReceipt{}
	}
	board.refreshReceipts[requestID] = receipt
	return &receipt, nil
}

// Ask the quota poller to probe these profiles once, even disabled ones.
// A forced probe answers now, off the profile's schedule, even with a
// fresh report. A profile already probed under requestID is left out, as in
// requestQuotaRefresh.
func (r *RuntimeState) probeQuotaProfiles(profileIDs []string, forced bool, requestID string) error {
	board := r.quota.Lock()
	defer r.quota.Unlock()
	if board.refresh == nil {
		return serviceStopped(quotaServiceStopped)
	}
	if requestID != "" {
		profileIDs = slices.DeleteFunc(profileIDs, func(id string) bool {
			_, taken := board.probesTaken[quotaProbeKey{profileID: id, requestID: requestID}]
			return taken
		})
		if len(profileIDs) == 0 {
			return nil
		}
	}
	if err := board.refresh.Send(quotaRefreshIntentProbeProfiles{profileIDs: profileIDs, forced: forced}); err != nil {
		return serviceStopped(quotaServiceStopped)
	}
	if requestID != "" {
		if board.probesTaken == nil {
			board.probesTaken = map[quotaProbeKey]struct{}{}
		}
		for _, id := range profileIDs {
			board.probesTaken[quotaProbeKey{profileID: id, requestID: requestID}] = struct{}{}
		}
	}
	return nil
}

// Replace what the daemon says about quota alongside the active
// `(cache_identity, refreshed_at_epoch_seconds)` stamp of each surfaced
// report, and attach only projections computed from those exact readings.
func (r *RuntimeState) publishQuotasWithStamps(snapshot wiretypes.QuotaSnapshot, reportStamps map[string]struct {
	V0 string
	V1 uint64
}) {
	changed := func() bool {
		board := r.quota.Lock()
		defer r.quota.Unlock()
		board.reportStamps = reportStamps
		snapshot.QuotaProjections = r.quotaTelemetry.ProjectionsMatching(projectionStamps(board.reportStamps))
		snapshot.ReserveSolverError = r.quotaTelemetry.ReserveSolverError()
		snapshot.PreferredProfiles = r.quotaTelemetry.PreferredProfiles()
		if quotaSnapshotsEqual(board.snapshot.Get(), &snapshot) {
			return false
		}
		board.snapshot = core.NewSharedSnapshot(snapshot)
		return true
	}()
	if changed {
		r.publishRevision()
	}
}

func (r *RuntimeState) publishQuotaProjections() {
	changed := func() bool {
		board := r.quota.Lock()
		defer r.quota.Unlock()
		projections := r.quotaTelemetry.ProjectionsMatching(projectionStamps(board.reportStamps))
		reserveSolverError := r.quotaTelemetry.ReserveSolverError()
		preferredProfiles := r.quotaTelemetry.PreferredProfiles()
		current := board.snapshot.Get()
		if slices.EqualFunc(current.QuotaProjections, projections, func(a, b core.ProfileQuotaProjection) bool { return reflect.DeepEqual(a, b) }) &&
			(current.ReserveSolverError == nil) == (reserveSolverError == nil) &&
			(reserveSolverError == nil || *current.ReserveSolverError == *reserveSolverError) &&
			maps.Equal(current.PreferredProfiles, preferredProfiles) {
			return false
		}
		snapshot := *current
		snapshot.QuotaProjections = projections
		snapshot.ReserveSolverError = reserveSolverError
		snapshot.PreferredProfiles = preferredProfiles
		board.snapshot = core.NewSharedSnapshot(snapshot)
		return true
	}()
	if changed {
		r.publishRevision()
	}
}

func (r *RuntimeState) publishedQuotaProjections() []core.ProfileQuotaProjection {
	board := r.quota.Lock()
	defer r.quota.Unlock()
	return slices.Clone(board.snapshot.Get().QuotaProjections)
}

func (r *RuntimeState) reserveMoveDestination(sessionID string, operationID string) string {
	return withOwner(r, func(owner *runtimeStateOwner) string {
		active, ok := owner.lifecycle[sessionID]
		if !ok || active.operationID != operationID || active.kind != lifecycleKindMove {
			return ""
		}
		switch active.phase.(type) {
		case lifecyclePhaseExecuting:
			active.phase = lifecyclePhaseMovingDestination{}
		case lifecyclePhaseCancelling:
			active.phase = lifecyclePhaseCancellingMoveDestination{}
		default:
			return ""
		}
		r.publishRevision()
		return owner.containerReservations[sessionID].placement.MachineFingerprint
	})
}

func (r *RuntimeState) setLifecycleNotice(sessionID string, operationID string, notice l10n.Message) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok && active.operationID == operationID && active.isRunning() {
			active.notice = &notice
			r.publishRevision()
		}
		return struct{}{}
	})
}

func (r *RuntimeState) interruptOperation(sessionID string, operationID string) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok && active.operationID == operationID && active.interruptForShutdown() {
			r.publishRevision()
		}
		return struct{}{}
	})
}
