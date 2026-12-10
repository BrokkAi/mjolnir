package reviewhost

import (
	"sync/atomic"
	"testing"
)

// Hard-won: 8e9cf2c87: the host's startup recovery and stop were signalled as
// `changed`, which the daemon publishes as a runtime revision, so an idle
// runtime feed moved its cursor once after every start with nothing projected.
func TestStartupRecoveryAndStopSettleTheHostWithoutChangingAView(t *testing.T) {
	session := testSessionID("settled")
	manager := newFakeManager(t, session)
	var changed atomic.Int32
	settled := make(chan struct{}, 8)
	host := SpawnInNotifying(manager.control, pushConfig(), newFakeEnvironment(),
		func() { changed.Add(1) }, func() { settled <- struct{}{} })
	ctx := testContext(t)
	waitSettled := func(after string) {
		t.Helper()
		select {
		case <-settled:
		case <-ctx.Done():
			t.Fatalf("the host did not settle after %s", after)
		}
	}
	waitSettled("its startup recovery")
	groupDShutdown(t, host)
	waitSettled("it stopped")
	if got := changed.Load(); got != 0 {
		t.Fatalf("changed was called %d times, but no view changed", got)
	}
}
