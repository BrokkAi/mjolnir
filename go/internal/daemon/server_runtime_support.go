// Port of mj-daemon/src/server_runtime/support.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Why the control loop is stopping because one of its feeds ended.
//
// During shutdown every feed ends, and that is the plan. At any other time it
// means the phone server has lost the machinery it exists to drive, so it
// says which feed and exits non-zero instead of reporting success.
func feedStopped(shuttingDown bool, reason string) error {
	panic("unported: mj-daemon/src/server_runtime/support.rs feed_stopped")
}

func controllerActionSessionID(action server.ControllerAction) (string, bool) {
	panic("unported: mj-daemon/src/server_runtime/support.rs controller_action_session_id")
}

// Flatten a joined blocking result into the answer a viewer receives.
func flattenStored[T any](joined sessionruntime.Result[sessionruntime.Result[T]]) (T, error) {
	panic("unported: mj-daemon/src/server_runtime/support.rs flatten_stored")
}
