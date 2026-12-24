// Port of mj-daemon/src/daemon/capacity.rs.

// The daemon's one capacity poller.
//
// Each configured host is probed once per CapacityPollInterval, and less often
// while it does not answer (capacityProbeState). One command samples CPU,
// memory and the free space on the filesystems Mjolnir writes to. The free
// space goes to
// [`mj_controller::target_storage`], which decides whether a host is full; the whole
// reading goes to the terminal dashboard and web viewer. A host that does
// not answer holds only its own probe slot, for at most the probe timeout.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/bits"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type containerCapacityInput struct {
	// hostID is the capacity host, as targets.CapacityHosts names it.
	hostID string
	// targetIDs are the targets configured on that host now.
	targetIDs []string
	total     core.HostContainerSize
	// `total.memory_bytes` is a boot-time pool, not host RAM: no reserve.
	memoryIsPool bool
}

// equal is the derived `PartialEq`.
func (c *containerCapacityInput) equal(other *containerCapacityInput) bool {
	return c.hostID == other.hostID && slices.Equal(c.targetIDs, other.targetIDs) && c.total == other.total && c.memoryIsPool == other.memoryIsPool
}

// containerCapacityCommitment is the container a Move leaves behind. Like the
// reservation that carries it, it stays on the host it was decided on while
// the configuration changes which targets that host has.
type containerCapacityCommitment struct {
	hostID string
	// targetID is the target the source's record names while it owns the
	// container.
	targetID string
	// allocation is nil when the source's size is unknown (`None`).
	allocation core.SessionResourceAllocation
}

func (c *containerCapacityCommitment) equal(other *containerCapacityCommitment) bool {
	return c.hostID == other.hostID && c.targetID == other.targetID && reflect.DeepEqual(c.allocation, other.allocation)
}

type containerCapacityReservation struct {
	leases     int
	hardMemory bool
	// Destination capacity host and allocation.
	hostID     string
	allocation core.SessionResourceAllocation
	// The running source a same- or cross-host Move has not retired yet.
	source *containerCapacityCommitment
}

// equal is the derived `PartialEq`.
func (c *containerCapacityReservation) equal(other *containerCapacityReservation) bool {
	if c.leases != other.leases || c.hardMemory != other.hardMemory ||
		c.hostID != other.hostID || !reflect.DeepEqual(c.allocation, other.allocation) {
		return false
	}
	if (c.source == nil) != (other.source == nil) {
		return false
	}
	return c.source == nil || c.source.equal(other.source)
}

// Owns one in-memory resume or move reservation until the lifecycle either
// publishes its durable `Provisioning` record or ends. Joined holders retain
// that reservation until the last holder finishes.
//
// Rust releases the lease when it is dropped; here its owner calls Drop on
// every exit path. Copies share one release, so a second Drop does nothing.
type containerCapacityLease struct {
	state     *RuntimeState
	sessionID string
	released  *atomic.Bool
}

func (r *RuntimeState) newContainerCapacityLease(sessionID string) containerCapacityLease {
	return containerCapacityLease{state: r, sessionID: sessionID, released: new(atomic.Bool)}
}

// Keeps create admission locked until its durable record exists, or owns an
// existing session's reservation through its lifecycle.
//
// Rust releases both when the admission is dropped; here its owner calls Drop
// (or IntoLease) on every exit path. Copies share one release.
type containerAdmission struct {
	// held is the create admission lock while this admission keeps it.
	held    *admissionGuard
	lease   *containerCapacityLease
	warning *string
	// allocation is the size this admission decided: the launch's own, or the
	// default resolved from this admission's capacity sample. The caller
	// provisions exactly this size.
	allocation core.SessionResourceAllocation
	// target is the configuration this admission was decided for.
	target core.TargetTemplate
}

// holdsFor is whether this admission still applies to the target as
// configured now. Its size and RAM check mean nothing for a container target
// that was reconfigured since, or one that only now is a container.
func (c *containerAdmission) holdsFor(current core.TargetTemplate) bool {
	if !core.IsContainerTarget(c.target) && !core.IsContainerTarget(current) {
		return true
	}
	return reflect.DeepEqual(c.target, current)
}

// admissionGuard is the held `container_admission` lock, released once.
type admissionGuard struct {
	once  sync.Once
	mutex *async.Mutex[struct{}]
}

func (g *admissionGuard) release() {
	if g != nil {
		g.once.Do(g.mutex.Unlock)
	}
}

func (c *containerAdmission) intoLease() (containerCapacityLease, bool) {
	c.held.release()
	if c.lease == nil {
		return containerCapacityLease{}, false
	}
	lease := *c.lease
	c.lease = nil
	return lease, true
}

// Drop releases the create admission and the lease the admission still owns.
func (c *containerAdmission) Drop() {
	c.held.release()
	if c.lease != nil {
		c.lease.Drop()
		c.lease = nil
	}
}

// Rust: `Drop::drop`.
func (c *containerCapacityLease) Drop() {
	if c.released == nil || !c.released.CompareAndSwap(false, true) {
		return
	}
	reservations := c.state.containerReservations.Lock()
	reservation, held := (*reservations)[c.sessionID]
	if !held {
		c.state.containerReservations.Unlock()
		panic("a live capacity lease retains its reservation")
	}
	reservation.leases--
	if reservation.leases == 0 {
		delete(*reservations, c.sessionID)
		c.state.containerReservations.Unlock()
		c.state.publishRevision()
		return
	}
	(*reservations)[c.sessionID] = reservation
	c.state.containerReservations.Unlock()
}

type capacityReadings = map[string]capacityReading

const secondsPerMinute uint64 = 60

const historyMinutes int = 60

// A capacityReading in a published `capacityReadings` is never changed: the
// service replaces the entry with a copy it edited, so readers hold whole
// snapshots without a lock.
type capacityReading struct {
	// source is the identity the samples were taken from. A host keeps its ID
	// when its SSH routing or runtime changes, but these samples then describe
	// another machine or another kind of memory: read them through readingOf.
	source       *core.HostCapacityIdentity
	latest       core.TargetCapacityState
	minutes      []*minuteCapacityBucket
	newestMinute uint64
}

