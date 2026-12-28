// Port of the tests of mj-daemon/src/pollers/tests.rs that exercise
// pollers/capacity.rs.

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestGoldenAwsCapacityAggregatesRealProbeRowsAndRejectsOverflow(t *testing.T) {
	fleet := fleetTestTarget("one", "two")
	sample := func(t *testing.T, second string) core.DeploymentCapacityUsage {
		t.Helper()
		run := func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
			first := probeStorageHost(command) == "one"
			row := "memory.total=34359738368\nlogical.cores=8\ndisk.total=obsolete\n"
			if first {
				row = "memory.total=17179869184\nlogical.cores=4\ndisk.total=1\n"
			}
			if command.Program == "storage" {
				row = "home=/home/ubuntu\n" + second
				if first {
					row = "home=/home/ubuntu\nstorage=1\t1000\t0\t/\t/tmp\n" +
						"storage=1\t41943040\t0\t/home\t~/ws/one/\n" +
						"storage=1\t419430400\t0\t/home\tws/other\n"
				}
			}
			return core.CommandOutput{Stdout: []byte(row)}, nil
		}
		usage, found, err := newCapacityProbeState().sampleTargetWith(context.Background(), fleet, run)
		if err != nil || !found || usage.LogicalCores != 12 || usage.MemoryTotalBytes != 51539607552 {
			t.Fatalf("fleet capacity = %+v, found %t, err %v", usage, found, err)
		}
		return usage
	}
	aggregate := sample(t, "storage=1\t83886080\t0\t/\t/home/ubuntu/ws/two\n")
	var home []core.FilesystemSpace
	for _, host := range aggregate.Storage {
		for _, fs := range host.Filesystems {
			if host.Host == "one" && fs.Mount == "/home" {
				home = append(home, fs)
			}
		}
	}
	if len(home) != 1 || home[0].TotalBytes != 40<<30 || !slices.Equal(home[0].Paths, []string{"/home/ubuntu/ws/one", "/home/ubuntu/ws/other"}) {
		t.Errorf("want both normalized paths on one 40 GiB workspace mount, got %+v", home)
	}
	for name, row := range map[string]string{
		"workspace second on mount": "storage=1\t838860800\t0\t/\tws/other\nstorage=1\t83886080\t0\t/\tws/two\n",
		"missing":                   "",
		"ancestor":                  "storage=1\t1000\t0\t/\tws\n",
		"sibling":                   "storage=1\t1000\t0\t/\tws/two-more\n",
		"overflow":                  "storage=1\t18014398509481983\t0\t/\tws/two\n",
	} {
		t.Run(name, func(t *testing.T) {
			if disk := sample(t, row).DiskTotalBytes; disk != nil {
				t.Fatalf("fleet disk = %d, want unknown", *disk)
			}
		})
	}
	disk := uint64(0)
	if aggregate.DiskTotalBytes != nil {
		disk = *aggregate.DiskTotalBytes
	}
	cpu := "unknown"
	if aggregate.CPUPercent != nil {
		cpu = fmt.Sprintf("%d%%", *aggregate.CPUPercent)
	}
	rendered := fmt.Sprintf("Fleet memory: %d bytes\nFleet logical cores: %d\nFleet disk: %d bytes\nCPU usage: %s\nMemory used: %d bytes\nStorage samples: %d",
		aggregate.MemoryTotalBytes,
		aggregate.LogicalCores,
		disk,
		cpu,
		aggregate.MemoryUsedBytes,
		len(aggregate.Storage),
	)
	core.AssertGolden(t, "testdata", "aws-capacity-aggregate", rendered)

	usage := func(memoryTotalBytes, logicalCores uint64) core.DeploymentCapacityUsage {
		return core.DeploymentCapacityUsage{MemoryTotalBytes: memoryTotalBytes, LogicalCores: logicalCores}
	}
	for _, test := range []struct {
		samples  []core.DeploymentCapacityUsage
		expected string
	}{
		{[]core.DeploymentCapacityUsage{usage(math.MaxUint64, 0), usage(1, 0)}, "aggregate EC2 RAM overflow"},
		{[]core.DeploymentCapacityUsage{usage(0, math.MaxUint64), usage(0, 1)}, "aggregate EC2 core count overflow"},
	} {
		_, err := AggregateAwsCapacity(test.samples)
		if err == nil {
			t.Fatalf("overflow must not wrap: %s", test.expected)
		}
		if err.Error() != test.expected {
			t.Fatalf("error = %q, want %q", err.Error(), test.expected)
		}
	}
}

// capacityProbeResult is what a test finishes a probe with: Rust's
// `Result<Option<DeploymentCapacityUsage>>`.
type capacityProbeResult struct {
	usage *core.DeploymentCapacityUsage
	err   error
}

type pendingCapacityProbe struct {
	target core.DeploymentCapacityTarget
	finish *async.OneshotSender[capacityProbeResult]
}

type capacityPollerFixture struct {
	t       *testing.T
	targets *async.WatchSender[capacityProbeSet]
	reports *targets.FullHostReports
	updates *async.MpscReceiver[capacityPollUpdate]
	started *async.Unbounded[pendingCapacityProbe]
}

func newCapacityPollerFixture(t *testing.T) *capacityPollerFixture {
	t.Helper()
	started := async.NewUnbounded[pendingCapacityProbe]()
	targets, reports, updates := spawnCapacityPollerWith(func(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		finish, result := async.NewOneshot[capacityProbeResult]()
		// A probe the poller drops (aborts) drops its receiver.
		defer result.Drop()
		if err := started.Send(pendingCapacityProbe{target: target, finish: finish}); err != nil {
			panic(err)
		}
		finished, err := result.Recv(ctx)
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, fmt.Errorf("test probe completion dropped: %w", err)
		}
		if finished.err != nil {
			return core.DeploymentCapacityUsage{}, false, finished.err
		}
		if finished.usage == nil {
			return core.DeploymentCapacityUsage{}, false, nil
		}
		return *finished.usage, true, nil
	})
	fixture := &capacityPollerFixture{t: t, targets: targets, reports: reports, updates: updates, started: started}
	t.Cleanup(fixture.close)
	return fixture
}

// close ends the poller, as dropping the fixture's senders does.
func (f *capacityPollerFixture) close() {
	f.targets.Close()
	f.updates.Close()
}

func (f *capacityPollerFixture) publishTargets(targets []core.DeploymentCapacityTarget) {
	f.targets.SendModify(func(inputs *capacityProbeSet) { inputs.targets = targets })
}

func (f *capacityPollerFixture) assertNoStart() {
	f.t.Helper()
	time.Sleep(time.Millisecond)
	if probe, ok, _ := f.started.TryRecv(); ok {
		f.t.Fatalf("a probe started: %+v", probe.target)
	}
}

func (f *capacityPollerFixture) nextStart() pendingCapacityProbe {
	f.t.Helper()
	probe, ok := f.started.Recv(context.Background())
	if !ok {
		f.t.Fatal("the started feed ended")
	}
	return probe
}

func (f *capacityPollerFixture) nextUpdate() capacityPollUpdate {
	f.t.Helper()
	update, ok := f.updates.Recv(context.Background())
	if !ok {
		f.t.Fatal("the poller's updates ended")
	}
	return update
}

func (f *capacityPollerFixture) assertNoUpdate(message string) {
	f.t.Helper()
	if update, ok, _ := f.updates.TryRecv(); ok {
		f.t.Fatalf("%s: %+v", message, update)
	}
}

func (p pendingCapacityProbe) finishWith(result capacityProbeResult) {
	if !p.finish.Send(result) {
		panic("the probe's receiver is gone")
	}
}

// capacityTarget is this machine when id is "local", otherwise an SSH host.
func capacityTarget(id string) core.DeploymentCapacityTarget {
	target := core.DeploymentCapacityTarget{
		ID:        id,
		Host:      id,
		TargetIDs: []string{id},
		Kind:      core.DeploymentCapacityKindHost,
		Local:     id == "local",
		Probes:    []core.CommandSpec{},
	}
	if !target.Local {
		target.Probes = append(target.Probes, core.NewCommandSpec("probe", nil).WithSSHDestination("mj@"+id))
	}
	return target
}

func requireSameTarget(t *testing.T, got, want core.DeploymentCapacityTarget) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("target = %+v, want %+v", got, want)
	}
}

func TestARefreshRequestIsAnsweredOnlyByAProbeThatStartedAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		target := capacityTarget("local")
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		// A scheduled probe is already running when Refresh rebuilds the paths.
		running := fixture.nextStart()
		target.LocalStoragePaths = []string{"new-cache-filesystem"}
		fixture.targets.SendReplace(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}, refreshGeneration: 1})
		fixture.assertNoStart()
		running.finishWith(capacityProbeResult{})
		// A result for obsolete paths cannot answer the request. The poller
		// starts the follow-up immediately, with the new paths.
		followUp := fixture.nextStart()
		requireSameTarget(t, followUp.target, target)
		fixture.assertNoUpdate("a result for obsolete paths was published")
		// A second refresh keeps the same paths but still requires a new sample.
		fixture.targets.SendModify(func(inputs *capacityProbeSet) { inputs.refreshGeneration = 2 })
		fixture.assertNoStart()
		followUp.finishWith(capacityProbeResult{})
		if got := fixture.nextUpdate().RefreshGeneration; got != 1 {
			t.Fatalf("refresh generation = %d, want 1", got)
		}
		fixture.nextStart().finishWith(capacityProbeResult{})
		if got := fixture.nextUpdate().RefreshGeneration; got != 2 {
			t.Fatalf("refresh generation = %d, want 2", got)
		}
		fixture.assertNoStart()
	})
}

// Hard-won: 2d2476348: a disk-full wake could start a probe with obsolete inputs.
func TestCapacityCoReadyDiskWakeAndRefreshUseTheLatestPaths(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Let the runtime choose either ready branch. The first probe must use
		// the new definitions regardless of which branch wins.
		for range 32 {
			fixture := newCapacityPollerFixture(t)
			target := capacityTarget("local")
			fixture.publishTargets([]core.DeploymentCapacityTarget{target})
			fixture.nextStart().finishWith(capacityProbeResult{})
			fixture.nextUpdate()

			target.LocalStoragePaths = []string{"new-cache-filesystem"}
			fixture.targets.SendReplace(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}, refreshGeneration: 1})
			fixture.reports.Add("local")
			refreshed := fixture.nextStart()
			requireSameTarget(t, refreshed.target, target)
			refreshed.finishWith(capacityProbeResult{})
			if got := fixture.nextUpdate().RefreshGeneration; got != 1 {
				t.Fatalf("refresh generation = %d, want 1", got)
			}
			fixture.close()
			synctest.Wait()
		}
	})
}

func TestCapacitySamplesFollowTimerAndManualRefreshNotUnchangedPublications(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		targets := []core.DeploymentCapacityTarget{capacityTarget("local")}
		fixture.publishTargets(targets)
		fixture.nextStart().finishWith(capacityProbeResult{})
		if update := fixture.nextUpdate(); update.Result.Err != nil {
			t.Fatalf("probe failed: %v", update.Result.Err)
		}

		fixture.publishTargets(targets)
		fixture.assertNoStart()
		time.Sleep(29 * time.Second)
		fixture.assertNoStart()
		time.Sleep(time.Second)
		fixture.nextStart().finishWith(capacityProbeResult{})
		if update := fixture.nextUpdate(); update.Result.Err != nil {
			t.Fatalf("probe failed: %v", update.Result.Err)
		}

		fixture.targets.SendModify(func(inputs *capacityProbeSet) { inputs.refreshGeneration = 1 })
		fixture.nextStart().finishWith(capacityProbeResult{})
		if update := fixture.nextUpdate(); update.Result.Err != nil {
			t.Fatalf("probe failed: %v", update.Result.Err)
		}
		fixture.assertNoStart()
	})
}

func TestCapacityBusyTargetsCoalesceRequestsWithoutBlockingOtherTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		firstTarget := capacityTarget("first")
		fixture.publishTargets([]core.DeploymentCapacityTarget{firstTarget})
		first := fixture.nextStart()
		fixture.publishTargets([]core.DeploymentCapacityTarget{firstTarget, capacityTarget("second")})
		second := fixture.nextStart()
		if second.target.ID != "second" {
			t.Fatalf("second target = %q", second.target.ID)
		}

		fixture.reports.Add("first")
		fixture.reports.Add("second")
		fixture.assertNoStart()
		time.Sleep(CapacityPollInterval)
		fixture.assertNoStart()
		first.finishWith(capacityProbeResult{})
		second.finishWith(capacityProbeResult{})
		for range 2 {
			if update := fixture.nextUpdate(); update.Result.Err != nil {
				t.Fatalf("probe failed: %v", update.Result.Err)
			}
		}
		fixture.assertNoStart()
	})
}

func TestCapacityChangedTargetsGetOneFollowUpAndRemovedResultsAreDiscarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		target := capacityTarget("local")
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		first := fixture.nextStart()
		target.Host = "new-host"
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		fixture.assertNoStart()
		first.finishWith(capacityProbeResult{})
		changed := fixture.nextStart()
		requireSameTarget(t, changed.target, target)
		fixture.assertNoUpdate("old configuration result escaped")
		changed.finishWith(capacityProbeResult{err: errors.New("new host unavailable")})
		if err := fixture.nextUpdate().Result.Err; err == nil || !strings.Contains(err.Error(), "new host unavailable") {
			t.Fatalf("result error = %v", err)
		}

		fixture.reports.Add("local")
		removed := fixture.nextStart()
		fixture.publishTargets(nil)
		fixture.assertNoStart()
		removed.finishWith(capacityProbeResult{})
		time.Sleep(time.Millisecond)
		fixture.assertNoUpdate("a removed target's result was published")
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		last := fixture.nextStart()
		fixture.updates.Close()
		<-last.finish.Closed()
	})
}

