// Port of the `#[cfg(test)]` module of
// mj-controller/src/controller/move_session/in_place.rs.

package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPreReleaseWorkerRefusesManualMoveNamingRestartCommand(t *testing.T) {
	if err := EnsureWorkerSupportsInPlaceMove("sess-42", 93, ""); err != nil {
		t.Fatalf("a protocol 93 worker was refused: %v", err)
	}
	err := EnsureWorkerSupportsInPlaceMove("sess-42", 90, "")
	if err == nil {
		t.Fatal("a protocol 90 worker was accepted for a manual Move")
	}
	message := err.Error()
	if !strings.Contains(message, "mj restart --session sess-42") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "Restart agent") {
		t.Fatal(message)
	}
}

func TestPreReleaseWorkerSkipsAutomaticQuotaMoveWithNotice(t *testing.T) {
	err := EnsureWorkerSupportsInPlaceMove("sess-42", 90, core.MovePurposeQuotaRetry)
	if err == nil {
		t.Fatal("a protocol 90 worker was accepted for an automatic quota Move")
	}
	if !strings.Contains(err.Error(), "Waiting for quota reset") {
		t.Fatal(err.Error())
	}
}

func TestInPlaceMoveRequiresConsentOnOlderWorkers(t *testing.T) {
	for _, protocol := range []uint32{93, 124, 125} {
		state := core.RelayOperationalState{Execution: core.RelayExecutionStateIdle, RelayProtocolVersion: &protocol}
		prepared := core.MovePreparation{InPlace: true}
		CheckMoveActivity(&prepared, &state, core.HarnessKindClaude, false)
		operation := core.MoveOperation{InPlace: true}
		err := EnsureWorkerSupportsInPlaceMove("session", protocol, idleMovePurpose(&operation))
		if prepared.Active != (protocol < 125) || (err != nil) != prepared.Active {
			t.Fatalf("worker %d: warning %t, refused idle Move: %v", protocol, prepared.Active, err)
		}
		operation.AcknowledgeInterruption = true
		if err := EnsureWorkerSupportsInPlaceMove("session", protocol, idleMovePurpose(&operation)); err != nil {
			t.Fatalf("worker %d refused acknowledged Move: %v", protocol, err)
		}
	}
}
