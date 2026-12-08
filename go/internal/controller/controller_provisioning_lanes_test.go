// Port of the tests of `execute_concurrent_lanes` that live in
// mj-controller/src/controller/resume/tests.rs (BarrierExecutor,
// independent_target_lanes_run_at_the_same_time, both_lanes_can_wait_on_the_runtime,
// a_lane_failure_is_reported_in_lane_order_and_never_abandons_the_other_lane).

package controller

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A barrier of `size` parties (`std::sync::Barrier`).
type laneBarrier struct {
	mu         sync.Mutex
	cond       *sync.Cond
	size       int
	waiting    int
	generation int
}

func newLaneBarrier(size int) *laneBarrier {
	barrier := &laneBarrier{size: size}
	barrier.cond = sync.NewCond(&barrier.mu)
	return barrier
}

func (b *laneBarrier) wait() {
	b.mu.Lock()
	defer b.mu.Unlock()
	generation := b.generation
	b.waiting++
	if b.waiting == b.size {
		b.waiting = 0
		b.generation++
		b.cond.Broadcast()
		return
	}
	for generation == b.generation {
		b.cond.Wait()
	}
}

// Records what it ran and blocks every command on a barrier sized to
// both lanes, so a run only finishes if the second lane started before
// the first one's command returned.
type barrierExecutor struct {
	core.CommandExecutorDefaults
	mu      sync.Mutex
	seen    []string
	barrier *laneBarrier
}

func (e *barrierExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *barrierExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *barrierExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *barrierExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *barrierExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *barrierExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *barrierExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.mu.Lock()
	e.seen = append(e.seen, command.Purpose)
	e.mu.Unlock()
	e.barrier.wait()
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

func laneCommand(purpose string) core.CommandSpec {
	return core.NewCommandSpec("hel", []string{"worker"}).WithPurpose(purpose)
}

func TestIndependentTargetLanesRunAtTheSameTime(t *testing.T) {
	executor := &barrierExecutor{barrier: newLaneBarrier(2)}

	_, _, err := executeConcurrentLanes(
		func() (struct{}, error) {
			_, err := targets.ExecuteChecked(executor, laneCommand("install the worker"))
			return struct{}{}, err
		},
		func() (struct{}, error) {
			_, err := targets.ExecuteChecked(executor, laneCommand("upload the checkpoint"))
			return struct{}{}, err
		},
	)
	requireNoError(t, err)

	seen := slices.Clone(executor.seen)
	slices.Sort(seen)
	want := []string{"install the worker", "upload the checkpoint"}
	if !slices.Equal(seen, want) {
		t.Fatalf("seen = %q, want %q", seen, want)
	}
}

// Hard-won: #1495: the second lane's thread had no runtime context, so a runtime-backed wait there panicked.
func TestBothLanesCanWaitOnTheRuntime(t *testing.T) {
	// Lifecycle work runs synchronously on a blocking-pool thread.
	type pair struct{ first, second int }
	handle := core.SpawnBlocking(func() struct {
		pair pair
		err  error
	} {
		first, second, err := executeConcurrentLanes(
			func() (int, error) {
				return core.BlockOn(func(ctx context.Context) int { return 1 })
			},
			func() (int, error) {
				return core.BlockOn(func(ctx context.Context) int { return 2 })
			},
		)
		return struct {
			pair pair
			err  error
		}{pair{first, second}, err}
	})
	joined, err := handle.Join(t.Context())
	requireNoError(t, err)
	requireNoError(t, joined.err)
	if joined.pair != (pair{1, 2}) {
		t.Fatalf("lanes = %+v, want {1 2}", joined.pair)
	}
}

func TestALaneFailureIsReportedInLaneOrderAndNeverAbandonsTheOtherLane(t *testing.T) {
	var mu sync.Mutex
	var reached []string

	// The first lane fails slowly and the second immediately, so a
	// completion-order report could only pick the second.
	_, _, err := executeConcurrentLanes(
		func() (struct{}, error) {
			time.Sleep(50 * time.Millisecond)
			return struct{}{}, errors.New("worker install failed")
		},
		func() (struct{}, error) {
			mu.Lock()
			reached = append(reached, "second")
			mu.Unlock()
			return struct{}{}, errors.New("checkpoint upload failed")
		},
	)
	if err == nil || err.Error() != "worker install failed" {
		t.Fatalf("error = %v", err)
	}
	mu.Lock()
	got := slices.Clone(reached)
	mu.Unlock()
	if !slices.Equal(got, []string{"second"}) {
		t.Fatalf("a failing first lane must not cut the second one short: reached %q", got)
	}

	_, _, err = executeConcurrentLanes(
		func() (struct{}, error) { return struct{}{}, nil },
		func() (struct{}, error) { return struct{}{}, errors.New("checkpoint upload failed") },
	)
	if err == nil || err.Error() != "checkpoint upload failed" {
		t.Fatalf("error = %v", err)
	}
}
