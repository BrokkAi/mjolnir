// Port of mj-controller/src/controller/worker_restart.rs.

// Replacing a session's worker process in place.
//
// Two things ask for this: a checkpoint whose ACP turn will not finish, and a
// session whose worker predates the controller now talking to it. Both stop
// the worker, install the binary this controller would provision, start it
// and reconnect, so the sequence lives here once and each caller supplies
// only what it tells the operator.

package controller

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// How long a restarted worker has to recover its journal, bind `control.sock`
// and report a ready ACP session. Journal recovery over a long transcript
// runs before the socket exists, so this has to outlast it.
const workerRestartTimeout time.Duration = 300 * time.Second

// How long a quiet session's upgrade waits for its actor and its lease.
const upgradeLeaseTimeout time.Duration = 5 * time.Second

type workerSwap struct {
	purpose   workerSwapPurpose
	interrupt bool
}

type workerSwapPurpose int

const (
	workerSwapPurposeRestart workerSwapPurpose = iota
	workerSwapPurposeSuspendUpgrade
)

func (w workerSwapPurpose) actionPhrase() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::action_phrase")
}

func (w workerSwapPurpose) prepareAdmissionLabel() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::prepare_admission_label")
}

func (w workerSwapPurpose) swapAdmissionLabel() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::swap_admission_label")
}

func (w workerSwapPurpose) interruptCommandPrefix() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::interrupt_command_prefix")
}

func (w workerSwapPurpose) busyRefusalMessage(sessionID string, state string) string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::busy_refusal_message")
}

func (w workerSwapPurpose) containerUpgradeRefusal() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::container_upgrade_refusal")
}

func (w workerSwapPurpose) restartInProgressRefusal() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::restart_in_progress_refusal")
}

func (w workerSwapPurpose) drainingContext() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerSwapPurpose::draining_context")
}

// The worker was stopped so it could be replaced, and no worker came back:
// the binary swap, start, connect, or ACP readiness after it failed. The
// session has no live worker until something restarts one.
type WorkerRestartLeftNoWorker struct{}

// Whether a failed operation left the session without a live worker.
//
// The marker is carried by the error, not by its text. Callers wrap
// restart errors in further context, and `anyhow`'s downcast walks those
// layers, so added context does not hide it.
// Rust: `WorkerRestartLeftNoWorker::marks`.
func WorkerRestartLeftNoWorkerMarks(errorArg error) bool {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerRestartLeftNoWorker::marks")
}

// Rust: `Display::fmt`.
func (w *WorkerRestartLeftNoWorker) Error() string {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerRestartLeftNoWorker::fmt")
}

// After a restarted worker has answered once, only a dead transport proves
// the worker is gone again; any other failure leaves a live worker behind.
func markIfTransportDied(errorArg error) error {
	panic("unported: mj-controller/src/controller/worker_restart.rs mark_if_transport_died")
}

// Apply the same boot observation decision as reconnect recovery.
func workerRestartObservation(sessionID string, connection *sessionruntime.StandaloneSession, desiredBuild string) (core.WorkerRestartMachineEffect, error) {
	panic("unported: mj-controller/src/controller/worker_restart.rs worker_restart_observation")
}

// Settle only a boot the same decision accepts on reconnect.
func ensureWorkerRestartReady(sessionID string, connection *sessionruntime.StandaloneSession, desiredBuild string) error {
	panic("unported: mj-controller/src/controller/worker_restart.rs ensure_worker_restart_ready")
}

// What one restart tells the operator at each step. The steps are identical;
// only the reason differs, and a diagnostic that named the wrong reason would
// send someone looking in the wrong place.
type workerRestartMessages struct {
	Stop          string
	Replace       string
	Start         string
	Connect       string
	ProjectMemory string
	NativeSession string
}

type installedWorkerRestart struct {
	Backend              *core.TargetsTargetLocator
	WorkerRoot           string
	Reconnect            *core.CommandSpec
	Launch               *core.WorkerLaunchConfig
	Prepared             bool
	DiscardQueuedPrompts *string
	StagedAwsProfile     **string // Rust: Option<Option<&str>>; nil is the outer None.
	SwapAdmission        *core.UpgradeWork
	Messages             *workerRestartMessages
}

// A wedged ACP turn is being killed so a checkpoint barrier can be admitted.
var restartForCheckpoint = workerRestartMessages{Stop: "stop wedged Mjolnir worker before retrying checkpoint", Replace: "replace Mjolnir worker binary before retrying checkpoint", Start: "start Mjolnir worker after interrupting a wedged ACP turn", Connect: "connect to Mjolnir worker after restarting it for checkpoint", ProjectMemory: "project memory will not be synchronized after checkpoint worker restart", NativeSession: "wait for ACP session after restarting the worker for checkpoint"}

