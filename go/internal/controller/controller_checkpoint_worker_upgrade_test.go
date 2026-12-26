package controller

import (
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Only a person's Suspend is offered --without-checkpoint. Neither refusal
// says to retry: the published failure, or a failed Move, adds that once.
func TestCheckpointWorkerUpgradeRefusalNamesTheRequestsOwnNextStep(t *testing.T) {
	const prefix = "Cannot save a checkpoint because the worker could not be upgraded for live sync. "
	cases := []struct {
		name  string
		retry CheckpointRetry
		want  string
	}{
		{"suspend", CheckpointRetryWithoutCheckpoint, prefix + "Resolve the worker upgrade failure, or pass --without-checkpoint to skip the checkpoint."},
		{"move, close or temporary stop", CheckpointRetryAfterRepair, prefix + "Resolve the worker upgrade failure."},
	}
	source := errors.New("worker start failed")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkpointWorkerUpgradeError(source, true, tc.retry)
			refusal, ok := core.RefusalOf(err)
			if !ok || refusal.Message() != tc.want {
				t.Fatalf("refusal = %v, want %q", err, tc.want)
			}
			// classifyPostStopError recognizes the failure by this marker.
			var marker *checkpointWorkerUpgradeFailure
			if !errors.As(err, &marker) || !errors.Is(err, source) {
				t.Fatalf("refusal lost its cause: %v", err)
			}
		})
	}
}
