// Port of mj-daemon/src/daemon/auto_afk.rs.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// The config coordinator owns the clock as well as every presence transition.
// A timer wake is only a hint: expiry must acquire this owner and recheck.
type inactivity struct {
	minutes      uint32
	lastActivity *time.Time
}

// Rust: `Inactivity::new`.
func newInactivity(minutes uint32) inactivity {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs Inactivity::new")
}

func (i *inactivity) reset() {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs Inactivity::reset")
}

func (i *inactivity) remaining() (time.Duration, bool) {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs Inactivity::remaining")
}

func (r *RuntimeState) configureInactivity(clock *inactivity, minutes uint32) {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs RuntimeState::configure_inactivity")
}

func (r *RuntimeState) RecordOperatorActivity(ctx context.Context) {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs RuntimeState::record_operator_activity")
}

func (r *RuntimeState) expireInactivity(ctx context.Context, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs RuntimeState::expire_inactivity")
}

func spawn(state *RuntimeState, cancellation context.Context) *core.JoinHandle[sessionruntime.Result[struct{}]] {
	panic("unported: mj-daemon/src/daemon/auto_afk.rs spawn")
}
