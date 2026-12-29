// Port of mj-daemon/src/daemon/verdicts.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sort"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type children = map[string][]struct {
	V0 string
	V1 *core.SubagentKind
}

func isActiveMember(record *core.SessionRecord) bool {
	return !record.Archived
}

func verdictsChildren(runtimeArg *wiretypes.RuntimeProjection) children {
	result := children{}
	for id, child := range runtimeArg.Subagents.All() {
		if record := runtimeArg.Records.GetShared(id); record != nil && isActiveMember(record) {
			kind := child.Kind
			result[child.ParentSessionID] = append(result[child.ParentSessionID], struct {
				V0 string
				V1 *core.SubagentKind
			}{V0: id, V1: &kind})
		}
	}
	for id, child := range runtimeArg.NativeAgents.All() {
		parent := child.Agent.ParentViewID()
		result[parent] = append(result[parent], struct {
			V0 string
			V1 *core.SubagentKind
		}{V0: id})
	}
	return result
}

// activeChildrenIndex keeps ordered child lists without scanning unrelated families.
type activeChildrenIndex struct {
	previous wiretypes.RuntimeProjection
	managed  map[string]map[string]core.SubagentKind
	native   map[string]map[string]struct{}
	lists    children
}

func (idx *activeChildrenIndex) update(next *wiretypes.RuntimeProjection) children {
	if idx.lists == nil {
		idx.managed = map[string]map[string]core.SubagentKind{}
		idx.native = map[string]map[string]struct{}{}
		idx.lists = children{}
	}
	dirty := map[string]struct{}{}
	ids := map[string]struct{}{}
	for id := range idx.previous.Records.Changes(next.Records, deepEqualValues[core.SessionRecord]) {
		ids[id] = struct{}{}
	}
	for id := range idx.previous.Subagents.Changes(next.Subagents, deepEqualValues[core.SubagentMetadata]) {
		ids[id] = struct{}{}
	}
	for id := range ids {
		var oldParent, newParent string
		var oldKind, newKind core.SubagentKind
		var oldActive, newActive bool
		if old := idx.previous.Subagents.GetShared(id); old != nil {
			if prevRecord := idx.previous.Records.GetShared(id); prevRecord != nil && isActiveMember(prevRecord) {
				oldActive, oldParent, oldKind = true, old.ParentSessionID, old.Kind
			}
		}
		if child := next.Subagents.GetShared(id); child != nil {
			if record := next.Records.GetShared(id); record != nil && isActiveMember(record) {
				newActive, newParent, newKind = true, child.ParentSessionID, child.Kind
			}
		}
		if oldActive == newActive && (!oldActive || (oldParent == newParent && oldKind == newKind)) {
			continue
		}
		if oldActive {
			delete(idx.managed[oldParent], id)
			dirty[oldParent] = struct{}{}
		}
		if newActive {
			if idx.managed[newParent] == nil {
				idx.managed[newParent] = map[string]core.SubagentKind{}
			}
			idx.managed[newParent][id] = newKind
			dirty[newParent] = struct{}{}
		}
	}
	for id, child := range idx.previous.NativeAgents.Changes(next.NativeAgents, deepEqualValues[core.NativeAgentSummary]) {
		old := idx.previous.NativeAgents.GetShared(id)
		var oldParent, newParent string
		if old != nil {
			oldParent = old.Agent.ParentViewID()
		}
		if child != nil {
			newParent = child.Agent.ParentViewID()
		}
		if (old != nil) == (child != nil) && oldParent == newParent {
			continue
		}
		if old != nil {
			delete(idx.native[oldParent], id)
			dirty[oldParent] = struct{}{}
		}
		if child != nil {
			if idx.native[newParent] == nil {
				idx.native[newParent] = map[string]struct{}{}
			}
			idx.native[newParent][id] = struct{}{}
			dirty[newParent] = struct{}{}
		}
	}
	for parent := range dirty {
		var list []struct {
			V0 string
			V1 *core.SubagentKind
		}
		for _, id := range slices.Sorted(maps.Keys(idx.managed[parent])) {
			kind := idx.managed[parent][id]
			list = append(list, struct {
				V0 string
				V1 *core.SubagentKind
			}{id, &kind})
		}
		for _, id := range slices.Sorted(maps.Keys(idx.native[parent])) {
			list = append(list, struct {
				V0 string
				V1 *core.SubagentKind
			}{V0: id})
		}
		if len(list) == 0 {
			delete(idx.lists, parent)
			delete(idx.managed, parent)
			delete(idx.native, parent)
		} else {
			idx.lists[parent] = list
		}
	}
	idx.previous = wiretypes.RuntimeProjection{Records: next.Records, Subagents: next.Subagents, NativeAgents: next.NativeAgents}
	return idx.lists
}

// The sub-agents a suspend would stop before they hand back: the unfinished
// members of each branch under `parent`, not the branch roots that hold them.
// A branch root that has handed back is not named for its busy descendants.
func unfinishedSuspendChildren(runtimeArg *wiretypes.RuntimeProjection, parent string) []string {
	unfinishedBranch := func(id string) bool {
		verdict := runtimeArg.Verdicts.GetShared(id)
		return verdict != nil && (verdict.Unfinished || verdict.UnfinishedChildren > 0)
	}
	var borrowed []*core.SessionRecord
	for id, child := range runtimeArg.Subagents.All() {
		if child.ParentSessionID != parent {
			continue
		}
		owner := runtimeArg.EnvironmentOwners.GetShared(id)
		if owner == nil || *owner == id || !unfinishedBranch(id) {
			continue
		}
		record := runtimeArg.Records.GetShared(id)
		if record == nil || record.Archived {
			continue
		}
		borrowed = append(borrowed, record)
	}
	sort.SliceStable(borrowed, func(i, j int) bool {
		left, right := borrowed[i], borrowed[j]
		if left.CreatedAt != right.CreatedAt {
			return left.CreatedAt < right.CreatedAt
		}
		return left.ID < right.ID
	})

	prefix := core.OwnerViewIDPrefix(parent)
	var roots []string
	for _, record := range borrowed {
		roots = append(roots, record.ID)
	}
	for id := range core.SnapshotMapKeysWithPrefix(runtimeArg.NativeAgents, prefix) {
		native := runtimeArg.NativeAgents.GetShared(id)
		if native != nil && native.Agent.ParentSessionID == nil && unfinishedBranch(id) {
			roots = append(roots, id)
		}
	}

	// The verdict's own `unfinished` flag is the sole judge of each member.
	kids := verdictsChildren(runtimeArg)
	seen := map[string]struct{}{}
	named := []string{}
	for _, root := range roots {
		pending := []string{root}
		for len(pending) > 0 {
			id := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if _, visited := seen[id]; visited {
				continue
			}
			seen[id] = struct{}{}
			if verdict := runtimeArg.Verdicts.GetShared(id); verdict != nil && verdict.Unfinished {
				named = append(named, id)
			}
			members := kids[id]
			for i := len(members) - 1; i >= 0; i-- {
				pending = append(pending, members[i].V0)
			}
		}
	}
	return named
}

