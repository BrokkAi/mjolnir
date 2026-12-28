// Port of the lifecycle and view ownership tests of
// mj-daemon/src/daemon/tests.rs lines 14439-14611 (dmn-t, slice D8):
// `late_stage_callbacks_cannot_change_a_replacement_lifecycle`,
// `a_late_worker_view_cannot_recreate_a_deleted_session`,
// `a_session_without_a_relay_actor_has_no_runtime_view`,
// `completed_lifecycle_retention_does_not_grow_with_history` and
// `move_destination_ownership_is_typed_and_survives_cancellation`.

package daemon

import (
	"context"
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestLateStageCallbacksCannotChangeAReplacementLifecycle(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx := t.Context()
	firstRelease := make(chan struct{})
	first, err := state.startOrJoinLifecycle(ctx, "same-session", lifecycleKindCreate, closeTestWaiter(firstRelease))
	if err != nil {
		t.Fatal(err)
	}
	old := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "stage-only test"}, state, "same-session")
	close(firstRelease)
	if _, err := runtimeStateWaitLifecycleResult(ctx, first); err != nil {
		t.Fatal(err)
	}
	core.NotifySessionNotice(&old, l10n.Msg("already completed"))
	secondRelease := make(chan struct{})
	second, err := state.startOrJoinLifecycle(ctx, "same-session", lifecycleKindResume, closeTestWaiter(secondRelease))
	if err != nil {
		t.Fatal(err)
	}
	current := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "stage-only test"}, state, "same-session")
	cloning := core.ProvisionStage{Kind: core.ProvisionStageCloning}
	old.StageStarted(cloning)
	old.NotifyNotice(l10n.Msg("obsolete operation"))
	core.NotifySessionNotice(&old, l10n.Msg("obsolete cleanup"))
	if notices := resumeNoticeTexts(state); len(notices) != 0 {
		t.Fatalf("a late callback published a session notice: %q", notices)
	}
	active := state.ActiveLifecycles()
	if len(active) == 0 {
		t.Fatal("the replacement lifecycle is not listed")
	}
	if len(active[0].ActiveStages) != 0 {
		t.Fatalf("a late stage start changed the replacement: %+v", active[0].ActiveStages)
	}
	if active[0].Notice != nil {
		t.Fatalf("a late notice changed the replacement: %q", *active[0].Notice)
	}
	current.StageStarted(cloning)
	current.NotifyNotice(l10n.Msg("Waiting for %s", "worker-1"))
	metadata := wiretypes.RuntimeMetadata{Lifecycles: state.ActiveLifecycles()}
	frame := wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameDelta, Changes: &wiretypes.RuntimeDelta{Metadata: &metadata}}
	for _, tc := range []struct {
		language l10n.Language
		want     string
	}{{"fr", "En attente de worker-1"}, {"es", "Esperando worker-1"}, {"en", "Waiting for worker-1"}} {
		got := frame.In(l10n.For(tc.language)).Changes.Metadata.Lifecycles[0].Notice
		if got == nil {
			t.Fatal("missing lifecycle notice")
		}
		if *got != tc.want {
			t.Errorf("%s: lifecycle notice = %q, want %q", tc.language, *got, tc.want)
		}
		if *metadata.Lifecycles[0].Notice != "Waiting for worker-1" {
			t.Fatal("localization changed the shared publication")
		}
	}
	old.StageFinished(cloning)
	active = state.ActiveLifecycles()
	if len(active) == 0 {
		t.Fatal("the replacement lifecycle is not listed")
	}
	if len(active[0].ActiveStages) != 1 {
		t.Fatalf("active stages = %+v, want the replacement's one stage", active[0].ActiveStages)
	}
	close(secondRelease)
	if _, err := runtimeStateWaitLifecycleResult(ctx, second); err != nil {
		t.Fatal(err)
	}
}

