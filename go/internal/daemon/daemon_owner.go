// Port of mj-daemon/src/daemon/owner.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type pollableWorkerInputs struct {
	ids     []string
	config  core.Config
	records core.StateState
	moves   core.SnapshotMap[string, core.MoveOperation]
}

type workerInputsPublication struct {
	records core.StateState
	moves   core.SnapshotMap[string, core.MoveOperation]
	inputs  *pollableWorkerInputs
}

// An in-place Move that has captured a relay store id for its dispatch hold
// (and may have staged destination profile files on disk) without completing
// `RestartHarnessInPlace` leaves disk potentially ahead of `session.last_profile`.
// Fence credential sync until the Move either completes the restart or
// confirms source files intact and clears the store fence.
func moveFencesInPlaceCredentials(op *core.MoveOperation) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs move_fences_in_place_credentials")
}

func (p *pollableWorkerInputs) sessionIsCurrent(owner *runtimeStateOwner, sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs PollableWorkerInputs::session_is_current")
}

func (p *pollableWorkerInputs) sessionConfigIsCurrent(record *core.SessionRecord, config *core.Config) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs PollableWorkerInputs::session_config_is_current")
}

func (p *pollableWorkerInputs) stagedCredentialsWithCache(wakes *sessionruntime.CredentialWakes, cancellation context.Context, reprobeNonOwned bool) sessionruntime.StagedCredentialSessions {
	panic("unported: mj-daemon/src/daemon/owner.rs PollableWorkerInputs::staged_credentials_with_cache")
}

func (p *pollableWorkerInputs) prepareCredentials(schemes map[string]bool, staged sessionruntime.StagedCredentialSessions) []core.CredentialSyncTarget {
	panic("unported: mj-daemon/src/daemon/owner.rs PollableWorkerInputs::prepare_credentials")
}

func (p *pollableWorkerInputs) controller() controller.Controller {
	panic("unported: mj-daemon/src/daemon/owner.rs PollableWorkerInputs::controller")
}

func (p *pollableWorkerInputs) prepare() []sessiontypes.RelaySessionTarget {
	panic("unported: mj-daemon/src/daemon/owner.rs PollableWorkerInputs::prepare")
}

// Records, control ownership and eligibility change under one lock. External
// work receives copied inputs and reports its result back to this owner.
type runtimeStateOwner struct {
	controllerField controller.Controller
	roleSync        *core.Unbounded[roleSyncRequest]
	// The snapshot last handed to the persistence task. `None` after a write
	// failed, so the next install retries the transition it swallowed.
	lastRoleSnapshot *core.RoleAssignmentSnapshot
	configSnapshot   core.SharedSnapshot[core.Config]
	lifecycle        map[string]activeLifecycle
	lifecycleIntents map[string][]struct{}
	closeRequested   map[string]struct{}
	indexes          recordIndexes
	sessions         core.SnapshotMap[string, client.RuntimeSessionView]
	// The transcript tail of every view in `sessions` that has a projection.
	// Only [`Self::publish_view`] and the removals beside `sessions` change
	// it, so the two never disagree about which sessions are published.
	transcripts core.SnapshotMap[string, client.SessionTail]
	// Sessions the session manager is told to run a relay actor for. Only
	// these hold a live view: a retired actor publishes no final view.
	relaySessions      map[string]struct{}
	backgroundPolicies map[string]backgroundPolicyState
	completed          []struct {
		V0 string
		V1 string
	}
	store            storeState
	credentialInputs *struct {
		V0 *pollableWorkerInputs
		V1 map[string]struct{}
	}
	workerInputs *workerInputsPublication
	// Told when a reviewer child's session ends, so an open review does not
	// wait forever for a report the child can no longer give.
	reviewerEnded reviewerEnded
	// Wakes the quota telemetry task when `[subagents.*]` or `[review]`
	// changes, so refresh-time role protection follows an edited config
	// within seconds instead of the 10-minute poll.
	quotaReserveRefresh *controller.Notify
}