// readingOf is target's reading, when it was taken from the machine and kind
// of memory that target describes now.
func readingOf(states capacityReadings, target *core.DeploymentCapacityTarget) (capacityReading, bool) {
	reading, known := states[target.ID]
	if !known || !reading.source.SameSource(target.StableIdentity) {
		return capacityReading{}, false
	}
	return reading, true
}

// Rust: `Default::default` for `CapacityReading`.
func defaultCapacityReading() capacityReading {
	return capacityReading{minutes: make([]*minuteCapacityBucket, historyMinutes)}
}

// clone is a reading that shares nothing with c, to edit and publish.
func (c capacityReading) clone() capacityReading {
	copied := c
	copied.minutes = make([]*minuteCapacityBucket, historyMinutes)
	for slot, bucket := range c.minutes {
		if bucket != nil {
			held := *bucket
			copied.minutes[slot] = &held
		}
	}
	if c.latest.Usage != nil {
		usage := *c.latest.Usage
		copied.latest.Usage = &usage
	}
	return copied
}

// uint128 is the `u128` the minute buckets sum memory in.
type uint128 struct{ hi, lo uint64 }

func (u uint128) add(other uint128) uint128 {
	lo, carry := bits.Add64(u.lo, other.lo, 0)
	hi, _ := bits.Add64(u.hi, other.hi, carry)
	return uint128{hi: hi, lo: lo}
}

// quotientLow64 is `(u / divisor) as u64`.
func (u uint128) quotientLow64(divisor uint64) uint64 {
	_, remainder := bits.Div64(0, u.hi, divisor)
	quotient, _ := bits.Div64(remainder, u.lo, divisor)
	return quotient
}

// Rust derives: Default
type minuteCapacityBucket struct {
	minuteEpoch uint64
	firstSample uint64
	lastSample  uint64
	sampleCount uint32
	cpuSum      uint64
	cpuCount    uint32
	cpuMax      *uint8
	memSumBytes uint128
	memMaxBytes uint64
}

func (c *capacityReading) apply(kind core.DeploymentCapacityKind, result async.Result[*core.DeploymentCapacityUsage], sampledAt uint64, generation uint64) {
	var probeError *string
	var usage *core.DeploymentCapacityUsage
	if result.Err != nil {
		text := result.Err.Error()
		probeError = &text
	} else {
		usage = result.Value
	}
	c.latest.Apply(usage, probeError, sampledAt, generation)
	if kind != core.DeploymentCapacityKindHost {
		return
	}
	if len(c.minutes) != historyMinutes {
		// A reading built without `defaultCapacityReading` has no slots yet.
		minutes := make([]*minuteCapacityBucket, historyMinutes)
		copy(minutes, c.minutes)
		c.minutes = minutes
	}
	minute := sampledAt / secondsPerMinute
	oldestMinute := satSub(max(c.newestMinute, minute), uint64(historyMinutes)-1)
	if minute > c.newestMinute {
		c.newestMinute = minute
		for slot, bucket := range c.minutes {
			if bucket != nil && bucket.minuteEpoch < oldestMinute {
				c.minutes[slot] = nil
			}
		}
	}
	if result.Err != nil || usage == nil {
		return
	}
	if minute < oldestMinute {
		return
	}
	memory := usage.HostMemory().UsedBytes
	// The 60 retained minute epochs have distinct slots, including when
	// an epoch reading moves backwards within the window.
	slot := int(minute % uint64(historyMinutes))
	bucket := c.minutes[slot]
	if bucket == nil {
		bucket = &minuteCapacityBucket{minuteEpoch: minute, firstSample: sampledAt, lastSample: sampledAt}
		c.minutes[slot] = bucket
	}
	bucket.firstSample = min(bucket.firstSample, sampledAt)
	bucket.lastSample = max(bucket.lastSample, sampledAt)
	bucket.sampleCount++
	if usage.CPUPercent != nil {
		cpu := *usage.CPUPercent
		bucket.cpuSum += uint64(cpu)
		bucket.cpuCount++
		if bucket.cpuMax == nil || cpu > *bucket.cpuMax {
			bucket.cpuMax = &cpu
		}
	}
	bucket.memSumBytes = bucket.memSumBytes.add(uint128{lo: memory})
	bucket.memMaxBytes = max(bucket.memMaxBytes, memory)
}

func satSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

func (c *capacityReading) summary() (core.CapacityWindowSummary, bool) {
	first, last := uint64(0), uint64(0)
	var sampleCount uint32
	var cpuCount uint32
	var cpuSum uint64
	var memSum uint128
	var cpuMax *uint8
	var memMax uint64
	found := false
	for _, bucket := range c.minutes {
		if bucket == nil {
			continue
		}
		if !found {
			first, last = bucket.firstSample, bucket.lastSample
			found = true
		}
		first = min(first, bucket.firstSample)
		last = max(last, bucket.lastSample)
		sampleCount += bucket.sampleCount
		cpuCount += bucket.cpuCount
		cpuSum += bucket.cpuSum
		memSum = memSum.add(bucket.memSumBytes)
		if bucket.cpuMax != nil && (cpuMax == nil || *bucket.cpuMax > *cpuMax) {
			peak := *bucket.cpuMax
			cpuMax = &peak
		}
		memMax = max(memMax, bucket.memMaxBytes)
	}
	if !found {
		return core.CapacityWindowSummary{}, false
	}
	summary := core.CapacityWindowSummary{
		WindowSeconds:      last - first + 1,
		SampleCount:        sampleCount,
		CPUPercentMax:      cpuMax,
		MemoryUsedBytesAvg: memSum.quotientLow64(uint64(sampleCount)),
		MemoryUsedBytesMax: memMax,
	}
	if cpuCount != 0 {
		average := float64(cpuSum) / float64(cpuCount)
		summary.CPUPercentAvg = &average
	}
	return summary, true
}

