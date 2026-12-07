// Port of mj-session-runtime/src/session_manager/spawn.rs.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// SpawnSessionManager starts the manager task, which owns the actor table and
// every actor task below it. ctx owns the task's lifetime; Shutdown on the
// returned channels ends it.
func SpawnSessionManager(ctx context.Context) (*SessionManagerChannels, error) {
	panic("unported: mj-session-runtime/src/session_manager/spawn.rs spawn_session_manager")
}

func SpawnSessionManagerObserved(ctx context.Context, delegation *DelegationSender) (*SessionManagerChannels, error) {
	panic("unported: mj-session-runtime/src/session_manager/spawn.rs spawn_session_manager_observed")
}

func ShutdownSessionActors(ctx context.Context, actors map[string]ActorRegistration, tasks *JoinSet[string]) {
	panic("unported: mj-session-runtime/src/session_manager/spawn.rs shutdown_session_actors")
}

func activeActorHandle(sessionID string, actors map[string]ActorRegistration, desiredTargets map[string]sessiontypes.RelaySessionTarget) (*ManagedSessionHandle, bool) {
	panic("unported: mj-session-runtime/src/session_manager/spawn.rs active_actor_handle")
}

func notifySessionWaiters(waiters map[string][]*OneshotSender[Result[*ManagedSessionHandle]], actors map[string]ActorRegistration, desiredTargets map[string]sessiontypes.RelaySessionTarget, prevDesired map[string]sessiontypes.RelaySessionTarget) {
	panic("unported: mj-session-runtime/src/session_manager/spawn.rs notify_session_waiters")
}
