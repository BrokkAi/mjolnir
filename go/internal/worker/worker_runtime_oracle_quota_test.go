package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestChildLaunchConfigRecoversOracleQuotaButNotReviewerQuota(t *testing.T) {
	for _, test := range []struct {
		kind     core.SubagentKind
		recovers bool
	}{
		{core.SubagentKindWorker, true},
		{core.SubagentKindOracle, true},
		{core.SubagentKindReviewer, false},
	} {
		t.Run(string(test.kind), func(t *testing.T) {
			relay := continuationOpen(t, t.TempDir())
			config := core.WorkerLaunchConfig{SubagentKind: &test.kind}
			initializeChildQuotaRecovery(relay, &config)
			relay.snapshot.ManagedSubagent = true
			submitRelay(relay, "user-request", prompt("Implement"))
			if _, err := relay.ClaimPendingCommands(true); err != nil {
				t.Fatal(err)
			}
			if _, err := relay.RecordCommandCompleted("user-request", core.RelayCommandOutcomePrompt{StopReason: "QuotaLimit"}); err != nil {
				t.Fatal(err)
			}
			verdictPrepare(t, relay)
			assessment := relay.snapshot.Assessment
			if assessment == nil {
				t.Fatal("quota completion has no assessment")
			}
			if test.recovers {
				if assessment.Action == nil || *assessment.Action != core.AssessmentActionRecoverQuota ||
					assessment.Status != core.StatusDeferred || assessment.Reason != "quota_resolution_required" {
					t.Fatalf("assessment = %#v", assessment)
				}
				if pending, ok := relay.PendingRepliedVerdict(); ok || pending.Turn != nil {
					t.Fatalf("locally recovered quota still awaits a verdict: %#v, %v", pending, ok)
				}
				return
			}
			if assessment.Action != nil || assessment.Status != core.StatusSuperseded || assessment.Reason != "managed_subagent" {
				t.Fatalf("reviewer assessment = %#v", assessment)
			}
		})
	}
}
