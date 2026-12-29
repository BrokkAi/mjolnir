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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type containerCapacityInput struct {
	machineMembership
	// hostID is the key shared with the published host row.
	hostID string
	// targetIDs are the targets configured on that host now, and
	// nitroTargetIDs those of them that run Nitro sandboxes.
	targetIDs      []string
	nitroTargetIDs []string
	// total is the host's CPUs and the memory its containers are charged
	// against.
	total core.HostContainerSize
	// `total.memory_bytes` is a boot-time pool, not host RAM: no reserve.
	memoryIsPool bool
	// Keep both readings even when only Nitro targets are configured.
	// A retained container or reservation can still require physical RAM.
	nitroPoolBytes     *uint64
	configuredPoolOnly bool
}

// newContainerCapacityInput is the admission input for host from its reading.
func newContainerCapacityInput(host *capacityMachine) containerCapacityInput {
	usage := host.reading.latest.Usage
	input := containerCapacityInput{
		machineMembership: host.machineMembership,
		hostID:            host.ID,
		targetIDs:         slices.Clone(host.TargetIDs),
		total:             core.HostContainerSize{Cpus: usage.LogicalCores, MemoryBytes: usage.MemoryTotalBytes},
		memoryIsPool:      usage.MemoryPool,
	}
	identity := host.StableIdentity
	if identity != nil {
		input.nitroTargetIDs = slices.Clone(identity.NitroTargetIDs)
	}
	// A reading of the pool carries the host's physical memory beside it
	// (ParseHostCapacity); without that there is no second budget to charge.
	if usage.MemoryPool && usage.PhysicalMemory != nil {
		input.configuredPoolOnly = identity != nil && identity.NitroPool
		pool := usage.MemoryTotalBytes
		input.total.MemoryBytes, input.memoryIsPool, input.nitroPoolBytes = usage.HostMemory().TotalBytes, false, &pool
	}
	return input
}

// equal is the derived `PartialEq`.
func (c *containerCapacityInput) equal(other *containerCapacityInput) bool {
	samePool := (c.nitroPoolBytes == nil) == (other.nitroPoolBytes == nil) &&
		(c.nitroPoolBytes == nil || *c.nitroPoolBytes == *other.nitroPoolBytes)
	return c.hostID == other.hostID && c.machineMembership.equal(other.machineMembership) && slices.Equal(c.targetIDs, other.targetIDs) &&
		slices.Equal(c.nitroTargetIDs, other.nitroTargetIDs) && c.total == other.total &&
		c.memoryIsPool == other.memoryIsPool && c.configuredPoolOnly == other.configuredPoolOnly && samePool
}

// limits is the most one container of this kind can have on the host: a
// sandbox on a host with a second budget can have no more than its pool.
func (c *containerCapacityInput) limits(nitro bool) core.HostContainerSize {
	if c.configuredPoolOnly {
		return core.HostContainerSize{Cpus: c.total.Cpus, MemoryBytes: *c.nitroPoolBytes}
	}
	if nitro && c.nitroPoolBytes != nil {
		return core.HostContainerSize{Cpus: c.total.Cpus, MemoryBytes: min(c.total.MemoryBytes, *c.nitroPoolBytes)}
	}
	return c.total
}

// containerCapacityReservation is the container a resume, Move or launch retry
// was admitted to create. A container the session already has is not part of it:
// the session's record charges that one.
type containerCapacityReservation struct {
	leases     int
	hardMemory bool
	// Destination at admission, independent of the published row key.
	placement  core.ContainerPlacement
	allocation core.SessionResourceAllocation
}

// equal is the derived `PartialEq`.
func (c *containerCapacityReservation) equal(other *containerCapacityReservation) bool {
	return c.leases == other.leases && c.hardMemory == other.hardMemory &&
		c.placement == other.placement && reflect.DeepEqual(c.allocation, other.allocation)
}

