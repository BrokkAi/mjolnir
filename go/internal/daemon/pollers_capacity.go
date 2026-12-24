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
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
// sampleTarget. It ends when the target feed's sender closes or the
// update receiver closes.
func spawnDaemonCapacityPoller(probes *capacityProbeState) (*async.WatchSender[capacityProbeSet], *targets.FullHostReports, *async.MpscReceiver[capacityPollUpdate]) {
	return spawnCapacityPollerWithState(probes.sampleTarget, probes)
}

// capacityProbeExpectedStop reports whether err is a typed cancellation or
// shutdown rather than a failure of the probe task.
func capacityProbeExpectedStop(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, core.ErrOperationCancelled) ||
		core.IsRuntimeShuttingDown(err)
}

// capacityProbeFailure carries a recovered panic from a probe task alongside
// the error reported to callers. Timeout callers still report the timeout; the
// panic cause tells the probe owner to hold the target until its inputs change.
type capacityProbeFailure struct {
	err      error
	cause    error
	timedOut bool
}

func (f *capacityProbeFailure) Error() string { return f.err.Error() }
func (f *capacityProbeFailure) Unwrap() error { return f.err }

type capacityProbePanic struct {
	cause    error
	timedOut bool
}

func capacityProbePanicOf(err error) (capacityProbePanic, bool) {
	var failure *capacityProbeFailure
	if errors.As(err, &failure) {
		return capacityProbePanic{cause: failure.cause, timedOut: failure.timedOut}, true
	}
	return capacityProbePanic{}, false
}

// capacityProbeState owns what earlier probes decide about the next one. A
// target whose probe task panicked is not sampled again while it keeps the same
// schedule identity and refresh generation; a changed target or a new refresh
// request admits one retry. A target whose probe failed waits longer between
// timer rounds the longer it keeps failing.
type capacityProbeState struct {
	mu       sync.Mutex
	panicked map[string]capacityProbeHold
	outages  map[string]*capacityOutage
	// localStorage is the free-space probe of this machine, which can fail
	// while CPU and memory still publish.
	localStorage failureLog
}

// capacityOutage is one target's run of failed probes. It ends when a probe
// succeeds, or when the target changes or leaves the configuration.
type capacityOutage struct {
	target     core.DeploymentCapacityTarget
	generation uint64
	since      time.Time
	log        failureLog
	// failures and skipRounds are the wait, counted in timer rounds. A refresh
	// or a launch on the host restarts it; the failures already reported stay
	// reported.
	failures   int
	skipRounds int
}

// failureLog reports each distinct failure of one operation once until the
// operation succeeds. A dead host can alternate between two errors, such as
// SSH's own timeout and the probe's, so the last error alone is not enough.
type failureLog struct{ reported map[string]struct{} }

func (l *failureLog) level(text string) slog.Level {
	if _, known := l.reported[text]; known {
		return slog.LevelDebug
	}
	if l.reported == nil {
		l.reported = map[string]struct{}{}
	}
	l.reported[text] = struct{}{}
	return slog.LevelWarn
}

// admitRound reports whether a timer round probes the target, and counts the
// round against its wait when it does not.
func (s *capacityProbeState) admitRound(targetID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	outage := s.outages[targetID]
	if outage == nil || outage.skipRounds == 0 {
		return true
	}
	outage.skipRounds--
	return false
}

// restartWait makes the next timer round probe the target: a launch is about
// to use the host. A probe already running counts as the first of the restarted
// wait.
func (s *capacityProbeState) restartWait(targetID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if outage := s.outages[targetID]; outage != nil {
		outage.failures, outage.skipRounds = 0, 0
	}
}

// settle records how the poller's probe of a configured target ended, and
// reports it.
func (s *capacityProbeState) settle(target core.DeploymentCapacityTarget, generation uint64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	outage := s.outages[target.ID]
	if err == nil {
		if outage != nil {
			delete(s.outages, target.ID)
			slog.Info("capacity probe answered again", "target_id", target.ID, "outage_ms", uint64(time.Since(outage.since)/time.Millisecond))
		}
		return
	}
	if outage == nil {
		outage = &capacityOutage{target: target, generation: generation, since: time.Now()}
		s.outages[target.ID] = outage
	}
	// The first failure that answers a refresh restarts the wait. One probe
	// runs at a time, so a failure from before the refresh came earlier.
	if generation > outage.generation {
		outage.generation, outage.failures, outage.skipRounds = generation, 0, 0
	}
	// An extra probe for a full disk leaves the rounds still to skip as they
	// are. With none left, it stands in for the next round's probe.
	if outage.skipRounds == 0 {
		outage.failures++
		delay := hostRetryDelays[min(outage.failures, len(hostRetryDelays))-1]
		outage.skipRounds = int(delay/CapacityPollInterval) - 1
	}
	text := err.Error()
	slog.Log(context.Background(), outage.log.level(text), "capacity probe failed", "target_id", target.ID, "error", text,
		"retry_in_ms", uint64(time.Duration(outage.skipRounds+1)*CapacityPollInterval/time.Millisecond))
}

