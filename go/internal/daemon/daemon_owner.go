// Port of mj-daemon/src/daemon/owner.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// withOwner runs read with the owner locked and unlocks it on every exit path.
// It is the way to use the owner: the lock is held only for the closure, so
// no caller can keep it across a wait, and the committed store state is
// brought in under the same lock (see [`RuntimeState.owner`]).
func withOwner[T any](r *RuntimeState, read func(*runtimeStateOwner) T) T {
	owner := r.owner()
	defer r.ownerField.Unlock()
	return read(owner)
}

// withOwner2 is withOwner for a read that answers a value and whether there is
// one.
func withOwner2[A, B any](r *RuntimeState, read func(*runtimeStateOwner) (A, B)) (A, B) {
	owner := r.owner()
	defer r.ownerField.Unlock()
	return read(owner)
}

// arcIdentity is a value whose pointer is its identity, as an `Arc<()>` is in
// Rust (`Arc::ptr_eq`). It has a byte so that two of them never share an
// address, which Go allows for zero-sized values.
type arcIdentity struct{ _ byte }

// sharedValuesEqual is `Option<&T> == Option<&T>` for the shared records of a
// snapshot map: absent equals absent, a record equals itself, and two records
// are compared by value.
func sharedValuesEqual[T any](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a == b || reflect.DeepEqual(a, b)
}

// deepEqualValues compares two records by value, for the map diffs.
func deepEqualValues[T any](a, b *T) bool { return reflect.DeepEqual(a, b) }

// snapshotMapUnchanged is `before.changes(after).next().is_none()`.
func snapshotMapUnchanged[V any](before, after core.SnapshotMap[string, V]) bool {
	for range before.Changes(after, deepEqualValues[V]) {
		return false
	}
	return true
}

// runtimeMaterializedEqual is Rust's derived equality of the in-process
// projection. Empty and absent lists are the same list there.
func runtimeMaterializedEqual(a, b *wiretypes.RuntimeMaterializedSession) bool {
	return reflect.DeepEqual(a.Execution, b.Execution) &&
		(a.LastActivityAtMs == nil) == (b.LastActivityAtMs == nil) &&
		(a.LastActivityAtMs == nil || *a.LastActivityAtMs == *b.LastActivityAtMs) &&
		wiretypes.QuotaOptionalEqual(a.LastMessageAtMs, b.LastMessageAtMs) &&
		slices.EqualFunc(a.QueuedPrompts, b.QueuedPrompts, func(x, y core.QueuedPrompt) bool { return reflect.DeepEqual(x, y) }) &&
		slices.EqualFunc(a.PendingElicitations, b.PendingElicitations, func(x, y core.ElicitationRequest) bool { return reflect.DeepEqual(x, y) })
}

type pollableWorkerInputs struct {
	ids     []string
	config  core.Config
	records core.StateState
	moves   core.SnapshotMap[string, core.MoveOperation]
}

// closingSnapshot is Rust's `ClosingSnapshot`.
type closingSnapshot struct {
	effective map[string]core.CloseKind
	gate      map[string]core.CloseKind
}

// equal is Rust's derived `PartialEq`; an absent and an empty map are equal.
func (s closingSnapshot) equal(other closingSnapshot) bool {
	return maps.Equal(s.effective, other.effective) && maps.Equal(s.gate, other.gate)
}

type workerInputsPublication struct {
	records core.StateState
	moves   core.SnapshotMap[string, core.MoveOperation]
	inputs  *pollableWorkerInputs
}

// An in-place Move that has captured a relay store id for its dispatch hold
// (and may have staged destination profile files on disk) without completing
// `RestartHarnessInPlace` leaves disk potentially ahead of `session.last_profile`.
// Fence credential sync until the Move either completes the restart or
// confirms source files intact and clears the store fence.
func moveFencesInPlaceCredentials(op *core.MoveOperation) bool {
	return op.InPlace && op.InPlaceState.IsFenced() && !op.InPlaceState.HandoffComplete()
}

func (p *pollableWorkerInputs) sessionIsCurrent(owner *runtimeStateOwner, sessionID string) bool {
	// Credentials use the session's route and its ancestor chain. Unrelated
	// record changes must not invalidate a session already admitted to sync.
	facts := p.sessionFacts(owner, sessionID)
	return core.DeliverySessionAdmission(&facts).IsAdmitted()
}

// What the daemon knows of the session, read once from its committed state.
// `target_admission` decides from these facts alone.
func (p *pollableWorkerInputs) sessionFacts(owner *runtimeStateOwner, sessionID string) core.TargetFacts {
	facts := core.TargetFactsCurrent()
	_, facts.Listed = slices.BinarySearch(p.ids, sessionID)
	facts.WorkerOwned = owner.workerIsOwned(sessionID)
	_, facts.Closing = owner.inProgressCloseKind(sessionID)
	move := p.moves.GetShared(sessionID)
	var committedMove *core.MoveOperation
	if committed := owner.committed(); committed != nil {
		committedMove = committed.Moves.GetShared(sessionID)
	}
	facts.MoveChanged = !sharedValuesEqual(move, committedMove)
	facts.MoveFenced = move != nil && moveFencesInPlaceCredentials(move)
	facts.RecordsChanged = !p.recordsAreCurrent(owner, sessionID)
	return facts
}

// The session's environment owner, its record and its ancestors' records and
// configuration are the ones the targets were published from.
func (p *pollableWorkerInputs) recordsAreCurrent(owner *runtimeStateOwner, sessionID string) bool {
	state := &owner.controllerField.State
	environmentOwner, hasEnvironmentOwner := p.records.EnvironmentOwnerID(sessionID)
	currentOwner, hasCurrentOwner := state.EnvironmentOwnerID(sessionID)
	if hasEnvironmentOwner != hasCurrentOwner || environmentOwner != currentOwner {
		return false
	}
	if hasEnvironmentOwner && !sharedValuesEqual(p.records.Sessions.GetShared(environmentOwner), state.Sessions.GetShared(environmentOwner)) {
		return false
	}
	id := sessionID
	visited := map[string]struct{}{}
	for {
		if _, seen := visited[id]; seen {
			break
		}
		visited[id] = struct{}{}
		record := p.records.Sessions.GetShared(id)
		if record == nil {
			return false
		}
		if !sharedValuesEqual(state.Sessions.GetShared(id), record) || !p.sessionConfigIsCurrent(record, &owner.controllerField.Config) {
			return false
		}
		relation := p.records.Subagents.GetShared(id)
		if !sharedValuesEqual(relation, state.Subagents.GetShared(id)) {
			return false
		}
		if relation == nil {
			return true
		}
		id = relation.ParentSessionID
	}
	return false
}

