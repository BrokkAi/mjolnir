package daemon

import (
	"context"
	"log/slog"
	"runtime"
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
	state          *RuntimeState
	park           func(context.Context, string, int64) (controller.TopLevelParkOutcome, error)
	mu             sync.Mutex
	inFlight       map[string]bool
	retries        map[string]idleTopLevelRetry
	queue          []string
	queued         map[string]bool
	activeWorkers  int
	maxConcurrency int
	wg             sync.WaitGroup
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
			// Avoid churn, not a correctness invariant: borrowed children have
			// independent worker roots and subagents.sock, and durable mailbox
			// delivery wakes their parked parent when they need it.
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
	if p.queued == nil {
		p.queued = make(map[string]bool)
	}
	for _, id := range found.candidates {
		if !p.inFlight[id] && !p.queued[id] && !now.Before(p.retries[id].next) {
			p.queue = append(p.queue, id)
			p.queued[id] = true
		}
	}
	limit := p.maxConcurrency
	if limit <= 0 {
		// As in daemon_resume.go:1362-1365 (#1640), bound daemon-host fan-out
		// of concurrent ControllerLoad copies and worker-stop subprocesses.
		limit = max(runtime.NumCPU(), 1)
	}
	workers := min(len(p.queue), limit-p.activeWorkers)
	for range workers {
		p.activeWorkers++
		p.wg.Add(1)
		go p.drain(ctx)
	}
	p.mu.Unlock()
	return nil
}

func (p *idleTopLevelParker) drain(ctx context.Context) {
	defer p.wg.Done()
	for {
		minutes := withOwner(p.state, func(owner *runtimeStateOwner) uint32 { return owner.controller().Config.Advanced.IdleParkAfterMinutes })
		p.mu.Lock()
		if ctx.Err() != nil || core.UpgradeIsDraining() || minutes == 0 {
			clear(p.queued)
			p.queue = nil
		}
		if len(p.queue) == 0 {
			p.activeWorkers--
			p.mu.Unlock()
			return
		}
		id := p.queue[0]
		p.queue = p.queue[1:]
		delete(p.queued, id)
		p.inFlight[id] = true
		p.mu.Unlock()
		park := p.park
		if park == nil {
			park = p.state.ParkIdleTopLevelSession
		}
		outcome, err := park(ctx, id, int64(minutes)*60_000)
		p.mu.Lock()
		delete(p.inFlight, id)
		if ctx.Err() == nil {
			if err == nil && outcome.Busy == nil {
				delete(p.retries, id)
			} else {
				retry := p.retries[id]
				if err == nil && outcome.Busy.RetryAfterMs != nil {
					retry.failures = 0
					retry.next = time.Now().Add(time.Duration(*outcome.Busy.RetryAfterMs) * time.Millisecond)
				} else {
					retry.failures++
					retry.next = time.Now().Add(core.BackoffDelay(time.Minute, time.Hour, retry.failures))
				}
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
			}
		}
		p.mu.Unlock()
	}
}
