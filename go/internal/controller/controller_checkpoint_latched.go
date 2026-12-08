// Port of mj-controller/src/controller/checkpoint/latched.rs.

package controller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// What a person is told when queued mailbox wakes are left out of a saved or
// recovered queue: their messages are in the transcript, and the agent will
// not receive them. `missed` is a past participle ("saved"), and `reason` a
// whole clause.
func lostWakesNotice(count int, missed string, reason string) string {
	turns, their := "turns", "Their"
	if count == 1 {
		turns, their = "turn", "Its"
	}
	return fmt.Sprintf(
		"%d queued message %s could not be %s: %s. %s messages stay in the transcript, but the agent will not receive them.",
		count, turns, missed, reason, their,
	)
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
	slog.Warn("checkpoint requires a worker restart; restarting and retrying",
		"session_id", sessionID, "error", errorArg)
	executor.NotifyNotice("Stopping the unresponsive worker and saving the session without starting its harness")
	connection, err := c.restartWorkerForCheckpointOnly(ctx, sessionID, executor, backend, workerRoot, reconnect)
	if err != nil {
		return nil, err
	}
	controllerRelayLeaseReplaceConnection(relay, connection)
	return barrierRecoveryOutcomeRestarted{}, nil
}