// Host rows are retained in runtime history, so build them at most once per
// input publication. These receivers track only what this projection has seen.
type hostCapacityProjection struct {
	hosts   []core.DeploymentCapacityTarget
	targets *async.WatchReceiver[capacityProbeSet]
	states  *async.WatchReceiver[capacityReadings]
	rows    core.SharedSnapshot[[]wiretypes.RuntimeHostCapacity]
	storage core.SharedSnapshot[[]core.TargetStorageView]
}

// Rust: `HostCapacityProjection::new`.
func newHostCapacityProjection(feed *capacityFeed) hostCapacityProjection {
	probes := feed.targets.Clone()
	states := feed.states.Clone()
	probes.MarkChanged()
	states.MarkChanged()
	return hostCapacityProjection{targets: probes, states: states}
}

// project publishes one row per host in hosts, which is the grouping of the
// configuration published beside the rows.
func (h *hostCapacityProjection) project(hosts []core.DeploymentCapacityTarget) (core.SharedSnapshot[[]wiretypes.RuntimeHostCapacity], core.SharedSnapshot[[]core.TargetStorageView]) {
	h.states.BorrowAndUpdateWith(func(states capacityReadings, statesChanged bool) {
		h.targets.BorrowAndUpdateWith(func(inputs capacityProbeSet, probesChanged bool) {
			// Keep the reading lock until the storage snapshot is captured. A
			// sample updates both under that lock.
			storage := targets.ViewsSnapshot()
			if statesChanged || probesChanged || !storage.PtrEq(h.storage) || !reflect.DeepEqual(h.hosts, hosts) {
				rows := projectHostRows(&inputs, hosts, states, *storage.Get())
				if !slices.EqualFunc(*h.rows.Get(), rows, func(a, b wiretypes.RuntimeHostCapacity) bool { return reflect.DeepEqual(a, b) }) {
					h.rows = core.NewSharedSnapshot(rows)
				}
				h.hosts, h.storage = hosts, storage
			}
		})
	})
	return h.rows, h.storage
}

// What the capacity service shares with the surfaces that show capacity.
type capacityFeed struct {
	targets *async.WatchReceiver[capacityProbeSet]
	// The one owner of each target's last good reading, sample time, latest
	// failure and empty-fleet answer. The service replaces an entry with an
	// edited copy in a single `SendModify`, so every reader sees a whole entry
	// and never a map being written.
	states  *async.WatchReceiver[capacityReadings]
	refresh *async.WatchSender[uint64]
	// probes decides from earlier probes whether a target is probed again,
	// shared by the periodic poller and launch admission.
	probes *capacityProbeState
	// collect takes one on-demand reading: probes.sampleTarget, except in
	// tests.
	collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)
}

func (c *capacityFeed) sample(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	if c.probes == nil {
		return c.collect(ctx, target)
	}
	generation := c.targets.Borrow().refreshGeneration
	return c.probes.sample(ctx, generation, target, c.collect)
}

// Ask for a new reading of every host. The service coalesces requests
// and publishes the latest generation together with freshly derived
// definitions. Only probes started with those inputs can answer it.
func (c *capacityFeed) requestRefresh() bool {
	c.refresh.SendModify(func(requested *uint64) { *requested++ })
	return !c.refresh.IsClosed()
}

// groupedAs is the feed's probe definitions regrouped as hosts, the grouping
// of the configuration a caller is publishing. The feed follows the
// configuration a moment late, so it can still list a target under its old
// host, or under the connections it had before; a host the feed does not have
// as configured is returned without probes.
func (c *capacityProbeSet) groupedAs(hosts []core.DeploymentCapacityTarget) []core.DeploymentCapacityTarget {
	grouped := slices.Clone(hosts)
	for index := range grouped {
		host := &grouped[index]
		position := slices.IndexFunc(c.targets, func(known core.DeploymentCapacityTarget) bool {
			return known.ID == host.ID && known.StableIdentity.SameSource(host.StableIdentity)
		})
		if position < 0 {
			continue
		}
		targetIDs := host.TargetIDs
		*host = c.targets[position]
		host.TargetIDs = targetIDs
	}
	return grouped
}

// capacityHostOf is the host in hosts that targetID deploys to.
func capacityHostOf(hosts []core.DeploymentCapacityTarget, targetID string) (core.DeploymentCapacityTarget, bool) {
	for _, host := range hosts {
		if slices.Contains(host.TargetIDs, targetID) {
			return host, true
		}
	}
	return core.DeploymentCapacityTarget{}, false
}

func projectHostRows(inputs *capacityProbeSet, hosts []core.DeploymentCapacityTarget, states capacityReadings, storage []core.TargetStorageView) []wiretypes.RuntimeHostCapacity {
	empty := core.TargetCapacityState{}
	grouped := inputs.groupedAs(hosts)
	rows := make([]wiretypes.RuntimeHostCapacity, 0, len(grouped))
	for index := range grouped {
		target := &grouped[index]
		entry, known := readingOf(states, target)
		state := &empty
		if known {
			state = &entry.latest
		}
		row := wiretypes.RuntimeHostCapacity{
			Reading:    core.NewHostCapacityRow(target, state, storage),
			Refreshing: inputs.refreshing(state),
		}
		if known {
			if summary, found := entry.summary(); found {
				row.Last1h = &summary
			}
		}
		if state.Usage != nil {
			row.DiskTotalBytes = state.Usage.DiskTotalBytes
		}
		rows = append(rows, row)
	}
	return rows
}

// The shortest gap between two recomputations of the probe targets. Every
// published revision may change the configured hosts or the live EC2
// instances, and revisions can arrive many times a second.
const targetRefreshGap time.Duration = 1 * time.Second

func (r *RuntimeState) capacityFeed() *capacityFeed {
	feed, found := r.capacity.Get()
	if !found {
		return nil
	}
	return &feed
}

