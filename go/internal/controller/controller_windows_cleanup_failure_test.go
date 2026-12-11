package controller

import (
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestRetirementStopFailureKeepsMissingWindowsWorkerCause(t *testing.T) {
	joined := retirementFailures{causes: []error{errors.New("other worker"), workerstaging.ErrWindowsWorkerNeedsPreparation}}
	err := workerstaging.WindowsCleanupPreparationFailure(joined)
	if !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("missing worker cause lost: %v", err)
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("missing worker guidance lost: %v", err)
	}
	if code, ok := refusal.Code(); !ok || code != workerstaging.WindowsCleanupNeedsPreparationCode {
		t.Fatalf("code=%q found=%v", code, ok)
	}
}