func TestALateWorkerViewCannotRecreateADeletedSession(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx := t.Context()
	insertTestSession(state, runtimeTestSession("session-1", "workspace", core.SessionStateRunning))
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{"session-1": {}})
		return struct{}{}
	})
	if err := state.publishSession(ctx, "session-1", readyStartupView()); err != nil {
		t.Fatal(err)
	}
	if !lifecycleOwnershipHasView(state, "session-1") {
		t.Fatal("the published view is missing")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Remove("session-1")
			return nil
		})
		return struct{}{}
	})
	if lifecycleOwnershipHasView(state, "session-1") {
		t.Fatal("the deleted session kept its view")
	}
	if err := state.publishSession(ctx, "session-1", readyStartupView()); err != nil {
		t.Fatal(err)
	}
	if lifecycleOwnershipHasView(state, "session-1") {
		t.Fatal("a late view recreated the deleted session")
	}
}

// lifecycleOwnershipHasView is `state.owner().sessions.contains_key(id)`.
func lifecycleOwnershipHasView(state *RuntimeState, sessionID string) bool {
	return withOwner(state, func(owner *runtimeStateOwner) bool {
		return owner.sessions.ContainsKey(sessionID)
	})
}

// A retired relay actor publishes no final view. Removing its session from
// the manager's targets must drop the view it left, and a view it sends late
// must not bring it back, so no client keeps a live-looking stopped session.
//
// Hard-won: 8b3a7286: a failed Move left the TUI unable to open a session because actor and feed ownership disagreed.
func TestASessionWithoutARelayActorHasNoRuntimeView(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	ctx := t.Context()
	state := testRuntimeState(t)
	insertTestSession(state, runtimeTestSession("session-1", "workspace", core.SessionStateRunning))
	if err := state.publishSession(ctx, "session-1", readyStartupView()); err != nil {
		t.Fatal(err)
	}
	if lifecycleOwnershipHasView(state, "session-1") {
		t.Fatal("a view arrived before its actor was installed")
	}

	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{"session-1": {}})
		return struct{}{}
	})
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	if first := replica.Projection.Sessions.GetShared("session-1"); first == nil || first.Connected || first.Operational != nil || first.Error != nil {
		t.Fatalf("expected a connecting session before the first relay response, got %+v", first)
	}
	live := readyStartupView()
	materialized := &live.Snapshot.Materialized
	lastActivity := int64(7_777)
	materialized.LastActivityAtMs = &lastActivity
	lastText := int64(6_000)
	materialized.LastMessageAtMs = &lastText
	materialized.QueuedPrompts = append(materialized.QueuedPrompts, core.MaterializedQueuedPrompt{
		CommandID:       "queued",
		Kind:            core.QueuedCommandKindPrompt{},
		Content:         []any{map[string]any{"type": "text", "text": "queued prompt"}},
		QueuedAtMs:      7_777,
		AcceptedOrdinal: nil,
	})
	if err := state.publishSession(ctx, "session-1", live); err != nil {
		t.Fatal(err)
	}
	feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), false))
	if view := replica.Projection.Sessions.GetShared("session-1"); view == nil || view.Operational == nil {
		t.Fatal("the live session is missing from the replica")
	}
	cursor := feedCursor(&replica)

	if !withOwner(state, func(owner *runtimeStateOwner) bool {
		return owner.installRelaySessions(map[string]struct{}{})
	}) {
		t.Fatal("retiring the actor did not drop its view")
	}
	state.publishRevision()
	feedApply(t, &replica, feedMustChanges(t, state, cursor, false))
	if replica.Projection.Sessions.ContainsKey("session-1") {
		t.Fatal("the retired actor's session is still in the replica")
	}
	if policies := withOwner(state, func(owner *runtimeStateOwner) int { return len(owner.backgroundPolicies) }); policies != 0 {
		t.Fatalf("background policies = %d, want none", policies)
	}

	if err := state.publishSession(ctx, "session-1", readyStartupView()); err != nil {
		t.Fatal(err)
	}
	capture, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	retained := capture.Sessions.GetShared("session-1")
	if retained == nil {
		t.Fatal("the session has no retained projection")
	}
	if !retained.MaterializedOnly {
		t.Fatal("the retained projection is not materialized only")
	}
	if retained.Operational != nil {
		t.Fatal("the retained projection kept an operational state")
	}
	if retained.Materialized == nil {
		t.Fatal("the retained projection has no materialized session")
	}
	kept := retained.Materialized.Get()
	if kept.LastActivityAtMs == nil || *kept.LastActivityAtMs != 7_777 {
		t.Fatalf("last activity = %v, want 7777", kept.LastActivityAtMs)
	}
	if kept.LastMessageAtMs == nil || *kept.LastMessageAtMs != 6_000 {
		t.Fatalf("last agent text = %v, want 6000", kept.LastMessageAtMs)
	}
	if len(kept.QueuedPrompts) == 0 || kept.QueuedPrompts[0].Text != "queued prompt" {
		t.Fatalf("queued prompts = %+v, want the queued prompt", kept.QueuedPrompts)
	}
}

