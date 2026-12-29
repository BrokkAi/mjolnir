// Port of mj-daemon/src/pollers/worker_targets.rs.

package daemon

import (
	"context"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func DashboardWorkerTargets(controllerArg *controller.Controller) []WorkerPollTarget {
	targets := []WorkerPollTarget{}
	for _, session := range controllerArg.State.Sessions.All() {
		if !sessionruntime.SessionTargetIsPollable(session) {
			continue
		}
		move, err := store.LoadMoveOperation(session.ID)
		if target, ok := workerPollTarget(controllerArg, session, async.Result[*core.MoveOperation]{Value: move, Err: err}); ok {
			targets = append(targets, target)
		}
	}
	return targets
}

func workerPollTarget(controllerArg *controller.Controller, session *core.SessionRecord, operation async.Result[*core.MoveOperation]) (WorkerPollTarget, bool) {
	target, ok, _ := workerPollTargetWithResolver(controllerArg, session, operation, nil)
	return target, ok
}

// workerPollTargetWithResolver also reports whether the target lacks its
// recovery plan only because this daemon's store failed, so that the plan can
// be prepared again once the store answers.
func workerPollTargetWithResolver(controllerArg *controller.Controller, session *core.SessionRecord, operation async.Result[*core.MoveOperation], resolver *core.CodexProviderResolver) (_ WorkerPollTarget, ok, storeFailed bool) {
	spec, err := controllerArg.ReconnectCommand(session.ID)
	if err != nil {
		slog.Warn("could not build worker poll target", "session_id", session.ID, "error", errorChainText(err))
		return WorkerPollTarget{}, false, false
	}
	target := WorkerPollTarget{SessionID: session.ID, Spec: spec}
	// The recovery plan needs the move operation loaded; a failed load is a
	// failed plan.
	recoveryErr := operation.Err
	if recoveryErr == nil {
		var plan sessiontypes.WorkerRecoveryPlan
		plan, recoveryErr = controllerArg.WorkerRecoveryPlanWithResolver(context.Background(), session.ID, operation.Value, resolver)
		if recoveryErr == nil {
			target.WorkerRecovery = &plan
		}
	}
	if recoveryErr != nil {
		slog.Debug("worker recovery target unavailable", "session_id", session.ID, "error", errorChainText(recoveryErr))
		storeFailed = store.IsLocalFailure(recoveryErr)
	}
	memory, found, err := controllerArg.ProjectMemorySyncTarget(session.ID)
	switch {
	case err != nil:
		slog.Debug("project memory target unavailable", "session_id", session.ID, "error", errorChainText(err))
	case found:
		target.ProjectMemory = &memory
	}
	return target, true, storeFailed
}

func DashboardWorkerTargetsExcluding(controllerArg *controller.Controller, excludedSessions map[string]struct{}) []WorkerPollTarget {
	targets := DashboardWorkerTargets(controllerArg)
	retained := targets[:0]
	for _, target := range targets {
		if _, excluded := excludedSessions[target.SessionID]; !excluded {
			retained = append(retained, target)
		}
	}
	return retained
}
