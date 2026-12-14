// Telemetry status shown by `mj daemon status`.

package cli

import (
	"errors"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

func telemetryStatusLine(status telemetry.Status) string {
	collect := telemetryStateText(status.Collect)
	upload := telemetryStateText(status.Upload)
	reason := telemetryReasonText(status.Reason)
	if status.PendingEvents != nil && status.PendingError == "" {
		return l10n.Count(*status.PendingEvents,
			"Telemetry: collect: %s; upload: %s (%s); spool path %s; %d pending event",
			"Telemetry: collect: %s; upload: %s (%s); spool path %s; %d pending events",
			collect, upload, reason, status.SpoolPath, *status.PendingEvents)
	}
	pendingError := status.PendingError
	if pendingError == "" {
		pendingError = l10n.T("not reported")
	}
	return l10n.F("Telemetry: collect: %s; upload: %s (%s); spool path %s; pending events unavailable: %s",
		collect, upload, reason, status.SpoolPath, pendingError)
}

func telemetryStateText(on bool) string {
	if on {
		return l10n.Tc("telemetry state", "on")
	}
	return l10n.Tc("telemetry state", "off")
}

func telemetryReasonText(reason telemetry.Reason) string {
	switch reason {
	case telemetry.ReasonConfigurationError:
		return l10n.T("configuration error")
	case telemetry.ReasonDisabledInConfiguration:
		return l10n.T("disabled in configuration")
	case telemetry.ReasonDoNotTrack:
		return l10n.T("DO_NOT_TRACK")
	case telemetry.ReasonCI:
		return l10n.T("CI")
	case telemetry.ReasonDevelopmentDSN:
		return l10n.T("development DSN")
	case telemetry.ReasonNoDevelopmentDSN:
		return l10n.T("no development DSN")
	case telemetry.ReasonNonDefaultInstance:
		return l10n.T("non-default instance")
	case telemetry.ReasonNoCompiledDSN:
		return l10n.T("no compiled DSN")
	case telemetry.ReasonCompiledDSN:
		return l10n.T("compiled DSN")
	case telemetry.ReasonConsentNotRecorded:
		return l10n.T("consent not recorded")
	case telemetry.ReasonSpoolNotOpened:
		return l10n.T("spool not opened")
	default:
		return l10n.T("not reported")
	}
}

// telemetryStatusUnsupported recognizes a daemon that predates the telemetry
// status route: either it has no HTTP API endpoint or its API answers 404.
func telemetryStatusUnsupported(err error) bool {
	if errors.Is(err, client.ErrMissingAPIEndpoint) {
		return true
	}
	var apiErr *client.HttpApiError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}
