// Port of mj-controller/src/controller/provisioning.rs.

// Session provisioning, rollback, and worker-side Git bootstrap.

package controller

import (
	"context"
	"io"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type repositorySeed interface{ isRepositorySeed() }

type repositorySeedConfiguredBundle struct{}

type repositorySeedRestore struct {
	value *core.ArchiveManifest
}

func (repositorySeedConfiguredBundle) isRepositorySeed() {}
func (repositorySeedRestore) isRepositorySeed()          {}

// A cross-target Move keeps its source until the destination owns the
// session. Reserve a distinct name even when both targets share an engine.
func provisionedResourceName(sessionID string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs provisioned_resource_name")
}

// Run the container host's Git cache cleanup in the background, after the
// launch that owes it has prepared its own snapshot. The launch does not wait
// for the cleanup or learn its result; failures are logged.
//
// The cleanup is safe to stop and the next launch repeats it, so it does not
// hold daemon handoff admission. Instead the handoff cancels it: once the
// gate is draining or closed the cleanup's processes are stopped, and one that
// has not started does not start. `make_executor` builds the executor from the
// cancellation token when the work begins, never while it is queued. Returns
// the task for a caller that wants to wait for it.
func deferGitCacheGc(gate *core.Gate, gc buildcache.PendingCloneCacheGc, makeExecutor func(context.Context) core.CommandExecutor) *core.JoinHandle[struct{}] {
	panic("unported: mj-controller/src/controller/provisioning.rs defer_git_cache_gc")
}

// How many sub-agent children may be brought up inside one container at the
// same time.
//
// Starting a child means starting a harness, and a harness start inside a
// container is expensive, especially while its reviewer is active. Measured
// on a local Podman
// target, ten children started one after another each reached their harness
// in about seven seconds, while four started at once left two or three of
// them past the 300-second harness-startup wait. Admitting two at a time
// keeps a burst slower but finished, instead of fast and failed.
const containerStartAdmission int = 2

// The admission gate for one container, created on first use.
//
// Keyed by the container the children share. A bare target has no gate: a
// child there is an ordinary process on a whole machine, and twenty
// sequential and four concurrent starts measured 2.8 seconds each.
func containerStartGate(locator *core.TargetsTargetLocator) *Semaphore {
	panic("unported: mj-controller/src/controller/provisioning.rs container_start_gate")
}

// Nested in `container_start_gate` in Rust.
// unported value: OnceLock::new()
var containerStartGateGATES sessionruntime.OnceLock[Mutex[map[string]*Semaphore]]

// Take a start slot of the container's gate. A child that has to queue shows
// the wait as its own stage, from the moment it begins waiting until it is
// admitted, so the queue is visible and is not mistaken for a stalled stage.
func admitContainerStart(ctx context.Context, gate *Semaphore, executor core.CommandExecutor) *SemaphorePermit {
	panic("unported: mj-controller/src/controller/provisioning.rs admit_container_start")
}

// Whether starting a child worker can be tried again.
//
// Only a worker that provably never published its control socket qualifies:
// it owns no relay, no journal and no harness, so a second start cannot
// duplicate or corrupt work. A refusal is never retried, because it names a
// precondition that a second attempt would meet in exactly the same way, and
// a cancelled operation is not retried either.
func subagentStartIsRetryable(errorArg error) bool {
	panic("unported: mj-controller/src/controller/provisioning.rs subagent_start_is_retryable")
}

type provisioningFailureDisposition int

const (
	// A freshly registered session has no durable history to retain.
	provisioningFailureDispositionDiscard provisioningFailureDisposition = iota
	// Resume owns rollback to the archived record and checkpoint lineage.
	provisioningFailureDispositionPreserve
)

type repositorySetup struct {
	plan            core.CommandPlan
	managedCheckout *preparedManagedCheckout
	// What the creation command reported about the container it made. Worker
	// preparation in the same launch reads the mounts from it instead of
	// asking the engine again.
	createdContainer *targets.CreationObservation
}

type preparedWorkerPayload struct {
	backend          core.TargetsTargetLocator
	workerRoot       string
	launch           *core.WorkerLaunchConfig
	stagedAwsProfile *string
}

func (p *preparedWorkerPayload) prepareHarness(sessionID string, executor core.CommandExecutor) (core.TargetsTargetLocator, string, *string, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs PreparedWorkerPayload::prepare_harness")
}

// Run one create to its end. `recovering` is set when a restarted
// daemon finishes a create its predecessor's shutdown interrupted: the
// attempt's leftovers are retired first and the record returns to its
// registered form.
//
// `grant_commit` is called once, after the worker is up and before the
// session is written `Running`; a refusal is a cancel that won, which
// rolls the create back. `interrupted` says whether daemon shutdown
// stopped the create, in which case nothing is rolled back and the next
// daemon finishes it from the durable create intent.
func (c *Controller) RunCreate(ctx context.Context, sessionID string, executor core.CommandExecutor, rememberLaunchChoices bool, recovering bool, grantCommit func() error, interrupted func() bool) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::run_create")
}