func interruptTargets(root string, runtimeArg *wiretypes.RuntimeProjection, children children, verdict func(string) (wiretypes.SessionVerdict, bool)) []string {
	pending := []string{root}
	seen := map[string]struct{}{}
	targets := []string{}
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, visited := seen[id]; visited {
			continue
		}
		seen[id] = struct{}{}
		nativeOwnerHeld := false
		if native := runtimeArg.NativeAgents.GetShared(id); native != nil {
			if owner, ok := verdict(native.Agent.OwnerSessionID); ok {
				nativeOwnerHeld = owner.MoveQueueHeld
			}
		}
		// Native children share their owner's worker. Managed descendants
		// have independent workers and are visited even under a held Move.
		if !nativeOwnerHeld {
			if own, ok := verdict(id); ok && own.InterruptMember {
				targets = append(targets, id)
			}
		}
		for _, child := range children[id] {
			pending = append(pending, child.V0)
		}
	}
	return targets
}

func lifecycleTransition(kind wiretypes.RuntimeLifecycleKind) core.SessionTransitionKind {
	switch kind {
	case wiretypes.RuntimeLifecycleKindCreate:
		return core.SessionTransitionKindStarting
	case wiretypes.RuntimeLifecycleKindResume:
		return core.SessionTransitionKindResuming
	case wiretypes.RuntimeLifecycleKindMove:
		return core.SessionTransitionKindMoving
	case wiretypes.RuntimeLifecycleKindSuspend:
		return core.SessionTransitionKindSuspending
	case wiretypes.RuntimeLifecycleKindDestroyStopped, wiretypes.RuntimeLifecycleKindForceDestroy, wiretypes.RuntimeLifecycleKindCleanup:
		return core.SessionTransitionKindDestroying
	case wiretypes.RuntimeLifecycleKindStopSubagent:
		return core.SessionTransitionKindStopping
	}
	panic(fmt.Sprintf("unknown lifecycle kind %q", kind))
}

func transitionKind(record *core.SessionRecord, lifecycle *wiretypes.RuntimeLifecycleKind, moveOp *core.MoveOperation, hold core.RecoveryHold) (core.SessionTransitionKind, bool) {
	if lifecycle != nil {
		return lifecycleTransition(*lifecycle), true
	}
	// Destroy retains the Move for cleanup, but startup will not replay it.
	if !hold.DestroyOnly() && moveOp != nil && moveOp.IsActive() {
		return core.SessionTransitionKindMoving, true
	}
	if record.LastError == nil {
		return record.State.TransitionKind()
	}
	return "", false
}

func needsPerson(attention *core.SessionAttention) bool {
	if attention == nil {
		return false
	}
	switch *attention {
	case core.SessionAttentionNeedsInput, core.SessionAttentionImportant, core.SessionAttentionUnread,
		core.SessionAttentionFailed, core.SessionAttentionUnreachable:
		return true
	default:
		return false
	}
}

func hasWaitingForm(view *wiretypes.RuntimeSessionView) bool {
	return view != nil && view.Materialized != nil && len(view.Materialized.Get().PendingElicitations) > 0
}

const interruptRefusalDefault = "this turn cannot be interrupted right now"

func turnInterruptCommand(live *core.RelayOperationalState) (core.RelayCommand, error) {
	var command core.RelayCommand
	if live != nil && live.TurnControls != nil {
		command = live.TurnControls.Interrupt
	}
	if live != nil && live.PublishesInterruptTargets() {
		if command != nil {
			return command, nil
		}
		message := interruptRefusalDefault
		if live.TurnControls != nil && live.TurnControls.Message != nil {
			message = *live.TurnControls.Message
		}
		return nil, errors.New(message)
	}
	// A raw cancel can hit a newly started prompt after autonomous
	// goal work settles between capture and worker admission.
	_, cancelFor := command.(core.RelayCommandCancelTurnFor)
	if live != nil && live.Goal.Running() && live.ActivePrompt == nil && !cancelFor {
		return nil, errors.New("this worker cannot target the current autonomous goal turn; open the session to use its goal controls")
	}
	if command != nil {
		return command, nil
	}
	// When a turn-controls-capable worker has an active prompt but publishes no
	// interrupt command (e.g. cancellation is already pending or a checkpoint
	// barrier is active), never fall back to raw CancelTurn: it could outlive
	// the active prompt and cancel the next queued prompt.
	if live != nil && live.ActivePrompt != nil && live.TurnControls != nil {
		message := interruptRefusalDefault
		if live.TurnControls.Message != nil {
			message = *live.TurnControls.Message
		}
		return nil, errors.New(message)
	}
	return core.RelayCommandCancelTurn{}, nil
}

func subagentWaitingForBackground(runtimeArg *wiretypes.RuntimeProjection, committed *store.CommittedState, id string, live *core.RelayOperationalState, nowMs int64) bool {
	subagent := runtimeArg.Subagents.GetShared(id)
	if subagent == nil || !subagent.HandbackTool || committed == nil || live == nil {
		return false
	}
	report := committed.SubagentReports.GetShared(id)
	if report == nil {
		report = &core.SubagentReport{}
	}
	var active *core.MaterializedTurn
	var last *core.MaterializedTurnOutcome
	if turn := committed.Turns.GetShared(id); turn != nil {
		active = turn.State.ActiveTurn
		last = turn.State.LastTurnOutcome
	}
	inFlight := []string{}
	if active != nil {
		inFlight = append(inFlight, active.CommandID)
	}
	liveness := core.Liveness{Known: true, Liveness: live.WorkLiveness}
	state := core.ReportStateOf(subagent.HandbackTool, report, last, &liveness, inFlight, nowMs)
	_, held := state.(core.ReportStateHeld)
	return held
}

func projectedActivity(view *wiretypes.RuntimeSessionView) core.ActivityState {
	if view != nil && view.Connected && view.Operational != nil {
		return view.Operational.Get().WithoutParkQuestion().ActivityState()
	}
	var execution core.MaterializedExecutionState = core.MaterializedExecutionStateIdle{}
	var lastActivity *int64
	if view != nil && view.Materialized != nil {
		materialized := view.Materialized.Get()
		execution = materialized.Execution
		lastActivity = materialized.LastActivityAtMs
	}
	return core.WhileDisconnected(execution, lastActivity)
}

func reviewWorking(runtimeArg *wiretypes.RuntimeProjection, id string) bool {
	return wiretypes.AnyWorking(func(yield func(*wiretypes.RuntimeReviewView) bool) {
		reviews := runtimeArg.Metadata.Reviews
		for i := range reviews {
			if reviews[i].SessionID == id && !yield(&reviews[i]) {
				return
			}
		}
	})
}

// sessionUnreachable is whether a session that should have a worker has none
// the daemon can reach. A session that is archived, stopped, parked or in
// transition is not unreachable: it has no worker to reach right now. The
// session's own row and its parent's status both read this one answer.
func sessionUnreachable(record *core.SessionRecord, view *wiretypes.RuntimeSessionView, transitioning bool) bool {
	if record.Archived || transitioning || !record.State.IsActive() ||
		record.State == core.SessionStateCheckpointing || record.State == core.SessionStateParked {
		return false
	}
	// Adoption and provisioning both save Disconnected before the first
	// handshake. Only the relay view can establish a connection failure.
	return view != nil && client.RelayConnectivityOf(view.Connected, view.Operational != nil, view.Error) == client.RelayUnreachable
}

