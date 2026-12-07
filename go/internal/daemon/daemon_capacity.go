// Port of mj-daemon/src/daemon/capacity.rs.

// The daemon's one capacity poller.
//
// Each configured host is probed once per [`crate::pollers::CAPACITY_POLL_INTERVAL`]
// with one command that samples CPU, memory and the free space on the
// filesystems Mjolnir writes to. The free space goes to
// [`mj_controller::target_storage`], which decides whether a host is full; the whole
// reading goes to the terminal dashboard and web viewer. A host that does
// not answer holds only its own probe slot, for at most the probe timeout.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type containerCapacityInput struct {
	targetIDs []string
	total     core.HostContainerSize
	// `total.memory_bytes` is a boot-time pool, not host RAM: no reserve.
	memoryIsPool bool
}

type containerCapacityCommitment struct {
	targetIDs  []string
	allocation core.SessionResourceAllocation
}

type containerCapacityReservation struct {
	leases     int
	hardMemory bool
	// Destination deployment target and allocation.
	targetIDs  []string
	allocation core.SessionResourceAllocation
	// The running source a same- or cross-host Move has not retired yet.
	source *containerCapacityCommitment
}

// Owns one in-memory resume or move reservation until the lifecycle either
// publishes its durable `Provisioning` record or ends. Joined holders retain
// that reservation until the last holder finishes.
type containerCapacityLease struct {
	state     *RuntimeState
	sessionID string
}

// Keeps create admission locked until its durable record exists, or owns an
// existing session's reservation through its lifecycle.
type containerAdmission struct {
	guard   *struct{}
	lease   *containerCapacityLease
	warning *string
}

func (c *containerAdmission) intoLease() (containerCapacityLease, bool) {
	panic("unported: mj-daemon/src/daemon/capacity.rs ContainerAdmission::into_lease")
}

// Rust: `Drop::drop`.
func (c *containerCapacityLease) Drop() {
	panic("unported: mj-daemon/src/daemon/capacity.rs ContainerCapacityLease::drop")
}

type capacityReadings = map[string]capacityReading

const secondsPerMinute uint64 = 60

const historyMinutes int = 60

type capacityReading struct {
	latest       core.TargetCapacityState
	minutes      []*minuteCapacityBucket
	newestMinute uint64
}

// Rust: `Default::default` for `CapacityReading`.
func defaultCapacityReading() capacityReading {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityReading::default")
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
	memSumBytes uint64
	memMaxBytes uint64
}

func (c *capacityReading) apply(kind core.DeploymentCapacityKind, result sessionruntime.Result[*core.DeploymentCapacityUsage], sampledAt uint64, generation uint64) {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityReading::apply")
}

func (c *capacityReading) summary() (core.CapacityWindowSummary, bool) {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityReading::summary")
}

// Host rows are retained in runtime history, so build them at most once per
// input publication. These receivers track only what this projection has seen.
type hostCapacityProjection struct {
	targets *sessionruntime.WatchReceiver[capacityProbeSet]
	states  *sessionruntime.WatchReceiver[capacityReadings]
	rows    core.SharedSnapshot[[]client.RuntimeHostCapacity]
	storage core.SharedSnapshot[[]core.TargetStorageView]
}

// Rust: `HostCapacityProjection::new`.
func newHostCapacityProjection(feed *capacityFeed) hostCapacityProjection {
	panic("unported: mj-daemon/src/daemon/capacity.rs HostCapacityProjection::new")
}

func (h *hostCapacityProjection) project() (core.SharedSnapshot[[]client.RuntimeHostCapacity], core.SharedSnapshot[[]core.TargetStorageView]) {
	panic("unported: mj-daemon/src/daemon/capacity.rs HostCapacityProjection::project")
}

// What the capacity service shares with the surfaces that show capacity.
type capacityFeed struct {
	targets *sessionruntime.WatchReceiver[capacityProbeSet]
	// The one owner of each target's last good reading, sample time, latest
	// failure and empty-fleet answer. The poller updates an entry in a single
	// `send_modify`, so every reader sees a whole entry.
	states  *sessionruntime.WatchReceiver[capacityReadings]
	refresh *sessionruntime.WatchSender[uint64]
}

// The latest successful reading for the deployment host that contains
// `target_id`. A failed probe deliberately leaves the last good total and
// observed usage in place; admission can still rely on the durable
// committed-allocation count rather than an empty reading.
func (c *capacityFeed) readingForTarget(targetID string) (core.DeploymentCapacityTarget, core.DeploymentCapacityUsage, bool) {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityFeed::reading_for_target")
}

// The deployment target containing `target_id`, even when no successful
// reading has arrived yet.
func (c *capacityFeed) targetFor(targetID string) (core.DeploymentCapacityTarget, bool) {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityFeed::target_for")
}

func (c *capacityFeed) usageForTarget(targetID string) (core.DeploymentCapacityUsage, bool) {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityFeed::usage_for_target")
}

// Every host and fleet with its latest reading and storage verdicts.
func (c *capacityFeed) hostRows() []core.HostCapacityRow {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityFeed::host_rows")
}

// Ask for a new reading of every host. The service coalesces requests
// and publishes the latest generation together with freshly derived
// definitions. Only probes started with those inputs can answer it.
func (c *capacityFeed) requestRefresh() bool {
	panic("unported: mj-daemon/src/daemon/capacity.rs CapacityFeed::request_refresh")
}

func projectHostRows(inputs *capacityProbeSet, states capacityReadings, storage []core.TargetStorageView) []client.RuntimeHostCapacity {
	panic("unported: mj-daemon/src/daemon/capacity.rs project_host_rows")
}

