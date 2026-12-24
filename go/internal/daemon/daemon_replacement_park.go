package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// replacementParkRefusal decides from the daemon's last committed view. That a
// dead worker recorded nothing after it is checked by the park itself.
func replacementParkRefusal(ctx context.Context, c *controller.Controller, id string, target core.TargetLocator, executor core.CommandExecutor) (string, error) {
	limit, on := c.Config.Advanced.IdleParkLimit()
	if !on {
		return "idle parking is off", nil
	}
	session := c.State.Sessions.GetShared(id)
	if session == nil || session.State != core.SessionStateRunning || c.State.Subagents.ContainsKey(id) || target == nil || !reflect.DeepEqual(target, session.Target) {
		return "no running top-level session on this target", nil
	}
	projection, _, err := store.LoadMaterializedProjectionTail(id, 0)
	if err != nil {
		return "", err
	}
	if projection == nil || projection.LastTurnOutcome == nil {
		return "no stored completion", nil
	}
	last := projection.LastTurnOutcome
	if last.Outcome == nil || last.Outcome.Result().Kind != core.TurnResultKindCompleted || last.CompletedAtMs <= 0 || last.CompletedAtMs >= core.EpochMillis()-limit.Milliseconds() {
		return "no normal completion older than the idle limit", nil
	}
	if _, idle := projection.Execution.(core.MaterializedExecutionStateIdle); !idle || projection.ActiveTurn != nil || len(projection.QueuedPrompts) != 0 || len(projection.PendingElicitations) != 0 {
		return "work or a question is pending", nil
	}
	if why, err := c.IdleParkRefusal(session); why != "" || err != nil {
		return why, err
	}
	if session.HarnessKind == core.HarnessKindClaude {
		jobs, err := c.HasSavedClaudeJobs(ctx, id, executor)
		if err != nil {
			return "", fmt.Errorf("check saved Claude jobs: %w", err)
		}
		if jobs {
			return "Claude has saved jobs", nil
		}
	}
	return "", nil
}

// Return work for the caller to run only after releasing recovery or
// preparation admission. A foreground park cannot take either over.
func (r *RuntimeState) offerReplacementPark(ctx context.Context, c *controller.Controller, id string, target core.TargetLocator, mode controller.IdleParkMode, executor core.CommandExecutor) func(context.Context) bool {
	why, err := replacementParkRefusal(ctx, c, id, target, executor)
	if err != nil || why != "" {
		slog.Debug("keeping automatic worker start", "session_id", id, "reason", why, "error", err)
		return nil
	}
	return func(work context.Context) bool {
		why, err := r.parkIdleSession(work, id, controller.IdlePark{Mode: mode}, target)
		if err != nil || why != "" {
			slog.Debug("parking instead of automatic start declined", "session_id", id, "reason", why, "error", err)
			return false
		}
		return true
	}
}

func (r *RuntimeState) offerDeadWorkerPark(ctx context.Context, id string, target core.TargetLocator, executor core.CommandExecutor) func(context.Context) bool {
	c, err := controller.ControllerLoad()
	if err != nil {
		slog.Debug("cannot check idle park before recovery", "session_id", id, "error", err)
		return nil
	}
	return r.offerReplacementPark(ctx, &c, id, target, controller.IdleParkDeadWorker, executor)
}
