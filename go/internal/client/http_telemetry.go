// Telemetry status for terminal clients and management connections.

package client

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// TelemetryStatus reports the daemon's start-time telemetry decision, spool
// path and pending event count.
func (c *HttpDaemonClient) TelemetryStatus(ctx context.Context) (telemetry.Status, error) {
	body, err := HttpGetJSON[daemonBody[telemetry.Status]](ctx, c, "/api/v1/telemetry/status")
	return body.value, err
}

// TelemetryStatus asks the daemon for its telemetry state over the HTTP API
// rather than a new control action.
func (m *ManagementClient) TelemetryStatus(ctx context.Context) (telemetry.Status, error) {
	api, err := m.inner.HTTP(ctx)
	if err != nil {
		return telemetry.Status{}, err
	}
	return api.TelemetryStatus(ctx)
}
