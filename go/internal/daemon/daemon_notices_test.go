package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A burst of notices for one session while its worker is slow submits each
// notice once, picks up the notice queued during the round, and does not hold
// up another session's notices.
func TestABurstOfNoticesHasOneDeliveryRoundPerSession(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1", "session-2")
	state := testRuntimeStateWithManager(t, manager)
	for _, id := range []string{"session-1", "session-2"} {
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		if err := store.SaveSession(&session); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}
	enqueue := func(sessionID, text string) string {
		t.Helper()
		notice, err := store.EnqueueSessionNotice(sessionID, text)
		if err != nil {
			t.Fatal(err)
		}
		return notice.CommandID
	}
	var want []string
	const burst = 4
	for i := range burst {
		want = append(want, enqueue("session-1", string(rune('a'+i))))
	}
	for range burst {
		spawnPendingNoticeDelivery(state, "session-1")
	}

	// The worker does not answer the first notice yet. Nothing else of this
	// session may reach it meanwhile: a second round would submit the same
	// rows again.
	held := startupTestRecvSubmit(t, manager, 10*time.Second, "the first notice")
	if held.SessionID != "session-1" || held.CommandID != want[0] {
		t.Fatalf("submitted %s %s, want session-1 %s", held.SessionID, held.CommandID, want[0])
	}
	var overlapping []string
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		request, ok := manager.requests.Recv(ctx)
		cancel()
		if !ok {
			break
		}
		submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit)
		if !isSubmit {
			t.Fatalf("expected a submitted command, got %T", request)
		}
		overlapping = append(overlapping, submit.CommandID)
	}
	if len(overlapping) != 0 {
		t.Fatalf("%d submissions arrived while the first was unanswered, want none: %q", len(overlapping), overlapping)
	}

	// Another session delivers while session-1 waits.
	other := enqueue("session-2", "other")
	spawnPendingNoticeDelivery(state, "session-2")
	submit := startupTestRecvSubmit(t, manager, 10*time.Second, "the other session's notice")
	if submit.SessionID != "session-2" || submit.CommandID != other {
		t.Fatalf("submitted %s %s, want session-2 %s", submit.SessionID, submit.CommandID, other)
	}
	startupTestAccept(submit.Reply, 1)

	// A notice queued during the round, after it read its rows, is delivered
	// by the owner's next round.
	want = append(want, enqueue("session-1", "late"))
	spawnPendingNoticeDelivery(state, "session-1")
	startupTestAccept(held.Reply, 1)
	submitted := map[string]int{want[0]: 1}
	for ordinal := uint64(2); len(submitted) < len(want); ordinal++ {
		submit := startupTestRecvSubmit(t, manager, 10*time.Second, "the remaining notices")
		if submit.SessionID != "session-1" {
			t.Fatalf("submitted %s for %s", submit.CommandID, submit.SessionID)
		}
		submitted[submit.CommandID]++
		startupTestAccept(submit.Reply, ordinal)
	}
	startupTestWaitUntil(t, 10*time.Second, "every notice row to be deleted", func() bool {
		notices, err := store.LoadSessionNotices("session-1")
		return err == nil && len(notices) == 0
	})
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("a notice was submitted again after every row was delivered")
	}
	for _, commandID := range want {
		if submitted[commandID] != 1 {
			t.Fatalf("submissions per notice = %v, want each of %q once", submitted, want)
		}
	}
}

// The delivery owner runs one round at a time, wakes a round's pause and runs
// one more round for triggers that arrived meanwhile, ends when a round ends
// without one (also when the round failed), and ends when a round panics, so
// a later trigger starts a new owner.
func TestANoticeDeliveryOwnerRunsOneRoundAtATimeAndEndsOnEveryExit(t *testing.T) {
	state := &RuntimeState{}
	var running, rounds, mostAtOnce atomic.Int32
	release := make(chan struct{})
	var woken, staleWake atomic.Bool
	round := func(trigger <-chan struct{}) {
		now := running.Add(1)
		defer running.Add(-1)
		if now > mostAtOnce.Load() {
			mostAtOnce.Store(now)
		}
		pending := false
		if rounds.Add(1) == 1 {
			<-release
			select {
			case <-trigger:
				pending = true
			default:
			}
			woken.Store(pending)
			return
		}
		select {
		case <-trigger:
			staleWake.Store(true)
		default:
		}
	}
	owned := func(sessionID string) bool {
		var found bool
		state.noticeDeliveries.With(func(runs *map[string]*noticeDeliveryRun) { _, found = (*runs)[sessionID] })
		return found
	}
	waitEnded := func(sessionID string) {
		t.Helper()
		startupTestWaitUntil(t, 5*time.Second, "the owner of "+sessionID+" to end", func() bool { return !owned(sessionID) })
	}

	startNoticeDelivery(state, "session-1", round)
	startupTestWaitUntil(t, 5*time.Second, "the first round to start", func() bool { return rounds.Load() == 1 })
	for range 5 {
		startNoticeDelivery(state, "session-1", round)
	}
	// Another session has its own owner while session-1's round blocks.
	otherRan := make(chan struct{})
	startNoticeDelivery(state, "session-2", func(<-chan struct{}) { close(otherRan) })
	select {
	case <-otherRan:
	case <-time.After(5 * time.Second):
		t.Fatal("session-2 waited for session-1's round")
	}
	close(release)
	waitEnded("session-1")
	if got := rounds.Load(); got != 2 {
		t.Fatalf("ran %d rounds, want the first and one more for the triggers it coalesced", got)
	}
	if got := mostAtOnce.Load(); got != 1 {
		t.Fatalf("%d rounds ran at once", got)
	}
	if !woken.Load() {
		t.Fatal("the triggers did not wake the running round")
	}
	if staleWake.Load() {
		t.Fatal("the round run for the triggers was woken by them too")
	}

	// A round that ends, as one that failed does, starts no other by itself.
	startNoticeDelivery(state, "session-1", round)
	waitEnded("session-1")
	if got := rounds.Load(); got != 3 {
		t.Fatalf("ran %d rounds, want 3", got)
	}

	// A round that panics ends its owner; the next trigger runs.
	startNoticeDelivery(state, "session-1", func(<-chan struct{}) { panic("delivery round panicked") })
	waitEnded("session-1")
	startNoticeDelivery(state, "session-1", round)
	waitEnded("session-1")
	if got := rounds.Load(); got != 4 {
		t.Fatalf("ran %d rounds after the panic, want 4", got)
	}
}