func (c *Controller) prepareOwnedCreate(ctx context.Context, sessionID string, executor core.CommandExecutor, child bool, rememberLaunchChoices bool) (core.TargetsTargetLocator, string, *string, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::prepare_owned_create")
}

func (c *Controller) prepareBorrowedCreate(sessionID string, executor core.CommandExecutor) (core.TargetsTargetLocator, string, *string, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::prepare_borrowed_create")
}

func (c *Controller) recordChildStartupFailure(sessionID string, errorArg error, retry bool) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::record_child_startup_failure")
}

// Return an interrupted create's record to its registered form after
// retiring what the attempt built.
//
// Retire-then-provision is used because several provisioning steps are
// not safe to re-enter (a persisted managed worktree is never planned
// again, `podman run --name` fails when the container exists, a clone
// refuses a populated workspace). Retirement is idempotent, so an attempt
// that is interrupted again is reset again by the next daemon.
func (c *Controller) resetInterruptedCreate(sessionID string, ownsEnvironment bool) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::reset_interrupted_create")
}

func (c *Controller) retireFailedCreateEnvironment(sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::retire_failed_create_environment")
}

// Finish a failed startup without reopening its relay or replaying work.
func (c *Controller) CleanupFailedStartupControlled(sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::cleanup_failed_startup_controlled")
}

func (c *Controller) finishFailedStartupControlled(sessionID string, executor core.CommandExecutor, retryAfterStop bool) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::finish_failed_startup_controlled")
}

// A create the daemon's shutdown interrupted before it committed keeps
// its record and everything it built: the durable create intent makes the
// next daemon retire that and provision again. Any other failure rolls
// back. The decision is read at the moment of failure from the one owner
// of the fact, the create's lifecycle control.
func (c *Controller) rollbackUnlessInterrupted(sessionID string, errorArg error, interrupted func() bool) (error, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::rollback_unless_interrupted")
}

func (c *Controller) rollbackFailedNewSession(sessionID string, errorArg error) (error, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::rollback_failed_new_session")
}

func (c *Controller) rollbackFailedNewSessionWith(sessionID string, errorArg error, targetCleanupExecutor core.CommandExecutor) (error, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::rollback_failed_new_session_with")
}

func (c *Controller) reserveProvisioningTarget(sessionID string, target core.TargetLocator) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::reserve_provisioning_target")
}

func (c *Controller) provisionSessionWithFailureDisposition(ctx context.Context, sessionID string, executor core.CommandExecutor, githubToken *string, failureDisposition provisioningFailureDisposition, repositorySeed repositorySeed) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::provision_session_with_failure_disposition")
}

func (c *Controller) provisionSessionTargetWithFailureDisposition(ctx context.Context, sessionID string, executor core.CommandExecutor, githubToken *string, failureDisposition provisioningFailureDisposition, repositorySeed repositorySeed, rememberLaunchChoices bool, interrupted func() bool) (repositorySetup, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::provision_session_target_with_failure_disposition")
}

func (c *Controller) MarkWorkerConnected(sessionID string, nativeSessionID *string) error {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::mark_worker_connected")
}