// containerHost is the host that targetID deploys to in config, and the
// host's last good reading, nil when it has none. config is the configuration
// the caller is deciding for, which the feed follows a moment late.
func (r *RuntimeState) containerHost(config *core.Config, targetID string) (core.DeploymentCapacityTarget, *core.DeploymentCapacityUsage, bool) {
	feed, template := r.capacityFeed(), config.Targets[targetID]
	if feed == nil || template == nil || !core.IsContainerTarget(template) {
		return core.DeploymentCapacityTarget{}, nil, false
	}
	active := r.activeControllerProjection()
	host, found := capacityHostOf(targets.CapacityHosts(config, active.State.Sessions.Values()), targetID)
	if !found {
		return core.DeploymentCapacityTarget{}, nil, false
	}
	reading, _ := readingOf(feed.states.Borrow(), &host)
	return host, reading.latest.Usage, true
}

// containerHostLimits is the latest physical totals for the host that targetID
// deploys to in config. Nil when no reading has arrived yet; callers then
// leave the size unclamped. It never probes: a Move preparation must not wait
// on a host sample.
func (r *RuntimeState) containerHostLimits(config *core.Config, targetID string) *core.HostContainerSize {
	_, usage, found := r.containerHost(config, targetID)
	if !found || usage == nil {
		return nil
	}
	return &core.HostContainerSize{Cpus: usage.LogicalCores, MemoryBytes: usage.MemoryTotalBytes}
}

// The physical CPU and RAM totals for the host that targetID deploys to in
// config. A first launch may arrive before the periodic poll has produced a
// reading, or just after the configuration changed, so this samples the host on
// demand when it has none. A failed probe leaves the last good reading in
// place, and that reading is used.
func (r *RuntimeState) containerCapacityInput(ctx context.Context, config *core.Config, targetID string) (containerCapacityInput, bool, error) {
	host, usage, found := r.containerHost(config, targetID)
	if !found {
		return containerCapacityInput{}, false, nil
	}
	// Even when an older reading serves this launch, the host is wanted now:
	// the poller stops waiting to try it again.
	r.capacityFeed().probes.restartWait(host.ID)
	if usage == nil {
		sampled, err := r.sampleContainerHost(ctx, config, targetID)
		if err != nil {
			return containerCapacityInput{}, false, err
		}
		usage = &sampled
	}
	return containerCapacityInput{
		hostID:       host.ID,
		targetIDs:    host.TargetIDs,
		total:        core.HostContainerSize{Cpus: usage.LogicalCores, MemoryBytes: usage.MemoryTotalBytes},
		memoryIsPool: usage.MemoryPool,
	}, true, nil
}

// sampleContainerHost probes the host that targetID deploys to in config now.
func (r *RuntimeState) sampleContainerHost(ctx context.Context, config *core.Config, targetID string) (core.DeploymentCapacityUsage, error) {
	probe, err := blocking(ctx, func() (core.DeploymentCapacityTarget, error) {
		probed := r.activeControllerProjection()
		probed.Config = *config
		host, found := capacityHostOf(probed.DeploymentCapacityTargets(), targetID)
		if !found {
			return core.DeploymentCapacityTarget{}, fmt.Errorf("target %s has no capacity host", core.RustDebugString(targetID))
		}
		return host, nil
	})
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	sampled, answered, err := r.capacityFeed().sample(ctx, probe)
	if err == nil && !answered {
		err = fmt.Errorf("no CPU and memory reading is available for target %s", core.RustDebugString(targetID))
	}
	return sampled, err
}

func (r *RuntimeState) containerCapacityReservations() map[string]containerCapacityReservation {
	reservations := r.containerReservations.Lock()
	defer r.containerReservations.Unlock()
	return maps.Clone(*reservations)
}

// Joining and retaining the reservation are one decision with its release.
// A different launch must not inherit a prior operation's admission.
func (r *RuntimeState) joinedContainerCapacityLease(sessionID string, input *containerCapacityInput, allocation core.SessionResourceAllocation, hardMemory bool) (containerCapacityLease, bool, error) {
	reservations := r.containerReservations.Lock()
	defer r.containerReservations.Unlock()
	reservation, found := (*reservations)[sessionID]
	if !found {
		return containerCapacityLease{}, false, nil
	}
	if reservation.hostID != input.hostID ||
		!reflect.DeepEqual(reservation.allocation, allocation) ||
		reservation.hardMemory != hardMemory {
		return containerCapacityLease{}, false, core.RefusalPreconditionf(
			"another container launch with different sizing or a different target is already in progress; wait for it to finish and retry",
		)
	}
	reservation.leases++
	(*reservations)[sessionID] = reservation
	return r.newContainerCapacityLease(sessionID), true, nil
}

func (r *RuntimeState) reserveContainerCapacityWithSource(sessionID string, input *containerCapacityInput, allocation core.SessionResourceAllocation, source *containerCapacityCommitment, hardMemory bool) containerCapacityLease {
	reservations := r.containerReservations.Lock()
	if _, occupied := (*reservations)[sessionID]; occupied {
		r.containerReservations.Unlock()
		panic("serialized launch admission already joined any existing reservation")
	}
	(*reservations)[sessionID] = containerCapacityReservation{
		leases:     1,
		hardMemory: hardMemory,
		hostID:     input.hostID,
		allocation: allocation,
		source:     source,
	}
	r.containerReservations.Unlock()
	r.publishRevision()
	return r.newContainerCapacityLease(sessionID)
}

