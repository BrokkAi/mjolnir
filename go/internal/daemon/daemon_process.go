// Port of mj-daemon/src/daemon/process.rs.

package daemon

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/githubrelevance"
	"github.com/BrokkAi/mjolnir/go/internal/githubwatch"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func sweepSessionMirrors(root string, started time.Time, sessions map[string]struct{}, referenced map[struct {
	V0 string
	V1 string
}]struct{}, cancellation context.Context) (bool, error) {
	panic("unported: mj-daemon/src/daemon/process.rs sweep_session_mirrors")
}

func sweepMirrorArchives(root string, started time.Time, cancellation context.Context) (bool, error) {
	panic("unported: mj-daemon/src/daemon/process.rs sweep_mirror_archives")
}

func removeMirrorTree(path string, cancellation context.Context) (bool, error) {
	panic("unported: mj-daemon/src/daemon/process.rs remove_mirror_tree")
}

func sessionMirrorSweepStopsAndResumesLargeOrphanRemoval(ctx context.Context) {
	panic("unported: mj-daemon/src/daemon/process.rs session_mirror_sweep_stops_and_resumes_large_orphan_removal")
}

// Rust: `GithubWatchHost::github_watch_snapshot`.
func (r *RuntimeState) GithubWatchSnapshot() githubwatch.GithubWatchSnapshot {
	panic("unported: mj-daemon/src/daemon/process.rs RuntimeState::github_watch_snapshot")
}

// Rust: `GithubWatchHost::github_events_enabled`.
func (r *RuntimeState) GithubEventsEnabled() bool {
	panic("unported: mj-daemon/src/daemon/process.rs RuntimeState::github_events_enabled")
}

// Rust: `GithubWatchHost::github_token_for_session`.
func (r *RuntimeState) GithubTokenForSession(ctx context.Context, sessionID string) (string, bool, error) {
	panic("unported: mj-daemon/src/daemon/process.rs RuntimeState::github_token_for_session")
}

// Rust: `GithubWatchHost::github_token_for_repository`.
func (r *RuntimeState) GithubTokenForRepository(ctx context.Context, owner string, repo string, sessionID string) (string, bool, error) {
	panic("unported: mj-daemon/src/daemon/process.rs RuntimeState::github_token_for_repository")
}

type wolfGuardianStage1 struct {
	value *githubrelevance.GuardianClassifier
}

// Rust: `GuardianStage1::classify`.
func (w *wolfGuardianStage1) Classify(ctx context.Context, request *core.GuardianReviewRequest) sessionruntime.GuardianStage1Verdict {
	panic("unported: mj-daemon/src/daemon/process.rs WolfGuardianStage1::classify")
}

// PID of the process this daemon must not outlive, if one was requested.
//
// Tests start daemons that no client ever attaches to, so idle exit cannot
// retire them, and a test process that dies without unwinding never runs its
// teardown. Naming an owner makes the daemon responsible for its own lifetime.
func ownerPIDToWatch() (uint32, bool, error) {
	panic("unported: mj-daemon/src/daemon/process.rs owner_pid_to_watch")
}

// Where this daemon runs, from [`mj_core::placement::daemon_container`].
func placement() client.DaemonPlacement {
	panic("unported: mj-daemon/src/daemon/process.rs placement")
}

func apiToken(overrideToken *string) (string, error) {
	panic("unported: mj-daemon/src/daemon/process.rs api_token")
}

// Parse `MJ_DAEMON_API_LISTEN` and refuse non-loopback plain HTTP outside a
// container daemon whose host port publication binds exclusively to loopback.
func parseAPIListenAddress(overrideValue *string, placement *client.DaemonPlacement) (string, error) {
	panic("unported: mj-daemon/src/daemon/process.rs parse_api_listen_address")
}

func checkLaunchAdmission(layout *core.DataLayout, launchID *string) error {
	panic("unported: mj-daemon/src/daemon/process.rs check_launch_admission")
}

func updateDaemonLaunchSidecar(sidecar string, launchID *string, logFile *string) error {
	panic("unported: mj-daemon/src/daemon/process.rs update_daemon_launch_sidecar")
}

func maintainDaemonLaunchSidecar(sidecar string, launchID *string, logFile *string) {
	panic("unported: mj-daemon/src/daemon/process.rs maintain_daemon_launch_sidecar")
}

func RunDaemonProcess(ctx context.Context, launchID *string, logFile *string) error {
	panic("unported: mj-daemon/src/daemon/process.rs run_daemon_process")
}

func runDaemonRuntime(ctx context.Context, epilogueStarted *atomic.Bool, ownerPID *uint32, cancellation context.Context, launchID *string) error {
	panic("unported: mj-daemon/src/daemon/process.rs run_daemon_runtime")
}

// Log a startup phase that took long enough to matter, so a slow start after
// an upgrade records where its time went.
// One line naming how many session relay actors the daemon starts at once and
// what kind of target each reaches, so a slow start can be read against the
// size of its reconnect burst.
func logRelayActorsLaunched(targetsArg []sessiontypes.RelaySessionTarget) {
	panic("unported: mj-daemon/src/daemon/process.rs log_relay_actors_launched")
}

