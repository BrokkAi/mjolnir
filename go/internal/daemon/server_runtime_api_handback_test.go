package daemon

import (
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func handbackBackend() (*ApiBackend, *parkingTestExports) {
	backend, _ := legacyInterruptBackend(true)
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend.exports = exports
	return backend, exports
}
func TestDelayedHandbackUsesWorkerOriginInsteadOfCurrentTurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, exports := handbackBackend()
	origin := "original-turn"
	request := core.SubagentToolRequest{OriginatingCommandID: &origin, RequestID: "delayed-report", CreatedAtMs: 1, Action: core.SubagentToolActionHandback{Message: "original report"}}
	exports.reviewUnknown.Store(true)
	if _, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil); err == nil {
		t.Fatal("unknown review accepted handback")
	}
	prepared, result, err := store.LoadDelegation("child-1", "delayed-report")
	if err != nil || prepared == nil || result != nil {
		t.Fatalf("delegation = %#v, %#v, %v", prepared, result, err)
	}
	exports.reviewUnknown.Store(false)
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError {
		t.Fatalf("response = %#v, %v", response, err)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Handback == nil || report.Handback.CommandID != "original-turn" {
		t.Fatalf("report = %#v", report)
	}
}
func TestHarnessHandbackUsesWorkerTurnIdentity(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, _ := handbackBackend()
	origin := "harness-turn-7"
	request := core.SubagentToolRequest{OriginatingCommandID: &origin, RequestID: "delayed-report", CreatedAtMs: 1, Action: core.SubagentToolActionHandback{Message: "original report"}}
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError {
		t.Fatalf("response = %#v, %v", response, err)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Handback == nil || report.Handback.CommandID != "harness-turn-7" {
		t.Fatalf("report = %#v", report)
	}
	session := core.MaterializedSessionEmpty("child-1")
	session.AppliedEventOrdinal = 9
	session.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	outcome := finishedTurnOutcome("harness-turn-7")
	outcome.AcceptedOrdinal = nil
	start := uint64(7)
	outcome.TurnStartPosition = &start
	outcome.CompletedOrdinal = 9
	session.LastTurnOutcome = &outcome
	if err := store.SaveMaterializedSession(&session); err != nil {
		t.Fatal(err)
	}
	snapshots, err := store.LoadChildProgressSnapshots([]string{"child-1"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := snapshots["child-1"]
	progress := childProgressFromSnapshot(&snapshot, &core.Liveness{Known: true})
	if _, ok := progress.Report.(core.ReportStateDelivered); !ok {
		t.Fatalf("report state = %#v", progress.Report)
	}
	if progress.FinishedSpan == nil || progress.FinishedSpan.V0 != 7 || progress.FinishedSpan.V1 != 9 {
		t.Fatalf("span = %#v", progress.FinishedSpan)
	}
}