func ownDashboardIdle(runtimeArg *wiretypes.RuntimeProjection, id string, record *core.SessionRecord, transitioning bool) core.DashboardIdleResult {
	if transitioning {
		return core.DashboardIdleResult{State: core.DashboardIdleUnknown}
	}
	if record.State == core.SessionStateParked {
		return core.DashboardIdleResult{State: core.DashboardIdleIdle}
	}
	if record.State == core.SessionStateRunning {
		view := runtimeArg.Sessions.GetShared(id)
		if view != nil && view.Connected && view.Operational != nil {
			return view.Operational.Get().DashboardIdle(record.HarnessKind)
		}
	}
	return core.DashboardIdleResult{State: core.DashboardIdleUnknown}
}

// A manual workspace review can run alongside primary prompts and other
// reviews. Only capture can tell whether their repository roots overlap.
func startReviewOffer(runtime *wiretypes.RuntimeProjection, record *core.SessionRecord, transitioning bool, view *wiretypes.RuntimeSessionView) wiretypes.SessionOffer {
	if _, plain := record.ReviewUnavailable(); plain {
		return wiretypes.SessionOfferPlainDirectory
	}
	if transitioning {
		return wiretypes.SessionOfferTransitioning
	}
	// A parked primary wakes on request. A stored conversation never counts
	// as an attached worker.
	parked := record.State == core.SessionStateParked && !runtime.Subagents.ContainsKey(record.ID)
	if record.Archived || (!parked && !record.State.HasRelayActor()) {
		return wiretypes.SessionOfferWorkerUnavailable
	}
	if !parked {
		if view == nil || client.RelayConnectivityOf(view.Connected, view.Operational != nil, view.Error) != client.RelayConnected {
			return wiretypes.SessionOfferWorkerUnavailable
		}
		if _, supported := view.Operational.Get().ReviewProtocol(); !supported {
			return wiretypes.SessionOfferWorkerTooOld
		}
	}
	state := core.StateState{Sessions: runtime.Records, Subagents: runtime.Subagents, EnvironmentOwners: runtime.EnvironmentOwners}
	// Reviewer selection requires a resolved owner even for manual review.
	if _, _, ok := state.EffectiveReview(record.ID); !ok {
		return wiretypes.SessionOfferHidden
	}
	config := state.EffectiveReviewConfig(&runtime.Metadata.Config.Get().Review, record.ID)
	// Disabled controls automatic review only. Legacy chooses reviewers at capture.
	if !config.IsLegacy() && len(config.Reviewers) == 0 {
		return wiretypes.SessionOfferNoReviewers
	}
	return wiretypes.SessionOfferReady
}

// A Move retained for Destroy no longer shows progress, but its checkout
// is still in an unfinished handoff. Other failed sessions can push work out.
func pushLifecycleOffer(transitioning bool, move *core.MoveOperation, hold core.RecoveryHold) wiretypes.SessionOffer {
	if transitioning {
		return wiretypes.SessionOfferTransitioning
	}
	if hold.DestroyOnly() && move != nil && move.IsActive() {
		return wiretypes.SessionOfferHidden
	}
	return wiretypes.SessionOfferReady
}

func pushBranchOffer(runtime *wiretypes.RuntimeProjection, id string, liveCheckout bool, lifecycle wiretypes.SessionOffer) wiretypes.SessionOffer {
	if !lifecycle.Offered() {
		return lifecycle
	}
	if !liveCheckout {
		return wiretypes.SessionOfferNoLiveCheckout
	}
	state := core.StateState{Sessions: runtime.Records, EnvironmentOwners: runtime.EnvironmentOwners}
	if _, err := state.WorkspaceOwner(id); err != nil {
		return wiretypes.SessionOfferNoLiveCheckout
	}
	// Without a worker snapshot, publishView can retain an old projection.
	// The push request allows a push in that case.
	view := runtime.Sessions.GetShared(id)
	tail := runtime.Transcripts.GetShared(id)
	if view != nil && view.Operational != nil && tail != nil && pushTurnActive(&tail.Header) {
		return wiretypes.SessionOfferActive
	}
	return wiretypes.SessionOfferReady
}

