package daemon

import (
	"context"
	"sync"
	"time"
)

// ec2ReplacementWakes serializes replacement work for each operation. A wake
// during a run is retained and delivered after that run exits.
type ec2ReplacementWakes struct {
	mu         sync.Mutex
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	closed     bool
	operations map[string]*ec2ReplacementWake
	run        func(context.Context, string, bool)
	debounce   time.Duration
}

type ec2ReplacementWake struct {
	monitor         chan struct{}
	running         bool
	pending         bool
	hint            bool
	timer           *time.Timer
	generation      uint64
	retryTimer      *time.Timer
	retryGeneration uint64
}

func newEc2ReplacementWakes(ctx context.Context, debounce time.Duration, run func(context.Context, string, bool)) *ec2ReplacementWakes {
	ctx, cancel := context.WithCancel(ctx)
	return &ec2ReplacementWakes{ctx: ctx, cancel: cancel, operations: make(map[string]*ec2ReplacementWake), run: run, debounce: debounce}
}

func (w *ec2ReplacementWakes) operationLocked(operation string) *ec2ReplacementWake {
	t := w.operations[operation]
	if t == nil {
		t = &ec2ReplacementWake{}
		w.operations[operation] = t
	}
	return t
}

// The operation's runner owns at most one termination monitor. Wakes also stay
// pending for the runner so cancellation of a probe cannot consume a wake.
func (w *ec2ReplacementWakes) monitorWakes(operation string) (<-chan struct{}, func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.operationLocked(operation)
	t.monitor = make(chan struct{}, 1)
	if t.pending {
		t.signalMonitor()
	}
	return t.monitor, func() { w.mu.Lock(); defer w.mu.Unlock(); t.monitor = nil }
}
func (t *ec2ReplacementWake) signalMonitor() {
	select {
	case t.monitor <- struct{}{}:
	default:
	}
}

func (w *ec2ReplacementWakes) unreachable(operation string) {
	w.schedule(operation, w.debounce)
}

// schedule arranges a single delayed recheck. A reconnect cancels it.
func (w *ec2ReplacementWakes) schedule(operation string, delay time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.ctx.Err() != nil {
		return
	}
	t := w.operationLocked(operation)
	t.signalMonitor()
	// Repeated unreachable notifications do not extend the debounce.
	if t.timer != nil {
		return
	}
	t.generation++
	generation := t.generation
	t.timer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.closed || w.ctx.Err() != nil || t.generation != generation {
			return
		}
		t.timer = nil
		w.wakeLocked(operation, t, false)
	})
}

func (w *ec2ReplacementWakes) clearRetryLocked(t *ec2ReplacementWake) {
	t.retryGeneration++
	if t.retryTimer != nil {
		t.retryTimer.Stop()
		t.retryTimer = nil
	}
}
func (w *ec2ReplacementWakes) clearRetry(operation string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t := w.operations[operation]; t != nil {
		w.clearRetryLocked(t)
	}
}
func (w *ec2ReplacementWakes) scheduleRetry(operation string, delay time.Duration, hint bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.ctx.Err() != nil {
		return
	}
	t := w.operationLocked(operation)
	if t.pending {
		t.hint = t.hint || hint
		return
	}
	w.clearRetryLocked(t)
	generation := t.retryGeneration
	t.retryTimer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.closed || w.ctx.Err() != nil || t.retryGeneration != generation {
			return
		}
		t.retryTimer = nil
		w.wakeLocked(operation, t, hint)
	})
}

func (w *ec2ReplacementWakes) reconnected(operation string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t := w.operations[operation]; t != nil {
		t.generation++
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
	}
}

func (w *ec2ReplacementWakes) wake(operation string, hint bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.ctx.Err() != nil {
		return
	}
	t := w.operationLocked(operation)
	if hint && t.timer != nil {
		t.generation++
		t.timer.Stop()
		t.timer = nil
	}
	w.wakeLocked(operation, t, hint)
}

func (w *ec2ReplacementWakes) wakeLocked(operation string, t *ec2ReplacementWake, hint bool) {
	w.clearRetryLocked(t)
	t.signalMonitor()
	t.pending = true
	t.hint = t.hint || hint
	if t.running {
		return
	}
	t.running = true
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		for {
			w.mu.Lock()
			if w.closed || w.ctx.Err() != nil || !t.pending {
				t.running = false
				w.mu.Unlock()
				return
			}
			hint := t.hint
			t.pending, t.hint = false, false
			w.mu.Unlock()
			w.run(w.ctx, operation, hint)
		}
	}()
}

func (w *ec2ReplacementWakes) stop() {
	w.mu.Lock()
	w.closed = true
	w.cancel()
	for _, t := range w.operations {
		w.clearRetryLocked(t)
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
	}
	w.mu.Unlock()
	w.wg.Wait()
}
