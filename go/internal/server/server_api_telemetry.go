// Telemetry status route for the terminal's daemon diagnostics.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// telemetryStatus is `GET /api/v1/telemetry/status`: the daemon's start-time
// telemetry decision, spool path and pending event count.
func telemetryStatus(_ context.Context, _ *serverState, _ *http.Request) (*Response, error) {
	return JSONResponse(http.StatusOK, telemetry.CurrentStatus(core.CurrentDataLayout().Root())), nil
}