func ownVerdict(runtimeArg *wiretypes.RuntimeProjection, id string, record *core.SessionRecord, transition *core.SessionTransitionKind, dashboard core.DashboardIdleResult, held bool, hold core.RecoveryHold) wiretypes.SessionVerdict {
	moveOp := runtimeArg.Moves.GetShared(id)
	var transitionFailure *core.SessionTransitionKind
	if transition == nil && record.LastError != nil &&
		(record.State == core.SessionStateClosing || record.State == core.SessionStateDestroying) {
		if kind, ok := record.State.TransitionKind(); ok {
			transitionFailure = &kind
		}
	}
	queueHeld := moveOp != nil && moveOp.QueueAdmissionIncomplete()
	var operation wiretypes.SessionOffer
	switch {
	case queueHeld:
		operation = wiretypes.SessionOfferMoveQueueHeld
	case transition != nil:
		operation = wiretypes.SessionOfferTransitioning
	case transitionFailure != nil:
		operation = wiretypes.SessionOfferTransitionFailed
	case record.State == core.SessionStateCheckpointing:
		operation = wiretypes.SessionOfferOperationInProgress
	default:
		operation = wiretypes.SessionOfferReady
	}
	state := record.State
	view := runtimeArg.Sessions.GetShared(id)
	var live *core.RelayOperationalState
	if view != nil && view.Operational != nil {
		live = view.Operational.Get()
	}
	// What the session's row says is about its own work; what an interrupt can
	// reach is about the worker.
	seen := live.WithoutParkQuestion()
	form := hasWaitingForm(view)
	running := false
	if live != nil {
		running = seen.HasRunningTurnOrRetry()
		if !running {
			if tail := runtimeArg.Transcripts.GetShared(id); tail != nil && tail.Header.ActiveTurn != nil {
				running = true
			}
		}
	}
	connectedWorker := state == core.SessionStateRunning && view != nil && view.Connected
	launching := state == core.SessionStateCheckpointing
	if transition != nil {
		switch *transition {
		case core.SessionTransitionKindStarting, core.SessionTransitionKindResuming, core.SessionTransitionKindMoving:
			launching = true
		default:
		}
	}
	_, hasQuestion := semanticQuestion(runtimeArg, id)
	question := !form && hasQuestion
	unfinishedTurn := state.HasLiveWorker() && live != nil && (running || form || question)
	activeWork := false
	if state.HasLiveWorker() && !form {
		activeWork = running
		if !activeWork && live != nil {
			// Retained turn facts still inform interrupt and work ownership.
			activity := seen.ActivityState()
			activeWork = seen.HasWorkInFlight() || activity.HasWorkInFlight()
		}
	}
	canInterrupt := !queueHeld && !form && state.HasLiveWorker()
	turnTargetable := false
	if canInterrupt && live != nil && (live.PublishesInterruptTargets() || running) {
		_, err := turnInterruptCommand(live)
		turnTargetable = err == nil
	}
	failedFirstLaunch := false
	if _, failed := runtimeArg.Metadata.FailedLaunchRetries[id]; failed {
		failedFirstLaunch = true
	}
	blocked := hold != core.RecoveryHoldNone
	recoveryAvailable := !blocked && record.HasResumeSource(runtimeArg.EnvironmentOwners.GetShared(id))
	var resume wiretypes.SessionOffer
	switch {
	case operation != wiretypes.SessionOfferReady:
		resume = operation
	case blocked:
		resume = wiretypes.SessionOfferHidden
	case failedFirstLaunch:
		resume = wiretypes.SessionOfferReady
	case state.IsActive() && state != core.SessionStateError:
		resume = wiretypes.SessionOfferActive
	case moveOp != nil && moveOp.HoldsSourceEnvironment():
		resume = wiretypes.SessionOfferMoveEnvironmentRetained
	case state != core.SessionStateLost && state != core.SessionStateDestroyedWithDataLoss && recoveryAvailable:
		resume = wiretypes.SessionOfferReady
	default:
		resume = wiretypes.SessionOfferNoRecoveryCopy
	}
	reviewIsWorking := reviewWorking(runtimeArg, id)

	moveRetry := !blocked && transition == nil && moveOp != nil && moveOp.CanRetry(record.LifecycleGenerationPinned)
	neededBackgroundHiddenByInference := false
	if live != nil {
		facts := live.Facts()
		neededBackgroundHiddenByInference = !form && facts.InferredIdleSinceMs != nil && (((facts.BackgroundNeeded == nil || *facts.BackgroundNeeded) && (facts.BackgroundCommands > 0 || facts.ActiveAgentTerminals > 0)) || core.BackgroundCommandMonitorCount(live.BackgroundCommands) > 0)
	}
	working := (connectedWorker && live != nil && (seen.IsComputing(form) || neededBackgroundHiddenByInference)) || held || launching || reviewIsWorking
	stop := wiretypes.SessionOfferHidden
	if !blocked && state.IsActive() {
		stop = operation
		if operation == wiretypes.SessionOfferTransitionFailed {
			stop = wiretypes.SessionOfferReady
		}
	}
	restart := wiretypes.SessionOfferHidden
	if !blocked && state.AdmitsRestart() {
		restart = operation
	}
	moveSession := wiretypes.SessionOfferHidden
	if !blocked && state.IsActive() {
		moveSession = operation
	}
	var changeWorkspace wiretypes.SessionOffer
	switch {
	case len(runtimeArg.Metadata.Workspaces) < 2:
		changeWorkspace = wiretypes.SessionOfferNoOtherWorkspace
	case queueHeld:
		changeWorkspace = wiretypes.SessionOfferMoveQueueHeld
	default:
		changeWorkspace = wiretypes.SessionOfferReady
	}
	containerSettings := wiretypes.SessionOfferHidden
	if template, ok := runtimeArg.Metadata.Config.Get().Targets[record.TargetTemplateID]; !blocked && ok && core.IsContainerTarget(template) {
		containerSettings = wiretypes.SessionOfferReady
		if queueHeld {
			containerSettings = wiretypes.SessionOfferMoveQueueHeld
		}
	}
	liveCheckout := record.HasLiveCheckout(runtimeArg.Metadata.Config.Get())
	verdict := wiretypes.SessionVerdict{
		StartReview:         startReviewOffer(runtimeArg, record, transition != nil || transitionFailure != nil || queueHeld, view),
		PushBranch:          pushBranchOffer(runtimeArg, id, liveCheckout, pushLifecycleOffer(transition != nil, moveOp, hold)),
		Transition:          transition,
		TransitionFailure:   transitionFailure,
		RecoveryAvailable:   recoveryAvailable,
		LiveCheckout:        liveCheckout,
		PublishedMirrorAtMs: record.PublishedMirrorAtMs,
		MoveRetry:           moveRetry,
		LiveDashboard:       !record.Archived && (state.IsActive() || transition != nil),
		MoveQueueHeld:       queueHeld,
		OwnIdle:             dashboard.State == core.DashboardIdleIdle,
		Working:             working,
		ReviewWorking:       reviewIsWorking,
		ActiveWork:          activeWork,
		Unfinished:          unfinishedTurn || activeWork || held || launching,
		Interrupt:           turnTargetable,
		InterruptShell:      canInterrupt && live != nil && len(live.ActiveUserShells) > 0,
		InterruptMember:     turnTargetable || (!queueHeld && unfinishedTurn && question),
		Stop:                stop,
		Restart:             restart,
		MoveSession:         moveSession,
		ChangeWorkspace:     changeWorkspace,
		ContainerSettings:   containerSettings,
		Resume:              resume,
	}
	verdict.SetRecoveryHold(hold, operation)
	return verdict
}

// waitingFor belongs to the same display verdict as the idle clock. A change
// in attention alone (for example closing a decision) can reveal it again.
func waitingFor(runtime *wiretypes.RuntimeProjection, id string, verdict *wiretypes.SessionVerdict, attention *core.SessionAttention) string {
	if attention == nil || !verdict.SubtreeIdle || verdict.Working || verdict.Unfinished || verdict.Transition != nil || verdict.MoveQueueHeld {
		return ""
	}
	switch *attention {
	case core.SessionAttentionIdle, core.SessionAttentionUnread, core.SessionAttentionImportant:
		// An unread or important reply has a mark of its own beside the reason.
	default:
		return ""
	}
	if _, waking := runtime.Metadata.WakingSessions[id]; waking {
		return ""
	}
	record := runtime.Records.GetShared(id)
	view := runtime.Sessions.GetShared(id)
	if record == nil || record.State != core.SessionStateRunning || view == nil || view.Operational == nil {
		return ""
	}
	if inquiry := view.Operational.Get().ParkInquiry; inquiry != nil && inquiry.State == core.ParkStateWaiting {
		return core.SanitizeTerminalLine(inquiry.WaitingFor)
	}
	return ""
}

func stampNeedsPerson(runtimeArg *wiretypes.RuntimeProjection, previous *wiretypes.RuntimeProjection) {
	attention := runtimeArg.Metadata.SessionAttention
	ids := map[string]struct{}{}
	stale := func(id string) {
		verdict := runtimeArg.Verdicts.GetShared(id)
		state := attention.GetShared(id)
		if verdict != nil && (verdict.NeedsPerson != needsPerson(state) || verdict.WaitingFor != waitingFor(runtimeArg, id, verdict, state)) {
			ids[id] = struct{}{}
		}
	}
	for id := range previous.Metadata.SessionAttention.Changes(attention, func(a, b *core.SessionAttention) bool { return *a == *b }) {
		stale(id)
	}
	for id := range previous.Verdicts.Changes(runtimeArg.Verdicts, sessionVerdictsEqual) {
		stale(id)
	}
	for id := range ids {
		verdict := runtimeArg.Verdicts.GetMut(id)
		if verdict == nil {
			panic("existing verdict")
		}
		verdict.NeedsPerson = needsPerson(attention.GetShared(id))
		verdict.WaitingFor = waitingFor(runtimeArg, id, verdict, attention.GetShared(id))
	}
}

// sessionVerdictsEqual is `SessionVerdict: PartialEq` for snapshot diffs.
func sessionVerdictsEqual(a, b *wiretypes.SessionVerdict) bool { return a.Equal(*b) }

// Revisit only changed inputs and their ancestors in both snapshots.
func projectActivity(runtimeArg *wiretypes.RuntimeProjection, previous *wiretypes.RuntimeProjection, committed *store.CommittedState, previousCommitted *store.CommittedState) {
	projectActivityWithChildren(runtimeArg, previous, committed, previousCommitted, nil, core.EpochMillis(), nil)
}

// Keep the worker's own state separate from the published family verdict.
// Unchanged descendants may still have busy descendants of their own.
type ownEntry struct {
	verdict   wiretypes.SessionVerdict
	dashboard core.DashboardIdleResult
	held      bool
	present   bool
	// unreachable is whether this session or native agent is
	// disconnected: the fact its own row reports as unreachable.
	unreachable bool
}
type ownVerdictCache map[string]ownEntry

