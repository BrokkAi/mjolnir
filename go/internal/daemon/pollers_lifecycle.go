// Port of mj-daemon/src/pollers/lifecycle.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// LifecycleSuccess is how a lifecycle operation ended when it succeeded.
type LifecycleSuccess interface{ isLifecycleSuccess() }

type LifecycleSuccessCreated struct{}

type LifecycleSuccessResumed struct {
	ProfileID string
	TargetID  string
}

type LifecycleSuccessMoved struct{ Outcome core.MoveOutcome }

type LifecycleSuccessClosed struct{}

type LifecycleSuccessDestroyedStopped struct{}

type LifecycleSuccessForceDestroyed struct{}

func (LifecycleSuccessCreated) isLifecycleSuccess()          {}
func (LifecycleSuccessResumed) isLifecycleSuccess()          {}
func (LifecycleSuccessMoved) isLifecycleSuccess()            {}
func (LifecycleSuccessClosed) isLifecycleSuccess()           {}
func (LifecycleSuccessDestroyedStopped) isLifecycleSuccess() {}
func (LifecycleSuccessForceDestroyed) isLifecycleSuccess()   {}

type LifecycleUpdate struct {
	SessionID       string
	Result          sessionruntime.Result[LifecycleSuccess]
	DeferredCleanup bool
}

// Whether a close stopped partway and left the record mid-close with its
// target still present. Such a record cannot be closed again from the start:
// its worker is gone, so only recovery can finish it.
func IsInterruptedClose(session *core.SessionRecord) bool {
	panic("unported: mj-daemon/src/pollers/lifecycle.rs is_interrupted_close")
}

func InterruptedSuspendSessionIDs(controllerArg *controller.Controller) []string {
	panic("unported: mj-daemon/src/pollers/lifecycle.rs interrupted_suspend_session_ids")
}

// Sessions whose destroy failed and stopped partway: `Error`, still holding
// their target, with the destruction failure recorded by
// `record_lifecycle_failure`. The person asked for them to be destroyed, so
// startup finishes the removal (the next `mj destroy` does the same).
func InterruptedDestroySessionIDs(controllerArg *controller.Controller) []string {
	panic("unported: mj-daemon/src/pollers/lifecycle.rs interrupted_destroy_session_ids")
}

// Every session whose in-flight lifecycle state has no owner, with the cause
// to record against it. `owned` names the sessions a durable move intent or
// another startup recovery has already claimed.
func UnownedInterruptedLifecycles(controllerArg *controller.Controller, owned map[string]struct{}) []struct {
	V0 string
	V1 string
} {
	panic("unported: mj-daemon/src/pollers/lifecycle.rs unowned_interrupted_lifecycles")
}
