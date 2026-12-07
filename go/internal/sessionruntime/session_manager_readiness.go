// Port of mj-session-runtime/src/session_manager/readiness.rs.

// The worker owns startup expiry. Only pre-deadline workers use the legacy
// clock.

package sessionruntime

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const HarnessReadinessTimeout = core.NativeSessionStartupTimeout

// HarnessStartupFailure is the worker's terminal decision that its harness
// failed to start.
type HarnessStartupFailure struct {
	Cause             string
	ObservedUpdatedAt string
}

func (f HarnessStartupFailure) CauseText() string {
	panic("unported: mj-session-runtime/src/session_manager/readiness.rs HarnessStartupFailure::cause")
}

// HarnessFailureHandler is installed by the daemon on the session manager and
// reports whether it recorded the failure.
type HarnessFailureHandler func(ctx context.Context, sessionID string, failure HarnessStartupFailure) (bool, error)

// harnessStartupWait is the watch's state: a sealed interface over
// harnessStartupWaitLegacy, harnessStartupWaitStarted and
// harnessStartupWaitApplied.
type harnessStartupWait interface{ isHarnessStartupWait() }

type waiting struct{ since time.Time }

type harnessStartupWaitLegacy struct{ waiting }
type harnessStartupWaitStarted struct{ waiting }
type harnessStartupWaitApplied struct{}

func (harnessStartupWaitLegacy) isHarnessStartupWait()  {}
func (harnessStartupWaitStarted) isHarnessStartupWait() {}
func (harnessStartupWaitApplied) isHarnessStartupWait() {}

// HarnessStartupWatch is one actor's view of its worker's harness startup.
// The actor owns it.
type HarnessStartupWatch struct {
	waiting harnessStartupWait
}

// ObserveWorker: explicit failures are the worker's terminal decision. The
// daemon clock is used only when the negotiated worker version has no such
// decision. It returns the failure cause, if one is due.
func (w *HarnessStartupWatch) ObserveWorker(now time.Time, protocol uint32, operational *core.RelayOperationalState) (string, bool) {
	panic("unported: mj-session-runtime/src/session_manager/readiness.rs HarnessStartupWatch::observe_worker")
}

func (w *HarnessStartupWatch) LostContact() {
	panic("unported: mj-session-runtime/src/session_manager/readiness.rs HarnessStartupWatch::lost_contact")
}

// Applied is called only after the guarded write was accepted inside the
// actor loop.
func (w *HarnessStartupWatch) Applied() {
	panic("unported: mj-session-runtime/src/session_manager/readiness.rs HarnessStartupWatch::applied")
}

// observe: only the owning actor calls this after successful hello/sync,
// including unchanged syncs. A nil operational clears contact immediately,
// independently of the delayed display status. Never run a clock decision on
// a cached view. It returns how long until the legacy deadline, if one runs.
func (w *HarnessStartupWatch) observe(now time.Time, operational *core.RelayOperationalState) (time.Duration, bool) {
	panic("unported: mj-session-runtime/src/session_manager/readiness.rs HarnessStartupWatch::observe")
}
