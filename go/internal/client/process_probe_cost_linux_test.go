// Port of mj-client/tests/process_probe_cost.rs.
//
// The liveness probe runs every 250 ms while a new client waits for an older
// daemon's upgrade handoff, for as long as that daemon has work. It must cost
// one small read, not a scan of every process on the machine. Rust keeps this
// test alone in its file so the thread count it measures belongs to its
// process alone; here it runs alone in a child of the test binary.

package client

import (
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// probeCostChild marks the child that runs the measurement alone.
const probeCostChild = "MJ_TEST_PROBE_COST_CHILD"

func probeThreadCount(t *testing.T) int {
	t.Helper()
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatal(err)
	}
	return len(tasks)
}

// schedulerThreads is how many threads the Go scheduler can have in use at
// once while one goroutine probes on one processor: one running Go code, one
// inside the probing goroutine's blocking read, and one that has given up the
// processor and not yet gone idle.
const schedulerThreads = 3

// settleSchedulerThreads leaves the Go runtime with no thread of its own
// still to start, so that a thread appearing afterwards was started for the
// probe.
//
// A Rust test process has the threads its code starts and no others. A Go
// process also has its scheduler's: the runtime starts a thread whenever it
// has a processor to run and no idle thread to run it on, for example when a
// probe's read is slow enough that the scheduler hands the processor to
// another thread. Those are not the probe's threads, and when one appears
// depends on timing. Two steps take them out of the measurement.
//
// One processor: the runtime gives every thread it starts the processor that
// thread is for, so with a single processor no thread can be on its way while
// this goroutine, which is running on that processor, counts them.
//
// Idle threads to spare: the scheduler keeps every thread it has started, so
// holding schedulerThreads locked threads at once and then releasing them
// leaves it an idle thread for each use it can have. A probe that starts
// concurrent work of its own still needs more threads than that.
func settleSchedulerThreads() {
	runtime.GOMAXPROCS(1)
	var locked, finished sync.WaitGroup
	release := make(chan struct{})
	for range schedulerThreads {
		locked.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			// A locked thread runs this goroutine only, so each goroutine
			// here holds a thread of its own until it is released. It
			// unlocks before it ends: a goroutine that ends locked takes its
			// thread with it.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			locked.Done()
			<-release
		}()
	}
	locked.Wait()
	close(release)
	finished.Wait()
}

// Hard-won: 0317441d9980: H-1: daemon liveness probes spawned 241 threads and drove CPU to 1881 percent
func TestRepeatedLivenessProbesStartNoThreadsAndStayCheap(t *testing.T) {
	if _, isChild := os.LookupEnv(probeCostChild); !isChild {
		targets.NewIsolatedTest(targets.TestName("process_probe_cost", t.Name())).
			Env(probeCostChild, "1").
			Run(t)
		return
	}
	pid := uint32(os.Getpid())
	probe := func() {
		if !ProcessIsAlive(pid) {
			t.Fatal("this process is not alive")
		}
		if ProcessIsZombie(pid) {
			t.Fatal("this process is a zombie")
		}
	}
	// The scheduler's own threads exist before the count is taken, so the
	// only threads that can appear while the probes run are the probe's.
	settleSchedulerThreads()
	threads := probeThreadCount(t)
	started := time.Now()
	for range 200 {
		probe()
	}
	if got := probeThreadCount(t); got != threads {
		t.Fatalf("a liveness probe must not start a thread pool: %d threads, then %d", threads, got)
	}
	// 200 probes of one /proc file take well under a millisecond each; a full
	// process-table scan per probe takes far longer on a busy host.
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("200 probes took %v", elapsed)
	}
}
