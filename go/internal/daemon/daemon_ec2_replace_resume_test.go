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