type roleSyncRequest struct {
	snapshot     core.RoleAssignmentSnapshot
	observedAtMs int64
	// Answers `Ok(())` once the snapshot is persisted, or the write's failure.
	ack *sessionruntime.OneshotSender[sessionruntime.Result[struct{}]]
	// Held from the queue until SQLite answers, so a daemon handoff waits for
	// every accepted role-change write. Absent once the handoff has closed
	// admission; the shutdown epilogue still drains the queue.
	admission *core.UpgradeWork
}

// Receives a reviewer child's session id and why its session ended.
type reviewerEnded = func(string, string)

// Why a reviewer child's session just ended, when this change is the one
// that ended it: it left a live state for a terminal one, or its record was
// removed (a destroy). Any other change, and any other session, is `None`.
func reviewerChildEnd(before *core.StateState, id string, after *core.SessionRecord) (string, bool) {
	panic("unported: mj-daemon/src/daemon/owner.rs reviewer_child_end")
}

type storeState interface{ isStoreState() }

type storeStateBootstrap struct{}

type storeStateCurrent struct {
	value *store.CommittedState
}

type storeStateUnavailable struct {
	value string
}

func (storeStateBootstrap) isStoreState()   {}
func (storeStateCurrent) isStoreState()     {}
func (storeStateUnavailable) isStoreState() {}

func (r *runtimeStateOwner) installCredentials(inputs *pollableWorkerInputs, closing map[string]struct{}, targetsArg []core.CredentialSyncTarget, publication *sessionruntime.WatchSender[[]core.CredentialSyncTarget], wake *sessionruntime.CredentialWakes) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::install_credentials")
}

func (r *runtimeStateOwner) projectedRecords() core.SnapshotMap[string, core.SessionRecord] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::projected_records")
}

func (r *runtimeStateOwner) committed() *store.CommittedState {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::committed")
}

func (r *runtimeStateOwner) committedSnapshot() *store.CommittedState {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::committed_snapshot")
}

func (r *runtimeStateOwner) controller() *controller.Controller {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::controller")
}

// Record the sessions the manager now runs actors for and drop the view
// of every other one. Returns whether a published view went away.
func (r *runtimeStateOwner) installRelaySessions(sessions map[string]struct{}) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::install_relay_sessions")
}

// Whether a view for `session_id` comes from an actor the manager is
// still meant to run. A late view from a retired actor does not.
func (r *runtimeStateOwner) runsRelayActor(sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::runs_relay_actor")
}

func (r *runtimeStateOwner) seedMaterialized(seed map[string]client.RuntimeMaterializedSession) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::seed_materialized")
}

// Record the view a relay actor published, and bring the session's
// transcript tail to it. A view without a projection has no tail.
func (r *runtimeStateOwner) publishView(sessionID string, view client.ManagedSessionView) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::publish_view")
}

func (r *runtimeStateOwner) installConfig(config core.Config) *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::install_config")
}

func (r *runtimeStateOwner) roleSyncBarrier() *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::role_sync_barrier")
}

// Forget the persisted marker after a failed write so the next install
// retries the transition, unless a newer snapshot already replaced it.
func (r *runtimeStateOwner) invalidateRoleSnapshot(snapshot *core.RoleAssignmentSnapshot) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::invalidate_role_snapshot")
}

func (r *runtimeStateOwner) setRoleSync(sender *core.Unbounded[roleSyncRequest]) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::set_role_sync")
}

func (r *runtimeStateOwner) closeRoleSync() {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::close_role_sync")
}

func (r *runtimeStateOwner) editSessions(edit func(*core.SnapshotMap[string, core.SessionRecord]) any) any {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::edit_sessions")
}

// Rust: `RuntimeStateOwner::new`.
func newRuntimeStateOwner(controllerArg controller.Controller, reviewerEnded reviewerEnded) runtimeStateOwner {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::new")
}

func (r *runtimeStateOwner) installController(controllerArg controller.Controller) *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::install_controller")
}

func (r *runtimeStateOwner) observeCommitted(committed *store.CommittedState) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::observe_committed")
}

func (r *runtimeStateOwner) recordsChanged(before *core.StateState) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::records_changed")
}

func (r *runtimeStateOwner) ensureAvailable() error {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::ensure_available")
}

func (r *runtimeStateOwner) completeLifecycle(sessionID string, operationID string, result lifecycleResult) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::complete_lifecycle")
}

