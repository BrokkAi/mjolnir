package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementResumeContinuesAfterCancellation(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	newOp := "new"
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseResumingSessions, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: "one"}, {SessionID: "two"}}}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	var calls []string
	resume := func(_ context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		calls = append(calls, c.SessionID)
		if len(calls) == 2 {
			return "failed", context.Canceled
		}
		return "resumed", nil
	}
	if err := state.resumeEc2ReplacementSessions(t.Context(), row, resume); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	saved, err := store.LoadEc2HostReplacement("host")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Phase != core.Ec2ReplacementPhaseResumingSessions || !reflect.DeepEqual(saved.ResumedSessions, map[string]string{"one": "resumed"}) {
		t.Fatalf("unexpected state: %+v", saved)
	}
	resume = func(_ context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		calls = append(calls, c.SessionID)
		return "resumed", nil
	}
	if err := state.resumeEc2ReplacementSessions(t.Context(), *saved, resume); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadEc2HostReplacement("host")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Phase != core.Ec2ReplacementPhaseCleaningOldHost || !reflect.DeepEqual(calls, []string{"one", "two", "two"}) {
		t.Fatalf("state %+v calls %v", saved, calls)
	}
}

func TestEc2ReplacementResumeHandoffLeavesCandidatePending(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	session := runtimeTestSession("one", core.DefaultWorkspaceID, core.SessionStateStopped)
	old := "previous failure"
	session.LastError = &old
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	newOp := "new"
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseResumingSessions, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: "one"}}}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	err := state.resumeEc2ReplacementSessions(t.Context(), row, func(context.Context, core.Ec2ResumeCandidate, string, string, string) (ec2HostResumeOutcome, error) {
		return "failed", core.RefusalPrecondition("a daemon upgrade handoff is waiting").WithCode(core.HandoffRefusalCode)
	})
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("refusal: %v", err)
	}
	saved, err := store.LoadEc2HostReplacement("host")
	if err != nil || saved.Phase != core.Ec2ReplacementPhaseResumingSessions || len(saved.ResumedSessions) != 0 {
		t.Fatalf("row: %+v %v", saved, err)
	}
	persisted, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	got := persisted.Sessions.GetShared("one")
	if got == nil || got.LastError == nil || *got.LastError != old {
		t.Fatalf("session: %+v", got)
	}
}

func TestEc2ReplacementResumeRetriesAfterShutdownRollback(t *testing.T) {
	testReplacementResumeRollback(t, true)
}

func TestEc2ReplacementResumeFailureQueuesNotice(t *testing.T) {
	testReplacementResumeRollback(t, false)
}

func testReplacementResumeRollback(t *testing.T, shutdown bool) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	session := runtimeTestSession("replacement", core.DefaultWorkspaceID, core.SessionStateError)
	session.SetLastFailure(core.SessionFailureTargetMissing, "spot host lost")
	resumeSaveSession(t, &session)
	_, err := store.PublishGeneration(session.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	state := testRuntimeStateLoadingTheStore(t)
	newOp := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	row := core.Ec2HostReplacementRecord{
		TargetName: "host", ReplacementID: "replacement", OldOperation: "old", CompletedNewOperation: &newOp,
		Phase: core.Ec2ReplacementPhaseResumingSessions, StartedAt: session.UpdatedAt, UpdatedAt: session.UpdatedAt,
		SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: session.ID, ExpectedUpdatedAt: session.UpdatedAt}},
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	// Exercise the real lifecycle result channel while simulating provisioning
	// on the replacement host. Only the lifecycle sees shutdown.
	failUpload := true
	resume := func(ctx context.Context, candidate core.Ec2ResumeCandidate, target, replacement, operation string) (ec2HostResumeOutcome, error) {
		control := NewLifecycleControl()
		started, err := state.admitPreparedLifecycle(ctx, candidate.SessionID, lifecycleKindResume,
			lifecycleStartRequest("host-replacement:"+replacement, &session.WorkspaceID, &control), nil,
			func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				c, err := controller.ControllerLoad()
				if err != nil {
					return nil, err
				}
				key := filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
				ssh := core.SshConnection{Host: target, IdentityFile: &key}
				c.Config.Machines[core.MachineID(target)] = core.MachineSsh{SSH: ssh}
				c.Config.Targets[target] = core.TargetTemplateSshPodman{SSH: ssh}
				origin := &hostReplacementResume{replacement, candidate.ExpectedUpdatedAt, operation}
				eligible, err := replacementResumeEligible(&c, id, target, origin)
				if err != nil || !eligible {
					return daemonLifecycleResultDone{idleSkipped: true}, err
				}
				source, err := store.SessionEnvironment(id)
				if err != nil {
					return nil, err
				}
				current := c.State.Sessions.GetMut(id)
				previous := *current
				current.TargetTemplateID = target
				current.State = core.SessionStateProvisioning
				current.LastError = nil
				current.UpdatedAt = "2026-09-03T01:00:00Z"
				if err := store.AcceptResumedSession(current, &store.SessionResumeOptions{RequireVerifiedMirror: true}); err != nil {
					return nil, err
				}
				if failUpload {
					if shutdown {
						control.cancelForShutdown()
					}
					executor := newDaemonStageReportingExecutor(control.executor(), state, id)
					failure, err := c.RollbackFailedResume(ctx, id, &previous, source, false, errors.New("upload interrupted"), executor.ShutdownInterrupted())
					return nil, errors.Join(failure, err)
				}
				current.State = core.SessionStateRunning
				current.Target = core.TargetLocatorSshPodman{Host: target, ContainerID: id, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
				return daemonLifecycleResultDone{}, store.SaveResumedSession(current, nil)
			})
		if err != nil {
			return "failed", err
		}
		return waitHostReplacementResume(ctx, candidate, started, control)
	}
	resumeErr := state.resumeEc2ReplacementSessions(t.Context(), row, resume)
	saved, err := store.LoadEc2HostReplacement(row.TargetName)
	requireNoError(t, err)
	notices, err := store.LoadSessionNotices(session.ID)
	requireNoError(t, err)
	if !shutdown {
		requireNoError(t, resumeErr)
		if saved.ResumedSessions[session.ID] != "failed" || len(notices) != 1 || !strings.HasPrefix(notices[0].Text, lifecycleKindResume.failurePrefix()) {
			t.Fatalf("failed replacement: %+v notices %+v", saved, notices)
		}
		return
	}
	if !errors.Is(resumeErr, core.ErrOperationCancelled) || len(notices) != 0 {
		t.Fatalf("shutdown: %v notices %+v", resumeErr, notices)
	}
	got, err := store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	if saved.Phase != core.Ec2ReplacementPhaseResumingSessions || len(saved.ResumedSessions) != 0 ||
		got.State != core.SessionStateError || got.Target != nil || got.UpdatedAt != session.UpdatedAt ||
		!reflect.DeepEqual(got.LastError, session.LastError) || !reflect.DeepEqual(got.LastFailure, session.LastFailure) {
		t.Fatalf("interrupted replacement: %+v session %+v", saved, got)
	}
	failUpload = false
	requireNoError(t, state.resumeEc2ReplacementSessions(t.Context(), *saved, resume))
	saved, err = store.LoadEc2HostReplacement(row.TargetName)
	requireNoError(t, err)
	got, err = store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	if saved.Phase != core.Ec2ReplacementPhaseCleaningOldHost || saved.ResumedSessions[session.ID] != "resumed" ||
		got.State != core.SessionStateRunning || got.Target == nil {
		t.Fatalf("retry: %+v session %+v", saved, got)
	}
}
