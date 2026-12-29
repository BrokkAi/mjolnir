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

func clientCrash(ctx context.Context, _ *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[telemetry.ClientCrashRequest](r, true)
	if err != nil {
		return nil, err
	}
	d := telemetry.StartDecision()
	policy := telemetry.ClientCrashPolicy{Capture: d.Capture(), InstanceID: d.InstanceID, Unavailable: d.Unavailable}
	if policy.Capture == telemetry.CaptureUpload {
		policy.Consent = d.Consent
	}
	if request.Report != nil {
		if d.Unavailable {
			return nil, ApiFailureUnavailable("telemetry unavailable") //l10n:ignore the background crash handoff writes this diagnostic only to logs
		}
		event, destination, ok, invalid := telemetry.ClientCrashEvent(*request.Report, d)
		if invalid != "" {
			return nil, ApiFailureBadRequest("invalid crash " + invalid)
		}
		policy.Outcome = "discarded"
		if ok {
			if err := telemetry.WriteActive(ctx, event, destination); err != nil {
				return nil, ApiFailureUnavailable(err.Error())
			}
			policy.Outcome = "recorded"
		}
	}
	return JSONResponse(http.StatusOK, policy), nil
}
