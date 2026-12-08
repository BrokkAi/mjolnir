// Port of mj-session-runtime/src/session_manager/pollable.rs.

// Which sessions have a live target worth connecting to or sampling.

package sessionruntime

import (
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// pollabilityVisits counts the sessions session_target_is_pollable looked at;
// tests read it with TakePollabilityVisits. Rust keeps it thread-local; the
// Go counter is process-wide, so a test that reads it runs alone.
var pollabilityVisits atomic.Int64

// TakePollabilityVisits reads and resets the visit count.
func TakePollabilityVisits() int {
	return int(pollabilityVisits.Swap(0))
}

// SessionTargetIsPollable is whether the session has a live target worth
// connecting to or sampling.
//
// `is_active` means visible on the active dashboard, not necessarily backed
// by a live target. A recoverable error stays visible so the user can resume
// its checkpoint, but its failed target must not keep reconnecting or being
// sampled. `Destroying` also stays visible, but its verified close has
// permanently handed the target to cleanup, even after a cleanup task fails.
//
// `Provisioning` is excluded for the same reason `credential_sync_targets`
// excludes it, and for a sharper one: a session gets its `target` as soon as
// the target itself exists, which is before its worker binary has been
// copied into place. Polling that window means running `execve` on a file
// `cp` still holds open for writing, which fails with `ETXTBSY` and leaves
// the session recorded as unreachable. Provisioning connects to its own
// worker when it is ready and then marks the session `Running`, which is when
// there is something here to poll.
//
// `Parked` is excluded because a parked sub-agent's worker was stopped on
// purpose: polling it would find a dead worker, and the session manager's
// recovery would start it again. This predicate is what keeps the session
// manager, worker recovery and resource sampling away from parked children.
func SessionTargetIsPollable(session *core.SessionRecord) bool {
	// Rust counts under `cfg!(test)` as well as with the fixtures enabled; a
	// Go test binary opts in to the fixtures from an init function.
	if core.TestFixturesEnabled() {
		pollabilityVisits.Add(1)
	}
	if !session.State.IsActive() {
		return false
	}
	switch session.State {
	case core.SessionStateError, core.SessionStateStartupCleanup, core.SessionStateProvisioning,
		core.SessionStateDestroying, core.SessionStateParked:
		return false
	default:
	}
	return session.Target != nil
}