func (p *pollableWorkerInputs) sessionConfigIsCurrent(record *core.SessionRecord, config *core.Config) bool {
	if reflect.DeepEqual(p.config, *config) {
		return true
	}
	before, hadBefore := p.config.Profiles[record.LastProfile]
	after, hasAfter := config.Profiles[record.LastProfile]
	if hadBefore != hasAfter || !reflect.DeepEqual(before, after) {
		return false
	}
	if !reflect.DeepEqual(p.config.Github, config.Github) {
		return false
	}
	beforeIssue, hadIssue := p.records.ConfigurationIssue(record, &p.config)
	afterIssue, hasIssue := p.records.ConfigurationIssue(record, config)
	if hadIssue != hasIssue || beforeIssue != afterIssue {
		return false
	}
	beforeSettings, beforeErr := record.TargetRuntimeSettings(&p.config)
	afterSettings, afterErr := record.TargetRuntimeSettings(config)
	switch {
	case beforeErr == nil && afterErr == nil:
		return reflect.DeepEqual(beforeSettings, afterSettings)
	case beforeErr != nil && afterErr != nil:
		return true
	default:
		return false
	}
}

func (p *pollableWorkerInputs) stagedCredentialsWithCache(wakes *sessionruntime.CredentialWakes, cancellation context.Context, reprobeNonOwned bool) sessionruntime.StagedCredentialSessions {
	ctrl := p.controller()
	var staged sessionruntime.StagedCredentialSessions
	if wakes != nil {
		staged = controller.StagedCredentialSessionsWithCache(&ctrl, wakes, cancellation, reprobeNonOwned)
	} else {
		staged = controller.StagedCredentialSessions(&ctrl)
	}
	// Ancestors describe command routing, while the owner authorizes IDs.
	maps.DeleteFunc(staged, func(id string, _ workerlaunch.StagedProfileOwnership) bool {
		if _, found := slices.BinarySearch(p.ids, id); !found {
			return true
		}
		move := p.moves.GetShared(id)
		return move != nil && moveFencesInPlaceCredentials(move)
	})
	return staged
}

func (p *pollableWorkerInputs) prepareCredentials(schemes map[string]bool, staged sessionruntime.StagedCredentialSessions) []core.CredentialSyncTarget {
	ctrl := p.controller()
	return controller.CredentialSyncTargetsFromSources(&ctrl, schemes, staged)
}

func (p *pollableWorkerInputs) controller() controller.Controller {
	return controller.Controller{Config: p.config, State: p.records}
}

// preparedWorkerTargets is what pollableWorkerInputs.prepare built.
// storeFailed: a target lacks its recovery plan only because this daemon's
// store failed, so the same inputs have to be prepared again.
type preparedWorkerTargets struct {
	targets     []sessiontypes.RelaySessionTarget
	storeFailed bool
}

func (p *pollableWorkerInputs) prepare() preparedWorkerTargets {
	resolver := core.NewCodexProviderResolver()
	ctrl := p.controller()
	var prepared preparedWorkerTargets
	for _, id := range p.ids {
		session := ctrl.State.Sessions.Index(id)
		var move *core.MoveOperation
		if operation := p.moves.GetShared(id); operation != nil {
			copied := *operation
			move = &copied
		}
		target, ok, storeFailed := workerPollTargetWithResolver(&ctrl, session, async.Result[*core.MoveOperation]{Value: move}, resolver)
		if ok {
			prepared.targets = append(prepared.targets, target)
		}
		prepared.storeFailed = prepared.storeFailed || storeFailed
	}
	return prepared
}

// Records, control ownership and eligibility change under one lock. External
// work receives copied inputs and reports its result back to this owner.
type runtimeStateOwner struct {
	deadConfiguredEc2Operations map[string]deadEc2OperationInfo
	preSwapAdmissions           map[string]int
	controllerField             controller.Controller
	messageNamesRevision        uint64
	roleSync                    *async.Unbounded[roleSyncRequest]
	// The snapshot last handed to the persistence task. `None` after a write
	// failed, so the next install retries the transition it swallowed.
	lastRoleSnapshot *core.RoleAssignmentSnapshot
	configSnapshot   core.SharedSnapshot[core.Config]
	configKeys       map[string]string
	lifecycle        map[string]*activeLifecycle
	lifecycleIntents map[string][]*lifecycleTicket
	// Sessions with input being routed to them, by count: a park refuses
	// while one is held (HoldSessionInput).
	inputRouting map[string]int
	// Containers that running resumes, Moves and launch retries were admitted
	// to create, by session. They live beside the session records so that one
	// view has both: a lifecycle saves its last record before it releases its
	// reservation, so a view without the reservation has that record.
	containerReservations map[string]containerCapacityReservation
	sessionGate           *core.RecoveryGate
	indexes               recordIndexes
	sessions              core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	// Actors publish tails here. Parked roots retain theirs and load
	// it from the materialized projection on demand after a restart.
	transcripts core.SnapshotMap[string, wiretypes.SessionTail]
	// Sessions the session manager is told to run a relay actor for. Only
	// these hold a live view: a retired actor publishes no final view.
	relaySessions      map[string]struct{}
	backgroundPolicies map[string]backgroundPolicyState
	pendingDiscards    members
	// startupCleanups holds the retry of each session awaiting startup cleanup.
	startupCleanups map[string]*cleanupRetry
	// moveCleanups holds the retry of each session awaiting EC2 Move
	// destination cleanup.
	moveCleanups     map[string]*cleanupRetry
	completed        []completedLifecycle
	store            storeState
	credentialInputs *struct {
		V0 *pollableWorkerInputs
		V1 closingSnapshot
	}
	workerInputs *workerInputsPublication
	// Told when a reviewer child's session ends, so an open review does not
	// wait forever for a report the child can no longer give.
	reviewerEnded reviewerEnded
	// Wakes the quota telemetry task when `[subagents.*]` or `[review]`
	// changes, so refresh-time role protection follows an edited config
	// within seconds instead of the 10-minute poll.
	quotaReserveRefresh *async.Notify
	// machineGained is signalled when an installed configuration has a
	// machine the one it replaced did not (installConfig); the availability
	// runner then asks what it runs.
	machineGained     *async.Notify
	ec2ImdsReconcile  *async.Notify
	keepS3CleanupWake *async.Notify
}