func TestCapacityProbePanicIsHeldUntilTheTargetOrRefreshChanges(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		var panicking atomic.Bool
		panicking.Store(true)
		targetsTx, reports, updates := spawnCapacityPollerWith(func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
			calls.Add(1)
			if panicking.Swap(false) {
				panic("test capacity probe panic")
			}
			return core.DeploymentCapacityUsage{}, false, nil
		})
		t.Cleanup(func() {
			targetsTx.Close()
			updates.Close()
		})
		target := capacityTarget("local")
		publish := func(targets []core.DeploymentCapacityTarget, generation uint64) {
			targetsTx.SendModify(func(inputs *capacityProbeSet) {
				inputs.targets = targets
				inputs.refreshGeneration = generation
			})
		}
		expectFailure := func(generation uint64) {
			t.Helper()
			update, ok := updates.Recv(context.Background())
			if !ok {
				t.Fatal("the poller's updates ended")
			}
			if update.target.ID != "local" {
				t.Fatalf("failed target = %q", update.target.ID)
			}
			if update.Result.Err == nil || !strings.Contains(update.Result.Err.Error(), "test capacity probe panic") {
				t.Fatalf("result error = %v", update.Result.Err)
			}
			if update.RefreshGeneration != generation {
				t.Fatalf("refresh generation = %d, want %d", update.RefreshGeneration, generation)
			}
		}
		errorLogs := func() int { return strings.Count(logs.String(), "level=ERROR msg=\"capacity probe task panicked\"") }

		publish([]core.DeploymentCapacityTarget{target}, 0)
		expectFailure(0)
		if got := errorLogs(); got != 1 {
			t.Fatalf("panic logged %d times, want 1: %s", got, logs.String())
		}
		// The same target and refresh generation neither rerun the probe nor
		// repeat the failure.
		reports.Add("local")
		time.Sleep(10 * time.Millisecond)
		if got := calls.Load(); got != 1 {
			t.Fatalf("unchanged target reran the panicked probe: %d calls", got)
		}
		if update, ok, _ := updates.TryRecv(); ok {
			t.Fatalf("unchanged target republished a result: %+v", update)
		}
		if got := errorLogs(); got != 1 {
			t.Fatalf("unchanged target repeated the panic log: %d", got)
		}
		// Dropping and re-adding the same target clears the held panic.
		publish(nil, 0)
		time.Sleep(time.Millisecond)
		publish([]core.DeploymentCapacityTarget{target}, 0)
		recovered, ok := updates.Recv(context.Background())
		if !ok {
			t.Fatal("the poller's updates ended")
		}
		if recovered.Result.Err != nil {
			t.Fatalf("retry after target returned failed: %v", recovered.Result.Err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls after re-adding target = %d, want 2", got)
		}
		if got := errorLogs(); got != 1 {
			t.Fatalf("re-adding target repeated the panic log: %d", got)
		}
		// A changed target identity admits one retry after a panic, and a
		// refresh request clears the panic held for that identity.
		panicking.Store(true)
		target.Host = "changed-host"
		publish([]core.DeploymentCapacityTarget{target}, 0)
		expectFailure(0)
		if got := errorLogs(); got != 2 {
			t.Fatalf("panic logs after a new target identity = %d, want 2", got)
		}
		publish([]core.DeploymentCapacityTarget{target}, 1)
		refreshed, ok := updates.Recv(context.Background())
		if !ok {
			t.Fatal("the poller's updates ended")
		}
		if refreshed.Result.Err != nil {
			t.Fatalf("the retry failed: %v", refreshed.Result.Err)
		}
		if got := errorLogs(); got != 2 {
			t.Fatalf("successful retry repeated the panic log: %d", got)
		}
		panicking.Store(true)
		target.Host = "changed-again"
		publish([]core.DeploymentCapacityTarget{target}, 1)
		expectFailure(1)
		target.Host = "changed-last"
		publish([]core.DeploymentCapacityTarget{target}, 1)
		recovered, ok = updates.Recv(context.Background())
		if !ok {
			t.Fatal("the poller's updates ended")
		}
		if recovered.Result.Err != nil {
			t.Fatalf("retry after a changed target failed: %v", recovered.Result.Err)
		}
		if got := calls.Load(); got != 6 {
			t.Fatalf("probe calls = %d, want 6", got)
		}
		if got := errorLogs(); got != 3 {
			t.Fatalf("panic logs = %d, want 3", got)
		}
	})
}

func TestFleetSubprobePanicCarriesAPanicDisposition(t *testing.T) {
	target := fleetTestTarget("one")
	_, _, err := collectCapacityWith(context.Background(), &target, func(context.Context, *core.CommandSpec) (core.CommandOutput, error) {
		panic("fleet subprobe boom")
	})
	panicInfo, ok := capacityProbePanicOf(err)
	if !ok {
		t.Fatalf("fleet subprobe panic = %v, want a panic disposition", err)
	}
	if panicInfo.timedOut || !strings.Contains(panicInfo.cause.Error(), "fleet subprobe boom") {
		t.Fatalf("panic disposition = %+v", panicInfo)
	}
}

func TestLocalCapacityJoinPrefersACompletedPanicOverCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	completed := core.Spawn(func() int { panic("join boom") })
	<-completed.Done()
	if _, err := joinLocalCapacitySample(completed, ctx); err == nil ||
		errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "join boom") {
		t.Fatalf("completed panic join error = %v", err)
	}
	blocked := make(chan struct{})
	pending := core.Spawn(func() int {
		<-blocked
		return 0
	})
	if _, err := joinLocalCapacitySample(pending, ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled pending join error = %v, want context canceled", err)
	}
	close(blocked)
	if _, err := pending.Join(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCapacityResultsAreRevalidatedAfterOutputBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		targets := make([]core.DeploymentCapacityTarget, 0, 65)
		for id := range 65 {
			targets = append(targets, capacityTarget(fmt.Sprint(id)))
		}
		fixture.publishTargets(targets)
		pending := make([]pendingCapacityProbe, 0, 65)
		for range 65 {
			pending = append(pending, fixture.nextStart())
		}
		last := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		lastID := last.target.ID
		for _, probe := range pending {
			probe.finishWith(capacityProbeResult{})
		}
		fixture.assertNoStart()
		if got := fixture.updates.Len(); got != 64 {
			t.Fatalf("queued updates = %d, want 64", got)
		}
		last.finishWith(capacityProbeResult{})
		fixture.assertNoStart()

		for index := range targets {
			if targets[index].ID == lastID {
				targets[index].Host = "changed"
				break
			}
		}
		fixture.publishTargets(targets)
		for range 64 {
			if update := fixture.nextUpdate(); update.target.ID == lastID {
				t.Fatalf("the blocked result escaped: %q", update.target.ID)
			}
		}
		changed := fixture.nextStart()
		if changed.target.ID != lastID {
			t.Fatalf("follow-up target = %q, want %q", changed.target.ID, lastID)
		}
		if changed.target.Host != "changed" {
			t.Fatalf("follow-up host = %q", changed.target.Host)
		}
		fixture.assertNoUpdate("stale blocked result escaped")
		changed.finishWith(capacityProbeResult{})
		if got := fixture.nextUpdate().target.ID; got != lastID {
			t.Fatalf("update target = %q, want %q", got, lastID)
		}
		fixture.assertNoStart()
	})
}

// Launch finding R3-5: while SSH-bare sessions were starting, the capacity
// probe was refused a session on a shared connection ("Session open refused
// by peer", MaxSessions) and failed without a retry, where the relay and
// every executor-run ssh command retry. The command never ran, so it is
// retried; a probe that fails for its own reasons is not.
//
// Hard-won: 1b36c736: SSH MaxSessions refusal abandoned capacity probing for the session
func TestACapacityProbeRefusedASharedSessionIsRetried(t *testing.T) {
	delay := 5 * time.Millisecond
	core.SetSSHRetryBackoffForTest(&delay)
	t.Cleanup(func() { core.SetSSHRetryBackoffForTest(nil) })
	directory := t.TempDir()
	// The probe a deployment host runs is a POSIX script; this host runs it
	// with its own POSIX shell (on Windows, Git's).
	shell, err := core.POSIXShell()
	requireNoError(t, err)
	probe := func(name, refusal string, exit int) (core.CommandSpec, string) {
		counter := filepath.Join(directory, name)
		script := fmt.Sprintf(`
count=$(cat %[1]s 2>/dev/null || echo 0)
echo $((count + 1)) > %[1]s
if [ "$count" -eq 0 ]; then
  echo '%[2]s' >&2
  exit %[3]d
fi
echo sampled
`, core.PosixQuote(counter), refusal, exit)
		command := core.NewCommandSpec(shell, []string{"-c", script}).
			WithSSHDestination("ubuntu@203.0.113.9").
			WithPurpose("sample deployment host capacity")
		return command, counter
	}
	attempts := func(counter string) string {
		contents, err := os.ReadFile(counter)
		requireNoError(t, err)
		return strings.TrimSpace(string(contents))
	}

	command, counter := probe(
		"refused",
		"mux_client_request_session: session request failed: Session open refused by peer",
		255,
	)
	output, err := executeResourceCommand(context.Background(), &command)
	if err != nil {
		t.Fatalf("a refused session is retried, not reported as a failed probe: %v", err)
	}
	if string(output.Stdout) != "sampled\n" {
		t.Fatalf("stdout = %q", output.Stdout)
	}
	if got := attempts(counter); got != "2" {
		t.Fatalf("attempts = %s, want 2", got)
	}

	command, counter = probe("broken", "sh: free: not found", 1)
	if _, err := executeResourceCommand(context.Background(), &command); err == nil {
		t.Fatal("a probe that fails by itself is reported")
	}
	if got := attempts(counter); got != "1" {
		t.Fatalf("attempts = %s, want 1", got)
	}
}

// A probe stopped while its child runs returns only once that child has
// ended. The child here outlives its kill: it goes on until the test lets it
// end, as a process does that the kernel has yet to reap.
func TestAStoppedResourceProbeReturnsAfterItsChildHasEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serving, killed, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		registration := targets.RegisterInProcessProxy("held-resource-probe", func(_ func(string) (string, bool), _ io.Reader, _, _ io.Writer, kill <-chan struct{}) {
			close(serving)
			<-kill
			close(killed)
			<-release
		})
		defer registration.Unregister()
		ended := false
		defer func() {
			if !ended {
				close(release)
			}
		}()
		command := core.NewCommandSpec("held-resource-probe", nil).WithPurpose("sample deployment host capacity")
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		returned := make(chan error, 1)
		go func() {
			_, _, err := runResourceCommand(ctx, &command, &core.SshWalk{})
			returned <- err
		}()
		<-serving
		stop()
		<-killed
		synctest.Wait()
		select {
		case err := <-returned:
			t.Fatalf("a stopped probe returned (%v) while its child was still running", err)
		default:
		}
		close(release)
		ended = true
		if err := <-returned; !errors.Is(err, context.Canceled) {
			t.Fatalf("a stopped probe reports %v, want its context's cancellation", err)
		}
		if running := registration.Running(); running != 0 {
			t.Fatalf("%d probe children still run after the probe returned", running)
		}
	})
}

func TestCapacityTimeoutRetainsBlockingSampleUntilItExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		finish := make(chan struct{})
		defer close(finish)
		sample := core.Spawn(func() async.Result[core.DeploymentCapacityUsage] {
			usage, err := collectLocalCapacityWith(context.Background(), func() (core.DeploymentCapacityUsage, error) {
				close(started)
				// Closing finish on a test failure also releases this goroutine.
				if _, ok := <-finish; !ok {
					return core.DeploymentCapacityUsage{}, errors.New("test sample was cancelled")
				}
				cpu := uint8(10)
				return core.DeploymentCapacityUsage{
					CPUPercent:       &cpu,
					MemoryUsedBytes:  1,
					MemoryTotalBytes: 2,
					LogicalCores:     4,
					Storage:          []core.HostStorageSample{},
				}, nil
			})
			return async.Result[core.DeploymentCapacityUsage]{Value: usage, Err: err}
		})
		<-started
		time.Sleep(resourcePollTimeout + time.Second)
		synctest.Wait()
		select {
		case <-sample.Done():
			t.Fatal("timeout released a still-running blocking sample")
		default:
		}
		finish <- struct{}{}
		result, err := sample.Join(context.Background())
		requireNoError(t, err)
		if result.Err == nil || !strings.Contains(result.Err.Error(), "timed out") {
			t.Fatalf("result error = %v, want a timeout", result.Err)
		}
	})
}

