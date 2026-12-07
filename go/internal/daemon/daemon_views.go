// Port of mj-daemon/src/daemon/views.rs.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Whether an automatic lifecycle has stopped making progress.
type lifecycleStallProgress interface{ isLifecycleStallProgress() }

type lifecycleStallProgressNotRunning struct{}

// The next possible stall, if the operation currently has a clock.
type lifecycleStallProgressRunning struct {
	value *time.Time
}

type lifecycleStallProgressStalled struct {
	idle time.Duration
	// The stages it is in; empty between stages.
	stages []string
	// The stalled stream, when a transfer owns the idle clock.
	stream *string
	phase  stalledLifecycle
}

func (lifecycleStallProgressNotRunning) isLifecycleStallProgress() {}
func (lifecycleStallProgressRunning) isLifecycleStallProgress()    {}
func (lifecycleStallProgressStalled) isLifecycleStallProgress()    {}

// The lifecycle phase when the stall check asked it to cancel.
type stalledLifecycle int

const (
	stalledLifecycleCancelled stalledLifecycle = iota
	stalledLifecycleAlreadyCancelling
	stalledLifecycleCommitted
)

func (r *RuntimeState) sessionGate() *core.RecoveryGate {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::session_gate")
}

func (r *RuntimeState) requestLifecycleCancel(sessionID string, expectedKind *lifecycleKind, expectedMoveOperationID *string) (bool, *string, lifecycleWatch, bool, error) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::request_lifecycle_cancel")
}

func (r *RuntimeState) persistRestartCancellation(ctx context.Context, sessionID string, intentID *string, pending lifecycleWatch) error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::persist_restart_cancellation")
}

func (r *RuntimeState) CancelLifecycleWithIntent(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::cancel_lifecycle_with_intent")
}

func (r *RuntimeState) CancelContainerUpgrade(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::cancel_container_upgrade")
}

func (r *RuntimeState) cancelSelectedLifecycle(ctx context.Context, sessionID string, expectedKind *lifecycleKind, expectedMoveOperationID *string) error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::cancel_selected_lifecycle")
}

func (r *RuntimeState) CancelLifecycleIfActive(ctx context.Context, sessionID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::cancel_lifecycle_if_active")
}

// Interrupt and join lifecycle owners before closing the session manager
// and database writer.
func (r *RuntimeState) cancelAndWaitLifecycles(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::cancel_and_wait_lifecycles")
}

// Every lifecycle operation running now.
//
// The dashboard receives these through a watch channel built by its own
// poller, which the phone server does not have; rather than plumb that
// channel through the session-manager handle, the phone loop reads the
// same state directly. The read is a mutex acquisition over a small map,
// and it happens once per published snapshot, so it never blocks the
// loop the way an await on the async snapshot path would.
func (r *RuntimeState) ActiveLifecycles() []client.RuntimeLifecycleView {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::active_lifecycles")
}

// Project records and ownership from the same transition boundary.
// Rust: `RuntimeState::active_lifecycles_with`.
func runtimeStateActiveLifecyclesWith(owner *runtimeStateOwner) []client.RuntimeLifecycleView {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::active_lifecycles_with")
}

// The lifecycle state of one in-memory record, or `None` when the daemon
// holds no record for it. Reading one field costs one lock rather than a
// clone of every record, which is what a poll wants.
func (r *RuntimeState) SessionState(sessionID string) (core.SessionState, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::session_state")
}

// One in-memory session record, or `None` when the daemon holds none.
func (r *RuntimeState) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::session_record")
}

func (r *RuntimeState) WorkspaceSessionHandle(ctx context.Context, sessionID string) (sessionruntime.ManagedSessionHandle, error) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::workspace_session_handle")
}

// The lifecycle operation this specific session is running, if any, named
// along with its age. A checkpoint conflicts only with its own session's
// operations, never with another session's (#1010).
func (r *RuntimeState) sessionLifecycleBusy(sessionID string) (sessionLifecycleBusy, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::session_lifecycle_busy")
}

// Any session's running lifecycle operation, named the same way. The
// config-rename guard reports this, so its refusal says which operation
// stands in the way rather than only that one does (#1010).
func (r *RuntimeState) anyLifecycleBusy() (sessionLifecycleBusy, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::any_lifecycle_busy")
}

// In-memory records and ownership sampled with the same lock order as
// completion. A web publish must not pair old records with a new absence
// of ownership, even while its background database reload is in flight.
func (r *RuntimeState) SessionProjection() (core.SnapshotMap[string, core.SessionRecord], []client.RuntimeLifecycleView) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::session_projection")
}

// What the resume dialog lists: every inactive session that is not a
// sub-agent, with the import de-duplication data from the store and from
// every record. Only shared map handles cross the owner lock; the copies
// are made after.
func (r *RuntimeState) resumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::resume_candidates")
}