func projectActivityWithChildren(runtimeArg *wiretypes.RuntimeProjection, previous *wiretypes.RuntimeProjection, committed *store.CommittedState, previousCommitted *store.CommittedState, kids children, nowMs int64, cache *ownVerdictCache) {
	lifecycles := map[string]wiretypes.RuntimeLifecycleKind{}
	for i := range runtimeArg.Metadata.Lifecycles {
		view := &runtimeArg.Metadata.Lifecycles[i]
		lifecycles[view.SessionID] = view.Kind
	}
	changed := map[string]struct{}{}
	addChanged := func(ids iter.Seq[string]) {
		for id := range ids {
			changed[id] = struct{}{}
		}
	}
	addChanged(changedKeys(previous.EnvironmentOwners.Changes(runtimeArg.EnvironmentOwners, deepEqualValues[string])))
	// A borrowed checkout needs its owner to exist even when the owner
	// inherits the global reviewer choice.
	reviewChoice := func(record *core.SessionRecord) *core.SessionReview {
		if record == nil {
			return nil
		}
		return record.Review
	}
	reviewChanges := map[string]struct{}{}
	for id := range changedKeys(previous.Records.Changes(runtimeArg.Records, deepEqualValues[core.SessionRecord])) {
		changed[id] = struct{}{}
		before, after := previous.Records.GetShared(id), runtimeArg.Records.GetShared(id)
		if (before == nil) != (after == nil) || !reflect.DeepEqual(reviewChoice(before), reviewChoice(after)) {
			reviewChanges[id] = struct{}{}
		}
	}
	if len(reviewChanges) > 0 {
		for child, owner := range runtimeArg.EnvironmentOwners.All() {
			if _, changedOwner := reviewChanges[*owner]; changedOwner {
				changed[child] = struct{}{}
			}
		}
	}
	addChanged(changedKeys(previous.Sessions.Changes(runtimeArg.Sessions, wiretypes.RuntimeSessionViewEqual)))
	addChanged(changedKeys(previous.Moves.Changes(runtimeArg.Moves, deepEqualValues[core.MoveOperation])))
	addChanged(changedKeys(previous.Subagents.Changes(runtimeArg.Subagents, deepEqualValues[core.SubagentMetadata])))
	addChanged(changedKeys(previous.NativeAgents.Changes(runtimeArg.NativeAgents, deepEqualValues[core.NativeAgentSummary])))
	addChanged(changedKeys(previous.Transcripts.Changes(runtimeArg.Transcripts, sessionTailsEqual)))
	if !maps.Equal(previous.Metadata.WakingSessions, runtimeArg.Metadata.WakingSessions) {
		maps.Copy(changed, previous.Metadata.WakingSessions)
		maps.Copy(changed, runtimeArg.Metadata.WakingSessions)
	}
	if !slices.EqualFunc(previous.Metadata.Lifecycles, runtimeArg.Metadata.Lifecycles, func(a, b wiretypes.RuntimeLifecycleView) bool {
		return reflect.DeepEqual(a, b)
	}) {
		for _, operation := range previous.Metadata.Lifecycles {
			changed[operation.SessionID] = struct{}{}
		}
		for _, operation := range runtimeArg.Metadata.Lifecycles {
			changed[operation.SessionID] = struct{}{}
		}
	}
	// Reviewers and placement can change without a session record changing.
	if !maps.Equal(previous.Metadata.FailedLaunchRetries, runtimeArg.Metadata.FailedLaunchRetries) {
		maps.Copy(changed, previous.Metadata.FailedLaunchRetries)
		maps.Copy(changed, runtimeArg.Metadata.FailedLaunchRetries)
	}
	globalChange := !previous.Metadata.Config.PtrEq(runtimeArg.Metadata.Config) && (!reflect.DeepEqual(previous.Metadata.Config.Get().Review, runtimeArg.Metadata.Config.Get().Review) ||
		!targetsEqual(previous.Metadata.Config.Get().Targets, runtimeArg.Metadata.Config.Get().Targets) ||
		!core.MachinesEqual(previous.Metadata.Config.Get().Machines, runtimeArg.Metadata.Config.Get().Machines)) ||
		len(previous.Metadata.Workspaces) != len(runtimeArg.Metadata.Workspaces)
	if globalChange {
		for id := range runtimeArg.Records.Keys() {
			changed[id] = struct{}{}
		}
	}
	if !slices.EqualFunc(previous.Metadata.Reviews, runtimeArg.Metadata.Reviews, func(a, b wiretypes.RuntimeReviewView) bool {
		return reflect.DeepEqual(a, b)
	}) {
		before := projectActivityReviewsBySession(previous.Metadata.Reviews)
		after := projectActivityReviewsBySession(runtimeArg.Metadata.Reviews)
		differs := func(reviews []wiretypes.RuntimeReviewView) {
			for _, review := range reviews {
				if !slices.EqualFunc(before[review.SessionID], after[review.SessionID], func(a, b *wiretypes.RuntimeReviewView) bool {
					return reflect.DeepEqual(a, b)
				}) {
					changed[review.SessionID] = struct{}{}
				}
			}
		}
		differs(previous.Metadata.Reviews)
		differs(runtimeArg.Metadata.Reviews)
	}
	switch {
	case previousCommitted != nil && committed != nil:
		addChanged(changedKeys(previousCommitted.RecoveryHolds.Changes(committed.RecoveryHolds, deepEqualValues[core.RecoveryHold])))
		addChanged(changedKeys(previousCommitted.SubagentReports.Changes(committed.SubagentReports, deepEqualValues[core.SubagentReport])))
		addChanged(changedKeys(previousCommitted.Turns.Changes(committed.Turns, (*store.CommittedTurn).Equal)))
	case previousCommitted != nil || committed != nil:
		source := previousCommitted
		if source == nil {
			source = committed
		}
		addChanged(source.RecoveryHolds.Keys())
		for id := range runtimeArg.Subagents.Keys() {
			changed[id] = struct{}{}
		}
	}

	verdicts := previous.Verdicts
	dashboards := previous.DashboardIdle
	if len(changed) == 0 {
		runtimeArg.Verdicts = verdicts
		runtimeArg.DashboardIdle = dashboards
		return
	}
	own := ownVerdictCache{}
	if cache != nil {
		if *cache == nil || globalChange {
			*cache = ownVerdictCache{}
		}
		own = *cache
		for id := range changed {
			delete(own, id)
		}
	}
	// Running workers can change background liveness with the clock. Memoize
	// those entries only within this traversal.
	var temporary []string
	defer func() {
		for _, id := range temporary {
			delete(own, id)
		}
	}()

	ownOf := func(id string) (wiretypes.SessionVerdict, bool) {
		if entry, memoized := own[id]; memoized {
			return entry.verdict, entry.present
		}
		var entry ownEntry
		if record := runtimeArg.Records.GetShared(id); record != nil {
			if cache != nil && record.State == core.SessionStateRunning {
				temporary = append(temporary, id)
			}
			var lifecycle *wiretypes.RuntimeLifecycleKind
			if kind, ok := lifecycles[id]; ok {
				lifecycle = &kind
			}
			var hold core.RecoveryHold
			if committed != nil {
				hold, _ = committed.RecoveryHolds.Get(id)
			}
			var transition *core.SessionTransitionKind
			if kind, ok := transitionKind(record, lifecycle, runtimeArg.Moves.GetShared(id), hold); ok {
				transition = &kind
			}
			dashboard := ownDashboardIdle(runtimeArg, id, record, transition != nil)
			view := runtimeArg.Sessions.GetShared(id)
			var live *core.RelayOperationalState
			if view != nil && view.Operational != nil {
				live = view.Operational.Get()
			}
			held := record.State == core.SessionStateRunning && view != nil && view.Connected && subagentWaitingForBackground(runtimeArg, committed, id, live, nowMs)
			entry = ownEntry{verdict: ownVerdict(runtimeArg, id, record, transition, dashboard, held, hold), dashboard: dashboard, held: held, present: true,
				unreachable: sessionUnreachable(record, view, transition != nil)}
		} else if native := runtimeArg.NativeAgents.GetShared(id); native != nil {
			running := native.Agent.State == core.NativeAgentStateRunning
			state := core.DashboardIdleIdle
			if running {
				state = core.DashboardIdleBusy
			} else if native.Agent.State == core.NativeAgentStateDisconnected {
				state = core.DashboardIdleUnknown
			}
			entry = ownEntry{dashboard: core.DashboardIdleResult{State: state, AgentBusy: running}, verdict: wiretypes.SessionVerdict{
				Working:         running,
				Unfinished:      running,
				InterruptMember: running && native.Agent.Capabilities.Cancel,
			}, present: true, unreachable: native.Agent.State == core.NativeAgentStateDisconnected}
		}
		if !entry.present {
			return entry.verdict, false
		}
		own[id] = entry
		return entry.verdict, entry.present
	}

	families := map[string]struct{}{}
	for _, id := range slices.Sorted(maps.Keys(changed)) {
		before := previous.Verdicts.GetShared(id)
		current, _ := ownOf(id)
		if (before != nil && before.MoveQueueHeld) != current.MoveQueueHeld {
			prefix := core.OwnerViewIDPrefix(id)
			for native := range core.SnapshotMapKeysWithPrefix(runtimeArg.NativeAgents, prefix) {
				families[native] = struct{}{}
			}
		}
		for _, projection := range []*wiretypes.RuntimeProjection{previous, runtimeArg} {
			visited := map[string]struct{}{}
			pending := &id
			for pending != nil {
				currentID := *pending
				pending = nil
				if _, seen := visited[currentID]; seen {
					break
				}
				visited[currentID] = struct{}{}
				if native := projection.NativeAgents.GetShared(currentID); native != nil {
					parent := native.Agent.ParentViewID()
					pending = &parent
				} else if relation := projection.Subagents.GetShared(currentID); relation != nil {
					parent := relation.ParentSessionID
					pending = &parent
				}
				families[currentID] = struct{}{}
			}
		}
	}

	if kids == nil {
		kids = verdictsChildren(runtimeArg)
	}
	for _, id := range slices.Sorted(maps.Keys(families)) {
		verdict, present := ownOf(id)
		if !present {
			verdicts.Remove(id)
			dashboards.Remove(id)
			continue
		}
		descendantBusy, descendantUnknown, descendantAgentBusy, descendantDisconnected := false, false, false, false
		seen := map[string]struct{}{id: {}}
		type nativeKey struct{ owner, stable string }
		nativeWorking := map[nativeKey]struct{}{}
		directNativeWorking := map[nativeKey]struct{}{}
		keyOf := func(native *core.NativeAgentSummary) nativeKey {
			agent := &native.Agent
			stable := agent.SessionID
			if agent.StableID != nil {
				stable = *agent.StableID
			}
			return nativeKey{agent.OwnerSessionID, stable}
		}
		for _, member := range kids[id] {
			child, kind := member.V0, member.V1
			pending := []string{child}
			branchWorking := false
			branchUnfinished := false
			for len(pending) > 0 {
				descendant := pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				if _, visited := seen[descendant]; visited {
					continue
				}
				seen[descendant] = struct{}{}
				if descendantOwn, ok := ownOf(descendant); ok {
					record := runtimeArg.Records.GetShared(descendant)
					if record == nil || record.State.IsActive() {
						descendantDashboard := own[descendant].dashboard
						descendantBusy = descendantBusy || descendantDashboard.State == core.DashboardIdleBusy || descendantOwn.ReviewWorking || own[descendant].held
						descendantUnknown = descendantUnknown || descendantDashboard.State == core.DashboardIdleUnknown
						descendantAgentBusy = descendantAgentBusy || descendantDashboard.AgentBusy || descendantOwn.ReviewWorking || own[descendant].held
						descendantDisconnected = descendantDisconnected || own[descendant].unreachable
					} else if descendantOwn.ReviewWorking {
						// A stopped child's running review still holds the subtree,
						// as it holds Working for the same family.
						descendantBusy = true
						descendantAgentBusy = true
					}
					branchWorking = branchWorking || descendantOwn.Working
					branchUnfinished = branchUnfinished || descendantOwn.Unfinished
					if descendantOwn.Working {
						if native := runtimeArg.NativeAgents.GetShared(descendant); native != nil {
							nativeWorking[keyOf(native)] = struct{}{}
						} else {
							verdict.WorkingDescendants++
						}
					}
				}
				for _, next := range kids[descendant] {
					pending = append(pending, next.V0)
				}
			}
			if kind != nil {
				if branchUnfinished {
					verdict.UnfinishedChildren++
				}
				if (*kind == core.SubagentKindWorker || *kind == core.SubagentKindOracle) && branchWorking {
					verdict.WorkingChildren++
				}
			} else if branchWorking {
				// Count the branch once, even if its root has already settled.
				if native := runtimeArg.NativeAgents.GetShared(child); native != nil {
					directNativeWorking[keyOf(native)] = struct{}{}
				}
			}
		}
		verdict.WorkingDescendants += len(nativeWorking)
		verdict.WorkingChildren += len(directNativeWorking)
		verdict.UnfinishedChildren += len(directNativeWorking)
		ownDashboard := own[id].dashboard
		subtree := core.DashboardIdleIdle
		switch {
		case ownDashboard.State == core.DashboardIdleBusy || descendantBusy || verdict.ReviewWorking || own[id].held:
			subtree = core.DashboardIdleBusy
		case ownDashboard.State == core.DashboardIdleUnknown || descendantUnknown:
			subtree = core.DashboardIdleUnknown
		}
		verdict.DescendantsIdleBlocked = descendantBusy || descendantUnknown || own[id].held
		verdict.DescendantsBusy = descendantBusy
		verdict.DescendantsDisconnected = descendantDisconnected
		verdict.SubtreeIdle = subtree == core.DashboardIdleIdle
		dashboards.Insert(id, wiretypes.DashboardIdleSnapshot{OwnState: ownDashboard.State, SubtreeState: subtree, OwnAgentBusy: ownDashboard.AgentBusy, SubtreeAgentBusy: ownDashboard.AgentBusy || descendantAgentBusy || verdict.ReviewWorking || own[id].held, Held: own[id].held, Blockers: ownDashboard.Blockers})
		verdict.Working = verdict.Working || verdict.WorkingDescendants > 0
		verdict.InterruptCount = len(interruptTargets(id, runtimeArg, kids, ownOf))
		verdict.InterruptAll = verdict.InterruptCount != 0
		before := previous.Verdicts.GetShared(id)
		verdict.NeedsPerson = before != nil && before.NeedsPerson
		// Attention is projected after work. stampNeedsPerson refreshes the
		// reason if the row's attention changes in this same publication.
		verdict.WaitingFor = waitingFor(runtimeArg, id, &verdict, previous.Metadata.SessionAttention.GetShared(id))
		if before == nil || !before.Equal(verdict) {
			verdicts.Insert(id, verdict)
		}
	}
	runtimeArg.Verdicts = verdicts
	runtimeArg.DashboardIdle = dashboards
}

