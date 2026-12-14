package daemon

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestIdleTopLevelSweepUsesLiveThresholdWithoutOverflow(t *testing.T) {
	if got := core.DefaultConfig().Advanced.IdleParkAfterMinutes; got != 60 {
		t.Fatalf("default minutes = %d, want 60", got)
	}
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("idle-top-level", "default", core.SessionStateRunning)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(record.ID)}
	record.CreatedAt = core.FormatChronoRFC3339(time.Now().Add(-10 * time.Minute))
	record.UpdatedAt = record.CreatedAt
	if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	parker := &idleTopLevelParker{state: state, inFlight: map[string]bool{}, retries: map[string]idleTopLevelRetry{}, park: func(context.Context, string, int64) (controller.TopLevelParkOutcome, error) {
		return controller.TopLevelParkOutcome{Busy: &controller.TopLevelParkBusy{Reason: "busy"}}, nil
	}}
	for _, tc := range []struct {
		minutes uint32
		want    bool
	}{{0, false}, {60, false}, {5, true}, {math.MaxUint32, false}} {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.controller().Config.Advanced.IdleParkAfterMinutes = tc.minutes
			return struct{}{}
		})
		parker.mu.Lock()
		clear(parker.retries)
		parker.mu.Unlock()
		if err := parker.sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		parker.wg.Wait()
		parker.mu.Lock()
		_, got := parker.retries[record.ID]
		parker.mu.Unlock()
		if got != tc.want {
			t.Fatalf("minutes %d: launched=%v, want %v", tc.minutes, got, tc.want)
		}
	}
}

func TestIdleParkedOrchestratorSweeperIgnoresTopLevel(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("parked-top-level", "default", core.SessionStateParked)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(record.ID)}
	record.CreatedAt = core.FormatChronoRFC3339(time.Now().Add(-48 * time.Hour))
	record.UpdatedAt = record.CreatedAt
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	sweeper := idleParkedSuspender{state: state, cfg: idleParkedSuspendConfig{now: time.Now, threshold: idleParkedOrchestratorSuspendAfter}}
	if err := sweeper.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadSessionRecord(record.ID)
	if err != nil || got == nil || got.State != core.SessionStateParked {
		t.Fatalf("record = %#v, %v", got, err)
	}
	if len(sweeper.retries) != 0 {
		t.Fatalf("top-level session selected: %#v", sweeper.retries)
	}
}

func TestIdleTopLevelSweepDrainsQueueAndHonorsRetryAfter(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("idle-%d", i)
		record := runtimeTestSession(id, "default", core.SessionStateRunning)
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
		record.CreatedAt = core.FormatChronoRFC3339(time.Now().Add(-2 * time.Hour))
		record.UpdatedAt = record.CreatedAt
		if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.controller().Config.Advanced.IdleParkAfterMinutes = 5
		return struct{}{}
	})
	started := make(chan string, 25)
	finish := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(finish) }) })
	waitMs := int64(125_000)
	parker := &idleTopLevelParker{state: state, maxConcurrency: 4, inFlight: map[string]bool{}, retries: map[string]idleTopLevelRetry{}, park: func(ctx context.Context, id string, _ int64) (controller.TopLevelParkOutcome, error) {
		started <- id
		select {
		case <-finish:
		case <-ctx.Done():
			return controller.TopLevelParkOutcome{}, ctx.Err()
		}
		return controller.TopLevelParkOutcome{Busy: &controller.TopLevelParkBusy{Reason: "worker grace", RetryAfterMs: &waitMs}}, nil
	}}
	for i := 0; i < 25; i++ {
		parker.retries[fmt.Sprintf("idle-%d", i)] = idleTopLevelRetry{failures: 10}
	}
	if err := parker.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("park did not start")
		}
	}
	if err := parker.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-started:
		t.Fatalf("fifth concurrent park: %s", id)
	default:
	}
	startedAt := time.Now()
	once.Do(func() { close(finish) })
	parker.wg.Wait()
	parker.mu.Lock()
	defer parker.mu.Unlock()
	if len(parker.retries) != 25 {
		t.Fatalf("retries = %v", parker.retries)
	}
	for id, retry := range parker.retries {
		if retry.failures != 0 || retry.next.Before(startedAt.Add(time.Duration(waitMs)*time.Millisecond)) || retry.next.After(time.Now().Add(time.Duration(waitMs)*time.Millisecond)) {
			t.Fatalf("%s retried too soon: %v", id, retry.next)
		}
	}
}

func TestIdleTopLevelSweepBlocksLiveBorrowerButNotParkedOrOwnedChild(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("owner", "default", core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(parent.ID)}
	parent.CreatedAt = core.FormatChronoRFC3339(time.Now().Add(-2 * time.Hour))
	parent.UpdatedAt = parent.CreatedAt
	if err := store.SaveNewSession(&parent, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	borrower := runtimeTestSession("borrower", "default", core.SessionStateRunning)
	borrower.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(borrower.ID)}
	resumeRegisterSubagent(t, &borrower, runtimeTestSubagent(borrower.ID, parent.ID), false)
	owned := runtimeTestSession("owned", "default", core.SessionStateRunning)
	owned.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(owned.ID)}
	ownedRelation := runtimeTestSubagent(owned.ID, parent.ID)
	ownedRelation.Orchestrator = true
	resumeRegisterSubagent(t, &owned, ownedRelation, true)
	state := testRuntimeStateLoadingTheStore(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.controller().Config.Advanced.IdleParkAfterMinutes = 5
		return struct{}{}
	})
	var calls atomic.Int32
	parker := &idleTopLevelParker{state: state, inFlight: map[string]bool{}, retries: map[string]idleTopLevelRetry{}, park: func(context.Context, string, int64) (controller.TopLevelParkOutcome, error) {
		calls.Add(1)
		return controller.TopLevelParkOutcome{Skipped: true}, nil
	}}
	if err := parker.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	parker.wg.Wait()
	if calls.Load() != 0 {
		t.Fatal("live borrower did not block parking")
	}
	borrower.State = core.SessionStateParked
	if err := store.SaveSession(&borrower); err != nil {
		t.Fatal(err)
	}
	if err := parker.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	parker.wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("park calls = %d; parked borrower and independent child should not block", calls.Load())
	}
}