// Owns one in-memory reservation until the resume or Move that holds it
// finishes, which is after its `Provisioning` record is saved. A launch retry
// releases it once that record is saved. Joined holders retain the reservation
// until the last holder finishes.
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
// Its owner calls Drop on every exit path. Copies share one release.
type containerAdmission struct {
	// held is the create admission lock while this admission keeps it.
	held  *admissionGuard
	lease *containerCapacityLease
	// warning is the overcommit notice, in pieces for each reader.
	warning *l10n.Message
	// allocation is the size this admission decided: the launch's own, or the
	// default resolved from this admission's capacity sample. The caller
	// provisions exactly this size.
	allocation core.SessionResourceAllocation
	// machineFingerprint stays with the container after registration or
	// lease release, even if the same SSH route later points elsewhere.
	machineFingerprint string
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

func (c *containerAdmission) validateDestination(config *core.Config, targetID string) error {
	destination, found := config.Targets[targetID]
	if !found || !c.holdsFor(destination) {
		return core.RefusalPreconditionf("Target %s configuration changed during launch admission", targetID)
	}
	return nil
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
	ended := withOwner(c.state, func(owner *runtimeStateOwner) bool {
		reservation, held := owner.containerReservations[c.sessionID]
		if !held {
			panic("a live capacity lease retains its reservation")
		}
		reservation.leases--
		if reservation.leases == 0 {
			delete(owner.containerReservations, c.sessionID)
			return true
		}
		owner.containerReservations[c.sessionID] = reservation
		return false
	})
	if ended {
		c.state.publishRevision()
	}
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
	containers containerCapacityProjection
	measured   []wiretypes.RuntimeHostCapacity
	inputs     []containerCapacityInput
	hosts      []core.DeploymentCapacityTarget
	targets    *async.WatchReceiver[capacityProbeSet]
	states     *async.WatchReceiver[capacityReadings]
	rows       core.SharedSnapshot[[]wiretypes.RuntimeHostCapacity]
	storage    core.SharedSnapshot[[]core.TargetStorageView]
}

// Rust: `HostCapacityProjection::new`.
func newHostCapacityProjection(feed *capacityFeed) hostCapacityProjection {
	probes := feed.targets.Clone()
	states := feed.states.Clone()
	probes.MarkChanged()
	states.MarkChanged()
	return hostCapacityProjection{targets: probes, states: states}
}

// publish chooses the displayed memory from the same budgets as admission.
// A retained container can change a pool-only machine to mixed use between
// samples. Keep the measured rows intact so the last such charge can leave.
func (h *hostCapacityProjection) publish(captured *ownerCapture, metadata *wiretypes.RuntimeMetadata) {
	changed := h.project(captured.capacityHosts)
	previous := h.containers.publication
	metadata.ContainerCapacities = h.containers.project(h.inputs, &captured.capacityRecords, captured.reservations, captured.retired)
	if changed || !previous.PtrEq(metadata.ContainerCapacities) {
		rows := slices.Clone(h.measured)
		for i := range rows {
			row := &rows[i].Reading
			if physical := row.PhysicalMemory; physical != nil {
				if _, mixed := (*metadata.ContainerCapacities.Get())[nitroCapacityKey(row.ID)]; mixed {
					row.MemoryUsedBytes, row.MemoryTotalBytes = physical.UsedBytes, physical.TotalBytes
					row.PhysicalMemory = nil
				}
			}
		}
		if !slices.EqualFunc(*h.rows.Get(), rows, func(a, b wiretypes.RuntimeHostCapacity) bool { return reflect.DeepEqual(a, b) }) {
			h.rows = core.NewSharedSnapshot(rows)
		}
	}
	metadata.HostCapacities, metadata.Storage = h.rows, h.storage
}

// project reports whether the configured hosts or their measurements changed.
func (h *hostCapacityProjection) project(hosts []core.DeploymentCapacityTarget) bool {
	changed := false
	h.states.BorrowAndUpdateWith(func(states capacityReadings, statesChanged bool) {
		h.targets.BorrowAndUpdateWith(func(inputs capacityProbeSet, probesChanged bool) {
			// Keep the reading lock until the storage snapshot is captured. A
			// sample updates both under that lock.
			storage := targets.ViewsSnapshot()
			if statesChanged || probesChanged || !storage.PtrEq(h.storage) || !reflect.DeepEqual(h.hosts, hosts) {
				h.measured, h.inputs = projectHostRows(&inputs, hosts, states, *storage.Get())
				changed = true
				h.hosts, h.storage = hosts, storage
			}
		})
	})
	return changed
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
	// Admission reads only CPU and memory. The poller measures an SSH host's
	// storage and decides when, so a launch does not wait on a mount that
	// stopped answering.
	target.StorageProbes = nil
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
		targetIDs, configured := host.TargetIDs, host.StableIdentity
		*host = c.targets[position]
		host.TargetIDs = targetIDs
		// Which targets run Nitro sandboxes, and whether the pool is the
		// only budget, follow the configuration like the targets do; the
		// probe they ran is the same (SameSource).
		if configured != nil && host.StableIdentity != nil {
			identity := *host.StableIdentity
			identity.NitroTargetIDs, identity.NitroPool = slices.Clone(configured.NitroTargetIDs), configured.NitroPool
			host.StableIdentity = &identity
		}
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

func projectHostRows(inputs *capacityProbeSet, hosts []core.DeploymentCapacityTarget, states capacityReadings, storage []core.TargetStorageView) ([]wiretypes.RuntimeHostCapacity, []containerCapacityInput) {
	machines := inputs.machines(hosts, states)
	rows := make([]wiretypes.RuntimeHostCapacity, 0, len(machines))
	var budgets []containerCapacityInput
	for index := range machines {
		machine := &machines[index]
		target, entry := &machine.DeploymentCapacityTarget, &machine.reading
		state := &entry.latest
		if target.Kind == core.DeploymentCapacityKindHost && state.Usage != nil {
			budgets = append(budgets, newContainerCapacityInput(machine))
		}
		row := wiretypes.RuntimeHostCapacity{
			Reading:    core.NewHostCapacityRow(target, state, storage),
			Refreshing: inputs.refreshing(state),
		}
		if summary, found := entry.summary(); found {
			row.Last1h = &summary
		}
		if state.Usage != nil {
			row.DiskTotalBytes = state.Usage.DiskTotalBytes
		}
		rows = append(rows, row)
	}
	return rows, budgets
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

// containerHost resolves the same machine groups used by the published
// rows. An on-demand sample substitutes for just the requested route.
func (r *RuntimeState) containerHost(config *core.Config, targetID string, sampled *core.DeploymentCapacityUsage) (capacityMachine, bool) {
	feed, template := r.capacityFeed(), config.Targets[targetID]
	if feed == nil || template == nil || !core.IsContainerTarget(template) {
		return capacityMachine{}, false
	}
	active := r.activeControllerProjection()
	routes := targets.CapacityHosts(config, active.State.Sessions.Values())
	route, found := capacityHostOf(routes, targetID)
	if !found {
		return capacityMachine{}, false
	}
	states, inputs := feed.states.Borrow(), feed.targets.Borrow()
	if sampled != nil {
		next := capacityReadings{}
		maps.Copy(next, states)
		next[route.ID] = capacityReading{source: route.StableIdentity, latest: core.TargetCapacityState{Usage: sampled}}
		states = next
	}
	for _, machine := range inputs.machines(routes, states) {
		if slices.Contains(machine.TargetIDs, targetID) {
			feed.probes.restartWait(route.ID)
			return machine, true
		}
	}
	return capacityMachine{}, false
}

// moveHostLimits uses the launch reading policy before a Move seals its
// default. Admission later checks that exact size against the current budget.
func (r *RuntimeState) moveHostLimits(ctx context.Context, config *core.Config) controller.MoveHostLimits {
	return func(targetID string) (*core.HostContainerSize, error) {
		target := config.Targets[targetID]
		input, ready, err := r.launchCapacity(ctx, config, targetID, core.ContainerMemoryIsHardLimit(target))
		if err != nil || !ready {
			return nil, err
		}
		limits := input.limits(isNitroTarget(target))
		return &limits, nil
	}
}

// isNitroTarget is whether template runs Nitro sandboxes.
func isNitroTarget(template core.TargetTemplate) bool {
	_, nitro := template.(core.TargetTemplateSshNitro)
	return nitro
}

// The physical CPU and RAM totals for the host that targetID deploys to in
// config. A first launch may arrive before the periodic poll has produced a
// reading, or just after the configuration changed, so this samples the host on
// demand when it has none. A failed probe leaves the last good reading in
// place, and that reading is used.
func (r *RuntimeState) containerCapacityInput(ctx context.Context, config *core.Config, targetID string) (containerCapacityInput, bool, error) {
	host, found := r.containerHost(config, targetID, nil)
	if !found {
		return containerCapacityInput{}, false, nil
	}
	if host.reading.latest.Usage == nil {
		sampled, err := r.sampleContainerHost(ctx, config, targetID)
		if err != nil {
			return containerCapacityInput{}, false, err
		}
		host, found = r.containerHost(config, targetID, &sampled)
		if !found {
			return containerCapacityInput{}, false, nil
		}
	}
	return newContainerCapacityInput(&host), true, nil
}

// launchCapacity requires a reading for a hard RAM limit. A soft limit
// permits an unclamped default when the host cannot be measured.
func (r *RuntimeState) launchCapacity(ctx context.Context, config *core.Config, targetID string, hardMemory bool) (containerCapacityInput, bool, error) {
	input, ready, err := r.containerCapacityInput(ctx, config, targetID)
	if ctx.Err() != nil {
		return containerCapacityInput{}, false, ctx.Err()
	}
	switch {
	case hardMemory && err != nil:
		return containerCapacityInput{}, false, core.RefusalPreconditionf(
			"Mjolnir could not read this host's CPU and RAM capacity; check the target and retry",
		).Wrap(err)
	case hardMemory && !ready:
		return containerCapacityInput{}, false, core.RefusalPreconditionf(
			"this target's host capacity is not ready yet; refresh the target and retry",
		).WithCode("container-capacity-unavailable")
	case err != nil:
		slog.Warn("host capacity is unavailable; allowing container launch", "target_id", targetID, "error", errorChainText(err))
	}
	return input, ready, nil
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

// Joining and retaining the reservation are one decision with its release.
// A different launch must not inherit a prior operation's admission.
func (r *RuntimeState) joinedContainerCapacityLease(sessionID string, wanted containerCapacityReservation) (containerCapacityLease, bool, error) {
	owner := r.owner()
	defer r.ownerField.Unlock()
	reservation, found := owner.containerReservations[sessionID]
	if !found {
		return containerCapacityLease{}, false, nil
	}
	wanted.leases = reservation.leases
	if !reservation.equal(&wanted) {
		return containerCapacityLease{}, false, core.RefusalPreconditionf(
			"another container launch with different sizing or a different target is already in progress; wait for it to finish and retry",
		)
	}
	reservation.leases++
	owner.containerReservations[sessionID] = reservation
	return r.newContainerCapacityLease(sessionID), true, nil
}

func (r *RuntimeState) installContainerCapacityReservation(sessionID string, reservation containerCapacityReservation) containerCapacityLease {
	reservation.leases = 1
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if _, occupied := owner.containerReservations[sessionID]; occupied {
			panic("serialized launch admission already joined any existing reservation")
		}
		owner.containerReservations[sessionID] = reservation
		return struct{}{}
	})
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
	limits := input.limits(isNitroTarget(config.Targets[record.TargetTemplateID]))
	if found && (container.Cpus > limits.Cpus || container.MemoryBytes > limits.MemoryBytes) {
		return errors.New("container resource allocation exceeds this host's reported CPU or memory limit")
	}
	return nil
}

// containerLaunch is a launch asking for admission.
type containerLaunch struct {
	config   *core.Config
	targetID string
	// allocation is the size this launch already has; nil for none.
	allocation core.SessionResourceAllocation
	// defaultForBundle is set when a launch with no size takes the default:
	// it names the session's bundle, whose configured size ranks first. Nil
	// for a launch that must already have a size.
	defaultForBundle *string
	// A pending project may have inherited its size from an alias.
	launchProject *controller.LaunchProject
	// override replaces the fields of that default the caller named.
	override  core.ContainerSizeOverride
	sessionID *string
	replaced  map[string]struct{}
}

// Fresh launches keep their prepared configuration and refresh only live state.
func loadLaunchController(config *core.Config) (controller.Controller, error) {
	if config == nil {
		return controller.ControllerLoad()
	}
	state, err := store.LoadState()
	return controller.Controller{Config: *config, State: state}, err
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
		loaded, err := loadLaunchController(launch.config)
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
		config := &template.loaded.Config
		if launch.launchProject != nil {
			config = &launch.launchProject.Config
		}
		bundle := config.BundleContainerSize(*launch.defaultForBundle)
		resolved, _ := core.DefaultContainerSize(template.template, bundle, template.loaded.State.ContainerSizes, limits)
		size := launch.override.Apply(resolved.Size)
		allocation = core.SessionResourceAllocationContainer(size)
		// Clamping to a tiny host's totals can produce a size no launch may
		// use, so the result faces the same minimum an explicit size does.
		if err := allocation.ValidateMinimumUsefulContainer(); err != nil {
			return err
		}
		if limits != nil && (size.Cpus > limits.Cpus || size.MemoryBytes > limits.MemoryBytes) {
			return core.RefusalUnusablef("container resource allocation exceeds this host's reported CPU or memory limit")
		}
		return nil
	}
	input, ready, err := r.launchCapacity(ctx, &template.loaded.Config, targetID, hardMemory)
	if err != nil {
		return containerAdmission{}, err
	}
	if !ready {
		if err := resolveDefault(nil); err != nil {
			return containerAdmission{}, err
		}
		return containerAdmission{target: template.template, allocation: allocation}, nil
	}
	_, nitro := template.template.(core.TargetTemplateSshNitro)
	limits := input.limits(nitro)
	if err := resolveDefault(&limits); err != nil {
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
	admission := containerAdmission{target: template.template, allocation: allocation}
	reservation := containerCapacityReservation{
		hardMemory: hardMemory, allocation: allocation,
		placement: core.ContainerPlacement{HostID: input.hostID, Nitro: nitro},
	}
	if ssh := template.template.SSHConnection(); ssh != nil {
		admission.machineFingerprint = input.fingerprint
		reservation.placement.MachineFingerprint = admission.machineFingerprint
		reservation.placement.HostID = core.SSHCapacityHostID(ssh.Host)
		route := core.SshTargetFromSshConnection(ssh)
		reservation.placement.Connection = core.StorageConnectionOf(&route)
	}
	if sessionID != nil {
		lease, joined, err := r.joinedContainerCapacityLease(*sessionID, reservation)
		if err != nil {
			return containerAdmission{}, err
		}
		if joined {
			admission.lease = &lease
			return admission, nil
		}
	}
	capacity, err := blocking(ctx, func() (core.HostContainerCapacity, error) {
		if r.committed == nil {
			return core.HostContainerCapacity{}, errors.New("committed state is unavailable")
		}
		// One owner view, so a lifecycle that ends meanwhile is seen either
		// with its reservation or with the record it left.
		return withOwner2(r, func(owner *runtimeStateOwner) (core.HostContainerCapacity, error) {
			if err := owner.ensureAvailable(); err != nil {
				return core.HostContainerCapacity{}, err
			}
			committed := owner.committed()
			if committed == nil {
				return core.HostContainerCapacity{}, errors.New("committed state is unavailable")
			}
			sessions := slices.Collect(owner.activeRecords())
			return capacityWithReservationsAfter(&input, nitro, sessions, owner.containerReservations, launch.replaced, committed.RetiredContainerAllocations), nil
		})
	})
	if err != nil {
		return containerAdmission{}, err
	}
	if template.hardLimit && capacity.Refuses(allocation, true) {
		return containerAdmission{}, capacityRefusal(capacity, allocation, template.reason)
	}
	if words, overcommitted := capacity.OvercommitWords(allocation); overcommitted {
		admission.warning = &words
		attributes := []any{"target_id", targetID}
		if sessionID != nil {
			attributes = append(attributes, "session_id", *sessionID)
		}
		slog.Warn("container capacity overcommitted", append(attributes, "detail", words.English())...)
		if sessionID != nil {
			r.pushNoticeMsg(*sessionID, words)
		}
	}
	if sessionID != nil {
		lease := r.installContainerCapacityReservation(*sessionID, reservation)
		admission.lease = &lease
		return admission, nil
	}
	// Only a hard limit needs the check and the durable record to be one
	// decision; a warning may be computed concurrently, so batches of
	// other launches do not wait on each other's registration.
	if hardMemory {
		admission.held = guard
		retained = true
	}
	return admission, nil
}

const capacityExceededCode = "container-capacity-exceeded"

func capacityRefusal(capacity core.HostContainerCapacity, allocation core.SessionResourceAllocation, reason core.MemoryHardLimitReason) error {
	code := "container-capacity-unknown"
	if capacity.Complete {
		code = capacityExceededCode
	}
	return core.RefusalUnusableMsg(capacity.RefusalWords(allocation, reason.Explanation())).WithCode(code)
}

// capacityWithReservationsAfter is a host's capacity for a new container, a
// Nitro sandbox or not, with the containers that reservations will create and
// without the sessions about to be replaced.
//
// Records and reservations are each charged to their own host, so a launch that
// lands on another host than it was admitted to is charged on both.
func capacityWithReservationsAfter(input *containerCapacityInput, nitro bool, sessions []*core.SessionRecord, reservations map[string]containerCapacityReservation, replaced map[string]struct{}, retired store.RetiredContainerAllocations) core.HostContainerCapacity {
	host, sandbox := containerBudgetsAfter(input, sessions, reservations, replaced, retired)
	if nitro && sandbox != nil {
		return *sandbox
	}
	return host
}

// containerBudgetsAfter returns the host budget and, on a mixed host,
// the separate headroom for Nitro sandboxes.
func containerBudgetsAfter(input *containerCapacityInput, sessions []*core.SessionRecord, reservations map[string]containerCapacityReservation, replaced map[string]struct{}, retired store.RetiredContainerAllocations) (core.HostContainerCapacity, *core.HostContainerCapacity) {
	if len(replaced) != 0 {
		sessions = slices.DeleteFunc(slices.Clone(sessions), func(session *core.SessionRecord) bool {
			_, skipped := replaced[session.ID]
			return skipped
		})
	}
	charges := make([]core.ContainerCharge, 0, len(reservations)+retired.Len())
	for sessionID, reservation := range reservations {
		charges = append(charges, core.ContainerCharge{
			ContainerPlacement: reservation.placement,
			SessionID:          sessionID,
			Allocation:         reservation.allocation,
		})
	}
	for allocations := range retired.Values() {
		charges = append(charges, (*allocations)...)
	}
	ids, nitroIDs := input.targetIDs, input.nitroTargetIDs
	if len(input.possibleTargets) != 0 {
		ids = slices.Concat(ids, input.possibleTargets)
		nitroIDs = slices.Concat(nitroIDs, input.possibleNitro)
	}
	matched := core.HostContainerCharges(input.matches, ids, nitroIDs, sessions, charges)
	if input.nitroPoolBytes == nil {
		return core.ComputeHostContainerCapacity(input.total, input.memoryIsPool, matched), nil
	}
	pool := core.ComputeHostContainerCapacity(core.HostContainerSize{Cpus: input.total.Cpus, MemoryBytes: *input.nitroPoolBytes}, true, matched)
	if input.configuredPoolOnly && !slices.ContainsFunc(matched, func(charge core.ContainerCharge) bool { return !charge.Nitro }) {
		return pool, nil
	}
	physical := core.ComputeHostContainerCapacity(input.total, false, matched)
	sandbox := core.NitroSandboxCapacity(pool, physical)
	return physical, &sandbox
}

// nitroCapacityKey is the published entry of the budget of a host's Nitro
// sandboxes when its other containers have one of their own. Readers find a
// target's budget by the target IDs an entry lists, never by its key.
func nitroCapacityKey(hostID string) string { return hostID + "#nitro" }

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

// project publishes the headroom of each host in the same sample as the
// published host rows. records and reservations
// come from one owner view.
func (c *containerCapacityProjection) project(hosts []containerCapacityInput, records *core.SnapshotMap[string, core.SessionRecord], reservations map[string]containerCapacityReservation, retired store.RetiredContainerAllocations) core.SharedSnapshot[map[string]wiretypes.RuntimeContainerCapacity] {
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
			sameContainerPlacement(before, owner) &&
			core.SameContainerCapacityAllocation(before, owner):
		case owner != nil:
			c.owners.Insert(id, *owner)
			changed = true
		case before != nil:
			c.owners.Remove(id)
			changed = true
		}
	}
	c.records = *records
	if changed ||
		!slices.EqualFunc(c.hosts, hosts, func(a, b containerCapacityInput) bool { return a.equal(&b) }) ||
		!maps.EqualFunc(c.reservations, reservations, func(a, b containerCapacityReservation) bool { return a.equal(&b) }) ||
		!snapshotMapEqualBy(c.retired, retired, retiredAllocationsEqual) {
		owners := slices.Collect(c.owners.Values())
		published := make(map[string]wiretypes.RuntimeContainerCapacity, len(hosts))
		for _, host := range hosts {
			capacity, sandbox := containerBudgetsAfter(&host, owners, reservations, nil, retired)
			if sandbox == nil {
				published[host.hostID] = wiretypes.RuntimeContainerCapacity{
					TargetIDs: slices.Clone(host.targetIDs),
					Capacity:  capacity,
				}
				continue
			}
			// A host with two budgets publishes each beside the targets
			// that use it.
			published[host.hostID] = wiretypes.RuntimeContainerCapacity{
				TargetIDs: slices.DeleteFunc(slices.Clone(host.targetIDs), func(targetID string) bool {
					return slices.Contains(host.nitroTargetIDs, targetID)
				}),
				Capacity: capacity,
			}
			published[nitroCapacityKey(host.hostID)] = wiretypes.RuntimeContainerCapacity{
				TargetIDs: slices.Clone(host.nitroTargetIDs),
				Capacity:  *sandbox,
			}
		}
		c.publication = core.NewSharedSnapshot(published)
		c.hosts = hosts
		c.retired = retired
		c.reservations = maps.Clone(reservations)
	}
	return c.publication
}

