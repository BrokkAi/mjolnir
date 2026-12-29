// Port of the tests in mj-core/src/recovery_gate.rs.

package core

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestCloseHoldsUsePerOperationTokensAndPreserveDominantKind(t *testing.T) {
	gate := NewRecoveryGate()
	expect := func(want *CloseKind) {
		t.Helper()
		got, ok := gate.CloseKind("child")
		if want == nil {
			if ok {
				t.Fatalf("close kind = %q, want none", got)
			}
		} else if !ok || got != *want {
			t.Fatalf("close kind = %q, %v, want %q", got, ok, *want)
		}
	}
	kind := func(value CloseKind) *CloseKind { return &value }
	expect(nil)
	restart := gate.AcquireCloseKind("child", CloseKindRestart)
	expect(kind(CloseKindRestart))
	suspend := gate.AcquireCloseKind("child", CloseKindSuspend)
	expect(kind(CloseKindSuspend))
	closing := gate.AcquireCloseKind("child", CloseKindClose)
	preemptingClose := gate.AcquireCloseKind("child", CloseKindClose)
	suspend.Release()
	closing.Release()
	expect(kind(CloseKindClose))
	if got := gate.CloseSnapshot()["child"]; got != CloseKindClose {
		t.Fatalf("snapshot = %q", got)
	}
	preemptingClose.Release()
	expect(kind(CloseKindRestart))
	restart.Release()
	expect(nil)
	if len(gate.CloseSnapshot()) != 0 {
		t.Fatalf("snapshot = %v", gate.CloseSnapshot())
	}
}

func recoveryStart(t *testing.T, gate *RecoveryGate, sessionID string, kind BackgroundWork) *RecoveryAttempt {
	t.Helper()
	attempt, refusal := gate.TryStart(sessionID, kind)
	if refusal != nil {
		t.Fatalf("start %s %s: refused by %q", sessionID, kind.Label(), refusal.Holders)
	}
	return attempt
}

func recoveryRefused(t *testing.T, gate *RecoveryGate, sessionID string, kind BackgroundWork) *RecoveryRefusal {
	t.Helper()
	attempt, refusal := gate.TryStart(sessionID, kind)
	if refusal == nil {
		attempt.Release()
		t.Fatalf("start %s %s was admitted", sessionID, kind.Label())
	}
	return refusal
}

func TestLifecycleReservationPreemptsBackgroundWorkBeforeReleasingAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRecoveryGate()
		started := make(chan struct{})
		result := make(chan bool, 1)
		go func() {
			_, ok := RecoveryRunBackground(gate, context.Background(), "child", BackgroundWorkDelegationDelivery, func(ctx context.Context) struct{} {
				close(started)
				<-ctx.Done()
				return struct{}{}
			})
			result <- ok
		}()
		<-started
		reservation := gate.Reserve("child")
		if !gate.IsBusy("child") {
			t.Fatal("background work is not busy")
		}
		gate.CancelBusy("child")
		select {
		case ok := <-result:
			if ok {
				t.Fatal("preempted work reported a result")
			}
		case <-time.After(time.Second):
			t.Fatal("preempted work did not stop")
		}
		if gate.IsBusy("child") {
			t.Fatal("preempted work still busy")
		}
		if _, ok := RecoveryRunBackground(gate, context.Background(), "child", BackgroundWorkDelegationDelivery, func(context.Context) struct{} {
			panic("reserved worker accessed")
		}); ok {
			t.Fatal("reserved session admitted background work")
		}
		if value, ok := RecoveryRunBackground(gate, context.Background(), "other", BackgroundWorkDelegationDelivery, func(context.Context) int { return 7 }); !ok || value != 7 {
			t.Fatalf("other session = %d, %v", value, ok)
		}
		reservation.Release()
		if value, ok := RecoveryRunBackground(gate, context.Background(), "child", BackgroundWorkDelegationDelivery, func(context.Context) int { return 9 }); !ok || value != 9 {
			t.Fatalf("released session = %d, %v", value, ok)
		}
	})
}

