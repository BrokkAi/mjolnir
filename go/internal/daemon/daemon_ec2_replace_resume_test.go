package daemon

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func claimResumeBatch(t *testing.T, ids ...string) core.Ec2HostReplacementRecord {
	t.Helper()
	newOp := "new"
	row := core.Ec2HostReplacementRecord{
		TargetName: "host", ReplacementID: "replacement", OldOperation: "old", CompletedNewOperation: &newOp,
		Phase: core.Ec2ReplacementPhaseResumingSessions, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	for _, id := range ids {
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateError)
		previous := "previous failure"
		session.LastError = &previous
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		row.SessionsToResume = append(row.SessionsToResume, core.Ec2ResumeCandidate{SessionID: id, ExpectedUpdatedAt: session.UpdatedAt})
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return row
}

func checkResumeBatch(t *testing.T, phase core.Ec2HostReplacementPhase, outcomes map[string]string) core.Ec2HostReplacementRecord {
	t.Helper()
	saved, err := store.LoadEc2HostReplacement("host")
	if err != nil || saved == nil || saved.Phase != phase || !maps.Equal(saved.ResumedSessions, outcomes) {
		t.Fatalf("want phase %s, outcomes %v, got %+v, err %v", phase, outcomes, saved, err)
	}
	return *saved
}

func TestEc2ReplacementResumeContinuesAfterCancellation(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "one", "two")
	row.SessionsToResume = append(row.SessionsToResume, row.SessionsToResume[0])
	var mu sync.Mutex
	calls := make(map[string]int)
	resume := func(_ context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[c.SessionID]++
		if c.SessionID == "two" && calls[c.SessionID] == 1 {
			return "failed", context.Canceled
		}
		return "resumed", nil
	}
	if err := state.resumeEc2ReplacementSessions(t.Context(), row, resume); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	saved := checkResumeBatch(t, core.Ec2ReplacementPhaseResumingSessions, map[string]string{"one": "resumed"})
	if err := state.resumeEc2ReplacementSessions(t.Context(), saved, resume); err != nil {
		t.Fatal(err)
	}
	checkResumeBatch(t, core.Ec2ReplacementPhaseCleaningOldHost, map[string]string{"one": "resumed", "two": "resumed"})
	if !maps.Equal(calls, map[string]int{"one": 1, "two": 2}) {
		t.Fatalf("calls %v", calls)
	}
}

