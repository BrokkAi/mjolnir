// Port of mj-daemon/src/pollers/provider_auth.rs.

// Provider interpretation is refreshed in background, once per Codex configuration.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One Codex configuration: a home, and the profile overlay layered over it.
type configSource = struct {
	V0 string
	V1 *string
}

// Rust derives: Clone, Default
type providerAuthCache struct {
	files map[configSource]struct {
		V0 core.ConfigFiles
		V1 *bool
	}
	schemes map[string]bool
	parses  int
}

// Called by the existing 500 ms background configuration refresh. A
// malformed provider is reported and excluded until its contents change.
func (p *providerAuthCache) refresh(config *core.Config) bool {
	panic("unported: mj-daemon/src/pollers/provider_auth.rs ProviderAuthCache::refresh")
}
