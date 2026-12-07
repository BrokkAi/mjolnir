// Port of mj-review-host/src/review_host/override_push.rs.

package reviewhost

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// maxOverrides is the most findings one `override_review` call may decline.
const maxOverrides = 32

const findingBytes = 2 * 1024

const reasonBytes = 4 * 1024

// noticeOverridesBytes bounds the notice, which lists every override.
const noticeOverridesBytes = 24 * 1024

// validatedOverrides trims and bounds an `override_review` request, or says
// how to fix it (the error text).
func validatedOverrides(overrides []core.ReviewOverride) ([]core.ReviewOverride, error) {
	panic("unported: mj-review-host/src/review_host/override_push.rs validated_overrides")
}

func (s *HostState) OverridePush(sessionID string, path *string, overrides []core.ReviewOverride, reply PushReply) {
	panic("unported: mj-review-host/src/review_host/override_push.rs HostState::override_push")
}

func runOverride(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, sessionID string, path *string, overrides []core.ReviewOverride) (any, error) {
	panic("unported: mj-review-host/src/review_host/override_push.rs run_override")
}