func TestCapacitySessionPathsPreserveCadenceAndInflightRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		target := capacityTarget("host")
		target.StableIdentity = &core.HostCapacityIdentity{
			Connections:        []core.HostCapacityConnection{},
			LocalTemplatePaths: []string{"/template"},
		}
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		initial := fixture.nextStart()
		initial.finishWith(capacityProbeResult{})
		fixture.nextUpdate()

		target.LocalStoragePaths = append(append([]string{}, target.LocalStoragePaths...), "/session-one")
		target.Probes = append(append([]core.CommandSpec{}, target.Probes...), core.NewCommandSpec("session-one", []string{}))
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		fixture.assertNoStart()
		time.Sleep(30 * time.Second)
		periodic := fixture.nextStart()
		requireSameTarget(t, periodic.target, target)

		target.LocalStoragePaths = append(append([]string{}, target.LocalStoragePaths...), "/session-two")
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		fixture.assertNoStart()
		periodic.finishWith(capacityProbeResult{})
		if update := fixture.nextUpdate(); update.Result.Err != nil {
			t.Fatalf("probe failed: %v", update.Result.Err)
		}
		fixture.assertNoStart()

		fixture.reports.Add("host")
		old := fixture.nextStart()
		requireSameTarget(t, old.target, target)
		fixture.targets.SendModify(func(inputs *capacityProbeSet) { inputs.refreshGeneration = 1 })
		fixture.assertNoStart()
		target.LocalStoragePaths = append(append([]string{}, target.LocalStoragePaths...), "/session-three")
		target.Probes = append(append([]core.CommandSpec{}, target.Probes...), core.NewCommandSpec("session-three", []string{}))
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		fixture.assertNoStart()
		old.finishWith(capacityProbeResult{})
		if got := fixture.nextUpdate().RefreshGeneration; got != 0 {
			t.Fatalf("refresh generation = %d, want 0", got)
		}
		followUp := fixture.nextStart()
		requireSameTarget(t, followUp.target, target)
		followUp.finishWith(capacityProbeResult{})
		if got := fixture.nextUpdate().RefreshGeneration; got != 1 {
			t.Fatalf("refresh generation = %d, want 1", got)
		}
		fixture.assertNoStart()

		// A changed template starts immediately when idle.
		identity := *target.StableIdentity
		identity.LocalTemplatePaths = append(append([]string{}, identity.LocalTemplatePaths...), "/new-template")
		target.StableIdentity = &identity
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		obsolete := fixture.nextStart()
		newer := *target.StableIdentity
		newer.LocalTemplatePaths = append(append([]string{}, newer.LocalTemplatePaths...), "/newer-template")
		target.StableIdentity = &newer
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		fixture.assertNoStart()
		obsolete.finishWith(capacityProbeResult{})
		replacement := fixture.nextStart()
		requireSameTarget(t, replacement.target, target)
		fixture.assertNoUpdate("a result for the obsolete template escaped")
		replacement.finishWith(capacityProbeResult{})
		requireSameTarget(t, fixture.nextUpdate().target, target)
		fixture.assertNoStart()
	})
}

func TestCapacitySessionPathPublicationDuringBackpressureKeepsRefreshFollowup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCapacityPollerFixture(t)
		target := capacityTarget("host")
		target.StableIdentity = &core.HostCapacityIdentity{
			Connections:        []core.HostCapacityConnection{},
			LocalTemplatePaths: []string{"/template"},
		}
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		// Fill the poller's 64-entry output channel, leaving the next completion
		// waiting on reserve() so its latest watch value is read after publication.
		for index := range 64 {
			if index != 0 {
				fixture.reports.Add("host")
			}
			fixture.nextStart().finishWith(capacityProbeResult{})
			fixture.assertNoStart()
		}
		if got := fixture.updates.Len(); got != 64 {
			t.Fatalf("queued updates = %d, want 64", got)
		}
		fixture.reports.Add("host")
		old := fixture.nextStart()
		fixture.targets.SendModify(func(inputs *capacityProbeSet) { inputs.refreshGeneration = 1 })
		fixture.assertNoStart()
		old.finishWith(capacityProbeResult{})
		fixture.assertNoStart()
		target.LocalStoragePaths = append(append([]string{}, target.LocalStoragePaths...), "/newest-session")
		fixture.publishTargets([]core.DeploymentCapacityTarget{target})
		for range 64 {
			fixture.nextUpdate()
		}
		if got := fixture.nextUpdate().RefreshGeneration; got != 0 {
			t.Fatalf("refresh generation = %d, want 0", got)
		}
		followUp := fixture.nextStart()
		requireSameTarget(t, followUp.target, target)
		followUp.finishWith(capacityProbeResult{})
		if got := fixture.nextUpdate().RefreshGeneration; got != 1 {
			t.Fatalf("refresh generation = %d, want 1", got)
		}
		fixture.assertNoStart()
	})
}

// outageFixture runs the poller over hosts that answer or fail after delay.
type outageFixture struct {
	t       *testing.T
	probes  *capacityProbeState
	targets *async.WatchSender[capacityProbeSet]
	reports *targets.FullHostReports
	began   time.Time
	// mu guards what the probes share with the test, including logs.
	mu       sync.Mutex
	delay    time.Duration
	failures map[string]string
	starts   map[string][]int
	logs     bytes.Buffer
}

func newOutageFixture(t *testing.T) *outageFixture {
	f := &outageFixture{t: t, probes: newCapacityProbeState(), began: time.Now(), failures: map[string]string{}, starts: map[string][]int{}}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug})))
	targets, reports, updates := spawnCapacityPollerWithState(func(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		f.mu.Lock()
		f.starts[target.ID] = append(f.starts[target.ID], int(time.Since(f.began)/time.Second))
		text, delay := f.failures[target.ID], f.delay
		f.mu.Unlock()
		time.Sleep(delay)
		// The local sampler has log lines of its own, which must not repeat
		// the poller's report.
		usage, err := collectLocalCapacityWith(ctx, func() (core.DeploymentCapacityUsage, error) {
			if text != "" {
				return core.DeploymentCapacityUsage{}, errors.New(text)
			}
			return core.DeploymentCapacityUsage{}, nil
		})
		return usage, err == nil, err
	}, f.probes)
	f.targets, f.reports = targets, reports
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for {
			if _, ok := updates.Recv(ctx); !ok {
				return
			}
		}
	}()
	t.Cleanup(func() {
		stop()
		targets.Close()
		synctest.Wait()
		slog.SetDefault(previous)
	})
	return f
}

// Write takes the log lines.
func (f *outageFixture) Write(line []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs.Write(line)
}

// takeLogs is what was logged since the last call.
func (f *outageFixture) takeLogs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	defer f.logs.Reset()
	return f.logs.String()
}

// fail makes host's probes fail with text, or succeed when text is empty.
func (f *outageFixture) fail(host, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[host] = text
}

func (f *outageFixture) publish(generation uint64, targets ...core.DeploymentCapacityTarget) {
	f.targets.SendReplace(capacityProbeSet{targets: targets, refreshGeneration: generation})
	synctest.Wait()
}

// at runs the poller until just after second.
func (f *outageFixture) at(second int) {
	time.Sleep(time.Until(f.began.Add(time.Duration(second)*time.Second + time.Millisecond)))
	synctest.Wait()
}

func (f *outageFixture) expectStarts(when, host string, want ...int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.starts[host]; !reflect.DeepEqual(got, want) {
		f.t.Fatalf("%s: %s was probed at %v, want %v", when, host, got, want)
	}
	f.starts[host] = nil
}

func (f *outageFixture) expectLogs(when, logs string, want ...string) {
	f.t.Helper()
	var got []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=INFO") {
			fields := strings.SplitN(line, " ", 3)
			got = append(got, fields[1]+" "+fields[2])
		}
	}
	if len(got) != len(want) {
		f.t.Fatalf("%s: logged %q, want %q", when, got, want)
	}
	for index := range want {
		if !strings.HasPrefix(got[index], want[index]) {
			f.t.Fatalf("%s: logged %q, want %q", when, got[index], want[index])
		}
	}
}

// Hard-won: #2427: an offline host was probed and warned about every 30 seconds.
func TestAnOfflineHostIsReportedOnceAndProbedLessOften(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOutageFixture(t)
		f.fail("offline", "no route to host")
		f.publish(0, capacityTarget("offline"), capacityTarget("healthy"))
		f.at(450)
		var every []int
		for second := 0; second <= 450; second += 30 {
			every = append(every, second)
		}
		f.expectStarts("offline", "offline", 0, 30, 90, 210, 450)
		f.expectStarts("offline", "healthy", every...)
		logs := f.takeLogs()
		if got := strings.Count(logs, `level=DEBUG msg="capacity probe failed" target_id=offline`); got != 4 {
			t.Fatalf("repeated failures logged at DEBUG %d times, want 4", got)
		}
		f.expectLogs("offline", logs, `level=WARN msg="capacity probe failed" target_id=offline error="no route to host"`)

		f.fail("offline", "connection timed out")
		f.at(930)
		f.fail("offline", "no route to host")
		f.at(3630)
		f.expectStarts("the wait stops growing", "offline", 930, 1830, 2730, 3630)
		f.expectLogs("a new error, then one already reported", f.takeLogs(), `level=WARN msg="capacity probe failed" target_id=offline error="connection timed out"`)

		f.fail("offline", "")
		f.at(4590)
		f.expectStarts("recovery", "offline", 4530, 4560, 4590)
		f.expectLogs("recovery", f.takeLogs(), `level=INFO msg="capacity probe answered again" target_id=offline outage_ms=4530000`)
		f.fail("offline", "no route to host")
		f.at(4710)
		f.expectStarts("a second outage", "offline", 4620, 4650, 4710)
		f.expectLogs("a second outage", f.takeLogs(), `level=WARN msg="capacity probe failed" target_id=offline error="no route to host"`)
	})
}

func TestAnOfflineHostsWaitEndsWhenItsInputsChangeOrSomeoneAsks(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(f *outageFixture, target core.DeploymentCapacityTarget)
		want []int
		logs int
	}{
		{"refresh", func(f *outageFixture, target core.DeploymentCapacityTarget) { f.publish(1, target) }, []int{220, 240, 300, 420}, 0},
		{"changed connection", func(f *outageFixture, target core.DeploymentCapacityTarget) {
			target.StableIdentity = &core.HostCapacityIdentity{Connections: []core.HostCapacityConnection{
				{SSH: core.SshTarget{Destination: "offline", SSHArgs: []string{"-p", "2222"}}},
			}}
			f.publish(0, target)
		}, []int{220, 240, 300, 420}, 1},
		{"launch", func(f *outageFixture, target core.DeploymentCapacityTarget) { f.probes.restartWait(target.ID) }, []int{240, 270, 330, 450}, 0},
		{"removed and added again", func(f *outageFixture, target core.DeploymentCapacityTarget) {
			f.publish(0)
			if len(f.probes.outages) != 0 {
				f.t.Fatalf("a removed host kept %d outages", len(f.probes.outages))
			}
			f.publish(0, target)
		}, []int{220, 240, 300, 420}, 1},
		{"disk full", func(f *outageFixture, target core.DeploymentCapacityTarget) {
			f.reports.Add("offline")
			synctest.Wait()
		}, []int{220, 450}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOutageFixture(t)
				target := capacityTarget("offline")
				target.StableIdentity = &core.HostCapacityIdentity{Connections: []core.HostCapacityConnection{
					{SSH: core.SshTarget{Destination: "offline"}},
				}}
				f.fail("offline", "no route to host")
				f.publish(0, target)
				f.at(219)
				time.Sleep(time.Second)
				f.expectStarts("before", "offline", 0, 30, 90, 210)
				f.takeLogs()
				tc.act(f, target)
				f.at(450)
				f.expectStarts("after", "offline", tc.want...)
				logs := f.takeLogs()
				if got := strings.Count(logs, "level=WARN"); got != tc.logs {
					t.Fatalf("warned %d times, want %d: %s", got, tc.logs, logs)
				}
			})
		})
	}
}

// A path on a mount that stops answering hangs `df`, which only the probe's
// deadline ends. The host's CPU and memory are measured apart from its free
// space, so the hang costs the host its storage reading and nothing else.
func TestAHangingStoragePathKeepsAnSSHHostsCPUAndMemory(t *testing.T) {
	isolateTestStore(t)
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build.example"}},
	}
	state := core.NewStateState()
	probed := targets.DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
	index := slices.IndexFunc(probed, func(target core.DeploymentCapacityTarget) bool { return !target.Local })
	if index < 0 {
		t.Fatalf("no SSH host among %+v", probed)
	}
	host := probed[index]
	synctest.Test(t, func(t *testing.T) {
		// What the host prints: `df` waits on the unanswering mount until
		// the probe is stopped, as runResourceCommand reports a deadline.
		run := func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
			if strings.Contains(strings.Join(command.Args, " "), "df -Pk") {
				<-ctx.Done()
				return core.CommandOutput{}, fmt.Errorf("wait for %s: deadline has elapsed", command.Purpose)
			}
			return core.CommandOutput{Stdout: []byte("cpu.percent=30\nmemory.current=1000\nmemory.max=4000\nlogical.cores=8\n")}, nil
		}
		probes := newCapacityProbeState()
		usage, found, err := probes.sampleTargetWith(context.Background(), host, run)
		if err != nil || !found {
			t.Fatalf("the host's CPU and memory were lost with its storage: found=%t err=%v", found, err)
		}
		if usage.CPUPercent == nil || *usage.CPUPercent != 30 || usage.MemoryTotalBytes != 4000 || usage.LogicalCores != 8 {
			t.Fatalf("usage = %+v", usage)
		}
		if len(usage.Storage) != 0 {
			t.Fatalf("a storage probe that did not answer measured %+v", usage.Storage)
		}

		// The same host's storage, when every path answers.
		answering := func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
			if strings.Contains(strings.Join(command.Args, " "), "df -Pk") {
				return core.CommandOutput{Stdout: []byte("home=/home/build\nstorage=500\t1000\t400\t/\t/home/build/.cache/mjolnir\n")}, nil
			}
			return run(ctx, command)
		}
		usage, found, err = probes.sampleTargetWith(context.Background(), host, answering)
		if err != nil || !found || usage.CPUPercent == nil {
			t.Fatalf("found=%t err=%v usage=%+v", found, err, usage)
		}
		if len(usage.Storage) != 1 || usage.Storage[0].Host != "build.example" || len(usage.Storage[0].Filesystems) != 1 {
			t.Fatalf("storage = %+v", usage.Storage)
		}
	})
}

func TestAFailingLocalFreeSpaceProbeIsReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOutageFixture(t)
		local := &core.DeploymentCapacityTarget{ID: core.LocalCapacityHostID, Host: "local", Local: true, Kind: core.DeploymentCapacityKindHost}
		for range 3 {
			f.probes.settleFreeSpace(local, nil, errors.New("deadline has elapsed"), true)
		}
		f.expectLogs("failing", f.takeLogs(), `level=WARN msg="free-space probe failed" target_id=local error="deadline has elapsed"`)
		f.probes.settleFreeSpace(local, nil, nil, true)
		f.probes.settleFreeSpace(local, nil, nil, true)
		f.expectLogs("recovery", f.takeLogs(), `level=INFO msg="free-space probe answered again" target_id=local`)
		f.probes.settleFreeSpace(local, nil, errors.New("deadline has elapsed"), true)
		f.expectLogs("failing again", f.takeLogs(), `level=WARN msg="free-space probe failed" target_id=local error="deadline has elapsed"`)
	})
}

