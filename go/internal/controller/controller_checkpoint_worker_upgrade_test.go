package controller

import (
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Only a Suspend is offered --without-checkpoint; a Move, a Close and a
// temporary stop each get a next step their own request can take.
func TestCheckpointWorkerUpgradeRefusalNamesTheRequestsOwnNextStep(t *testing.T) {
	const prefix = "Cannot save a checkpoint because the worker could not be upgraded for live sync. "
	cases := []struct {
		name       string
		move       bool
		settlement SuspendSettlement
		want       string
	}{
		{"move", true, SuspendSettlementTemporaryStop, prefix + "Resolve the worker upgrade failure and try the move again."},
		{"suspend", false, SuspendSettlementSuspend, prefix + "Retry suspend with --without-checkpoint."},
		{"permanent close", false, SuspendSettlementPermanentClose, prefix + "Resolve the worker upgrade failure and try again."},
		{"temporary stop", false, SuspendSettlementTemporaryStop, prefix + "Resolve the worker upgrade failure and try again."},
	}
	source := errors.New("worker start failed")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkpointWorkerUpgradeError(source, true, tc.move, tc.settlement)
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