func (c *Controller) installWorkerPayload(sessionID string, executor core.CommandExecutor, createdContainer *targets.CreationObservation) (preparedWorkerPayload, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::install_worker_payload")
}

func (c *Controller) connectAndStartWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, initializeWorkspace bool, stagedAwsProfile *string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs Controller::connect_and_start_worker")
}

const maxLaunchDiagnosticBytes int = 64 * 1024

const retainedLaunchDiagnostics int = 20

// Record a failed new-session launch consistently across every failure arm:
// log the failure with the session id (so `logs/mj-*.log` names the session)
// and save the local diagnostic file. Returns the underlying error chain
// annotated with the diagnostic path, which the caller stores in `last_error`
// so the reason travels to `mj sessions`, `mj wait`, and `mj events`.
func noteNewSessionLaunchFailure(sessionID string, errorArg error) string {
	panic("unported: mj-controller/src/controller/provisioning.rs note_new_session_launch_failure")
}

func noteNewSessionLaunchFailureIn(directory string, sessionID string, errorArg error) string {
	panic("unported: mj-controller/src/controller/provisioning.rs note_new_session_launch_failure_in")
}

func persistLaunchFailureTo(directory string, sessionID string, detail string) (string, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs persist_launch_failure_to")
}

func boundedLaunchDiagnostic(detail string) string {
	panic("unported: mj-controller/src/controller/provisioning.rs bounded_launch_diagnostic")
}

func pruneLaunchDiagnostics(directory string) error {
	panic("unported: mj-controller/src/controller/provisioning.rs prune_launch_diagnostics")
}

func applyNewSessionProvisioningResult(state *core.StateState, sessionID string, result sessionruntime.Result[core.TargetLocator]) error {
	panic("unported: mj-controller/src/controller/provisioning.rs apply_new_session_provisioning_result")
}

// Add credential guidance when the ACP startup response identified an auth
// failure. The original diagnostic is retained, including any log path.
func launchFailureText(config *core.Config, profileID string, detail string, retry string) string {
	panic("unported: mj-controller/src/controller/provisioning.rs launch_failure_text")
}

// Mark a new session's launch failed while it still names its target, so the
// record is true while the rollback removes that target.
func applyFailedNewSessionLaunch(state *core.StateState, sessionID string, recordedError string) {
	panic("unported: mj-controller/src/controller/provisioning.rs apply_failed_new_session_launch")
}

func applyFailedNewSessionRollback(state *core.StateState, sessionID string, recordedError string, cleanupError *string) error {
	panic("unported: mj-controller/src/controller/provisioning.rs apply_failed_new_session_rollback")
}

func installAttachedResources(state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/provisioning.rs install_attached_resources")
}

// Run two independent target setup lanes at the same time and wait for both.
// The first lane's failure wins deterministically when both fail, and neither
// lane is abandoned while it may still own a transfer or subprocess.
func executeConcurrentLanes[A any, B any](first func() (A, error), second func() (B, error)) (A, B, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs execute_concurrent_lanes")
}

func executeRepositorySetup(sessionID string, setup *repositorySetup, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/provisioning.rs execute_repository_setup")
}

func provisionTargetCreationPlan(plan *core.CommandPlan, target *core.TargetsTargetTemplate, executor core.CommandExecutor, cleanup func([]core.CommandOutput) (string, bool), discover func([]core.CommandOutput) (core.TargetLocator, error)) (core.TargetLocator, core.CommandPlan, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs provision_target_creation_plan")
}

// Run the creation commands once. Under an exclusive gate the creation may
// download the image, and its commands run as the plan orders them. Under a
// shared gate the creation is Podman's single `run` script (which has no
// parallel group), and a script that found the image absent reports it as
// [`CreationAttempt::ImageMissing`] instead of failing.
func executeCreationAttempt(creation *core.CommandPlan, gate targets.LaunchImageGate, executor core.CommandExecutor) (targets.CreationAttempt[[]core.CommandOutput], error) {
	panic("unported: mj-controller/src/controller/provisioning.rs execute_creation_attempt")
}

type nitroBuildCache interface{ isNitroBuildCache() }

type nitroBuildCacheDisabled struct{}

type nitroBuildCacheGuestLocal struct{}