// sshStorageFixture runs the poller over one SSH host through
// sampleTargetWith, with a host whose free-space probe answers or hangs on a
// mount that stopped answering, and records what the poller publishes as the
// capacity service does.
type sshStorageFixture struct {
	t       *testing.T
	probes  *capacityProbeState
	targets *async.WatchSender[capacityProbeSet]
	reports *targets.FullHostReports
	states  *async.WatchReceiver[capacityReadings]
	run     capacityResourceRunner
	began   time.Time
	// mu guards what the probes share with the test, including logs.
	mu    sync.Mutex
	hangs bool
	// capacityFails is the capacity probe's error, empty when it answers.
	capacityFails string
	starts        map[string][]int
	logs          bytes.Buffer
}

const sshStorageHost = "build.example"

// sshStorageConnection is the connection of the one probe sshStorageTarget
// builds.
var sshStorageConnection = core.StorageConnectionOf(&core.SshTarget{Destination: sshStorageHost, SSHArgs: []string{}})

// fleetConnection is the connection of a fleet instance's probe, as the fleet
// fixture builds it.
func fleetConnection(host string) string {
	return core.StorageConnectionOf(&core.SshTarget{Destination: "ubuntu@" + host})
}

// probeConnection is the connection of host's storage probe through
// destination.
func probeConnection(t *testing.T, host core.DeploymentCapacityTarget, destination string) string {
	t.Helper()
	for index := range host.StorageProbes {
		if *host.StorageProbes[index].SSHDestination == destination {
			return host.StorageProbes[index].StorageConnection()
		}
	}
	t.Fatalf("no storage probe through %s", destination)
	return ""
}

func newSSHStorageFixture(t *testing.T) *sshStorageFixture {
	f := &sshStorageFixture{t: t, probes: newCapacityProbeState(), began: time.Now(), starts: map[string][]int{}}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug})))
	f.run = func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
		storage := strings.Contains(strings.Join(command.Args, " "), "df -Pk")
		kind := "capacity"
		if storage {
			kind = "storage"
		}
		f.mu.Lock()
		f.starts[kind] = append(f.starts[kind], int(time.Since(f.began)/time.Second))
		hangs, capacityFails := f.hangs, f.capacityFails
		f.mu.Unlock()
		switch {
		case !storage && capacityFails != "":
			return core.CommandOutput{}, errors.New(capacityFails)
		case !storage:
			return core.CommandOutput{Stdout: []byte("cpu.percent=30\nmemory.current=1000\nmemory.max=4000\nlogical.cores=8\n")}, nil
		case hangs:
			<-ctx.Done()
			return core.CommandOutput{}, ctx.Err()
		default:
			return core.CommandOutput{Stdout: []byte("home=/home/build\nstorage=500\t1000\t400\t/\t/home/build/.cache/mjolnir\n")}, nil
		}
	}
	targetsTx, reports, updates := spawnCapacityPollerWithState(func(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		return f.probes.sampleTargetWith(ctx, target, f.run)
	}, f.probes)
	statesTx, statesRx := async.NewWatch(capacityReadings{})
	f.targets, f.reports, f.states = targetsTx, reports, statesRx
	detach := targets.AttachRefresh(reports)
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for {
			update, ok := updates.Recv(ctx)
			if !ok {
				return
			}
			recordCapacityUpdate(statesTx, &update)
		}
	}()
	t.Cleanup(func() {
		detach()
		stop()
		targetsTx.Close()
		synctest.Wait()
		slog.SetDefault(previous)
	})
	return f
}

// sshStorageTarget is the host as DeploymentCapacityTargets builds it,
// measuring paths. A host no configured target reaches has no targets and
// gets storage probes only.
func sshStorageTarget(covered bool, paths ...string) core.DeploymentCapacityTarget {
	ssh := core.SshTarget{Destination: sshStorageHost, SSHArgs: []string{}}
	target := core.DeploymentCapacityTarget{
		ID: core.SSHCapacityHostID(sshStorageHost), Host: sshStorageHost, Kind: core.DeploymentCapacityKindHost, TargetIDs: []string{},
		StableIdentity: &core.HostCapacityIdentity{Connections: []core.HostCapacityConnection{{SSH: ssh}}, LocalTemplatePaths: []string{}},
		Probes:         []core.CommandSpec{}, LocalStoragePaths: []string{},
		StorageProbes: []core.CommandSpec{targets.SSHHostStorageCommand(&ssh, paths)},
	}
	if covered {
		target.TargetIDs = []string{"build"}
		target.Probes = []core.CommandSpec{targets.SSHHostCapacityCommand(&ssh)}
	}
	return target
}

func (f *sshStorageFixture) Write(line []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs.Write(line)
}

func (f *sshStorageFixture) takeLogs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	defer f.logs.Reset()
	return f.logs.String()
}

func (f *sshStorageFixture) hang(hangs bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hangs = hangs
}

func (f *sshStorageFixture) failCapacity(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.capacityFails = text
}

func (f *sshStorageFixture) publish(generation uint64, target core.DeploymentCapacityTarget) {
	f.targets.SendReplace(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}, refreshGeneration: generation})
	synctest.Wait()
}

func (f *sshStorageFixture) at(second int) {
	time.Sleep(time.Until(f.began.Add(time.Duration(second)*time.Second + time.Millisecond)))
	synctest.Wait()
}

func (f *sshStorageFixture) expectStarts(when, kind string, want ...int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.starts[kind]; !slices.Equal(got, want) {
		f.t.Fatalf("%s: the %s probe ran at %v, want %v", when, kind, got, want)
	}
	f.starts[kind] = nil
}

func (f *sshStorageFixture) reading() core.TargetCapacityState {
	return f.states.Borrow()[core.SSHCapacityHostID(sshStorageHost)].latest
}

func everyRound(from, to int) []int {
	var rounds []int
	for second := from; second <= to; second += 30 {
		rounds = append(rounds, second)
	}
	return rounds
}

// A `df` that hangs on a mount that stopped answering can outlive the probe on
// the host, so a failing free-space probe waits longer between timer rounds,
// as an offline host does, while CPU and memory keep every round. A launch
// reads CPU and memory without waiting on the storage at all.
func TestAHungFreeSpaceProbeWaitsLongerWhileCPUAndMemoryKeepTheirRounds(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		f := newSSHStorageFixture(t)
		f.hang(true)
		host := sshStorageTarget(true, ".cache/mjolnir")
		f.publish(0, host)
		f.at(450)
		f.expectStarts("hung", "capacity", everyRound(0, 450)...)
		f.expectStarts("hung", "storage", 0, 30, 90, 210, 450)
		logs := f.takeLogs()
		if !strings.Contains(logs, `level=WARN msg="free-space probe failed" target_id=ssh:build.example error="free-space probe timed out: deadline has elapsed" retry_in_ms=30000`) ||
			strings.Count(logs, "level=WARN") != 1 || strings.Contains(logs, `msg="capacity probe failed"`) {
			t.Fatalf("logs:\n%s", logs)
		}
		if reading := f.reading(); reading.ProbeError != nil || reading.Usage == nil || reading.Usage.CPUPercent == nil || *reading.Usage.CPUPercent != 30 {
			t.Fatalf("the host's CPU and memory were not published: %+v", reading)
		}

		feed := capacityFeed{collect: func(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
			return f.probes.sampleTargetWith(ctx, target, f.run)
		}}
		usage, found, err := feed.sample(context.Background(), host)
		if err != nil || !found || usage.MemoryTotalBytes != 4000 {
			t.Fatalf("a launch's sample: found=%t err=%v usage=%+v", found, err, usage)
		}
		f.expectStarts("a launch", "storage")
	})
}

func TestAHungFreeSpaceProbesWaitEndsWhenItsInputsChangeOrItAnswers(t *testing.T) {
	// The probe from 210 hangs on storage until 225; a probe that runs at
	// 240 hangs until 255.
	for _, tc := range []struct {
		name     string
		at       int
		act      func(f *sshStorageFixture)
		storage  []int
		capacity []int
	}{
		// The probe at 230 is still measuring at 240, so that round passes.
		{"refresh", 230, func(f *sshStorageFixture) { f.publish(1, sshStorageTarget(true, ".cache/mjolnir")) },
			[]int{230, 270, 330, 450}, append([]int{230}, everyRound(270, 450)...)},
		{"disk full", 230, func(f *sshStorageFixture) {
			f.reports.Add(sshStorageHost)
			synctest.Wait()
		}, []int{230, 270, 330, 450}, append([]int{230}, everyRound(270, 450)...)},
		// A report the probe running at 220 cannot answer is answered when it
		// ends, and the storage that answers ends the wait.
		{"disk full while measuring", 220, func(f *sshStorageFixture) {
			f.hang(false)
			f.reports.Add(sshStorageHost)
			synctest.Wait()
		}, append([]int{225}, everyRound(240, 450)...), append([]int{225}, everyRound(240, 450)...)},
		// A new session's directory is measured in the next round.
		{"another path", 230, func(f *sshStorageFixture) {
			f.publish(0, sshStorageTarget(true, ".cache/mjolnir", "/srv/ws/new"))
		}, []int{240, 270, 330, 450}, everyRound(240, 450)},
		{"answers", 230, func(f *sshStorageFixture) { f.hang(false) }, []int{450}, everyRound(240, 450)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateTestStore(t)
			synctest.Test(t, func(t *testing.T) {
				f := newSSHStorageFixture(t)
				f.hang(true)
				f.publish(0, sshStorageTarget(true, ".cache/mjolnir"))
				f.at(tc.at - 1)
				time.Sleep(time.Second)
				f.expectStarts("before", "storage", 0, 30, 90, 210)
				f.expectStarts("before", "capacity", everyRound(0, 210)...)
				f.takeLogs()
				tc.act(f)
				f.at(450)
				f.expectStarts("after", "storage", tc.storage...)
				f.expectStarts("after", "capacity", tc.capacity...)
			})
		})
	}
	t.Run("answers again", func(t *testing.T) {
		isolateTestStore(t)
		synctest.Test(t, func(t *testing.T) {
			f := newSSHStorageFixture(t)
			f.hang(true)
			f.publish(0, sshStorageTarget(true, ".cache/mjolnir"))
			f.at(219)
			f.hang(false)
			f.at(510)
			f.expectStarts("recovery", "storage", 0, 30, 90, 210, 450, 480, 510)
			if logs := f.takeLogs(); !strings.Contains(logs, `level=INFO msg="free-space probe answered again" target_id=ssh:build.example`) {
				t.Fatalf("logs:\n%s", logs)
			}
			if view, known := targets.View(sshStorageHost, sshStorageConnection); !known || view.FilesystemFor("/home/build/.cache/mjolnir") == nil {
				t.Fatalf("the storage that answered was not recorded: %+v", view)
			}
			f.hang(true)
			f.at(660)
			f.expectStarts("a second outage", "storage", 540, 570, 630)
		})
	})
}

// A launch restarts the wait of a host whose CPU and memory fail, so every
// round probes it again; its hung free-space probe keeps a wait of its own,
// reported by the capacity probe's failure alone.
func TestAHungFreeSpaceProbeKeepsItsWaitWhileCPUAndMemoryFail(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		f := newSSHStorageFixture(t)
		f.hang(true)
		f.failCapacity("microvm engine info failed")
		host := sshStorageTarget(true, ".cache/mjolnir")
		f.publish(0, host)
		for second := 16; second <= 226; second += 30 {
			f.at(second)
			f.probes.restartWait(host.ID)
		}
		f.at(229)
		f.expectStarts("failing", "capacity", everyRound(0, 210)...)
		f.expectStarts("failing", "storage", 0, 30, 90, 210)
		logs := f.takeLogs()
		if strings.Count(logs, `level=WARN msg="capacity probe failed" target_id=ssh:build.example error="microvm engine info failed"`) != 1 ||
			strings.Contains(logs, `level=WARN msg="free-space probe failed"`) {
			t.Fatalf("logs:\n%s", logs)
		}

		// Storage that answers after failures nobody was told of is not
		// news either.
		f.failCapacity("")
		f.hang(false)
		f.at(450)
		f.expectStarts("recovered", "storage", 450)
		if logs := f.takeLogs(); strings.Contains(logs, "free-space probe") || !strings.Contains(logs, `level=INFO msg="capacity probe answered again"`) {
			t.Fatalf("logs:\n%s", logs)
		}
	})
}

// A host whose CPU and memory and storage both fail has two waits, and every
// timer round counts against both, so neither waits out the other's rounds.
// Storage that answers while CPU and memory still fail is measured by the
// next probe the host's own wait admits.
func TestTheFreeSpaceWaitOfAHostWhoseCPUAndMemoryFailCountsEveryRound(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		f := newSSHStorageFixture(t)
		f.hang(true)
		f.failCapacity("microvm engine info failed")
		f.publish(0, sshStorageTarget(true, ".cache/mjolnir"))
		f.at(100)
		f.hang(false)
		f.at(211)
		f.expectStarts("failing", "capacity", 0, 30, 90, 210)
		f.expectStarts("failing", "storage", 0, 30, 90, 210)
		if view, known := targets.View(sshStorageHost, sshStorageConnection); !known || view.FilesystemFor("/home/build/.cache/mjolnir") == nil {
			t.Fatalf("the storage that answered was not recorded: %+v", view)
		}
		if reading := f.reading(); reading.ProbeError == nil || *reading.ProbeError != "microvm engine info failed" {
			t.Fatalf("reading = %+v", reading)
		}
		if logs := f.takeLogs(); strings.Contains(logs, `level=WARN msg="free-space probe failed"`) || strings.Contains(logs, "free-space probe answered again") {
			t.Fatalf("logs:\n%s", logs)
		}
	})
}

