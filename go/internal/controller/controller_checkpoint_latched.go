// Port of mj-controller/src/controller/checkpoint/latched.rs.

package controller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func lostWakesNotice(count int) l10n.Message {
	return l10n.CountMsg(count,
		"%d queued message turn could not be recovered: only the stopped worker held their prompts. Its messages stay in the transcript, but the agent will not receive them.",
		"%d queued message turns could not be recovered: only the stopped worker held their prompts. Their messages stay in the transcript, but the agent will not receive them.", count)
}

// A rejected close leaves the original worker untouched. Restart errors are
// separate: they may have already stopped it and must retain recovery intent.
//
//sumtype:decl
type barrierRecoveryOutcome interface{ isBarrierRecoveryOutcome() }

type barrierRecoveryOutcomeRestarted struct{}

type barrierRecoveryOutcomeCloseRejected struct {
	value error
}

func (barrierRecoveryOutcomeRestarted) isBarrierRecoveryOutcome()     {}
func (barrierRecoveryOutcomeCloseRejected) isBarrierRecoveryOutcome() {}

func (c *Controller) recoverCheckpointBarrier(ctx context.Context, sessionID string, executor core.CommandExecutor, relay *controllerRelayLease, backend *core.TargetsTargetLocator, workerRoot string, reconnect *core.CommandSpec, beforeEscalating BeforeClose, errorArg error) (barrierRecoveryOutcome, error) {
	if !checkpointBarrierNeedsWorkerRestart(errorArg) {
		return nil, errorArg
	}
	// Commit the explicit stop before replacing a live harness with a
	// checkpoint-only worker. An aborted close must never need rollback.
	if beforeEscalating != nil {
		if err := beforeEscalating(ctx); err != nil {
			return barrierRecoveryOutcomeCloseRejected{value: err}, nil
		}
	}
	// The failed barrier already synchronized this exclusive lease. Only the
	// replacement gets a fresh connection and readiness wait.
	snapshot := controllerRelayLeaseConnectionMut(relay).Snapshot()
	if err := c.observePendingWorker(ctx, sessionID, snapshot); err != nil {
		return nil, fmt.Errorf("%w: observe worker before checkpoint restart: %w", errorArg, err)
	}
	slog.Warn("checkpoint requires a worker restart; restarting and retrying",
		"session_id", sessionID, "error", errorArg)
	executor.NotifyNotice(l10n.Msg("Stopping the unresponsive worker and saving the session without starting its harness"))
	connection, err := c.restartWorkerForCheckpointOnly(ctx, sessionID, executor, backend, workerRoot, reconnect)
	if err != nil {
		return nil, fmt.Errorf("%w: restart for checkpoint: %w", errorArg, err)
	}
	controllerRelayLeaseReplaceConnection(relay, connection)
	return barrierRecoveryOutcomeRestarted{}, nil
}
