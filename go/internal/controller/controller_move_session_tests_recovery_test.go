// Port of the parts of mj-controller/src/controller/move_session/tests.rs
// that call only move_session/{destination,in_place,recovery}.rs: the
// protocol gate and the legacy ownership crash window.
//
// `cross_target_move_route_preview_and_commit_point_ownership` also calls
// functions of move_session.rs and transport.rs; it belongs to the units
// that fill those.

package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func sampleMoveTarget(name string) core.TargetLocator {
	return core.TargetLocatorLocalBare{WorkerRoot: "/tmp/mj-move-test-" + name}
}

func sampleSessionRecord(t *testing.T, state core.SessionState, target core.TargetLocator) core.SessionRecord {
	t.Helper()
	var record core.SessionRecord
	if err := json.Unmarshal([]byte(`{"id":"sess-move-test","title":"move test","bundle_id":"default","harness_kind":"codex","last_profile":"dest-profile","target_template_id":"local-dest","state":"stopped","created_at":"2026-11-21T00:00:00Z","updated_at":"2026-11-21T00:00:00Z"}`), &record); err != nil {
		t.Fatal(err)
	}
	record.State = state
	record.Target = target
	record.NativeSessionID = ctlStr("native-1")
	return record
}

func TestLegacyResumingDestinationRunningCrashWindowFinishesForward(t *testing.T) {
	destTarget := sampleMoveTarget("dest")
	session := sampleSessionRecord(t, core.SessionStateRunning, destTarget)
	legacy := core.LegacyMoveOperation{
		Selection:                   nil,
		QuotaStopReason:             nil,
		QuotaContinuation:           nil,
		PreparedDestination:         nil,
		AcknowledgeInterruption:     false,
		Handoff:                     nil,
		SourceCheckpointOnly:        false,
		InPlace:                     false,
		OperationID:                 "legacy-crash-window",
		SourceProfileID:             "src-profile",
		SourceTargetTemplateID:      "local-src",
		SourceTarget:                sampleMoveTarget("src"),
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           destTarget,
		DestinationNativeSessionID:  ctlStr("native-1"),
		DestinationStoreID:          ctlStr("store-dest"),
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionStart,
		Phase:                       core.LegacyMovePhaseResumingDestination,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}

	if got := ClassifyLegacyMoveOwnership(&legacy, &session); got != MoveOwnershipDestination {
		t.Fatalf("ownership = %v, want destination", got)
	}

	// When session is NOT running on destination, source still owns and rolls back.
	stopped := sampleSessionRecord(t, core.SessionStateStopped, sampleMoveTarget("src"))
	if got := ClassifyLegacyMoveOwnership(&legacy, &stopped); got != MoveOwnershipSource {
		t.Fatalf("ownership = %v, want source", got)
	}
	notice := LegacySourceRollbackNotice(legacy.OperationID).English()
	if !strings.Contains(notice, "mj move") {
		t.Fatal(notice)
	}

	// Legacy JSON decodes via StoredMoveOperation::Legacy.
	encoded, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := core.DecodeStoredMoveOperationJSON(string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Legacy == nil {
		t.Fatalf("a legacy row decoded as the current shape: %+v", stored)
	}
}

func TestInPlaceProtocolGateAndDeferredNoticeContract(t *testing.T) {
	t.Setenv(core.InstanceEnv, "-work")
	if err := EnsureWorkerSupportsInPlaceMove("s1", core.HarnessKindClaude, 93, ""); err != nil {
		t.Fatal(err)
	}
	err := EnsureWorkerSupportsInPlaceMove("s1", core.HarnessKindClaude, 90, "")
	if err == nil {
		t.Fatal("a protocol 90 worker was accepted for a manual Move")
	}
	manual := err.Error()
	if !strings.Contains(manual, "mj --instance=-work restart --session s1") {
		t.Fatal(manual)
	}
	if !strings.Contains(manual, "Restart agent") {
		t.Fatal(manual)
	}
	err = EnsureWorkerSupportsInPlaceMove("s1", core.HarnessKindClaude, 90, core.MovePurposeQuotaRetry)
	if err == nil {
		t.Fatal("a protocol 90 worker was accepted for an automatic quota Move")
	}
	quota := err.Error()
	if !strings.Contains(quota, "Waiting for quota reset") || !strings.Contains(quota, "mj --instance=-work restart --session s1") {
		t.Fatal(quota)
	}
	if got, want := DeferredEnvironmentChangeNotice("Container mounts").English(), "Container mounts takes effect when this session's environment is next recreated"; got != want {
		t.Fatalf("notice = %q, want %q", got, want)
	}
}