func sameContainerPlacement(a, b *core.SessionRecord) bool {
	left, leftKnown := core.SessionContainerPlacement(a)
	right, rightKnown := core.SessionContainerPlacement(b)
	return left == right && leftKnown == rightKnown
}

// snapshotMapEqualBy is `a.changes(b).next().is_none()`.
func snapshotMapEqualBy[V any](a, b core.SnapshotMap[string, V], equal func(x, y *V) bool) bool {
	for range a.Changes(b, equal) {
		return false
	}
	return true
}

func retiredAllocationsEqual(a, b *[]core.ContainerCharge) bool {
	return slices.EqualFunc(*a, *b, func(x, y core.ContainerCharge) bool {
		return x.ContainerPlacement == y.ContainerPlacement && reflect.DeepEqual(x.Allocation, y.Allocation)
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
	targetsTx, fullHostReports, readings := spawnDaemonCapacityPoller(probes)
	refresh, refreshRequests := async.NewWatch(uint64(0))
	targets.InstallNoSpaceObserver()
	detachReports := targets.AttachRefresh(fullHostReports)
	var plan capacityPlanInputs
	publishProbePlan(targetsTx, plan.update(state, true), nil)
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
		defer detachReports()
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
				plan.refreshProbeTargets(state, targetsTx, statesTx, nil)
			case <-refreshRequests.ChangedReady():
				stopStorage()
				if err := refreshRequests.Changed(cancellation); err != nil {
					return struct{}{}
				}
				generation := refreshRequests.BorrowAndUpdate()
				plan.refreshProbeTargets(state, targetsTx, statesTx, &generation)
			case <-storageChanged:
				stopStorage()
				_, version, closed := storage.Read()
				if version == storageSeen && closed {
					return struct{}{}
				}
				storageSeen = version
				plan = capacityPlanInputs{}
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
				recordCapacityUpdate(statesTx, &reading)
				state.publishRevision()
			}
		}
	})
}

