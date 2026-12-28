// Port of mj-daemon/src/pollers/lifecycle.rs.

package daemon

import (
	"errors"
	"iter"
	"log/slog"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

func recoverySnapshot() (*store.CommittedState, error) {
	committed, err := store.WriterCommittedState()
	if err == nil && committed == nil {
		return nil, errors.New("startup recovery requires a database writer")
	}
	return committed, err
}

// A crash after BeginSessionDestroy leaves the same in-flight state as a
// Suspend. Settle it before freezing the startup records. Neither a checkpoint
// nor an older Move, Restart or Create authorizes replay over this decision.
func prepareFailedDestroys() (map[string]struct{}, error) {
	committed, err := recoverySnapshot()
	if err != nil {
		return nil, err
	}
	skipReplay := map[string]struct{}{}
	for id, hold := range committed.RecoveryHolds.All() {
		if !hold.DestroyOnly() {
			continue
		}
		skipReplay[id] = struct{}{}
		session := committed.State.Sessions.GetShared(id)
		if session == nil || session.State != core.SessionStateDestroying {
			continue
		}
		record := *session
		record.State = core.SessionStateError
		if record.LastError == nil {
			if *hold == core.RecoveryHoldHeldUpgrade {
				record.SetLastFailureWords("", retainedUpgradeNotice(id))
			} else {
				refusal, _ := hold.Refusal(id, nil)
				record.SetLastFailureWords("", refusal.Words())
			}
		}
		record.UpdatedAt = core.FormatChronoRFC3339(time.Now())
		if err := store.SaveLifecycleSession(&record); err != nil {
			return nil, err
		}
	}
	return skipReplay, nil
}

func retainedUpgradeNotice(id string) l10n.Message {
	return l10n.Msg("Session %s stopped during cleanup with an unfinished container upgrade. Its upgrade record was kept. Use Destroy only if you intend to discard this session.", id)
}

// Decide both recovery lists before replay can remove an upgrade intent.
// Older daemons could stamp a refused Destroy as failed. With an upgrade,
// that stamp never authorizes automatic deletion.
func (r *RuntimeState) partitionRestarts(sessions iter.Seq[*core.SessionRecord], intents []store.SessionRestartIntent, skipReplay map[string]struct{}) (replay []store.SessionRestartIntent, destroys []string) {
	upgrades := make(map[string]bool)
	for i := range intents {
		if intents[i].ContainerUpgrade != nil {
			upgrades[intents[i].SessionID] = true
		}
	}
	for session := range sessions {
		_, skip := skipReplay[session.ID]
		if upgrades[session.ID] {
			if skip {
				slog.Warn("Cleanup interrupted with a retained container upgrade", "session_id", session.ID)
				words := retainedUpgradeNotice(session.ID)
				r.pushSurfaceNoticeWords(session.ID, words, &words)
			}
		} else if !skip && isInterruptedDestroy(session) {
			destroys = append(destroys, session.ID)
		}
	}
	replay = slices.DeleteFunc(intents, func(intent store.SessionRestartIntent) bool {
		_, skip := skipReplay[intent.SessionID]
		return skip
	})
	return replay, destroys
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
