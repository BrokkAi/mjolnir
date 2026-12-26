// Port of mj-daemon/src/pollers/capacity.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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
	// freeSpace are the machines whose free-space probe is failing: a host by
	// its target ID, and each fleet instance by its fleet's ID and its
	// storage host. Storage is measured apart from CPU and memory, so it can
	// fail while they still publish, and one instance's wait does not hold
	// back the others.
	freeSpace map[storageKey]*freeSpaceOutage
}

// storageKey names one machine's free-space wait; instance is empty for a
// host.
type storageKey struct{ targetID, instance string }

// freeSpaceOutage is a host's run of failed free-space probes. It ends when
// one answers, or when the host leaves the configuration.
type freeSpaceOutage struct {
	log core.FailureLog
	// probes are the storage probes that failed. Different ones, such as a
	// new session's directory, restart the wait.
	probes []core.CommandSpec
	// An SSH host's timer rounds measure its storage less often the longer
	// it keeps failing: `df` on a mount that stopped answering can hang on the
	// host past the probe's end, and each round would start another. This
	// machine's storage is measured every round.
	probeWait
}

// capacityOutage is one target's run of failed probes. It ends when a probe
// succeeds, or when the target changes or leaves the configuration.
type capacityOutage struct {
	target     core.DeploymentCapacityTarget
	generation uint64
	since      time.Time
	log        core.FailureLog
	// A refresh or a launch on the host restarts the wait; the failures already
	// reported stay reported.
	probeWait
}

// probeWait is how long a machine that does not answer is left alone, counted
// in timer rounds.
type probeWait struct {
	failures   int
	skipRounds int
}

// failed lengthens the wait. An extra probe, such as one for a full disk,
// leaves the rounds still to skip as they are. With none left, it stands in
// for the next round's probe.
func (w *probeWait) failed() {
	if w.skipRounds != 0 {
		return
	}
	w.failures++
	delay := hostRetryDelays[min(w.failures, len(hostRetryDelays))-1]
	w.skipRounds = int(delay/CapacityPollInterval) - 1
}

// admitRound reports whether the wait is over, and counts the round against it
// when it is not.
func (w *probeWait) admitRound() bool {
	if w.skipRounds == 0 {
		return true
	}
	w.skipRounds--
	return false
}

// admitRound reports whether a timer round probes the target. The round
// counts against every free-space wait of the target whether or not the
// target's own wait admits it, so the two waits do not compound. due are the
// fleet instances whose storage the round measures (a round the fleet sits
// out measures only theirs); freeSpaceDue says whether a probe of an SSH host
// in this round measures its storage.
func (s *capacityProbeState) admitRound(target *core.DeploymentCapacityTarget) (admitted bool, due map[string]struct{}, freeSpaceDue bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ready := func(instance string, probes []core.CommandSpec) bool {
		waiting := s.freeSpace[storageKey{target.ID, instance}]
		if waiting == nil {
			return true
		}
		if !sameCommands(waiting.probes, probes) {
			waiting.probeWait = probeWait{}
		}
		return waiting.admitRound()
	}
	freeSpaceDue = true
	if target.Kind == core.DeploymentCapacityKindAwsFleet {
		due = map[string]struct{}{}
		for i := range target.StorageProbes {
			host := probeStorageHost(&target.StorageProbes[i])
			if ready(host, target.StorageProbes[i:i+1]) {
				due[host] = struct{}{}
			}
		}
	} else if len(target.Probes) != 0 {
		freeSpaceDue = ready("", target.StorageProbes)
	}
	outage := s.outages[target.ID]
	return outage == nil || outage.admitRound(), due, freeSpaceDue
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
		outage.probeWait = probeWait{}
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
		outage.generation, outage.probeWait = generation, probeWait{}
	}
	outage.failed()
	text := err.Error()
	slog.Log(context.Background(), outage.log.Level(text), "capacity probe failed", "target_id", target.ID, "error", text,
		"retry_in_ms", uint64(time.Duration(outage.skipRounds+1)*CapacityPollInterval/time.Millisecond))
}

