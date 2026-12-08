// Port of mj-daemon/src/pollers/feed.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// CredentialSyncSource is the credential sync coordinator's results as a
// feed source (Rust's `daemonfeed.FeedSource for CredentialSyncCoordinator`; the other
// foreign impls are daemonfeed.ChannelSource, daemonfeed.UnboundedSource, daemonfeed.WatchSource and
// daemonfeed.SessionManagerSource above).
type CredentialSyncSource struct {
	coordinator *sessionruntime.CredentialSyncCoordinator
}

// NewCredentialSyncSource is the feed source over coordinator.
func NewCredentialSyncSource(coordinator *sessionruntime.CredentialSyncCoordinator) *CredentialSyncSource {
	return &CredentialSyncSource{coordinator: coordinator}
}

func (s *CredentialSyncSource) Wait(ctx context.Context) (core.CredentialSyncResult, bool) {
	return s.coordinator.Result(ctx)
}

func (s *CredentialSyncSource) PollNow() (core.CredentialSyncResult, bool) {
	return s.coordinator.TryResult()
}
