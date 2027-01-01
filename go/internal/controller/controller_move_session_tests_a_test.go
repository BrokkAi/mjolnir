// Port of the first part of mj-controller/src/controller/move_session/tests.rs
// (up to the staged in-place module): the quota continuation checks, the
// cross-target commit point, the legacy recovery of a dead source and the
// parent's child listing. The tests that prepare and run a whole Move are in
// controller_move_session_tests_a_flow_test.go.
//
// `legacy_resuming_destination_running_crash_window_finishes_forward` and
// `in_place_protocol_gate_and_deferred_notice_contract` are in
// controller_move_session_tests_recovery_test.go.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// taInChild runs the calling test alone in a child with its own store and
// worker binary, and reports whether the caller is that child (Rust:
// `isolated_test_child`, and the same shape inlined for the fake dispatcher).
func taInChild(t *testing.T, marker string, workerBinary string) bool {
	t.Helper()
	return checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).Env("MJ_WORKER_BINARY", workerBinary)
	})
}

// taOuterMessage is anyhow's `error.to_string()`: the outermost message only.
func taOuterMessage(err error) string {
	return core.ErrorChain(err)[0]
}

// Hard-won: 5216fb54: a handed-back child was moved after its quota stop.
func TestQuotaMovePreflightRefusesARecordedHandback(t *testing.T) {
	root := t.TempDir()
	relay, err := worker.DurableRelayOpen(root, MoveQueueSessionID, "test")
	requireNoError(t, err)
	// Windows cannot remove the directory while the relay holds its database.
	t.Cleanup(relay.Shutdown)
	operational := relay.OperationalState()
	protocol := core.RelayProtocolVersion
	operational.RelayProtocolVersion = &protocol
	request := "request"
	operational.Continuation.UserCommandID = &request
	completed := "request"
	operational.Continuation.CompletedCommandID = &completed
	assessment := core.TurnAssessmentPending(
		"request",
		17,
		1,
		core.CompletionEvidenceBounded("QuotaLimit", nil),
	)
	assessment.Status = core.StatusDeferred
	action := core.AssessmentActionRecoverQuota
	assessment.Action = &action
	operational.Assessment = &assessment
	native := "native"
	operational.NativeSessionID = &native
	ready := true
	operational.ACPReady = &ready
	operational.BackgroundCommands = []core.BackgroundCommand{{ID: "terminal:1"}}
	if _, err := QuotaMoveFingerprint("child", core.HarnessKindClaude, "base", &operational); !errors.Is(err, ErrQuotaMoveBusy) {
		t.Fatalf("quota stop with a running command should defer: %v", err)
	}
	unneeded := false
	operational.BackgroundNeeded = &unneeded
	if _, err := QuotaMoveFingerprint("child", core.HarnessKindClaude, "base", &operational); err != nil {
		t.Fatalf("a quota stop with only unneeded work must fingerprint: %v", err)
	}
	operational.RecordedHandbacks = append(operational.RecordedHandbacks, core.SubagentHandback{
		CommandID:    "request",
		Message:      "Finished",
		RecordedAtMs: 2,
	})
	if _, err := QuotaMoveFingerprint("child", core.HarnessKindClaude, "base", &operational); err == nil {
		t.Fatal("a recorded handback must refuse the quota Move")
	}
}

// Hard-won: 5216fb54: a quota Move retry could not be associated with the child's completed turn.
func TestChildQuotaMoveContinuationCarriesTheCompletedTurnOrdinal(t *testing.T) {
	session := sampleSessionRecord(t, core.SessionStateRunning, sampleMoveTarget("src"))
	operation := SourceRecoveryOperation(&session)
	prompt := core.QuotaMoveContinuationPrompt
	operation.QuotaContinuation = &prompt
	ordinal := uint64(17)
	heldQuotaRetry := core.RelayHeldQuotaRetryProtocol
	requireNoError(t, setChildQuotaMoveCommand(&operation, true, core.QuotaMoveContinuationPrompt, &ordinal, &heldQuotaRetry))
	command, _, err := quotaMoveContinuationCommand(&operation)
	requireNoError(t, err)
	retried, ok := core.GeneratedPromptQuotaRetry.RetryOrdinal(command)
	if !ok || retried != 17 {
		t.Fatalf("retry ordinal = %d, %v; want 17", retried, ok)
	}
	acceptedOrdinal := uint64(4)
	turnStart := uint64(4)
	turn := core.MaterializedTurnOutcome{
		AnsweredThrough:   nil,
		Diagnostic:        nil,
		Usage:             nil,
		CommandID:         "request",
		AcceptedOrdinal:   &acceptedOrdinal,
		TurnStartPosition: &turnStart,
		CompletedOrdinal:  17,
		CompletedAtMs:     1,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "QuotaLimit"},
		WorkFacts:         nil,
	}
	if !turn.IsResubmittedBy(command, true) {
		t.Fatalf("the continuation command %q must resubmit the completed turn", command)
	}

	colocated := core.RelayColocatedP2PProtocol
	for _, version := range []*uint32{nil, &colocated} {
		legacy := SourceRecoveryOperation(&session)
		prompt := core.QuotaMoveContinuationPrompt
		legacy.QuotaContinuation = &prompt
		requireNoError(t, setChildQuotaMoveCommand(&legacy, true, core.QuotaMoveContinuationPrompt, &ordinal, version))
		if legacy.InPlaceContinuationCommandID != nil {
			t.Fatalf("a relay older than the held quota retry must not carry a command id: %v", *legacy.InPlaceContinuationCommandID)
		}
		command, _, err := quotaMoveContinuationCommand(&legacy)
		requireNoError(t, err)
		if want := fmt.Sprintf("quota-retry-%s", legacy.OperationID); command != want {
			t.Fatalf("command = %q, want %q", command, want)
		}
	}
}