func TestAbortingBackgroundTaskReleasesWorkerAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRecoveryGate()
		started := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan bool, 1)
		go func() {
			_, ok := RecoveryRunBackground(gate, ctx, "child", BackgroundWorkDelegationDelivery, func(ctx context.Context) struct{} {
				close(started)
				<-ctx.Done()
				return struct{}{}
			})
			result <- ok
		}()
		<-started
		if _, ok := RecoveryRunBackground(gate, context.Background(), "child", BackgroundWorkDelegationDelivery, func(context.Context) int { return 1 }); ok {
			t.Fatal("a held session admitted background work")
		}
		cancel()
		if <-result {
			t.Fatal("the aborted task reported a result")
		}
		if value, ok := RecoveryRunBackground(gate, context.Background(), "child", BackgroundWorkDelegationDelivery, func(context.Context) int { return 2 }); !ok || value != 2 {
			t.Fatalf("released session = %d, %v", value, ok)
		}
	})
}

func TestClosingGateCancelsAdmittedWorkAndRefusesLateAdmission(t *testing.T) {
	for range 100 {
		gate := NewRecoveryGate()
		started := make(chan *RecoveryAttempt, 1)
		go func() {
			attempt, _ := gate.TryStart("session", BackgroundWorkDelegationDelivery)
			started <- attempt
		}()
		gate.Close()
		if attempt := <-started; attempt != nil {
			if !attempt.Cancelled() {
				t.Fatal("closing did not cancel admitted work")
			}
			if !gate.IsBusy("session") {
				t.Fatal("admitted work lost its slot before settling")
			}
			attempt.Release()
		}
		recoveryRefused(t, gate, "late", BackgroundWorkDelegationDelivery)
		if sessions := gate.BusySessions(); len(sessions) != 0 {
			t.Fatalf("busy = %q", sessions)
		}
	}
}

func TestOldAttemptIdentityCannotReleaseAReplacement(t *testing.T) {
	gate := NewRecoveryGate()
	old := recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
	identity := old.Cancellation()
	old.Release()
	replacement := recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
	gate.finish("session", identity)
	if !gate.IsBusy("session") {
		t.Fatal("an old identity released the replacement")
	}
	replacement.Release()
	if gate.IsBusy("session") {
		t.Fatal("the replacement did not release")
	}
}

func TestBusyPublicationTracksConcurrentSessionTransitions(t *testing.T) {
	gate := NewRecoveryGate()
	view := gate.Subscribe()
	var group sync.WaitGroup
	for session := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 1000 {
				attempt, refusal := gate.TryStart(strconv.Itoa(session), BackgroundWorkDelegationDelivery)
				if refusal != nil {
					t.Errorf("session %d refused by %q", session, refusal.Holders)
					return
				}
				attempt.Release()
			}
		}()
	}
	group.Wait()
	if !reflect.DeepEqual(view.Borrow(), gate.BusySessions()) {
		t.Fatalf("published %q, busy %q", view.Borrow(), gate.BusySessions())
	}
	if len(view.Borrow()) != 0 {
		t.Fatalf("published %q", view.Borrow())
	}
}

func TestAbortingABlockingWaiterKeepsAdmissionUntilExecutorSettles(t *testing.T) {
	gate := NewRecoveryGate()
	attempt := recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
	started := make(chan struct{})
	finish := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	waited := make(chan error, 1)
	go func() {
		_, settlement, err := RecoveryRunBlocking(attempt, ctx, func(*RecoveryAttempt) struct{} {
			close(started)
			<-finish
			return struct{}{}
		})
		settlement.Release()
		waited <- err
	}()
	<-started
	cancel()
	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter = %v", err)
	}
	if !gate.IsBusy("session") {
		t.Fatal("aborting the waiter released a running executor")
	}
	gate.Close()
	close(finish)
	busy := gate.Subscribe()
	deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := busy.WaitFor(deadline, func(sessions []string) bool { return len(sessions) == 0 }); err != nil {
		t.Fatalf("the executor kept admission: %v", err)
	}
}

func TestPanickingExecutorRetainsAdmissionUntilFailureIsSettled(t *testing.T) {
	gate := NewRecoveryGate()
	attempt := recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
	_, settlement, err := RecoveryRunBlocking(attempt, context.Background(), func(*RecoveryAttempt) struct{} {
		panic("executor failed")
	})
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("result = %v", err)
	}
	recoveryRefused(t, gate, "session", BackgroundWorkDelegationDelivery)
	settlement.Release()
	recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery).Release()
}

