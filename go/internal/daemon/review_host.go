// Port of mj-daemon/src/review_host.rs.

// The daemon's side of turn review. The host, its state and the environment
// it runs against are `mj_review_host::review_host`; what is here is the
// environment the daemon gives it, which reads the daemon's runtime state,
// and the constructors that start a host on that environment.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Starts the host's task, reviewing through the real controller.
func Spawn(control sessionruntime.SessionManagerControl, config reviewhost.ReviewConfigSource) reviewhost.TurnReviewHost {
	return spawnNotifying(control, config, func() {}, func() {}, nil, new(async.OnceLock[*RuntimeState]))
}

// Starts the production host and calls `changed` whenever a surface view
// is added, changed, or removed, and `settled` when its startup recovery
// ends or it stops. A review waits behind the background work `background`
// coordinates, such as a recovery copy, rather than racing it for the
// session.
func spawnNotifying(control sessionruntime.SessionManagerControl, config reviewhost.ReviewConfigSource, changed func(), settled func(), background *core.RecoveryGate, runtimeArg sharedReviewerRuntime) reviewhost.TurnReviewHost {
	return reviewhost.SpawnInNotifying(
		control,
		config,
		&ControllerEnvironment{
			manager:      &control,
			runtimeField: runtimeArg,
			Background:   background,
		},
		changed,
		settled,
	)
}
