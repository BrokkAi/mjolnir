// Port of mj-controller/src/controller/lifecycle/origin_delta.rs.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

const missingWireExitStatus int32 = 44

// One poll of the original worker during a stop.
type workerPoll interface{ isWorkerPoll() }

type workerPollExited struct{}

type workerPollAlive struct {
	value *core.SuspendProgress
}

func (workerPollExited) isWorkerPoll() {}
func (workerPollAlive) isWorkerPoll()  {}

type originDeltaSuspend struct {
	sessionID            string
	backend              core.TargetsTargetLocator
	root                 string
	checkout             string
	childSessions        []string
	operation            string
	requestRecordedField bool
	acceptedField        bool
}

func quiesceRejection(errorArg error) (error, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs quiesce_rejection")
}

func untilShutdown(ctx context.Context, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs until_shutdown")
}

func untilInterrupted(ctx context.Context, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs until_interrupted")
}

func quiescenceHandedOff() error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs quiescence_handed_off")
}

// Shell function the batched wire reads probe through: print the file, or
// exit [`MISSING_WIRE_EXIT_STATUS`] when it does not exist.
const readFileSh = "read_file() { if [ -e \"$1\" ]; then exec cat -- \"$1\"; fi; exit 44; }\n"

// Read `names` under `root` at the worker's target, one `Option` per name:
// `None` when the file does not exist. Everything one decision needs is read
// in one command (a local worker reads the files directly), so callers read
// a fresh batch at each decision point and consume it at once; a batch kept
// across a worker upgrade, a delivery readback, a wait, or a start would be
// stale.
func readWireBatch(backend *core.TargetsTargetLocator, sessionID string, root string, names []string, purpose string, executor core.CommandExecutor) ([]*[]byte, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs read_wire_batch")
}

func wireFrame(probes map[string]core.CommandOutput, name string) ([]byte, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs wire_frame")
}

func decodeWire[T any](root string, name string, bytesArg *[]byte) (T, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs decode_wire")
}

func readWire[T any](backend *core.TargetsTargetLocator, sessionID string, root string, name string, executor core.CommandExecutor) (T, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs read_wire")
}

func writeWire(backend *core.TargetsTargetLocator, sessionID string, root string, name string, value any, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs write_wire")
}

func removeWireFiles(backend *core.TargetsTargetLocator, sessionID string, root string, names []string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs remove_wire_files")
}

func readLaunchConfig(backend *core.TargetsTargetLocator, sessionID string, root string, executor core.CommandExecutor) (core.WorkerLaunchConfig, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs read_launch_config")
}

func workerIdentityIsAlive(backend *core.TargetsTargetLocator, sessionID string, root string, worker core.WorkerIdentity, executor core.CommandExecutor, allowUnsupported bool) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs worker_identity_is_alive")
}

func checkoutHasOriginRemote(git checkpoint.GitCommandRunner, repository string) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs checkout_has_origin_remote")
}

func managedOriginOverride(worktree *core.ManagedWorktree) (string, bool) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs managed_origin_override")
}

var allSuspendWireFiles = []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerSuspendReceipt, core.WorkerSuspendProgress, core.WorkerSuspendRestart}

// Clear any OriginDelta suspend request, receipt, and progress wire files left
// in `backend`'s worker root for `session_id` so a subsequent Resume and later
// Suspend cannot mistake an abandoned Move's records for a fresh quiescence.
func clearSuspendRecordsAtTarget(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs clear_suspend_records_at_target")
}

// The checkouts whose `origin` remote decides whether a new suspend captures
// OriginDelta.
type originPlan interface{ isOriginPlan() }

type originPlanNotApplicable struct{}

type originPlanWorktree struct {
	worktree     *core.ManagedWorktree
	repositories []string
}

type originPlanWorkspace struct {
	repositories []string
}

func (originPlanNotApplicable) isOriginPlan() {}
func (originPlanWorktree) isOriginPlan()      {}
func (originPlanWorkspace) isOriginPlan()     {}

// Rust: `OriginPlan::for_session`.
func originPlanForSession(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (originPlan, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginPlan::for_session")
}

// Rust: `OriginPlan::repositories`.
func originPlanRepositories(self originPlan) []string {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginPlan::repositories")
}

// `origins` answers, in order, whether each repository has an `origin`
// remote; it may stop after the first repository that has none.
// Rust: `OriginPlan::decide`.
func originPlanDecide(self originPlan, origins []bool) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginPlan::decide")
}