func TestCoalescedObservationsKeepIndependentSessionsFair(t *testing.T) {
	sender, receiver := NewObservationChannel[int]()
	replace := func(int, *int) {}
	for value := range 100_000 {
		sender.Send("a", value, replace)
	}
	sender.Send("b", 7, replace)
	ctx := context.Background()
	if value, ok := receiver.Recv(ctx); !ok || value != 99_999 {
		t.Fatalf("first = %d, %v", value, ok)
	}
	sender.Send("a", 100_000, replace)
	if value, ok := receiver.Recv(ctx); !ok || value != 7 {
		t.Fatalf("second = %d, %v", value, ok)
	}
	if value, ok := receiver.Recv(ctx); !ok || value != 100_000 {
		t.Fatalf("third = %d, %v", value, ok)
	}
	if value, ok := receiver.TryRecv(); ok {
		t.Fatalf("left over %d", value)
	}
	sender.Close()
	if value, ok := receiver.Recv(ctx); ok {
		t.Fatalf("received %d after every sender closed", value)
	}
}

// A review waits for background delivery already running, then holds the
// session so no worker upgrade can start until it is done.
// Hard-won: 352a87453: a review hold blocked foreground work and daemon handoff.
func TestReservingWhenIdleWaitsForRunningWorkThenBlocksNewWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRecoveryGate()
		copy := recoveryStart(t, gate, "session-1", BackgroundWorkDelegationDelivery)
		waiting := make(chan *RecoveryReservation, 1)
		go func() {
			reservation, err := gate.ReserveWhenIdle(context.Background(), "session-1", nil)
			if err != nil {
				t.Error(err)
			}
			waiting <- reservation
		}()
		synctest.Wait()
		if len(waiting) != 0 {
			t.Fatal("the review did not wait for running work")
		}
		if copy.Cancelled() {
			t.Fatal("the review preempted running work")
		}
		copy.Release()
		var reservation *RecoveryReservation
		select {
		case reservation = <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("the reservation did not follow the background holders")
		}
		// An admitted review excludes new background work.
		recoveryRefused(t, gate, "session-1", BackgroundWorkQuotaScheduling)
		// No worker upgrade starts while the review holds the session.
		recoveryRefused(t, gate, "session-1", BackgroundWorkWorkerReplacement)
		// Other sessions are free.
		recoveryStart(t, gate, "session-2", BackgroundWorkDelegationDelivery).Release()
		for _, kind := range []BackgroundWork{BackgroundWorkRelayRecovery, BackgroundWorkWorkerObservation} {
			// A live review must allow worker repair and readiness settlement.
			repair := recoveryStart(t, gate, "session-1", kind)
			recoveryRefused(t, gate, "session-1", BackgroundWorkWorkerReplacement)
			repair.Release()
		}
		foreground, err := gate.EnterForeground(context.Background(), "session-1", "Move", LifecycleOriginPerson, new(atomic.Bool), ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		checkRelayBlockers(t, gate, "session-1", true, "Move")
		reservation.Release()
		refusal := recoveryRefused(t, gate, "session-1", BackgroundWorkDelegationDelivery)
		if !reflect.DeepEqual(refusal.EnglishHolders(), []string{"Move"}) {
			t.Fatalf("dropping the review must retain the foreground holder's identity: %q", refusal.Holders)
		}
		foreground.Release()
		recoveryStart(t, gate, "session-1", BackgroundWorkDelegationDelivery).Release()
	})
}

// recoveryNoticeLog records the notices an admission gives while it waits.
type recoveryNoticeLog struct {
	mu      sync.Mutex
	notices []string
}

func (*recoveryNoticeLog) CancellationRequested() bool { return false }

func (l *recoveryNoticeLog) NotifyNotice(notice l10n.Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notices = append(l.notices, notice.English())
}

func (l *recoveryNoticeLog) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.notices...)
}

type recoveryEntered struct {
	admission *ForegroundAdmission
	err       error
}

func recoveryEnterAsync(gate *RecoveryGate, label l10n.Text, cancelled *atomic.Bool, notices recoveryNotices) <-chan recoveryEntered {
	entered := make(chan recoveryEntered, 1)
	go func() {
		admission, err := gate.EnterForeground(context.Background(), "session", label, LifecycleOriginPerson, cancelled, notices)
		entered <- recoveryEntered{admission, err}
	}()
	return entered
}

