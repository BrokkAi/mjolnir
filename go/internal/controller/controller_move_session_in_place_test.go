// Port of the `#[cfg(test)]` module of
// mj-controller/src/controller/move_session/in_place.rs.

package controller

import (
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPreReleaseWorkerRefusesManualMoveNamingRestartCommand(t *testing.T) {
	if err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindClaude, 93, ""); err != nil {
		t.Fatalf("a protocol 93 worker was refused: %v", err)
	}
	err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindClaude, 90, "")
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
	err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindClaude, 90, core.MovePurposeQuotaRetry)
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
		CheckMoveActivity(&prepared, &state, core.HarnessKindClaude, "")
		operation := core.MoveOperation{InPlace: true}
		err := EnsureWorkerSupportsInPlaceMove("session", core.HarnessKindClaude, protocol, idleMovePurpose(&operation))
		if prepared.Active != (protocol < 125) || (err != nil) != prepared.Active {
			t.Fatalf("worker %d: warning %t, refused idle Move: %v", protocol, prepared.Active, err)
		}
		operation.AcknowledgeInterruption = true
		if err := EnsureWorkerSupportsInPlaceMove("session", core.HarnessKindClaude, protocol, idleMovePurpose(&operation)); err != nil {
			t.Fatalf("worker %d refused acknowledged Move: %v", protocol, err)
		}
	}
}

// A login recovery Move carries the worker's owed authentication retry, so a
// worker that cannot check that purpose is refused, and the Move holds only
// for the failed turn it was prepared for.
func TestLoginRecoveryMoveBindsTheFailedTurnAndNeedsItsProtocol(t *testing.T) {
	err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindClaude, core.RelayLoginRecoveryMoveProtocol-1, core.MovePurposeLoginRecovery)
	if err == nil || !strings.Contains(err.Error(), "mj restart --session sess-42") {
		t.Fatalf("a worker before the login recovery protocol was accepted: %v", err)
	}
	if err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindClaude, core.RelayLoginRecoveryMoveProtocol, core.MovePurposeLoginRecovery); err != nil {
		t.Fatal(err)
	}

	// A Codex worker names its ChatGPT login by access token only from
	// protocol 138, so 137 carries Claude's retry but not Codex's.
	err = EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindCodex, core.RelayLoginRecoveryMoveProtocol, core.MovePurposeLoginRecovery)
	if err == nil || !strings.Contains(err.Error(), "relay protocol 138 required") {
		t.Fatalf("a Codex worker at the Claude-only protocol was accepted: %v", err)
	}
	if err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindCodex, core.RelayCodexTokenIdentityProtocol, core.MovePurposeLoginRecovery); err != nil {
		t.Fatal(err)
	}
	// The harness decides nothing for other purposes.
	if err := EnsureWorkerSupportsInPlaceMove("sess-42", core.HarnessKindCodex, core.RelayIdleMoveProtocol, core.MovePurposeQuotaRetry); err != nil {
		t.Fatal(err)
	}

	binding := core.MoveLoginRecovery{CompletedOrdinal: 7, RejectedLogin: "rejected"}
	state := func(mutate func(*core.RelayOperationalState)) *core.RelayOperationalState {
		protocol := core.RelayLoginRecoveryMoveProtocol
		rejected := binding.RejectedLogin
		native := "native"
		// A ready native session, so the check for work in flight is live:
		// the owed retry the Move carries must not count as work.
		operational := &core.RelayOperationalState{
			NativeSessionID:           &native,
			Execution:                 core.RelayExecutionStateIdle,
			RelayProtocolVersion:      &protocol,
			AuthenticationRetryIntent: &rejected,
			TurnCompletion:            &core.TurnCompletion{CommandID: "turn", CompletedOrdinal: binding.CompletedOrdinal},
		}
		mutate(operational)
		return operational
	}
	other := "other-login"
	for name, tc := range map[string]struct {
		mutate     func(*core.RelayOperationalState)
		superseded bool
		busy       bool
	}{
		"the intent still names the failed turn": {func(*core.RelayOperationalState) {}, false, false},
		"background work still runs": {func(s *core.RelayOperationalState) {
			s.BackgroundCommands = []core.BackgroundCommand{{ID: "task", StartedAtMs: 1}}
		}, false, true},
		// Not work that ends on its own, but the Move cannot run: the same
		// predicate the failover reads from the view (SafeToMove).
		"a foreign checkpoint barrier": {func(s *core.RelayOperationalState) {
			barrier := "another checkpoint"
			s.CheckpointBarrier = &barrier
		}, false, true},
		"the native session is not ready":      {func(s *core.RelayOperationalState) { notReady := false; s.ACPReady = &notReady }, false, true},
		"the worker no longer owes the retry":  {func(s *core.RelayOperationalState) { s.AuthenticationRetryIntent = nil }, true, false},
		"a later turn failed on another login": {func(s *core.RelayOperationalState) { s.AuthenticationRetryIntent = &other }, true, false},
		"a newer turn ended":                   {func(s *core.RelayOperationalState) { s.TurnCompletion.CompletedOrdinal++ }, true, false},
		"no turn has ended":                    {func(s *core.RelayOperationalState) { s.TurnCompletion = nil }, true, false},
	} {
		operational := state(tc.mutate)
		fingerprint, fingerprintErr := LoginRecoveryMoveFingerprint("sess-42", "base", &binding, core.HarnessKindClaude, operational)
		checkErr := checkLoginRecoveryMove(&binding, operational)
		if superseded := errors.Is(fingerprintErr, ErrLoginRecoveryMoveSuperseded); superseded != tc.superseded ||
			errors.Is(checkErr, ErrLoginRecoveryMoveSuperseded) != tc.superseded ||
			errors.Is(fingerprintErr, ErrLoginRecoveryMoveBusy) != tc.busy ||
			(!tc.superseded && !tc.busy && fingerprintErr != nil) {
			t.Errorf("%s: fingerprint %q (%v), acceptance check %v, want superseded %v busy %v", name, fingerprint, fingerprintErr, checkErr, tc.superseded, tc.busy)
		}
	}
	// The fingerprint names the binding, so another failed turn needs its own
	// confirmation.
	first, err := LoginRecoveryMoveFingerprint("sess-42", "base", &binding, core.HarnessKindClaude, state(func(*core.RelayOperationalState) {}))
	if err != nil {
		t.Fatal(err)
	}
	newer := core.MoveLoginRecovery{CompletedOrdinal: 8, RejectedLogin: "rejected"}
	second, err := LoginRecoveryMoveFingerprint("sess-42", "base", &newer, core.HarnessKindClaude, state(func(s *core.RelayOperationalState) { s.TurnCompletion.CompletedOrdinal = 8 }))
	if err != nil || first == second {
		t.Fatalf("fingerprints %q and %q for different failed turns: %v", first, second, err)
	}
	// The same worker at 137 owes a Codex session nothing it can carry.
	codexAt137 := state(func(*core.RelayOperationalState) {})
	if _, err := LoginRecoveryMoveFingerprint("sess-42", "base", &binding, core.HarnessKindCodex, codexAt137); err == nil || errors.Is(err, ErrLoginRecoveryMoveSuperseded) {
		t.Fatalf("a Codex worker at protocol 137 was fingerprinted: %v", err)
	}
	// An old worker is refused with the safety code before anything else.
	old := state(func(s *core.RelayOperationalState) {
		protocol := core.RelayLoginRecoveryMoveProtocol - 1
		s.RelayProtocolVersion = &protocol
	})
	if _, err := LoginRecoveryMoveFingerprint("sess-42", "base", &binding, core.HarnessKindClaude, old); err == nil || errors.Is(err, ErrLoginRecoveryMoveSuperseded) {
		t.Fatalf("a worker before the login recovery protocol was fingerprinted: %v", err)
	} else if refusal, ok := core.RefusalOf(err); !ok {
		t.Fatalf("not a refusal: %v", err)
	} else if code, _ := refusal.Code(); code != QuotaMoveSafetyRefusal {
		t.Fatalf("refusal code %q", code)
	}
}

