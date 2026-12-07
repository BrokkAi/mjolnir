// Port of mj-controller/src/controller/checkpoint/validate.rs.

package controller

import (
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
	panic("unported: mj-controller/src/controller/checkpoint/validate.rs validate_checkpoint_barrier_snapshot")
}
