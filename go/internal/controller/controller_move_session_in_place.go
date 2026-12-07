// Port of mj-controller/src/controller/move_session/in_place.rs.

// Compatibility checks and notices for same-target in-place Move.

package controller

// User-facing refusal when a manual same-target Move targets a worker that
// predates Relay Protocol 93 (`RELAY_RETIRED_LOGIN_AND_CONTINUITY_PROTOCOL`).
func PreReleaseWorkerManualRefusal(sessionID string) string {
	panic("unported: mj-controller/src/controller/move_session/in_place.rs pre_release_worker_manual_refusal")
}

// Notice for automatic quota Move when the worker predates Relay Protocol 93.
func PreReleaseWorkerQuotaNotice(sessionID string) string {
	panic("unported: mj-controller/src/controller/move_session/in_place.rs pre_release_worker_quota_notice")
}

// Format a deferred environment change notice for a same-target Move.
func DeferredEnvironmentChangeNotice(change string) string {
	panic("unported: mj-controller/src/controller/move_session/in_place.rs deferred_environment_change_notice")
}

// Validate that a worker supports Slice 5A in-place moves.
func EnsureWorkerSupportsInPlaceMove(sessionID string, workerProtocol uint32, isAutomaticQuota bool) error {
	panic("unported: mj-controller/src/controller/move_session/in_place.rs ensure_worker_supports_in_place_move")
}
