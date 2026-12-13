package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementFencingSpendCap(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "0123456789abcdef0123456789abcdef", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: now.Format(time.RFC3339Nano), UpdatedAt: now.Format(time.RFC3339Nano), ReapTimestamps: []string{now.Add(-time.Minute).Format(time.RFC3339Nano), now.Add(-2 * time.Minute).Format(time.RFC3339Nano)}}
	if _, claimed, err := store.ClaimEc2HostReplacement(row); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	// Claim constructs the lineage itself; save the prior reaps as a fencing update.
	row, _, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(r *core.Ec2HostReplacementRecord) error {
		r.ReapTimestamps = []string{now.Add(-time.Minute).Format(time.RFC3339Nano), now.Add(-2 * time.Minute).Format(time.RFC3339Nano)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	var notice string
	got, next, err := runEc2ReplacementFencingPhase(context.Background(), state, row, ec2FencingDeps{recordsRoot: t.TempDir(), nowFunc: func() time.Time { return now }, notify: func(s string) { notice = s }})
	if err != nil || next || got.Phase != core.Ec2ReplacementPhasePaused {
		t.Fatalf("phase=%s next=%v err=%v", got.Phase, next, err)
	}
	if got.LastError == nil || !strings.Contains(*got.LastError, "mj ec2 destroy host") || notice != *got.LastError {
		t.Fatalf("last_error=%v notice=%q", got.LastError, notice)
	}
}