// A quiet session is being moved onto the worker binary this controller
// would install.
var restartForUpgrade = workerRestartMessages{Stop: "stop the Mjolnir worker before installing the current binary", Replace: "install the current Mjolnir worker binary", Start: "start Mjolnir worker on the current binary", Connect: "connect to Mjolnir worker after upgrading its binary", ProjectMemory: "project memory will not be synchronized after the worker upgrade", NativeSession: "wait for ACP session after upgrading the worker"}

// What an upgrade attempt found. Nothing here is a failure: a worker that is
// already current and a session that started working again are both ordinary.
type WorkerUpgradeOutcome interface{ isWorkerUpgradeOutcome() }

// The worker was replaced and the managed session now speaks to one
// running this build.
type WorkerUpgradeOutcomeUpgraded struct {
	Build string
}

// The worker already runs the binary this controller would install.
type WorkerUpgradeOutcomeAlreadyCurrent struct {
	Build string
}

// The session was working when the upgrade reached it. A worker restart
// would have killed that work, so nothing was touched.
type WorkerUpgradeOutcomeDeferred struct{}

func (WorkerUpgradeOutcomeUpgraded) isWorkerUpgradeOutcome()       {}
func (WorkerUpgradeOutcomeAlreadyCurrent) isWorkerUpgradeOutcome() {}
func (WorkerUpgradeOutcomeDeferred) isWorkerUpgradeOutcome()       {}

// The build the session's worker runs now, or `None` when the attempt
// stood down without establishing one.
// Rust: `WorkerUpgradeOutcome::build`.
func WorkerUpgradeOutcomeBuild(self WorkerUpgradeOutcome) (string, bool) {
	panic("unported: mj-controller/src/controller/worker_restart.rs WorkerUpgradeOutcome::build")
}

// Whether a worker that reported `reported` in hello has the compatibility
// identity of the binary this controller would provision.
//
// A missing or different identity cannot establish compatibility.
func workerRunsInstalledBuild(reported *string, installed string) bool {
	panic("unported: mj-controller/src/controller/worker_restart.rs worker_runs_installed_build")
}

// A reconstructed pathname cannot repair a process's unlinked cwd.
// Reuse the upgrade reservation before replacing only this parent.
func (c *Controller) restartWorkerAfterCheckoutRecovery(ctx context.Context, sessionID string, discardQueue bool, stagedAwsProfile *string, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::restart_worker_after_checkout_recovery")
}

// Replace a session's worker with the binary this controller would
// install, when the session is quiet and its worker is incompatible.
//
// `reported_build` is the compatibility identity the worker gave the
// observer that asked for this. It only saves work: a match returns
// before anything is leased.
// The decision that matters is taken again under the lease, against a
// snapshot read from the worker itself, because a session can start
// working between an observation and this call.
func (c *Controller) UpgradeSessionWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, reportedBuild *string) (WorkerUpgradeOutcome, error) {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::upgrade_session_worker")
}

// Upgrade an older worker in place before an OriginDelta suspend instead
// of falling back to version-2 capture. Unlike `upgrade_session_worker`,
// Explicit closes may interrupt a turn; automatic closes defer if busy.
func (c *Controller) upgradeSessionWorkerForSuspend(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, interrupt bool, onAccepted func()) func(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::upgrade_session_worker_for_suspend")
}

func (c *Controller) replaceSessionWorkerFor(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, swapOptions workerSwap, onAccepted func()) func(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::replace_session_worker_for")
}

// Replace the worker in its existing environment and retain its journal.
func (c *Controller) RestartSessionWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, interrupt bool, onAccepted func()) error {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::restart_session_worker")
}

// Stop the worker, install the binary this controller would provision,
// start it and reconnect to the session it recovers.
func (c *Controller) restartWorkerWithInstalledBinary(ctx context.Context, sessionID string, executor core.CommandExecutor, restart installedWorkerRestart) (sessionruntime.StandaloneSession, error) {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::restart_worker_with_installed_binary")
}

// The part of a restart after its stop: install the binary unless it is
// `prepared`, start the worker on the existing worker root, connect with
// the long restart timeout, and wait until its harness has loaded its
// native session. A worker may already be executing durable work when
// its native session becomes ready.
func (c *Controller) startInstalledWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, restart installedWorkerRestart) (sessionruntime.StandaloneSession, error) {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::start_installed_worker")
}

// Observe a detached launch without requiring accepted work to finish.
// The durable intent lets another daemon continue this observation.
func (c *Controller) observeStartedWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, restart installedWorkerRestart) (sessionruntime.StandaloneSession, error) {
	panic("unported: mj-controller/src/controller/worker_restart.rs Controller::observe_started_worker")
}