type nitroBuildCacheRemote struct {
	value targets.NitroMbxRemote
}

func (nitroBuildCacheDisabled) isNitroBuildCache()   {}
func (nitroBuildCacheGuestLocal) isNitroBuildCache() {}
func (nitroBuildCacheRemote) isNitroBuildCache()     {}

// Resolve the guest's cache placement from the fused target and accepted bundle.
func provisioningNitroBuildCache(template core.TargetTemplate, bundle *core.ProjectBundle) (nitroBuildCache, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs nitro_build_cache")
}

// Drop host directories from the runtime mounts for a Firecracker guest.
func dropNitroHostDirectories(target *core.TargetsTargetTemplate, mounts *[]core.AdditionalMount) []string {
	panic("unported: mj-controller/src/controller/provisioning.rs drop_nitro_host_directories")
}

// Attach read-only whatever the selected container overlay cannot hold, and
// say so.
//
// The filesystem is probed on the host that runs the container, because that
// is where the overlay would be built. A probe that cannot answer leaves the
// overlay alone: a failed probe is no evidence of an unsupported filesystem,
// and refusing to provision over one would cost the user their session.
func enforceOverlayCapableMounts(target *core.TargetsTargetTemplate, mounts []core.AdditionalMount, executor core.CommandExecutor) []string {
	panic("unported: mj-controller/src/controller/provisioning.rs enforce_overlay_capable_mounts")
}

// Drop limits the destination engine cannot enforce for this creation.
func enforceCgroupCapableLimits(target *core.TargetsTargetTemplate, preflight *targets.CgroupCapabilities, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/provisioning.rs enforce_cgroup_capable_limits")
}

// Reports every command an installer issues as one launch stage, so progress
// stays accurate without threading the stage through each `CommandSpec`.
// A command that already names a stage keeps it.
type stagedExecutor[E core.CommandExecutor] struct {
	inner E
	stage core.ProvisionStage
	guard core.ProvisionStageGuard
}

// Rust: `StagedExecutor::new`.
func newStagedExecutor[E core.CommandExecutor](inner E, stage core.ProvisionStage) stagedExecutor[E] {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::new")
}

func (s *stagedExecutor[E]) staged(command *core.CommandSpec) core.CommandSpec {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::staged")
}

// Rust: `CommandExecutor::execute_to_file`.
func (s *stagedExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::execute_to_file")
}

// Rust: `CommandExecutor::pause_deadline`.
func (s *stagedExecutor[E]) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (s *stagedExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (s *stagedExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::execute")
}

// Rust: `CommandExecutor::cancellation_requested`.
func (s *stagedExecutor[E]) CancellationRequested() bool {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::cancellation_requested")
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (s *stagedExecutor[E]) ShutdownInterrupted() bool {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::shutdown_interrupted")
}

// Rust: `CommandExecutor::stage_started`.
func (s *stagedExecutor[E]) StageStarted(stage core.ProvisionStage) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::stage_started")
}

// Rust: `CommandExecutor::stage_finished`.
func (s *stagedExecutor[E]) StageFinished(stage core.ProvisionStage) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::stage_finished")
}

// Rust: `CommandExecutor::notify_notice`.
func (s *stagedExecutor[E]) NotifyNotice(notice string) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::notify_notice")
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (s *stagedExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::execute_with_stdin")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (s *stagedExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (s *stagedExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs StagedExecutor::execute_with_stdin_without_deadline")
}

func executeCheckedWithStdin(executor core.CommandExecutor, command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs execute_checked_with_stdin")
}

func installInheritedGitSettings(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string) error {
	panic("unported: mj-controller/src/controller/provisioning.rs install_inherited_git_settings")
}

func inheritsControllerGitSettings(locator *core.TargetsTargetLocator) bool {
	panic("unported: mj-controller/src/controller/provisioning.rs inherits_controller_git_settings")
}

func inheritedGitSettingCommands(locator *core.TargetsTargetLocator, sessionID string, settings map[string]string) ([]core.CommandSpec, error) {
	panic("unported: mj-controller/src/controller/provisioning.rs inherited_git_setting_commands")
}