// Hard-won: 5216fb54: a late handback left a completed child Move failed.
func TestSupersededChildQuotaRejectionDoesNotSwallowOtherFailures(t *testing.T) {
	rejected := func(code core.RelayErrorCode) error {
		return fmt.Errorf("submit continuation: %w", &sessionruntime.RelayRejected{Err: core.RelayProtocolError{
			Code:      code,
			Message:   "fixture refusal",
			Retryable: false,
			Detail:    nil,
		}})
	}
	invalid := rejected(core.RelayErrorCodeInvalidRequest)
	if !isSupersededChildQuotaContinuation(true, invalid) {
		t.Fatal("a child's InvalidRequest rejection is a superseded continuation")
	}
	if isSupersededChildQuotaContinuation(false, invalid) {
		t.Fatal("a parent's rejection is never a superseded child continuation")
	}
	if isSupersededChildQuotaContinuation(true, rejected(core.RelayErrorCodeInvalidState)) {
		t.Fatal("an InvalidState rejection must not be swallowed")
	}
	if isSupersededChildQuotaContinuation(true, errors.New("transport disconnected")) {
		t.Fatal("a transport failure must not be swallowed")
	}
}

// Hard-won: a35beec20: a sealed source could not retry with a replacement delegation policy.
func TestCrossTargetMoveRoutePreviewAndCommitPointOwnership(t *testing.T) {
	localA := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/tmp/a"}
	localB := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalPodman,
		ContainerID: "mj-b",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
			Kind: core.TargetsPodmanWorkspaceLocatorVolume,
			Name: "mj-vol-b",
		},
		BorrowedFrom: nil,
	}
	if !TargetsShareHost(&localA, &localB) {
		t.Fatal("a local bare target and a local Podman container share a host")
	}
	if got := PreviewTransferRoute(&localA, &localB); got != core.RoutePreviewSameHost {
		t.Fatalf("route preview = %v, want SameHost", got)
	}

	stateA := core.TargetLocatorLocalBare{WorkerRoot: "/tmp/a"}
	stateB := core.TargetLocatorLocalPodman{
		ContainerID:      "mj-b",
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "mj-vol-b"},
		BorrowedFrom:     nil,
	}

	keepDir := "/src/.mj/keep/s1"
	keepDest := "/dst/.mj/keep/s1"
	keepOpts := KeepTransferOptions{
		KeepDir:  &keepDir,
		KeepDest: &keepDest,
		Skip:     []string{"cache/big.bin"},
	}
	if !slices.Equal(keepOpts.Skip, []string{"cache/big.bin"}) {
		t.Fatalf("skip = %v", keepOpts.Skip)
	}

	route := core.TransferRouteSameHost
	profileID := "p2"
	targetTemplateID := "podman"
	destinationStoreID := "store-dest"
	op := core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                &route,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                []string{"cache/big.bin"},
		GrantedKeys:                  []core.GrantedMoveKey{},
		GrantedEc2Rules:              []core.GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		SourceCheckpointOnly:         false,
		InPlace:                      false,
		OperationID:                  "op-cross-1",
		Selection: core.MoveSelection{
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           []string{"cache/big.bin"},
			ClearResourceAllocation: false,
			SessionID:               "s1",
			ProfileID:               &profileID,
			TargetTemplateID:        &targetTemplateID,
			AdditionalMounts:        nil,
			ResourceAllocation:      nil,
			Subagents:               nil,

			OracleChoice: nil,
		},
		SourceProfileID:             "p1",
		SourceTargetTemplateID:      "local",
		SourceTarget:                stateA,
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           stateB,
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          &destinationStoreID,
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionDiscard,
		Phase:                       core.MovePhaseDestinationStarting,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}

	// Crash right before DestinationOwns: source owns and retains its environment.
	if got := ClassifyMoveOwnership(&op); got != MoveOwnershipSource {
		t.Fatalf("ownership = %v, want Source", got)
	}
	if !op.RetainsSourceEnvironment() {
		t.Fatal("a Move before DestinationOwns retains its source environment")
	}
	failed := op
	failed.Phase = core.MovePhaseFailed
	failed.DestinationTarget = nil
	sealedRecord := sampleSessionRecord(t, core.SessionStateClosing, failed.SourceTarget)
	failed.RecoverySession = &sealedRecord
	archives := t.TempDir()
	failed.SourceSnapshot = &core.MoveSourceSnapshot{
		ArchivePath:       filepath.Join(archives, "lost.hel.zip"),
		Sha256:            "old-digest",
		Manifest:          nil,
		QueuedPrompts:     []core.CanonicalQueuedPrompt{},
		Mailbox:           nil,
		UncertainSteering: nil,
	}
	sealed := failed.RecoverySession
	reopened := *sealed
	reopened.State = core.SessionStateRunning
	reopened.LastProfile = failed.SourceProfileID
	config := core.DefaultConfig()
	missing, err := retainedMoveSnapshotIsMissing(&failed, &config, core.ProcessExecutor{})
	requireNoError(t, err)
	if !missing {
		t.Fatal("the retained snapshot's archive is absent")
	}
	if core.MoveNeedsFreshCapture(&failed, sealed) {
		t.Fatal("a sealed source needs no fresh capture")
	}
	if !core.MoveNeedsFreshCapture(&failed, &reopened) {
		t.Fatal("a reopened source needs a fresh capture")
	}
	retry := failed.Selection
	retry.Subagents = &core.SubagentPolicy{
		Mode:          core.SubagentPolicyMjolnir,
		Orchestrators: false,
		Straightforward: &core.SubagentChoice{
			Model:  "available-model",
			Effort: nil,
		},
		Subtle: nil,
	}
	if !core.MatchesMoveRetrySelection(&failed, &retry) {
		t.Fatal("a sealed source retries with a replacement delegation policy")
	}
	differentTarget := retry
	another := "another-host"
	differentTarget.TargetTemplateID = &another
	if core.MatchesMoveRetrySelection(&failed, &differentTarget) {
		t.Fatal("a different target is a different selection")
	}
	failed.DestinationTarget = op.DestinationTarget
	if core.MatchesMoveRetrySelection(&failed, &retry) {
		t.Fatal("a Move with a destination does not retry a replacement policy")
	}
	failed.DestinationTarget = nil
	failed.QueueAdmissionStarted = true
	if core.MatchesMoveRetrySelection(&failed, &retry) {
		t.Fatal("a Move that began queue admission does not retry a replacement policy")
	}
	if core.MoveNeedsFreshCapture(&failed, &reopened) {
		t.Fatal("a Move that began queue admission needs no fresh capture")
	}
	// Crash right after DestinationOwns: destination owns, finish forward.
	op.Phase = core.MovePhaseDestinationOwns
	if got := ClassifyMoveOwnership(&op); got != MoveOwnershipDestination {
		t.Fatalf("ownership = %v, want Destination", got)
	}
	if op.RetainsSourceEnvironment() {
		t.Fatal("DestinationOwns no longer retains the source environment")
	}
	op.Phase = core.MovePhaseSourceRetired
	if got := ClassifyMoveOwnership(&op); got != MoveOwnershipDestination {
		t.Fatalf("ownership = %v, want Destination", got)
	}
	if op.RetainsSourceEnvironment() {
		t.Fatal("SourceRetired no longer retains the source environment")
	}
}

