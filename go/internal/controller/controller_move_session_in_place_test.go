// Port of the `#[cfg(test)]` module of
// mj-controller/src/controller/move_session/in_place.rs.

package controller

import (
	"strings"
	"testing"
)

func TestPreReleaseWorkerRefusesManualMoveNamingRestartCommand(t *testing.T) {
	if err := EnsureWorkerSupportsInPlaceMove("sess-42", 93, false); err != nil {
		t.Fatalf("a protocol 93 worker was refused: %v", err)
	}
	err := EnsureWorkerSupportsInPlaceMove("sess-42", 90, false)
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
	err := EnsureWorkerSupportsInPlaceMove("sess-42", 90, true)
	if err == nil {
		t.Fatal("a protocol 90 worker was accepted for an automatic quota Move")
	}
	if !strings.Contains(err.Error(), "Waiting for quota reset") {
		t.Fatal(err.Error())
	}
}
