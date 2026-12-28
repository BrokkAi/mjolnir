// Port of mj-cli/src/pollers.rs.
//
// Terminal-specific adapters for controller background feeds. Rust's
// re-export of `mj_daemon::pollers::*` is not declared: Go callers use the
// daemon package directly.

package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// dashboardLifecycleUpdate is one lifecycle operation's result. Completion
// identity belongs to the UI operation that started the work; the daemon's
// lifecycle projection remains the authority for session state. Exactly one
// of success and failure is set. Declared for the dashboard (slice 2b).
type dashboardLifecycleUpdate struct {
	sessionID string
	success   daemonfeed.LifecycleSuccess
	failure   *dashboardLifecycleFailure
	operation *atomic.Bool
	// launch is the registration of the launch this update ends, for the
	// create wait's answer; nil for every other operation. The answer can be
	// applied before its registration, so the Launch failed dialog reads
	// the launch from here, not from the local operation.
	launch *registeredDashboardSession
}

type dashboardLifecycleFailureKind int

const (
	dashboardLifecycleFailed dashboardLifecycleFailureKind = iota
	dashboardLifecycleAdmissionUnconfirmed
	dashboardLifecycleObservationUnavailable
)

// dashboardLifecycleFailure is why a dashboard lifecycle operation did not
// report success; message is the error of a dashboardLifecycleFailed, and
// final is whether the daemon refused it finally (client.IsFinalRefusal).
type dashboardLifecycleFailure struct {
	kind    dashboardLifecycleFailureKind
	message string
	code    string
	final   bool
}

// dashboardLifecycleFailureFrom is Rust's `From<anyhow::Error>`: an
// unconfirmed admission or an unavailable observation is told apart from a
// failure, and logged.
func dashboardLifecycleFailureFrom(err error) dashboardLifecycleFailure {
	var unconfirmed client.LifecycleAdmissionUnconfirmed
	var unavailable client.LifecycleObservationUnavailable
	switch {
	case errors.As(err, &unconfirmed):
		slog.Warn("daemon lifecycle acceptance is unconfirmed", "error", err.Error())
		return dashboardLifecycleFailure{kind: dashboardLifecycleAdmissionUnconfirmed}
	case errors.As(err, &unavailable):
		slog.Warn("daemon lifecycle observation is unavailable", "error", err.Error())
		return dashboardLifecycleFailure{kind: dashboardLifecycleObservationUnavailable}
	}
	var refusal client.DaemonRefusal
	if errors.As(err, &refusal) {
		return dashboardLifecycleFailure{kind: dashboardLifecycleFailed, message: err.Error(), code: refusal.Code, final: refusal.Final}
	}
	return dashboardLifecycleFailure{kind: dashboardLifecycleFailed, message: err.Error()}
}

func (f dashboardLifecycleFailure) Error() string {
	switch f.kind {
	case dashboardLifecycleAdmissionUnconfirmed:
		return l10n.T("daemon acceptance was not confirmed; check session status before retrying")
	case dashboardLifecycleObservationUnavailable:
		return l10n.T("operation observation is unavailable; check session status")
	case dashboardLifecycleFailed:
		return f.message
	}
	panic(fmt.Sprintf("unclassified dashboard lifecycle failure %d", f.kind))
}

const workerDiagnosisTimeout = 15 * time.Second

// applyWorkerPollUpdate applies one worker poll's reachability to the
// dashboard. The daemon owns durable missing-target findings and publishes
// their notice. It returns the poll's projection when it carried one, and
// nil otherwise.
func applyWorkerPollUpdate(dashboard *tui.DashboardState, update daemonfeed.WorkerPollUpdate) *materializedProjection {
	failure := update.View.Error
	if failure == nil || failure.Kind != wiretypes.ViewErrorKindStoreFailed {
		dashboard.ClearStoreFailure(update.SessionID)
	}
	switch {
	case failure != nil && failure.Kind == wiretypes.ViewErrorKindUnreachable:
		dashboard.MarkTranscriptUnavailable(update.SessionID)
		slog.Warn("relay unreachable", "error", failure.Message, "session_id", update.SessionID)
		dashboard.ReportSessionUnreachable(update.SessionID)
	case failure != nil && failure.Kind == wiretypes.ViewErrorKindTargetMissing:
		dashboard.MarkTranscriptUnavailable(update.SessionID)
		dashboard.ClearSessionUnreachable(update.SessionID)
	case failure != nil && failure.Kind == wiretypes.ViewErrorKindProjectionIntegrity:
		// Deterministic failure: no worker diagnostics. Like an unreachable
		// relay, it is a live poll fact and is never persisted as a session
		// last_error.
		dashboard.MarkTranscriptUnavailable(update.SessionID)
		dashboard.ClearSessionUnreachable(update.SessionID)
		dashboard.SetNotice(l10n.F(
			"Session %s: transcript projection failed: %s",
			update.SessionID[:min(len(update.SessionID), 8)],
			failure.Message,
		))
	case failure != nil && failure.Kind == wiretypes.ViewErrorKindUnverifiedEvents:
		// The worker answered; its events failed verification. A live
		// poll fact like projection integrity, never persisted.
		dashboard.MarkTranscriptUnavailable(update.SessionID)
		dashboard.ClearSessionUnreachable(update.SessionID)
		dashboard.SetNotice(l10n.F(
			"Session %s: %s",
			update.SessionID[:min(len(update.SessionID), 8)],
			failure.Message,
		))
	case failure != nil && failure.Kind == wiretypes.ViewErrorKindStoreFailed:
		// The daemon's own store failed; nothing is known against the worker.
		dashboard.ClearSessionUnreachable(update.SessionID)
		dashboard.ReportStoreFailure(update.SessionID, failure.Message)
	case failure == nil && update.View.Connected:
		dashboard.ReportSessionReachable(update.SessionID)
	}
	if update.View.Snapshot == nil {
		return nil
	}
	projection := materializedProjectionFromSnapshot(*update.View.Snapshot)
	return &projection
}
