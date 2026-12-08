// Port of mj-daemon/src/pollers/lifecycle.rs.

package daemon

import (
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// LifecycleSuccess is how a lifecycle operation ended when it succeeded.
//
//sumtype:decl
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
	return (session.State == core.SessionStateClosing || session.State == core.SessionStateDestroying) &&
		session.Target != nil
}

func InterruptedSuspendSessionIDs(controllerArg *controller.Controller) []string {
	ids := []string{}
	for _, session := range controllerArg.State.Sessions.All() {
		if IsInterruptedClose(session) {
			ids = append(ids, session.ID)
		}
	}
	return ids
}

// Sessions whose destroy failed and stopped partway: `Error`, still holding
// their target, with the destruction failure recorded by
// `record_lifecycle_failure`. The person asked for them to be destroyed, so
// startup finishes the removal (the next `mj destroy` does the same).
func InterruptedDestroySessionIDs(controllerArg *controller.Controller) []string {
	ids := []string{}
	for _, session := range controllerArg.State.Sessions.All() {
		if session.State == core.SessionStateError &&
			session.Target != nil &&
			session.LastError != nil &&
			strings.HasPrefix(*session.LastError, core.DestructionFailurePrefix) {
			ids = append(ids, session.ID)
		}
	}
	return ids
}

// Every session whose in-flight lifecycle state has no owner, with the cause
// to record against it. `owned` names the sessions a durable move intent or
// another startup recovery has already claimed.
func UnownedInterruptedLifecycles(controllerArg *controller.Controller, owned map[string]struct{}) []struct {
	V0 string
	V1 string
} {
	unowned := []struct {
		V0 string
		V1 string
	}{}
	for _, session := range controllerArg.State.Sessions.All() {
		if _, claimed := owned[session.ID]; claimed || IsInterruptedClose(session) {
			continue
		}
		if cause, ok := controller.InterruptedLifecycleCause(session); ok {
			unowned = append(unowned, struct {
				V0 string
				V1 string
			}{session.ID, cause})
		}
	}
	return unowned
}
