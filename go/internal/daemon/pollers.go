// Port of mj-daemon/src/pollers.rs.

// Background feeds for the control surfaces. Everything here runs off the
// event loop and reports back over a channel; the loop that consumes them
// never blocks. See daemonfeed.Feed for the wait-then-drain shape they all share.
//
// Rust's `pub use` items of this module (`QUOTA_REFRESH_INTERVAL`, the
// controller's lifecycle and quota types, ...) are not re-declared; Go
// imports the owning packages.

package daemon

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
)

// When a quota reading stops counting as current. A reading only goes stale
// once a scheduled refresh should already have replaced it, so this is
// derived from the refresh interval rather than chosen next to it: a shorter
// threshold would label every healthy quota "stale" for part of every cycle.
// The extra interval is slack for a refresh that is itself still running.
const QuotaStaleAfter = 2 * accounts.QuotaRefreshInterval

// How often the daemon looks for a newer copy of every container image its
// targets use. Launches no longer pull, so this is what makes a remote
// `:latest` tag current, and it has to be rare enough to stay off the
// registry's back.
const ImageRefreshInterval time.Duration = 60 * 60 * time.Second

// How long the first refresh waits after the daemon starts, before the
// interval takes over.
//
// That first refresh is the pre-pull for the person's first session: it
// downloads every configured image the host does not have, so a Create does
// not sit in "Provisioning" waiting on a multi-gigabyte download. It is kept
// short for that reason, and non-zero only so it lands behind the cleanup and
// recovery work the daemon also schedules at startup, which competes with it
// for the SSH admission slots.
const imageRefreshDelay time.Duration = 2 * time.Second

const resourcePollTimeout time.Duration = 15 * time.Second

const CapacityPollInterval time.Duration = 30 * time.Second
