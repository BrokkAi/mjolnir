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
	// freeSpace are the free-space probes that are failing, by host and
	// connection. A host's storage is measured apart from its CPU and
	// memory, so it can fail while they still publish, and each connection
	// to a host is its own probe, so one can fail and back off while
	// another answers.
	freeSpace map[freeSpaceSource]*freeSpaceOutage
}

// freeSpaceSource is one free-space probe of a host: the target ID and the
// connection it runs through (core.CommandSpec.StorageConnection), empty for
// this machine.
type freeSpaceSource struct {
	targetID   string
	connection string
}

// freeSpaceOutage is one free-space probe's run of failures. It ends when it
// answers, or when its host or connection leaves the configuration.
type freeSpaceOutage struct {
	log core.FailureLog
	// probe is the command that failed, nil for this machine. A different
	// one, such as one measuring a new session's directory, restarts the
	// wait.
	probe *core.CommandSpec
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
	// instances are the waits of a fleet's instances, by storage host. Rounds
	// the fleet sits out still measure the storage of an instance whose own
	// wait is over, so one that answers is measured every round.
	instances map[string]*probeWait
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

// admitRound reports whether a timer round probes the target. When it does
// not, the round counts against the target's wait, and storageOf names the
// fleet instances whose storage the round still measures. storageDue are
// the free-space probes of an SSH host that this round runs: the round
// counts against each one's wait whether or not the target's own wait
// admits it, so the waits do not compound.
func (s *capacityProbeState) admitRound(target *core.DeploymentCapacityTarget) (admitted bool, storageOf map[string]struct{}, storageDue []core.CommandSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	storageDue = target.StorageProbes
	if target.Kind == core.DeploymentCapacityKindHost {
		storageDue = slices.DeleteFunc(slices.Clone(target.StorageProbes), func(probe core.CommandSpec) bool {
			waiting := s.freeSpace[freeSpaceSource{targetID: target.ID, connection: probe.StorageConnection()}]
			switch {
			case waiting == nil:
				return false
			case !sameCommand(waiting.probe, &probe):
				waiting.probeWait = probeWait{}
				return false
			default:
				return !waiting.admitRound()
			}
		})
	}
	outage := s.outages[target.ID]
	if outage == nil {
		return true, nil, storageDue
	}
	storageOf = map[string]struct{}{}
	for host, wait := range outage.instances {
		if wait.admitRound() {
			storageOf[host] = struct{}{}
		}
	}
	if outage.admitRound() {
		return true, nil, storageDue
	}
	return false, storageOf, storageDue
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

// settleStorage records which of the probed instances of a fleet answered a
// storage probe, which ends their wait and lengthens that of the others. The
// fleet's own wait and reported failures stay as they are: its next probe
// reports an instance that still does not answer.
func (s *capacityProbeState) settleStorage(targetID string, probed, answered map[string]struct{}, err error) {
	if err != nil {
		slog.Debug("fleet storage probe failed", "target_id", targetID, "error", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outage := s.outages[targetID]
	if outage == nil {
		return
	}
	for host := range probed {
		wait := outage.instances[host]
		if wait == nil {
			continue
		}
		if _, ok := answered[host]; ok {
			*wait = probeWait{}
		} else {
			wait.failed()
		}
	}
}

// settle records how the poller's probe of a configured target ended, and
// reports it. answered are the machines that did answer a failed probe.
func (s *capacityProbeState) settle(target core.DeploymentCapacityTarget, generation uint64, answered map[string]struct{}, err error) {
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
		outage.generation, outage.probeWait, outage.instances = generation, probeWait{}, nil
	}
	outage.failed()
	if target.Kind == core.DeploymentCapacityKindAwsFleet {
		// Built from the probes, so an instance that left the fleet is dropped.
		instances := map[string]*probeWait{}
		for index := range target.Probes {
			host := probeStorageHost(&target.Probes[index])
			if _, settled := instances[host]; settled {
				continue
			}
			wait := &probeWait{}
			if _, ok := answered[host]; !ok {
				if known := outage.instances[host]; known != nil {
					wait = known
				}
				wait.failed()
			}
			instances[host] = wait
		}
		outage.instances = instances
	}
	text := err.Error()
	slog.Log(context.Background(), outage.log.Level(err), "capacity probe failed", "target_id", target.ID, "error", text,
		"retry_in_ms", uint64(time.Duration(outage.skipRounds+1)*CapacityPollInterval/time.Millisecond))
}

// settleFreeSpace records how one free-space probe of target ended, and
// reports it unless report is false: a host whose CPU and memory failed too is
// reported by that failure. probe is the SSH host's command, nil for this
// machine. A failing SSH probe waits longer before a timer round runs it
// again; CPU and memory, and the host's other connections, keep their
// rounds.
func (s *capacityProbeState) settleFreeSpace(target *core.DeploymentCapacityTarget, probe *core.CommandSpec, err error, report bool) {
	if s == nil {
		return
	}
	key, connection := freeSpaceSource{targetID: target.ID}, []any{}
	if probe != nil {
		key.connection = probe.StorageConnection()
		if probe.SSHDestination != nil {
			// Which connection, without its arguments.
			connection = []any{"ssh_destination", *probe.SSHDestination}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outage := s.freeSpace[key]
	if err == nil {
		if outage != nil {
			delete(s.freeSpace, key)
			if outage.log.Succeeded() {
				slog.Info("free-space probe answered again", append([]any{"target_id", target.ID}, connection...)...)
			}
		}
		return
	}
	if outage == nil {
		outage = &freeSpaceOutage{}
		s.freeSpace[key] = outage
	}
	if probe != nil && !sameCommand(outage.probe, probe) {
		// Another probe starts a new wait. The failures already reported
		// stay reported.
		copied := *probe
		outage.probe, outage.probeWait = &copied, probeWait{}
	}
	if probe != nil {
		outage.failed()
	}
	if !report {
		return
	}
	text := errorChainText(err)
	slog.Log(context.Background(), outage.log.Level(err), "free-space probe failed", append([]any{"target_id", target.ID, "error", text,
		"retry_in_ms", uint64(time.Duration(outage.skipRounds+1) * CapacityPollInterval / time.Millisecond)}, connection...)...)
}

// restartFreeSpaceWait makes the probe about to start measure the host's
// storage through every connection: a probe that no timer round asked for
// (a refresh, a changed host, a full disk) restarts the host's free-space
// waits.
func (s *capacityProbeState) restartFreeSpaceWait(targetID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, outage := range s.freeSpace {
		if key.targetID == targetID {
			outage.probeWait = probeWait{}
		}
	}
}

// sameCommand reports whether two commands run the same program with the
// same arguments. Nil matches no command.
func sameCommand(left, right *core.CommandSpec) bool {
	return left != nil && right != nil && left.Program == right.Program && slices.Equal(left.Args, right.Args)
}

type capacityProbeHold struct {
	target     core.DeploymentCapacityTarget
	generation uint64
	err        error
}

func newCapacityProbeState() *capacityProbeState {
	return &capacityProbeState{panicked: map[string]capacityProbeHold{}, outages: map[string]*capacityOutage{}, freeSpace: map[freeSpaceSource]*freeSpaceOutage{}}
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
	for key := range s.freeSpace {
		index := slices.IndexFunc(targets, func(target core.DeploymentCapacityTarget) bool { return target.ID == key.targetID })
		if index < 0 || key.connection != "" && !slices.ContainsFunc(targets[index].StorageProbes, func(probe core.CommandSpec) bool {
			return probe.StorageConnection() == key.connection
		}) {
			delete(s.freeSpace, key)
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
			s.settleFreeSpace(&target, nil, err, true)
		}
		usage.Storage = storage
		return usage, true, nil
	}
	if target.Kind != core.DeploymentCapacityKindHost {
		sampled, err := boundedCapacityProbe(ctx, target.ID, "capacity probe", func(ctx context.Context) (capacitySample, error) {
			usage, found, err := collectCapacityWith(ctx, &target, run)
			return capacitySample{usage: usage, found: found}, err
		})
		if err != nil {
			// A fleet keeps the storage of the instances that answered.
			return core.DeploymentCapacityUsage{Storage: sampled.usage.Storage}, false, err
		}
		return sampled.usage, sampled.found, nil
	}
	// Every connection's free-space probe runs, each settled on its own.
	measureStorage := func(ctx context.Context) []storageAnswer {
		answers, err := boundedCapacityProbe(ctx, target.ID, "free-space probe", func(ctx context.Context) ([]storageAnswer, error) {
			return collectHostStorage(ctx, &target, run), nil
		})
		return finishedStorage(answers, len(target.StorageProbes), err)
	}
	settleStorage := func(answers []storageAnswer, report bool) {
		// A probe stopped by its caller says nothing about the disk.
		if ctx.Err() != nil {
			return
		}
		for index := range answers {
			s.settleFreeSpace(&target, &target.StorageProbes[index], answers[index].err, report)
		}
	}
	if len(target.Probes) == 0 {
		// A host no configured target reaches is measured for its storage
		// only. Its connections' free-space probes keep their own waits, as
		// any SSH host's do; one it has no connection for is the probe's
		// failure.
		if len(target.StorageProbes) == 0 {
			return core.DeploymentCapacityUsage{Storage: []core.HostStorageSample{}}, false, probeUnavailable(&target)
		}
		answers := measureStorage(ctx)
		settleStorage(answers, true)
		return core.DeploymentCapacityUsage{Storage: answeredStorage(answers)}, false, nil
	}
	// A host's free space is measured beside its CPU and memory, each with
	// its own deadline: `df` on a mount that stops answering hangs until the
	// deadline, and must not cost the host its CPU and memory reading. A
	// probe whose storage is waiting after failures has no storage probes.
	var storage *core.JoinHandle[[]storageAnswer]
	if len(target.StorageProbes) != 0 {
		storage = core.Spawn(func() []storageAnswer { return measureStorage(ctx) })
	}
	sampled, err := boundedCapacityProbe(ctx, target.ID, "capacity probe", func(ctx context.Context) (capacitySample, error) {
		usage, found, err := collectCapacityWith(ctx, &target, run)
		return capacitySample{usage: usage, found: found}, err
	})
	if sampled.found {
		// A connection that answered by the deadline gives the host's
		// reading; the deadline stopped only those still being asked.
		err = nil
	}
	answers := []storageAnswer{}
	if storage != nil {
		joined, joinErr := storage.Join(context.Background())
		if joinErr != nil {
			joined = finishedStorage(nil, len(target.StorageProbes), fmt.Errorf("join the free-space probe: %w", joinErr))
		}
		answers = joined
		// The storage keeps its own waits whatever CPU and memory did. When
		// they failed too, that failure is the host's report.
		settleStorage(answers, err == nil)
	}
	if err != nil {
		// Its storage still counts if it answered.
		return core.DeploymentCapacityUsage{Storage: answeredStorage(answers)}, false, err
	}
	sampled.usage.Storage = answeredStorage(answers)
	return sampled.usage, sampled.found, nil
}

// storageAnswer is how one free-space probe of an SSH host ended.
type storageAnswer struct {
	// answered: the probe ran to its end, and err says how. A probe stopped
	// first has neither.
	answered bool
	samples  []core.HostStorageSample
	err      error
}

// finishedStorage is answers, one per probe, once their deadline is over:
// err, the deadline's or the probe task's failure, is how every probe that
// had not answered ended.
func finishedStorage(answers []storageAnswer, probes int, err error) []storageAnswer {
	if len(answers) != probes {
		answers = make([]storageAnswer, probes)
	}
	if err == nil {
		err = errors.New("free-space probe ended before it answered")
	}
	for index := range answers {
		if !answers[index].answered {
			answers[index].err = err
		}
	}
	return answers
}

// answeredStorage is what the probes that answered measured, one sample per
// connection.
func answeredStorage(answers []storageAnswer) []core.HostStorageSample {
	samples := []core.HostStorageSample{}
	for _, answer := range answers {
		samples = append(samples, answer.samples...)
	}
	return samples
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
			answered := outcome.answered(&sampled)
			if !targetChanged {
				update := capacityPollUpdate{
					target:                       sampled,
					SampledAtEpochSeconds:        core.EpochSeconds(),
					Storage:                      outcome.storage,
					StorageSampledAtEpochSeconds: running.startedAtEpochSeconds,
					RefreshGeneration:            refreshGeneration,
				}
				if storageOnly {
					probes.settleStorage(sampled.ID, running.storageOf, answered, outcome.Err)
				} else {
					update.Result = &outcome.Result
					if !panicked {
						probes.settle(sampled, refreshGeneration, answered, outcome.Err)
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
				samples.start(current, latest.refreshGeneration, unanswered, false, nil, collect)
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
			timerRound, storageDue := round && !whole, []core.CommandSpec(nil)
			if timerRound {
				whole, storageOf, storageDue = probes.admitRound(&target)
			}
			if whole {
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
			samples.start(target, latest.refreshGeneration, storageOf, timerRound, storageDue, collect)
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

// answered are the machines of target whose storage the probe measured. An
// SSH host is measured only when every connection's free-space probe answered:
// one that sat out its wait or failed has paths no other measures.
func (o *capacityProbeOutcome) answered(target *core.DeploymentCapacityTarget) map[string]struct{} {
	hosts, connections := map[string]struct{}{}, map[string]struct{}{}
	for _, sample := range o.storage {
		hosts[sample.Host], connections[sample.Connection] = struct{}{}, struct{}{}
	}
	if target.Kind == core.DeploymentCapacityKindHost {
		for index := range target.StorageProbes {
			if _, ok := connections[target.StorageProbes[index].StorageConnection()]; !ok {
				return map[string]struct{}{}
			}
		}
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
// and storageDue are the free-space probes of an SSH host that round's
// admitRound runs.
func (c *capacitySamples) start(target core.DeploymentCapacityTarget, generation uint64, storageOf map[string]struct{}, timerRound bool, storageDue []core.CommandSpec, collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) {
	if _, held := c.probes.held(&target, generation); held {
		return
	}
	if target.Kind != core.DeploymentCapacityKindAwsFleet {
		storageOf = nil
	}
	sampled := target
	if storageOf != nil {
		// An instance that cannot be probed yet does not concern these.
		sampled.ProbeError = nil
		sampled.Probes = slices.DeleteFunc(slices.Clone(target.Probes), func(probe core.CommandSpec) bool {
			_, wanted := storageOf[probeStorageHost(&probe)]
			return !wanted
		})
		if len(sampled.Probes) == 0 {
			return
		}
	}
	if target.Kind == core.DeploymentCapacityKindHost && !target.Local {
		switch {
		case !timerRound:
			c.probes.restartFreeSpaceWait(target.ID)
		case len(target.Probes) == 0 && len(target.StorageProbes) != 0 && len(storageDue) == 0:
			// A host measured for its storage only, whose every
			// connection is waiting.
			return
		default:
			sampled.StorageProbes = storageDue
		}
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
// memory, or a fleet's totals and storage. A fleet has totals only when every
// instance answered. When one did not, the usage beside the error holds the
// storage of those that did and nothing else.
func collectCapacityWith(ctx context.Context, target *core.DeploymentCapacityTarget, run capacityResourceRunner) (core.DeploymentCapacityUsage, bool, error) {
	switch target.Kind {
	case core.DeploymentCapacityKindHost:
		// Every connection is asked at once, and the answers are taken in
		// order: the first connection that answers gives the reading, so a
		// later one waits for those before it to fail. One that hangs fails
		// when the probe's deadline stops it, and the connections after it
		// that answered by then still count. On a host with Nitro targets an
		// answer without the engine's pool (a login with no engine, or one
		// that runs another runtime) is kept only until a later connection
		// reports the pool, and gives the reading when none does. Once the
		// reading is known, the connections still being asked are stopped,
		// and every one is awaited before this returns.
		ctx, stop := context.WithCancel(ctx)
		asked := make([]*core.JoinHandle[probeResult[core.CommandOutput]], len(target.Probes))
		for index := range target.Probes {
			command := target.Probes[index]
			asked[index] = core.Spawn(func() probeResult[core.CommandOutput] {
				output, err := run(ctx, &command)
				return probeResult[core.CommandOutput]{value: output, err: err}
			})
		}
		// finish stops the connections still being asked and awaits every
		// one. A panic in any of them, the winner's or not, is the probe's
		// failure, so the poller holds the host as it holds a fleet whose
		// instance panicked.
		finish := func() error {
			stop()
			var panicked error
			for _, connection := range asked {
				if _, err := connection.Join(context.Background()); err != nil && panicked == nil {
					panicked = err
				}
			}
			if panicked == nil {
				return nil
			}
			return &capacityProbeFailure{err: fmt.Errorf("join the host capacity probe: %w", panicked), cause: panicked}
		}
		// A panic while reading an answer still leaves nothing running.
		defer func() { _ = finish() }()
		wantsPool := target.StableIdentity.SamplesNitroPool()
		var lastError error
		var withoutPool *core.DeploymentCapacityUsage
		for _, connection := range asked {
			answer, err := connection.Join(context.Background())
			if err != nil {
				break
			}
			if answer.err != nil {
				lastError = answer.err
				continue
			}
			usage, err := targets.ParseHostCapacity(answer.value.Stdout)
			if err == nil && wantsPool && !usage.MemoryPool {
				if withoutPool == nil {
					withoutPool = &usage
				}
				continue
			}
			if failure := finish(); failure != nil {
				return core.DeploymentCapacityUsage{}, false, failure
			}
			if err != nil {
				return core.DeploymentCapacityUsage{}, false, err
			}
			return usage, true, nil
		}
		if failure := finish(); failure != nil {
			return core.DeploymentCapacityUsage{}, false, failure
		}
		if withoutPool != nil {
			return *withoutPool, true, nil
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
				usage, err := targets.ParseAWSAllocatedCapacity(output.Stdout, probeStorageHost(&command))
				// The instance's connection, as its sessions' locators name it.
				for sample := range usage.Storage {
					usage.Storage[sample].Connection = command.StorageConnection()
				}
				return probed{usage: usage, err: err}
			})
		}
		usages, storage := []core.DeploymentCapacityUsage{}, []core.HostStorageSample{}
		for {
			// The end of ctx ends the probes still running; what the others
			// measured is kept.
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
			storage = append(storage, joined.Value.usage.Storage...)
		}
		if err := ctx.Err(); err != nil && fleetErr == nil {
			fleetErr = err
		}
		if fleetErr != nil {
			return core.DeploymentCapacityUsage{Storage: storage}, false, fleetErr
		}
		total, err := AggregateAwsCapacity(usages)
		if err != nil {
			return core.DeploymentCapacityUsage{Storage: storage}, false, err
		}
		return total, true, nil
	}
}

// collectHostStorage measures a host's free space with run through each of
// its storage probes at once, so a connection that does not answer keeps
// none of the others from measuring its own paths. The answers follow
// target.StorageProbes. The end of ctx stops the probes still running; what
// the others measured is kept.
func collectHostStorage(ctx context.Context, target *core.DeploymentCapacityTarget, run capacityResourceRunner) []storageAnswer {
	answers := make([]storageAnswer, len(target.StorageProbes))
	tasks, positions := async.NewJoinSet[storageAnswer](), map[uint64]int{}
	for index := range target.StorageProbes {
		command := target.StorageProbes[index]
		handle := tasks.Spawn(ctx, func(ctx context.Context) storageAnswer {
			output, err := run(ctx, &command)
			switch {
			case err != nil && ctx.Err() != nil:
				return storageAnswer{}
			case err != nil:
				return storageAnswer{answered: true, err: err}
			}
			samples := targets.StorageSamples(output.Stdout, probeStorageHost(&command))
			for sample := range samples {
				samples[sample].Connection = command.StorageConnection()
			}
			return storageAnswer{answered: true, samples: samples}
		})
		positions[handle.ID()] = index
	}
	for {
		joined, ok := tasks.JoinNext(context.Background())
		if !ok {
			return answers
		}
		answer := joined.Value
		switch {
		case joined.Err == nil:
		case errors.Is(joined.Err, async.ErrAborted):
			answer = storageAnswer{}
		default:
			logCapacityProbePanic(target.ID, joined.Err, false)
			answer = storageAnswer{answered: true, err: fmt.Errorf("free-space probe task failed: %w", joined.Err)}
		}
		answers[positions[joined.ID]] = answer
	}
}

// probeUnavailable is why a host with no probe to run is not measured.
func probeUnavailable(target *core.DeploymentCapacityTarget) error {
	if target.ProbeError != nil {
		return fmt.Errorf("capacity probe is unavailable: %s", *target.ProbeError)
	}
	return errors.New("no host probe is configured")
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

// recordStorage gives the storage owner what update's probe measured: each
// sample replaces the reading of exactly its (host, connection). Which entries
// exist is the published probe plan's to say (storagePlanOf), so a probe that
// did not answer keeps what it measured before.
func recordStorage(update *capacityPollUpdate) {
	targets.RecordSamples(update.Storage, update.StorageSampledAtEpochSeconds)
}

// storagePlanOf is the board entries plan's probes measure, named the way the
// probes name their own samples. A key no probe measures leaves the board,
// whether its capacity entry was removed, its fleet instance terminated or its
// plan failed (a ProbeError, which the capacity entry reports).
func storagePlanOf(plan []core.DeploymentCapacityTarget) []targets.StorageKey {
	keys := []targets.StorageKey{}
	for index := range plan {
		target := &plan[index]
		if target.Local {
			keys = append(keys, targets.StorageKey{Host: core.LocalStorageHost})
		}
		for _, probe := range slices.Concat(target.Probes, target.StorageProbes) {
			if probe.SSHDestination != nil {
				keys = append(keys, targets.StorageKey{Host: probeStorageHost(&probe), Connection: probe.StorageConnection()})
			}
		}
	}
	return keys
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
	for _, probe := range slices.Concat(target.Probes, target.StorageProbes) {
		add(probeStorageHost(&probe))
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

// terminateResourceProbe stops a probe's child and waits until it has been
// reaped. For a child already reaped it only stops what is left of its
// process group.
func terminateResourceProbe(child *targets.ProxyChild, purpose string) {
	if err := child.Terminate(); err != nil {
		slog.Warn("could not stop resource probe", "purpose", purpose, "error", err)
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
		// The preparation runs here, not on a task this probe could stop
		// waiting for: the executor stops when ctx ends and reaps the `ssh`
		// it ran, so that has ended when the probe returns (#3300). A shared
		// master it opened lives on, as every master does.
		executor := core.CancellableProcessExecutorWithTimeout(core.SSHMasterOpenTimeout).WithCancellation(ctx)
		session, err := command.OpenSSHSession(executor, walk)
		if ctx.Err() != nil {
			return core.CommandOutput{}, nil, ctx.Err()
		}
		if err != nil {
			return core.CommandOutput{}, nil, err
		}
		opened, lease := session.IntoParts()
		spec = &opened
		sshSession = lease
	}
	stdio, err := targets.SpawnSessionProxy(ctx, spec, sshSession)
	if err != nil {
		return core.CommandOutput{}, nil, fmt.Errorf("start %s: %w", spec.Purpose, err)
	}
	// The child is stopped and reaped before the probe returns, whichever
	// way it ends (#3300).
	defer terminateResourceProbe(stdio.Child, spec.Purpose)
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
		terminateResourceProbe(stdio.Child, spec.Purpose)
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
