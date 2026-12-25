// Port of mj-daemon/src/pollers/lifecycle.rs.

package daemon

import (
	"iter"
	"log/slog"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type LifecycleUpdate struct {
	SessionID       string
	Result          async.Result[daemonfeed.LifecycleSuccess]
	DeferredCleanup bool
}

// Whether a close stopped partway and left the record mid-close with its
// target still present. Such a record cannot be closed again from the start:
// its worker is gone, so only recovery can finish it.
func IsInterruptedClose(session *core.SessionRecord) bool {
	return (session.State == core.SessionStateClosing || session.State == core.SessionStateDestroying) &&
		session.Target != nil
}

func interruptedSuspendSessionIDs(sessions iter.Seq[*core.SessionRecord]) []string {
	ids := []string{}
	for session := range sessions {
		if IsInterruptedClose(session) {
			ids = append(ids, session.ID)
		}
	}
	return ids
}

func isInterruptedDestroy(session *core.SessionRecord) bool {
	return session.State == core.SessionStateError &&
		session.Target != nil &&
		session.FailureKind() == core.SessionFailureDestruction
}

// Filter against the same startup snapshot as the interrupted destroy loop.
// Older daemons could also leave a committed upgrade in Destroying during
// suspend or close. Only an explicit Destroy can authorize deletion here.
func (r *RuntimeState) replayableRestarts(sessions iter.Seq[*core.SessionRecord], closeKinds core.SnapshotMap[string, core.CloseKind], intents []store.SessionRestartIntent) []store.SessionRestartIntent {
	if len(intents) == 0 {
		return intents
	}
	pending := make(map[string]bool, len(intents))
	for i := range intents {
		pending[intents[i].SessionID] = intents[i].IsCommittedContainerUpgrade()
	}
	for session := range sessions {
		committed, ok := pending[session.ID]
		if !ok {
			continue
		}
		if isInterruptedDestroy(session) {
			delete(pending, session.ID)
		} else if kind, _ := closeKinds.Get(session.ID); session.State == core.SessionStateDestroying && committed && kind == core.CloseKindClose {
			delete(pending, session.ID)
			slog.Warn("Cleanup interrupted with a retained container upgrade", "session_id", session.ID)
			r.pushPublicNoticef(session.ID, "Session %s stopped during cleanup with an unfinished container upgrade. Its upgrade record was kept. Use Destroy only if you intend to discard this session.", session.ID)
		}
	}
	return slices.DeleteFunc(intents, func(intent store.SessionRestartIntent) bool {
		_, replay := pending[intent.SessionID]
		return !replay
	})
}

// Sessions whose destroy failed and stopped partway: `Error`, still holding
// their target, with the destruction failure recorded by
// `record_lifecycle_failure`. The person asked for them to be destroyed, so
// startup finishes the removal (the next `mj destroy` does the same).
func interruptedDestroySessionIDs(sessions iter.Seq[*core.SessionRecord]) []string {
	ids := []string{}
	for session := range sessions {
		if isInterruptedDestroy(session) {
			ids = append(ids, session.ID)
		}
	}
	return ids
}

// Every session whose in-flight lifecycle state has no owner, with the cause
// to record against it. `owned` names the sessions a durable move intent or
// another startup recovery has already claimed.
func unownedInterruptedLifecycles(sessions iter.Seq[*core.SessionRecord], owned map[string]struct{}) []struct {
	V0 string
	V1 string
} {
	unowned := []struct {
		V0 string
		V1 string
	}{}
	for session := range sessions {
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
