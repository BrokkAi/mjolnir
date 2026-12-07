// Port of mj-daemon/src/daemon/subagent_park.rs.

// The daemon's side of parking sub-agents (#1161): each park and unpark is a
// lifecycle operation of the child, so the per-session lifecycle map
// serializes it with the child's close, suspend, destroy and every other
// park or unpark. The work itself is in `mj_controller::controller::subagent_park`.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// How long a whole park may run: an idle reservation, one stop, one write.
const parkTimeout time.Duration = 120 * time.Second

// Preparation may download a harness; it holds no daemon handoff admission.
const unparkTimeout time.Duration = 600 * time.Second

func startupWorkerIsTerminal(state *core.SessionState) bool {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs startup_worker_is_terminal")
}

func startupWorkerStopped(ctx context.Context, sessionID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs startup_worker_stopped")
}

func (r *RuntimeState) installReportBackend(backend *ApiBackend) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::install_report_backend")
}

func (r *RuntimeState) quotaReportBackend() *ApiBackend {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::quota_report_backend")
}

func (r *RuntimeState) reconcileParentReports(ctx context.Context, parentID string) error {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::reconcile_parent_reports")
}

// What a session's live worker says about the processes its last
// finished turn left running. A session that may be running but has no
// connected worker view is `Unknown`, not empty.
func (r *RuntimeState) workLiveness(ctx context.Context, sessionID string) core.Liveness {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::work_liveness")
}

// Ask an idle child's worker to stop the background tasks its harness
// tracks, the capability behind `mj stop-task`. Nothing is stopped while a
// turn runs or a prompt is queued. One failed stop never skips the rest,
// and a task that already ended is not a failure. The whole step is bound
// by [`PARK_TIMEOUT`], the park's own bound; a step that runs out leaves
// the idle reservation to refuse the park, which is retried.
func (r *RuntimeState) stopIdleBackgroundTasks(ctx context.Context, sessionID string) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::stop_idle_background_tasks")
}

// Park a sub-agent whose turn ended and whose parent was told. A child
// that has work in flight or queued, or that is no longer running, is
// left as it is. Any failure leaves the child running; the caller logs it.
func (r *RuntimeState) ParkSubagent(ctx context.Context, childSessionID string) (controller.ParkOutcome, error) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::park_subagent")
}

// Publish startup failure only after the child's worker has stopped.
// A busy worker keeps ownership of its original input.
func (r *RuntimeState) failSubagentStart(ctx context.Context, childSessionID string, groupID string, cause string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::fail_subagent_start")
}

// The park lifecycle: stop an idle child's worker and record it
// `Parked`, or `Error` with `failure`.
func (r *RuntimeState) stopIdleSubagent(ctx context.Context, childSessionID string, failure *string) (controller.ParkOutcome, error) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::stop_idle_subagent")
}

// Accept a durable wake and launch the worker. Its actor observes startup
// independently, including after daemon replacement.
func (r *RuntimeState) UnparkSubagent(ctx context.Context, childSessionID string) error {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::unpark_subagent")
}

func (r *RuntimeState) childParkSnapshot(child string) (*core.SessionRecord, bool) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::child_park_snapshot")
}

// Whether a park of this child has started and not finished.
func (r *RuntimeState) SubagentParkRunning(child string) bool {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::subagent_park_running")
}

// Wait for a park of this child that is still running, if there is one.
func (r *RuntimeState) waitForSubagentPark(ctx context.Context, childSessionID string) {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeState::wait_for_subagent_park")
}

func (r *runtimeStateOwner) subagentParkRunning(child string) bool {
	panic("unported: mj-daemon/src/daemon/subagent_park.rs RuntimeStateOwner::subagent_park_running")
}
