// Port of mj-daemon/src/pollers/capacity.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Probe definitions and the newest manual refresh they were derived for.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq
type capacityProbeSet struct {
	targets           []core.DeploymentCapacityTarget
	refreshGeneration uint64
}

func (c *capacityProbeSet) refreshing(reading *core.TargetCapacityState) bool {
	panic("unported: mj-daemon/src/pollers/capacity.rs CapacityProbeSet::refreshing")
}

func spawnDaemonCapacityPoller() (*sessionruntime.WatchSender[capacityProbeSet], sessionruntime.MpscSender[struct{}], *sessionruntime.MpscReceiver[capacityPollUpdate]) {
	panic("unported: mj-daemon/src/pollers/capacity.rs spawn_daemon_capacity_poller")
}

// Sample one deployment host now. The periodic poller and launch admission
// share this path so both apply the same timeout and local/remote rules.
func sampleCapacityTarget(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs sample_capacity_target")
}

func spawnCapacityPollerWith(collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) (*sessionruntime.WatchSender[capacityProbeSet], sessionruntime.MpscSender[struct{}], *sessionruntime.MpscReceiver[capacityPollUpdate]) {
	panic("unported: mj-daemon/src/pollers/capacity.rs spawn_capacity_poller_with")
}

type capacitySamples struct {
	tasks *sessionruntime.JoinSet[sessionruntime.Result[*core.DeploymentCapacityUsage]]
	// Each running probe's target and the refresh count taken before it began.
	targets map[uint64]struct {
		V0 core.DeploymentCapacityTarget
		V1 uint64
	}
}

// Rust: `CapacitySamples::new`.
func newCapacitySamples() capacitySamples {
	panic("unported: mj-daemon/src/pollers/capacity.rs CapacitySamples::new")
}

func (c *capacitySamples) schedule(targetsArg []core.DeploymentCapacityTarget, generation uint64, collect func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error)) {
	panic("unported: mj-daemon/src/pollers/capacity.rs CapacitySamples::schedule")
}

func collectCapacity(ctx context.Context, target *core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs collect_capacity")
}

func AggregateAwsCapacity(usages []core.DeploymentCapacityUsage) (core.DeploymentCapacityUsage, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs aggregate_aws_capacity")
}

func collectLocalCapacity() (core.DeploymentCapacityUsage, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs collect_local_capacity")
}

func localEC2InstanceType() (string, bool) {
	panic("unported: mj-daemon/src/pollers/capacity.rs local_ec2_instance_type")
}

// The storage owner's name for the machine a probe ran on.
func probeStorageHost(command *core.CommandSpec) string {
	panic("unported: mj-daemon/src/pollers/capacity.rs probe_storage_host")
}

// Measure local free space over the local target's storage paths. A failed
// measurement leaves storage unknown; CPU and memory still publish.
func collectLocalStorage(ctx context.Context, target *core.DeploymentCapacityTarget) []core.HostStorageSample {
	panic("unported: mj-daemon/src/pollers/capacity.rs collect_local_storage")
}

func collectLocalCapacityWith(ctx context.Context, collect func() (core.DeploymentCapacityUsage, error)) (core.DeploymentCapacityUsage, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs collect_local_capacity_with")
}

// Run one resource probe. A probe the SSH server turned away never ran, so
// it is retried with the same backoff the executor and the relay use (launch
// finding R3-5); any other failure is reported at once.
func executeResourceCommand(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs execute_resource_command")
}

// Spawn one probe and collect its output, with the SSH session lease it ran
// on. The lease is returned so it outlives the child.
func runResourceCommand(ctx context.Context, command *core.CommandSpec, walk *core.SshWalk) (core.CommandOutput, *core.SshSessionLease, error) {
	panic("unported: mj-daemon/src/pollers/capacity.rs run_resource_command")
}