func TestRecoverLegacyMoveOperationProbesDeadSourceAndHandlesStoppedCheckpoint(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !taInChild(t, "MJ_LEGACY_MOVE_RECOVERY_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	deadRoot := filepath.Join(dir, "sess-dead")
	requireNoError(t, os.MkdirAll(deadRoot, 0o777))

	// Case 1: Source-owned legacy move where the source worker is dead/missing
	// and there is no checkpoint -> must settle as Error (never Running) and
	// delete the legacy session_moves row.
	deadSession := store.CheckpointTestSession("sess-dead")
	deadSession.State = core.SessionStateClosing
	deadSession.Target = core.TargetLocatorLocalBare{WorkerRoot: deadRoot}
	deadSession.Checkpoint = nil
	requireNoError(t, store.SaveSession(&deadSession))

	deadLegacy := core.LegacyMoveOperation{
		Selection:                   nil,
		QuotaStopReason:             nil,
		QuotaContinuation:           nil,
		PreparedDestination:         nil,
		AcknowledgeInterruption:     false,
		Handoff:                     nil,
		SourceCheckpointOnly:        false,
		InPlace:                     false,
		OperationID:                 "legacy-dead-source",
		SourceProfileID:             deadSession.LastProfile,
		SourceTargetTemplateID:      deadSession.TargetTemplateID,
		SourceTarget:                deadSession.Target,
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           nil,
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          nil,
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionStart,
		Phase:                       core.LegacyMovePhaseClosingSource,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}
	state := core.NewStateState()
	state.Sessions.Insert("sess-dead", deadSession)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	ctx := context.Background()
	_, err := controller.RecoverLegacyMoveOperation(ctx, "sess-dead", &deadLegacy, core.ProcessExecutor{})
	requireNoError(t, err)
	if got := controller.State.Sessions.Index("sess-dead").State; got != core.SessionStateError {
		t.Fatalf("dead source settled as %v, want Error", got)
	}
	rows, err := store.LoadLegacyMoveOperations()
	requireNoError(t, err)
	if len(rows) != 0 {
		t.Fatalf("legacy move rows = %d, want none", len(rows))
	}

	// Case 2: Source-owned legacy move where target is already gone and a
	// checkpoint exists -> settles cleanly as Stopped.
	stoppedSession := store.CheckpointTestSession("sess-stopped")
	stoppedSession.State = core.SessionStateClosing
	stoppedSession.Target = nil
	stoppedSession.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   filepath.Join(dir, "kept.hel.zip"),
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-11-21T00:00:00Z",
		EventFrontier: 1,
	}
	requireNoError(t, store.SaveSession(&stoppedSession))
	controller.State.Sessions.Insert("sess-stopped", stoppedSession)
	stoppedLegacy := core.LegacyMoveOperation{
		Selection:                   nil,
		QuotaStopReason:             nil,
		QuotaContinuation:           nil,
		PreparedDestination:         nil,
		AcknowledgeInterruption:     false,
		Handoff:                     nil,
		SourceCheckpointOnly:        false,
		InPlace:                     false,
		OperationID:                 "legacy-stopped-source",
		SourceProfileID:             stoppedSession.LastProfile,
		SourceTargetTemplateID:      stoppedSession.TargetTemplateID,
		SourceTarget:                nil,
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           nil,
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          nil,
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionStart,
		Phase:                       core.LegacyMovePhaseClosingSource,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}
	_, err = controller.RecoverLegacyMoveOperation(ctx, "sess-stopped", &stoppedLegacy, core.ProcessExecutor{})
	requireNoError(t, err)
	if got := controller.State.Sessions.Index("sess-stopped").State; got != core.SessionStateStopped {
		t.Fatalf("stopped source settled as %v, want Stopped", got)
	}
}