func (r *RuntimeState) validateContainerSettingsSize(ctx context.Context, sessionID string, allocation core.SessionResourceAllocation) error {
	container, sized := allocation.(core.SessionResourceAllocationContainer)
	if !sized {
		return nil
	}
	record, found := r.SessionRecord(sessionID)
	if !found {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	config := withOwner(r, func(owner *runtimeStateOwner) core.Config { return owner.controller().Config })
	input, found, err := r.containerCapacityInput(ctx, &config, record.TargetTemplateID)
	if err != nil {
		return err
	}
	if found && (container.Cpus > input.total.Cpus || container.MemoryBytes > input.total.MemoryBytes) {
		return errors.New("container resource allocation exceeds this host's reported CPU or memory limit")
	}
	return nil
}

// containerLaunch is a launch asking for admission.
type containerLaunch struct {
	targetID string
	// allocation is the size this launch already has; nil for none.
	allocation core.SessionResourceAllocation
	// defaultForBundle is set when a launch with no size takes the default:
	// it names the session's bundle, whose configured size ranks first. Nil
	// for a launch that must already have a size.
	defaultForBundle *string
	// override replaces the fields of that default the caller named.
	override  core.ContainerSizeOverride
	sessionID *string
	replaced  map[string]struct{}
	source    *containerCapacityCommitment
}

// admitContainerLaunch is the one serialized decision for create, resume and
// Move, and the one place a new container's default size is resolved. Create
// under a hard RAM limit retains the guard until registration; existing
// sessions install a lease before unlock.
//
// The default is resolved with this admission's own capacity sample (no
// totals when no reading is ready and the limit is soft). Resolving it here,
// rather than from a separately published reading beforehand, means the size
// can never be clamped to staler totals than the launch was checked against,
// nor left unclamped when admission could sample totals itself.
func (r *RuntimeState) admitContainerLaunch(ctx context.Context, launch containerLaunch) (containerAdmission, error) {
	targetID, allocation, sessionID := launch.targetID, launch.allocation, launch.sessionID
	type checkedTemplate struct {
		loaded    controller.Controller
		template  core.TargetTemplate
		reason    core.MemoryHardLimitReason
		hardLimit bool
	}
	template, err := blocking(ctx, func() (checkedTemplate, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return checkedTemplate{}, err
		}
		template, found := loaded.Config.Targets[targetID]
		if !found {
			return checkedTemplate{}, fmt.Errorf("unknown target %s", core.RustDebugString(targetID))
		}
		reason, hardLimit := core.ContainerMemoryHardLimitReason(template)
		return checkedTemplate{loaded: loaded, template: template, reason: reason, hardLimit: hardLimit}, nil
	})
	if err != nil {
		return containerAdmission{}, err
	}
	if !core.IsContainerTarget(template.template) {
		// The API checked a snapshot; the target may have changed since.
		if launch.override != (core.ContainerSizeOverride{}) {
			return containerAdmission{}, core.RefusalUnusablef(
				"target \"%s\" is not a container target; `cpus` and `memory_bytes` size container sessions only", targetID)
		}
		return containerAdmission{target: template.template, allocation: allocation}, nil
	}
	hardMemory := template.hardLimit
	resolveDefault := func(limits *core.HostContainerSize) error {
		if allocation != nil || launch.defaultForBundle == nil {
			return nil
		}
		bundle := template.loaded.Config.BundleContainerSize(*launch.defaultForBundle)
		resolved, _ := core.DefaultContainerSize(template.template, bundle, template.loaded.State.ContainerSizes, limits)
		size := launch.override.Apply(resolved.Size)
		allocation = core.SessionResourceAllocationContainer(size)
		// Clamping to a tiny host's totals can produce a size no launch may
		// use, so the result faces the same minimum an explicit size does.
		if err := validateMinimumContainerAllocation(allocation); err != nil {
			return err
		}
		if limits != nil && (size.Cpus > limits.Cpus || size.MemoryBytes > limits.MemoryBytes) {
			return core.RefusalUnusablef("container resource allocation exceeds this host's reported CPU or memory limit")
		}
		return nil
	}
	input, ready, err := r.containerCapacityInput(ctx, &template.loaded.Config, targetID)
	if err != nil || !ready {
		switch {
		case hardMemory && err != nil:
			return containerAdmission{}, core.RefusalPreconditionf(
				"Mjolnir could not read this host's CPU and RAM capacity; check the target and retry",
			).Wrap(err)
		case hardMemory:
			return containerAdmission{}, core.RefusalPreconditionf(
				"this target's host capacity is not ready yet; refresh the target and retry",
			).WithCode("container-capacity-unavailable")
		case err != nil:
			slog.Warn("host capacity is unavailable; allowing container launch", "target_id", targetID, "error", errorChainText(err))
		}
		if err := resolveDefault(nil); err != nil {
			return containerAdmission{}, err
		}
		return containerAdmission{target: template.template, allocation: allocation}, nil
	}
	if err := resolveDefault(&input.total); err != nil {
		return containerAdmission{}, err
	}
	if _, sized := allocation.(core.SessionResourceAllocationContainer); !sized {
		return containerAdmission{}, core.RefusalUnusablef(
			"container sessions require an explicit CPU and RAM allocation; choose a size before continuing",
		).WithCode("container-size-required")
	}
	if _, locked := lockUnlessDone(ctx, &r.containerAdmission); !locked {
		return containerAdmission{}, ctx.Err()
	}
	guard := &admissionGuard{mutex: &r.containerAdmission}
	// The lock is the create admission itself: it ends here unless the
	// admission hands it to its caller.
	retained := false
	defer func() {
		if !retained {
			guard.release()
		}
	}()
	if sessionID != nil {
		lease, joined, err := r.joinedContainerCapacityLease(*sessionID, &input, allocation, hardMemory)
		if err != nil {
			return containerAdmission{}, err
		}
		if joined {
			return containerAdmission{target: template.template, lease: &lease, allocation: allocation}, nil
		}
	}
	capacity, err := blocking(ctx, func() (core.HostContainerCapacity, error) {
		if r.committed == nil {
			return core.HostContainerCapacity{}, errors.New("committed state is unavailable")
		}
		captured, err := r.indexedState()
		if err != nil {
			return core.HostContainerCapacity{}, err
		}
		if captured.committed == nil {
			return core.HostContainerCapacity{}, errors.New("committed state is unavailable")
		}
		sessions := slices.Collect(captured.records(captured.indexes.active))
		return capacityWithReservationsAfter(&input, sessions, r.containerCapacityReservations(), launch.replaced, captured.committed.RetiredContainerAllocations), nil
	})
	if err != nil {
		return containerAdmission{}, err
	}
	if template.hardLimit && capacity.Refuses(allocation, true) {
		return containerAdmission{}, capacityRefusal(capacity, allocation, template.reason)
	}
	var warning *string
	if words, overcommitted := capacity.OvercommitWords(allocation); overcommitted {
		text := words.English()
		warning = &text
		attributes := []any{"target_id", targetID}
		if sessionID != nil {
			attributes = append(attributes, "session_id", *sessionID)
		}
		slog.Warn("container capacity overcommitted", append(attributes, "detail", text)...)
		if sessionID != nil {
			r.pushNoticeMsg(*sessionID, words)
		}
	}
	if sessionID != nil {
		lease := r.reserveContainerCapacityWithSource(*sessionID, &input, allocation, launch.source, hardMemory)
		return containerAdmission{target: template.template, lease: &lease, warning: warning, allocation: allocation}, nil
	}
	// Only a hard limit needs the check and the durable record to be one
	// decision; a warning may be computed concurrently, so batches of
	// other launches do not wait on each other's registration.
	admission := containerAdmission{target: template.template, warning: warning, allocation: allocation}
	if hardMemory {
		admission.held = guard
		retained = true
	}
	return admission, nil
}