type roleSyncRequest struct {
	snapshot     core.RoleAssignmentSnapshot
	observedAtMs int64
	// Answers `Ok(())` once the snapshot is persisted, or the write's failure.
	ack *async.OneshotSender[async.Result[struct{}]]
	// Held from the queue until SQLite answers, so a daemon handoff waits for
	// every accepted role-change write. Absent once the handoff has closed
	// admission; the shutdown epilogue still drains the queue.
	admission *core.UpgradeWork
}

// Receives a reviewer child's session id and why its session ended.
type reviewerEnded = func(child string, reason l10n.Message)

// Why a reviewer child's session just ended, when this change is the one
// that ended it: it left a live state for a terminal one, or its record was
// removed (a destroy). Any other change, and any other session, is `None`.
func reviewerChildEnd(before *core.StateState, id string, after *core.SessionRecord) (l10n.Message, bool) {
	prior := before.Sessions.GetShared(id)
	if prior == nil {
		return l10n.Message{}, false
	}
	relation := before.Subagents.GetShared(id)
	if relation == nil || relation.Kind != core.SubagentKindReviewer || sessionruntime.SessionHasEnded(prior.State) {
		return l10n.Message{}, false
	}
	if after == nil {
		return l10n.Msg("the reviewer's session was destroyed"), true
	}
	if sessionruntime.SessionHasEnded(after.State) {
		if after.LastError != nil {
			return l10n.Msg("the reviewer's session ended (%s): %s", after.State.EndWords(), *after.LastError), true
		}
		return l10n.Msg("the reviewer's session ended (%s)", after.State.EndWords()), true
	}
	return l10n.Message{}, false
}

//sumtype:decl
type storeState interface{ isStoreState() }

type storeStateBootstrap struct{}

type storeStateCurrent struct {
	value *store.CommittedState
}

type storeStateUnavailable struct {
	value string
}

func (storeStateBootstrap) isStoreState()   {}
func (storeStateCurrent) isStoreState()     {}
func (storeStateUnavailable) isStoreState() {}

func (r *runtimeStateOwner) installCredentials(inputs *pollableWorkerInputs, closing closingSnapshot, targetsArg []core.CredentialSyncTarget, publication *async.WatchCell[[]core.CredentialSyncTarget], wake *sessionruntime.CredentialWakes) bool {
	complete := r.pollableWorkerInputs() == inputs && r.closingSessions().equal(closing)
	if !complete && len(targetsArg) == 0 {
		return false
	}
	targetsArg = slices.DeleteFunc(targetsArg, func(target core.CredentialSyncTarget) bool {
		if _, isClosing := closing.effective[target.SessionID]; isClosing {
			return true
		}
		return !complete && !inputs.sessionIsCurrent(r, target.SessionID)
	})
	var revalidated []string
	if r.credentialInputs != nil && r.credentialInputs.V0 != inputs {
		old := r.credentialInputs.V0
		for _, target := range targetsArg {
			if !old.sessionIsCurrent(r, target.SessionID) {
				revalidated = append(revalidated, target.SessionID)
			}
		}
	}
	r.credentialInputs = &struct {
		V0 *pollableWorkerInputs
		V1 closingSnapshot
	}{V0: inputs, V1: closingSnapshot{effective: maps.Clone(closing.effective), gate: maps.Clone(closing.gate)}}
	// The owner lock serializes every writer of the publication, so the
	// comparison and the replacement see the same value.
	if !slices.EqualFunc(publication.Borrow(), targetsArg, func(a, b core.CredentialSyncTarget) bool { return reflect.DeepEqual(a, b) }) {
		publication.SendReplace(targetsArg)
	}
	if wake != nil {
		for _, id := range revalidated {
			wake.Wake(id)
		}
	}
	return complete
}

func (r *runtimeStateOwner) projectedRecords() core.SnapshotMap[string, core.SessionRecord] {
	records := r.controllerField.State.Sessions
	for id, kind := range r.closingSessions().effective {
		if record := records.GetShared(id); record != nil {
			projected := projectedSessionState(record.State, &kind)
			if projected != record.State {
				records.GetMut(id).State = projected
			}
		}
	}
	return records
}

// projectedSessionState is Rust's `projected_session_state`.
func projectedSessionState(state core.SessionState, closeKind *core.CloseKind) core.SessionState {
	if closeKind != nil && (*closeKind == core.CloseKindSuspend || *closeKind == core.CloseKindClose) {
		switch state {
		case core.SessionStateStopped, core.SessionStateDestroying, core.SessionStateDestroyedWithDataLoss, core.SessionStateLost:
			return state
		case core.SessionStateProvisioning, core.SessionStateStartupCleanup, core.SessionStateRunning,
			core.SessionStateDisconnected, core.SessionStateCheckpointing, core.SessionStateParked,
			core.SessionStateClosing, core.SessionStateError:
			return core.SessionStateClosing
		}
		panic(fmt.Sprintf("unclassified session state %v", state))
	}
	return state
}

// inProgressCloseKind is the close intent in progress for the session, from
// its durable record and the gate's in-flight hold.
func (r *runtimeStateOwner) inProgressCloseKind(id string) (core.CloseKind, bool) {
	var state *core.SessionState
	if record := r.controllerField.State.Sessions.GetShared(id); record != nil {
		current := record.State
		state = &current
	}
	var durable *core.CloseKind
	if kind, ok := r.controllerField.State.CloseKinds.Get(id); ok {
		durable = &kind
	}
	var inFlight *core.CloseKind
	if kind, ok := r.sessionGate.CloseKind(id); ok {
		inFlight = &kind
	}
	return core.InProgressCloseKind(state, durable, inFlight)
}

