// Port of mj-daemon/src/pollers/remote.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// SpawnRemoteDashboardWorkerPoller starts the remote session manager and the
// tasks that follow the daemon's runtime feed for workspaceID, starting from
// bootstrap, and hands back every feed they publish.
func SpawnRemoteDashboardWorkerPoller(workspaceID string, bootstrap client.RuntimeReplica) (RemoteDashboardWorkerPoller, error) {
	panic("unported: mj-daemon/src/pollers/remote.rs spawn_remote_dashboard_worker_poller")
}

// Only a new frontier or a nonempty batch can wake the alert consumer.
func publishAlerts(tx *core.Unbounded[struct {
	V0 uint64
	V1 []client.AlertEvent
}], previous *uint64, metadata *client.RuntimeMetadata) error {
	panic("unported: mj-daemon/src/pollers/remote.rs publish_alerts")
}

// Every send on these watches wakes the dashboard loop, and the daemon
// republishes the whole snapshot whenever any session moves. Sending only
// what changed keeps a streaming session from waking the surface for
// reviews, notices, or quotas it already has.
func sendIfChanged[T any](tx *sessionruntime.WatchSender[T], value T) bool {
	panic("unported: mj-daemon/src/pollers/remote.rs send_if_changed")
}

func runtimeStateUpdate(snapshot client.RuntimeProjection, nativeAgents core.SnapshotMap[string, core.NativeAgentView]) RuntimeStateUpdate {
	panic("unported: mj-daemon/src/pollers/remote.rs runtime_state_update")
}

// The same for the records snapshot, whose revision moves with every
// daemon publication even when nothing the surface shows did. The revision
// is still kept current for the next reader, without a wakeup.
func publishRuntimeState(tx *sessionruntime.WatchSender[RuntimeStateUpdate], next RuntimeStateUpdate) bool {
	panic("unported: mj-daemon/src/pollers/remote.rs publish_runtime_state")
}

// A handle for a session exists exactly while the daemon publishes a view for
// it, which is while the daemon runs its relay actor. The daemon decides; this
// surface only mirrors it, so no local record or lifecycle can strand a handle.
func mirrorDaemonView(ctx context.Context, targetsArg *sessionruntime.WatchSender[[]WorkerPollTarget], publisher *sessionruntime.RemoteSessionPublisher, sessionID string, view client.ManagedSessionView) error {
	panic("unported: mj-daemon/src/pollers/remote.rs mirror_daemon_view")
}

func mirrorDaemonRemoval(targetsArg *sessionruntime.WatchSender[[]WorkerPollTarget], sessionID string) {
	panic("unported: mj-daemon/src/pollers/remote.rs mirror_daemon_removal")
}

// A live session's projection, from the transcript tail the replica holds.
//
// Deltas keep a held tail at the replica's cursor, so it is current. A tail
// not held yet is fetched from the daemon as it was at that same cursor, so
// the deltas that follow apply to it. Nothing here reads the store.
func loadSessionTail(ctx context.Context, replica *controller.Mutex[client.RuntimeReplica], sessionID string) (storedProjection, error) {
	panic("unported: mj-daemon/src/pollers/remote.rs load_session_tail")
}

func pollDaemonRuntime(ctx context.Context, replica *controller.Mutex[client.RuntimeReplica], afterRevision uint64, scopes *sessionruntime.WatchReceiver[map[string]struct{}]) (client.RuntimeProjection, error) {
	panic("unported: mj-daemon/src/pollers/remote.rs poll_daemon_runtime")
}

// A submit the daemon answered with an error was refused, not lost, unless
// the daemon itself says delivery is unconfirmed. Only a failed exchange with
// the daemon leaves delivery unknown (I1-12).
func remoteSubmitFailure(errorArg error) client.SubmitFailure {
	panic("unported: mj-daemon/src/pollers/remote.rs remote_submit_failure")
}

func forwardRemoteSessionRequest(ctx context.Context, request sessionruntime.RemoteSessionRequest) {
	panic("unported: mj-daemon/src/pollers/remote.rs forward_remote_session_request")
}

func QueuedPromptProjection(session *core.MaterializedSession) []core.QueuedPrompt {
	panic("unported: mj-daemon/src/pollers/remote.rs queued_prompt_projection")
}

func queuedPromptEntries(prompts []core.MaterializedQueuedPrompt) []core.QueuedPrompt {
	panic("unported: mj-daemon/src/pollers/remote.rs queued_prompt_entries")
}