// recordCapacityUpdate gives the storage owner what the probe measured, and
// readers the reading of the whole target when there is one.
func recordCapacityUpdate(statesTx *async.WatchSender[capacityReadings], update *capacityPollUpdate) {
	if update.Result == nil {
		recordStorage(update)
		return
	}
	statesTx.SendModify(func(states *capacityReadings) {
		// Publish an edited copy: readers hold the old map.
		next := maps.Clone(*states)
		if next == nil {
			next = capacityReadings{}
		}
		entry, known := readingOf(next, &update.target)
		if known && update.Result.Value != nil && entry.fingerprint() != update.Result.Value.MachineFingerprint {
			// The same route now reaches a different machine.
			known = false
		}
		if known {
			entry = entry.clone()
		} else {
			entry = defaultCapacityReading()
			entry.source = update.target.StableIdentity
		}
		entry.apply(update.target.Kind, *update.Result, update.SampledAtEpochSeconds, update.RefreshGeneration)
		next[update.target.ID] = entry
		*states = next
		recordStorage(update)
	})
}

type capacityPlanInputs struct {
	config         core.SharedSnapshot[core.Config]
	active         members
	state          core.StateState
	paths, engines []string
}

func (p *capacityPlanInputs) matches(n *capacityPlanInputs) bool {
	if !p.config.PtrEq(n.config) || !slices.Equal(p.paths, n.paths) || !slices.Equal(p.engines, n.engines) ||
		!p.active.Equal(n.active, func(_, _ *struct{}) bool { return true }) {
		return false
	}
	// An inactive owner can still supply an active session's checkout.
	for id := range n.active.Keys() {
		owner, ok := n.state.EnvironmentOwnerID(id)
		old, had := p.state.EnvironmentOwnerID(id)
		if ok != had || owner != old || p.state.Sessions.GetShared(id) != n.state.Sessions.GetShared(id) ||
			(ok && p.state.Sessions.GetShared(owner) != n.state.Sessions.GetShared(owner)) {
			return false
		}
	}
	return true
}