// settleLocalStorage reports how the free-space probe of this machine ended.
// It has no wait of its own: CPU and memory still need their round.
func (s *capacityProbeState) settleLocalStorage(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		text := errorChainText(err)
		slog.Log(context.Background(), s.localStorage.level(text), "local free-space probe failed", "error", text)
	} else if s.localStorage.reported != nil {
		s.localStorage.reported = nil
		slog.Info("local free-space probe answered again")
	}
}

type capacityProbeHold struct {
	target     core.DeploymentCapacityTarget
	generation uint64
	err        error
}

func newCapacityProbeState() *capacityProbeState {
	return &capacityProbeState{panicked: map[string]capacityProbeHold{}, outages: map[string]*capacityOutage{}}
}

func (s *capacityProbeState) held(target *core.DeploymentCapacityTarget, generation uint64) (error, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, ok := s.panicked[target.ID]
	if !ok {
		return nil, false
	}
	if generation > hold.generation || !target.SameScheduleIdentity(&hold.target) {
		delete(s.panicked, target.ID)
		return nil, false
	}
	return hold.err, true
}

func (s *capacityProbeState) reconcile(targets []core.DeploymentCapacityTarget, generation uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, hold := range s.panicked {
		if generation > hold.generation {
			delete(s.panicked, id)
			continue
		}
		index := slices.IndexFunc(targets, func(target core.DeploymentCapacityTarget) bool { return target.ID == id })
		if index < 0 || !targets[index].SameScheduleIdentity(&hold.target) {
			delete(s.panicked, id)
		}
	}
	for id, outage := range s.outages {
		if !slices.ContainsFunc(targets, func(target core.DeploymentCapacityTarget) bool { return target.SameScheduleIdentity(&outage.target) }) {
			delete(s.outages, id)
		}
	}
}

func logCapacityProbePanic(targetID string, panicErr error, timedOut bool) {
	if timedOut {
		slog.Error("timed-out capacity probe task failed", "target_id", targetID, "error", panicErr)
	} else {
		slog.Error("capacity probe task panicked", "target_id", targetID, "error", panicErr)
	}
}

func (s *capacityProbeState) recordPanic(target core.DeploymentCapacityTarget, generation uint64, resultErr, panicErr error, timedOut bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if hold, ok := s.panicked[target.ID]; ok {
		if hold.generation > generation {
			s.mu.Unlock()
			return
		}
		if hold.generation == generation && target.SameScheduleIdentity(&hold.target) {
			s.mu.Unlock()
			return
		}
	}
	s.panicked[target.ID] = capacityProbeHold{target: target, generation: generation, err: resultErr}
	s.mu.Unlock()
	logCapacityProbePanic(target.ID, panicErr, timedOut)
}

func (s *capacityProbeState) sample(ctx context.Context, generation uint64, target core.DeploymentCapacityTarget, collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) (core.DeploymentCapacityUsage, bool, error) {
	if err, held := s.held(&target, generation); held {
		return core.DeploymentCapacityUsage{}, false, err
	}
	usage, found, err := collect(ctx, target)
	if err != nil {
		if panicInfo, ok := capacityProbePanicOf(err); ok {
			s.recordPanic(target, generation, err, panicInfo.cause, panicInfo.timedOut)
		}
	}
	return usage, found, err
}

