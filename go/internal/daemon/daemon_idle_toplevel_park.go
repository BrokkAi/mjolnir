package daemon

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type idleTopLevelRetry struct {
	next      time.Time
	failures  uint32
	lastError string
}
type idleTopLevelParker struct {
	state    *RuntimeState
	park     func(context.Context, string, int64) (controller.TopLevelParkOutcome, error)
	mu       sync.Mutex
	inFlight map[string]bool
	retries  map[string]idleTopLevelRetry
	wg       sync.WaitGroup
}

func spawnIdleTopLevelParker(state *RuntimeState, ctx context.Context) *core.JoinHandle[struct{}] {
	p := &idleTopLevelParker{state: state, inFlight: map[string]bool{}, retries: map[string]idleTopLevelRetry{}}
	return core.Spawn(func() struct{} {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		defer p.wg.Wait()
		for {
			if err := p.sweep(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("idle session park sweep failed; will retry", "error", err)
			}
			select {
			case <-ctx.Done():
				return struct{}{}
			case <-ticker.C:
			}
		}
	})
}

func (p *idleTopLevelParker) sweep(ctx context.Context) error {
	minutes := withOwner(p.state, func(owner *runtimeStateOwner) uint32 { return owner.controller().Config.Advanced.IdleParkAfterMinutes })
	if minutes == 0 || core.UpgradeIsDraining() {
		return nil
	}
	minIdleMs := int64(minutes) * 60_000
	now := time.Now()
	type scan struct {
		candidates []string
		running    map[string]bool
	}
	found, err := blocking(ctx, func() (scan, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return scan{}, err
		}
		activity, err := store.LoadMaterializedActivity()
		if err != nil {
			return scan{}, err
		}
		result := scan{running: map[string]bool{}}
		for id, record := range loaded.State.Sessions.All() {
			if record.State != core.SessionStateRunning {
				continue
			}
			result.running[id] = true
			if record.Target == nil || loaded.State.Subagents.ContainsKey(id) {
				continue
			}
			owns, known := loaded.State.OwnsEnvironment(id)
			if !known || !owns {
				continue
			}
			blocked := false
			for _, child := range loaded.State.BorrowedMembers(id) {
				if r := loaded.State.Sessions.GetShared(child); r != nil && r.State.HasLiveWorker() {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			a, ok := activity[id]
			if ok && a.Execution != nil {
				if _, idle := a.Execution.(core.MaterializedExecutionStateIdle); !idle {
					continue
				}
			}
			var last int64
			for _, stamp := range []string{record.CreatedAt, record.UpdatedAt} {
				if parsed, ok := core.ParseChronoRFC3339(stamp); ok {
					last = max(last, parsed.UnixMilli())
				} else {
					blocked = true
				}
			}
			if blocked {
				continue
			}
			if a.LastActivityAtMs != nil {
				last = max(last, *a.LastActivityAtMs)
			}
			if now.UnixMilli()-last < minIdleMs {
				continue
			}
			pending, err := store.NextStartupDelivery(id)
			if err != nil {
				return scan{}, err
			}
			if pending != nil {
				continue
			}
			mail, err := store.DeliverableMailboxEventsForTargets([]string{id}, int(^uint(0)>>1))
			if err != nil {
				return scan{}, err
			}
			for _, row := range mail {
				if row.Unpark {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			result.candidates = append(result.candidates, id)
		}
		return result, nil
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	for id := range p.retries {
		if !found.running[id] && !p.inFlight[id] {
			delete(p.retries, id)
		}
	}
	for _, id := range found.candidates {
		// Four concurrent parks prevent simultaneous host-wide /proc/*/environ scans on oversubscribed hosts.
		if len(p.inFlight) >= 4 {
			break
		}
		if p.inFlight[id] || now.Before(p.retries[id].next) || core.UpgradeIsDraining() {
			continue
		}
		if withOwner(p.state, func(owner *runtimeStateOwner) bool {
			return owner.controller().Config.Advanced.IdleParkAfterMinutes == 0
		}) {
			break
		}
		p.inFlight[id] = true
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			park := p.park
			if park == nil {
				park = p.state.ParkIdleTopLevelSession
			}
			outcome, err := park(ctx, id, minIdleMs)
			p.mu.Lock()
			defer p.mu.Unlock()
			delete(p.inFlight, id)
			if ctx.Err() != nil {
				return
			}
			if err == nil && outcome.Busy == nil {
				delete(p.retries, id)
				return
			}
			retry := p.retries[id]
			retry.failures++
			delay := core.BackoffDelay(time.Minute, time.Hour, retry.failures)
			if outcome.Busy != nil && outcome.Busy.RetryAfterMs != nil {
				delay = max(delay, time.Duration(*outcome.Busy.RetryAfterMs)*time.Millisecond)
			}
			retry.next = time.Now().Add(delay)
			if err != nil {
				if retry.lastError != err.Error() {
					slog.Warn("idle session park failed; will retry", "session_id", id, "error", err)
					retry.lastError = err.Error()
				}
			} else {
				slog.Debug("idle session park deferred", "session_id", id, "reason", outcome.Busy.Reason)
				retry.lastError = ""
			}
			p.retries[id] = retry
		}()
	}
	p.mu.Unlock()
	return nil
}
