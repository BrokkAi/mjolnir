// Port of the `#[cfg(test)]` module of
// mj-controller/src/controller/checkpoint/archives.rs.

package controller

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func archiveTestCheckpoint(name string) core.CheckpointMetadata {
	return core.CheckpointMetadata{
		ArchivePath:   name,
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: 7,
	}
}

func archiveTestMoveHolding(checkpointArg core.CheckpointMetadata, phase core.MovePhase) core.MoveOperation {
	return core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                nil,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                nil,
		GrantedKeys:                  nil,
		GrantedEc2Rules:              nil,
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   nil,
		SourceSnapshot:               nil,
		InPlace:                      false,
		SourceCheckpointOnly:         false,
		OperationID:                  "move-purge",
		Selection: core.MoveSelection{

			OracleChoice:            nil,
			Subagents:               nil,
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           nil,
			ClearResourceAllocation: false,
			SessionID:               "1123456789abcdef0123456789abcdef",
			ProfileID:               nil,
			TargetTemplateID:        nil,
			AdditionalMounts:        nil,
			ResourceAllocation:      nil,
		},
		SourceProfileID:             "codex",
		SourceTargetTemplateID:      "local",
		SourceTarget:                nil,
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   nil,
		SourceAdditionalMounts:      nil,
		SourceResourceAllocation:    nil,
		DestinationTarget:           nil,
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          nil,
		ConfigurationFingerprint:    "purge-test",
		Checkpoint:                  &checkpointArg,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionDiscard,
		Phase:                       phase,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-08-14T12:00:00Z",
		UpdatedAt:                   "2026-08-14T12:00:00Z",
		Error:                       nil,
	}
}

func TestRecoveryReferencedNamesAreMoveAndRestartArchivesOnly(t *testing.T) {
	held := archiveTestCheckpoint("sessions/held-7-archive-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.hel.zip")
	handoff := archiveTestCheckpoint("sessions/restart-7-archive-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.hel.zip")
	own := archiveTestCheckpoint("sessions/own-7-archive-cccccccccccccccccccccccccccccccc.hel.zip")
	forgotten := archiveTestCheckpoint("sessions/done-7-archive-dddddddddddddddddddddddddddddddd.hel.zip")
	restart := store.SessionRestartIntent{
		SessionID:                       "restart",
		OperationID:                     "restart-op",
		Phase:                           store.SessionRestartPhaseStopping,
		CheckpointSHA256:                &handoff.Sha256,
		Handoff:                         &handoff,
		CheckpointStarted:               true,
		ContainerRecreationAcknowledged: false,
		Automatic:                       false,
		ContainerUpgrade:                nil,
	}
	legacyHandoff := archiveTestCheckpoint("sessions/legacy-7-archive-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee.hel.zip")
	dest, local := "dest", "local"
	failure := "destination failed"
	legacyFailed := core.LegacyMoveOperation{
		Selection: &core.LegacyMoveSelection{
			SessionID:        "legacy",
			ProfileID:        &dest,
			TargetTemplateID: &local,
		},
		QuotaStopReason:            nil,
		QuotaContinuation:          nil,
		PreparedDestination:        nil,
		AcknowledgeInterruption:    false,
		Handoff:                    &legacyHandoff,
		SourceCheckpointOnly:       false,
		InPlace:                    false,
		OperationID:                "legacy-retry",
		SourceProfileID:            "src",
		SourceTargetTemplateID:     "local",
		SourceTarget:               nil,
		SourceNativeSessionID:      nil,
		InheritedAdditionalMounts:  nil,
		SourceAdditionalMounts:     nil,
		DestinationTarget:          nil,
		DestinationNativeSessionID: nil,
		DestinationStoreID:         nil,
		ConfigurationFingerprint:   "",
		Checkpoint:                 nil,
		RecoverySession:            nil,
		Queue:                      core.ResumeQueueDispositionStart,
		Phase:                      core.LegacyMovePhaseFailed,
		QueueAdmissionStarted:      false,
		QueueAdmissionFinished:     false,
		CancellationRequested:      false,
		CreatedAt:                  "2026-08-14T12:00:00Z",
		UpdatedAt:                  "2026-08-14T12:00:00Z",
		Error:                      &failure,
	}
	if legacyFailed.IsResolved() {
		t.Fatal("a failed legacy Move is resolved")
	}
	if legacyFailed.NeedsRecovery() {
		t.Fatal("a failed legacy Move needs recovery")
	}
	converted := legacyFailed.IntoRetryableMoveOperation("legacy")
	if converted.Checkpoint == nil || *converted.Checkpoint != legacyHandoff {
		t.Fatalf("converted checkpoint = %v, want %v", converted.Checkpoint, legacyHandoff)
	}
	if converted.Selection.ProfileID == nil || *converted.Selection.ProfileID != "dest" {
		t.Fatalf("converted profile = %v", converted.Selection.ProfileID)
	}
	names := recoveryReferencedArchiveNames(
		[]core.MoveOperation{
			archiveTestMoveHolding(held, core.MovePhaseCapturing),
			archiveTestMoveHolding(forgotten, core.MovePhaseCompleted),
		},
		[]core.LegacyMoveOperation{legacyFailed},
		[]store.SessionRestartIntent{restart},
	)
	contains := func(checkpointArg core.CheckpointMetadata) bool {
		_, found := names[filepath.Base(checkpointArg.ArchivePath)]
		return found
	}
	if !contains(held) {
		t.Fatal("the held Move archive is not referenced")
	}
	if !contains(core.CheckpointMetadata{ArchivePath: legacyHandoff.ArchivePath}) {
		t.Fatal("the legacy handoff archive is not referenced")
	}
	if !contains(handoff) {
		t.Fatal("the restart handoff archive is not referenced")
	}
	if contains(own) {
		t.Fatal("a session's own archive is referenced")
	}
	if contains(forgotten) {
		t.Fatal("a finished Move's archive is referenced")
	}
	if len(names) != 3 {
		t.Fatalf("names = %v, want 3", names)
	}
}

// Startup must not forget the sealed source of an in-place Move from before
// 2.74.0: a later start would take the Move for one that never sealed its
// source, drop the reference to its archive, and sweep the file.
func TestStartupKeepsTheArchiveOfASealedInPlaceMove(t *testing.T) {
	session := core.SessionRecord{ID: "sealed", State: core.SessionStateRunning}
	operation := archiveTestMoveHolding(archiveTestCheckpoint("sessions/sealed.hel.zip"), core.MovePhaseFailed)
	operation.InPlace = true
	operation.Selection.SessionID = session.ID
	operation.RecoverySession = &session
	state := core.StateState{}
	state.Sessions.Insert(session.ID, session)
	operations := []core.MoveOperation{operation}
	for range 2 {
		forgetUnsealedMoveArchives(&operations[0], true)
		if err := releaseInPlaceMoveSources(&state, operations); err != nil {
			t.Fatal(err)
		}
	}
	if len(operations[0].RetainedArchives()) != 1 {
		t.Fatalf("the Move forgot its archive: %+v", operations[0])
	}
}