// Sample one deployment host now. The periodic poller and launch admission
// share this path so both apply the same timeout and local/remote rules.
func (s *capacityProbeState) sampleTarget(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	if target.ProbeError != nil {
		return core.DeploymentCapacityUsage{}, false, fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	if target.Local {
		usage, err := collectLocalCapacityWith(ctx, collectLocalCapacity)
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		storage, err := collectLocalStorage(ctx, &target)
		// A probe stopped by its caller says nothing about the disk.
		if ctx.Err() == nil {
			s.settleLocalStorage(err)
		}
		usage.Storage = storage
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
			return core.DeploymentCapacityUsage{}, false, &capacityProbeFailure{err: err, cause: err}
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
			if panicInfo, ok := capacityProbePanicOf(err); ok {
				return core.DeploymentCapacityUsage{}, false, &capacityProbeFailure{
					err:      errors.New("capacity probe timed out: deadline has elapsed"),
					cause:    panicInfo.cause,
					timedOut: true,
				}
			}
			slog.Debug("an abandoned capacity probe ended", "target_id", target.ID, "error", err)
		}
		return core.DeploymentCapacityUsage{}, false, errors.New("capacity probe timed out: deadline has elapsed")
	case <-ctx.Done():
		cancel()
		if _, _, err := finished(); err != nil {
			if panicInfo, ok := capacityProbePanicOf(err); ok {
				return core.DeploymentCapacityUsage{}, false, &capacityProbeFailure{err: ctx.Err(), cause: panicInfo.cause}
			}
			slog.Debug("an abandoned capacity probe ended", "target_id", target.ID, "error", err)
		}
		return core.DeploymentCapacityUsage{}, false, ctx.Err()
	}
}

// spawnCapacityPollerWith is the capacity poller over collect: one probe task
// per target, started on the interval, on a refresh, on a report that the
// target's disk is full and on a changed target, and never two at once for one
// target.
func spawnCapacityPollerWith(collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) (*async.WatchSender[capacityProbeSet], *targets.FullHostReports, *async.MpscReceiver[capacityPollUpdate]) {
	return spawnCapacityPollerWithState(collect, newCapacityProbeState())
}

func spawnCapacityPollerWithState(collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error), probes *capacityProbeState) (*async.WatchSender[capacityProbeSet], *targets.FullHostReports, *async.MpscReceiver[capacityPollUpdate]) {
	targetsTx, targetsRx := async.NewWatch(capacityProbeSet{})
	updatesTx, updatesRx := async.NewMpsc[capacityPollUpdate](64)
	reports := targets.NewFullHostReports()
	goLogged("the capacity poller", func() {
		runCapacityPoller(collect, probes, targetsRx, updatesTx, reports)
	})
	return targetsTx, reports, updatesRx
}