// settleFreeSpace records how the free-space probe of target ended, and
// reports it unless report is false: a host whose CPU and memory failed too is
// reported by that failure. A failing SSH host or fleet instance waits longer
// before its next timer round measures storage; CPU and memory keep their
// rounds. For a fleet, target holds the one instance's storage probe.
func (s *capacityProbeState) settleFreeSpace(target *core.DeploymentCapacityTarget, err error, report bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := storageKey{targetID: target.ID}
	if target.Kind == core.DeploymentCapacityKindAwsFleet {
		key.instance = probeStorageHost(&target.StorageProbes[0])
	}
	logger := slog.Default()
	if key.instance != "" {
		logger = logger.With("instance", key.instance)
	}
	outage := s.freeSpace[key]
	if err == nil {
		if outage != nil {
			delete(s.freeSpace, key)
			if outage.log.Succeeded() {
				logger.Info("free-space probe answered again", "target_id", target.ID)
			}
		}
		return
	}
	if outage == nil {
		outage = &freeSpaceOutage{}
		s.freeSpace[key] = outage
	}
	if !sameCommands(outage.probes, target.StorageProbes) {
		// Other probes start a new wait. The failures already reported stay
		// reported.
		outage.probes, outage.probeWait = slices.Clone(target.StorageProbes), probeWait{}
	}
	if len(target.StorageProbes) != 0 {
		outage.failed()
	}
	if !report {
		return
	}
	text := errorChainText(err)
	logger.Log(context.Background(), outage.log.Level(text), "free-space probe failed", "target_id", target.ID, "error", text,
		"retry_in_ms", uint64(time.Duration(outage.skipRounds+1)*CapacityPollInterval/time.Millisecond))
}

// restartFreeSpaceWait makes the probe about to start measure the host's
// storage: a probe that no timer round asked for (a refresh, a changed host,
// a full disk) restarts the host's free-space wait.
func (s *capacityProbeState) restartFreeSpaceWait(target *core.DeploymentCapacityTarget) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, outage := range s.freeSpace {
		if key.belongsTo(target) {
			outage.probeWait = probeWait{}
		}
	}
}

func (key storageKey) belongsTo(target *core.DeploymentCapacityTarget) bool {
	return key.targetID == target.ID && (key.instance == "" || slices.ContainsFunc(target.StorageProbes, func(cmd core.CommandSpec) bool { return probeStorageHost(&cmd) == key.instance }))
}

// sameCommands reports whether two lists of commands run the same programs
// with the same arguments.
func sameCommands(left, right []core.CommandSpec) bool {
	return slices.EqualFunc(left, right, func(a, b core.CommandSpec) bool {
		return a.Program == b.Program && slices.Equal(a.Args, b.Args)
	})
}

type capacityProbeHold struct {
	target     core.DeploymentCapacityTarget
	generation uint64
	err        error
}