func TestCompletedLifecycleRetentionDoesNotGrowWithHistory(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx := t.Context()
	done := func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		return daemonLifecycleResultDone{}, nil
	}
	for index := range 300 {
		result, err := state.startOrJoinLifecycle(ctx, fmt.Sprintf("session-%d", index), lifecycleKindCreate, done)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runtimeStateWaitLifecycleResult(ctx, result); err != nil {
			t.Fatal(err)
		}
	}
	retained := withOwner(state, func(owner *runtimeStateOwner) int { return len(owner.lifecycle) })
	if retained != 256 {
		t.Fatalf("retained lifecycles = %d, want 256", retained)
	}
	if active := state.ActiveLifecycles(); len(active) != 0 {
		t.Fatalf("active lifecycles = %+v, want none", active)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if _, ok := owner.lifecycle["session-299"]; !ok {
			t.Fatal("the latest completed lifecycle was dropped")
		}
		if _, ok := owner.lifecycle["session-0"]; ok {
			t.Fatal("the oldest completed lifecycle is still retained")
		}
		return struct{}{}
	})
}

func TestMoveDestinationOwnershipIsTypedAndSurvivesCancellation(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	insertTestSession(state, runtimeTestSession("moving", "workspace", core.SessionStateRunning))
	_, result := async.NewWatch[*lifecycleResult](nil)
	_, acceptance := async.NewWatch(&async.Result[struct{}]{})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.containerReservations["moving"] = containerCapacityReservation{placement: core.ContainerPlacement{MachineFingerprint: "destination"}}
		owner.lifecycle["moving"] = &activeLifecycle{
			origin:                core.LifecycleOriginPerson,
			acceptance:            acceptance,
			moveOperationID:       nil,
			restartIntent:         nil,
			upgradeWork:           async.NewMutex[*core.UpgradeWork](nil),
			phase:                 lifecyclePhaseExecuting{},
			operationID:           "current",
			control:               NewLifecycleControl(),
			kind:                  lifecycleKindMove,
			startedAtEpochSeconds: 1,
			activeStages: map[core.ProvisionStage]struct {
				V0 int
				V1 uint64
			}{},
			progress:          newLifecycleProgress(),
			resumeWorkspaceID: nil,
			resumeDestination: nil,
			notice:            nil,
			requestKey:        nil,
			moveGuard:         nil,
			result:            result,
		}
		return struct{}{}
	})
	owned := func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool { return owner.workerIsOwned("moving") })
	}
	state.setLifecycleNotice("moving", "current", l10n.Msg("Preparing destination"))
	if owned() {
		t.Fatal("the worker is owned before a destination is reserved")
	}
	if fingerprint := state.reserveMoveDestination("moving", "obsolete"); fingerprint != "" || owned() {
		t.Fatal("an obsolete operation reserved the destination")
	}
	if fingerprint := state.reserveMoveDestination("moving", "current"); fingerprint != "destination" || !owned() {
		t.Fatal("the current operation did not reserve the destination")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle["moving"].requestCancel("moving", "test cancellation")
		return struct{}{}
	})
	if !owned() {
		t.Fatal("a cancellation released the reserved destination")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle["moving"].phase = lifecyclePhaseCompleted{value: lifecycleResult{Value: daemonLifecycleResultDone{}}}
		return struct{}{}
	})
	if owned() {
		t.Fatal("a completed Move still owns the worker")
	}
}
