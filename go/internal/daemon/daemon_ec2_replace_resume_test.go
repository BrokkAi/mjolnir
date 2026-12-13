package daemon

import (
	"context"
	"errors"
	"reflect"
	"testing"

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
