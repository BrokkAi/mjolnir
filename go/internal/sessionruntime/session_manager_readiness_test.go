// Tests of mj-session-runtime/src/session_manager/readiness.rs (its
// `#[cfg(test)]` module).

package sessionruntime

import (
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func watchSnapshot(ready bool) *core.RelayOperationalState {
	snapshot := core.NewRelaySnapshot("session")
	state := snapshot.OperationalState()
	state.NativeSessionID = nil
	if ready {
		id := "native-session"
		state.NativeSessionID = &id
	}
	return &state
}

// Hard-won: 0353d626b review: stalled old workers cannot pass idle upgrade admission.
func TestOnlyLegacyWorkersUseTheActorStartupClock(t *testing.T) {
	var legacy, current HarnessStartupWatch
	protocol := core.RelayWorkerStartupDeadlineProtocol
	start := time.Now()
	state := watchSnapshot(false)
	if cause, due := legacy.ObserveWorker(start, protocol-1, state); due {
		t.Fatalf("legacy watch failed at once: %s", cause)
	}
	if cause, due := current.ObserveWorker(start, protocol, state); due {
		t.Fatalf("current watch failed at once: %s", cause)
	}
	expired := start.Add(HarnessReadinessTimeout)
	cause, due := legacy.ObserveWorker(expired, protocol-1, state)
	if !due || !strings.Contains(cause, "resume the session") {
		t.Fatalf("legacy cause = %q, %v", cause, due)
	}
	if cause, due := current.ObserveWorker(expired, protocol, state); due {
		t.Fatalf("current watch used the actor clock: %s", cause)
	}
	state.HarnessPreparation = core.HarnessPreparationFailed{
		Step:  "session-open",
		Error: "worker deadline expired; resume the session",
		AtMs:  1,
	}
	cause, due = current.ObserveWorker(expired, protocol, state)
	if !due || !strings.Contains(cause, "worker deadline expired") {
		t.Fatalf("current cause = %q, %v", cause, due)
	}
}

// Hard-won: b2b519c3f review: a rejected timeout write consumed the wait permanently.
func TestAnUnreadyHarnessRetriesRejectedWritesUntilApplied(t *testing.T) {
	var watch HarnessStartupWatch
	start := time.Now()
	state := watchSnapshot(false)
	if _, due := watch.observe(start, state); due {
		t.Fatal("the wait expired at once")
	}
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout-time.Second), state); due {
		t.Fatal("the wait expired early")
	}
	timeout, due := watch.observe(start.Add(HarnessReadinessTimeout), state)
	if !due {
		t.Fatal("the wait did not expire")
	}
	if timeout != HarnessReadinessTimeout {
		t.Fatalf("timeout = %v", timeout)
	}
	// A rejected write or store error leaves the wait eligible, but only
	// a later successful sync calls observe again.
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout+time.Second), state); !due {
		t.Fatal("a rejected write consumed the wait")
	}
	watch.Applied()
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout*2), state); due {
		t.Fatal("an applied wait expired again")
	}
}

// Hard-won: 07d2 handoff: a recent unrelated record write armed the readiness timer and a fresh daemon failed a live session
func TestRecordWritesCannotArmAnActorThatHasNotHeardFromItsWorker(t *testing.T) {
	var watch HarnessStartupWatch
	start := time.Now()
	// Even a record just written by a failed Move is no input to this
	// owner: only a successful worker exchange can arm the deadline.
	if _, due := watch.observe(start, nil); due {
		t.Fatal("an actor with no worker contact expired")
	}
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout*2), nil); due {
		t.Fatal("an actor with no worker contact expired")
	}
	heard := start.Add(HarnessReadinessTimeout * 3)
	state := watchSnapshot(false)
	if _, due := watch.observe(heard, state); due {
		t.Fatal("the wait expired at once")
	}
	if _, due := watch.observe(heard.Add(HarnessReadinessTimeout-time.Second), state); due {
		t.Fatal("the wait expired early")
	}
	if _, due := watch.observe(heard.Add(HarnessReadinessTimeout), state); !due {
		t.Fatal("the wait did not expire")
	}
}

func TestAReadyHarnessOrPreparationClearsTheWait(t *testing.T) {
	var watch HarnessStartupWatch
	start := time.Now()
	unready := watchSnapshot(false)
	if _, due := watch.observe(start, unready); due {
		t.Fatal("the wait expired at once")
	}
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout), watchSnapshot(true)); due {
		t.Fatal("a ready harness expired")
	}
	preparing := watchSnapshot(false)
	preparing.HarnessPreparation = core.HarnessPreparationPreparing{Step: "Downloading", SinceMs: 0}
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout*2), preparing); due {
		t.Fatal("a preparing harness expired")
	}
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout*3), unready); due {
		t.Fatal("the cleared wait expired")
	}
}

// Hard-won: 25b8a2fd3 review: the pre-harness wait consumed the harness startup allowance.
func TestAHarnessStartGetsAFreshDeadlineOnce(t *testing.T) {
	var watch HarnessStartupWatch
	start := time.Now()
	if _, due := watch.observe(start, watchSnapshot(false)); due {
		t.Fatal("the wait expired at once")
	}
	started := watchSnapshot(false)
	started.HarnessPreparation = core.HarnessPreparationStarted{}
	harnessStart := start.Add(HarnessReadinessTimeout - time.Second)
	if _, due := watch.observe(harnessStart, started); due {
		t.Fatal("the started harness expired at once")
	}
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout), started); due {
		t.Fatal("the started harness spent the earlier wait")
	}
	if _, due := watch.observe(harnessStart.Add(HarnessReadinessTimeout-time.Second), started); due {
		t.Fatal("the started harness expired early")
	}
	waited, due := watch.observe(harnessStart.Add(HarnessReadinessTimeout), started)
	if !due || waited != HarnessReadinessTimeout {
		t.Fatalf("waited = %v, %v", waited, due)
	}
}

// Hard-won: 25b8a2fd3 review: display status retained connected=true after relay contact failed.
func TestContactLossAndInFlightSyncCannotFailALiveHarness(t *testing.T) {
	var watch HarnessStartupWatch
	start := time.Now()
	if _, due := watch.observe(start, watchSnapshot(false)); due {
		t.Fatal("the wait expired at once")
	}
	// An in-flight exchange makes no clock decision. If it fails, the
	// actor clears the wait immediately, even while display says connected.
	if _, due := watch.observe(start.Add(HarnessReadinessTimeout*2), nil); due {
		t.Fatal("an in-flight exchange made a clock decision")
	}
	reconnected := start.Add(HarnessReadinessTimeout * 3)
	if _, due := watch.observe(reconnected, watchSnapshot(false)); due {
		t.Fatal("the wait expired at once")
	}
	if _, due := watch.observe(reconnected.Add(HarnessReadinessTimeout-time.Second), watchSnapshot(false)); due {
		t.Fatal("the wait expired early")
	}
	if _, due := watch.observe(reconnected.Add(HarnessReadinessTimeout), watchSnapshot(true)); due {
		t.Fatal("a ready harness expired")
	}
}
