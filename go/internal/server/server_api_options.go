// Port of mj-server/src/server/api/options.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// options is `GET /api/v1/options`: the launch verdicts and the user's saved
// default.
func options(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/options.rs options")
}

// launchOptions builds the launch options from one projection.
//
// Kept apart from the handler so the mapping is a pure function of the
// projection and the preferences path, which is what the contract tests
// exercise. Everything here comes from the viewer projection, which is already
// the controller's redacted answer to "what is configured"; this function
// must not reach past it into `Config`.
func launchOptions(snapshot *ViewerSnapshot, preferencesPath string) LaunchOptions {
	panic("unported: mj-server/src/server/api/options.rs launch_options")
}

func launchTarget(target *ViewerTarget, hosts []ViewerTargetCapacity) LaunchTarget {
	panic("unported: mj-server/src/server/api/options.rs launch_target")
}

func launchAvailability(verdict client.AvailabilityVerdict) LaunchAvailability {
	panic("unported: mj-server/src/server/api/options.rs launch_availability")
}

// savedDefault reads the pair the user saved as their default, which the
// first setup also becomes.
//
// A missing file is ordinary, and a damaged one is not worth failing a read
// the caller can otherwise use, so both answer nil with the cause recorded at
// debug level. Session creation resolves an omitted profile or target from the
// same value, so the pair a caller reads here is the pair it may leave
// unnamed.
func savedDefault(path string) *LaunchDefault {
	panic("unported: mj-server/src/server/api/options.rs saved_default")
}
