package sessionruntime

import (
	"context"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func startParkedMove(t *testing.T, stage string) {
	t.Helper()
	const id = core.LeasedRelaySession
	ctx := context.Background()
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil || session == nil {
		t.Fatalf("session: %v", err)
	}
	session.State = core.SessionStateParked
	session.Checkpoint = nil
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	operation := core.MoveOperation{
		OperationID: "parked-move",
		Selection:   core.MoveSelection{SessionID: id},
		Phase:       core.MovePhaseDestinationStarting,
		InPlace:     true,
		Queue:       core.ResumeQueueDispositionStart,
	}
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	owner, err := store.WorkerTestPermit(ctx, id, "wake parked Move")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	scoped := owner.ScopeBlocking(ctx)
	destination := *session
	destination.LastProfile = "destination"
	if err := owner.BeginUnpark(scoped, session.Target, &destination, nil, &core.ParkedMoveCut{Cursor: core.RelayCursor{Digest: core.RelayEventGenesisDigest}}); err != nil {
		t.Fatal(err)
	}
	if stage == "source" {
		return
	}
	if err := owner.SettleDeadRestart(scoped, session.Target); err != nil {
		t.Fatal(err)
	}
	if err := owner.BeginRestart(scoped, session.Target, core.WorkerBuildID()); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
		if err := store.AdvanceWorkerRestart(scoped, id, owner.BootID(), phase); err != nil {
			t.Fatal(err)
		}
	}
	if stage == "retired" {
		if err := owner.SettleDeadRestart(scoped, session.Target); err != nil {
			t.Fatal(err)
		}
	}
}

type parkedMoveRecord struct {
	session  *core.SessionRecord
	move     *core.MoveOperation
	boot     *store.WorkerRestartIntent
	starting string
	ownsBoot bool
}

func loadParkedMoveRecord(t *testing.T) parkedMoveRecord {
	t.Helper()
	const id = core.LeasedRelaySession
	var r parkedMoveRecord
	var err error
	if r.session, err = store.LoadSessionRecord(id); err != nil {
		t.Fatal(err)
	}
	if r.move, err = store.LoadMoveOperation(id); err != nil {
		t.Fatal(err)
	}
	if r.boot, err = store.LoadWorkerRestart(id); err != nil {
		t.Fatal(err)
	}
	if r.starting, err = store.StartingParkedMoveID(id); err != nil {
		t.Fatal(err)
	}
	if r.ownsBoot, err = store.ParkedMoveOwnsBoot(id); err != nil {
		t.Fatal(err)
	}
	return r
}

// missingContainerFixture recovers a session whose container is in
// containerState ("" is absent). A borrowed container belongs to another
// session.
func missingContainerFixture(t *testing.T, containerState string, borrowed bool) *ownedRecoveryFixture {
	t.Helper()
	plan := sessiontypes.WorkerRecoveryPlan{
		Target:        recoveryPodmanTarget(t, containerState),
		LivenessProbe: smControlPlan(recoverySpec("false", "")),
		Restart:       recoveryRestartPlan("must not restart", recoverySpec("false", "")),
	}
	owner := core.LeasedRelaySession
	if borrowed {
		owner = "parent-session"
	}
	name, err := core.ResourceName(owner)
	if err != nil {
		t.Fatal(err)
	}
	podman := core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	if borrowed {
		podman.BorrowedFrom = &owner
	}
	plan.SourceTarget = podman
	return newOwnedRecoveryFixture(t, plan)
}

// All three stages must leave a retryable destination, including when
// the container engine reports an interrupted removal.
func TestSessionActorFailsAParkedMoveWhoseContainerIsGone(t *testing.T) {
	for _, stage := range []string{"source", "replacement", "retired"} {
		for _, containerState := range []string{"", "removing"} {
			t.Run(stage+containerState, func(t *testing.T) {
				if !ownedRecoveryChild(t) {
					return
				}
				fixture := missingContainerFixture(t, containerState, false)
				startParkedMove(t, stage)
				before := loadParkedMoveRecord(t)
				if before.starting == "" {
					t.Fatalf("fixture did not start a parked Move: %+v", before)
				}
				outcome, err := fixture.run(true)
				if err != nil {
					t.Fatal(err)
				}
				if outcome.Kind != WorkerRecoveryOutcomeKindHarnessStartupFailed || outcome.TargetMissing != "" {
					t.Errorf("outcome = %+v, want the committed failure", outcome)
				}
				after := loadParkedMoveRecord(t)
				if after.session.State != core.SessionStateError || after.session.LastProfile != "destination" || !after.session.HasResumeSource(nil) || after.session.LastError == nil {
					t.Errorf("session = %s %v, want Error with a reason", after.session.State, after.session.LastError)
				}
				if after.boot != nil || after.starting != "" || after.ownsBoot {
					t.Errorf("pending start survived: %+v", after)
				}
				if after.move == nil || after.move.OperationID != before.move.OperationID || after.move.Phase != core.MovePhaseFailed || after.move.Error == nil || *after.move.Error == "" {
					t.Errorf("Move = %+v, want the same Move Failed with a reason", after.move)
				}
			})
		}
	}
}

func TestSessionActorLeavesAParkedMoveItDidNotObserveGone(t *testing.T) {
	for _, change := range []string{"borrowed container", "record changed"} {
		t.Run(change, func(t *testing.T) {
			if !ownedRecoveryChild(t) {
				return
			}
			borrowed := change == "borrowed container"
			fixture := missingContainerFixture(t, "", borrowed)
			var observed MissingTargetObservation
			fixture.missingTarget = func(_ context.Context, _ string, obs MissingTargetObservation) (bool, func(), error) {
				observed = obs
				return true, nil, nil
			}
			startParkedMove(t, "source")
			want := WorkerRecoveryOutcomeKindTargetMissing
			if !borrowed {
				want = WorkerRecoveryOutcomeKindSuppressed
				// A concurrent change lands between the actor's read of the
				// record and its look at the container.
				fixture.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
					return changeSessionBeforeContainerCheck{executor, t}
				}
			}
			before := loadParkedMoveRecord(t)
			outcome, err := fixture.run(true)
			if err != nil || outcome.Kind != want {
				t.Fatalf("outcome = %+v, %v; want %v", outcome, err, want)
			}
			if borrowed && observed != (MissingTargetObservation{Detail: outcome.TargetMissing, ObservedRevision: before.session.UpdatedAt}) {
				t.Fatalf("missing target observation = %+v", observed)
			}
			after := loadParkedMoveRecord(t)
			if !borrowed {
				before.session = after.session
			}
			if !reflect.DeepEqual(after, before) {
				t.Errorf("recovery changed the Move: %+v, want %+v", after, before)
			}
		})
	}
}

type changeSessionBeforeContainerCheck struct {
	core.CancellableProcessExecutor
	t *testing.T
}

func (e changeSessionBeforeContainerCheck) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "check test target" {
		session, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
		if err != nil || session == nil {
			e.t.Errorf("session: %v", err)
		} else {
			session.UpdatedAt = "2026-12-28T00:00:00Z"
			if err := store.SaveSession(session); err != nil {
				e.t.Error(err)
			}
		}
	}
	return e.CancellableProcessExecutor.Execute(command)
}