func newCapacityProbeState() *capacityProbeState {
	return &capacityProbeState{panicked: map[string]capacityProbeHold{}, outages: map[string]*capacityOutage{}, freeSpace: map[storageKey]*freeSpaceOutage{}}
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
	for id := range s.freeSpace {
		if !slices.ContainsFunc(targets, func(target core.DeploymentCapacityTarget) bool { return id.belongsTo(&target) }) {
			delete(s.freeSpace, id)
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
//
// A failed probe of a fleet still returns the storage of the instances that
// answered, and nothing else in the usage.
func (s *capacityProbeState) sampleTarget(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	return s.sampleTargetWith(ctx, target, executeResourceCommand)
}

func (s *capacityProbeState) sampleTargetWith(ctx context.Context, target core.DeploymentCapacityTarget, run capacityResourceRunner) (core.DeploymentCapacityUsage, bool, error) {
	if target.Local {
		usage, err := collectLocalCapacityWith(ctx, collectLocalCapacity)
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		storage, err := collectLocalStorage(ctx, &target)
		// A probe stopped by its caller says nothing about the disk.
		if ctx.Err() == nil {
			s.settleFreeSpace(&target, err, true)
		}
		usage.Storage = storage
		return usage, true, nil
	}
	fleet := target.Kind == core.DeploymentCapacityKindAwsFleet
	measureStorage := func(ctx context.Context) ([]core.HostStorageSample, error) {
		if fleet {
			return s.collectFleetStorage(ctx, &target, run)
		}
		storage, err := boundedCapacityProbe(ctx, target.ID, "free-space probe", func(ctx context.Context) ([]core.HostStorageSample, error) {
			return collectHostStorage(ctx, &target, run)
		})
		if storage == nil {
			storage = []core.HostStorageSample{}
		}
		return storage, err
	}
	if len(target.Probes) == 0 {
		// A host no configured target reaches is measured for its storage
		// only, and that is the probe's outcome.
		storage, err := measureStorage(ctx)
		return core.DeploymentCapacityUsage{Storage: storage}, false, err
	}
	// A host's free space is measured beside its CPU and memory, each with
	// its own deadline: `df` on a mount that stops answering hangs until the
	// deadline, and must not cost the host its CPU and memory reading. A
	// probe whose storage is waiting after failures has no storage probes.
	var storage *core.JoinHandle[probeResult[[]core.HostStorageSample]]
	if len(target.StorageProbes) != 0 {
		storage = core.Spawn(func() probeResult[[]core.HostStorageSample] {
			samples, err := measureStorage(ctx)
			return probeResult[[]core.HostStorageSample]{value: samples, err: err}
		})
	}
	sampled, err := boundedCapacityProbe(ctx, target.ID, "capacity probe", func(ctx context.Context) (capacitySample, error) {
		usage, found, err := collectCapacityWith(ctx, &target, run)
		return capacitySample{usage: usage, found: found}, err
	})
	measured := probeResult[[]core.HostStorageSample]{value: []core.HostStorageSample{}}
	if storage != nil {
		joined, joinErr := storage.Join(context.Background())
		if joinErr != nil {
			joined = probeResult[[]core.HostStorageSample]{value: []core.HostStorageSample{}, err: fmt.Errorf("join the free-space probe: %w", joinErr)}
		}
		measured = joined
	}
	if fleet && measured.err != nil && ctx.Err() == nil {
		slog.Error("fleet free-space task failed", "target_id", target.ID, "error", measured.err)
	}
	if !fleet && storage != nil && ctx.Err() == nil {
		// The storage keeps its own wait whatever CPU and memory did. When
		// they failed too, that failure is the host's report.
		s.settleFreeSpace(&target, measured.err, err == nil)
	}
	if err != nil {
		// Its storage still counts if it answered.
		return core.DeploymentCapacityUsage{Storage: measured.value}, false, err
	}
	sampled.usage.Storage = measured.value
	return sampled.usage, sampled.found, nil
}

type capacitySample struct {
	usage core.DeploymentCapacityUsage
	found bool
}

type probeResult[T any] struct {
	value T
	err   error
}

// boundedCapacityProbe runs collect, the probe named what, as a task bounded
// by resourcePollTimeout, whose panic the join reports. A probe that outlasts
// the deadline is told to stop and awaited, so nothing outlives this call;
// what it collected by then is returned beside the timeout.
func boundedCapacityProbe[T any](ctx context.Context, targetID, what string, collect func(context.Context) (T, error)) (T, error) {
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	probe := core.Spawn(func() probeResult[T] {
		value, err := collect(probeCtx)
		return probeResult[T]{value: value, err: err}
	})
	timeout := time.NewTimer(resourcePollTimeout)
	defer timeout.Stop()
	finished := func() (T, error) {
		result, err := probe.Join(context.Background())
		if err != nil {
			var zero T
			return zero, &capacityProbeFailure{err: err, cause: err}
		}
		return result.value, result.err
	}
	select {
	case <-probe.Done():
		return finished()
	case <-timeout.C:
		cancel()
		value, err := finished()
		timedOut := errors.New(what + " timed out: deadline has elapsed")
		if err != nil {
			if panicInfo, ok := capacityProbePanicOf(err); ok {
				return value, &capacityProbeFailure{err: timedOut, cause: panicInfo.cause, timedOut: true}
			}
			slog.Debug("an abandoned capacity probe ended", "target_id", targetID, "error", err)
		}
		return value, timedOut
	case <-ctx.Done():
		cancel()
		var zero T
		if _, err := finished(); err != nil {
			if panicInfo, ok := capacityProbePanicOf(err); ok {
				return zero, &capacityProbeFailure{err: ctx.Err(), cause: panicInfo.cause}
			}
			slog.Debug("an abandoned capacity probe ended", "target_id", targetID, "error", err)
		}
		return zero, ctx.Err()
	}
}

// spawnCapacityPollerWith is the capacity poller over collect: one probe task
// per target, started on the interval, on a refresh, on a report that the
// target's disk is full and on a changed target, and never two at once for one
// target. For a fleet, a full disk probes only the instances that reported it.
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
		case <-samples.tasks.Ready():
			joined, ok := samples.tasks.TryJoinNext()
			if !ok {
				continue
			}
			outcome := joined.Value
			if joined.Err != nil {
				outcome = capacityProbeOutcome{}
				outcome.Err = &capacityProbeFailure{
					err:   fmt.Errorf("capacity probe task failed: %w", joined.Err),
					cause: joined.Err,
				}
			}
			running := samples.running[joined.ID]
			delete(samples.running, joined.ID)
			sampled, refreshGeneration := running.target, running.generation
			storageOnly := running.storageOf != nil
			panicInfo, panicked := capacityProbePanicOf(outcome.Err)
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
				// A storage probe holds nothing: the fleet's own probe finds the
				// same panic, and publishes it.
				if targetChanged || storageOnly || latest.refreshGeneration != refreshGeneration {
					logCapacityProbePanic(sampled.ID, panicInfo.cause, panicInfo.timedOut)
				} else {
					probes.recordPanic(sampled, refreshGeneration, outcome.Err, panicInfo.cause, panicInfo.timedOut)
				}
			}
			answered := outcome.answered()
			if !targetChanged {
				update := capacityPollUpdate{
					target:                       sampled,
					SampledAtEpochSeconds:        core.EpochSeconds(),
					Storage:                      outcome.storage,
					StorageSampledAtEpochSeconds: running.startedAtEpochSeconds,
					RefreshGeneration:            refreshGeneration,
				}
				if !storageOnly {
					update.Result = &outcome.Result
					if !panicked {
						probes.settle(sampled, refreshGeneration, outcome.Err)
					}
				}
				permit.Send(update)
			} else {
				permit.Drop()
			}
			// A busy probe cannot answer a newer refresh or host identity.
			// If changed() already ran, it skipped this target while
			// the old probe was busy, so start the follow-up here. A machine
			// that did not answer leaves a full-disk report that arrived
			// while the probe ran unanswered too, and a wait would keep writes
			// refused.
			whole := targetChanged || latest.refreshGeneration > refreshGeneration || running.wholeDue
			// A host whose CPU and memory answered can still leave its
			// storage unmeasured.
			var unanswered map[string]struct{}
			if !whole && (storageOnly || outcome.Err != nil || len(current.StorageProbes) != 0) {
				unanswered = hostsWrittenTo(&current, running.storageDue)
				maps.DeleteFunc(unanswered, func(host string, _ struct{}) bool { _, ok := answered[host]; return ok })
			}
			if (whole || len(unanswered) != 0) &&
				inputs.refreshGeneration == latest.refreshGeneration &&
				slices.ContainsFunc(inputs.targets, func(known core.DeploymentCapacityTarget) bool {
					return known.SameScheduleIdentity(&current)
				}) {
				samples.start(current, latest.refreshGeneration, unanswered, nil, false, true, collect)
			}
			continue
		}
		// A timer or disk-full report can win the select while a newer
		// target publication is ready. Schedule against that publication
		// and consume it here so changed() cannot schedule it a second time.
		latest := targetsRx.BorrowAndUpdate()
		probes.reconcile(latest.targets, latest.refreshGeneration)
		for _, target := range latest.targets {
			storageOf := hostsWrittenTo(&target, fullHosts)
			whole := latest.refreshGeneration != inputs.refreshGeneration ||
				!slices.ContainsFunc(inputs.targets, func(known core.DeploymentCapacityTarget) bool {
					return known.SameScheduleIdentity(&target)
				})
			timerRound, freeSpaceDue := round && !whole, true
			if timerRound {
				whole, storageOf, freeSpaceDue = probes.admitRound(&target)
			}
			var due map[string]struct{}
			if whole {
				if timerRound {
					due = storageOf
				}
				storageOf = nil
			} else if len(storageOf) == 0 {
				continue
			}
			if busy := samples.of(target.ID); busy != nil {
				busy.wholeDue = busy.wholeDue || whole && busy.storageOf != nil
				for host := range storageOf {
					// The running probe answers a round for the machines it
					// measures, but not a report that came after it began.
					if _, probed := busy.storageOf[host]; !round || busy.storageOf != nil && !probed {
						busy.storageDue[host] = struct{}{}
					}
				}
				continue
			}
			samples.start(target, latest.refreshGeneration, storageOf, due, timerRound, freeSpaceDue, collect)
		}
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
	tasks   *async.JoinSet[capacityProbeOutcome]
	running map[uint64]*runningCapacityProbe
}