func TestForegroundAdmissionNamesAndWaitsForAllHoldersAndReleasesCancelledIntents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRecoveryGate()
		notices := &recoveryNoticeLog{}
		copy := recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
		cancelled := new(atomic.Bool)
		cancelled.Store(true)
		if _, err := gate.EnterForeground(context.Background(), "session", "move", LifecycleOriginPerson, cancelled, notices); !errors.Is(err, ErrOperationCancelled) {
			t.Fatal("a cancelled intent was admitted")
		}
		if copy.Cancelled() {
			t.Fatal("a cancelled intent preempted running work")
		}
		cancelled.Store(false)
		waiting := recoveryEnterAsync(gate, "move", cancelled, notices)
		synctest.Wait()
		if len(waiting) != 0 {
			t.Fatal("the foreground did not wait for running work")
		}
		refusal := recoveryRefused(t, gate, "session", BackgroundWorkWorkerReplacement)
		if got := notices.recorded(); !reflect.DeepEqual(got, []string{"Waiting for delegation delivery to stop"}) {
			t.Fatalf("notices = %q", got)
		}
		if !reflect.DeepEqual(refusal.EnglishHolders(), []string{"delegation delivery", "move"}) {
			t.Fatalf("holders = %q", refusal.Holders)
		}
		if got := refusal.HolderWords().In(l10n.For("fr")); got != "remise de la délégation et déplacement" {
			t.Errorf("holders in French = %q", got)
		}
		if !copy.Cancelled() {
			t.Fatal("the foreground did not preempt running work")
		}
		copy.Release()
		first := <-waiting
		if first.err != nil {
			t.Fatal(first.err)
		}
		second := recoveryEnterAsync(gate, "close", cancelled, notices)
		synctest.Wait()
		if len(second) != 0 {
			t.Fatal("a second foreground ran beside the first")
		}
		first.admission.Release()
		closing := <-second
		if closing.err != nil {
			t.Fatal(closing.err)
		}
		recoveryRefused(t, gate, "session", BackgroundWorkWorkerReplacement)
		closing.admission.Release()
		copy = recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
		waiting = recoveryEnterAsync(gate, "move", cancelled, notices)
		synctest.Wait()
		if len(waiting) != 0 {
			t.Fatal("the foreground did not wait for running work")
		}
		cancelled.Store(true)
		if entered := <-waiting; entered.err == nil {
			t.Fatal("a cancelled wait was admitted")
		}
		copy.Release()
		recoveryStart(t, gate, "session", BackgroundWorkWorkerReplacement).Release()
	})
}

func TestTryEnterForegroundRefusesWithoutWaitingOrPreempting(t *testing.T) {
	gate := NewRecoveryGate()
	held := gate.Reserve("session")
	if _, refusal := gate.TryEnterForeground("session", "purge untracked", LifecycleOriginPerson); refusal == nil {
		t.Fatal("a reserved session granted a foreground admission")
	} else if refusal.Cause != RefusalCauseSessionHeld {
		t.Fatalf("cause = %v", refusal.Cause)
	}
	held.Release()
	admission, refusal := gate.TryEnterForeground("session", "purge untracked", LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("refused by %q", refusal.Holders)
	}
	admission.Release()

	attempt := recoveryStart(t, gate, "session", BackgroundWorkWorkerObservation)
	if _, refusal := gate.TryEnterForeground("session", "purge untracked", LifecycleOriginPerson); refusal == nil {
		t.Fatal("background work granted a foreground admission")
	} else if refusal.Cause != RefusalCauseSessionHeld {
		t.Fatalf("cause = %v", refusal.Cause)
	}
	if attempt.Cancelled() {
		t.Fatal("a refused foreground preempted background work")
	}
	attempt.Release()
	admission, refusal = gate.TryEnterForeground("session", "purge untracked", LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("refused by %q", refusal.Holders)
	}
	admission.Release()

	review, err := gate.ReserveWhenIdle(context.Background(), "session", nil)
	if err != nil {
		t.Fatal(err)
	}
	admission, refusal = gate.TryEnterForeground("session", "purge untracked", LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("a review refused a foreground admission: %q", refusal.Holders)
	}
	admission.Release()
	review.Release()

	gate.Close()
	if _, refusal := gate.TryEnterForeground("session", "purge untracked", LifecycleOriginPerson); refusal == nil {
		t.Fatal("a closed gate granted a foreground admission")
	} else if refusal.Cause != RefusalCauseClosed {
		t.Fatalf("cause = %v", refusal.Cause)
	}
}

