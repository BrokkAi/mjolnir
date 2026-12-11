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
	if refusal.Message() != "This Windows host needs the current worker build. Destroy the session from the desktop app or the command line, which prepare the host first." {
		t.Fatalf("message=%q", refusal.Message())
	}
}