// The shortest gap between two recomputations of the probe targets. Every
// published revision may change the configured hosts or the live EC2
// instances, and revisions can arrive many times a second.
const targetRefreshGap time.Duration = 1 * time.Second

func (r *RuntimeState) capacityFeed() *capacityFeed {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::capacity_feed")
}

// The physical CPU and RAM totals for the host containing `target_id`.
// A first launch may arrive before the periodic poll has produced a
// reading, so this samples the existing deployment target on demand.
func (r *RuntimeState) containerCapacityInput(ctx context.Context, targetID string) (containerCapacityInput, bool, error) {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::container_capacity_input")
}

func (r *RuntimeState) containerCapacityReservations() map[string]containerCapacityReservation {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::container_capacity_reservations")
}

// Joining and retaining the reservation are one decision with its release.
// A different launch must not inherit a prior operation's admission.
func (r *RuntimeState) joinedContainerCapacityLease(sessionID string, input *containerCapacityInput, allocation core.SessionResourceAllocation, hardMemory bool) (containerCapacityLease, bool, error) {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::joined_container_capacity_lease")
}

func (r *RuntimeState) reserveContainerCapacityWithSource(sessionID string, input *containerCapacityInput, allocation core.SessionResourceAllocation, source *containerCapacityCommitment, hardMemory bool) containerCapacityLease {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::reserve_container_capacity_with_source")
}

// One serialized decision for create, resume and Move. Create under a hard
// RAM limit retains the guard until registration; existing sessions
// install a lease before unlock.
func (r *RuntimeState) validateContainerSettingsSize(ctx context.Context, sessionID string, allocation core.SessionResourceAllocation) error {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::validate_container_settings_size")
}

// RAM limit retains the guard until registration;
// install a lease before unlock.
func (r *RuntimeState) admitContainerLaunch(ctx context.Context, targetID string, allocation core.SessionResourceAllocation, sessionID *string, replaced map[string]struct{}, source *containerCapacityCommitment) (containerAdmission, error) {
	panic("unported: mj-daemon/src/daemon/capacity.rs RuntimeState::admit_container_launch")
}

func capacityRefusal(capacity core.HostContainerCapacity, allocation core.SessionResourceAllocation, reason core.MemoryHardLimitReason) error {
	panic("unported: mj-daemon/src/daemon/capacity.rs capacity_refusal")
}

// Capacity with reservations and sessions that are about to be replaced
// removed from the durable counts.
func capacityWithReservationsAfter(input *containerCapacityInput, sessions []*core.SessionRecord, reservations map[string]containerCapacityReservation, additionallyReplaced map[string]struct{}, retired store.RetiredContainerAllocations) core.HostContainerCapacity {
	panic("unported: mj-daemon/src/daemon/capacity.rs capacity_with_reservations_after")
}

func sourceCommitmentIsLive(sessionID string, source *containerCapacityCommitment, sessions []*core.SessionRecord) bool {
	panic("unported: mj-daemon/src/daemon/capacity.rs source_commitment_is_live")
}

func containerCommitment(allocation core.SessionResourceAllocation) (core.HostContainerSize, bool) {
	panic("unported: mj-daemon/src/daemon/capacity.rs container_commitment")
}

func addContainerCommitment(capacity *core.HostContainerCapacity, cpus uint64, memoryBytes uint64) {
	panic("unported: mj-daemon/src/daemon/capacity.rs add_container_commitment")
}

func reservationAffectsGroup(reservation *containerCapacityReservation, targetIDs []string) bool {
	panic("unported: mj-daemon/src/daemon/capacity.rs reservation_affects_group")
}

func sameTargetGroup(left []string, right []string) bool {
	panic("unported: mj-daemon/src/daemon/capacity.rs same_target_group")
}

// Runtime history is the single publisher of capacity. Record differences
// update only live owning containers; unrelated history edits and transcript
// updates keep the same publication. Admission still checks its serialized
// durable inputs before accepting a launch.
//
// Rust derives: Default
type containerCapacityProjection struct {
	records core.SnapshotMap[string, core.SessionRecord]
	owners  core.SnapshotMap[string, core.SessionRecord]
	hosts   []struct {
		V0 string
		V1 containerCapacityInput
	}
	retired      store.RetiredContainerAllocations
	reservations map[string]containerCapacityReservation
	publication  core.SharedSnapshot[map[string]client.RuntimeContainerCapacity]
}

func (c *containerCapacityProjection) project(state *RuntimeState, records *core.SnapshotMap[string, core.SessionRecord], retired store.RetiredContainerAllocations) core.SharedSnapshot[map[string]client.RuntimeContainerCapacity] {
	panic("unported: mj-daemon/src/daemon/capacity.rs ContainerCapacityProjection::project")
}

func spawnCapacityService(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/daemon/capacity.rs spawn_capacity_service")
}

// Re-read probe inputs, including mbx's paths, before scheduling a refresh.
func refreshProbeTargets(state *RuntimeState, targetsTx *sessionruntime.WatchSender[capacityProbeSet], statesTx *sessionruntime.WatchSender[capacityReadings], refreshGeneration *uint64) {
	panic("unported: mj-daemon/src/daemon/capacity.rs refresh_probe_targets")
}

func targetsMatchScheduleIdentity(left []core.DeploymentCapacityTarget, right []core.DeploymentCapacityTarget) bool {
	panic("unported: mj-daemon/src/daemon/capacity.rs targets_match_schedule_identity")
}

// Tell every surface once when a filesystem on a host becomes full.
func announceFullHosts(state *RuntimeState, announced map[string]struct{}) {
	panic("unported: mj-daemon/src/daemon/capacity.rs announce_full_hosts")
}