func logStartupPhase(phase string, started time.Time) {
	panic("unported: mj-daemon/src/daemon/process.rs log_startup_phase")
}

// Sessions whose record is nothing but a tombstone: they ended without a
// target and without a checkpoint, so the record offers no action but its own
// removal. `DestroyedWithDataLoss` only ever comes from an older build.
func tombstoneSessionIDs(controllerArg *controller.Controller) []string {
	panic("unported: mj-daemon/src/daemon/process.rs tombstone_session_ids")
}

func reconcileTurnSelections(ctx context.Context, cancellation context.Context) {
	panic("unported: mj-daemon/src/daemon/process.rs reconcile_turn_selections")
}

// Stop between batches on either handoff or normal shutdown. Every committed
// batch is durable progress, so the next daemon can rediscover any remainder.
func backfillToolDetails(ctx context.Context, cancellation context.Context) {
	panic("unported: mj-daemon/src/daemon/process.rs backfill_tool_details")
}

// A service can observe cancellation and finish before the serving loop
// selects its own cancellation branch. The shared token owns that decision;
// selecting a completed task alone does not mean the service failed.
func superviseService(ctx context.Context, task *core.JoinHandle[sessionruntime.Result[struct{}]], outcome *sessionruntime.Result[struct{}], cancellation context.Context, service string) error {
	panic("unported: mj-daemon/src/daemon/process.rs supervise_service")
}

func removeOwnedAPIEndpoint(owned *client.APIEndpointMetadata) error {
	panic("unported: mj-daemon/src/daemon/process.rs remove_owned_api_endpoint")
}

func removeDaemonMetadata(path string) error {
	panic("unported: mj-daemon/src/daemon/process.rs remove_daemon_metadata")
}

// Keep the event-loop failure as the primary result while still running and
// reporting every cleanup step. If the loop ended normally, the first
// cleanup failure becomes the daemon's result.
// Times the shutdown epilogue, so a slow exit, such as the end of an upgrade
// handoff, records which step took the time.
type epilogueClock struct {
	began time.Time
	step  time.Time
}

// Steps shorter than this are not logged.
// Associated const of `EpilogueClock`.
const epilogueClockLoggedStep time.Duration = 250 * time.Millisecond

// Rust: `EpilogueClock::start`.
func epilogueClockStart() epilogueClock {
	panic("unported: mj-daemon/src/daemon/process.rs EpilogueClock::start")
}

// Record `cleanup`, the result of the step that just finished. Steps run
// one after another, so the time since the previous one is this step's.
func (e *epilogueClock) record(outcome *sessionruntime.Result[struct{}], operation string, cleanup sessionruntime.Result[struct{}]) {
	panic("unported: mj-daemon/src/daemon/process.rs EpilogueClock::record")
}

func (e *epilogueClock) finish() {
	panic("unported: mj-daemon/src/daemon/process.rs EpilogueClock::finish")
}

func recordDaemonCleanup(outcome *sessionruntime.Result[struct{}], operation string, cleanup sessionruntime.Result[struct{}]) {
	panic("unported: mj-daemon/src/daemon/process.rs record_daemon_cleanup")
}

// Bounds the epilogue below.
//
// The daemon leaves on its own long before this fires: a graceful exit
// returns from `run_daemon_process`, the process exits 0, and this task dies
// with the runtime. It exists so no unwinding step can hold the process open
// past the deadline its clients wait on, whatever the cause of the shutdown.
func spawnShutdownWatchdog(apiEndpoint *client.APIEndpointMetadata) {
	panic("unported: mj-daemon/src/daemon/process.rs spawn_shutdown_watchdog")
}

func enqueueRemovedHosts(state *RuntimeState, tasks *sessionruntime.JoinSet[string], inflight map[string]struct{}) {
	panic("unported: mj-daemon/src/daemon/process.rs enqueue_removed_hosts")
}

func spawnManagerTargetRefresher(targetsArg *sessionruntime.WatchSender[[]sessiontypes.RelaySessionTarget], cancellation context.Context, state *RuntimeState) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/daemon/process.rs spawn_manager_target_refresher")
}

// Store compatibility is a mandatory guard, independent of optional profile,
// target and credential preparation. A mismatch owns daemon cancellation.
func spawnStoreCompatibilityWatch(cancellation context.Context) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/daemon/process.rs spawn_store_compatibility_watch")
}

// Start Apple's container service when a configured Apple target makes it
// useful. This runs beside daemon startup so a slow launchd registration or
// first health check cannot hold the daemon's event loop or serving phase.
func spawnAppleContainerStartup(state *RuntimeState, cancellation context.Context, settled context.Context, appleTargetConfigured bool) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/daemon/process.rs spawn_apple_container_startup")
}

func refreshRuntimeController(ctx context.Context, state *RuntimeState) {
	panic("unported: mj-daemon/src/daemon/process.rs refresh_runtime_controller")
}