// A host no configured target reaches is measured only for its storage. A
// free-space probe that hangs there waits as any SSH host's does, and no
// capacity probe runs on it.
func TestAHostNoTargetReachesReportsItsHungFreeSpaceProbe(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		f := newSSHStorageFixture(t)
		f.hang(true)
		f.publish(0, sshStorageTarget(false, "/srv/ws/a"))
		f.at(210)
		f.expectStarts("hung", "storage", 0, 30, 90, 210)
		f.expectStarts("hung", "capacity")
		logs := f.takeLogs()
		if !strings.Contains(logs, `level=WARN msg="free-space probe failed" target_id=ssh:build.example error="free-space probe timed out: deadline has elapsed" retry_in_ms=30000 ssh_destination=build.example`) ||
			strings.Count(logs, "level=WARN") != 1 || strings.Contains(logs, `msg="capacity probe failed"`) {
			t.Fatalf("logs:\n%s", logs)
		}
	})
}

func TestARefreshDuringAFailingProbeRestartsTheWaitOnce(t *testing.T) {
	for _, failedBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed before: %t", failedBefore), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOutageFixture(t)
				target := capacityTarget("offline")
				if failedBefore {
					f.fail("offline", "no route to host")
				}
				f.publish(0, target)
				f.at(209)
				f.fail("offline", "no route to host")
				f.mu.Lock()
				f.delay = 5 * time.Second
				f.starts["offline"] = nil
				f.mu.Unlock()
				f.at(212)
				f.publish(1, target)
				f.at(450)
				// The probe from 210 is still running at the refresh, so the
				// refresh's own probe follows it at 215.
				f.expectStarts("after the refresh", "offline", 210, 215, 240, 300, 420)
			})
		})
	}
}

// #2471: a full disk on one host also probed every other offline host.
func TestAFullDiskReportProbesOnlyTheHostsThatReportedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOutageFixture(t)
		hosts := []string{"first", "second", "unrelated"}
		var published []core.DeploymentCapacityTarget
		for _, host := range hosts {
			f.fail(host, "no route to host")
			published = append(published, capacityTarget(host))
		}
		f.publish(0, published...)
		f.at(219)
		for _, host := range hosts {
			f.expectStarts("before", host, 0, 30, 90, 210)
		}
		f.reports.Add("first")
		f.reports.Add("second")
		f.reports.Add("not-configured")
		f.at(450)
		f.expectStarts("after", "first", 219, 450)
		f.expectStarts("after", "second", 219, 450)
		f.expectStarts("after", "unrelated", 450)
		if left := f.reports.Take(); len(left) != 0 {
			t.Fatalf("reports were kept: %v", left)
		}
	})
}

func TestFullDiskReportsFromConcurrentWritersAreAllTaken(t *testing.T) {
	reports := targets.NewFullHostReports()
	var writers sync.WaitGroup
	want := map[string]struct{}{}
	for index := range 64 {
		host := fmt.Sprint(index)
		want[host] = struct{}{}
		writers.Go(func() { reports.Add(host) })
	}
	taken := map[string]struct{}{}
	for len(taken) < len(want) {
		select {
		case <-reports.Ready():
			maps.Copy(taken, reports.Take())
		case <-time.After(10 * time.Second):
			t.Fatalf("%d of %d reports arrived", len(taken), len(want))
		}
	}
	writers.Wait()
	if !maps.Equal(taken, want) {
		t.Fatalf("took %v", taken)
	}
}

func TestAFullDiskReportDuringAFailingProbeIsProbedAgainAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fails     string
		refreshes bool
		want      []int
		unrelated []int
	}{
		// The probe from 210 ends at 215. It leaves a wait until 450.
		{"the probe fails", "no route to host", false, []int{210, 215, 450}, []int{210, 450}},
		// One follow-up answers both the report and the refresh, and the
		// refresh restarts the wait.
		{"the probe fails beside a refresh", "no route to host", true, []int{210, 215, 240, 300, 420}, []int{210, 215, 240, 300, 420}},
		// A probe that answers ends the wait, so the next round is enough.
		{"the probe answers", "", false, []int{210, 240, 270, 300, 330, 360, 390, 420, 450}, []int{210, 450}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOutageFixture(t)
				f.fail("full", "no route to host")
				f.fail("unrelated", "no route to host")
				full, unrelated := capacityTarget("full"), capacityTarget("unrelated")
				f.publish(0, full, unrelated)
				f.at(209)
				f.fail("full", tc.fails)
				f.mu.Lock()
				f.delay = 5 * time.Second
				f.starts = map[string][]int{}
				f.mu.Unlock()
				f.at(212)
				f.reports.Add("full")
				f.reports.Add("full")
				synctest.Wait()
				if tc.refreshes {
					f.publish(1, full, unrelated)
				}
				// The probes that began at 450 have ended.
				f.at(456)
				f.expectStarts("after the report", "full", tc.want...)
				f.expectStarts("after the report", "unrelated", tc.unrelated...)
			})
		})
	}
}

// A report and a probe target get their host names from different code, which
// must agree for every kind of target.
func TestAFullDiskReportNamesTheProbeOfEachTargetKind(t *testing.T) {
	isolateTestStore(t)
	user := "build"
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"here":   core.TargetTemplateLocalPodman{},
		"plain":  core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "plain", User: &user}},
		"inline": core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "build@inline"}},
		"fleet":  core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS},
	}
	address := "203.0.113.9"
	state := core.NewStateState()
	locators := map[string]core.TargetLocator{
		"local":            core.TargetLocatorLocalPodman{},
		"ssh:plain":        core.TargetLocatorSshBare{Host: "build@plain", Workspace: "/srv/work"},
		"ssh:build@inline": core.TargetLocatorSshPodman{Host: "build@inline"},
		"aws:fleet":        core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: &address},
	}
	instance := runtimeTestSession("fleet-session", "workspace", core.SessionStateRunning)
	instance.TargetTemplateID, instance.Target = "fleet", locators["aws:fleet"]
	runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["fleet"])
	instance.TargetRuntime = &runtime
	state.Sessions.Insert(instance.ID, instance)
	state.EnvironmentOwners.Insert(instance.ID, instance.ID)
	probed := targets.DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
	if len(probed) != len(locators) {
		t.Fatalf("probed targets = %+v", probed)
	}
	reports := targets.NewFullHostReports()
	detach := targets.AttachRefresh(reports)
	for id, locator := range locators {
		// The executor names the host by the command's SSH destination, and
		// recovery by the session's locator.
		index := slices.IndexFunc(probed, func(target core.DeploymentCapacityTarget) bool { return target.ID == id })
		if index < 0 {
			t.Fatalf("no target %s", id)
		}
		var destination *string
		if len(probed[index].Probes) != 0 {
			destination = probed[index].Probes[0].SSHDestination
		}
		for _, host := range []string{core.StorageHostOfDestination(destination), core.SessionStorageHost(locator, instance.ID)} {
			targets.ObserveNoSpace(host, "", "No space left on device")
			hosts := reports.Take()
			var matched []string
			for index := range probed {
				if len(hostsWrittenTo(&probed[index], hosts)) != 0 {
					matched = append(matched, probed[index].ID)
				}
			}
			if !slices.Equal(matched, []string{id}) {
				t.Errorf("a full disk on %s (%s) probes %v", host, id, matched)
			}
		}
	}
	// A stopped service collects no more reports, and does not detach the one
	// that took its place.
	next := targets.NewFullHostReports()
	detachNext := targets.AttachRefresh(next)
	detach()
	targets.ObserveNoSpace("plain", "", "No space left on device")
	if old, current := reports.Take(), next.Take(); len(old) != 0 || len(current) != 1 {
		t.Errorf("after replacement the old service took %v and the new one %v", old, current)
	}
	detachNext()
	targets.ObserveNoSpace("plain", "", "No space left on device")
	if left := next.Take(); len(left) != 0 {
		t.Errorf("a detached service took %v", left)
	}
}

// fleetFixture runs the poller over a fleet whose instances answer, fail or
// hang, and records what the poller publishes as the capacity service does.
type fleetFixture struct {
	t       *testing.T
	probes  *capacityProbeState
	targets *async.WatchSender[capacityProbeSet]
	reports *targets.FullHostReports
	states  *async.WatchReceiver[capacityReadings]
	began   time.Time
	// mu guards what the probes share with the test.
	mu        sync.Mutex
	instances map[string]fleetInstance
	starts    map[string][]int
}

type fleetInstance struct {
	hangStorage bool
	freeKiB     uint64
	delay       time.Duration
	// fails is the probe's error; "hang" leaves it to the probe's deadline.
	fails string
}

func newFleetFixture(t *testing.T) *fleetFixture {
	f := &fleetFixture{t: t, probes: newCapacityProbeState(), began: time.Now(), instances: map[string]fleetInstance{}, starts: map[string][]int{}}
	run := func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
		host := probeStorageHost(command)
		f.mu.Lock()
		instance := f.instances[host]
		key := host
		if command.Program == "storage" {
			if instance.hangStorage {
				instance.fails = "hang"
			}
		} else {
			key = "capacity:" + host
		}
		f.starts[key] = append(f.starts[key], int(time.Since(f.began)/time.Second))
		f.mu.Unlock()
		if instance.fails == "hang" {
			instance.delay = time.Hour
		}
		select {
		case <-ctx.Done():
			return core.CommandOutput{}, ctx.Err()
		case <-time.After(instance.delay):
		}
		if instance.fails != "" {
			return core.CommandOutput{}, errors.New(instance.fails)
		}
		if command.Program != "storage" {
			return core.CommandOutput{Stdout: []byte("memory.total=1000\nlogical.cores=4\n")}, nil
		}
		return core.CommandOutput{Stdout: fmt.Appendf(nil, "home=/home/ubuntu\nstorage=%d\t1000000000\t0\t/\tws/%s\n", instance.freeKiB, host)}, nil
	}
	targetsTx, reports, updates := spawnCapacityPollerWithState(func(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		return f.probes.sampleTargetWith(ctx, target, run)
	}, f.probes)
	statesTx, statesRx := async.NewWatch(capacityReadings{})
	f.targets, f.reports, f.states = targetsTx, reports, statesRx
	detach := targets.AttachRefresh(reports)
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for {
			update, ok := updates.Recv(ctx)
			if !ok {
				return
			}
			recordCapacityUpdate(statesTx, &update)
		}
	}()
	t.Cleanup(func() {
		detach()
		stop()
		targetsTx.Close()
		synctest.Wait()
	})
	return f
}

func (f *fleetFixture) set(host string, instance fleetInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instances[host] = instance
}

func fleetTestTarget(hosts ...string) core.DeploymentCapacityTarget {
	fleet := core.DeploymentCapacityTarget{ID: "aws:fleet", Host: "fleet", TargetIDs: []string{"fleet"}, Kind: core.DeploymentCapacityKindAwsFleet}
	for _, host := range hosts {
		if host == "no address" {
			fleet.ProbeError = &host
			continue
		}
		ssh := &core.SshTarget{Destination: "ubuntu@" + host}
		fleet.Probes = append(fleet.Probes, core.NewCommandSpec("probe", nil).WithSSHSession(ssh, core.SshTrafficClassControl))
		fleet.StorageProbes = append(fleet.StorageProbes, core.NewCommandSpec("storage", nil).WithSSHSession(ssh, core.SshTrafficClassControl))
		fleet.FleetWorkspaces = append(fleet.FleetWorkspaces, "ws/"+host)
	}
	return fleet
}

func (f *fleetFixture) publish(generation uint64, hosts ...string) {
	fleet := fleetTestTarget(hosts...)
	f.targets.SendReplace(capacityProbeSet{targets: []core.DeploymentCapacityTarget{fleet}, refreshGeneration: generation})
	synctest.Wait()
}

func (f *fleetFixture) at(second int) {
	time.Sleep(time.Until(f.began.Add(time.Duration(second)*time.Second + time.Millisecond)))
	synctest.Wait()
}

func (f *fleetFixture) expectStarts(host string, want ...int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.starts[host]; !slices.Equal(got, want) {
		f.t.Errorf("%s was probed at %v, want %v", host, got, want)
	}
	f.starts[host] = nil
}

// expectRoom checks whether the storage owner lets a write to host through.
func (f *fleetFixture) expectRoom(when, host string, want bool) {
	f.t.Helper()
	view, known := targets.View(host, fleetConnection(host))
	if !known {
		f.t.Fatalf("%s: nothing is known about %s", when, host)
	}
	if view.FilesystemFor("/home/ubuntu/ws/"+host) == nil {
		f.t.Fatalf("%s: %s was not measured", when, host)
	}
	if refusal, refused := view.RefuseWrite("/home/ubuntu/ws/"+host, 0, "a file"); refused == want {
		f.t.Errorf("%s: a write to %s was refused: %t %s", when, host, refused, refusal)
	}
}

func (f *fleetFixture) reading() core.TargetCapacityState {
	return f.states.Borrow()["aws:fleet"].latest
}

const roomKiB = 500_000_000

func runFleetTest(t *testing.T, test func(t *testing.T, f *fleetFixture)) {
	t.Helper()
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) { test(t, newFleetFixture(t)) })
}