// recoverySwapClaimed waits until a newcomer on `session` is refused by a
// pending swap claim.
func recoverySwapClaimed(t *testing.T, gate *RecoveryGate) *RecoveryRefusal {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		attempt, refusal := gate.TryStart("session", BackgroundWorkQuotaScheduling)
		if refusal != nil && slices.Contains(refusal.Holders, "worker upgrade") {
			return refusal
		}
		attempt.Release()
		if !time.Now().Before(deadline) {
			t.Fatal("a pending widening claims the swap")
		}
		// Rust yields to the runtime here.
		time.Sleep(time.Millisecond)
	}
}

type recoveryWidened struct {
	refusal *RecoveryRefusal
	err     error
}

// recoveryWidenAsync widens a handle on upgrade for its swap on another
// goroutine, as Rust's spawned task owning a clone does.
func recoveryWidenAsync(upgrade *RecoveryAttempt) <-chan recoveryWidened {
	widened := make(chan recoveryWidened, 1)
	handle := upgrade.Clone()
	go func() {
		refusal, err := handle.WidenForSwap(context.Background())
		handle.Release()
		widened <- recoveryWidened{refusal, err}
	}()
	return widened
}

// Hard-won: #1601: a worker upgrade held the session's exclusive slot through minutes of preparation, refusing child reports and recovery.
func TestUpgradePreparationSharesTheSessionUntilItsSwapWidensIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewRecoveryGate()
		upgrade := recoveryStart(t, gate, "session", BackgroundWorkWorkerPreparation)
		// A child report arrives while the upgrade downloads and stages.
		delivery, refusal := gate.TryStart("session", BackgroundWorkDelegationDelivery)
		if refusal != nil {
			t.Fatalf("delivery runs beside upgrade preparation: refused by %q", refusal.Holders)
		}
		deliveryAdmission := delivery.Admission()
		lease, err := deliveryAdmission.Lease(context.Background(), "session")
		deliveryAdmission.Release()
		if err != nil {
			t.Fatal(err)
		}
		if second, refusal := gate.TryStart("session", BackgroundWorkWorkerPreparation); refusal == nil {
			second.Release()
			t.Fatal("two upgrades never share a session")
		}
		if upgrade.MayActOnWorker() {
			t.Fatal("upgrade preparation may act on the worker")
		}
		upgradeAdmission := upgrade.Admission()
		upgradeLease, err := upgradeAdmission.Lease(context.Background(), "session")
		upgradeAdmission.Release()
		if err == nil {
			upgradeLease.Release()
			t.Fatal("preparation never takes the relay")
		}

		checkRelayBlockers(t, gate, "session", false, "delegation delivery")

		// The swap waits for the work beside it and cancels nothing. Once it
		// waits, refusals name the swap it claims.
		widening := recoveryWidenAsync(upgrade)
		refusal = recoverySwapClaimed(t, gate)
		checkRelayBlockers(t, gate, "session", false, "worker upgrade", "delegation delivery")
		if !reflect.DeepEqual(refusal.EnglishHolders(), []string{"worker upgrade", "delegation delivery"}) {
			t.Fatalf("holders = %q", refusal.Holders)
		}
		// A widening that returned may not have sent its result yet; once
		// its goroutine is settled, an empty channel means it still waits
		// (Rust: `!widening.is_finished()`).
		synctest.Wait()
		if len(widening) != 0 {
			t.Fatal("the swap did not wait for the work beside it")
		}
		if delivery.Cancellation().Load() {
			t.Fatal("the swap cancelled the work beside it")
		}
		lease.Release()
		delivery.Release()
		// Before the widening wakes, the session is already closed to
		// newcomers, so none can overtake the swap and the wait only shrinks.
		newcomer, refusal := gate.TryStart("session", BackgroundWorkQuotaScheduling)
		if refusal == nil {
			newcomer.Release()
			t.Fatal("a newcomer overtook the pending swap")
		}
		if !reflect.DeepEqual(refusal.EnglishHolders(), []string{"worker upgrade"}) {
			t.Fatalf("holders = %q", refusal.Holders)
		}
		if widened := <-widening; widened.err != nil {
			t.Fatal(widened.err)
		} else if widened.refusal != nil {
			t.Fatalf("the widening was refused by %q", widened.refusal.Holders)
		}
		if work := upgrade.Work(); work != BackgroundWorkWorkerReplacement {
			t.Fatalf("work = %s", work.Label())
		}
		if !upgrade.MayActOnWorker() {
			t.Fatal("a worker swap may not act on the worker")
		}
		beside, refusal := gate.TryStart("session", BackgroundWorkDelegationDelivery)
		if refusal == nil {
			beside.Release()
			t.Fatal("work was admitted beside a worker swap")
		}
		if !reflect.DeepEqual(refusal.EnglishHolders(), []string{"worker upgrade"}) {
			t.Fatalf("holders = %q", refusal.Holders)
		}
		if !refusal.WorkerOwned {
			t.Fatal("a worker swap does not own the worker")
		}
		upgrade.Release()

		// A lifecycle operation ends a pending widening and takes the session.
		upgrade = recoveryStart(t, gate, "session", BackgroundWorkWorkerPreparation)
		delivery = recoveryStart(t, gate, "session", BackgroundWorkDelegationDelivery)
		widening = recoveryWidenAsync(upgrade)
		recoverySwapClaimed(t, gate)
		lifecycle := recoveryEnterAsync(gate, "suspend", new(atomic.Bool), ProcessExecutor{})
		if widened := <-widening; widened.err != nil {
			t.Fatal(widened.err)
		} else if widened.refusal == nil {
			t.Fatal("a lifecycle operation did not end the pending widening")
		}
		if work := upgrade.Work(); work != BackgroundWorkWorkerPreparation {
			t.Fatalf("work = %s", work.Label())
		}
		upgrade.Release()
		delivery.Release()
		entered := <-lifecycle
		if entered.err != nil {
			t.Fatal(entered.err)
		}
		entered.admission.Release()
	})
}

