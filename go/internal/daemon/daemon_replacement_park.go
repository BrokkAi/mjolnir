package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// replacementParkRefusal decides from the daemon's last committed view. That a
// dead worker recorded nothing after it is checked by the park itself.
func (r *RuntimeState) replacementParkRefusal(ctx context.Context, c *controller.Controller, id string, target core.TargetLocator, executor core.CommandExecutor) (string, error) {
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
	if last.Outcome == nil || last.Outcome.Result().Kind != core.TurnResultKindCompleted {
		return "the last turn did not end normally", nil
	}
	if _, idle := projection.Execution.(core.MaterializedExecutionStateIdle); !idle || projection.ActiveTurn != nil || len(projection.QueuedPrompts) != 0 || len(projection.PendingElicitations) != 0 {
		return "work or a question is pending", nil
	}
	// The daemon's record says both that the work is complete and since when.
	// The turn's own end is a time of the worker's clock, which may differ from
	// this one, and a dead worker cannot be asked. Only a worker that runs can
	// let the daemon decide a missing record.
	work, err := store.LoadWorkCompleteStates()
	if err != nil {
		return "", err
	}
	row, decided := work[id]
	if !decided || row.State == store.WorkCompleteStateArmed || row.CompletedOrdinal < last.CompletedOrdinal {
		return "whether its work is complete is not decided", nil
	}
	if core.EpochMillis()-row.WorkEndedAtMs() <= limit.Milliseconds() {
		return "its work has not been complete for the idle limit", nil
	}
	if why, err := c.IdleParkRefusal(session); why != "" || err != nil {
		return why, err
	}
	// It holds off every park until something finishes it, which may be the
	// very start this park would replace.
	if restart, err := store.LoadWorkerRestart(id); restart != nil || err != nil {
		return "a restart of its worker is not finished", err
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
// preparation admission. A foreground park cannot take either over. The work
// answers whether the session must start its worker instead; while another
// operation holds the session, that is not decided yet and the caller asks
// again.
func (r *RuntimeState) offerReplacementPark(ctx context.Context, c *controller.Controller, id string, target core.TargetLocator, mode controller.IdleParkMode, executor core.CommandExecutor) (park func(context.Context) (refused bool)) {
	why, err := r.replacementParkRefusal(ctx, c, id, target, executor)
	if mode == controller.IdleParkInsteadOfUpgrade && errors.Is(err, targets.ErrWindowsHelperUnavailable) {
		// The upgrade is what puts a new build's helper on a Windows host, and
		// this check comes before it (#2259). Only an upgrade's preparation may
		// upload here: recovery offers its park while it holds the worker's
		// permit. The upload takes time, so every fact is checked again.
		if err = c.PrepareWindowsHelper(ctx, id, executor); err == nil {
			why, err = r.replacementParkRefusal(ctx, c, id, target, executor)
		}
	}
	if err != nil || why != "" {
		slog.Debug("keeping automatic worker start", "session_id", id, "reason", why, "error", err)
		return nil
	}
	return func(work context.Context) bool {
		why, err := r.parkIdleSession(work, id, controller.IdlePark{Mode: mode}, target)
		if err != nil || why != "" {
			slog.Debug("parking instead of automatic start declined", "session_id", id, "reason", why, "error", err)
			return why != idleParkOtherOperation
		}
		return false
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