func TestFleetStorageTimeoutShowsOnlyPlannedConnections(t *testing.T) {
	fleet := fleetTestTarget("one")
	// Capacity succeeded but storage timed out. Only earlier readings remain.
	state := core.TargetCapacityState{Usage: &core.DeploymentCapacityUsage{LogicalCores: 4}}
	view := func(connection, mount string) core.TargetStorageView {
		return core.TargetStorageView{Host: "one", Connection: connection,
			Filesystems: []core.FilesystemView{{FilesystemSpace: core.FilesystemSpace{Mount: mount}}},
		}
	}
	prior := view(fleetConnection("one"), "/prior")
	other := view(core.StorageConnectionOf(&core.SshTarget{Destination: "other@one"}), "/unrelated")
	check := func(board []core.TargetStorageView, want ...string) {
		t.Helper()
		row := core.NewHostCapacityRow(&fleet, &state, board)
		metadata := wiretypes.RuntimeMetadata{
			HostCapacities: core.NewSharedSnapshot([]wiretypes.RuntimeHostCapacity{{Reading: row}}),
			Storage:        core.NewSharedSnapshot(board),
		}
		var mounts, viewerMounts []string
		for _, fs := range row.Filesystems {
			mounts = append(mounts, fs.Mount)
		}
		for _, fs := range viewerCapacity(&metadata, 0)[0].Storage {
			viewerMounts = append(viewerMounts, fs.Mount)
		}
		slices.Sort(mounts)
		slices.Sort(viewerMounts)
		if !slices.Equal(mounts, want) || !slices.Equal(viewerMounts, want) {
			t.Errorf("capacity mounts %v, viewer mounts %v, want %v", mounts, viewerMounts, want)
		}
	}
	check([]core.TargetStorageView{other})
	check([]core.TargetStorageView{other, prior}, "/prior")
	check([]core.TargetStorageView{prior, other}, "/prior")

	second := &core.SshTarget{Destination: "second@one"}
	fleet.StorageProbes = append(fleet.StorageProbes, core.NewCommandSpec("storage", nil).WithSSHSession(second, core.SshTrafficClassControl))
	check([]core.TargetStorageView{prior, other, view(core.StorageConnectionOf(second), "/second")}, "/prior", "/second")
}

func TestFleetStorageTimeoutLeavesCapacityOnSchedule(t *testing.T) {
	runFleetTest(t, func(t *testing.T, f *fleetFixture) {
		fleet := fleetTestTarget("slow", "healthy")
		check := func(second int, complete bool) {
			t.Helper()
			f.at(second)
			state := f.reading()
			usage := state.Usage
			if usage == nil || usage.LogicalCores != 8 || usage.MemoryTotalBytes != 2000 {
				t.Fatalf("fleet at %d = %+v", second, usage)
			}
			if disk := usage.DiskTotalBytes; (disk != nil) != complete || disk != nil && *disk != 2048000000000 {
				t.Fatalf("fleet disk at %d = %v, want complete %t", second, disk, complete)
			}
			row := core.NewHostCapacityRow(&fleet, &state, targets.ViewsSnapshot().IntoInner())
			if !slices.ContainsFunc(row.Filesystems, func(fs core.HostFilesystemRow) bool {
				return fs.Host == "slow" && fs.Mount == "/" && fs.AvailableBytes == roomKiB*1024
			}) {
				t.Fatalf("missing slow filesystem at %d: %+v", second, row.Filesystems)
			}
		}
		for _, host := range []string{"slow", "healthy"} {
			f.set(host, fleetInstance{freeKiB: roomKiB})
		}
		f.publish(0, "slow", "healthy")
		check(1, true)
		f.set("slow", fleetInstance{hangStorage: true})
		check(55, false)
		check(85, false)

		// The round due at 90 waits for this storage-only probe. It still
		// counts as the round the slow connection should sit out.
		f.set("healthy", fleetInstance{freeKiB: roomKiB, delay: 10 * time.Second})
		targets.ObserveNoSpace("healthy", fleetConnection("healthy"), "No space left on device")
		f.at(91)
		f.set("healthy", fleetInstance{freeKiB: roomKiB})
		check(96, false)
		for _, host := range []string{"slow", "healthy"} {
			f.expectStarts("capacity:"+host, 0, 30, 60, 95)
		}
		f.expectStarts("healthy", 0, 30, 60, 85, 95)
		f.expectStarts("slow", 0, 30, 60)
		f.set("slow", fleetInstance{freeKiB: roomKiB})
		check(121, true)
		f.expectStarts("slow", 120)
	})
}

func TestAnUnavailableInstanceDoesNotHideTheStorageOfTheOthers(t *testing.T) {
	for _, tc := range []struct{ name, fails, probeError string }{
		{"it does not answer in time", "hang", "deadline has elapsed"},
		{"it fails before the others answer", "connection refused", "connection refused"},
		{"it has no address yet", "", "no address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runFleetTest(t, func(t *testing.T, f *fleetFixture) {
				hosts := []string{"offline", "healthy"}
				if tc.fails == "" {
					hosts[0] = "no address"
				}
				f.set("offline", fleetInstance{fails: tc.fails})
				f.set("healthy", fleetInstance{delay: time.Second})
				f.publish(0, hosts...)
				f.at(16)
				f.expectRoom("a full disk", "healthy", false)
				f.set("healthy", fleetInstance{freeKiB: roomKiB, delay: time.Second})
				expectFleetError := func() {
					t.Helper()
					reading := f.reading()
					if reading.Usage != nil || reading.ProbeError == nil || !strings.Contains(*reading.ProbeError, tc.probeError) {
						t.Errorf("a partial probe was published as the fleet's reading: %+v", reading)
					}
				}
				f.at(61)
				expectFleetError()
				// The fleet waits from 90 to 210. The healthy instance does not.
				f.at(119)
				f.expectStarts("healthy", 0, 30, 60, 90)
				if tc.fails != "" {
					f.expectStarts("offline", 0, 30, 90)
				}
				f.expectRoom("space was freed", "healthy", true)
				expectFleetError()
			})
		})
	}
}

func TestAFullDiskOnOneInstanceProbesOnlyThatInstance(t *testing.T) {
	runFleetTest(t, func(t *testing.T, f *fleetFixture) {
		for _, host := range []string{"full", "other"} {
			f.set(host, fleetInstance{freeKiB: roomKiB})
		}
		f.publish(0, "full", "other")
		f.at(1)
		before := f.reading()
		if before.Usage == nil || before.Usage.LogicalCores != 8 {
			t.Fatalf("the fleet's total = %+v", before.Usage)
		}
		// In a healthy fleet.
		f.at(5)
		targets.ObserveNoSpace("full", fleetConnection("full"), "No space left on device")
		f.at(6)
		f.expectStarts("full", 0, 5)
		f.expectStarts("other", 0)
		if after := f.reading(); !reflect.DeepEqual(after, before) {
			t.Errorf("a storage probe changed the fleet's reading: %+v", after)
		}
		f.expectRoom("a reading as old as the failure", "full", false)
		f.at(31)
		f.expectRoom("the next round", "full", true)

		// While the fleet waits for an offline instance, from 150 to 270.
		f.set("other", fleetInstance{fails: "hang"})
		f.at(169)
		f.expectStarts("full", 30, 60, 90, 120, 150)
		f.expectStarts("other", 30, 60, 90, 150)
		targets.ObserveNoSpace("full", fleetConnection("full"), "No space left on device")
		f.at(170)
		f.expectRoom("a reading as old as the failure", "full", false)
		f.at(269)
		f.expectStarts("full", 169, 180, 210, 240)
		f.expectStarts("other")
		f.expectRoom("a round the fleet sat out", "full", true)
		f.at(271)
		f.expectStarts("full", 270)
		f.expectStarts("other", 270)
	})
}

func TestAnInstanceThatRecoversInAnOfflineFleetIsMeasuredAgain(t *testing.T) {
	runFleetTest(t, func(t *testing.T, f *fleetFixture) {
		for _, host := range []string{"recovers", "offline"} {
			f.set(host, fleetInstance{fails: "no route to host"})
		}
		f.publish(0, "recovers", "offline")
		f.at(219)
		f.expectStarts("recovers", 0, 30, 90, 210)
		f.expectStarts("offline", 0, 30, 90, 210)
		// The fleet waits from 210 to 450.
		f.set("recovers", fleetInstance{freeKiB: roomKiB})
		targets.ObserveNoSpace("recovers", fleetConnection("recovers"), "No space left on device")
		f.at(220)
		f.expectRoom("a reading as old as the failure", "recovers", false)
		f.at(271)
		f.expectStarts("recovers", 219, 240, 270)
		f.expectStarts("offline")
		f.expectRoom("a round the fleet sat out", "recovers", true)
		if reading := f.reading(); reading.Usage != nil || reading.ProbeError == nil {
			t.Errorf("a storage probe was published as the fleet's reading: %+v", reading)
		}
	})
}

// A brief failure of a healthy instance must not leave it unmeasured until the
// fleet's wait for another instance ends.
func TestABriefFailureOfAnInstanceIsRetriedInTheNextRound(t *testing.T) {
	for _, tc := range []struct {
		name            string
		fails, recovers int
	}{
		{"of a storage probe", 235, 245},
		{"of a probe of the whole fleet", 205, 215},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runFleetTest(t, func(t *testing.T, f *fleetFixture) {
				f.set("healthy", fleetInstance{freeKiB: roomKiB})
				f.set("offline", fleetInstance{fails: "no route to host"})
				f.publish(0, "healthy", "offline")
				f.at(tc.fails)
				f.set("healthy", fleetInstance{fails: "session refused"})
				f.at(tc.recovers)
				f.set("healthy", fleetInstance{freeKiB: roomKiB})
				f.at(451)
				f.expectStarts("healthy", 0, 30, 60, 90, 120, 150, 180, 210, 240, 270, 300, 330, 360, 390, 420, 450)
				f.expectStarts("offline", 0, 30, 90, 210, 450)
			})
		})
	}
}

func TestEachInstanceOfAnOfflineFleetHasItsOwnWait(t *testing.T) {
	runFleetTest(t, func(t *testing.T, f *fleetFixture) {
		f.set("first", fleetInstance{fails: "no route to host"})
		for _, host := range []string{"second", "third"} {
			f.set(host, fleetInstance{freeKiB: roomKiB})
		}
		f.publish(0, "first", "second", "third")
		f.at(451)
		f.expectStarts("first", 0, 30, 90, 210, 450)
		f.mu.Lock()
		f.starts = map[string][]int{}
		f.mu.Unlock()
		// The fleet waits from 450 to 930. The second instance goes offline
		// and waits as long as any other host that does.
		f.set("second", fleetInstance{fails: "no route to host"})
		f.at(719)
		f.expectStarts("first")
		f.expectStarts("second", 480, 510, 570, 690)
		// Its wait would last until 930. An answer to a full disk ends it.
		f.set("second", fleetInstance{freeKiB: roomKiB})
		targets.ObserveNoSpace("second", fleetConnection("second"), "No space left on device")
		f.at(771)
		f.expectRoom("a round the fleet sat out", "second", true)
		f.at(931)
		f.expectStarts("second", 719, 720, 750, 780, 810, 840, 870, 900, 930)
		f.expectStarts("first", 930)
	})
	probes := newCapacityProbeState()
	for _, fleet := range []core.DeploymentCapacityTarget{fleetTestTarget("left", "stays"), fleetTestTarget("stays", "joined")} {
		probes.reconcile([]core.DeploymentCapacityTarget{fleet}, 0)
		for i := range fleet.StorageProbes {
			probes.settleFreeSpace(&fleet, &fleet.StorageProbes[i], errors.New("no route to host"), false)
		}
	}
	waits := map[string]int{}
	for source, wait := range probes.freeSpace {
		waits[source.connection] = wait.failures
	}
	if want := map[string]int{fleetConnection("stays"): 2, fleetConnection("joined"): 1}; !maps.Equal(waits, want) {
		t.Errorf("failures of the instances = %v, want %v", waits, want)
	}
}

func TestAFullDiskReportIsKeptWhileItsFleetIsProbed(t *testing.T) {
	for _, tc := range []struct {
		name string
		// act happens while the whole fleet is probed, from 210 to 215.
		act           func(f *fleetFixture)
		full, offline []int
	}{
		{"by an instance that answers", func(f *fleetFixture) {
			targets.ObserveNoSpace("full", fleetConnection("full"), "No space left on device")
		}, []int{210, 240}, []int{210}},
		{"by an instance that does not answer", func(f *fleetFixture) {
			targets.ObserveNoSpace("offline", fleetConnection("offline"), "No space left on device")
		}, []int{210, 240}, []int{210, 215}},
		{"by an instance that leaves the fleet", func(f *fleetFixture) {
			targets.ObserveNoSpace("offline", fleetConnection("offline"), "No space left on device")
			f.publish(0, "full", "third")
		}, []int{210, 215, 240}, []int{210}},
		{"beside a refresh", func(f *fleetFixture) {
			targets.ObserveNoSpace("offline", fleetConnection("offline"), "No space left on device")
			f.publish(1, "full", "offline", "third")
		}, []int{210, 215, 240}, []int{210, 215, 240}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runFleetTest(t, func(t *testing.T, f *fleetFixture) {
				f.set("offline", fleetInstance{fails: "no route to host", delay: 5 * time.Second})
				for _, host := range []string{"full", "third"} {
					f.set(host, fleetInstance{freeKiB: roomKiB})
				}
				f.publish(0, "full", "offline", "third")
				f.at(209)
				f.expectStarts("full", 0, 30, 60, 90, 120, 150, 180)
				f.expectStarts("offline", 0, 30, 90)
				f.at(212)
				tc.act(f)
				f.at(241)
				f.expectStarts("full", tc.full...)
				f.expectStarts("offline", tc.offline...)
			})
		})
	}
}