// allowsLiveSubmissionWithClose is Rust's `allows_live_submission_with_close`.
func (r *runtimeStateOwner) allowsLiveSubmissionWithClose(id string, activeClose *core.CloseKind) bool {
	record := r.controllerField.State.Sessions.GetShared(id)
	if record == nil {
		return false
	}
	var durable *core.CloseKind
	if kind, ok := r.controllerField.State.CloseKinds.Get(id); ok {
		durable = &kind
	}
	state := record.State
	_, isSubagent := r.controllerField.State.Subagents.Get(id)
	// resume_with_parent only distinguishes two non-live Stopped outcomes.
	return activeClose == nil &&
		core.RecipientDispositionOf(&state, durable, activeClose, record.Archived, isSubagent, false) == core.RecipientDispositionLive
}

func (r *runtimeStateOwner) allowsLiveSubmission(id string) bool {
	var active *core.CloseKind
	if kind, ok := r.sessionGate.CloseKind(id); ok {
		active = &kind
	}
	return r.allowsLiveSubmissionWithClose(id, active)
}

// closingSessions is Rust's `closing_sessions`.
func (r *runtimeStateOwner) closingSessions() closingSnapshot {
	gate := r.sessionGate.CloseSnapshot()
	effective := map[string]core.CloseKind{}
	consider := func(id string) {
		if kind, ok := r.inProgressCloseKind(id); ok {
			effective[id] = kind
		}
	}
	for id := range r.indexes.closing.Keys() {
		consider(id)
	}
	for id := range gate {
		consider(id)
	}
	return closingSnapshot{effective: effective, gate: gate}
}

func (r *runtimeStateOwner) committed() *store.CommittedState {
	if current, ok := r.store.(storeStateCurrent); ok {
		return current.value
	}
	return nil
}

func (r *runtimeStateOwner) controller() *controller.Controller {
	return &r.controllerField
}

func parkedRoot(record *core.SessionRecord, subagents *core.SnapshotMap[string, core.SubagentMetadata]) bool {
	return record != nil && record.State == core.SessionStateParked && !subagents.ContainsKey(record.ID)
}

// Record the sessions the manager now runs actors for and drop the view
// of every other one. Returns whether the set of published views changed.
func (r *runtimeStateOwner) installRelaySessions(sessions map[string]struct{}) bool {
	changed := false
	for id := range r.relaySessions {
		if _, kept := sessions[id]; kept {
			continue
		}
		if r.retireRelayView(id) {
			changed = true
		}
	}
	// The actor starts with a connecting view. Publish that same state
	// with membership, before its first relay read or idle replacement.
	for id := range sessions {
		if _, kept := r.relaySessions[id]; kept {
			continue
		}
		r.publishView(id, client.ManagedSessionView{})
		changed = true
	}
	r.relaySessions = sessions
	return changed
}

// Parking drops the worker view immediately. The refresher can retire
// the actor later, or skip retirement altogether if input wakes it first.
func (r *runtimeStateOwner) retireRelayView(id string) bool {
	delete(r.backgroundPolicies, id)
	state := &r.controllerField.State
	if !parkedRoot(state.Sessions.GetShared(id), &state.Subagents) {
		r.transcripts.Remove(id)
	}
	view := r.sessions.GetShared(id)
	if view == nil || view.MaterializedOnly {
		return false
	}
	if view.Materialized == nil {
		r.sessions.Remove(id)
	} else {
		r.sessions.Insert(id, materializedOnly(id, *view.Materialized))
	}
	return true
}

// The record and actor membership are observed under the same owner lock.
// A late view must not bring back a worker that has already parked.
func (r *runtimeStateOwner) runsRelayActor(sessionID string) bool {
	_, installed := r.relaySessions[sessionID]
	record := r.controllerField.State.Sessions.GetShared(sessionID)
	return installed && record != nil && record.State != core.SessionStateParked
}

func (r *runtimeStateOwner) seedMaterialized(seed map[string]wiretypes.RuntimeMaterializedSession) {
	for id, materialized := range seed {
		if r.controllerField.State.Sessions.ContainsKey(id) {
			r.sessions.Insert(id, materializedOnly(id, core.NewSharedSnapshot(materialized)))
		}
	}
}

// loadParkedTail fills the same cache the actor published before parking.
// Neither the owner nor the feed lock is held over SQLite. A concurrent
// wake or replacement of the record invalidates the requested version.
func (r *RuntimeState) loadParkedTail(ctx context.Context, record *core.SessionRecord) (*wiretypes.SessionTail, error) {
	id := record.ID
	current := func(owner *runtimeStateOwner) bool {
		state := &owner.controllerField.State
		return !state.Subagents.ContainsKey(id) && sharedValuesEqual(record, state.Sessions.GetShared(id))
	}
	cached, ok := withOwner2(r, func(owner *runtimeStateOwner) (*wiretypes.SessionTail, bool) {
		if !current(owner) {
			return nil, false
		}
		return owner.transcripts.GetShared(id), true
	})
	if !ok || cached != nil {
		return cached, nil
	}
	tail, err := blocking(ctx, func() (wiretypes.SessionTail, error) {
		m, window, err := store.LoadMaterializedProjectionTail(id, store.ProjectionTailItems)
		if err != nil {
			return wiretypes.SessionTail{}, err
		}
		if m == nil {
			// A new session may have parked before its first turn.
			empty := core.MaterializedSessionEmpty(id)
			return wiretypes.SessionTailOf(&empty, &core.ProjectionWindow{}, store.ProjectionTailItems), nil
		}
		return wiretypes.SessionTailOf(m, window, store.ProjectionTailItems), nil
	})
	if err != nil {
		return nil, err
	}
	return withOwner(r, func(owner *runtimeStateOwner) *wiretypes.SessionTail {
		if !current(owner) {
			return nil
		}
		if held := owner.transcripts.GetShared(id); held != nil {
			return held
		}
		owner.transcripts.Insert(id, tail)
		r.publishRevision()
		return &tail
	}), nil
}

