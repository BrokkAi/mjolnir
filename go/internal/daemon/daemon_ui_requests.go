// Port of mj-daemon/src/daemon/ui_requests.rs.

// Dashboard requests made on the person's behalf (`mj ui`).
//
// The daemon only checks a request and publishes it in the runtime feed;
// each attached dashboard applies it as input. The dashboard stays the one
// owner of its layout and of any Settings draft, and nothing here writes the
// configuration: staged settings wait for the person to save them.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// How many recent requests the feed carries. A dashboard applies only the
// requests newer than the ones present when it attached, so this bounds
// memory rather than delivery.
const retainedUIRequests int = 16

// Rust derives: Default
type uiRequestBoard struct {
	incarnation string
	nextID      uint64
	retained    []client.UiRequest
}

func (u *uiRequestBoard) published() []client.UiRequest {
	panic("unported: mj-daemon/src/daemon/ui_requests.rs UiRequestBoard::published")
}

// Check a request against the current sessions and configuration, then
// publish it to every attached dashboard.
func (r *RuntimeState) requestUI(body client.UiRequestBody) (client.UiRequestReceipt, error) {
	panic("unported: mj-daemon/src/daemon/ui_requests.rs RuntimeState::request_ui")
}
