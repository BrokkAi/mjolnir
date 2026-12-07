// Port of mj-controller/src/controller/checkpoint/latched.rs.

package controller

import (
	"context"
	"fmt"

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
type barrierRecoveryOutcome interface{ isBarrierRecoveryOutcome() }

type barrierRecoveryOutcomeRestarted struct{}

type barrierRecoveryOutcomeCloseRejected struct {
	value error
}

func (barrierRecoveryOutcomeRestarted) isBarrierRecoveryOutcome()     {}
func (barrierRecoveryOutcomeCloseRejected) isBarrierRecoveryOutcome() {}

func (c *Controller) recoverCheckpointBarrier(ctx context.Context, sessionID string, executor core.CommandExecutor, relay controllerRelayLease, backend *core.TargetsTargetLocator, workerRoot string, reconnect *core.CommandSpec, beforeEscalating BeforeClose, errorArg error) (barrierRecoveryOutcome, error) {
	panic("unported: mj-controller/src/controller/checkpoint/latched.rs Controller::recover_checkpoint_barrier")
}