// capacityProbeOutcome is how a probe ended, and the free space of every
// machine that answered, whether or not the probe succeeded.
type capacityProbeOutcome struct {
	async.Result[*core.DeploymentCapacityUsage]
	storage []core.HostStorageSample
}

func (o *capacityProbeOutcome) answered() map[string]struct{} {
	hosts := map[string]struct{}{}
	for _, sample := range o.storage {
		hosts[sample.Host] = struct{}{}
	}
	return hosts
}

type runningCapacityProbe struct {
	target core.DeploymentCapacityTarget
	// generation is the refresh count taken before the probe began.
	generation            uint64
	startedAtEpochSeconds uint64
	// storageOf names the instances of a fleet that a storage probe measures.
	// It is nil for a probe of the whole target.
	storageOf map[string]struct{}
	// storageDue are the target's machines whose storage was asked for while
	// the probe ran: their disk was reported full, or a round came that the
	// probe does not measure them for.
	storageDue map[string]struct{}
	// wholeDue is set when a probe of the whole fleet became due while a
	// storage probe ran.
	wholeDue bool
}

// Rust: `CapacitySamples::new`.
func newCapacitySamples(ctx context.Context, probes *capacityProbeState) capacitySamples {
	return capacitySamples{
		ctx:     ctx,
		probes:  probes,
		tasks:   async.NewJoinSet[capacityProbeOutcome](),
		running: map[uint64]*runningCapacityProbe{},
	}
}

