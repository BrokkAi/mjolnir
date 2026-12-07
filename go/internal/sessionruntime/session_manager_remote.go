// Port of mj-session-runtime/src/session_manager/remote.rs.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func ReconcileActionFor(actor *sessiontypes.RelaySessionTarget, desired *sessiontypes.RelaySessionTarget) ReconcileAction {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs reconcile_action")
}

func TargetMap(targets []sessiontypes.RelaySessionTarget) map[string]sessiontypes.RelaySessionTarget {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs target_map")
}

// RemoveActorTask removes the registration whose actor task id finished and
// returns its session id, if any.
func RemoveActorTask(actors map[string]ActorRegistration, taskID uint64) (string, bool) {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs remove_actor_task")
}

// ReconcileActors starts, keeps and retires actors so they match targets. The
// manager task is the only caller: it owns actors and tasks.
func ReconcileActors(ctx context.Context, targets map[string]sessiontypes.RelaySessionTarget, actors map[string]ActorRegistration, tasks *JoinSet[string], updates CoalescedUpdateSender) {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs reconcile_actors")
}

func RunRemoteSessionActor(ctx context.Context, sessionID string, commands *MpscReceiver[ActorCommand], requests MpscSender[RemoteSessionRequest]) {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs run_remote_session_actor")
}

func runRemoteSessionActorInner(ctx context.Context, sessionID string, commands *ActorCommandQueue, requests MpscSender[RemoteSessionRequest]) {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs run_remote_session_actor_inner")
}

func SpawnRemoteActor(ctx context.Context, sessionID string, view client.ManagedSessionView, requests MpscSender[RemoteSessionRequest], actors map[string]RemoteActorRegistration, updates CoalescedUpdateSender) {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs spawn_remote_actor")
}

// SpawnRemoteSessionManager builds the read/control facade used by a control
// surface whose relay actors live in another process. Target updates still
// decide which session handles exist, while RemoteSessionPublisher supplies
// their latest views.
func SpawnRemoteSessionManager(ctx context.Context) (*RemoteSessionManagerChannels, error) {
	panic("unported: mj-session-runtime/src/session_manager/remote.rs spawn_remote_session_manager")
}