func runCapacityPoller(collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error), probes *capacityProbeState, targetsRx *async.WatchReceiver[capacityProbeSet], updates async.MpscSender[capacityPollUpdate], reports *targets.FullHostReports) {
	ctx := context.Background()
	defer targetsRx.Close()
	var inputs capacityProbeSet
	samples := newCapacitySamples(ctx, probes)
	// A pass slower than the interval collapses the ticks it missed instead
	// of stacking another behind it.
	interval := time.NewTicker(CapacityPollInterval)
	defer interval.Stop()
loop:
	for {
		round := false
		var fullHosts map[string]struct{}
		select {
		case <-updates.Closed():
			break loop
		case <-interval.C:
			round = true
		case <-targetsRx.ChangedReady():
			if err := targetsRx.Changed(ctx); err != nil {
				slog.Debug("capacity poll target feed closed; stopping capacity poller")
				break loop
			}
		case <-reports.Ready():
			fullHosts = reports.Take()
			for _, probe := range samples.running {
				probe.diskFull = probe.diskFull || writesToAny(&probe.target, fullHosts)
			}
		case <-samples.tasks.Ready():
			joined, ok := samples.tasks.TryJoinNext()
			if !ok {
				continue
			}
			var result async.Result[*core.DeploymentCapacityUsage]
			if joined.Err != nil {
				result.Err = &capacityProbeFailure{
					err:   fmt.Errorf("capacity probe task failed: %w", joined.Err),
					cause: joined.Err,
				}
			} else {
				result = joined.Value
			}
			running := samples.running[joined.ID]
			delete(samples.running, joined.ID)
			sampled, refreshGeneration := running.target, running.generation
			panicInfo, panicked := capacityProbePanicOf(result.Err)
			permit, err := updates.Reserve(ctx)
			if err != nil {
				break loop
			}
			// Revalidate after waiting for output capacity. If an
			// input change is pending, changed() will start its probes.
			latest := targetsRx.Borrow()
			index := slices.IndexFunc(latest.targets, func(target core.DeploymentCapacityTarget) bool { return target.ID == sampled.ID })
			if index < 0 {
				if panicked {
					logCapacityProbePanic(sampled.ID, panicInfo.cause, panicInfo.timedOut)
				}
				permit.Drop()
				continue
			}
			current := latest.targets[index]
			targetChanged := !current.SameScheduleIdentity(&sampled)
			if panicked {
				if targetChanged || latest.refreshGeneration != refreshGeneration {
					logCapacityProbePanic(sampled.ID, panicInfo.cause, panicInfo.timedOut)
				} else {
					probes.recordPanic(sampled, refreshGeneration, result.Err, panicInfo.cause, panicInfo.timedOut)
				}
			}
			if !targetChanged {
				if !panicked {
					probes.settle(sampled, refreshGeneration, result.Err)
				}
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
			// the old probe was busy, so start the follow-up here. A failed
			// probe cannot answer a full-disk report that arrived while it
			// ran either, and its wait would keep writes refused.
			if (targetChanged || latest.refreshGeneration > refreshGeneration || running.diskFull && result.Err != nil) &&
				inputs.refreshGeneration == latest.refreshGeneration &&
				slices.ContainsFunc(inputs.targets, func(known core.DeploymentCapacityTarget) bool {
					return known.SameScheduleIdentity(&current)
				}) {
				samples.schedule([]core.DeploymentCapacityTarget{current}, latest.refreshGeneration, collect)
			}
			continue
		}
		// A timer or disk-full report can win the select while a newer
		// target publication is ready. Schedule against that publication
		// and consume it here so changed() cannot schedule it a second time.
		latest := targetsRx.BorrowAndUpdate()
		probes.reconcile(latest.targets, latest.refreshGeneration)
		var due []core.DeploymentCapacityTarget
		for _, target := range latest.targets {
			if writesToAny(&target, fullHosts) ||
				latest.refreshGeneration != inputs.refreshGeneration ||
				!slices.ContainsFunc(inputs.targets, func(known core.DeploymentCapacityTarget) bool {
					return known.SameScheduleIdentity(&target)
				}) ||
				round && probes.admitRound(target.ID) {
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
		case joined.Err != nil && !errors.Is(joined.Err, async.ErrAborted):
			slog.Error("capacity probe task failed during shutdown", "error", joined.Err)
		}
	}
}

type capacitySamples struct {
	// ctx is the parent of every probe's task.
	ctx     context.Context
	probes  *capacityProbeState
	tasks   *async.JoinSet[async.Result[*core.DeploymentCapacityUsage]]
	running map[uint64]*runningCapacityProbe
}

type runningCapacityProbe struct {
	target core.DeploymentCapacityTarget
	// generation is the refresh count taken before the probe began.
	generation uint64
	// diskFull is set when a disk of the target was reported full while the
	// probe ran.
	diskFull bool
}

// Rust: `CapacitySamples::new`.
func newCapacitySamples(ctx context.Context, probes *capacityProbeState) capacitySamples {
	return capacitySamples{
		ctx:     ctx,
		probes:  probes,
		tasks:   async.NewJoinSet[async.Result[*core.DeploymentCapacityUsage]](),
		running: map[uint64]*runningCapacityProbe{},
	}
}

func (c *capacitySamples) schedule(targetsArg []core.DeploymentCapacityTarget, generation uint64, collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) {
	for _, target := range targetsArg {
		if _, held := c.probes.held(&target, generation); held {
			continue
		}
		busy := false
		for _, running := range c.running {
			if running.target.ID == target.ID {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		sampled := target
		handle := c.tasks.Spawn(c.ctx, func(ctx context.Context) async.Result[*core.DeploymentCapacityUsage] {
			started := time.Now()
			usage, found, err := collect(ctx, sampled)
			slog.Debug("capacity probe completed",
				"target_id", sampled.ID,
				"elapsed_ms", uint64(time.Since(started)/time.Millisecond),
				"success", err == nil)
			if err != nil {
				resultErr := errors.New(errorChainText(err))
				if panicInfo, panicked := capacityProbePanicOf(err); panicked {
					resultErr = &capacityProbeFailure{err: resultErr, cause: panicInfo.cause, timedOut: panicInfo.timedOut}
				}
				return async.Result[*core.DeploymentCapacityUsage]{Err: resultErr}
			}
			if !found {
				return async.Result[*core.DeploymentCapacityUsage]{}
			}
			return async.Result[*core.DeploymentCapacityUsage]{Value: &usage}
		})
		c.running[handle.ID()] = &runningCapacityProbe{target: target, generation: generation}
	}
}

type capacityResourceRunner func(context.Context, *core.CommandSpec) (core.CommandOutput, error)

func collectCapacity(ctx context.Context, target *core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	return collectCapacityWith(ctx, target, executeResourceCommand)
}

func collectCapacityWith(ctx context.Context, target *core.DeploymentCapacityTarget, run capacityResourceRunner) (core.DeploymentCapacityUsage, bool, error) {
	if target.ProbeError != nil {
		return core.DeploymentCapacityUsage{}, false, fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	switch target.Kind {
	case core.DeploymentCapacityKindHost:
		var lastError error
		for index := range target.Probes {
			command := &target.Probes[index]
			output, err := run(ctx, command)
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
		tasks := async.NewJoinSet[probed]()
		for _, probe := range target.Probes {
			command := probe
			tasks.Spawn(ctx, func(ctx context.Context) probed {
				output, err := run(ctx, &command)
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
				if errors.Is(failure, async.ErrAborted) {
					failure = fmt.Errorf("join EC2 capacity probe: %w", failure)
				} else {
					cause := failure
					failure = &capacityProbeFailure{
						err:   fmt.Errorf("join EC2 capacity probe: %w", cause),
						cause: cause,
					}
				}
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

// writesToAny reports whether target's probe measures the storage of one of
// hosts. It names them the way the probe names its own samples, because a
// target's ID and Host differ from that: an SSH host can be configured with
// its user, and an EC2 fleet has one host per instance.
func writesToAny(target *core.DeploymentCapacityTarget, hosts map[string]struct{}) bool {
	if target.Local {
		_, reported := hosts[core.LocalStorageHost]
		return reported
	}
	return slices.ContainsFunc(target.Probes, func(probe core.CommandSpec) bool {
		_, reported := hosts[probeStorageHost(&probe)]
		return reported
	})
}

// Measure local free space over the local target's storage paths. A failed
// measurement leaves storage unknown; CPU and memory still publish.
func collectLocalStorage(ctx context.Context, target *core.DeploymentCapacityTarget) ([]core.HostStorageSample, error) {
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
		return []core.HostStorageSample{}, err
	case len(result.filesystems) == 0:
		return []core.HostStorageSample{}, nil
	default:
		return []core.HostStorageSample{{
			Host:        core.LocalStorageHost,
			Home:        result.home,
			Filesystems: result.filesystems,
		}}, nil
	}
}

// joinLocalCapacitySample awaits a completed blocking sample before treating
// caller cancellation as the winner, so a panic that finished alongside the
// cancellation still reaches the probe's panic disposition.
func joinLocalCapacitySample[T any](sample *core.JoinHandle[T], ctx context.Context) (T, error) {
	select {
	case <-sample.Done():
		return sample.Join(context.Background())
	default:
	}
	select {
	case <-sample.Done():
		return sample.Join(context.Background())
	case <-ctx.Done():
		select {
		case <-sample.Done():
			return sample.Join(context.Background())
		default:
			var zero T
			return zero, ctx.Err()
		}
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
			slog.Debug("local capacity sample failed", "error", err)
		}
		return sampled{usage: usage, err: err}
	})
	timeout := time.NewTimer(resourcePollTimeout)
	defer timeout.Stop()
	select {
	case <-sample.Done():
		result, err := joinLocalCapacitySample(sample, ctx)
		if err != nil {
			if capacityProbeExpectedStop(err) {
				return core.DeploymentCapacityUsage{}, fmt.Errorf("join local capacity probe: %w", err)
			}
			return core.DeploymentCapacityUsage{}, &capacityProbeFailure{
				err:   fmt.Errorf("join local capacity probe: %w", err),
				cause: err,
			}
		}
		return result.usage, result.err
	case <-timeout.C:
		if result, err := joinLocalCapacitySample(sample, ctx); err != nil {
			if capacityProbeExpectedStop(err) {
				slog.Debug("timed-out capacity probe task failed", "error", err)
			} else {
				return core.DeploymentCapacityUsage{}, &capacityProbeFailure{
					err:      errors.New("capacity probe timed out"),
					cause:    err,
					timedOut: true,
				}
			}
		} else if result.err != nil {
			slog.Debug("timed-out capacity probe failed", "error", result.err)
		}
		return core.DeploymentCapacityUsage{}, errors.New("capacity probe timed out")
	case <-ctx.Done():
		select {
		case <-sample.Done():
			if _, err := sample.Join(context.Background()); err != nil && !capacityProbeExpectedStop(err) {
				return core.DeploymentCapacityUsage{}, &capacityProbeFailure{
					err:   fmt.Errorf("join local capacity probe: %w", err),
					cause: err,
				}
			}
		default:
		}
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
	stdio, err := targets.SpawnSessionProxy(ctx, spec, sshSession)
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
