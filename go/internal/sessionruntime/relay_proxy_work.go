// The one record of whether this process still has a relay proxy running, or
// a task that can start one. It has no Rust counterpart.
//
// A proxy's processes work in the worker root the proxy was started for, and
// dropping a relay client only begins to stop them: a reaper gives the proxy
// a grace period and then kills its process group in the background. A test
// that removes such a root must first know that nothing can write into it
// any more; Rust's tests do not need to, because `tempfile` ignores a root
// it could not remove and Go's `t.TempDir()` fails the test.

package sessionruntime

import (
	"context"
	"sync"
)

// relayProxyWork counts the relay proxies whose processes have not all
// ended, the reapers still stopping a dropped proxy, and the tasks that start
// relay proxies in the background.
var relayProxyWork = &openWork{}

type openWork struct {
	mu   sync.Mutex
	open int
	// idle is closed when open returns to zero; nil while it is zero.
	idle chan struct{}
}

// begin records one more piece of work; the returned function, called once,
// records its end.
func (w *openWork) begin() (end func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open == 0 {
		w.idle = make(chan struct{})
	}
	w.open++
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.open--
		if w.open == 0 {
			close(w.idle)
			w.idle = nil
		}
	}
}

// wait returns once no work is open.
func (w *openWork) wait(ctx context.Context) error {
	w.mu.Lock()
	idle := w.idle
	w.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RelayProxiesEndedForTest returns once every relay proxy this process
// started has ended, with every process it started, every reaper of a
// dropped proxy has finished, and no sub-agent queue observer is left to
// start another. The caller has already dropped or detached its connections
// and stopped its actors; this waits for the background work that follows.
//
// A proxy has ended when its stderr has: every process of the proxy holds
// that pipe, so it reaches its end only when the last of them is gone.
func RelayProxiesEndedForTest(ctx context.Context) error {
	return relayProxyWork.wait(ctx)
}