// The session `mj go` opens in `workspace_id`: `last_session_id` while it
// is still eligible, otherwise the most recently updated eligible one.
func (r *RuntimeState) goStartupSession(workspaceID string, lastSessionID *string) (core.SessionRecord, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::go_startup_session")
}

func (r *RuntimeState) workerControllerProjection() controller.Controller {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::worker_controller_projection")
}

func (r *RuntimeState) controllerProjection() controller.Controller {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::controller_projection")
}

func (r *RuntimeState) activeControllerProjection() controller.Controller {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::active_controller_projection")
}

func (r *RuntimeState) setLifecycleResumeDestination(sessionID string, profileID string, targetID string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::set_lifecycle_resume_destination")
}

// The stages the running lifecycle `operation_id` of `session_id` is in
// now. A waiting upgrade handoff reads this when it names its blockers.
// Empty once that operation has ended or has reported no stage.
func (r *RuntimeState) lifecycleStageLabels(sessionID string, operationID string) []string {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::lifecycle_stage_labels")
}

func (r *RuntimeState) changeLifecycleStage(sessionID string, operationID string, stage core.ProvisionStage, active bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::change_lifecycle_stage")
}

func (r *RuntimeState) allocateLifecycleStreamID(sessionID string, operationID string) (uint64, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::allocate_lifecycle_stream_id")
}

func (r *RuntimeState) recordLifecycleCommandActivity(sessionID string, operationID string, streamID uint64, purpose string, activity core.CommandActivity) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::record_lifecycle_command_activity")
}

// A stage change or stream start wakes a paused clock. Byte progress
// can only postpone a stream's deadline, so it needs no notification.
func (r *RuntimeState) watchLifecycleStall(ctx context.Context, sessionID string, kind lifecycleKind, progressChanged *controller.Notify) (string, bool) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::watch_lifecycle_stall")
}

// Decide and cancel a stall under the same owner lock that records
// provisioning stages and bytes written. An active stream owns the
// clock, even if another stage is waiting for a slot.
func (r *RuntimeState) cancelStalledLifecycle(sessionID string, kind lifecycleKind, bound time.Duration) lifecycleStallProgress {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::cancel_stalled_lifecycle")
}

// Record something the daemon did on its own, for every attached surface
// to report once.
func (r *RuntimeState) pushNotice(sessionID string, text string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::push_notice")
}

// Only safe, deliberately public text may cross the browser boundary.
func (r *RuntimeState) pushPublicNotice(sessionID string, text string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::push_public_notice")
}

func (r *RuntimeState) pushNoticeWithPublicText(text string, publicText string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::push_notice_with_public_text")
}

func (r *RuntimeState) pushSurfaceNotice(sessionID string, text string, publicText *string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::push_surface_notice")
}

// Nested in `push_surface_notice` in Rust.
const pushSurfaceNoticeRetainedNotices int = 32

// Connect the quota poller's wake-up channel. The poller is the daemon's
// only prober; a surface that wants a fresh reading asks the daemon, and
// this is how the ask reaches the poller.
func (r *RuntimeState) attachQuotaRefresh(refresh *core.Unbounded[quotaRefreshIntent]) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::attach_quota_refresh")
}

// Ask the quota poller to probe now. The owner coalesces queued intents.
func (r *RuntimeState) requestQuotaRefresh() error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::request_quota_refresh")
}

// Ask the quota poller to probe these profiles once, even disabled ones.
// A forced probe answers now, off the profile's schedule, even with a
// fresh report.
func (r *RuntimeState) probeQuotaProfiles(requests []accounts.QuotaRefreshRequest, forced bool) error {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::probe_quota_profiles")
}

// Replace what the daemon says about quota alongside the active
// `(cache_identity, refreshed_at_epoch_seconds)` stamp of each surfaced
// report, and attach only projections computed from those exact readings.
func (r *RuntimeState) publishQuotasWithStamps(snapshot client.QuotaSnapshot, reportStamps map[string]struct {
	V0 string
	V1 uint64
}) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::publish_quotas_with_stamps")
}

func (r *RuntimeState) publishQuotaProjections() {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::publish_quota_projections")
}

func (r *RuntimeState) publishedQuotaProjections() []core.ProfileQuotaProjection {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::published_quota_projections")
}

func (r *RuntimeState) reserveMoveDestination(sessionID string, operationID string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::reserve_move_destination")
}

func (r *RuntimeState) setLifecycleNotice(sessionID string, operationID string, notice string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::set_lifecycle_notice")
}

func (r *RuntimeState) interruptOperation(sessionID string, operationID string) {
	panic("unported: mj-daemon/src/daemon/views.rs RuntimeState::interrupt_operation")
}
