// Port of mj-controller/src/controller/checkpoint/validate.rs.

package controller

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Prove the barrier that latched an archive is still the same barrier, still
// held at the same ready cursor.
//
// The relay frontier may have moved past that cursor: an active ordinary
// barrier still accepts and journals submissions, it only freezes ACP
// dispatch. Nothing the harness could write reaches the workspace while
// dispatch is frozen, so an advanced frontier does not invalidate the archive.
// Requiring frontier equality here would fail every checkpoint that overlapped
// a prompt.
//
// A turn the harness starts on its own is the exception. The barrier freezes
// Mjolnir's dispatch, not the harness, so a harness turn that opened after the
// cursor was captured means the agent may have been writing to the workspace
// while it was staged. That archive is abandoned rather than installed.
func validateCheckpointBarrierSnapshot(snapshot *core.ManagedSessionSnapshot, commandID string, expected *core.RelayCursor) error {
	return validateCheckpointBarrierOn(snapshot.Operational.Get(), commandID, expected)
}

// validateCheckpointBarrierOn is validateCheckpointBarrierSnapshot over a
// bare operational state, for a reservation held without a projection to
// sync (the unverified lease): the same predicates, fed by Status.
func validateCheckpointBarrierOn(operational *core.RelayOperationalState, commandID string, expected *core.RelayCursor) error {
	if operational.CheckpointBarrier == nil || *operational.CheckpointBarrier != commandID {
		return fmt.Errorf("checkpoint barrier %s is no longer active", commandID)
	}
	if operational.CheckpointReady == nil || *operational.CheckpointReady != *expected {
		return fmt.Errorf("checkpoint barrier %s has a different ready cursor", commandID)
	}
	if operational.LastHarnessTurnStartedOrdinal != nil && *operational.LastHarnessTurnStartedOrdinal > expected.Ordinal {
		deferred := checkpointDeferredHarnessTurnDuringCapture()
		return &deferred
	}
	return nil
}
