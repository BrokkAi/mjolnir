// Port of mj-daemon/src/daemon/lifecycle.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type parkDeferred struct{}

// Rust: `Display::fmt`.
func (p *parkDeferred) Error() string {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs ParkDeferred::fmt")
}

type lifecycleStart struct {
	origin            core.LifecycleOrigin
	resumeWorkspaceID *string
	requestKey        *string
	// The control the caller keeps to cancel or commit the operation; a new
	// one when the caller does not need it.
	control         *LifecycleControl
	phase           lifecyclePhase
	moveOperationID *string
	// Admit this operation only while no handoff drains, under this label.
	// Work nobody asked for, which the next daemon starts again, uses it;
	// anything a person asked for holds the handoff instead.
	deferrableAdmission *string
	// The requester was already answered "accepted" and holds handoff
	// admission for this operation, as an accepted destroy does (#1191). A
	// draining daemon answers a queued request "not started" so its client
	// retries; it must not say that to this one. It queues and preempts
	// through the drain, and the stop or handoff waits for it under the
	// bound of the admission it holds.
	holdsThroughDrain bool
}

func (l *lifecycleStart) automatic() lifecycleStart {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs LifecycleStart::automatic")
}

func (l *lifecycleStart) holdingThroughDrain() lifecycleStart {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs LifecycleStart::holding_through_drain")
}

// Rust: `LifecycleStart::request`.
func lifecycleStartRequest(key string, workspace *string, control *LifecycleControl) lifecycleStart {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs LifecycleStart::request")
}

type admissionMode int

const (
	// Identical selections join running work; a completed attempt may retry.
	admissionModeFreshRequest admissionMode = iota
	// Durable caller keys also identify a previously completed request.
	admissionModeReplay
	// A coordinator's finished-child park declines instead of preempting.
	admissionModeHousekeepingPark
)

type lifecycleAdmissionOptions struct {
	queued     bool
	mode       admissionMode
	acceptance lifecycleAcceptance
}

// A lifecycle's work with its closure and future types erased. The
// admission functions below are large, and as generic functions they were
// compiled again for each of the 109 closures passed to them; taking the work
// boxed, they are compiled once. The entry points box it.
type lifecycleWork = func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)

func moveLifecycleRequest(kind lifecycleKind) core.LifecycleRequest {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs move_lifecycle_request")
}

func boxedLifecycleWork(work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) lifecycleWork {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs boxed_lifecycle_work")
}

func (r *RuntimeState) startOrJoinLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::start_or_join_lifecycle")
}

func (r *RuntimeState) startAutomaticLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::start_automatic_lifecycle")
}

func (r *RuntimeState) startOrJoinLifecycleForWorkspace(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::start_or_join_lifecycle_for_workspace")
}

func (r *RuntimeState) startOrJoinLifecycleWithKey(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, requestKey *string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::start_or_join_lifecycle_with_key")
}

func (r *RuntimeState) startOrJoinLifecycleControlled(ctx context.Context, sessionID string, kind lifecycleKind, resumeWorkspaceID *string, requestKey *string, control *LifecycleControl, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::start_or_join_lifecycle_controlled")
}

func (r *RuntimeState) admitLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::admit_lifecycle")
}

func (r *RuntimeState) admitPreparedLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, acceptance lifecycleAcceptance, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::admit_prepared_lifecycle")
}

func (r *RuntimeState) admitLifecycleMode(ctx context.Context, sessionID string, kind lifecycleKind, start lifecycleStart, acceptance lifecycleAcceptance, mode admissionMode, work lifecycleWork) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::admit_lifecycle_mode")
}

func (r *RuntimeState) admitLifecycleLocked(lifecycleOwner *runtimeStateOwner, sessionID string, kind lifecycleKind, start lifecycleStart, options lifecycleAdmissionOptions, work lifecycleWork) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::admit_lifecycle_locked")
}

// Rust: `RuntimeState::wait_lifecycle_result`.
func runtimeStateWaitLifecycleResult(ctx context.Context, result lifecycleWatch) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::wait_lifecycle_result")
}

func (r *RuntimeState) runLifecycle(ctx context.Context, sessionID string, kind lifecycleKind, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::run_lifecycle")
}

func (r *RuntimeState) runHousekeepingPark(ctx context.Context, sessionID string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::run_housekeeping_park")
}

func (r *RuntimeState) removeCompletedLifecycle(channel lifecycleWatch) {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs RuntimeState::remove_completed_lifecycle")
}

// Names a lifecycle's hold on the upgrade gate. It reads the session, kind and
// stage from the lifecycle registry each time, so it can never disagree with it.
type lifecycleHold struct {
	state       *RuntimeState
	sessionID   string
	operationID string
	kind        lifecycleKind
}

// Rust: `Describe::describe`.
func (l *lifecycleHold) Describe() core.HoldDetail {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs LifecycleHold::describe")
}

type lifecycleAdmission struct {
	value *controller.Mutex[*core.UpgradeWork]
}

// Rust: `Drop::drop`.
func (l *lifecycleAdmission) Drop() {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs LifecycleAdmission::drop")
}

// Arrival order lives with the lifecycle registry. Dropping a cancelled
// request removes its intent and wakes its successor.
type lifecycleIntent struct {
	state     *RuntimeState
	sessionID string
	ticket    struct{}
}

// Rust: `Drop::drop`.
func (l *lifecycleIntent) Drop() {
	panic("unported: mj-daemon/src/daemon/lifecycle.rs LifecycleIntent::drop")
}