// Record the view a relay actor published, and bring the session's
// transcript tail to it. A view without a projection has no tail.
func (r *runtimeStateOwner) publishView(sessionID string, view client.ManagedSessionView) {
	if snapshot := view.Snapshot; snapshot != nil {
		if tail := r.transcripts.GetMut(sessionID); tail != nil {
			tail.Publish(&snapshot.Materialized, &snapshot.Window, store.ProjectionTailItems)
		} else {
			r.transcripts.Insert(sessionID, wiretypes.SessionTailOf(&snapshot.Materialized, &snapshot.Window, store.ProjectionTailItems))
		}
	} else {
		r.transcripts.Remove(sessionID)
	}
	var previous *core.SharedSnapshot[wiretypes.RuntimeMaterializedSession]
	if existing := r.sessions.GetShared(sessionID); existing != nil {
		previous = existing.Materialized
	}
	materialized := previous
	if snapshot := view.Snapshot; snapshot != nil {
		session := &snapshot.Materialized
		next := wiretypes.RuntimeMaterializedSession{
			Execution:           session.Execution,
			LastActivityAtMs:    session.LastActivityAtMs,
			LastMessageAtMs:     session.LastMessageAtMs,
			QueuedPrompts:       QueuedPromptProjection(session),
			PendingElicitations: slices.Clone(session.PendingElicitations),
		}
		if previous != nil && runtimeMaterializedEqual(previous.Get(), &next) {
			materialized = previous
		} else {
			published := core.NewSharedSnapshot(next)
			materialized = &published
		}
	}
	runtime := client.RuntimeSessionViewFromManaged(sessionID, view)
	runtime.Materialized = materialized
	if record := r.controllerField.State.Sessions.GetShared(sessionID); record != nil {
		keys := []string{}
		if enforcement, ok := record.ExecutionEnforcement(&r.controllerField.Config); ok && runtime.Operational != nil {
			keys = enforcement.OwnedConfigKeys(runtime.Operational.Get().ConfigOptions)
			if keys == nil {
				keys = []string{}
			}
		}
		runtime.PolicyConfigKeys = keys
	}
	r.sessions.Insert(sessionID, runtime)
}

func (r *runtimeStateOwner) installConfig(config core.Config) *async.OneshotReceiver[async.Result[struct{}]] {
	snapshot := core.RoleAssignmentSnapshotFromConfig(&config)
	var ack *async.OneshotReceiver[async.Result[struct{}]]
	if r.lastRoleSnapshot == nil || !r.lastRoleSnapshot.Equal(snapshot) {
		persisted := snapshot
		r.lastRoleSnapshot = &persisted
		if r.roleSync != nil {
			sender, receiver := async.NewOneshot[async.Result[struct{}]]()
			request := roleSyncRequest{
				snapshot:     snapshot,
				observedAtMs: core.EpochMillis(),
				ack:          sender,
			}
			if admission, err := core.UpgradeActivity("role assignment sync"); err == nil {
				request.admission = admission
			}
			if err := r.roleSync.Send(request); err != nil {
				slog.Warn("role assignment persistence task stopped")
				// The request was never queued, so its admission is released here.
				request.admission.Release()
				sender.Drop()
				r.lastRoleSnapshot = nil
			} else {
				ack = receiver
			}
		}
	}
	if !reflect.DeepEqual(r.controllerField.Config, config) {
		// Every configuration the daemon takes passes here: a save from a
		// terminal or a browser, `mj`, an edit of the file. A machine is only
		// useful through its runtimes, which the availability check adds, so
		// one it has just gained is asked what it runs now rather than when
		// a picker next opens. The check's own additions are runtimes, not
		// machines, so they do not ask again.
		reconcileImds := !reflect.DeepEqual(r.controllerField.Config.DisabledTargets, config.DisabledTargets) || !reflect.DeepEqual(r.controllerField.Config.Machines, config.Machines) || !reflect.DeepEqual(r.controllerField.Config.Targets, config.Targets)
		if gainsMachine(&r.controllerField.Config, &config) {
			r.machineGained.NotifyOne()
		}
		r.configSnapshot = core.NewSharedSnapshot(config)
		r.configKeys = core.DaemonCapabilityKeys(&config)
		r.controllerField.Config = config
		if reconcileImds {
			r.ec2ImdsReconcile.NotifyOne()
		}
		// Role protection is classified from global config at refresh
		// time; wake the telemetry task so the edit applies now.
		r.quotaReserveRefresh.NotifyOne()
	}
	return ack
}

func (r *runtimeStateOwner) roleSyncBarrier() *async.OneshotReceiver[async.Result[struct{}]] {
	if r.roleSync == nil {
		return nil
	}
	// After a failed write cleared the marker, the barrier retries
	// persistence with the current configuration's snapshot.
	var snapshot core.RoleAssignmentSnapshot
	if r.lastRoleSnapshot != nil {
		snapshot = *r.lastRoleSnapshot
	} else {
		snapshot = core.RoleAssignmentSnapshotFromConfig(&r.controllerField.Config)
	}
	sender, receiver := async.NewOneshot[async.Result[struct{}]]()
	request := roleSyncRequest{snapshot: snapshot, observedAtMs: core.EpochMillis(), ack: sender}
	if admission, err := core.UpgradeActivity("role assignment sync"); err == nil {
		request.admission = admission
	}
	if err := r.roleSync.Send(request); err != nil {
		slog.Warn("role assignment persistence task stopped")
		request.admission.Release()
		sender.Drop()
		return nil
	}
	return receiver
}

// Forget the persisted marker after a failed write so the next install
// retries the transition, unless a newer snapshot already replaced it.
func (r *runtimeStateOwner) invalidateRoleSnapshot(snapshot *core.RoleAssignmentSnapshot) {
	if r.lastRoleSnapshot != nil && r.lastRoleSnapshot.Equal(*snapshot) {
		r.lastRoleSnapshot = nil
	}
}

func (r *runtimeStateOwner) setRoleSync(sender *async.Unbounded[roleSyncRequest]) {
	r.roleSync = sender
}

func (r *runtimeStateOwner) closeRoleSync() {
	// Dropping the only sender ends the persistence task once it has drained
	// what was queued: Close stops further sends and keeps what is queued.
	if r.roleSync != nil {
		r.roleSync.Close()
		r.roleSync = nil
	}
}

