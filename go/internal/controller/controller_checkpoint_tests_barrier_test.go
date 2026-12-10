// Port of the barrier, streaming and recovery-decision tests of
// mj-controller/src/controller/checkpoint/tests.rs.

package controller

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// exportedCheckpointJSON is the target-side answer of a successful export.
func exportedCheckpointJSON(t *testing.T) []byte {
	t.Helper()
	encoded, err := core.SerdeJSON(checkpoint.TargetCheckpoint{
		Path:                "/var/lib/hel/workers/session/checkpoint.hel.zip",
		Sha256:              strings.Repeat("c", 64),
		EventFrontier:       7,
		EventFrontierDigest: strings.Repeat("d", 64),
		Timings:             nil,
		Manifest:            nil,
	})
	requireNoError(t, err)
	return encoded
}

func exportSpecFixture(t *testing.T) checkpoint.CheckpointExportSpec {
	t.Helper()
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(core.MaterializedSessionEmpty(core.LatchRelaySession))
	requireNoError(t, err)
	return checkpoint.CheckpointExportSpec{
		Consent:           core.CaptureConsent{},
		ReportDirectories: nil,
		ProtocolVersion:   checkpoint.CheckpointExportProtocolVersion,
		Session: core.SessionManifest{
			ID:              core.LatchRelaySession,
			Title:           "streamed spec",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex",
			NativeSessionID: "native-session",
			CreatedAt:       "2026-08-12T00:00:00Z",
			CheckpointedAt:  "2026-08-16T00:00:00Z",
			HelVersion:      "test",
			RelayVersion:    "test",
			AdapterVersion:  "acp-v1",
		},
		Target: core.TargetManifest{
			TemplateID: "podman",
			TargetKind: "local-podman",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "project",
			PrimaryRepository: "app",
		},
		RelayRoot:        "/var/lib/hel/workers/session",
		HarnessHome:      "/var/lib/hel/profiles/codex",
		WorkspaceRoot:    "/workspace",
		Repositories:     []checkpoint.CheckpointRepositorySpec{},
		CanonicalSession: canonical,
		OutputPath:       "/var/lib/hel/workers/session/checkpoint.hel.zip",
	}
}

// exportExecutor answers the streamed export with a scripted status, and every
// other command as a success.
type exportExecutor struct {
	checkpointTestsExecutor
	streamedStatus         int
	streamedStderr         string
	retryStdinAfterFailure bool
	stdinCalls             int
	purposes               []string
	streamedSpec           []byte
}

func newExportExecutor(t *testing.T, streamedStatus int, streamedStderr string) *exportExecutor {
	executor := &exportExecutor{streamedStatus: streamedStatus, streamedStderr: streamedStderr}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.purposes = append(executor.purposes, command.Purpose)
		return core.CommandOutput{Status: 0, Stdout: exportedCheckpointJSON(t)}, nil
	}
	executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		executor.purposes = append(executor.purposes, command.Purpose)
		spec, err := io.ReadAll(input)
		if err != nil {
			return core.CommandOutput{}, err
		}
		executor.streamedSpec = spec
		attempt := executor.stdinCalls
		executor.stdinCalls++
		failed := executor.streamedStatus != 0 && (attempt == 0 || !executor.retryStdinAfterFailure)
		if failed {
			return core.CommandOutput{Status: executor.streamedStatus, Stderr: []byte(executor.streamedStderr)}, nil
		}
		return core.CommandOutput{Status: 0, Stdout: exportedCheckpointJSON(t)}, nil
	}
	return executor
}

