// Port of mj-daemon/src/daemon/auto_afk.rs.

package daemon

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The config coordinator owns the clock as well as every presence transition.
// A timer wake is only a hint: expiry must acquire this owner and recheck.
type inactivity struct {
	minutes      uint32
	lastActivity *time.Time
}

// Rust: `Inactivity::new`.
func newInactivity(minutes uint32) inactivity {
	clock := inactivity{minutes: minutes, lastActivity: nil}
	clock.reset()
	return clock
}

func (i *inactivity) reset() {
	if i.minutes > 0 {
		now := time.Now()
		i.lastActivity = &now
	} else {
		i.lastActivity = nil
	}
}

// inactivityWindow is `Duration::from_secs(u64::from(minutes) * 60)`. Go's
// Duration counts nanoseconds in an int64 (about 292 years), so the largest
// settings saturate at its maximum, far beyond the day the timer waits at a
// time.
func inactivityWindow(minutes uint32) time.Duration {
	seconds := uint64(minutes) * 60
	if seconds > uint64(math.MaxInt64/int64(time.Second)) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds) * time.Second
}

func (i *inactivity) remaining() (time.Duration, bool) {
	if i.lastActivity == nil {
		return 0, false
	}
	window := inactivityWindow(i.minutes)
	elapsed := time.Since(*i.lastActivity)
	if elapsed >= window {
		return 0, true
	}
	return window - elapsed, true
}

func (r *RuntimeState) configureInactivity(clock *inactivity, minutes uint32) {
	if clock.minutes != minutes {
		clock.minutes = minutes
		clock.reset()
		r.inactivityChanged.NotifyOne()
	}
}

func (r *RuntimeState) RecordOperatorActivity(ctx context.Context) {
	clock := r.configMutation.Lock()
	clock.reset()
	r.configMutation.Unlock()
	r.inactivityChanged.NotifyOne()
}

func (r *RuntimeState) expireInactivity(ctx context.Context, cancellation context.Context) error {
	clock, locked := lockUnlessDone(cancellation, &r.configMutation)
	if !locked {
		return nil
	}
	held := true
	defer func() {
		if held {
			r.configMutation.Unlock()
		}
	}()
	if remaining, scheduled := clock.remaining(); !scheduled || remaining != 0 {
		return nil
	}
	// No retry spin when already away or when handoff has begun.
	clock.lastActivity = nil
	away := withOwner(r, func(owner *runtimeStateOwner) bool { return owner.controller().State.OperatorPresence.Away })
	if away {
		return nil
	}
	work, err := core.UpgradeActivityUnlessDraining("automatic operator away")
	if err != nil {
		return nil
	}
	defer work.Release()
	ids, err := r.persistOperatorAway(ctx, true)
	if err != nil {
		// Report storage failures and retry after a full interval.
		clock.reset()
		return err
	}
	r.configMutation.Unlock()
	held = false
	r.deliverOperatorAway(ctx, ids)
	return nil
}

// longestInactivityWait bounds Instant arithmetic on platforms with a shorter
// clock horizon, as Rust's timer does.
const longestInactivityWait = 24 * time.Hour

func spawn(state *RuntimeState, cancellation context.Context) *core.JoinHandle[async.Result[struct{}]] {
	return core.Spawn(func() async.Result[struct{}] {
		for {
			// NotifyOne leaves a permit when nobody waits, so activity between
			// reading the clock and waiting for it cannot lose a wake.
			clock, locked := lockUnlessDone(cancellation, &state.configMutation)
			if !locked {
				return async.Result[struct{}]{}
			}
			remaining, scheduled := clock.remaining()
			state.configMutation.Unlock()
			wake, stopWaiting := context.WithCancel(cancellation)
			changed := make(chan error, 1)
			// The waiter is joined on every path below, so it never outlives
			// this iteration.
			go func() { changed <- state.inactivityChanged.Notified(wake) }()
			var timer <-chan time.Time
			var wait *time.Timer
			if scheduled {
				wait = time.NewTimer(min(remaining, longestInactivityWait))
				timer = wait.C
			}
			expired, notified := false, false
			select {
			case <-cancellation.Done():
			case <-changed: //nolint:errcheck // fails only when wake ends; cancellation is checked below
				notified = true
			case <-timer:
				expired = true
			}
			if wait != nil {
				wait.Stop()
			}
			stopWaiting()
			if !notified {
				// A notification that raced the stop was delivered to this
				// waiter; the loop reads the clock again either way.
				<-changed //nolint:errcheck // joins the stopped waiter
			}
			if cancellation.Err() != nil {
				return async.Result[struct{}]{}
			}
			if expired {
				// Cancellation while waiting for the owner must not delay handoff.
				// Once admitted, the bounded durable transition completes normally.
				if err := state.expireInactivity(context.WithoutCancel(cancellation), cancellation); err != nil {
					slog.Warn("automatic AFK transition failed", "error", errorChainText(err))
				}
			}
		}
	})
}