func TestParentMoveReportsOnlyWorkersInItsEnvironment(t *testing.T) {
	state := core.NewStateState()
	for _, entry := range []struct {
		id     string
		owner  string
		parent *string
	}{
		{"parent", "parent", nil},
		{"borrower", "parent", ctlStr("parent")},
		{"owned", "owned", ctlStr("parent")},
		{"depth-two", "owned", ctlStr("owned")},
	} {
		record := store.CheckpointTestSession(entry.id)
		if record.State != core.SessionStateRunning {
			t.Fatalf("%s starts %v, want Running", entry.id, record.State)
		}
		state.Sessions.Insert(entry.id, record)
		state.EnvironmentOwners.Insert(entry.id, entry.owner)
		if entry.parent != nil {
			subagent := core.SubagentRecord{
				TaskType:         nil,
				SpawnWorktree:    nil,
				ChildSessionID:   entry.id,
				ParentSessionID:  *entry.parent,
				TaskName:         entry.id,
				ProfileID:        "codex",
				WorkingDirectory: "",
				RequestKey:       entry.id,
				CreatedAt:        "2026-06-01T00:00:00Z",
				Kind:             core.SubagentKindWorker,
				ReviewerLaunch:   nil,
				Model:            nil,
				Effort:           nil,
				InitialPrompt:    "inspect",
				NoticedTurn:      nil,
				ReportedFinish:   nil,
				HandbackTool:     true,
				Orchestrator:     entry.owner == entry.id,
				ResumeWithParent: false,
			}
			state.Subagents.Insert(entry.id, core.SubagentMetadataFrom(&subagent))
		}
	}
	children := moveChildren(&state, "parent")
	var ids []string
	for _, child := range children {
		ids = append(ids, child.ChildSessionID)
	}
	if !slices.Equal(ids, []string{"borrower"}) {
		t.Fatalf("children = %v, want [borrower]", ids)
	}
	refusal, ok := rolelessMoveChildrenError(&state, "parent")
	if !ok {
		t.Fatal("a live borrower must refuse a roleless in-place Move")
	}
	if !(strings.Contains(refusal, "borrower") && !strings.Contains(refusal, "owned") && !strings.Contains(refusal, "depth-two")) {
		t.Fatalf("refusal = %q", refusal)
	}
}