// Return nil only for an unchanged automatic request.
func (p *capacityPlanInputs) update(state *RuntimeState, force bool) []core.DeploymentCapacityTarget {
	n := withOwner(state, func(owner *runtimeStateOwner) capacityPlanInputs {
		return capacityPlanInputs{config: owner.configSnapshot, active: owner.indexes.active, state: owner.controller().State}
	})
	paths, err := buildcache.LocalStoragePaths()
	n.paths = paths
	config := n.config.Get()
	stored := targets.StoredTargets(config)
	n.engines = slices.Sorted(maps.Keys(stored.Targets))
	if !force && err == nil && p.matches(&n) {
		return nil
	}
	projected := core.NewStateState()
	for id := range n.active.Keys() {
		projected.Sessions.CopyEntry(n.state.Sessions, id, true)
		projected.CopyEnvironmentOf(&n.state, id)
	}
	result := targets.DeploymentCapacityRoutesWithStored(config, &projected, stored, func() ([]string, error) { return paths, err })
	// Keep only the records used by the plan. CopyEntry preserves identity.
	n.state = projected
	*p = n
	if err != nil {
		*p = capacityPlanInputs{}
	}
	if result == nil {
		return []core.DeploymentCapacityTarget{}
	}
	return result
}

func (p *capacityPlanInputs) refreshProbeTargets(state *RuntimeState, targetsTx *async.WatchSender[capacityProbeSet], statesTx *async.WatchSender[capacityReadings], refreshGeneration *uint64) {
	probeTargets := p.update(state, refreshGeneration != nil)
	if probeTargets == nil {
		return
	}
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
	publish := publishProbePlan(targetsTx, probeTargets, refreshGeneration)
	if publish {
		state.publishRevision()
	}
}

