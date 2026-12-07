// Port of mj-daemon/src/review_host/selection.rs.

// Resolve every reviewer through the daemon's shared profile candidate service.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func resolve(ctx context.Context, handle sessionruntime.ManagedSessionHandle, settings *core.ReviewConfig, backend server.SubagentBackend) ([]core.ResolvedReviewSettings, error) {
	panic("unported: mj-daemon/src/review_host/selection.rs resolve")
}

// Resolves one model choice, such as the brief writer's, to a profile the
// way every reviewer is resolved.
func resolveChoice(ctx context.Context, backend server.SubagentBackend, choice core.SubagentChoice) (core.ResolvedReviewSettings, error) {
	panic("unported: mj-daemon/src/review_host/selection.rs resolve_choice")
}

func configuredChoices(ctx context.Context, settings core.ReviewConfig, config *core.Config, backend server.SubagentBackend) ([]core.SubagentChoice, bool, error) {
	panic("unported: mj-daemon/src/review_host/selection.rs configured_choices")
}