func checkRelayBlockers(t *testing.T, gate *RecoveryGate, session string, owned bool, want ...string) {
	t.Helper()
	for api, refusal := range map[string]*RecoveryRefusal{
		"TryStart":          recoveryRefused(t, gate, session, BackgroundWorkRelayRecovery),
		"BackgroundRefusal": gate.BackgroundRefusal(session, BackgroundWorkRelayRecovery),
	} {
		if refusal == nil || !reflect.DeepEqual(refusal.EnglishHolders(), want) || refusal.WorkerOwned != owned {
			t.Errorf("%s relay refusal = %+v, want holders %q and WorkerOwned=%v", api, refusal, want, owned)
		}
	}
}

func TestRelayPreparationSharesReviewObservationAndLease(t *testing.T) {
	gate := NewRecoveryGate()
	review, err := gate.ReserveWhenIdle(t.Context(), "session", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer review.Release()
	recoveryRefused(t, gate, "session", BackgroundWorkWorkerPreparation)

	observation := recoveryStart(t, gate, "session", BackgroundWorkWorkerObservation)
	defer observation.Release()
	admission := observation.Admission()
	defer admission.Release()
	lease, err := admission.Lease(t.Context(), "session")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	relay := recoveryStart(t, gate, "session", BackgroundWorkRelayPreparation)
	defer relay.Release()
	if relay.Work().Label() != "relay recovery" {
		t.Fatalf("relay preparation label = %q", relay.Work().Label())
	}
}

func TestRelayPreparationExcludesOtherPreparationAndCannotSwap(t *testing.T) {
	gate := NewRecoveryGate()
	relay := recoveryStart(t, gate, "session", BackgroundWorkRelayPreparation)
	defer relay.Release()
	if relay.MayActOnWorker() {
		t.Fatal("relay preparation may take a worker permit")
	}
	admission := relay.Admission()
	lease, err := admission.Lease(t.Context(), "session")
	admission.Release()
	if err == nil {
		lease.Release()
		t.Fatal("relay preparation took the relay")
	}
	for _, kind := range []BackgroundWork{
		BackgroundWorkRelayPreparation, BackgroundWorkWorkerPreparation,
		BackgroundWorkWakePreparation, BackgroundWorkWorkerReplacement,
	} {
		recoveryRefused(t, gate, "session", kind)
	}
	if _, refusal := gate.TryEnterForeground("session", "move", LifecycleOriginPerson); refusal == nil {
		t.Fatal("foreground admitted beside relay preparation")
	}
	if refusal, err := relay.WidenForSwap(t.Context()); err != nil || refusal == nil || relay.Work() != BackgroundWorkRelayPreparation {
		t.Fatalf("widening relay preparation: refusal = %+v, err = %v, work = %v", refusal, err, relay.Work())
	}
}
