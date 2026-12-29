// Port of the tests of mj-worker/src/cpu_usage.rs.

package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCpuSamplerHourlyAverageIsNotDilutedAtStart(t *testing.T) {
	var sampler CpuSampler
	at := time.Now()
	for n := range 6 {
		sampler.Observe(at.Add(time.Duration(n*10)*time.Second), time.Duration(n*20)*time.Second, 4)
	}
	usage := sampler.Latest()
	if usage == nil {
		t.Fatal("no sample")
	}
	if usage.HourlyPermille != 500 || usage.HourlyCoveredSecs != 50 || usage.Scope != core.CpuSampleScopeProcessTree {
		t.Fatalf("%+v", *usage)
	}
}

func TestCpuSamplerTreatsAFallingCounterAsIdle(t *testing.T) {
	var sampler CpuSampler
	at := time.Now()
	sampler.Observe(at, 20*time.Second, 1)
	sampler.Observe(at.Add(10*time.Second), 10*time.Second, 1)
	if got := sampler.Latest().RecentPermille; got != 0 {
		t.Fatalf("recent = %d", got)
	}
	sampler.Observe(at.Add(20*time.Second), 15*time.Second, 1)
	if got := sampler.Latest().RecentPermille; got != 500 {
		t.Fatalf("recent = %d", got)
	}
}

func TestCpuSamplerIgnoresShortIntervalsAndCapsCoverage(t *testing.T) {
	var sampler CpuSampler
	at := time.Now()
	sampler.Observe(at, 0, 1)
	sampler.Observe(at.Add(500*time.Millisecond), time.Second, 1)
	if sampler.Latest() != nil {
		t.Fatal("a short interval must not produce a sample")
	}
	sampler.Observe(at.Add(4000*time.Second), 8000*time.Second, 1)
	usage := sampler.Latest()
	if usage.RecentPermille != 1000 || usage.HourlyCoveredSecs != 3600 {
		t.Fatalf("%+v", *usage)
	}
}

func TestProcessTreeCpuTimeCountsABusyChildAfterItIsReaped(t *testing.T) {
	const child = "MJ_CPU_REAPED_TEST_CHILD"
	const burn = "MJ_CPU_REAPED_TEST_BURN"
	// A loaded runner slows the wall clock, not the child's own CPU use, so
	// waiting for this much CPU keeps the lower bound valid under parallel
	// test load instead of scaling it with the clock.
	const childCPU = 1200 * time.Millisecond
	if _, ok := os.LookupEnv(burn); ok {
		burnOwnCPU(t, childCPU)
		return
	}
	directory := t.TempDir()
	if _, ok := os.LookupEnv(child); !ok {
		// The counter includes every thread and descendant of this process.
		// Run alone so parallel worker tests cannot contribute CPU time.
		runCpuTestCommand(t, directory, child+"=1")
		return
	}
	// This process is the reader: it measures as the worker does.
	assignCpuTestWorkerJob(t)
	counter, err := discoverCpuCounter(core.CpuAccountingModeProcessTree)
	if err != nil {
		t.Fatal(err)
	}
	if counter != (cpuCounterProcessTree{root: uint32(os.Getpid())}) {
		t.Fatalf("counter = %#v", counter)
	}
	if online, err := OnlineCpus(); err != nil || online == 0 {
		t.Fatalf("online CPUs = %d, %v", online, err)
	}
	before, err := counter.read()
	if err != nil {
		t.Fatal(err)
	}
	// A separate process burns the CPU, so this process counts it only
	// through the reaped-child accounting of the process tree.
	runCpuTestCommand(t, directory, burn+"=1")
	after, err := counter.read()
	if err != nil {
		t.Fatal(err)
	}
	used := max(after-before, 0)
	if used < time.Second || used >= 5*time.Second {
		t.Fatalf("used = %s", used)
	}
}

// runCpuTestCommand runs the running test alone in a fresh test binary with
// the environment assignment env, and fails the test unless it succeeds.
func runCpuTestCommand(t *testing.T, directory string, env string) {
	t.Helper()
	output, err := core.RunWithInput(cpuTestCommand(t.Name(), directory, env), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("%s\n%s", fromUTF8Lossy(output.Stdout), fromUTF8Lossy(output.Stderr))
	}
}

// cpuTestCommand runs test alone in a fresh test binary with env set, in an
// isolated instance. MJ_CPU_TEST_DIR is a directory the processes share.
func cpuTestCommand(test string, directory string, env string) *exec.Cmd {
	command := exec.Command(os.Args[0],
		"-test.run=^"+test+"$",
		"-test.count=1",
		"-test.v",
	)
	command.Env = append(os.Environ(),
		env,
		"MJ_CPU_TEST_DIR="+directory,
		"MJ_INSTANCE=cpu-counter-test",
		"MJ_DATA_DIR="+filepath.Join(directory, "data"),
		"MJ_CONFIG_DIR="+filepath.Join(directory, "config"),
	)
	return command
}

// burnOwnCPU spends target of this process's own CPU, however slowly the
// scheduler runs it.
func burnOwnCPU(t *testing.T, target time.Duration) {
	start := ownCPUTime(t)
	state := uint64(0)
	for ownCPUTime(t)-start < target {
		for step := range uint64(1_000_000) {
			state = state*6_364_136_223_846_793_005 + step
		}
		runtime.KeepAlive(state)
	}
}

func TestSampleCpuPublishesProcessTreeUsageOnEveryPlatform(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cell := async.NewWatchCell(cpuRead{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			sampleCpu(ctx, cell, core.CpuAccountingModeProcessTree)
		}()
		defer func() {
			cancel()
			<-done
		}()

		// The first reading only starts the sampler's baseline.
		synctest.Wait()
		first, version, _ := cell.Read()
		if version != 1 || first.Err != nil || first.Usage != nil {
			t.Fatalf("first = %+v, version %d", first, version)
		}

		time.Sleep(10 * time.Second)
		synctest.Wait()
		second, version, _ := cell.Read()
		if version != 2 || second.Err != nil || second.Usage == nil {
			t.Fatalf("second = %+v, version %d", second, version)
		}
		if second.Usage.Scope != core.CpuSampleScopeProcessTree || second.Usage.OnlineCpus == 0 {
			t.Fatalf("usage = %+v", *second.Usage)
		}
	})
}