func TestWhatFallsDueDuringAStorageProbeFollowsIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// act happens at 27, while a storage probe of "slow" runs from 25 to 35.
		act         func(f *fleetFixture)
		until       int
		slow, other []int
	}{
		{"nothing but the round at 30", func(*fleetFixture) {}, 36, []int{25, 35}, []int{35}},
		{"a refresh", func(f *fleetFixture) { f.publish(1, "slow", "other") }, 36, []int{25, 35}, []int{35}},
		{"a full disk on another instance", func(f *fleetFixture) {
			targets.ObserveNoSpace("other", fleetConnection("other"), "No space left on device")
		}, 36, []int{25, 35}, []int{35}},
		{"a changed address", func(f *fleetFixture) { f.publish(0, "moved", "other") }, 36, []int{25}, []int{35}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runFleetTest(t, func(t *testing.T, f *fleetFixture) {
				for _, host := range []string{"slow", "other", "moved"} {
					f.set(host, fleetInstance{freeKiB: roomKiB})
				}
				f.publish(0, "slow", "other")
				f.at(24)
				f.set("slow", fleetInstance{freeKiB: roomKiB, delay: 10 * time.Second})
				f.at(25)
				f.expectStarts("slow", 0)
				f.expectStarts("other", 0)
				targets.ObserveNoSpace("slow", fleetConnection("slow"), "No space left on device")
				f.at(27)
				tc.act(f)
				f.at(tc.until)
				f.expectStarts("slow", tc.slow...)
				f.expectStarts("other", tc.other...)
			})
		})
	}
	t.Run("no second probe for a round during a probe of the whole fleet", func(t *testing.T) {
		runFleetTest(t, func(t *testing.T, f *fleetFixture) {
			f.set("healthy", fleetInstance{freeKiB: roomKiB})
			f.set("offline", fleetInstance{fails: "no route to host", delay: 5 * time.Second})
			f.publish(0, "healthy", "offline")
			f.at(210)
			f.set("healthy", fleetInstance{fails: "session refused"})
			f.at(237)
			f.expectStarts("healthy", 0, 30, 60, 90, 120, 150, 180, 210)
			f.expectStarts("offline", 0, 30, 90, 210)
			f.publish(1, "healthy", "offline")
			f.at(271)
			f.expectStarts("healthy", 237, 270)
			f.expectStarts("offline", 237, 270)
		})
	})
	t.Run("the round of an instance that answers", func(t *testing.T) {
		runFleetTest(t, func(t *testing.T, f *fleetFixture) {
			f.set("healthy", fleetInstance{freeKiB: roomKiB})
			f.set("offline", fleetInstance{fails: "no route to host", delay: 5 * time.Second})
			f.publish(0, "healthy", "offline")
			f.at(237)
			f.expectStarts("healthy", 0, 30, 60, 90, 120, 150, 180, 210)
			f.expectStarts("offline", 0, 30, 90, 210)
			targets.ObserveNoSpace("offline", fleetConnection("offline"), "No space left on device")
			f.at(271)
			f.expectStarts("healthy", 242, 270)
			f.expectStarts("offline", 237)
		})
	})
	t.Run("a full disk on another instance, between rounds", func(t *testing.T) {
		runFleetTest(t, func(t *testing.T, f *fleetFixture) {
			f.set("slow", fleetInstance{delay: 10 * time.Second})
			f.set("other", fleetInstance{freeKiB: roomKiB})
			f.publish(0, "slow", "other")
			f.at(12)
			targets.ObserveNoSpace("slow", fleetConnection("slow"), "No space left on device")
			f.at(14)
			targets.ObserveNoSpace("other", fleetConnection("other"), "No space left on device")
			targets.ObserveNoSpace("gone", fleetConnection("gone"), "No space left on device")
			f.at(29)
			f.expectStarts("slow", 0, 12)
			f.expectStarts("other", 0, 22)
			f.expectStarts("gone")
		})
	})
}

// An instance that answered before its disk filled must not look measured
// after it, however long the rest of the fleet takes.
func TestASlowFleetProbeDoesNotEndTheHoldOfALaterFailure(t *testing.T) {
	runFleetTest(t, func(t *testing.T, f *fleetFixture) {
		f.set("full", fleetInstance{freeKiB: roomKiB})
		f.set("offline", fleetInstance{fails: "hang"})
		f.publish(0, "full", "offline")
		targets.ObserveNoSpace("full", fleetConnection("full"), "No space left on device")
		f.at(16)
		f.expectRoom("the reading is from before the failure", "full", false)
		f.at(46)
		f.expectRoom("the next round", "full", true)
	})
}

// twoLoginHost is build.example reached by two logins, as
// DeploymentCapacityTargets builds it: alice runs a bare target and bob a
// Podman one, and each login's paths lie under its own home.
func twoLoginHost(t *testing.T) core.DeploymentCapacityTarget {
	t.Helper()
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"alice": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: sshStorageHost, User: new("alice")}},
		"bob":   core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: sshStorageHost, User: new("bob")}},
	}
	state := core.NewStateState()
	probed := targets.DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
	index := slices.IndexFunc(probed, func(target core.DeploymentCapacityTarget) bool {
		return target.ID == core.SSHCapacityHostID(sshStorageHost)
	})
	if index < 0 || len(probed[index].StorageProbes) != 2 {
		t.Fatalf("no host with two storage probes among %+v", probed)
	}
	return probed[index]
}

// twoLoginOutput is what each login's free-space probe prints: alice's home
// and worker roots on `/`, bob's Podman storage on `/srv` of its own.
var twoLoginOutput = map[string]string{
	"alice@" + sshStorageHost: "home=/home/alice\n" +
		"storage=500\t1000\t400\t/\t/home/alice/.local/share/hel/workers\n" +
		"storage=500\t1000\t400\t/\t/tmp\n",
	"bob@" + sshStorageHost: "home=/home/bob\n" +
		"storage=490\t1000\t410\t/\t/tmp\n" +
		"storage=200\t2000\t1800\t/srv\t/home/bob/.local/share/containers\n",
}

func twoLoginRunner(fails map[string]bool) capacityResourceRunner {
	return func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
		destination := *command.SSHDestination
		if !strings.Contains(strings.Join(command.Args, " "), "df -Pk") {
			if destination != "alice@"+sshStorageHost {
				return core.CommandOutput{}, fmt.Errorf("the capacity probe ran through %s", destination)
			}
			return core.CommandOutput{Stdout: []byte("cpu.percent=30\nmemory.current=1000\nmemory.max=4000\nlogical.cores=8\n")}, nil
		}
		if fails[destination] {
			<-ctx.Done()
			return core.CommandOutput{}, fmt.Errorf("wait for %s: deadline has elapsed", command.Purpose)
		}
		return core.CommandOutput{Stdout: []byte(twoLoginOutput[destination])}, nil
	}
}

// A host reached by two logins measures the paths of both: each login's own
// filesystems reach the board as a view of that login, so a filesystem both
// measure keeps what each login read of it.
func TestEveryConnectionToAnSSHHostMeasuresItsStorage(t *testing.T) {
	isolateTestStore(t)
	host := twoLoginHost(t)
	synctest.Test(t, func(t *testing.T) {
		usage, found, err := newCapacityProbeState().sampleTargetWith(context.Background(), host, twoLoginRunner(nil))
		if err != nil || !found || usage.CPUPercent == nil {
			t.Fatalf("found=%t err=%v usage=%+v", found, err, usage)
		}
		targets.RecordSamples(usage.Storage, 100)
		board := func(destination string) string {
			view, known := targets.View(sshStorageHost, probeConnection(t, host, destination))
			if !known {
				t.Fatalf("%s's storage was not recorded", destination)
			}
			var lines []string
			for _, filesystem := range view.Filesystems {
				lines = append(lines, fmt.Sprintf("%s avail=%d paths=%v", filesystem.Mount, filesystem.AvailableBytes, filesystem.Paths))
			}
			return strings.Join(lines, "\n")
		}
		for destination, want := range map[string]string{
			"alice@" + sshStorageHost: "/ avail=512000 paths=[/home/alice/.local/share/hel/workers /tmp]",
			"bob@" + sshStorageHost: "/ avail=501760 paths=[/tmp]\n" +
				"/srv avail=204800 paths=[/home/bob/.local/share/containers]",
		} {
			if got := board(destination); got != want {
				t.Fatalf("the board holds for %s\n%s\nwant\n%s", destination, got, want)
			}
		}
	})
}

// A login that stops answering keeps its filesystems on the board while the
// other login's newer readings come in.
func TestALoginThatStopsAnsweringKeepsItsFilesystems(t *testing.T) {
	isolateTestStore(t)
	host := twoLoginHost(t)
	synctest.Test(t, func(t *testing.T) {
		probes := newCapacityProbeState()
		usage, _, _ := probes.sampleTargetWith(context.Background(), host, twoLoginRunner(map[string]bool{"bob@" + sshStorageHost: true}))
		recordStorage(&capacityPollUpdate{target: host, Storage: usage.Storage, StorageSampledAtEpochSeconds: 100})
		usage, _, _ = probes.sampleTargetWith(context.Background(), host, twoLoginRunner(map[string]bool{"alice@" + sshStorageHost: true}))
		recordStorage(&capacityPollUpdate{target: host, Storage: usage.Storage, StorageSampledAtEpochSeconds: 200})
		alice, _ := targets.View(sshStorageHost, probeConnection(t, host, "alice@"+sshStorageHost))
		bob, _ := targets.View(sshStorageHost, probeConnection(t, host, "bob@"+sshStorageHost))
		if alice.FilesystemFor("/home/alice/.local/share/hel/workers") == nil || bob.FilesystemFor("/home/bob/.local/share/containers") == nil {
			t.Fatalf("a connection's filesystems left the board: %+v %+v", alice.Filesystems, bob.Filesystems)
		}
	})
}

// Two routes reach alice (identity keys), whether two targets configure them or
// two live sessions on a host no target reaches record them. Each is its own
// connection with its own reading. The first breaks; it backs off apart from
// the second, which keeps measuring, and a hold on the second clears from its
// own fresh sample.
func TestAFailingConnectionBacksOffAloneWhileTheLoginsOtherConnectionStaysMeasured(t *testing.T) {
	routes := map[string][]string{"first": {"-i", "/keys/first"}, "second": {"-i", "/keys/second"}}
	for name, build := range map[string]func() (core.Config, core.StateState){
		"two configured targets": func() (core.Config, core.StateState) {
			config := core.DefaultConfig()
			config.Targets = map[string]core.TargetTemplate{}
			for route, args := range routes {
				config.Targets["a-"+route] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: sshStorageHost, User: new("alice"), ExtraArgs: args}}
			}
			return config, core.NewStateState()
		},
		"two live sessions on an uncovered host": func() (core.Config, core.StateState) {
			config := capacityConfig(map[string]core.TargetTemplate{
				"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}},
			})
			state := core.NewStateState()
			for route, args := range routes {
				runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: sshStorageHost, User: new("alice"), ExtraArgs: args}})
				session := liveSessionOn(route, "removed-target", core.TargetLocatorSshBare{Host: sshStorageHost, Workspace: "/srv/ws/" + route}, "")
				session.TargetRuntime = &runtime
				state.Sessions.Insert(session.ID, session)
				state.EnvironmentOwners.Insert(session.ID, session.ID)
			}
			return config, state
		},
	} {
		t.Run(name, func(t *testing.T) {
			isolateTestStore(t)
			config, state := build()
			probed := targets.DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
			index := slices.IndexFunc(probed, func(target core.DeploymentCapacityTarget) bool {
				return target.ID == core.SSHCapacityHostID(sshStorageHost)
			})
			if index < 0 || len(probed[index].StorageProbes) != 2 {
				t.Fatalf("no host with a storage probe per connection among %+v", probed)
			}
			host := probed[index]
			var first, second string
			for position := range host.StorageProbes {
				connection := host.StorageProbes[position].StorageConnection()
				if slices.Contains(host.StorageProbes[position].SSHSession.Target.SSHArgs, "/keys/first") {
					first = connection
				} else {
					second = connection
				}
			}
			if first == "" || second == "" || first == second {
				t.Fatalf("the routes are not two connections: %q %q", first, second)
			}
			run := func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
				line := strings.Join(command.SSHSession.Target.SSHArgs, " ")
				switch {
				case !strings.Contains(strings.Join(command.Args, " "), "df -Pk"):
					return core.CommandOutput{Stdout: []byte("cpu.percent=30\nmemory.current=1000\nmemory.max=4000\nlogical.cores=8\n")}, nil
				case strings.Contains(line, "/keys/first"):
					return core.CommandOutput{}, errors.New("connection refused")
				}
				return core.CommandOutput{Stdout: []byte(twoLoginOutput["alice@"+sshStorageHost])}, nil
			}
			synctest.Test(t, func(t *testing.T) {
				probes := newCapacityProbeState()
				sample := func(at uint64) {
					usage, _, _ := probes.sampleTargetWith(context.Background(), host, run)
					recordStorage(&capacityPollUpdate{target: host, Storage: usage.Storage, StorageSampledAtEpochSeconds: at})
				}
				sample(100)
				if view, known := targets.View(sshStorageHost, second); !known || view.FilesystemFor("/tmp") == nil {
					t.Fatalf("the second connection was not measured: %+v", view)
				}
				if view, known := targets.View(sshStorageHost, first); known {
					t.Fatalf("the broken connection reads as measured: %+v", view)
				}
				if len(probes.freeSpace) != 1 {
					t.Fatalf("the broken connection did not back off alone: %v", probes.freeSpace)
				}
				targets.ObserveNoSpaceAt(sshStorageHost, second, nil, "No space left on device", 110)
				if view, _ := targets.View(sshStorageHost, second); view.UnattributedNoSpace == nil {
					t.Fatal("the failed write did not hold the second connection")
				}
				sample(200)
				if view, _ := targets.View(sshStorageHost, second); view.UnattributedNoSpace != nil {
					t.Fatalf("the connection's fresh sample did not clear its hold: %+v", view)
				}
			})
		})
	}
}

