// Port of mj-controller/src/controller/move_session/in_place.rs.

// Compatibility checks and notices for same-target in-place Move.

package controller

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// User-facing refusal when a manual same-target Move targets a worker that
// predates Relay Protocol 93 (`RELAY_RETIRED_LOGIN_AND_CONTINUITY_PROTOCOL`).
func PreReleaseWorkerManualRefusal(sessionID string) string {
	return fmt.Sprintf("this session's worker predates credential-preserving in-place Move (relay protocol 93). Restart the agent first; "+
		"that restarts its worker and stops every process it is running. Then move. "+
		"(Run `mj restart --session %s` or choose Restart agent in the UI.)", sessionID)
}

// Unattended reloads need a worker that checks for work at bridge retirement.
func PreReleaseWorkerQuotaNotice(sessionID string) string {
	return fmt.Sprintf("automatic quota Move skipped for %s: this session's worker predates "+
		"the final activity check for in-place Move (relay protocol %d required). "+
		"Waiting for quota reset, or run `mj restart --session %s` first.",
		sessionID, core.RelayIdleReloadProtocol, sessionID)
}

// Format a deferred environment change notice for a same-target Move.
func DeferredEnvironmentChangeNotice(change string) string {
	return fmt.Sprintf("%s takes effect when this session's environment is next recreated", change)
}

// Validate that a worker supports the requested in-place Move.
func EnsureWorkerSupportsInPlaceMove(sessionID string, workerProtocol uint32, isAutomaticQuota bool) error {
	if isAutomaticQuota && workerProtocol < core.RelayIdleReloadProtocol {
		return errors.New(PreReleaseWorkerQuotaNotice(sessionID))
	}
	if workerProtocol < core.RelayRetiredLoginAndContinuityProtocol {
		return errors.New(PreReleaseWorkerManualRefusal(sessionID))
	}
	return nil
}