// of is the running probe of a target, nil when it has none.
func (c *capacitySamples) of(targetID string) *runningCapacityProbe {
	for _, running := range c.running {
		if running.target.ID == targetID {
			return running
		}
	}
	return nil
}

// start probes a target that has no running probe. For a fleet, storageOf
// limits the probe to the storage of those instances. A host has one reading,
// so it is always probed whole.
//
// timerRound says that a timer round, and nothing else, asked for the probe,
// and freeSpaceDue is that round's admitRound answer for an SSH host's
// storage.
func (c *capacitySamples) start(target core.DeploymentCapacityTarget, generation uint64, storageOf, due map[string]struct{}, timerRound, freeSpaceDue bool, collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) {
	if _, held := c.probes.held(&target, generation); held {
		return
	}
	if target.Kind != core.DeploymentCapacityKindAwsFleet {
		storageOf = nil
	}
	sampled := target
	if storageOf != nil {
		sampled.Probes = nil
		sampled.ProbeError = nil
		due = storageOf
	}
	if due != nil {
		sampled.StorageProbes = slices.DeleteFunc(slices.Clone(target.StorageProbes), func(probe core.CommandSpec) bool { _, wanted := due[probeStorageHost(&probe)]; return !wanted })
		if len(sampled.StorageProbes) == 0 && storageOf != nil {
			return
		}
	}
	if !timerRound {
		c.probes.restartFreeSpaceWait(&sampled)
	} else if !freeSpaceDue {
		sampled.StorageProbes = nil
	}
	started := time.Now()
	handle := c.tasks.Spawn(c.ctx, func(ctx context.Context) capacityProbeOutcome {
		usage, found, err := collect(ctx, sampled)
		slog.Debug("capacity probe completed",
			"target_id", sampled.ID,
			"elapsed_ms", uint64(time.Since(started)/time.Millisecond),
			"storage_only", storageOf != nil,
			"success", err == nil)
		outcome := capacityProbeOutcome{storage: usage.Storage}
		if err != nil {
			outcome.Err = errors.New(errorChainText(err))
			if panicInfo, panicked := capacityProbePanicOf(err); panicked {
				outcome.Err = &capacityProbeFailure{err: outcome.Err, cause: panicInfo.cause, timedOut: panicInfo.timedOut}
			}
		} else if found {
			outcome.Value = &usage
		}
		return outcome
	})
	c.running[handle.ID()] = &runningCapacityProbe{
		target:                target,
		generation:            generation,
		startedAtEpochSeconds: core.EpochSeconds(),
		storageOf:             storageOf,
		storageDue:            map[string]struct{}{},
	}
}

type capacityResourceRunner func(context.Context, *core.CommandSpec) (core.CommandOutput, error)

