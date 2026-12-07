// Port of mj-daemon/src/daemon/session_lifecycle.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

func (r *RuntimeState) joinLifecycle(sessionID string, kind lifecycleKind, key string) (startedLifecycle, bool, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs RuntimeState::join_lifecycle")
}

func (r *RuntimeState) startSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs RuntimeState::start_session_lifecycle")
}

func (r *RuntimeState) admitSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs RuntimeState::admit_session_lifecycle")
}

func (r *RuntimeState) waitSessionLifecycle(ctx context.Context, receipt client.LifecycleReceipt) (client.LifecycleCompletion, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs RuntimeState::wait_session_lifecycle")
}

func (s *startedLifecycle) wait(ctx context.Context) (client.LifecycleCompletion, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs StartedLifecycle::wait")
}

func (s *startedLifecycle) accepted(ctx context.Context) (client.LifecycleReceipt, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs StartedLifecycle::accepted")
}

func (s *startedLifecycle) confirmAcceptance(ctx context.Context) (client.LifecycleReceipt, error) {
	panic("unported: mj-daemon/src/daemon/session_lifecycle.rs StartedLifecycle::confirm_acceptance")
}