func capacityRefusal(capacity core.HostContainerCapacity, allocation core.SessionResourceAllocation, reason core.MemoryHardLimitReason) error {
	code := "container-capacity-unknown"
	if capacity.Complete {
		code = "container-capacity-exceeded"
	}
	return core.RefusalUnusableMsg(capacity.RefusalWords(allocation, reason.Explanation())).WithCode(code)
}

// Capacity with reservations and sessions that are about to be replaced
// removed from the durable counts.
func capacityWithReservationsAfter(input *containerCapacityInput, sessions []*core.SessionRecord, reservations map[string]containerCapacityReservation, additionallyReplaced map[string]struct{}, retired store.RetiredContainerAllocations) core.HostContainerCapacity {
	type matched struct {
		sessionID   string
		reservation containerCapacityReservation
	}
	var matching []matched
	reservedIDs := maps.Clone(additionallyReplaced)
	if reservedIDs == nil {
		reservedIDs = map[string]struct{}{}
	}
	// Rust walks a `BTreeMap`: by session id.
	for _, sessionID := range slices.Sorted(maps.Keys(reservations)) {
		reservation := reservations[sessionID]
		if reservation.hostID == input.hostID || (reservation.source != nil && reservation.source.hostID == input.hostID) {
			matching = append(matching, matched{sessionID: sessionID, reservation: reservation})
			reservedIDs[sessionID] = struct{}{}
		}
	}
	unreserved := make([]*core.SessionRecord, 0, len(sessions))
	for _, session := range sessions {
		if _, reserved := reservedIDs[session.ID]; !reserved {
			unreserved = append(unreserved, session)
		}
	}
	var retainedOwners []core.RetainedContainerAllocation
	for allocations := range retired.Values() {
		retainedOwners = append(retainedOwners, (*allocations)...)
	}
	capacity := core.ComputeHostContainerCapacity(input.total, input.memoryIsPool, input.targetIDs, unreserved, retainedOwners)
	complete := capacity.Complete
	for _, entry := range matching {
		reservation := &entry.reservation
		// Option<Option<HostContainerSize>>: present when the reservation
		// charges this host at all, known when its size is.
		var destination, source optionalCommitment
		if reservation.hostID == input.hostID {
			size, known := containerCommitment(reservation.allocation)
			destination = optionalCommitment{present: true, known: known, size: size}
		}
		if held := reservation.source; held != nil &&
			held.hostID == input.hostID && sourceCommitmentIsLive(entry.sessionID, held, sessions) {
			var size core.HostContainerSize
			known := false
			if held.allocation != nil {
				size, known = containerCommitment(held.allocation)
			}
			source = optionalCommitment{present: true, known: known, size: size}
		}
		switch {
		case source.present && source.known && destination.present && destination.known:
			// Until the source stop is durable both containers can own
			// host resources. Hold the larger allocation. Once the
			// durable record no longer owns that source allocation, only
			// the destination remains charged.
			addContainerCommitment(&capacity, max(source.size.Cpus, destination.size.Cpus), max(source.size.MemoryBytes, destination.size.MemoryBytes))
		case source.present && source.known && !destination.present:
			addContainerCommitment(&capacity, source.size.Cpus, source.size.MemoryBytes)
		case source.present && !source.known:
			complete = false
		case !source.present && destination.present && destination.known:
			addContainerCommitment(&capacity, destination.size.Cpus, destination.size.MemoryBytes)
		case source.present && source.known && destination.present && !destination.known,
			!source.present && destination.present && !destination.known:
			complete = false
		}
	}
	if !complete {
		usable := core.HostContainerSize{
			Cpus:        satSub(input.total.Cpus, capacity.Reserved.Cpus),
			MemoryBytes: satSub(input.total.MemoryBytes, capacity.Reserved.MemoryBytes),
		}
		capacity.Complete = false
		capacity.Committed = usable
		capacity.Remaining = core.HostContainerSize{}
	}
	return capacity
}

// optionalCommitment is an `Option<Option<HostContainerSize>>`.
type optionalCommitment struct {
	present bool
	known   bool
	size    core.HostContainerSize
}

func sourceCommitmentIsLive(sessionID string, source *containerCapacityCommitment, sessions []*core.SessionRecord) bool {
	for _, session := range sessions {
		if session.ID != sessionID {
			continue
		}
		return session.TargetTemplateID == source.targetID &&
			core.SessionOwnsContainer(session) &&
			reflect.DeepEqual(core.CountedContainerAllocation(session), source.allocation)
	}
	return false
}

func containerCommitment(allocation core.SessionResourceAllocation) (core.HostContainerSize, bool) {
	container, ok := allocation.(core.SessionResourceAllocationContainer)
	if !ok {
		return core.HostContainerSize{}, false
	}
	return core.HostContainerSize{Cpus: container.Cpus, MemoryBytes: container.MemoryBytes}, true
}