// collectCapacityWith probes a target's machines with run: a host's CPU and
// memory, or a fleet's totals only when every instance answered.
func collectCapacityWith(ctx context.Context, target *core.DeploymentCapacityTarget, run capacityResourceRunner) (core.DeploymentCapacityUsage, bool, error) {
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
			usage, err := targets.ParseHostCapacity(output.Stdout)
			if err != nil {
				return core.DeploymentCapacityUsage{}, false, err
			}
			return usage, true, nil
		}
		if lastError == nil && target.ProbeError != nil {
			lastError = fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
		}
		if lastError == nil {
			lastError = errors.New("no host probe is configured")
		}
		return core.DeploymentCapacityUsage{}, false, lastError
	default:
		var fleetErr error
		if target.ProbeError != nil {
			fleetErr = fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
		}
		if len(target.Probes) == 0 {
			return core.DeploymentCapacityUsage{}, false, fleetErr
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
				usage, err := targets.ParseAWSAllocatedCapacity(output.Stdout)
				return probed{usage: usage, err: err}
			})
		}
		usages := []core.DeploymentCapacityUsage{}
		for {
			joined, ok := tasks.JoinNext(context.Background())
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
				// A panic decides whether the target is probed again, so it is
				// the failure reported.
				_, panicked := capacityProbePanicOf(failure)
				if _, reported := capacityProbePanicOf(fleetErr); fleetErr == nil || panicked && !reported {
					fleetErr = failure
				}
				continue
			}
			usages = append(usages, joined.Value.usage)
		}
		if err := ctx.Err(); err != nil && fleetErr == nil {
			fleetErr = err
		}
		if fleetErr != nil {
			return core.DeploymentCapacityUsage{}, false, fleetErr
		}
		total, err := AggregateAwsCapacity(usages)
		if err != nil {
			return core.DeploymentCapacityUsage{}, false, err
		}
		return total, true, nil
	}
}

// collectFleetStorage measures the free space of each of a fleet's instances
// at once, each under its own deadline, so one that hangs costs only its own
// reading. Each instance settles its own free-space wait. It fails only when
// the fleet has no capacity probe to report its ProbeError, or a probe
// panicked.
func (s *capacityProbeState) collectFleetStorage(ctx context.Context, target *core.DeploymentCapacityTarget, run capacityResourceRunner) ([]core.HostStorageSample, error) {
	tasks := async.NewJoinSet[[]core.HostStorageSample]()
	for i := range target.StorageProbes {
		instance := *target
		instance.StorageProbes = target.StorageProbes[i : i+1]
		tasks.Spawn(ctx, func(ctx context.Context) []core.HostStorageSample {
			samples, err := boundedCapacityProbe(ctx, target.ID, "free-space probe", func(ctx context.Context) ([]core.HostStorageSample, error) {
				return collectHostStorage(ctx, &instance, run)
			})
			if ctx.Err() == nil {
				s.settleFreeSpace(&instance, err, true)
			}
			return samples
		})
	}
	storage := []core.HostStorageSample{}
	var err error
	if len(target.Probes) == 0 && target.ProbeError != nil {
		err = fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	for {
		joined, ok := tasks.JoinNext(context.Background())
		if !ok {
			return storage, err
		}
		if joined.Err != nil {
			err = fmt.Errorf("join EC2 free-space probe: %w", joined.Err)
		}
		storage = append(storage, joined.Value...)
	}
}

// collectHostStorage measures a host's free space with run, through the first
// of its storage probes that answers.
func collectHostStorage(ctx context.Context, target *core.DeploymentCapacityTarget, run capacityResourceRunner) ([]core.HostStorageSample, error) {
	var lastError error
	for index := range target.StorageProbes {
		command := &target.StorageProbes[index]
		output, err := run(ctx, command)
		if err != nil {
			lastError = err
			continue
		}
		return targets.StorageSamples(output.Stdout, probeStorageHost(command)), nil
	}
	if lastError == nil && target.ProbeError != nil {
		lastError = fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	if lastError == nil {
		lastError = errors.New("no host probe is configured")
	}
	return []core.HostStorageSample{}, lastError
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

// hostsWrittenTo is those of hosts whose storage target's probe measures. It
// names them the way the probe names its own samples, because a target's ID
// and Host differ from that: an SSH host can be configured with its user, and
// an EC2 fleet has one host per instance.
func hostsWrittenTo(target *core.DeploymentCapacityTarget, hosts map[string]struct{}) map[string]struct{} {
	written := map[string]struct{}{}
	add := func(host string) {
		if _, reported := hosts[host]; reported {
			written[host] = struct{}{}
		}
	}
	if target.Local {
		add(core.LocalStorageHost)
	}
	for _, probe := range target.StorageProbes {
		add(probeStorageHost(&probe))
	}
	if target.Kind == core.DeploymentCapacityKindHost {
		for _, probe := range target.Probes {
			add(probeStorageHost(&probe))
		}
	}
	return written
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