// Each login's free-space probe keeps a wait of its own: one that hangs is
// run less often and reported once, while the other login's storage and the
// host's CPU and memory keep every round, and each answers again on its own.
func TestEachLoginsHungFreeSpaceProbeWaitsAlone(t *testing.T) {
	const alice, bob = "alice@" + sshStorageHost, "bob@" + sshStorageHost
	for _, tc := range []struct {
		name string
		hung []string
	}{
		{"one login hangs", []string{bob}},
		{"both logins hang", []string{alice, bob}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateTestStore(t)
			host := twoLoginHost(t)
			synctest.Test(t, func(t *testing.T) {
				f := newSSHStorageFixture(t)
				hung := map[string]bool{}
				for _, destination := range tc.hung {
					hung[destination] = true
				}
				answer := twoLoginRunner(nil)
				f.run = func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
					storage := strings.Contains(strings.Join(command.Args, " "), "df -Pk")
					kind := "capacity " + *command.SSHDestination
					if storage {
						kind = "storage " + *command.SSHDestination
					}
					f.mu.Lock()
					f.starts[kind] = append(f.starts[kind], int(time.Since(f.began)/time.Second))
					hangs := storage && hung[*command.SSHDestination]
					f.mu.Unlock()
					if hangs {
						<-ctx.Done()
						return core.CommandOutput{}, ctx.Err()
					}
					return answer(ctx, command)
				}
				f.publish(0, host)
				f.at(450)
				for _, destination := range []string{alice, bob} {
					f.expectStarts("hung", "capacity "+destination, everyRound(0, 450)...)
					want := everyRound(0, 450)
					if hung[destination] {
						want = []int{0, 30, 90, 210, 450}
					}
					f.expectStarts("hung", "storage "+destination, want...)
				}
				logs := f.takeLogs()
				for _, destination := range tc.hung {
					line := `level=WARN msg="free-space probe failed" target_id=ssh:build.example error="free-space probe timed out: deadline has elapsed" retry_in_ms=30000 ssh_destination=` + destination
					if !strings.Contains(logs, line) {
						t.Fatalf("no %q in logs:\n%s", line, logs)
					}
				}
				if strings.Count(logs, "level=WARN") != len(tc.hung) || strings.Contains(logs, `msg="capacity probe failed"`) {
					t.Fatalf("logs:\n%s", logs)
				}
				if reading := f.reading(); reading.ProbeError != nil || reading.Usage == nil || reading.Usage.CPUPercent == nil {
					t.Fatalf("the host's CPU and memory were not published: %+v", reading)
				}
				view, _ := targets.View(sshStorageHost, probeConnection(t, host, alice))
				if (view.FilesystemFor("/home/alice/.local/share/hel/workers") != nil) == hung[alice] {
					t.Fatalf("alice's storage on the board: %+v", view.Filesystems)
				}

				// After the 450 failure the next attempt is at 930.
				f.mu.Lock()
				clear(hung)
				f.mu.Unlock()
				f.at(930)
				f.expectStarts("recovered", "storage "+bob, 930)
				logs = f.takeLogs()
				for _, destination := range tc.hung {
					line := `level=INFO msg="free-space probe answered again" target_id=ssh:build.example ssh_destination=` + destination
					if strings.Count(logs, line) != 1 {
						t.Fatalf("no single %q in logs:\n%s", line, logs)
					}
				}
				view, _ = targets.View(sshStorageHost, probeConnection(t, host, alice))
				bobView, _ := targets.View(sshStorageHost, probeConnection(t, host, bob))
				if view.FilesystemFor("/home/alice/.local/share/hel/workers") == nil || bobView.FilesystemFor("/home/bob/.local/share/containers") == nil {
					t.Fatalf("a login's storage is missing from the board: %+v %+v", view.Filesystems, bobView.Filesystems)
				}
			})
		})
	}
}

// A full-disk report that comes while a timer round measures one login, the
// other's free-space probe sitting out its wait, is not answered by the one
// login: the report's follow-up measures every login at once, and a login
// that still fails there does not start another.
func TestAFullDiskReportDuringARoundThatSkipsALoginMeasuresEveryLogin(t *testing.T) {
	const alice, bob = "alice@" + sshStorageHost, "bob@" + sshStorageHost
	isolateTestStore(t)
	host := twoLoginHost(t)
	synctest.Test(t, func(t *testing.T) {
		f := newSSHStorageFixture(t)
		answer := twoLoginRunner(nil)
		f.run = func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
			kind := "capacity"
			if strings.Contains(strings.Join(command.Args, " "), "df -Pk") {
				kind = "storage " + *command.SSHDestination
			}
			f.mu.Lock()
			f.starts[kind] = append(f.starts[kind], int(time.Since(f.began)/time.Second))
			f.mu.Unlock()
			switch kind {
			case "storage " + bob:
				<-ctx.Done()
				return core.CommandOutput{}, ctx.Err()
			case "storage " + alice:
				// Long enough for a report to come while it measures.
				time.Sleep(5 * time.Second)
			}
			return answer(ctx, command)
		}
		f.publish(0, host)
		// bob failed at 0 and 30, so the round at 60 measures alice alone.
		f.at(61)
		f.expectStarts("before", "storage "+bob, 0, 30)
		f.reports.Add(sshStorageHost)
		synctest.Wait()
		f.at(89)
		f.expectStarts("the report", "storage "+alice, 0, 30, 60, 65)
		f.expectStarts("the report", "storage "+bob, 65)
	})
}

// connectionAnswer is how one login of twoConnectionHost answers its CPU and
// memory probe: "hang" until the probe is stopped, "fail" or "panic" at
// once, or "answer" with a reading, or "garble" it, after delay.
type connectionAnswer struct {
	how   string
	delay time.Duration
}

// twoConnectionHost is cap.example reached by alice's target "a" and bob's
// target "b": both bare (kinds ""), both Nitro ("nitro"), or alice's Podman
// beside bob's Nitro ("mixed").
func twoConnectionHost(t *testing.T, kinds string) core.DeploymentCapacityTarget {
	t.Helper()
	template := func(user string) core.TargetTemplate {
		ssh := core.SshConnection{Host: "cap.example", User: new(user)}
		switch {
		case kinds == "nitro", kinds == "mixed" && user == "bob":
			return core.TargetTemplateSshNitro{SSH: ssh}
		case kinds == "mixed":
			return core.TargetTemplateSshPodman{SSH: ssh}
		}
		return core.TargetTemplateSshBare{SSH: ssh}
	}
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{"a": template("alice"), "b": template("bob")}
	state := core.NewStateState()
	probed := targets.DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
	index := slices.IndexFunc(probed, func(target core.DeploymentCapacityTarget) bool {
		return target.ID == core.SSHCapacityHostID("cap.example")
	})
	if index < 0 || len(probed[index].Probes) != 2 {
		t.Fatalf("no host with two capacity probes among %+v", probed)
	}
	return probed[index]
}

// An SSH host's CPU and memory come from its earliest connection, in order,
// that answers. A connection that hangs or fails costs the host nothing when
// another answers, every login of a host with Nitro targets reports the
// sandbox pool, whatever runtime it is configured for, a panic in any
// connection holds the host, and nothing the probe started outlives it.
func TestAnSSHHostsCPUAndMemoryComeFromItsEarliestConnectionThatAnswers(t *testing.T) {
	const pool = "memory.pool.total=4194304\nmemory.pool.free=3145728\n"
	cpu := map[string]string{"alice": "10", "bob": "20"}
	for _, test := range []struct {
		name       string
		kinds      string
		noDriver   bool
		alice, bob connectionAnswer
		cancelAt   time.Duration
		// wantFrom is the login whose reading wins, "" for none; wantPool
		// says it is a Nitro pool; wantErr is in the failure.
		wantFrom string
		wantPool bool
		wantErr  string
		wantHold bool
		wantAt   time.Duration
	}{
		{name: "the first connection hangs", alice: connectionAnswer{how: "hang"}, bob: connectionAnswer{how: "answer"}, wantFrom: "bob", wantAt: resourcePollTimeout},
		{name: "a later connection hangs", alice: connectionAnswer{how: "answer"}, bob: connectionAnswer{how: "hang"}, wantFrom: "alice"},
		{name: "the first connection fails", alice: connectionAnswer{how: "fail"}, bob: connectionAnswer{how: "answer"}, wantFrom: "bob"},
		{name: "both answer", alice: connectionAnswer{how: "answer", delay: time.Second}, bob: connectionAnswer{how: "answer"}, wantFrom: "alice", wantAt: time.Second},
		{name: "the first connection garbles its reading", alice: connectionAnswer{how: "garble"}, bob: connectionAnswer{how: "answer"}, wantErr: "memory.max"},
		{name: "the first connection panics", alice: connectionAnswer{how: "panic"}, bob: connectionAnswer{how: "answer"}, wantErr: "alice panicked", wantHold: true},
		{name: "a later connection panics", alice: connectionAnswer{how: "answer", delay: time.Second}, bob: connectionAnswer{how: "panic"}, wantErr: "bob panicked", wantHold: true, wantAt: time.Second},
		{name: "both fail", alice: connectionAnswer{how: "fail"}, bob: connectionAnswer{how: "fail"}, wantErr: "bob refused"},
		{name: "both hang", alice: connectionAnswer{how: "hang"}, bob: connectionAnswer{how: "hang"}, wantErr: "timed out", wantAt: resourcePollTimeout},
		{name: "the caller stops", alice: connectionAnswer{how: "hang"}, bob: connectionAnswer{how: "hang"}, cancelAt: time.Second, wantErr: context.Canceled.Error(), wantAt: time.Second},
		{name: "a failed Nitro connection yields to another login's pool", kinds: "nitro", alice: connectionAnswer{how: "fail"}, bob: connectionAnswer{how: "answer"}, wantFrom: "bob", wantPool: true},
		{name: "a hung Nitro connection yields to another pool at the deadline", kinds: "nitro", alice: connectionAnswer{how: "hang"}, bob: connectionAnswer{how: "answer"}, wantFrom: "bob", wantPool: true, wantAt: resourcePollTimeout},
		{name: "a host without the Nitro driver gives physical memory", kinds: "nitro", noDriver: true, alice: connectionAnswer{how: "answer", delay: time.Second}, bob: connectionAnswer{how: "answer"}, wantFrom: "alice", wantAt: time.Second},
		{name: "a mixed host's Podman login reports the pool", kinds: "mixed", alice: connectionAnswer{how: "answer", delay: time.Second}, bob: connectionAnswer{how: "answer"}, wantFrom: "alice", wantPool: true, wantAt: time.Second},
		{name: "a mixed host whose Podman login fails takes the pool from the Nitro login", kinds: "mixed", alice: connectionAnswer{how: "fail"}, bob: connectionAnswer{how: "answer"}, wantFrom: "bob", wantPool: true},
		{name: "a mixed host whose Nitro login fails keeps the pool", kinds: "mixed", alice: connectionAnswer{how: "answer"}, bob: connectionAnswer{how: "fail"}, wantFrom: "alice", wantPool: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			isolateTestStore(t)
			host := twoConnectionHost(t, test.kinds)
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				running := map[string]bool{}
				run := func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
					if strings.Contains(strings.Join(command.Args, " "), "df -Pk") {
						return core.CommandOutput{}, nil
					}
					login, _, _ := strings.Cut(*command.SSHDestination, "@")
					answer := map[string]connectionAnswer{"alice": test.alice, "bob": test.bob}[login]
					mu.Lock()
					running[login] = true
					mu.Unlock()
					defer func() {
						mu.Lock()
						running[login] = false
						mu.Unlock()
					}()
					switch answer.how {
					case "hang":
						<-ctx.Done()
						return core.CommandOutput{}, fmt.Errorf("wait for %s: deadline has elapsed", command.Purpose)
					case "fail":
						return core.CommandOutput{}, errors.New(login + " refused")
					case "panic":
						panic(login + " panicked")
					}
					timer := time.NewTimer(answer.delay)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-ctx.Done():
						return core.CommandOutput{}, ctx.Err()
					}
					if answer.how == "garble" {
						return core.CommandOutput{Stdout: []byte("cpu.percent=10\n")}, nil
					}
					output := "cpu.percent=" + cpu[login] + "\nmemory.current=1000\nmemory.max=4000\nlogical.cores=8\n"
					if strings.Contains(command.Args[len(command.Args)-1], "memory.pool.total=") && !test.noDriver {
						output += pool
					}
					return core.CommandOutput{Stdout: []byte(output)}, nil
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if test.cancelAt != 0 {
					time.AfterFunc(test.cancelAt, cancel)
				}
				started := time.Now()
				usage, found, err := newCapacityProbeState().sampleTargetWith(ctx, host, run)
				if elapsed := time.Since(started); elapsed != test.wantAt {
					t.Errorf("the sample took %v, want %v", elapsed, test.wantAt)
				}
				mu.Lock()
				for login, live := range running {
					if live {
						t.Errorf("%s's probe outlived the sample", login)
					}
				}
				mu.Unlock()
				if test.wantFrom == "" {
					if err == nil || found || !strings.Contains(err.Error(), test.wantErr) {
						t.Fatalf("found=%t err=%v, want a failure naming %q", found, err, test.wantErr)
					}
					if _, held := capacityProbePanicOf(err); held != test.wantHold {
						t.Fatalf("the failure %v holds the target: %t, want %t", err, held, test.wantHold)
					}
					return
				}
				if err != nil || !found || usage.CPUPercent == nil {
					t.Fatalf("found=%t err=%v usage=%+v", found, err, usage)
				}
				if got := fmt.Sprint(*usage.CPUPercent); got != cpu[test.wantFrom] {
					t.Errorf("the reading came from the login with cpu %s, want %s's", got, test.wantFrom)
				}
				if pooled := usage.PhysicalMemory != nil; pooled != test.wantPool || pooled && usage.MemoryTotalBytes != 4*1024*1024 {
					t.Errorf("pool=%t total=%d, want pool=%t", pooled, usage.MemoryTotalBytes, test.wantPool)
				}
			})
		})
	}
}