// The spec reaches the worker as the same JSON `serde_json::to_vec` gives,
// although it is serialized while the command reads; a borrowed pack spec
// matches the owned one. The transcript is far larger than a pipe buffer and
// the stream's chunks.
func TestAStreamedSpecIsTheSameJSONAsTheWholeSpec(t *testing.T) {
	spec := exportSpecFixture(t)
	items := make([]core.CanonicalTranscriptItem, 0, 41)
	for index := range 40 {
		items = append(items, core.CanonicalTranscriptItem{
			StableID:                  fmt.Sprintf("item-%d", index),
			Position:                  uint64(index),
			LatestContentEventOrdinal: nil,
			CreatedAtMs:               0,
			LastChangedAtMs:           0,
			Body: core.CanonicalTranscriptBodySystem{
				Text: fmt.Sprintf("%d: %s", index, strings.Repeat("é\"line\n", 20_000)),
			},
		})
	}
	// serde_json writes an unescaped run in one call; it must cross chunks intact.
	items = append(items, core.CanonicalTranscriptItem{
		StableID:                  "item-unescaped",
		Position:                  40,
		LatestContentEventOrdinal: nil,
		CreatedAtMs:               0,
		LastChangedAtMs:           0,
		Body:                      core.CanonicalTranscriptBodySystem{Text: strings.Repeat("a", 1024*1024+7)},
	})
	spec.CanonicalSession.Transcript = items
	expected, err := core.SerdeJSON(spec)
	requireNoError(t, err)
	if len(expected) <= 4*1024*1024 {
		t.Fatalf("the spec is only %d bytes", len(expected))
	}
	executor := newExportExecutor(t, 0, "")
	command := core.NewCommandSpec("stream-spec", nil)
	_, err = sendSpecStreamed(executor, &command, &spec, "stream spec")
	requireNoError(t, err)
	if !bytes.Equal(executor.streamedSpec, expected) {
		t.Fatalf("the streamed spec (%d bytes) differs from the whole spec (%d bytes)", len(executor.streamedSpec), len(expected))
	}

	owned := checkpoint.CheckpointPackSpec{
		ProtocolVersion:  checkpoint.CheckpointStagingProtocolVersion,
		RelayRoot:        spec.RelayRoot,
		StagePath:        "/stage",
		CanonicalSession: spec.CanonicalSession,
		OutputPath:       spec.OutputPath,
	}
	borrowed := checkpoint.CheckpointPackSpecRef{
		ProtocolVersion:  checkpoint.CheckpointStagingProtocolVersion,
		RelayRoot:        spec.RelayRoot,
		StagePath:        "/stage",
		CanonicalSession: &spec.CanonicalSession,
		OutputPath:       spec.OutputPath,
	}
	executor = newExportExecutor(t, 0, "")
	command = core.NewCommandSpec("stream-spec", nil)
	_, err = sendSpecStreamed(executor, &command, &borrowed, "stream spec")
	requireNoError(t, err)
	expectedOwned, err := core.SerdeJSON(owned)
	requireNoError(t, err)
	if !bytes.Equal(executor.streamedSpec, expectedOwned) {
		t.Fatalf("the borrowed spec (%d bytes) differs from the owned spec (%d bytes)", len(executor.streamedSpec), len(expectedOwned))
	}
}

// A session that is working is busy, not wedged. A copy that can run
// again later leaves at once instead of waiting out the deadline, which
// would restart the worker and kill the turn in flight.
func TestADeferralAttachedAsContextUnderMoreContextIsStillADeferral(t *testing.T) {
	skipWhenUnported(t, func() {
		deferral := CheckpointDeferredHarnessBusy()
		base := errors.New("relay proxy disconnected during hello")
		deferred := fmt.Errorf("connect to the session worker for checkpoint: %w", fmt.Errorf("%w: %w", &deferral, base))
		if !CheckpointWasDeferred(deferred) {
			t.Fatalf("%v", deferred)
		}

		plain := fmt.Errorf("connect to the session worker for checkpoint: %w", base)
		if CheckpointWasDeferred(plain) {
			t.Fatalf("%v", plain)
		}
	})
}