// Read whether a suspend was accepted and, if not, which `repositories` have
// an `origin` remote, in one command. `None` means it was accepted.
func readAcceptedAndOrigins(backend *core.TargetsTargetLocator, sessionID string, root string, repositories []string, executor core.CommandExecutor) ([]bool, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs read_accepted_and_origins")
}

// Nested in `read_accepted_and_origins` in Rust.
const readAcceptedAndOriginsPurpose = "read suspend acceptance and checkout origins"

// Whether this suspend captures OriginDelta. An accepted suspend keeps
// the capture it started with, even after its worker has exited. A new
// one applies to any managed checkout (local bare, SSH bare, or container
// workspace) with an `origin` remote or local source repository to delta
// against; if the running worker predates `suspend-worker.json`, suspend
// upgrades it in place instead of falling back to version-2 capture.
// Rust: `OriginDeltaSuspend::applies`.
func originDeltaSuspendApplies(controller *Controller, sessionID string, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::applies")
}

// Whether the session's live worker advertises origin-delta quiescence
// capability (`suspend-worker.json` with a live PID in the target
// namespace).
func (o *originDeltaSuspend) workerCapable(executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::worker_capable")
}

// Rust: `OriginDeltaSuspend::load`.
func originDeltaSuspendLoad(controller *Controller, sessionID string, executor core.CommandExecutor) (originDeltaSuspend, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::load")
}

func (o *originDeltaSuspend) accepted() bool {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::accepted")
}

func (o *originDeltaSuspend) alreadyQuiescent() bool {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::already_quiescent")
}

func (o *originDeltaSuspend) accept(executor core.CommandExecutor, parked bool) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::accept")
}

func (o *originDeltaSuspend) requestRecorded() bool {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::request_recorded")
}

func (o *originDeltaSuspend) captureScope() core.SuspendCapture {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::capture_scope")
}

func (o *originDeltaSuspend) restartReason(executor core.CommandExecutor) (string, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::restart_reason")
}

// The restart reason (when `want_restart`) and this operation's receipt,
// read together at the one decision that needs both.
func (o *originDeltaSuspend) restartAndReceipt(executor core.CommandExecutor, wantRestart bool) (*string, *core.SuspendReceipt, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::restart_and_receipt")
}

func (o *originDeltaSuspend) recordRestart(errorArg error, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::record_restart")
}

func (o *originDeltaSuspend) clearAfterRestart(executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::clear_after_restart")
}

func (o *originDeltaSuspend) receipt(executor core.CommandExecutor) (core.SuspendReceipt, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::receipt")
}

func (o *originDeltaSuspend) requestStop(executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::request_stop")
}

func (o *originDeltaSuspend) requestCutCheckedStop(ctx context.Context, admission *core.SessionAdmission, relay controllerRelayLease, barrierCommandID string, expected core.RelayCursor, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::request_cut_checked_stop")
}

func (o *originDeltaSuspend) confirmCutCheckedStop(errorArg error, barrierClosed bool, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::confirm_cut_checked_stop")
}

func (o *originDeltaSuspend) stopRecordPresent(executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::stop_record_present")
}

// The accepted request and restart intent, read together.
func (o *originDeltaSuspend) requestAndRestart(executor core.CommandExecutor) (*core.SuspendRequest, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::request_and_restart")
}

// Wait for the original worker to exit, or for the next progress report.
// A target in another namespace answers from one bounded remote loop
// instead of one round trip per poll.
func (o *originDeltaSuspend) pollWorker(worker core.WorkerIdentity, executor core.CommandExecutor) (workerPoll, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::poll_worker")
}

// Nested in `poll_worker` in Rust.
const pollWorkerPurpose = "wait for suspend worker exit"

// Wait for the original worker to finish the accepted stop. After a
// person cancels, the wait still has to read and write the stop's
// records, so it runs on the shutdown-only view: only daemon shutdown
// interrupts those commands.
func (o *originDeltaSuspend) waitForStop(ctx context.Context, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::wait_for_stop")
}

func (o *originDeltaSuspend) liveWorkerMode(executor core.CommandExecutor) (core.WorkerRunMode, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::live_worker_mode")
}

func (o *originDeltaSuspend) startWorker(ctx context.Context, controller *Controller, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, runMode core.WorkerRunMode, reattachOnly bool, replaceExisting bool) func(ctx context.Context) (controllerRelayLease, error) {
	panic("unported: mj-controller/src/controller/lifecycle/origin_delta.rs OriginDeltaSuspend::start_worker")
}

// Nested in `start_worker` in Rust.
const startWorkerLabel = "start managed clone suspend worker"
