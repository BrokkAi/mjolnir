// Port of mj-controller/src/controller/interrupted.rs.

// The words for a session whose lifecycle operation died with the daemon.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Why a record left in an in-flight lifecycle state has nobody to finish it,
// in words the user reads in `mj sessions` and the TUI.
//
// Every in-flight state needs an owner that will complete it. A durable move
// intent owns its session, `pollers::is_interrupted_close` owns a close or teardown
// that still holds its target, and
// `database::recover_interrupted_checkpointing_sessions` returns an
// interrupted `Checkpointing` record to `Running` before the controller
// loads. What is left is a record whose operation died with the process, and
// it has to say so instead of waiting forever.
//
// `None` means the state needs no reconciliation; callers exclude the owned
// sessions before asking.
func InterruptedLifecycleCause(session *core.SessionRecord) (string, bool) {
	panic("unported: mj-controller/src/controller/interrupted.rs interrupted_lifecycle_cause")
}
