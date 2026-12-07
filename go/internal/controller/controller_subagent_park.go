// Port of mj-controller/src/controller/subagent_park.rs.

// Parking a sub-agent whose turn has ended, and starting it again.
//
// A sub-agent child runs inside its parent's target, and in a container every
// live child's harness holds hundreds of threads against the container's pids
// limit (#1161). A child that has finished its turn, and whose parent has
// been told so, therefore gives its processes back: its worker is stopped and
// its record says [`SessionState::Parked`]. Everything else stays: the
// record, the relation to the parent, the borrowed target locator, and the
// worker root with its relay journal and the harness's native session id. A
// parked child is started again in place, with the same sequence a worker
// restart uses, when its parent gives it more input.
//
// The daemon runs both as lifecycle operations of the child, so they are
// serialized with its close, suspend, destroy and each other.

package controller

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// How long a park waits for the child's session actor to exist.
const parkActorTimeout time.Duration = 5 * time.Second

// How long a park waits, after recording `Parked`, for the session manager
// to drop the child. The manager rereads the store twice a second.
const parkReleaseTimeout time.Duration = 15 * time.Second

// What an unpark tells the operator at each step of the restart it runs.
var restartFromParked = workerRestartMessages{Stop: "stop the parked sub-agent's worker", Replace: "install the current Mjolnir worker binary for the parked sub-agent", Start: "start the parked sub-agent's worker", Connect: "connect to the parked sub-agent's worker after starting it", ProjectMemory: "project memory will not be synchronized for the restarted sub-agent", NativeSession: "wait for the parked sub-agent's harness to load its conversation"}

// How one park attempt ended. Only [`ParkOutcome::Parked`] changed anything.
type ParkOutcome int

const (
	// The worker was stopped and the record says `Parked`.
	ParkOutcomeParked ParkOutcome = iota
	// The child had work in flight or queued, such as a prompt its parent
	// sent after the turn ended, so it was left running.
	ParkOutcomeBusy
	// The child is not a running sub-agent any more (it is closing, already
	// parked, or gone), so there was nothing to park.
	ParkOutcomeNotRunning
)

// An executor for stopping what a failed unpark started. The unpark's own
// executor may be the reason it failed, cancelled by a close of the child.
const FailedStartupCleanupTimeout time.Duration = 30 * time.Second

func FailedLaunchCleanupExecutor() core.CancellableProcessExecutor {
	panic("unported: mj-controller/src/controller/subagent_park.rs failed_launch_cleanup_executor")
}

// Say plainly that a sub-agent could not start because its target ran out of
// process slots, when `error` shows that, with the container's pid counts
// when they can be read; return any other error unchanged.
//
// The read is best effort, bounded by [`targets::PIDS_USAGE_READ_TIMEOUT`],
// and itself fails in a container that is completely full, which the
// message then says.
func explainProcessExhaustion(errorArg error, backend *core.TargetsTargetLocator, sessionID string) error {
	panic("unported: mj-controller/src/controller/subagent_park.rs explain_process_exhaustion")
}

// Delete a stopped worker's daemon-return notice, ignoring a missing file.
//
// The caller must have confirmed the worker exited first. The notice names a
// wake that a parked child must not receive later, and a live worker still
// owns writes under its root, so this runs only after
// `stop_worker_after_target_recovery` returned.
func removeDaemonReturnNotice(executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) {
	panic("unported: mj-controller/src/controller/subagent_park.rs remove_daemon_return_notice")
}

// Stop a running sub-agent's worker while it is idle, and record it as
// parked.
//
// The worker is reserved the way an idle worker upgrade reserves it: the
// actor's connection is leased only while the worker reports nothing
// running or queued, and the worker holds an idle barrier until it is
// stopped. A prompt that reaches the actor meanwhile waits behind the
// lease. The lease is kept until the session manager has dropped the
// child, which it does once the store says `Parked`, so such a prompt is
// rejected as undelivered rather than sent to a stopped worker; the
// caller that sent it can start the child again and resend it.
//
// Any failure before the record changes leaves the child running: the
// lease is dropped and the actor reconnects, restarting the worker if the
// stop got that far.
func (c *Controller) ParkSubagentWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, quotaOrdinal *uint64) (ParkOutcome, error) {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::park_subagent_worker")
}

// Stop a sub-agent whose first prompt can never run and record it as
// failed with `cause`, so every surface shows the failure instead of an
// idle session holding a worker (I1-2). It is stopped exactly as a park
// stops a child, behind the same idle reservation, and keeps its record,
// relation and target; its close settles without a checkpoint (see
// [`super::has_nothing_to_checkpoint`]).
//
// A child that took work meanwhile is left running and
// [`ParkOutcome::Busy`] is returned. [`ParkOutcome::Parked`] means the
// worker was stopped and the record now says `Error`.
func (c *Controller) FailSubagentStartWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, cause string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (ParkOutcome, error) {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::fail_subagent_start_worker")
}

// The stop behind a park and a failed start: the record becomes
// `Parked`, or `Error` with `failure` as its cause.
func (c *Controller) stopIdleSubagentWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, failure *string, quotaOrdinal *uint64) (ParkOutcome, error) {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::stop_idle_subagent_worker")
}

// Adopt a copied native login after its writer has stopped. Shared links
// and push-only exports are excluded by the core login descriptor.
func (c *Controller) harvestStoppedLogin(ctx context.Context, sessionID string, session *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::harvest_stopped_login")
}

// Nested in `harvest_stopped_login` in Rust.
type harvestStoppedLoginStagedOwnershipProfile struct {
	profileID string
}

// Pull a refreshed native login from a stopped sub-agent's staged home back
// into the canonical profile store before `Parked` is published (#1633).
//
// Keyed by `session.last_profile`, which is the profile the stopped home
// was staged for. Failures are logged rather than aborting `Parked`
// publication because the worker is already stopped.
func (c *Controller) harvestParkedLogin(ctx context.Context, sessionID string, session *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::harvest_parked_login")
}

// Finish a durable parked Move boot before admitting destination work.
func (c *Controller) settlePendingParkedMoveBoot(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::settle_pending_parked_move_boot")
}

// Accept a durable wake, launch the worker, and observe native readiness.
// Preparation and readiness hold no daemon admission. Once the wake is
// accepted, a proved dead worker settles with its failure; uncertain
// liveness leaves the active record and boot intent for recovery.
// It never stops a worker that may have resumed accepted work.
func (c *Controller) UnparkSubagentWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, moveDestination *struct {
	V0 *core.SessionRecord
	V1 core.ParkedMoveLaunch
}, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/subagent_park.rs Controller::unpark_subagent_worker")
}