func addContainerCommitment(capacity *core.HostContainerCapacity, cpus uint64, memoryBytes uint64) {
	capacity.Committed.Cpus = core.SaturatingAddUint64(capacity.Committed.Cpus, cpus)
	capacity.Committed.MemoryBytes = core.SaturatingAddUint64(capacity.Committed.MemoryBytes, memoryBytes)
	capacity.Remaining.Cpus = satSub(capacity.Remaining.Cpus, cpus)
	capacity.Remaining.MemoryBytes = satSub(capacity.Remaining.MemoryBytes, memoryBytes)
}

// Runtime history is the single publisher of capacity. Record differences
// update only live owning containers; unrelated history edits and transcript
// updates keep the same publication. Admission still checks its serialized
// durable inputs before accepting a launch.
//
// Rust derives: Default
type containerCapacityProjection struct {
	records      core.SnapshotMap[string, core.SessionRecord]
	owners       core.SnapshotMap[string, core.SessionRecord]
	hosts        []containerCapacityInput
	retired      store.RetiredContainerAllocations
	reservations map[string]containerCapacityReservation
	publication  core.SharedSnapshot[map[string]wiretypes.RuntimeContainerCapacity]
}

// project publishes the headroom of each host in configured, which is the
// grouping of the configuration published beside it.
func (c *containerCapacityProjection) project(state *RuntimeState, configured []core.DeploymentCapacityTarget, records *core.SnapshotMap[string, core.SessionRecord], retired store.RetiredContainerAllocations) core.SharedSnapshot[map[string]wiretypes.RuntimeContainerCapacity] {
	changed := false
	for id, record := range c.records.Changes(*records, deepEqualValues[core.SessionRecord]) {
		var owner *core.SessionRecord
		if record != nil && core.SessionOwnsContainer(record) {
			owner = record
		}
		before := c.owners.GetShared(id)
		switch {
		case before != nil && owner != nil &&
			before.TargetTemplateID == owner.TargetTemplateID &&
			reflect.DeepEqual(core.CountedContainerAllocation(before), core.CountedContainerAllocation(owner)):
		case owner != nil:
			c.owners.Insert(id, *owner)
			changed = true
		case before != nil:
			c.owners.Remove(id)
			changed = true
		}
	}
	c.records = *records
	var hosts []containerCapacityInput
	if feed := state.capacityFeed(); feed != nil {
		states := feed.states.Borrow()
		inputs := feed.targets.Borrow()
		for _, target := range inputs.groupedAs(configured) {
			if target.Kind != core.DeploymentCapacityKindHost {
				continue
			}
			reading, known := readingOf(states, &target)
			if !known || reading.latest.Usage == nil {
				continue
			}
			usage := reading.latest.Usage
			hosts = append(hosts, containerCapacityInput{
				hostID:       target.ID,
				targetIDs:    slices.Clone(target.TargetIDs),
				total:        core.HostContainerSize{Cpus: usage.LogicalCores, MemoryBytes: usage.MemoryTotalBytes},
				memoryIsPool: usage.MemoryPool,
			})
		}
	}
	reservations := state.containerCapacityReservations()
	if changed ||
		!slices.EqualFunc(c.hosts, hosts, func(a, b containerCapacityInput) bool { return a.equal(&b) }) ||
		!maps.EqualFunc(c.reservations, reservations, func(a, b containerCapacityReservation) bool { return a.equal(&b) }) ||
		!snapshotMapEqualBy(c.retired, retired, retiredAllocationsEqual) {
		owners := slices.Collect(c.owners.Values())
		published := make(map[string]wiretypes.RuntimeContainerCapacity, len(hosts))
		for _, host := range hosts {
			published[host.hostID] = wiretypes.RuntimeContainerCapacity{
				TargetIDs: slices.Clone(host.targetIDs),
				Capacity:  capacityWithReservationsAfter(&host, owners, reservations, nil, retired),
			}
		}
		c.publication = core.NewSharedSnapshot(published)
		c.hosts = hosts
		c.retired = retired
		c.reservations = reservations
	}
	return c.publication
}

// snapshotMapEqualBy is `a.changes(b).next().is_none()`.
func snapshotMapEqualBy[V any](a, b core.SnapshotMap[string, V], equal func(x, y *V) bool) bool {
	for range a.Changes(b, equal) {
		return false
	}
	return true
}

func retiredAllocationsEqual(a, b *[]core.RetainedContainerAllocation) bool {
	return slices.EqualFunc(*a, *b, func(x, y core.RetainedContainerAllocation) bool {
		return x.TargetID == y.TargetID && reflect.DeepEqual(x.Allocation, y.Allocation)
	})
}

// closedSignal is a channel that is already closed: a `select` case that is
// ready now.
var closedSignal = func() <-chan struct{} {
	signal := make(chan struct{})
	close(signal)
	return signal
}()