func TestACloseWaitsForCancellationBeforeRecovery(t *testing.T) {
	skipWhenUnported(t, func() {
		cursor := core.RelayCursor{Ordinal: 7, Digest: strings.Repeat("a", 64)}
		snapshot := checkpointBarrierSnapshot(t, &cursor)
		snapshot.Operational.Mut().Execution = core.RelayExecutionStateRunning

		if barrierBusyPolicyOf(latchExclusivityInterrupt) != barrierBusyPolicyInterruptWhileRunning {
			t.Fatal("a close interrupts a running turn")
		}

		// Stop requests a non-steering cancellation and waits for the real
		// turn boundary instead of selecting restart recovery immediately.
		if err := checkpointBarrierWaitEnded(&snapshot, "checkpoint-1", barrierBusyPolicyInterruptWhileRunning, core.HarnessKindCodex, false, false); err != nil {
			t.Fatalf("the wait ended before its deadline: %v", err)
		}
		interrupted := checkpointBarrierWaitEnded(&snapshot, "checkpoint-1", barrierBusyPolicyInterruptWhileRunning, core.HarnessKindCodex, true, true)
		if interrupted == nil {
			t.Fatal("an unresponsive cancellation ends the wait at the deadline")
		}
		if !checkpointBarrierNeedsWorkerRestart(interrupted) {
			t.Fatalf("%v", interrupted)
		}
		if CheckpointWasDeferred(interrupted) {
			t.Fatalf("%v", interrupted)
		}

		// An idle session that never admits the barrier is the real wedge,
		// whatever the policy.
		snapshot.Operational.Mut().Execution = core.RelayExecutionStateIdle
		wedged := checkpointBarrierWaitEnded(&snapshot, "checkpoint-1", barrierBusyPolicyInterruptWhileRunning, core.HarnessKindCodex, true, false)
		if wedged == nil {
			t.Fatal("the deadline ends the wait")
		}
		if !checkpointBarrierNeedsWorkerRestart(wedged) {
			t.Fatalf("%v", wedged)
		}
		if CheckpointWasDeferred(wedged) {
			t.Fatalf("%v", wedged)
		}
	})
}

// The unverified swap revalidates its bare reservation with the same
// check before stopping the worker (see reservedBarrierValid): a harness
// turn that starts after the ready cursor — even one that has already
// settled, so the worker looks idle behind the barrier again — must
// defer. Mirror of TestAHarnessTurnStartedDuringCaptureAbandonsTheArchive
// for the path that never syncs.
func TestAReservedBarrierRejectsHarnessTurnStartedAfterReadyCursor(t *testing.T) {
	skipWhenUnported(t, func() {
		cursor := core.RelayCursor{Ordinal: 220, Digest: strings.Repeat("a", 64)}
		snapshot := checkpointBarrierSnapshot(t, &cursor)
		ready := cursor
		acpReady := true
		operational := snapshot.Operational.Mut()
		operational.CheckpointReady = &ready
		operational.ACPReady = &acpReady

		started := cursor.Ordinal
		operational.LastHarnessTurnStartedOrdinal = &started
		valid, err := reservedBarrierValid(operational, core.HarnessKindCodex, core.WorkerReplacementAutomaticUpgrade, "checkpoint-1", &cursor)
		if err != nil || !valid {
			t.Fatalf("a turn that started at or before the cursor keeps the reservation: valid=%v err=%v", valid, err)
		}

		after := cursor.Ordinal + 1
		operational.LastHarnessTurnStartedOrdinal = &after
		valid, err = reservedBarrierValid(operational, core.HarnessKindCodex, core.WorkerReplacementAutomaticUpgrade, "checkpoint-1", &cursor)
		if err != nil || valid {
			t.Fatalf("a turn that started after the cursor must defer without stopping the worker: valid=%v err=%v", valid, err)
		}
	})
}