// changedKeys is the ids of a snapshot diff, as `.map(|(id, _)| id)`.
func changedKeys[V any](changes iter.Seq2[string, *V]) iter.Seq[string] {
	return func(yield func(string) bool) {
		for id := range changes {
			if !yield(id) {
				return
			}
		}
	}
}

// sessionTailsEqual is `SessionTail: PartialEq` for snapshot diffs.
func sessionTailsEqual(a, b *wiretypes.SessionTail) bool { return wiretypes.SessionTailEqual(a, b) }

// targetsEqual is `config.targets == config.targets`; an absent map and an
// empty one are the same map in Rust.
func targetsEqual(a, b map[string]core.TargetTemplate) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// Nested in `project_activity` in Rust.
func projectActivityReviewsBySession(reviews []wiretypes.RuntimeReviewView) map[string][]*wiretypes.RuntimeReviewView {
	grouped := map[string][]*wiretypes.RuntimeReviewView{}
	for i := range reviews {
		review := &reviews[i]
		grouped[review.SessionID] = append(grouped[review.SessionID], review)
	}
	return grouped
}

//sumtype:decl
type interruptTargetKey interface{ isInterruptTargetKey() }

type interruptTargetKeyActivePrompt struct {
	promptID string
}

type interruptTargetKeyHarnessTurn struct {
	startedAtMs int64
}

