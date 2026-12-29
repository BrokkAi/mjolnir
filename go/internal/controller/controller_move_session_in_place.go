// Port of mj-controller/src/controller/move_session/in_place.rs.

// Compatibility checks and notices for same-target in-place Move.

package controller

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// User-facing refusal when a manual same-target Move targets a worker that
// predates Relay Protocol 93 (`RELAY_RETIRED_LOGIN_AND_CONTINUITY_PROTOCOL`).
func PreReleaseWorkerManualRefusal(sessionID string) string {
	return fmt.Sprintf("this session's worker predates credential-preserving in-place Move (relay protocol 93). Restart the agent first; "+
		"that restarts its worker and stops every process it is running. Then move. "+
		"(Run `%s` or choose Restart agent in the UI.)", core.MjCommand("restart --session "+sessionID))
}

// Unattended reloads need a worker that checks for work at bridge retirement.
func PreReleaseWorkerQuotaNotice(sessionID string) string {
	return fmt.Sprintf("automatic quota Move skipped for %s: this session's worker predates "+
		"the final activity check for in-place Move (relay protocol %d required). "+
		"Waiting for quota reset, or run `%s` first.",
		sessionID, core.RelayIdleMoveProtocol, core.MjCommand("restart --session "+sessionID))
}

// Format a deferred environment change notice for a same-target Move.
func DeferredEnvironmentChangeNotice(change string) l10n.Message {
	return l10n.Msg("%s takes effect when this session's environment is next recreated", change)
}

// Validate that a worker supports the requested in-place Move.
func EnsureWorkerSupportsInPlaceMove(sessionID string, workerProtocol uint32, idleFor core.MovePurpose) error {
	if idleFor == core.MovePurposeQuotaRetry && workerProtocol < core.RelayIdleMoveProtocol {
		return errors.New(PreReleaseWorkerQuotaNotice(sessionID))
	}
	if workerProtocol < core.RelayRetiredLoginAndContinuityProtocol {
		return errors.New(PreReleaseWorkerManualRefusal(sessionID))
	}
	if idleFor != "" && workerProtocol < core.RelayIdleMoveProtocol {
		return errors.New("this worker cannot check for new work during Move. Prepare Move again and confirm interruption")
	}
	return nil
}

// CheckMoveActivity binds the interruption warning to the same worker
// capability and activity checks at preparation and acceptance. Older
// in-place workers may interrupt work that starts during staging.
func CheckMoveActivity(preparation *core.MovePreparation, state *core.RelayOperationalState, harness core.HarnessKind, quota bool) core.MovePurpose {
	purpose := core.MovePurposeManual
	if quota && preparation.InPlace && !preparation.CrossHarness {
		purpose = core.MovePurposeQuotaRetry
	}
	if preparation.InPlace && purpose == core.MovePurposeManual &&
		(state.RelayProtocolVersion == nil || *state.RelayProtocolVersion < core.RelayIdleMoveProtocol) {
		preparation.Active = true
	}
	preparation.Active = preparation.Active || !state.SafeToMove(harness, purpose)
	return purpose
}