func spawnCapacityService(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	probes := newCapacityProbeState()
	targetsTx, storageRefresh, readings := spawnDaemonCapacityPoller(probes)
	refresh, refreshRequests := async.NewWatch(uint64(0))
	targets.InstallNoSpaceObserver()
	// The storage board wakes the service with a plain channel; its sends
	// never block, because a full channel already holds a request, so the
	// poller's trigger only needs the first one.
	refreshWake := make(chan struct{}, 1)
	targets.AttachRefresh(refreshWake)
	goLogged("the capacity storage refresh forwarder", func() {
		for {
			select {
			case <-cancellation.Done():
				return
			case <-refreshWake:
				// A full trigger already holds a request, and a closed one
				// means the poller stopped, which the service reports.
				_ = storageRefresh.TrySend(struct{}{})
			}
		}
	})
	projection := state.activeControllerProjection()
	targetsTx.SendReplace(capacityProbeSet{targets: projection.DeploymentCapacityTargets(), refreshGeneration: 0})
	statesTx, statesRx := async.NewWatch(capacityReadings{})
	feed := capacityFeed{
		targets: targetsTx.Subscribe(),
		states:  statesRx,
		refresh: refresh,
		probes:  probes,
		collect: probes.sampleTarget,
	}
	if !state.capacity.Set(feed) {
		slog.Error("the daemon capacity service was started twice")
	}
	return core.Spawn(func() struct{} {
		revisions := state.revisions.subscribe()
		storage := targets.Subscribe()
		_, storageSeen, _ := storage.Read()
		fullHosts := map[string]struct{}{}
		var storageWarning *string
		var refreshTimer *time.Timer
		var refreshAt <-chan time.Time
		defer func() {
			if refreshTimer != nil {
				refreshTimer.Stop()
			}
		}()
		for {
			var currentWarning *string
			for _, target := range targetsTx.Borrow().targets {
				if target.Local {
					currentWarning = target.StorageWarning
					break
				}
			}
			if !optionalStringEqual(currentWarning, storageWarning) {
				if currentWarning != nil {
					slog.Warn("local mbx configuration could not be read; omitting mbx paths from local disk capacity", "error", *currentWarning)
					state.pushNotice("", *currentWarning)
				}
				storageWarning = currentWarning
			}
			var revisionsReady <-chan struct{}
			if refreshAt == nil {
				revisionsReady = revisions.ChangedReady()
			}
			storageChanged, stopStorage := storage.Subscribe()
			if _, version, closed := storage.Read(); version != storageSeen || closed {
				storageChanged = closedSignal
			}
			select {
			case <-cancellation.Done():
				stopStorage()
				return struct{}{}
			case <-revisionsReady:
				stopStorage()
				if err := revisions.Changed(cancellation); err != nil {
					return struct{}{}
				}
				refreshTimer = time.NewTimer(targetRefreshGap)
				refreshAt = refreshTimer.C
			case <-refreshAt:
				stopStorage()
				refreshTimer, refreshAt = nil, nil
				revisions.BorrowAndUpdate()
				refreshProbeTargets(state, targetsTx, statesTx, nil)
			case <-refreshRequests.ChangedReady():
				stopStorage()
				if err := refreshRequests.Changed(cancellation); err != nil {
					return struct{}{}
				}
				generation := refreshRequests.BorrowAndUpdate()
				refreshProbeTargets(state, targetsTx, statesTx, &generation)
			case <-storageChanged:
				stopStorage()
				_, version, closed := storage.Read()
				if version == storageSeen && closed {
					return struct{}{}
				}
				storageSeen = version
				announceFullHosts(state, fullHosts)
				state.publishRevision()
			case <-readings.Ready():
				stopStorage()
				reading, received, closed := readings.TryRecv()
				if !received {
					if closed {
						slog.Error("the daemon capacity poller stopped")
						return struct{}{}
					}
					continue
				}
				// The service may have rebuilt the targets after the
				// poller queued this result.
				if !slices.ContainsFunc(targetsTx.Borrow().targets, func(current core.DeploymentCapacityTarget) bool {
					return current.SameScheduleIdentity(&reading.target)
				}) {
					continue
				}
				statesTx.SendModify(func(states *capacityReadings) {
					// Publish an edited copy: readers hold the old map.
					next := maps.Clone(*states)
					if next == nil {
						next = capacityReadings{}
					}
					entry, known := readingOf(next, &reading.target)
					if known {
						entry = entry.clone()
					} else {
						entry = defaultCapacityReading()
						entry.source = reading.target.StableIdentity
					}
					entry.apply(reading.target.Kind, reading.Result, reading.SampledAtEpochSeconds, reading.RefreshGeneration)
					next[reading.target.ID] = entry
					*states = next
					if reading.Result.Err == nil && reading.Result.Value != nil {
						targets.RecordSamples(reading.Result.Value.Storage, reading.SampledAtEpochSeconds)
					}
				})
				state.publishRevision()
			}
		}
	})
}

// Re-read probe inputs, including mbx's paths, before scheduling a refresh.
func refreshProbeTargets(state *RuntimeState, targetsTx *async.WatchSender[capacityProbeSet], statesTx *async.WatchSender[capacityReadings], refreshGeneration *uint64) {
	projection := state.activeControllerProjection()
	probeTargets := projection.DeploymentCapacityTargets()
	statesTx.SendIfModified(func(states *capacityReadings) bool {
		// Publish an edited copy: readers hold the old map.
		kept := capacityReadings{}
		for index := range probeTargets {
			if reading, known := readingOf(*states, &probeTargets[index]); known {
				kept[probeTargets[index].ID] = reading
			}
		}
		if len(kept) == len(*states) {
			return false
		}
		*states = kept
		return true
	})
	publish := refreshGeneration != nil
	targetsTx.SendIfModified(func(current *capacityProbeSet) bool {
		if refreshGeneration == nil && slices.EqualFunc(current.targets, probeTargets, func(a, b core.DeploymentCapacityTarget) bool { return reflect.DeepEqual(a, b) }) {
			return false
		}
		publish = publish || !targetsMatchScheduleIdentity(current.targets, probeTargets)
		current.targets = probeTargets
		if refreshGeneration != nil {
			current.refreshGeneration = *refreshGeneration
		}
		return true
	})
	if publish {
		state.publishRevision()
	}
}

func targetsMatchScheduleIdentity(left []core.DeploymentCapacityTarget, right []core.DeploymentCapacityTarget) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if !left[index].SameScheduleIdentity(&right[index]) {
			return false
		}
	}
	return true
}

// Tell every surface once when a filesystem on a host becomes full.
func announceFullHosts(state *RuntimeState, announced map[string]struct{}) {
	full := map[string]struct{}{}
	for _, view := range targets.Views() {
		for index := range view.Filesystems {
			filesystem := &view.Filesystems[index]
			if filesystem.Condition != core.StorageConditionFull {
				continue
			}
			key := view.Host + "\n" + filesystem.Mount
			if _, known := announced[key]; !known {
				announced[key] = struct{}{}
				state.pushNoticef("",
					"Disk full: %s. Sessions that write there wait instead of retrying; free space to continue.",
					view.Explanation(filesystem),
				)
			}
			full[key] = struct{}{}
		}
	}
	for key := range announced {
		if _, stillFull := full[key]; !stillFull {
			delete(announced, key)
		}
	}
}
