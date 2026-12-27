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

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// The spec reaches the worker as the same JSON `serde_json::to_vec` gives,
// although it is serialized while the command reads. The transcript exceeds a pipe buffer.
func TestAStreamedSpecIsTheSameJSONAsTheWholeSpec(t *testing.T) {
	spec, err := transcript.CanonicalSessionFromMaterializedOwned(core.MaterializedSessionEmpty(core.LatchRelaySession))
	requireNoError(t, err)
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
	spec.Transcript = items
	expected, err := core.SerdeJSON(spec)
	requireNoError(t, err)
	if len(expected) <= 4*1024*1024 {
		t.Fatalf("the spec is only %d bytes", len(expected))
	}
	var streamed []byte
	executor := &checkpointTestsExecutor{executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		body, err := io.ReadAll(input)
		streamed = body
		return core.CommandOutput{}, err
	}}
	command := core.NewCommandSpec("stream-spec", nil)
	_, err = sendSpecStreamed(executor, &command, &spec, "stream spec")
	requireNoError(t, err)
	if !bytes.Equal(streamed, expected) {
		t.Fatalf("the streamed spec (%d bytes) differs from the whole spec (%d bytes)", len(streamed), len(expected))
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

		// Stop requests a non-steering cancellation and waits for the real
		// turn boundary instead of selecting restart recovery immediately.
		if err := checkpointBarrierWaitEnded(&snapshot, "checkpoint-1", interruptWhileRunning, false, false); err != nil {
			t.Fatalf("the wait ended before its deadline: %v", err)
		}
		interrupted := checkpointBarrierWaitEnded(&snapshot, "checkpoint-1", interruptWhileRunning, true, true)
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
		wedged := checkpointBarrierWaitEnded(&snapshot, "checkpoint-1", interruptWhileRunning, true, false)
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
