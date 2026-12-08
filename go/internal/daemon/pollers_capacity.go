// Port of mj-daemon/src/pollers/capacity.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Probe definitions and the newest manual refresh they were derived for.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq
type capacityProbeSet struct {
	targets           []core.DeploymentCapacityTarget
	refreshGeneration uint64
}

func (c *capacityProbeSet) refreshing(reading *core.TargetCapacityState) bool {
	return reading.AnsweredRefresh < c.refreshGeneration
}

// spawnDaemonCapacityPoller is the daemon's capacity poller, over
// sampleCapacityTarget. It ends when the target feed's sender closes or the
// update receiver closes.
func spawnDaemonCapacityPoller() (*sessionruntime.WatchSender[capacityProbeSet], sessionruntime.MpscSender[struct{}], *sessionruntime.MpscReceiver[capacityPollUpdate]) {
	return spawnCapacityPollerWith(sampleCapacityTarget)
}

// Sample one deployment host now. The periodic poller and launch admission
// share this path so both apply the same timeout and local/remote rules.
func sampleCapacityTarget(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	if target.ProbeError != nil {
		return core.DeploymentCapacityUsage{}, false, fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	if target.Local {
		usage, err := collectLocalCapacityWith(ctx, collectLocalCapacity)
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		usage.Storage = collectLocalStorage(ctx, &target)
		return usage, true, nil
	}
	type collected struct {
		usage core.DeploymentCapacityUsage
		found bool
		err   error
	}
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The probe runs as a task whose panic the join reports.
	probe := core.Spawn(func() collected {
		usage, found, err := collectCapacity(probeCtx, &target)
		return collected{usage: usage, found: found, err: err}
	})
	timeout := time.NewTimer(resourcePollTimeout)
	defer timeout.Stop()
	finished := func() (core.DeploymentCapacityUsage, bool, error) {
		result, err := probe.Join(context.Background())
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		return result.usage, result.found, result.err
	}
	select {
	case <-probe.Done():
		return finished()
	case <-timeout.C:
		// The probe is abandoned and told to stop; it is awaited so nothing
		// outlives this call.
		cancel()
		if _, _, err := finished(); err != nil {
			slog.Debug("an abandoned capacity probe ended", "target_id", target.ID, "error", err)
		}
		return core.DeploymentCapacityUsage{}, false, errors.New("capacity probe timed out: deadline has elapsed")
	case <-ctx.Done():
		cancel()
		if _, _, err := finished(); err != nil {
			slog.Debug("an abandoned capacity probe ended", "target_id", target.ID, "error", err)
		}
		return core.DeploymentCapacityUsage{}, false, ctx.Err()
	}
}

// spawnCapacityPollerWith is the capacity poller over collect: one probe task
// per target, started on the interval, on a refresh trigger and on a changed
// target, and never two at once for one target.
func spawnCapacityPollerWith(collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) (*sessionruntime.WatchSender[capacityProbeSet], sessionruntime.MpscSender[struct{}], *sessionruntime.MpscReceiver[capacityPollUpdate]) {
	targetsTx, targetsRx := sessionruntime.NewWatch(capacityProbeSet{})
	updatesTx, updatesRx := sessionruntime.NewMpsc[capacityPollUpdate](64)
	triggersTx, triggersRx := sessionruntime.NewMpsc[struct{}](1)
	goLogged("the capacity poller", func() {
		runCapacityPoller(collect, targetsRx, updatesTx, triggersRx)
	})
	return targetsTx, triggersTx, updatesRx
}

func runCapacityPoller(collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error), targetsRx *sessionruntime.WatchReceiver[capacityProbeSet], updates sessionruntime.MpscSender[capacityPollUpdate], triggersRx *sessionruntime.MpscReceiver[struct{}]) {
	ctx := context.Background()
	defer targetsRx.Close()
	var inputs capacityProbeSet
	samples := newCapacitySamples(ctx)
	// A pass slower than the interval collapses the ticks it missed instead
	// of stacking another behind it.
	interval := time.NewTicker(CapacityPollInterval)
	defer interval.Stop()
loop:
	for {
		scheduleAll := false
		select {
		case <-updates.Closed():
			break loop
		case <-interval.C:
			scheduleAll = true
		case <-targetsRx.ChangedReady():
			if err := targetsRx.Changed(ctx); err != nil {
				slog.Debug("capacity poll target feed closed; stopping capacity poller")
				break loop
			}
		case <-triggersRx.Ready():
			if _, received, _ := triggersRx.TryRecv(); !received {
				break loop
			}
			scheduleAll = true
		case <-samples.tasks.Ready():
			joined, ok := samples.tasks.TryJoinNext()
			if !ok {
				continue
			}
			var result sessionruntime.Result[*core.DeploymentCapacityUsage]
			if joined.Err != nil {
				result.Err = fmt.Errorf("capacity probe task failed: %w", joined.Err)
			} else {
				result = joined.Value
			}
			running := samples.targets[joined.ID]
			delete(samples.targets, joined.ID)
			sampled, refreshGeneration := running.V0, running.V1
			if result.Err != nil {
				slog.Warn("capacity probe failed", "target_id", sampled.ID, "error", result.Err)
			}
			permit, err := updates.Reserve(ctx)
			if err != nil {
				break loop
			}
			// Revalidate after waiting for output capacity. If an
			// input change is pending, changed() will start its probes.
			latest := targetsRx.Borrow()
			index := slices.IndexFunc(latest.targets, func(target core.DeploymentCapacityTarget) bool { return target.ID == sampled.ID })
			if index < 0 {
				permit.Drop()
				continue
			}
			current := latest.targets[index]
			targetChanged := !current.SameScheduleIdentity(&sampled)
			if !targetChanged {
				permit.Send(capacityPollUpdate{
					target:                sampled,
					Result:                result,
					SampledAtEpochSeconds: core.EpochSeconds(),
					RefreshGeneration:     refreshGeneration,
				})
			} else {
				permit.Drop()
			}
			// A busy probe cannot answer a newer refresh or host identity.
			// If changed() already ran, it skipped this target while
			// the old probe was busy, so start the follow-up here.
			if (targetChanged || latest.refreshGeneration > refreshGeneration) &&
				inputs.refreshGeneration == latest.refreshGeneration &&
				slices.ContainsFunc(inputs.targets, func(known core.DeploymentCapacityTarget) bool {
					return known.SameScheduleIdentity(&current)
				}) {
				samples.schedule([]core.DeploymentCapacityTarget{current}, latest.refreshGeneration, collect)
			}
			continue
		}
		// A timer or disk-full trigger can win the select while a newer
		// target publication is ready. Schedule against that publication
		// and consume it here so changed() cannot schedule it a second time.
		latest := targetsRx.BorrowAndUpdate()
		var due []core.DeploymentCapacityTarget
		for _, target := range latest.targets {
			if scheduleAll ||
				latest.refreshGeneration != inputs.refreshGeneration ||
				!slices.ContainsFunc(inputs.targets, func(known core.DeploymentCapacityTarget) bool {
					return known.SameScheduleIdentity(&target)
				}) {
				due = append(due, target)
			}
		}
		samples.schedule(due, latest.refreshGeneration, collect)
		inputs = capacityProbeSet{targets: slices.Clone(latest.targets), refreshGeneration: latest.refreshGeneration}
	}
	samples.tasks.AbortAll()
	for {
		joined, ok := samples.tasks.JoinNext(ctx)
		if !ok {
			return
		}
		switch {
		case joined.Err == nil && joined.Value.Err != nil:
			slog.Warn("capacity probe failed during shutdown", "error", joined.Value.Err)
		case joined.Err != nil && !errors.Is(joined.Err, sessionruntime.ErrAborted):
			slog.Error("capacity probe task failed during shutdown", "error", joined.Err)
		}
	}
}