func (r *runtimeStateOwner) editSessions(edit func(*core.SnapshotMap[string, core.SessionRecord]) any) any {
	before := r.controllerField.State
	result := edit(&r.controllerField.State.Sessions)
	r.recordsChanged(&before)
	return result
}

// Rust: `RuntimeStateOwner::new`.
func newRuntimeStateOwner(controllerArg controller.Controller, reviewerEnded reviewerEnded) runtimeStateOwner {
	indexes := recordIndexesBootstrap(&controllerArg.State)
	lastRoleSnapshot := core.RoleAssignmentSnapshotFromConfig(&controllerArg.Config)
	return runtimeStateOwner{
		lastRoleSnapshot:      &lastRoleSnapshot,
		roleSync:              nil,
		configSnapshot:        core.NewSharedSnapshot(controllerArg.Config),
		configKeys:            core.DaemonCapabilityKeys(&controllerArg.Config),
		controllerField:       controllerArg,
		lifecycle:             map[string]*activeLifecycle{},
		lifecycleIntents:      map[string][]*lifecycleTicket{},
		containerReservations: map[string]containerCapacityReservation{},
		sessionGate:           core.NewRecoveryGate(),
		indexes:               indexes,
		relaySessions:         map[string]struct{}{},
		backgroundPolicies:    map[string]backgroundPolicyState{},
		startupCleanups:       map[string]*cleanupRetry{},
		moveCleanups:          map[string]*cleanupRetry{},
		store:                 storeStateBootstrap{},
		reviewerEnded:         reviewerEnded,
		quotaReserveRefresh:   async.NewNotify(),
		machineGained:         async.NewNotify(),
		ec2ImdsReconcile:      async.NewNotify(),
		keepS3CleanupWake:     async.NewNotify(),
	}
}

func (r *runtimeStateOwner) installController(controllerArg controller.Controller) *async.OneshotReceiver[async.Result[struct{}]] {
	if _, bootstrap := r.store.(storeStateBootstrap); !bootstrap {
		return r.installConfig(controllerArg.Config)
	}
	before := r.controllerField.State
	ack := r.installConfig(controllerArg.Config)
	r.controllerField = controllerArg
	r.recordsChanged(&before)
	return ack
}

func (r *runtimeStateOwner) observeCommitted(committed *store.CommittedState) {
	if current := r.committed(); current != nil && current.Sequence == committed.Sequence {
		return
	}
	before := r.controllerField.State
	r.controllerField.State = committed.State
	r.recordsChanged(&before)
	r.store = storeStateCurrent{value: committed}
}

func (r *runtimeStateOwner) recordsChanged(before *core.StateState) {
	// One-shot browser reads can share a render across transcript ticks,
	// but only while recipient resolution has the same inputs.
	state := &r.controllerField.State
	if chat.SessionNameInputsChanged(before, state) || !before.Sessions.Equal(state.Sessions, sameMessageName) {
		r.messageNamesRevision++
	}
	r.indexes.apply(before, state)
	for id, record := range before.Sessions.Changes(state.Sessions, deepEqualValues[core.SessionRecord]) {
		// The one place every committed session-record change passes, so
		// it is the one place a reviewer child's end is seen.
		if reason, ended := reviewerChildEnd(before, id, record); ended {
			r.reviewerEnded(id, reason)
		}
		if record != nil && record.State == core.SessionStateParked {
			r.retireRelayView(id)
		} else if record != nil && !record.State.IsActive() && !r.runsRelayActor(id) {
			r.transcripts.Remove(id)
		}
		if record == nil {
			// A lost parent was kept while it had children. Reconsider it
			// once, when the last one disappears, whatever removed it.
			if child := before.Subagents.GetShared(id); child != nil {
				r.queueLeafDiscard(child.ParentSessionID)
			}
			r.sessions.Remove(id)
			r.transcripts.Remove(id)
			delete(r.backgroundPolicies, id)
		}
	}
}

// Physical loss and last-child deletion can arrive together. Schedule
// just one discard for this tombstone on the next background tick.
func (r *runtimeStateOwner) queueLeafDiscard(id string) {
	if !r.indexes.children.ContainsKey(id) && isTombstone(r.controllerField.State.Sessions.GetShared(id)) {
		r.pendingDiscards.Insert(id, struct{}{})
	}
}

func (r *runtimeStateOwner) ensureAvailable() error {
	if unavailable, ok := r.store.(storeStateUnavailable); ok {
		return errors.New(unavailable.value)
	}
	return nil
}

// Receipt observation outlives the session slot used for admission and replay.
// Keep just the result watch and the kind needed to report a failure.
type completedLifecycle struct {
	receipt client.LifecycleReceipt
	kind    lifecycleKind
	result  lifecycleWatch
}

const completeLifecycleRetainedOutcomes = 256

func (r *runtimeStateOwner) completeLifecycle(sessionID string, operationID string, result lifecycleResult) {
	active, ok := r.lifecycle[sessionID]
	if !ok {
		return
	}
	if active.operationID != operationID || !active.isRunning() {
		return
	}
	active.phase = lifecyclePhaseCompleted{value: result}
	if active.closeHold != nil {
		active.closeHold.Release()
		active.closeHold = nil
	}
	if active.moveGuard != nil {
		active.moveGuard.Close()
		active.moveGuard = nil
	}
	// Even a still-visible stop can be replaced by its deferred cleanup.
	r.retainLifecycleResult(client.LifecycleReceipt{SessionID: sessionID, OperationID: operationID}, active.kind, active.result)
}

func (r *runtimeStateOwner) retainLifecycleResult(receipt client.LifecycleReceipt, kind lifecycleKind, result lifecycleWatch) {
	r.completed = append(r.completed, completedLifecycle{receipt: receipt, kind: kind, result: result})
	if len(r.completed) > completeLifecycleRetainedOutcomes {
		oldest := r.completed[0].receipt
		r.completed[0] = completedLifecycle{}
		r.completed = r.completed[1:]
		if retained := r.lifecycle[oldest.SessionID]; retained != nil && retained.operationID == oldest.OperationID && !retained.isVisible() {
			delete(r.lifecycle, oldest.SessionID)
		}
	}
}