// Nested in `complete_lifecycle` in Rust.
const completeLifecycleRetainedOutcomes int = 256

func (r *runtimeStateOwner) workerIsOwned(sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::worker_is_owned")
}

func (r *runtimeStateOwner) pollableWorkerIDs() []string {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::pollable_worker_ids")
}

func (r *runtimeStateOwner) pollableWorkerInputs() *pollableWorkerInputs {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeStateOwner::pollable_worker_inputs")
}

func (r *RuntimeState) credentialSyncSkips(profileID string, fanout bool, causedBy *string, present func(string) bool) []struct {
	V0 string
	V1 string
} {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_sync_skips")
}

func (r *RuntimeState) credentialSessionIDs() core.SnapshotMap[string, core.SessionRecord] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_session_ids")
}

func (r *RuntimeState) credentialSessionEnded(sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_session_ended")
}

func (r *RuntimeState) credentialProfileSourceIsCurrent(target *core.CredentialSyncTarget) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_profile_source_is_current")
}

func (r *RuntimeState) credentialTargetIsCurrent(target *core.CredentialSyncTarget) (bool, error) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_target_is_current")
}

func (r *RuntimeState) subagentReportParentIDs() []string {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::subagent_report_parent_ids")
}

// A record publication is visible before its writer reply. Refreshing at
// this boundary ensures every decision observes that publication together
// with control ownership, even before the background subscriber wakes up.
func (r *RuntimeState) owner() *runtimeStateOwner {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::owner")
}

// Rust: `CredentialSyncRuntime::pending_retired_logins`.
func (r *RuntimeState) PendingRetiredLogins(sessionID string) ([]core.PendingRetiredLogin, error) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::pending_retired_logins")
}

// Rust: `CredentialSyncRuntime::clear_pending_retired_login`.
func (r *RuntimeState) ClearPendingRetiredLogin(sessionID string, operationID string) error {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::clear_pending_retired_login")
}

// Rust: `CredentialSyncRuntime::retired_login_move_active`.
func (r *RuntimeState) RetiredLoginMoveActive(sessionID string, operationID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::retired_login_move_active")
}

// Rust: `CredentialSyncRuntime::credential_profile`.
func (r *RuntimeState) CredentialProfile(profileID string) (core.HarnessProfile, bool) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_profile")
}

// Rust: `CredentialSyncRuntime::credential_targets`.
func (r *RuntimeState) CredentialTargets() *sessionruntime.WatchSender[[]core.CredentialSyncTarget] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_targets")
}

// Rust: `CredentialSyncRuntime::credential_session_ids`.
func (r *RuntimeState) CredentialSessionIDs() core.SnapshotMap[string, core.SessionRecord] {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_session_ids")
}

// Rust: `CredentialSyncRuntime::credential_session_ended`.
func (r *RuntimeState) CredentialSessionEnded(sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_session_ended")
}

// Rust: `CredentialSyncRuntime::credential_profile_source_is_current`.
func (r *RuntimeState) CredentialProfileSourceIsCurrent(target *core.CredentialSyncTarget) bool {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_profile_source_is_current")
}

// Rust: `CredentialSyncRuntime::credential_target_is_current`.
func (r *RuntimeState) CredentialTargetIsCurrent(target *core.CredentialSyncTarget) (bool, error) {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_target_is_current")
}

// Rust: `CredentialSyncRuntime::credential_sync_skips`.
func (r *RuntimeState) CredentialSyncSkips(profileID string, fanout bool, causedBy *string, present func(string) bool) []struct {
	V0 string
	V1 string
} {
	panic("unported: mj-daemon/src/daemon/owner.rs RuntimeState::credential_sync_skips")
}

func materializedOnly(sessionID string, materialized core.SharedSnapshot[client.RuntimeMaterializedSession]) client.RuntimeSessionView {
	panic("unported: mj-daemon/src/daemon/owner.rs materialized_only")
}

func loadMaterializedSeed() (map[string]client.RuntimeMaterializedSession, error) {
	panic("unported: mj-daemon/src/daemon/owner.rs load_materialized_seed")
}