// publishProbePlan is the one place the capacity service publishes its probe
// plan: it tells the storage board which entries the plan measures, then
// publishes the plan to the poller, under the publication's own lock so plans
// reach the board in the order they reach the poller. It reports whether the
// poller must reschedule, as opposed to only re-reading a changed input.
func publishProbePlan(targetsTx *async.WatchSender[capacityProbeSet], probeTargets []core.DeploymentCapacityTarget, refreshGeneration *uint64) bool {
	publish := refreshGeneration != nil
	targetsTx.SendIfModified(func(current *capacityProbeSet) bool {
		// Every plan reaches the board, an unchanged one too: the first plan
		// can equal the poller's empty starting set, and the board must still
		// learn that there is a plan.
		targets.PublishStoragePlan(storagePlanOf(probeTargets))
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
	return publish
}

// storageConnectionTargetIDs are the configured targets that connect through
// the storage connection, sorted.
func (r *RuntimeState) storageConnectionTargetIDs(connection string) []string {
	return withOwner(r, func(owner *runtimeStateOwner) []string {
		return targets.StorageConnectionTargetIDs(&owner.controller().Config, connection)
	})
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

// Tell every surface once when a filesystem becomes full. A disk with no room
// left is every connection's, announced once for the host. A full quota, or a
// write that failed with room left, is one connection's: each is announced,
// naming the targets that connect that way.
func announceFullHosts(state *RuntimeState, announced map[string]struct{}) {
	full := map[string]struct{}{}
	// The board's entries also include live-only routes. Use the same
	// fingerprints as admission, retaining separate alerts for unknowns.
	var machines map[string]string
	if feed := state.capacityFeed(); feed != nil {
		machines = machineFingerprints(feed.states.Borrow())
	}
	// One view per host and connection, ordered by host then connection.
	for _, view := range targets.Views() {
		for index := range view.Filesystems {
			filesystem := &view.Filesystems[index]
			if filesystem.Condition != core.StorageConditionFull {
				continue
			}
			own := view.Connection != "" && (filesystem.QuotaLimited || filesystem.AvailableBytes >= core.WriteReserveBytes)
			disk := view.Host + "\n" + view.Connection
			if machine := machines[view.Connection]; !own && machine != "" {
				disk = machine
			}
			key := disk + "\n" + filesystem.Mount
			if _, known := announced[key]; !known {
				announced[key] = struct{}{}
				explanation := view.ExplanationWords(filesystem)
				if own {
					if ids := state.storageConnectionTargetIDs(view.Connection); len(ids) != 0 {
						explanation = l10n.Msg("%s: %s", strings.Join(ids, ", "), explanation)
					}
				}
				state.pushNoticef("",
					"Disk full: %s. Sessions that write there wait instead of retrying; free space to continue.",
					explanation,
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