func (r *runtimeStateOwner) workerIsOwned(sessionID string) bool {
	active, ok := r.lifecycle[sessionID]
	if !ok || !active.isRunning() {
		return false
	}
	switch active.phase.(type) {
	case lifecyclePhaseMovingDestination, lifecyclePhaseCancellingMoveDestination:
		return true
	default:
	}
	var state *core.SessionState
	if record := r.controllerField.State.Sessions.GetShared(sessionID); record != nil {
		current := record.State
		state = &current
	}
	return lifecycleOwnsWorkerTarget(active.kind, state)
}

func (r *runtimeStateOwner) pollableWorkerIDs() []string {
	var ids []string
	for id := range r.indexes.pollable.Keys() {
		if !r.workerIsOwned(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (r *runtimeStateOwner) pollableWorkerInputs() *pollableWorkerInputs {
	ids := r.pollableWorkerIDs()
	var sourceMoves core.SnapshotMap[string, core.MoveOperation]
	committed := r.committed()
	if committed != nil {
		sourceMoves = committed.Moves
	}
	if publication := r.workerInputs; publication != nil &&
		slices.Equal(publication.inputs.ids, ids) &&
		reflect.DeepEqual(publication.inputs.config, r.controllerField.Config) &&
		snapshotMapUnchanged(publication.records.CloseKinds, r.controllerField.State.CloseKinds) &&
		snapshotMapUnchanged(publication.records.Sessions, r.controllerField.State.Sessions) &&
		snapshotMapUnchanged(publication.records.Subagents, r.controllerField.State.Subagents) &&
		snapshotMapUnchanged(publication.records.EnvironmentOwners, r.controllerField.State.EnvironmentOwners) &&
		snapshotMapUnchanged(publication.moves, sourceMoves) {
		return publication.inputs
	}
	records := core.NewStateState()
	records.CloseKinds = r.controllerField.State.CloseKinds
	moves := core.NewSnapshotMap[string, core.MoveOperation]()
	state := &r.controllerField.State
	for _, id := range ids {
		if committed != nil {
			if operation, ok := committed.Moves.Get(id); ok {
				moves.Insert(id, operation)
			}
		}
		current := id
		for !records.Sessions.ContainsKey(current) {
			record, ok := state.Sessions.Get(current)
			if !ok {
				break
			}
			records.Sessions.Insert(current, record)
			relation, ok := state.Subagents.Get(current)
			if !ok {
				break
			}
			records.Subagents.Insert(current, relation)
			current = relation.ParentSessionID
		}
	}
	recorded := slices.Collect(records.Sessions.Keys())
	for _, id := range recorded {
		records.CopyEnvironmentOf(state, id)
	}
	inputs := &pollableWorkerInputs{ids: ids, config: r.controllerField.Config, records: records, moves: moves}
	r.workerInputs = &workerInputsPublication{records: r.controllerField.State, moves: sourceMoves, inputs: inputs}
	return inputs
}

func (r *RuntimeState) credentialSyncSkips(profileID string, fanout bool, causedBy *string, present func(string) bool) []sessionruntime.CredentialSyncSkip {
	return withOwner(r, func(owner *runtimeStateOwner) []sessionruntime.CredentialSyncSkip {
		ids := map[string]struct{}{}
		if fanout {
			for id := range owner.indexes.pollable.Keys() {
				if record := owner.controllerField.State.Sessions.GetShared(id); record != nil && record.LastProfile == profileID {
					ids[id] = struct{}{}
				}
			}
		}
		if causedBy != nil {
			ids[*causedBy] = struct{}{}
		}
		var skips []sessionruntime.CredentialSyncSkip
		for _, id := range slices.Sorted(maps.Keys(ids)) {
			if present(id) {
				continue
			}
			record := owner.controllerField.State.Sessions.GetShared(id)
			facts := core.TargetFactsCurrent()
			switch {
			case record == nil:
				facts.Record = core.RecordFactsAbsent
			case record.LastProfile != profileID:
				facts.Record = core.RecordFactsOtherProfile
			case record.State == core.SessionStateDisconnected:
				facts.Record = core.RecordFactsDisconnected
			case !sessionruntime.SessionTargetIsPollable(record):
				facts.Record = core.RecordFactsNotPollable
			default:
				facts.Record = core.RecordFactsPresent
			}
			_, facts.Closing = owner.inProgressCloseKind(id)
			facts.WorkerOwned = owner.workerIsOwned(id)
			_, hasProfile := owner.controllerField.Config.Profiles[profileID]
			facts.ProfileMissing = !hasProfile
			// The caller asks about sessions that are not in the published
			// list.
			facts.Published = false
			admission := core.TargetAdmissionOf(&facts)
			if admission.Deferral == nil {
				panic("an unpublished target is never admitted")
			}
			reason := admission.Deferral.Reason()
			skips = append(skips, sessionruntime.CredentialSyncSkip{SessionID: id, Reason: reason})
		}
		return skips
	})
}

func (r *RuntimeState) credentialSessionIDs() core.SnapshotMap[string, core.SessionRecord] {
	return withOwner(r, func(owner *runtimeStateOwner) core.SnapshotMap[string, core.SessionRecord] {
		return owner.controllerField.State.Sessions
	})
}

func (r *RuntimeState) credentialSessionEnded(sessionID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		record := owner.controllerField.State.Sessions.GetShared(sessionID)
		return record == nil || !record.State.HasLiveWorker() ||
			record.State == core.SessionStateDestroying || record.State == core.SessionStateStartupCleanup ||
			record.Target == nil
	})
}

func (r *RuntimeState) credentialProfileSourceIsCurrent(target *core.CredentialSyncTarget) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		profile, ok := owner.controllerField.Config.Profiles[target.ProfileID]
		return ok && profile.Kind == target.Harness && profile.Home == target.ProfileHome
	})
}