type interruptTargetKeyTurnTarget struct {
	value core.TurnInterruptTarget
}

type interruptTargetKeyDismissQuestion struct {
	command core.RelayCommand
}

type interruptTargetKeySnapshot struct {
	projectionOrdinal uint64
	projectionDigest  string
	command           core.RelayCommand
}

func (interruptTargetKeyActivePrompt) isInterruptTargetKey()    {}
func (interruptTargetKeyHarnessTurn) isInterruptTargetKey()     {}
func (interruptTargetKeyTurnTarget) isInterruptTargetKey()      {}
func (interruptTargetKeyDismissQuestion) isInterruptTargetKey() {}
func (interruptTargetKeySnapshot) isInterruptTargetKey()        {}

// interruptTargetKeysEqual is `InterruptTargetKey: PartialEq`. Commands and
// targets hold slices, so the keys are compared by value.
func interruptTargetKeysEqual(a, b interruptTargetKey) bool { return reflect.DeepEqual(a, b) }

// Rust: `InterruptTargetKey::from_projection`.
func interruptTargetKeyFromProjection(view *wiretypes.RuntimeSessionView, live *core.RelayOperationalState, command core.RelayCommand) interruptTargetKey {
	if cancel, ok := command.(core.RelayCommandCancelTurnTarget); ok {
		switch target := cancel.Target.(type) {
		case core.TurnInterruptTargetActivePrompt:
			return interruptTargetKeyActivePrompt{promptID: target.CommandID}
		case core.TurnInterruptTargetQueuedRestart:
			return interruptTargetKeyActivePrompt{promptID: target.CommandID}
		case core.TurnInterruptTargetCapacityRetry:
			return interruptTargetKeyActivePrompt{promptID: target.CommandID}
		default:
			return interruptTargetKeyTurnTarget{value: cancel.Target}
		}
	}
	if _, ok := command.(core.RelayCommandDismissQuestion); ok {
		return interruptTargetKeyDismissQuestion{command: command}
	}
	if live != nil && live.ActivePrompt != nil {
		return interruptTargetKeyActivePrompt{promptID: live.ActivePrompt.CommandID}
	}
	if live != nil && live.HarnessTurn != nil {
		return interruptTargetKeyHarnessTurn{startedAtMs: live.HarnessTurn.StartedAtMs}
	}
	key := interruptTargetKeySnapshot{command: command}
	if view != nil {
		key.projectionOrdinal = view.ProjectionOrdinal
		key.projectionDigest = view.ProjectionDigest
	}
	return key
}

type interruptAdmissionEntry struct {
	commandID string
	key       interruptTargetKey
	state     interruptAdmissionState
}

//sumtype:decl
type interruptAdmissionState interface{ isInterruptAdmissionState() }

type interruptAdmissionStateInFlight struct {
	value *async.WatchReceiver[*async.Result[struct{}]]
}

type interruptAdmissionStateAccepted struct{}

func (interruptAdmissionStateInFlight) isInterruptAdmissionState() {}
func (interruptAdmissionStateAccepted) isInterruptAdmissionState() {}

//sumtype:decl
type interruptAdmission interface{ isInterruptAdmission() }

type interruptAdmissionLeader struct {
	value *interruptAdmissionGuard
}

type interruptAdmissionWaitInFlight struct {
	value *async.WatchReceiver[*async.Result[struct{}]]
}

type interruptAdmissionAlreadyAccepted struct{}

func (interruptAdmissionLeader) isInterruptAdmission()          {}
func (interruptAdmissionWaitInFlight) isInterruptAdmission()    {}
func (interruptAdmissionAlreadyAccepted) isInterruptAdmission() {}

type interruptAdmissionGuard struct {
	admissions *async.Mutex[map[string][]interruptAdmissionEntry]
	sessionID  string
	key        interruptTargetKey
	resultTx   *async.WatchSender[*async.Result[struct{}]]
	settled    bool
}

// isInFlight is `matches!(entry.state, InterruptAdmissionState::InFlight(_))`.
func (e *interruptAdmissionEntry) isInFlight() bool {
	_, inFlight := e.state.(interruptAdmissionStateInFlight)
	return inFlight
}

// removeInFlight drops this guard's in-flight entry under the admissions
// lock, and the session's list once it is empty.
func (i *interruptAdmissionGuard) removeInFlight(admissions map[string][]interruptAdmissionEntry) {
	entries, ok := admissions[i.sessionID]
	if !ok {
		return
	}
	entries = slices.DeleteFunc(entries, func(entry interruptAdmissionEntry) bool {
		return interruptTargetKeysEqual(entry.key, i.key) && entry.isInFlight()
	})
	if len(entries) == 0 {
		delete(admissions, i.sessionID)
	} else {
		admissions[i.sessionID] = entries
	}
}

func (i *interruptAdmissionGuard) finish(result async.Result[struct{}]) error {
	i.settled = true
	admissions := i.admissions.Lock()
	if entries, ok := (*admissions)[i.sessionID]; ok {
		if result.Err == nil {
			for index := range entries {
				if interruptTargetKeysEqual(entries[index].key, i.key) && entries[index].isInFlight() {
					entries[index].state = interruptAdmissionStateAccepted{}
					break
				}
			}
		} else {
			i.removeInFlight(*admissions)
		}
	}
	i.admissions.Unlock()
	shared := result
	if result.Err != nil {
		shared = async.Result[struct{}]{Err: errors.New(result.Err.Error())}
	}
	// The send fails only when every receiver is gone: nobody waits.
	_ = i.resultTx.Send(&shared)
	return result.Err
}

// Rust: `Drop::drop`. Call it on every exit path that did not `finish`.
func (i *interruptAdmissionGuard) Drop() {
	if i.settled {
		return
	}
	admissions := i.admissions.Lock()
	i.removeInFlight(*admissions)
	i.admissions.Unlock()
	// The send fails only when every receiver is gone: nobody waits.
	_ = i.resultTx.Send(&async.Result[struct{}]{Err: errors.New("interrupt submission was cancelled")})
}