// The barrier freezes Mjolnir's dispatch, not the harness. A turn the harness
// started on its own after the cursor was captured may have written to
// the workspace while it was staged, so that archive is abandoned.
func TestAHarnessTurnStartedDuringCaptureAbandonsTheArchive(t *testing.T) {
	skipWhenUnported(t, func() {
		cursor := core.RelayCursor{Ordinal: 220, Digest: strings.Repeat("a", 64)}
		snapshot := checkpointBarrierSnapshot(t, &cursor)
		ready := cursor
		snapshot.Operational.Mut().CheckpointReady = &ready

		started := cursor.Ordinal
		snapshot.Operational.Mut().LastHarnessTurnStartedOrdinal = &started
		if err := validateCheckpointBarrierSnapshot(&snapshot, "checkpoint-1", &cursor); err != nil {
			t.Fatalf("a turn that started at or before the cursor is covered by the archive: %v", err)
		}

		after := cursor.Ordinal + 1
		snapshot.Operational.Mut().LastHarnessTurnStartedOrdinal = &after
		err := validateCheckpointBarrierSnapshot(&snapshot, "checkpoint-1", &cursor)
		if err == nil {
			t.Fatal("a turn that started after the cursor invalidates the capture")
		}
		if !CheckpointWasDeferred(err) {
			t.Fatalf("%v", err)
		}
	})
}

func TestAStuckCheckpointBarrierIsRetriedByRestartingTheWorker(t *testing.T) {
	skipWhenUnported(t, func() {
		// Both ways the wait can end without a barrier, each wrapped the way
		// the checkpoint path wraps them, and each still asking for the retry.
		notAdmitted := checkpointBarrierUnreachableNotAdmitted("checkpoint-976f6746887c5ccd93b9d8bbe120ef06")
		if notAdmitted.Error() != "ACP relay did not reach checkpoint barrier checkpoint-976f6746887c5ccd93b9d8bbe120ef06" {
			t.Fatalf("message = %q", notAdmitted.Error())
		}
		stopped := checkpointBarrierUnreachableRuntimeStopped()
		for _, failure := range []*checkpointBarrierUnreachable{&notAdmitted, &stopped} {
			err := fmt.Errorf("latch a session checkpoint: %w", failure)
			if !checkpointBarrierNeedsWorkerRestart(err) {
				t.Fatalf("%v", err)
			}
		}
		if checkpointBarrierNeedsWorkerRestart(errors.New("export target checkpoint failed with status 1")) {
			t.Fatal("an export failure restarts the worker")
		}
		// The decision reads the type, not the text, so the old wording alone
		// no longer restarts a worker and rewording one cannot stop it either.
		if checkpointBarrierNeedsWorkerRestart(errors.New("ACP relay did not reach checkpoint barrier checkpoint-1")) {
			t.Fatal("the old wording alone restarts a worker")
		}
	})
}

func TestAnIncompatibleCancelTurnRequestsWorkerRecovery(t *testing.T) {
	skipWhenUnported(t, func() {
		rejected := &sessionruntime.RelayRejected{Err: core.RelayProtocolError{
			Code:      core.RelayErrorCodeIncompatibleProtocol,
			Message:   "request uses protocol 6",
			Retryable: false,
			Detail:    nil,
		}}
		err := fmt.Errorf("cancel active ACP turn before checkpoint barrier: %w", rejected)
		if !checkpointCancelTurnNeedsWorkerRestart(err) {
			t.Fatalf("%v", err)
		}
		unavailable := checkpointBarrierUnreachableCancelTurnUnavailable("checkpoint-1", 6)
		if !checkpointBarrierNeedsWorkerRestart(fmt.Errorf("%w: %w", &unavailable, err)) {
			t.Fatal("an unavailable cancel does not restart the worker")
		}
	})
}

// Hard-won: 0fc100bb4566: a dead worker hello prevented a later Stop from reaching the latch retry
func TestADeadWorkerHelloFailureIsRetriedByRestartingTheWorker(t *testing.T) {
	dead := fmt.Errorf("connect to the session worker for checkpoint: %w", sessionruntime.NewRelayTransportDead("the proxy is gone"))
	if !sessionruntime.WorkerConnectNeedsRestart(dead) {
		t.Fatalf("%v", dead)
	}
	if sessionruntime.WorkerConnectNeedsRestart(errors.New("unknown session")) {
		t.Fatal("an unknown session restarts the worker")
	}
}