func (r *RuntimeState) credentialTargetIsCurrent(target *core.CredentialSyncTarget) (bool, error) {
	type verdict struct {
		current bool
		err     error
	}
	answer := withOwner(r, func(owner *runtimeStateOwner) verdict {
		if err := owner.ensureAvailable(); err != nil {
			return verdict{err: err}
		}
		if owner.credentialInputs == nil {
			return verdict{}
		}
		prepared, closing := owner.credentialInputs.V0, owner.credentialInputs.V1
		facts := prepared.sessionFacts(owner, target.SessionID)
		if _, isClosing := closing.effective[target.SessionID]; isClosing {
			facts.Closing = true
		}
		session := owner.controllerField.State.Sessions.GetShared(target.SessionID)
		facts.OwnershipCurrent = session != nil &&
			r.sessionManager.CredentialWakes.ProfileIsCurrent(session, &owner.controllerField.Config, target.SkipsLoginFileSync)
		published := r.credentialTargets.Borrow()
		facts.Published = slices.ContainsFunc(published, func(candidate core.CredentialSyncTarget) bool {
			return reflect.DeepEqual(candidate, *target)
		})
		return verdict{current: core.TargetAdmissionOf(&facts).IsAdmitted()}
	})
	return answer.current, answer.err
}

func (r *RuntimeState) subagentReportParentIDs() []string {
	return withOwner(r, func(owner *runtimeStateOwner) []string {
		return slices.Collect(owner.indexes.reportParents.Keys())
	})
}

// The parents with a child that is not cleanly stopped whose own session may
// have a worker running. Such a parent holds a queue of messages to its
// children that no store write records, so its reports are reconciled on
// every sweep, not only when a child's stored inputs change.
func (r *RuntimeState) subagentReportLiveParentIDs() []string {
	return withOwner(r, func(owner *runtimeStateOwner) []string {
		var live []string
		for parent := range owner.indexes.reportParents.Keys() {
			if record, found := owner.controller().State.Sessions.Get(parent); found && recordMayBeRunning(record.State) {
				live = append(live, parent)
			}
		}
		return live
	})
}

// A record publication is visible before its writer reply. Refreshing at
// this boundary ensures every decision observes that publication together
// with control ownership, even before the background subscriber wakes up.
//
// The owner is returned locked: the caller must call `r.ownerField.Unlock()`,
// and must not wait while holding it. Prefer [`withOwner`], which unlocks on
// every exit path.
func (r *RuntimeState) owner() *runtimeStateOwner {
	owner := r.ownerField.Lock()
	if r.committed != nil {
		current := r.committed.Borrow()
		if current.Err != "" {
			owner.store = storeStateUnavailable{value: current.Err}
		} else if current.State != nil {
			owner.observeCommitted(current.State)
		}
	}
	return owner
}

// Rust: `CredentialSyncRuntime::pending_retired_logins`.
func (r *RuntimeState) PendingRetiredLogins(sessionID string) ([]core.PendingRetiredLogin, error) {
	return store.PendingRetiredLogins(sessionID)
}

// Rust: `CredentialSyncRuntime::clear_pending_retired_login`.
func (r *RuntimeState) ClearPendingRetiredLogin(sessionID string, operationID string) error {
	return store.ClearPendingRetiredLogin(sessionID, operationID)
}

// Rust: `CredentialSyncRuntime::retired_login_move_active`.
func (r *RuntimeState) RetiredLoginMoveActive(sessionID string, operationID string) (bool, error) {
	return store.RetiredLoginMoveActive(sessionID, operationID)
}

// Rust: `CredentialSyncRuntime::credential_profile`.
func (r *RuntimeState) CredentialProfile(profileID string) (*core.HarnessProfile, bool) {
	var profile *core.HarnessProfile
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if found, ok := owner.controllerField.Config.Profiles[profileID]; ok {
			profile = &found
		}
		return struct{}{}
	})
	return profile, profile != nil
}

// Rust: `CredentialSyncRuntime::credential_targets`.
func (r *RuntimeState) CredentialTargets() *async.WatchCell[[]core.CredentialSyncTarget] {
	return r.credentialTargets
}

// Rust: `CredentialSyncRuntime::credential_session_ids`.
func (r *RuntimeState) CredentialSessionIDs() core.SnapshotMap[string, core.SessionRecord] {
	return r.credentialSessionIDs()
}

// Rust: `CredentialSyncRuntime::credential_session_ended`.
func (r *RuntimeState) CredentialSessionEnded(sessionID string) bool {
	return r.credentialSessionEnded(sessionID)
}

// Rust: `CredentialSyncRuntime::credential_profile_source_is_current`.
func (r *RuntimeState) CredentialProfileSourceIsCurrent(target *core.CredentialSyncTarget) bool {
	return r.credentialProfileSourceIsCurrent(target)
}

// Rust: `CredentialSyncRuntime::credential_target_is_current`.
func (r *RuntimeState) CredentialTargetIsCurrent(target *core.CredentialSyncTarget) (bool, error) {
	return r.credentialTargetIsCurrent(target)
}

// Rust: `CredentialSyncRuntime::credential_sync_skips`.
func (r *RuntimeState) CredentialSyncSkips(profileID string, fanout bool, causedBy *string, present func(string) bool) []sessionruntime.CredentialSyncSkip {
	return r.credentialSyncSkips(profileID, fanout, causedBy, present)
}

func materializedOnly(sessionID string, materialized core.SharedSnapshot[wiretypes.RuntimeMaterializedSession]) wiretypes.RuntimeSessionView {
	view := client.RuntimeSessionViewFromManaged(sessionID, client.ManagedSessionView{})
	view.Materialized = &materialized
	view.MaterializedOnly = true
	return view
}

func loadMaterializedSeed() (map[string]wiretypes.RuntimeMaterializedSession, error) {
	activity, err := store.LoadMaterializedActivity()
	if err != nil {
		return nil, err
	}
	seed := make(map[string]wiretypes.RuntimeMaterializedSession, len(activity))
	for id, entry := range activity {
		seed[id] = wiretypes.RuntimeMaterializedSession{LastActivityAtMs: entry.LastActivityAtMs, LastMessageAtMs: entry.LastMessageAtMs, Execution: entry.Execution}
	}
	queues, err := store.LoadMaterializedQueuedPromptsForStartup()
	if err != nil {
		return nil, err
	}
	for id, queue := range queues {
		entry, ok := seed[id]
		if !ok {
			entry = wiretypes.RuntimeMaterializedSession{Execution: core.MaterializedExecutionStateIdle{}}
		}
		entry.QueuedPrompts = queuedPromptEntries(queue)
		seed[id] = entry
	}
	return seed, nil
}
