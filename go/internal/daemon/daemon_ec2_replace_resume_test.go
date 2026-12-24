package daemon

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