func TestEc2ReplacementResumeHandoffLeavesCandidatePending(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "one", "two", "three")
	var calls atomic.Int32
	err := state.resumeEc2ReplacementSessions(t.Context(), row, func(context.Context, core.Ec2ResumeCandidate, string, string, string) (ec2HostResumeOutcome, error) {
		calls.Add(1)
		return "failed", core.RefusalPrecondition("a daemon upgrade handoff is waiting").WithCode(core.HandoffRefusalCode)
	})
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("refusal: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls %d", calls.Load())
	}
	checkResumeBatch(t, core.Ec2ReplacementPhaseResumingSessions, nil)
	persisted, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range row.SessionsToResume {
		if got := persisted.Sessions.GetShared(c.SessionID); got == nil || got.LastError == nil || *got.LastError != "previous failure" {
			t.Fatalf("session: %+v", got)
		}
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
					failure, err := c.RollbackFailedResume(ctx, id, &previous, source, false, errors.New("upload interrupted"), executor.ShutdownInterrupted(), func(words l10n.Message) { core.NotifySessionNotice(&executor, words) })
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

// All eight restores must overlap before any can settle through the real writer.
func TestEc2ReplacementResumeParallelSettlements(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "a", "b", "c", "d", "e", "f", "g", "h")
	var entered atomic.Int32
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := state.resumeEc2ReplacementSessions(ctx, row, func(ctx context.Context, _ core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		if int(entered.Add(1)) == len(row.SessionsToResume) {
			close(release)
		}
		select {
		case <-release:
			return "resumed", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	if err != nil {
		t.Fatalf("parallel resume (%d entered): %v", entered.Load(), err)
	}
	want := make(map[string]string)
	for _, c := range row.SessionsToResume {
		want[c.SessionID] = "resumed"
	}
	checkResumeBatch(t, core.Ec2ReplacementPhaseCleaningOldHost, want)
}

func TestEc2ReplacementResumeFailureIsolated(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "one", "two", "three", "four")
	err := state.resumeEc2ReplacementSessions(t.Context(), row, func(ctx context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		switch c.SessionID {
		case "one":
			return "resumed", ctx.Err()
		case "two":
			return "skipped", ctx.Err()
		case "three":
			return "", errors.New("restore failed")
		default:
			panic("broken restore")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	checkResumeBatch(t, core.Ec2ReplacementPhaseCleaningOldHost, map[string]string{"one": "resumed", "two": "skipped", "three": "failed", "four": "failed"})
	persisted, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	for id, failure := range map[string]string{"three": "restore failed", "four": "session resume panicked: broken restore"} {
		if got := persisted.Sessions.GetShared(id); got == nil || got.LastError == nil || *got.LastError != "Automatic resume failed: "+failure {
			t.Fatalf("failure for %s: %+v", id, got)
		}
	}
}

func TestEc2ReplacementResumeSettlementErrorsPreserveSiblings(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "one", "two", "three")
	// Two distinct invalid outcomes expose a dropped result in any arrival order.
	err := state.resumeEc2ReplacementSessions(t.Context(), row, func(_ context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		if c.SessionID == "three" {
			return "resumed", nil
		}
		return ec2HostResumeOutcome("invalid-" + c.SessionID), nil
	})
	checkResumeBatch(t, core.Ec2ReplacementPhaseResumingSessions, map[string]string{"three": "resumed"})
	if err == nil || !strings.Contains(err.Error(), "invalid-one") || !strings.Contains(err.Error(), "invalid-two") {
		t.Fatalf("expected both settlement errors, got %v", err)
	}
}

func TestEc2ReplacementResumeCancellationDrainsWorkers(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "one", "two")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	blocked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- state.resumeEc2ReplacementSessions(ctx, row, func(ctx context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
			if c.SessionID == "one" {
				// Cancel just as the restore succeeds, before the collector sees its result.
				cancel()
				return "resumed", nil
			}
			<-ctx.Done()
			close(blocked)
			<-release
			return "", ctx.Err()
		})
	}()
	if err := finishResumeBatch(t, blocked, release, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	saved := checkResumeBatch(t, core.Ec2ReplacementPhaseResumingSessions, map[string]string{"one": "resumed"})
	err := state.resumeEc2ReplacementSessions(t.Context(), saved, func(_ context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
		if c.SessionID != "two" {
			t.Errorf("unexpected retry of %s", c.SessionID)
		}
		return "resumed", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	checkResumeBatch(t, core.Ec2ReplacementPhaseCleaningOldHost, map[string]string{"one": "resumed", "two": "resumed"})
}

func TestEc2ReplacementResumePhaseChangeDrainsWorkers(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	row := claimResumeBatch(t, "one", "two")
	blocked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- state.resumeEc2ReplacementSessions(t.Context(), row, func(_ context.Context, c core.Ec2ResumeCandidate, _, _, _ string) (ec2HostResumeOutcome, error) {
			if c.SessionID == "one" {
				_, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(current *core.Ec2HostReplacementRecord) error {
					current.Phase = core.Ec2ReplacementPhaseCancelled
					return nil
				})
				if err != nil || !changed {
					t.Errorf("cancel replacement: %v %v", changed, err)
				}
				close(blocked)
				return "resumed", nil
			}
			<-release
			return "skipped", nil
		})
	}()
	if err := finishResumeBatch(t, blocked, release, done); err != nil {
		t.Fatal(err)
	}
	checkResumeBatch(t, core.Ec2ReplacementPhaseCancelled, nil)
}

// Hold the last worker through the interruption so an early return is observable.
func finishResumeBatch(t *testing.T, blocked <-chan struct{}, release chan struct{}, done <-chan error) error {
	t.Helper()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("resume did not reach interruption")
	}
	select {
	case err := <-done:
		close(release)
		t.Fatalf("runner returned with a restore outstanding: %v", err)
	case <-time.After(100 * time.Millisecond):
		close(release)
	}
	return waitForResult(t, done, "resume batch")
}
