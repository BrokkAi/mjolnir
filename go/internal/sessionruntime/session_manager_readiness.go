// Port of mj-session-runtime/src/session_manager/readiness.rs.

// The worker owns startup expiry. Only pre-deadline workers use the legacy
// clock.

package sessionruntime

import (
	"context"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

const HarnessReadinessTimeout = core.NativeSessionStartupTimeout

// HarnessStartupFailure is the worker's terminal decision that its harness
// failed to start, with the record state and revision it was observed under.
type HarnessStartupFailure struct {
	Cause             string
	ObservedState     core.SessionState
	ObservedUpdatedAt string
}

func (f HarnessStartupFailure) CauseText() string {
	return f.Cause
}

// HarnessFailureHandler is installed by the daemon on the session manager and
// reports whether it handled the failure, including a queued startup notice.
type HarnessFailureHandler func(ctx context.Context, sessionID string, failure HarnessStartupFailure) (bool, error)

// MissingTargetObservation identifies the record checked under the worker
// permit. For a missing workspace the store chooses the detail from the
// recovery copy, so the directory itself never crosses this boundary.
type MissingTargetObservation struct {
	WorkspaceMissing bool
	Detail           string
	ObservedRevision string
}

// MissingTargetHandler records the loss under recovery admission. Only
// after releasing admission does recovery call finish to start follow-up work.
type MissingTargetHandler func(ctx context.Context, sessionID string, obs MissingTargetObservation) (recorded bool, finish func(), err error)

// harnessStartupWait is the watch's state: a sealed interface over
// harnessStartupWaitLegacy, harnessStartupWaitStarted and
// harnessStartupWaitApplied.
//
//sumtype:decl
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
	if _, applied := w.waiting.(harnessStartupWaitApplied); applied {
		return "", false
	}
	if operational != nil {
		if failed, ok := operational.HarnessPreparation.(core.HarnessPreparationFailed); ok {
			return sessiontypes.HarnessPreparationFailure{Step: failed.Step, ErrorText: failed.Error}.Error(), true
		}
	}
	if protocol >= core.RelayWorkerStartupDeadlineProtocol {
		w.waiting = nil
		return "", false
	}
	waited, due := w.observe(now, operational)
	if !due {
		return "", false
	}
	return fmt.Sprintf(
		"the daemon did not observe a usable harness within %ds after hearing from the legacy worker",
		int64(waited/time.Second),
	), true
}

func (w *HarnessStartupWatch) LostContact() {
	w.waiting = nil
}

// Applied is called only after the guarded report was handled inside the
// actor loop.
func (w *HarnessStartupWatch) Applied() {
	w.waiting = harnessStartupWaitApplied{}
}

// observe: only the owning actor calls this after successful hello/sync,
// including unchanged syncs. A nil operational clears contact immediately,
// independently of the delayed display status. Never run a clock decision on
// a cached view. It returns how long until the legacy deadline, if one runs.
func (w *HarnessStartupWatch) observe(now time.Time, operational *core.RelayOperationalState) (time.Duration, bool) {
	if operational == nil {
		w.waiting = nil
		return 0, false
	}
	_, preparing := operational.HarnessPreparation.(core.HarnessPreparationPreparing)
	if operational.NativeSessionIsReady() || preparing {
		w.waiting = nil
		return 0, false
	}
	if w.waiting == nil {
		w.waiting = harnessStartupWaitLegacy{waiting{since: now}}
	}
	// Match the launch path: an observed harness start gets its own full
	// allowance, rather than spending the worker's earlier legacy wait.
	if _, started := operational.HarnessPreparation.(core.HarnessPreparationStarted); started {
		if _, legacy := w.waiting.(harnessStartupWaitLegacy); legacy {
			w.waiting = harnessStartupWaitStarted{waiting{since: now}}
		}
	}
	var timer waiting
	switch state := w.waiting.(type) {
	case harnessStartupWaitLegacy:
		timer = state.waiting
	case harnessStartupWaitStarted:
		timer = state.waiting
	default:
		// Applied.
		return 0, false
	}
	waited := max(now.Sub(timer.since), 0)
	if waited < HarnessReadinessTimeout {
		return 0, false
	}
	return waited, true
}
