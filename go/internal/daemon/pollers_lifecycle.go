// Port of mj-daemon/src/pollers/lifecycle.rs.

package daemon

import (
	"context"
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

// upgradeTeardownBegun reports whether a teardown began under the container
// upgrade that intent records, so the upgrade must not run again and only
// Destroy can go on. BeginSessionDestroy retires the owned environment in the
// same transaction; a missing or unowned environment counts as begun. Startup
// recovery and a person's retry both decide with this.
func upgradeTeardownBegun(session *core.SessionRecord, closeKind core.CloseKind, intent *store.SessionRestartIntent) (bool, error) {
	closing := session.State == core.SessionStateDestroying && intent.IsCommittedContainerUpgrade() && closeKind == core.CloseKindClose
	if session.State != core.SessionStateError && !closing {
		return false, nil
	}
	env, err := store.SessionEnvironment(session.ID)
	if err != nil {
		return false, err
	}
	return env == nil || env.OwnerSessionID != session.ID || env.Phase != store.EnvironmentPhaseActive, nil
}

// Decide both recovery lists before replay can remove an upgrade intent.
// Older daemons could stamp a refused Destroy as failed. With an upgrade,
// that stamp never authorizes automatic deletion.
func (r *RuntimeState) partitionRestarts(ctx context.Context, sessions iter.Seq[*core.SessionRecord], closeKinds core.SnapshotMap[string, core.CloseKind], intents []store.SessionRestartIntent) (replay []store.SessionRestartIntent, destroys []string, err error) {
	upgrades := make(map[string]*store.SessionRestartIntent)
	for i := range intents {
		if intents[i].ContainerUpgrade != nil {
			upgrades[intents[i].SessionID] = &intents[i]
		}
	}
	held := make(map[string]bool)
	settled := false
	for session := range sessions {
		intent := upgrades[session.ID]
		if intent == nil {
			if isInterruptedDestroy(session) {
				destroys = append(destroys, session.ID)
			}
			continue
		}
		kind, _ := closeKinds.Get(session.ID)
		begun, err := upgradeTeardownBegun(session, kind, intent)
		if err != nil {
			return nil, nil, err
		}
		if !begun {
			continue
		}
		held[session.ID] = true
		slog.Warn("Cleanup interrupted with a retained container upgrade", "session_id", session.ID)
		words := l10n.Msg("Session %s stopped during cleanup with an unfinished container upgrade. Its upgrade record was kept. Use Destroy only if you intend to discard this session.", session.ID)
		if session.State == core.SessionStateDestroying {
			// No lifecycle will finish the teardown while this upgrade is held.
			record := *session
			record.State = core.SessionStateError
			record.SetLastFailureWords("", words)
			record.UpdatedAt = core.FormatChronoRFC3339(time.Now())
			if _, err := blocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.SaveLifecycleSession(&record)
			}); err != nil {
				return nil, nil, err
			}
			settled = true
		}
		r.pushSurfaceNoticeWords(session.ID, words, &words)
	}
	if settled {
		if err := r.ReloadController(ctx); err != nil {
			return nil, nil, err
		}
		r.publishRevision()
	}
	replay = slices.DeleteFunc(intents, func(intent store.SessionRestartIntent) bool { return held[intent.SessionID] })
	return replay, destroys, nil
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