func TestLoginRecoveryMoveRecordsItsPurposeOnTheOperation(t *testing.T) {
	operation := core.MoveOperation{InPlace: true, LoginRecovery: &core.MoveLoginRecovery{CompletedOrdinal: 7, RejectedLogin: "rejected"}}
	if got := idleMovePurpose(&operation); got != core.MovePurposeLoginRecovery {
		t.Fatalf("purpose %q", got)
	}
	// Even an acknowledged interruption never makes a login recovery Move
	// interrupt work.
	operation.AcknowledgeInterruption = true
	if got := idleMovePurpose(&operation); got != core.MovePurposeLoginRecovery {
		t.Fatalf("acknowledged purpose %q", got)
	}
	owed := "rejected"
	protocol := core.RelayLoginRecoveryMoveProtocol
	state := core.RelayOperationalState{Execution: core.RelayExecutionStateIdle, RelayProtocolVersion: &protocol, AuthenticationRetryIntent: &owed}
	prepared := core.MovePreparation{InPlace: true}
	if purpose := CheckMoveActivity(&prepared, &state, core.HarnessKindClaude, core.MovePurposeLoginRecovery); purpose != core.MovePurposeLoginRecovery || prepared.Active {
		t.Fatalf("purpose %q, active %v: the owed retry must not make a login recovery Move active", purpose, prepared.Active)
	}
	manual := core.MovePreparation{InPlace: true}
	if purpose := CheckMoveActivity(&manual, &state, core.HarnessKindClaude, ""); purpose != core.MovePurposeManual || !manual.Active {
		t.Fatalf("purpose %q, active %v: a manual Move must warn while the retry is owed", purpose, manual.Active)
	}
}