func (r *RuntimeState) admitTurnInterrupt(runtimeArg *wiretypes.RuntimeProjection, id string, key interruptTargetKey, commandID string) (interruptAdmission, string) {
	admissions := r.interruptAdmissions.Lock()
	defer r.interruptAdmissions.Unlock()
	for sessionID, entries := range *admissions {
		entries = slices.DeleteFunc(entries, func(entry interruptAdmissionEntry) bool {
			return !(entry.isInFlight() || runtimeArg.Records.ContainsKey(sessionID))
		})
		if len(entries) == 0 {
			delete(*admissions, sessionID)
		} else {
			(*admissions)[sessionID] = entries
		}
	}
	entries := (*admissions)[id]
	for _, existing := range entries {
		if !interruptTargetKeysEqual(existing.key, key) {
			continue
		}
		if inFlight, ok := existing.state.(interruptAdmissionStateInFlight); ok {
			return interruptAdmissionWaitInFlight{value: inFlight.value.Clone()}, existing.commandID
		}
		return interruptAdmissionAlreadyAccepted{}, existing.commandID
	}
	resultTx, resultRx := async.NewWatch[*async.Result[struct{}]](nil)
	(*admissions)[id] = append(entries, interruptAdmissionEntry{
		commandID: commandID,
		key:       key,
		state:     interruptAdmissionStateInFlight{value: resultRx},
	})
	return interruptAdmissionLeader{value: &interruptAdmissionGuard{
		admissions: &r.interruptAdmissions,
		sessionID:  id,
		key:        key,
		resultTx:   resultTx,
	}}, commandID
}

func (r *RuntimeState) interruptTurn(ctx context.Context, id string) error {
	runtimeArg, err := r.runtimePublication()
	if err != nil {
		return err
	}
	if verdict := runtimeArg.Verdicts.GetShared(id); verdict == nil || !verdict.Interrupt {
		return errors.New("no turn to interrupt")
	}
	return r.submitTurnInterrupt(ctx, &runtimeArg, id, "")
}

func (r *RuntimeState) submitTurnInterrupt(ctx context.Context, runtimeArg *wiretypes.RuntimeProjection, id, interruptAllRoot string) error {
	view := runtimeArg.Sessions.GetShared(id)
	var live *core.RelayOperationalState
	if view != nil && view.Operational != nil {
		live = view.Operational.Get()
	}
	var question *core.InferredQuestion
	if interruptAllRoot != "" && !hasWaitingForm(view) {
		if found, ok := semanticQuestion(runtimeArg, id); ok {
			question = &found
		}
	}
	var command core.RelayCommand
	if question != nil {
		if live == nil || !supportsQuestionDismissal(live, question) {
			return errors.New("this worker cannot dismiss its open question; open the session to answer it or stop the session")
		}
		command = core.RelayCommandDismissQuestion{Question: *question}
	} else {
		turn, err := turnInterruptCommand(live)
		if err != nil {
			return err
		}
		command = turn
	}
	key := interruptTargetKeyFromProjection(view, live, command)
	// Interrupt All can join a single interrupt after submission. Both
	// must give the interrupted worker the same local mailbox behavior.
	commandID, err := core.NewCommandID(core.OperatorInterruptPrefix)
	if err != nil {
		return err
	}
	admitted, commandID := r.admitTurnInterrupt(runtimeArg, id, key, commandID)
	if leader, ok := admitted.(interruptAdmissionLeader); ok {
		defer leader.value.Drop()
	}
	// Even a caller joining a single-session cancellation can request that
	// its descendant's report stay quiet. Share the actual submission ID.
	if interruptAllRoot != "" && interruptAllRoot != id {
		var turnID string
		switch target := key.(type) {
		case interruptTargetKeyActivePrompt:
			turnID = target.promptID
		case interruptTargetKeyTurnTarget:
			if autonomous, ok := target.value.(core.TurnInterruptTargetAutonomous); ok {
				turnID = core.HarnessTurnID(autonomous.StartOrdinal)
			}
		default:
		}
		if turnID != "" {
			if err := store.RecordDescendantInterrupt(id, commandID, turnID); err != nil {
				return err
			}
		}
	}
	switch admission := admitted.(type) {
	case interruptAdmissionAlreadyAccepted:
		return nil
	case interruptAdmissionWaitInFlight:
		outcome, err := admission.value.WaitFor(ctx, func(result *async.Result[struct{}]) bool { return result != nil })
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errors.New("interrupt submission was cancelled")
		}
		return outcome.Err
	case interruptAdmissionLeader:
		guard := admission.value
		var result async.Result[struct{}]
		result.Err = func() error {
			worker, err := r.sessionManager.Session(ctx, id)
			if err != nil {
				return err
			}
			_, err = worker.Submit(ctx, commandID, command)
			return err
		}()
		return guard.finish(result)
	}
	panic("unknown interrupt admission")
}

func (r *RuntimeState) interruptAll(ctx context.Context, root string) (client.InterruptAllResult, error) {
	runtimeArg, err := r.runtimePublication()
	if err != nil {
		return client.InterruptAllResult{}, err
	}
	if !runtimeArg.Verdicts.ContainsKey(root) {
		return client.InterruptAllResult{}, fmt.Errorf("unknown session %s", root)
	}
	return r.interruptAllInCapture(ctx, &runtimeArg, root)
}

func (r *RuntimeState) interruptAllInCapture(ctx context.Context, runtimeArg *wiretypes.RuntimeProjection, root string) (client.InterruptAllResult, error) {
	kids := verdictsChildren(runtimeArg)
	targets := interruptTargets(root, runtimeArg, kids, func(id string) (wiretypes.SessionVerdict, bool) {
		verdict := runtimeArg.Verdicts.GetShared(id)
		if verdict == nil {
			return wiretypes.SessionVerdict{}, false
		}
		return *verdict, true
	})
	// Each worker owns its own cancellation. Dispatch all targets before
	// waiting for acknowledgements so a leased or slow worker cannot
	// delay cancellation on an unrelated worker.
	results := make([]error, len(targets))
	var dispatched sync.WaitGroup
	for index, id := range targets {
		dispatched.Add(1)
		go func() {
			defer dispatched.Done()
			// A panic while cancelling one target is that target's failure,
			// reported with the others instead of ending the daemon.
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("interrupt panicked", "session_id", id, "panic", p.Error(), "stack", p.Stack)
					results[index] = fmt.Errorf("interrupt panicked: %v", p.Value)
				}
			}()
			if native := runtimeArg.NativeAgents.GetShared(id); native != nil {
				agent := &native.Agent
				worker, err := r.sessionManager.Session(ctx, agent.OwnerSessionID)
				if err != nil {
					results[index] = err
					return
				}
				results[index] = worker.StopBackgroundTask(ctx, "native-agent:"+agent.SessionID)
				return
			}
			results[index] = r.submitTurnInterrupt(ctx, runtimeArg, id, root)
		}()
	}
	dispatched.Wait()
	failures := []wiretypes.DaemonPair[string, string]{}
	for index, err := range results {
		if err != nil {
			failures = append(failures, wiretypes.DaemonPair[string, string]{First: targets[index], Second: err.Error()})
		}
	}
	return client.InterruptAllResult{Requested: uint64(len(targets)), Failures: failures}, nil
}
