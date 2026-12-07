// Port of mj-review-host/src/review_host/set_base.rs.

package reviewhost

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func (s *HostState) SetPushBase(sessionID string, commit string, path *string, reply PushReply) {
	panic("unported: mj-review-host/src/review_host/set_base.rs HostState::set_push_base")
}

func runSetBase(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, sessionID string, commit string, path *string) (any, error) {
	panic("unported: mj-review-host/src/review_host/set_base.rs run_set_base")
}
