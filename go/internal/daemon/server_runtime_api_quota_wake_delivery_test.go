package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// #1916: a deferred quota recovery reported the claimed parent wake as failed on the weekly limit.
func TestQuotaRecoveryHoldsTheClaimedParentWakeUntilItAbstains(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const (
		key     = "subagent-message-12345678"
		weekly  = "You've hit your weekly limit · resets Dec 9, 11pm (UTC)"
		notice  = "quota exhausted; no reset time is known"
		command = "mailbox-wake-12345678"
	)
	storeParentAndChild(t, "child-1")
	view := continuationTestView("child-1", false)
	snapshot := view.Snapshot
	snapshot.Materialized = core.MaterializedSessionEmpty("child-1")
	turn := finishedTurnOutcome(command)
	four, five := uint64(4), uint64(5)
	turn.AcceptedOrdinal, turn.TurnStartPosition, turn.CompletedOrdinal = &four, &five, 6
	turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.QuotaStopReason}
	code := "usageLimitExceeded"
	turn.Diagnostic = &core.TurnDiagnostic{Message: weekly, Code: &code}
	snapshot.Materialized.AppliedEventOrdinal = turn.CompletedOrdinal
	snapshot.Materialized.AppliedEventDigest = fmt.Sprintf("%064x", turn.CompletedOrdinal)
	snapshot.Materialized.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&snapshot.Materialized); err != nil {
		t.Fatal(err)
	}
	from, digest, _, err := store.MaterializedEventFrontier("child-1")
	if err != nil {
		t.Fatal(err)
	}
	generation, err := store.ReadProjectionGeneration("child-1")
	if err != nil {
		t.Fatal(err)
	}
	mutation := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventAccepted{EventKey: key, FromParent: true, Ordinal: 4},
		core.MaterializedMailboxDeliveryEventClaimedByCommand{EventKeys: []string{key}, CarrierCommandID: command, Path: core.ProjectedMailboxPathWake, Ordinal: 4},
	}}
	if _, err := store.ApplyProjectionEvent("child-1", generation, from+1, digest, strings.Repeat("2", 64), &mutation); err != nil {
		t.Fatal(err)
	}
	assessment := core.TurnAssessmentPending(turn.CommandID, turn.CompletedOrdinal, turn.CompletedAtMs, core.CompletionEvidenceBounded(core.QuotaStopReason, turn.Diagnostic))
	action := core.AssessmentActionRecoverQuota
	assessment.Action = &action
	assessment.Status = core.StatusDeferred
	snapshot.Operational.Mut().Assessment = &assessment
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "child-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	delivery := func() store.ProjectedMailboxDelivery {
		t.Helper()
		_, _, deliveries, err := backend.childSnapshotsWithDeliveries(t.Context(), []string{"child-1"}, nil)
		if err != nil || len(deliveries["child-1"]) != 1 || deliveries["child-1"][0].EventKey != key {
			t.Fatalf("deliveries = %#v, %v", deliveries, err)
		}
		return deliveries["child-1"][0]
	}
	// The recovery has not decided yet: the wake is still in flight.
	if got := delivery(); got.Status != core.ProjectedMailboxStatusSent || got.Reason != nil {
		t.Errorf("deferred delivery status = %s, reason %v; want sent, none", got.Status, got.Reason)
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	if events, err := store.PendingMailboxEvents(10); err != nil || len(events) != 0 {
		t.Fatalf("deferred reports = %#v, %v", events, err)
	}

	// It abstained with no timer: the failure and its notice stand.
	assessment.Status = core.StatusAssessed
	snapshot.Operational.Mut().Continuation.QuotaRecovery = &core.QuotaRecovery{UserCommandID: command, CompletedCommandID: command, ProfileID: "profile", Notice: notice}
	if got := delivery(); got.Status != core.ProjectedMailboxStatusFailed || got.Reason == nil || *got.Reason != weekly {
		t.Fatalf("resolved delivery status = %s, reason %v; want failed, %q", got.Status, got.Reason, weekly)
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 1 {
		t.Fatalf("resolved reports = %#v, %v", events, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	report := event.Body.(core.MailboxEventBodySubagentFinished).Report
	if report.State != "failed" || report.Output == nil || *report.Output != notice {
		t.Fatalf("resolved report = %#v", report)
	}
	if len(report.MessageDeliveries) != 1 || !strings.Contains(string(report.MessageDeliveries[0]), `"failed"`) {
		t.Fatalf("report deliveries = %s", report.MessageDeliveries)
	}
}
