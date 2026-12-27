// Port of mj-daemon/src/daemon/notices.rs.

// Delivery of durable failure notices to whichever worker is available.

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// How long one delivery opportunity waits for a worker replacement. A notice
// that misses this window stays in the store; the next lifecycle completion
// for its session starts another opportunity.
const deliveryAttempts int = 8

const initialBackoff time.Duration = 200 * time.Millisecond

const maxBackoff time.Duration = 2 * time.Second

// Start a best-effort delivery round for one session. Safe to call any number
// of times: each session has one delivery owner, and a call while it runs
// asks it for one more round instead of starting a second one. Command IDs
// are stable, the relay deduplicates them, and deleting an already-delivered
// row succeeds.
func spawnPendingNoticeDelivery(state *RuntimeState, sessionID string) {
	startNoticeDelivery(state, sessionID, func(trigger <-chan struct{}) {
		deliverPendingNoticesWith(context.Background(), state, sessionID, deliveryAttempts, trigger)
	})
}

// noticeDeliveryRun is a session's running delivery owner.
type noticeDeliveryRun struct {
	// rerun records a trigger that arrived while a round ran: its rows may
	// postdate that round's last read, so the owner runs one more round.
	rerun bool
	// trigger wakes a round waiting between attempts, so a new trigger
	// starts its fresh round at once, as it would with no round running.
	// It is set and drained with rerun, under the same lock.
	trigger chan struct{}
}

// startNoticeDelivery makes this the one decision point for whether a round
// starts: under one lock, either no owner exists and this call becomes it,
// or the running owner is told to run once more. Only the owner removes its
// entry, so two owners for one session cannot exist. A round that fails does
// not request another; the rows wait for the next trigger.
func startNoticeDelivery(state *RuntimeState, sessionID string, round func(trigger <-chan struct{})) {
	var run *noticeDeliveryRun
	state.noticeDeliveries.With(func(runs *map[string]*noticeDeliveryRun) {
		if running, found := (*runs)[sessionID]; found {
			running.rerun = true
			select {
			case running.trigger <- struct{}{}:
			default:
			}
			return
		}
		if *runs == nil {
			*runs = map[string]*noticeDeliveryRun{}
		}
		run = &noticeDeliveryRun{trigger: make(chan struct{}, 1)}
		(*runs)[sessionID] = run
	})
	if run == nil {
		return
	}
	goLogged("pending notice delivery", func() {
		owned := true
		// A round that panics ends the owner too; a later trigger starts a
		// new one.
		defer func() {
			if owned {
				state.noticeDeliveries.With(func(runs *map[string]*noticeDeliveryRun) { delete(*runs, sessionID) })
			}
		}()
		for owned {
			round(run.trigger)
			state.noticeDeliveries.With(func(runs *map[string]*noticeDeliveryRun) {
				if run.rerun {
					run.rerun = false
					select {
					case <-run.trigger:
					default:
					}
					return
				}
				delete(*runs, sessionID)
				owned = false
			})
		}
	})
}

// Record every notice this session still owes the conversation. The session
// manager is absent while the session is stopped, suspended, or between
// workers; the attempt then leaves the rows untouched for a later round.
// A value on trigger ends the round at its next pause, for the owner to start
// a fresh one; a nil trigger never fires.
func deliverPendingNoticesWith(ctx context.Context, state *RuntimeState, sessionID string, attempts int, trigger <-chan struct{}) {
	backoff := initialBackoff
	// pause is the sleep between attempts; it ends early with the context
	// or a new trigger.
	pause := func() bool {
		select {
		case <-time.After(backoff):
			backoff = min(backoff*2, maxBackoff)
			return true
		case <-trigger:
			return false
		case <-ctx.Done():
			return false
		}
	}
	for attempt := 0; attempt < max(attempts, 1); attempt++ {
		notices, err := blocking(ctx, func() ([]store.SessionNotice, error) { return store.LoadSessionNotices(sessionID) })
		if err != nil {
			if errors.Is(err, context.Canceled) || core.IsRuntimeShuttingDown(err) || isUpgradeHandoffRefusal(err) {
				slog.Debug("could not load pending session notices", "session_id", sessionID, "error", err)
			} else {
				slog.Warn("could not load pending session notices", "session_id", sessionID, "error", err)
			}
			return
		}
		if len(notices) == 0 {
			return
		}
		// Wait for the session actor instead of giving up after a fixed
		// window: a running session can attach its worker on demand long
		// after the daemon's bootstrap flush. A suspended session has no
		// desired actor, so this returns an error and the row waits for the
		// Resume completion to start another round.
		session, err := state.sessionManager.WaitForSessionReady(ctx, sessionID)
		if err != nil {
			if attempt+1 < attempts && !pause() {
				return
			}
			continue
		}
		remaining := 0
		for _, notice := range notices {
			commandID := notice.CommandID
			if _, err := session.Submit(ctx, commandID, notice.Command()); err != nil {
				slog.Debug("session notice is waiting for its worker", "session_id", sessionID, "error", err)
				remaining++
				continue
			}
			if _, err := blocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.DeleteSessionNotice(commandID)
			}); err != nil {
				slog.Warn("notice was recorded but its store row remains", "session_id", sessionID, "error", err)
			}
		}
		if remaining == 0 {
			return
		}
		if attempt+1 < deliveryAttempts && !pause() {
			return
		}
	}
	slog.Debug("session notices remain for the next lifecycle operation", "session_id", sessionID)
}

// Resume delivery for notices left by an earlier daemon. Workers reattach
// asynchronously after startup; each session's bounded rounds cover that
// window and leave the rest to the next lifecycle completion.
func restorePendingSessionNotices(ctx context.Context, state *RuntimeState) error {
	notices, err := blocking(ctx, store.LoadAllSessionNotices)
	if err != nil {
		return err
	}
	seen := map[string]struct{}{}
	var sessions []string
	for _, notice := range notices {
		if _, duplicate := seen[notice.SessionID]; !duplicate {
			seen[notice.SessionID] = struct{}{}
			sessions = append(sessions, notice.SessionID)
		}
	}
	// Rust collects the ids in a BTreeSet, which visits them in order.
	sort.Strings(sessions)
	for _, sessionID := range sessions {
		spawnPendingNoticeDelivery(state, sessionID)
	}
	return nil
}
