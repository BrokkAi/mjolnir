// A Go-only owner: Rust joins the runtime's tasks when it drops the runtime,
// and Go has no runtime to drop.

package worker

import (
	"context"
	"sync"
)

// runDaemonTeardownTestHook, when set by a test, runs while a worker run tears
// down, after the goroutines that write to its relay cell are joined and
// before the cell is closed. It stands for a guard that is dropped while the
// worker exits and queues a detached write.
var runDaemonTeardownTestHook func(*RelayCell)

// cellWriters owns the goroutines of a worker run that write to its relay
// cell and that nothing else joins. join cancels their context and waits for
// them, so the cell can be closed without a write left to meet it.
type cellWriters struct {
	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

func newCellWriters() *cellWriters {
	ctx, cancel := context.WithCancel(context.Background())
	return &cellWriters{ctx: ctx, cancel: cancel}
}

// run starts body on its own goroutine, owned until join.
func (w *cellWriters) run(body func(ctx context.Context)) {
	w.group.Go(func() { body(w.ctx) })
}

// join cancels the writers' context and waits for every one of them.
func (w *cellWriters) join() {
	w.cancel()
	w.group.Wait()
}
