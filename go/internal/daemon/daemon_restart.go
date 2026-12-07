// Port of mj-daemon/src/daemon/restart.rs.

package daemon

import (
	"context"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Restart only the worker and harness inside the retained environment.
func (r *RuntimeState) RestartSession(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_session")
}

func (r *RuntimeState) RestartSessionControlled(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool, control *LifecycleControl) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_session_controlled")
}

func (r *RuntimeState) startRestartSession(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool, control *LifecycleControl) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::start_restart_session")
}

// Recover an accepted Restart after a daemon replacement. Its durable
// phase distinguishes a completed restore from a request that had only
// begun stopping the old worker.
func (r *RuntimeState) recoverRestarts(ctx context.Context, intents []store.SessionRestartIntent) (map[string]struct{}, error) {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::recover_restarts")
}

func (r *RuntimeState) restartAdmitted(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, control LifecycleControl, intent store.SessionRestartIntent) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_admitted")
}

func (r *RuntimeState) restartAdmittedInner(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, control LifecycleControl, intent store.SessionRestartIntent) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_admitted_inner")
}

func (r *RuntimeState) releaseRestartIntent(ctx context.Context, sessionID string, intentID string) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::release_restart_intent")
}

func (r *RuntimeState) releaseRestartIntentWith(ctx context.Context, sessionID string, intentID string, completed bool) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::release_restart_intent_with")
}

func (r *RuntimeState) bindRestartIntent(sessionID string, intentID string) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::bind_restart_intent")
}

func (r *RuntimeState) tryCommitContainerUpgrade(sessionID string, operationID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::try_commit_container_upgrade")
}

func (r *RuntimeState) beginRestartContainerTeardown(sessionID string, restartIntent string) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::begin_restart_container_teardown")
}

func (r *RuntimeState) finishRestartContainerTeardown(sessionID string) {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::finish_restart_container_teardown")
}

func (r *RuntimeState) restartRecreateContainer(ctx context.Context, sessionID string, controllerArg *controller.Controller, intent *store.SessionRestartIntent, executor core.CommandExecutor, cancelled *atomic.Bool) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_recreate_container")
}

func (r *RuntimeState) reconnectRestartReplacement(ctx context.Context, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::reconnect_restart_replacement")
}

func (r *RuntimeState) restartFallback(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, restartIntent string, controllerArg *controller.Controller, executor core.CommandExecutor, cancelled *atomic.Bool) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_fallback")
}

func (r *RuntimeState) restartResumeCheckpoint(ctx context.Context, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor) error {
	panic("unported: mj-daemon/src/daemon/restart.rs RuntimeState::restart_resume_checkpoint")
}

func restartCheckpointMatches(record *core.SessionRecord, intent *store.SessionRestartIntent) bool {
	panic("unported: mj-daemon/src/daemon/restart.rs restart_checkpoint_matches")
}

func restartIntentWasSuperseded(state *core.SessionState, phase store.SessionRestartPhase) bool {
	panic("unported: mj-daemon/src/daemon/restart.rs restart_intent_was_superseded")
}

func restartTargetAvailability(controllerArg *controller.Controller, sessionID string, executor core.CommandExecutor) (targets.TargetAvailability, error) {
	panic("unported: mj-daemon/src/daemon/restart.rs restart_target_availability")
}

func ensureTargetUnavailableForFallback(controllerArg *controller.Controller, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-daemon/src/daemon/restart.rs ensure_target_unavailable_for_fallback")
}

func fallbackIsSafe(availability targets.TargetAvailability) bool {
	panic("unported: mj-daemon/src/daemon/restart.rs fallback_is_safe")
}

func advanceRestartPhase(ctx context.Context, sessionID string, operationID string, phase store.SessionRestartPhase) error {
	panic("unported: mj-daemon/src/daemon/restart.rs advance_restart_phase")
}

func finishRestartIntent(ctx context.Context, sessionID string, operationID string) error {
	panic("unported: mj-daemon/src/daemon/restart.rs finish_restart_intent")
}