type capacitySamples struct {
	// ctx is the parent of every probe's task.
	ctx   context.Context
	tasks *sessionruntime.JoinSet[sessionruntime.Result[*core.DeploymentCapacityUsage]]
	// Each running probe's target and the refresh count taken before it began.
	targets map[uint64]struct {
		V0 core.DeploymentCapacityTarget
		V1 uint64
	}
}

// Rust: `CapacitySamples::new`.
func newCapacitySamples(ctx context.Context) capacitySamples {
	return capacitySamples{
		ctx:   ctx,
		tasks: sessionruntime.NewJoinSet[sessionruntime.Result[*core.DeploymentCapacityUsage]](),
		targets: map[uint64]struct {
			V0 core.DeploymentCapacityTarget
			V1 uint64
		}{},
	}
}

func (c *capacitySamples) schedule(targetsArg []core.DeploymentCapacityTarget, generation uint64, collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) {
	for _, target := range targetsArg {
		busy := false
		for _, running := range c.targets {
			if running.V0.ID == target.ID {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		sampled := target
		handle := c.tasks.Spawn(c.ctx, func(ctx context.Context) sessionruntime.Result[*core.DeploymentCapacityUsage] {
			started := time.Now()
			usage, found, err := collect(ctx, sampled)
			slog.Debug("capacity probe completed",
				"target_id", sampled.ID,
				"elapsed_ms", uint64(time.Since(started)/time.Millisecond),
				"success", err == nil)
			if err != nil {
				return sessionruntime.Result[*core.DeploymentCapacityUsage]{Err: errors.New(errorChainText(err))}
			}
			if !found {
				return sessionruntime.Result[*core.DeploymentCapacityUsage]{}
			}
			return sessionruntime.Result[*core.DeploymentCapacityUsage]{Value: &usage}
		})
		c.targets[handle.ID()] = struct {
			V0 core.DeploymentCapacityTarget
			V1 uint64
		}{target, generation}
	}
}

func collectCapacity(ctx context.Context, target *core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	if target.ProbeError != nil {
		return core.DeploymentCapacityUsage{}, false, fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	switch target.Kind {
	case core.DeploymentCapacityKindHost:
		var lastError error
		for index := range target.Probes {
			command := &target.Probes[index]
			output, err := executeResourceCommand(ctx, command)
			if err != nil {
				lastError = err
				continue
			}
			usage, err := targets.ParseHostCapacity(output.Stdout, probeStorageHost(command))
			if err != nil {
				return core.DeploymentCapacityUsage{}, false, err
			}
			return usage, true, nil
		}
		if lastError == nil {
			lastError = errors.New("no host probe is configured")
		}
		return core.DeploymentCapacityUsage{}, false, lastError
	default:
		if len(target.Probes) == 0 {
			return core.DeploymentCapacityUsage{}, false, nil
		}
		type probed struct {
			usage core.DeploymentCapacityUsage
			err   error
		}
		tasks := sessionruntime.NewJoinSet[probed]()
		for _, probe := range target.Probes {
			command := probe
			tasks.Spawn(ctx, func(ctx context.Context) probed {
				output, err := executeResourceCommand(ctx, &command)
				if err != nil {
					return probed{err: err}
				}
				usage, err := targets.ParseAWSAllocatedCapacity(output.Stdout, probeStorageHost(&command))
				return probed{usage: usage, err: err}
			})
		}
		usages := []core.DeploymentCapacityUsage{}
		for {
			joined, ok := tasks.JoinNext(ctx)
			if !ok {
				break
			}
			failure := joined.Err
			if failure != nil {
				failure = fmt.Errorf("join EC2 capacity probe: %w", failure)
			} else {
				failure = joined.Value.err
			}
			if failure != nil {
				// Dropping the set aborts what is still running.
				tasks.AbortAll()
				for {
					if _, more := tasks.JoinNext(context.Background()); !more {
						break
					}
				}
				return core.DeploymentCapacityUsage{}, false, failure
			}
			usages = append(usages, joined.Value.usage)
		}
		if err := ctx.Err(); err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		total, err := AggregateAwsCapacity(usages)
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		return total, true, nil
	}
}

func AggregateAwsCapacity(usages []core.DeploymentCapacityUsage) (core.DeploymentCapacityUsage, error) {
	diskTotal := uint64(0)
	total := core.DeploymentCapacityUsage{
		DiskTotalBytes: &diskTotal,
		Storage:        []core.HostStorageSample{},
	}
	for _, usage := range usages {
		total.Storage = append(total.Storage, usage.Storage...)
		memory := total.MemoryTotalBytes + usage.MemoryTotalBytes
		if memory < total.MemoryTotalBytes {
			return core.DeploymentCapacityUsage{}, errors.New("aggregate EC2 RAM overflow")
		}
		total.MemoryTotalBytes = memory
		cores := total.LogicalCores + usage.LogicalCores
		if cores < total.LogicalCores {
			return core.DeploymentCapacityUsage{}, errors.New("aggregate EC2 core count overflow")
		}
		total.LogicalCores = cores
		added := uint64(0)
		if usage.DiskTotalBytes != nil {
			added = *usage.DiskTotalBytes
		}
		disk := *total.DiskTotalBytes + added
		if disk < *total.DiskTotalBytes {
			return core.DeploymentCapacityUsage{}, errors.New("aggregate EC2 disk overflow")
		}
		total.DiskTotalBytes = &disk
	}
	return total, nil
}

func collectLocalCapacity() (core.DeploymentCapacityUsage, error) {
	sample, err := sampleSystemCapacity()
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	cpu := sample.cpuPercent
	usage := core.DeploymentCapacityUsage{
		MemoryPool:       false,
		CPUPercent:       &cpu,
		MemoryUsedBytes:  sample.memoryUsedBytes,
		MemoryTotalBytes: sample.memoryTotalBytes,
		LogicalCores:     sample.logicalCores,
		Storage:          []core.HostStorageSample{},
	}
	if instanceType, ok := localEC2InstanceType(); ok {
		usage.EC2InstanceType = &instanceType
	}
	return usage, nil
}

func localEC2InstanceType() (string, bool) {
	if runtime.GOOS != "linux" {
		return "", false
	}
	const dmi = "/sys/devices/virtual/dmi/id"
	vendor, err := os.ReadFile(dmi + "/sys_vendor")
	if err != nil || strings.TrimSpace(string(vendor)) != "Amazon EC2" {
		return "", false
	}
	product, err := os.ReadFile(dmi + "/product_name")
	if err != nil {
		return "", false
	}
	text := strings.TrimSpace(string(product))
	return text, text != ""
}

// The storage owner's name for the machine a probe ran on.
func probeStorageHost(command *core.CommandSpec) string {
	return core.StorageHostOfDestination(command.SSHDestination)
}

// Measure local free space over the local target's storage paths. A failed
// measurement leaves storage unknown; CPU and memory still publish.
func collectLocalStorage(ctx context.Context, target *core.DeploymentCapacityTarget) []core.HostStorageSample {
	paths := slices.Clone(target.LocalStoragePaths)
	type measured struct {
		home        *string
		filesystems []core.FilesystemSpace
		err         error
	}
	result, err := core.SpawnBlockingIn(ctx, func() measured {
		home, filesystems, err := targets.MeasureLocalStorage(paths, core.NewBoundedProcessExecutor(resourcePollTimeout))
		return measured{home: home, filesystems: filesystems, err: err}
	}).Join(ctx)
	if err != nil {
		err = fmt.Errorf("join the local free-space probe: %w", err)
	} else {
		err = result.err
	}
	switch {
	case err != nil:
		slog.Warn("local free-space probe failed", "error", errorChainText(err))
		return []core.HostStorageSample{}
	case len(result.filesystems) == 0:
		return []core.HostStorageSample{}
	default:
		return []core.HostStorageSample{{
			Host:        core.LocalStorageHost,
			Home:        result.home,
			Filesystems: result.filesystems,
		}}
	}
}

func collectLocalCapacityWith(ctx context.Context, collect func() (core.DeploymentCapacityUsage, error)) (core.DeploymentCapacityUsage, error) {
	type sampled struct {
		usage core.DeploymentCapacityUsage
		err   error
	}
	// A blocking sample cannot be cancelled. Keep its slot occupied
	// until it exits, even when the deadline has elapsed.
	sample := core.SpawnBlockingIn(ctx, func() sampled {
		usage, err := collect()
		// Shutdown can drop the awaiting future before this thread exits.
		if err != nil {
			slog.Warn("local capacity sample failed", "error", err)
		}
		return sampled{usage: usage, err: err}
	})
	timeout := time.NewTimer(resourcePollTimeout)
	defer timeout.Stop()
	select {
	case <-sample.Done():
		result, err := sample.Join(ctx)
		if err != nil {
			return core.DeploymentCapacityUsage{}, fmt.Errorf("join local capacity probe: %w", err)
		}
		return result.usage, result.err
	case <-timeout.C:
		if result, err := sample.Join(ctx); err != nil {
			slog.Error("timed-out capacity probe task failed", "error", err)
		} else if result.err != nil {
			slog.Warn("timed-out capacity probe failed", "error", result.err)
		}
		return core.DeploymentCapacityUsage{}, errors.New("capacity probe timed out")
	case <-ctx.Done():
		return core.DeploymentCapacityUsage{}, ctx.Err()
	}
}

// Run one resource probe. A probe the SSH server turned away never ran, so
// it is retried with the same backoff the executor and the relay use (launch
// finding R3-5); any other failure is reported at once.
func executeResourceCommand(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
	// The poller bounds the whole probe, retries included, with
	// `RESOURCE_POLL_TIMEOUT`; a refusal that outlasts the retry bound fails it sooner.
	retry := core.SshRefusalRetryForCommand(command)
	for {
		output, sshSession, err := runResourceCommand(ctx, command, retry.Walk())
		if err != nil {
			return core.CommandOutput{}, err
		}
		if output.Status == 0 {
			return output, nil
		}
		stderr := core.LossyUTF8(output.Stderr)
		// A probe that printed the start marker ran, so its status is its own.
		var refusal core.SshRefusal
		var refused bool
		if sshSession != nil {
			refusal, refused = sshSession.Gate().Refusal(output.Status, stderr)
		} else {
			refusal, refused = core.SSHRefusal(output.Status, stderr)
		}
		if command.SSHDestination != nil && refused {
			// The lease records what the refusal means while it is still held.
			walksOn := sshSession != nil && sshSession.NoteRefusal(refusal)
			// A lease owns no slot in Go: nothing to free before the wait.
			delay, err := retry.Next(refusal, walksOn, *command.SSHDestination, command.Purpose, stderr)
			if err != nil {
				return core.CommandOutput{}, fmt.Errorf("%s failed: %w", command.Purpose, err)
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return core.CommandOutput{}, ctx.Err()
			}
			continue
		}
		return core.CommandOutput{}, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(stderr))
	}
}

// Spawn one probe and collect its output, with the SSH session lease it ran
// on. The lease is returned so it outlives the child.
func runResourceCommand(ctx context.Context, command *core.CommandSpec, walk *core.SshWalk) (core.CommandOutput, *core.SshSessionLease, error) {
	// A remote probe is one session on a shared SSH connection; the lease is
	// held until the probe has exited.
	spec := command
	var sshSession *core.SshSessionLease
	if command.SSHSession != nil {
		requested := command.Clone()
		executor := core.CancellableProcessExecutorWithTimeout(core.SSHMasterOpenTimeout)
		cancelPreparation := executor.CancelOnDrop()
		defer cancelPreparation.Cancel()
		walked := *walk
		*walk = core.SshWalk{}
		type preparation struct {
			command core.CommandSpec
			lease   *core.SshSessionLease
			err     error
			walked  core.SshWalk
		}
		prepared, err := core.SpawnBlockingIn(ctx, func() preparation {
			session, err := requested.OpenSSHSession(executor, &walked)
			if err != nil {
				return preparation{err: err, walked: walked}
			}
			opened, lease := session.IntoParts()
			return preparation{command: opened, lease: lease, walked: walked}
		}).Join(ctx)
		if err != nil {
			return core.CommandOutput{}, nil, fmt.Errorf("join the SSH session lease for a resource probe: %w", err)
		}
		*walk = prepared.walked
		if prepared.err != nil {
			return core.CommandOutput{}, nil, prepared.err
		}
		spec = &prepared.command
		sshSession = prepared.lease
	}
	stdio, err := targets.SpawnSessionProxy(spec, sshSession)
	if err != nil {
		return core.CommandOutput{}, nil, fmt.Errorf("start %s: %w", spec.Purpose, err)
	}
	// The child is stopped when the probe ends, whichever way.
	defer stdio.Child.Close()
	// Resource probes do not read input; closing the writer gives a child
	// that waits for EOF the signal it expects.
	_ = stdio.Stdin.Close()
	type collected struct {
		bytes []byte
		err   error
	}
	collect := func(reader io.Reader) <-chan collected {
		done := make(chan collected, 1)
		go func() {
			bytes, err := targets.CollectBounded(reader, 8*1024*1024)
			done <- collected{bytes: bytes, err: err}
		}()
		return done
	}
	stdoutDone, stderrDone := collect(stdio.Stdout), collect(stdio.Stderr)
	// The deadline covers reading both streams and the child's exit.
	probeCtx, endProbe := context.WithTimeout(ctx, resourcePollTimeout)
	defer endProbe()
	var stdout, stderr collected
	gotStdout, gotStderr := false, false
	abandon := func() error {
		// Stopping the child closes its pipes, which ends the readers.
		stdio.Child.Close()
		if !gotStdout {
			<-stdoutDone
		}
		if !gotStderr {
			<-stderrDone
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("wait for %s: deadline has elapsed", spec.Purpose)
	}
	for !gotStdout || !gotStderr {
		var stdoutSignal, stderrSignal <-chan collected
		if !gotStdout {
			stdoutSignal = stdoutDone
		}
		if !gotStderr {
			stderrSignal = stderrDone
		}
		select {
		case stdout = <-stdoutSignal:
			gotStdout = true
		case stderr = <-stderrSignal:
			gotStderr = true
		case <-probeCtx.Done():
			return core.CommandOutput{}, nil, abandon()
		}
	}
	if stdout.err != nil {
		return core.CommandOutput{}, nil, fmt.Errorf("read %s: %w", spec.Purpose, stdout.err)
	}
	if stderr.err != nil {
		return core.CommandOutput{}, nil, fmt.Errorf("read %s: %w", spec.Purpose, stderr.err)
	}
	exit, err := stdio.Child.Wait(probeCtx)
	if err != nil {
		if probeCtx.Err() != nil {
			return core.CommandOutput{}, nil, abandon()
		}
		return core.CommandOutput{}, nil, fmt.Errorf("read %s: %w", spec.Purpose, err)
	}
	status := -1
	if code, ok := exit.Code(); ok {
		status = code
	}
	return core.CommandOutput{Status: status, Stdout: stdout.bytes, Stderr: stderr.bytes}, sshSession, nil
}
