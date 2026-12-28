// Port of mj-daemon/src/server_runtime/support.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// clonedPointer is `Option<T>::clone` for an optional value held by pointer.
func clonedPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// logAbandonedTask reports how a blocking task ended when its caller stopped
// waiting for it. Rust drops the `JoinHandle` then and a failure is lost; here
// nothing joins the task, so a panic is logged instead of discarded.
func logAbandonedTask[T any](what string, task *core.JoinHandle[T]) {
	goLogged(what, func() {
		if _, err := task.Join(context.Background()); err != nil {
			slog.Warn("a blocking task its caller stopped waiting for failed", "task", what, "error", err)
		}
	})
}

// Why the control loop is stopping because one of its feeds ended.
//
// During shutdown every feed ends, and that is the plan. At any other time it
// means the phone server has lost the machinery it exists to drive, so it
// says which feed and exits non-zero instead of reporting success.
func feedStopped(shuttingDown bool, reason string) error {
	if shuttingDown {
		return nil
	}
	return errors.New(reason)
}

func controllerActionSessionID(action server.ControllerAction) (string, bool) {
	switch action := action.(type) {
	case server.ControllerActionPushSubscribe, server.ControllerActionPushRenew,
		server.ControllerActionPushUnsubscribe, server.ControllerActionPushTest,
		server.ControllerActionNew, server.ControllerActionCheckAvailability,
		server.ControllerActionRecordOperatorActivity, server.ControllerActionSetOperatorAway,
		server.ControllerActionDismissLaunchFailure:
		return "", false
	case server.ControllerActionPrompt:
		return action.SessionID, true
	case server.ControllerActionRunShell:
		return action.SessionID, true
	case server.ControllerActionCancelShell:
		return action.SessionID, true
	case server.ControllerActionSuspend:
		return action.SessionID, true
	case server.ControllerActionDestroy:
		return action.SessionID, true
	case server.ControllerActionResume:
		return action.SessionID, true
	case server.ControllerActionOpen:
		return action.SessionID, true
	case server.ControllerActionCancel:
		return action.SessionID, true
	case server.ControllerActionCancelContainerUpgrade:
		return action.SessionID, true
	case server.ControllerActionRemoveQueuedPrompt:
		return action.SessionID, true
	case server.ControllerActionAskDecisionQuestion:
		return action.SessionID, true
	case server.ControllerActionRespondDecision:
		return action.SessionID, true
	case server.ControllerActionRespondElicitation:
		return action.SessionID, true
	case server.ControllerActionRename:
		return action.SessionID, true
	case server.ControllerActionPriorityAction:
		return action.PriorityAction.SessionID, true
	case server.ControllerActionDismissNotification:
		return action.SessionID, true
	case server.ControllerActionSetSessionNotificationsIgnored:
		return action.SessionID, true
	case server.ControllerActionTurnControl:
		return action.SessionID, true
	case server.ControllerActionInterruptTurn:
		return action.SessionID, true
	case server.ControllerActionSetConfig:
		return action.SessionID, true
	case server.ControllerActionSetPlanMode:
		return action.SessionID, true
	case server.ControllerActionChangeWorkspace:
		return action.SessionID, true
	case server.ControllerActionSetContainerSettings:
		return action.SessionID, true
	case server.ControllerActionRestart:
		return action.SessionID, true
	case server.ControllerActionInterruptAll:
		return action.SessionID, true
	case server.ControllerActionStartReview:
		return action.SessionID, true
	case server.ControllerActionUpgradeContainer:
		return action.Request.Selection.SessionID, true
	case server.ControllerActionMove:
		return action.Request.Preparation.Selection.SessionID, true
	// A refresh belongs to a profile or a target rather than a session, so
	// it takes no session slot and cannot be refused as session-busy.
	case server.ControllerActionRefreshQuota, server.ControllerActionRefreshCapacity:
		return "", false
	}
	// Rust's match is exhaustive. A variant added to the Go enum without a
	// decision here must not silently take no session slot.
	panic(fmt.Sprintf("controller action %T has no session-slot decision", action))
}

// Flatten a joined blocking result into the answer a viewer receives.
//
// The outer error is the task dying (a join error); the inner one is the
// task's own failure, shown as `{:#}`.
func flattenStored[T any](joined async.Result[async.Result[T]]) (T, error) {
	var zero T
	if joined.Err != nil {
		return zero, fmt.Errorf("viewer state task failed: %w", joined.Err)
	}
	if joined.Value.Err != nil {
		return zero, errors.New(errorChainText(joined.Value.Err))
	}
	return joined.Value.Value, nil
}
