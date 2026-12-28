package targets

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ContainerResize binds the memory check and update to the same immutable ID.
type ContainerResize struct {
	host              core.ImageHost
	id                string
	update            core.CommandSpec
	checkShrinkMemory bool
	memoryBytes       uint64
}

// ContainerID identifies the inspected container across retries.
func (plan *ContainerResize) ContainerID() string { return plan.id }

func (h inspectHost) containerSize() (core.SessionResourceAllocationContainer, bool) {
	if h.Memory <= 0 || h.NanoCpus <= 0 || h.NanoCpus%1_000_000_000 != 0 {
		return core.SessionResourceAllocationContainer{}, false
	}
	return core.SessionResourceAllocationContainer{Cpus: uint64(h.NanoCpus / 1_000_000_000), MemoryBytes: uint64(h.Memory)}, true
}

// PrepareContainerResize prepares an update for the owned container by immutable ID, including
// when stopped. The caller resolves target defaults first: update treats
// zero as unchanged, so it cannot remove an existing limit.
func PrepareContainerResize(locator *core.TargetsTargetLocator, sessionID string, allocation core.SessionResourceAllocation, executor core.CommandExecutor) (*ContainerResize, error) {
	return prepareContainerResize(locator, sessionID, "", allocation, executor)
}

// PreparePendingContainerResize retries only against the original container,
// even when another container now holds the session name.
func PreparePendingContainerResize(locator *core.TargetsTargetLocator, sessionID, containerID string, allocation core.SessionResourceAllocation, executor core.CommandExecutor) (*ContainerResize, error) {
	if containerID == "" {
		return nil, errors.New("pending resize requires a container ID")
	}
	return prepareContainerResize(locator, sessionID, containerID, allocation, executor)
}

func prepareContainerResize(locator *core.TargetsTargetLocator, sessionID, containerID string, allocation core.SessionResourceAllocation, executor core.CommandExecutor) (*ContainerResize, error) {
	size, ok := allocation.(core.SessionResourceAllocationContainer)
	if !ok || size.Validate() != nil {
		return nil, errors.New("container update needs positive CPU and memory limits")
	}
	if size.MemoryBytes > math.MaxInt64 || size.Cpus > math.MaxInt64/1_000_000_000 {
		return nil, errors.New("container limits are too large")
	}
	host, name, err := hostAndName(locator)
	if err != nil {
		return nil, err
	}
	if host.Kind == core.ImageHostSshNitro {
		return nil, errors.New("Nitro sandboxes do not support container update")
	}
	if containerID != "" {
		name = containerID
	}
	record, err := inspect(&host, name, executor)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, ErrRetainedContainerMissing
	}
	if record.ID == "" {
		return nil, errors.New("container inspection returned an empty ID")
	}
	if containerID != "" && record.ID != containerID {
		return nil, fmt.Errorf("pending resize expected container %s, inspected %s", containerID, record.ID)
	}
	if err := owned(record, sessionID); err != nil {
		return nil, err
	}

	// Launch can drop unsupported limits. A resize must enforce both.
	cgroups, err := probeContainerUnenforceableLimits(&host, executor)
	if err != nil {
		return nil, err
	}
	if cgroups.needsCgroupV2 || cgroups.noDriver {
		return nil, fmt.Errorf("%s cannot enforce container limits on %s. Enable cgroup v2 and configure the engine's cgroup driver.", host.Engine(), host.Label())
	}
	if len(cgroups.UnenforceableLimits) > 0 {
		return nil, fmt.Errorf("%s cannot enforce both CPU and memory limits on %s. %s", host.Engine(), host.Label(), cgroupDelegationRemediation)
	}

	// The ceiling includes RAM. Preserve the extra swap bytes, including
	// zero for disabled swap. Without a usable pair, use the engine default.
	args := []string{host.Engine(), "update", "--cpus", strconv.FormatUint(size.Cpus, 10),
		"--memory", strconv.FormatUint(size.MemoryBytes, 10)}
	old := record.HostConfig.Memory
	if swap := record.HostConfig.MemorySwap; swap > 0 {
		extra := size.MemoryBytes
		if old > 0 && swap >= old {
			extra = uint64(swap - old)
		}
		if extra > math.MaxInt64-size.MemoryBytes {
			return nil, errors.New("container limits are too large")
		}
		args = append(args, "--memory-swap", strconv.FormatUint(size.MemoryBytes+extra, 10))
	}
	return &ContainerResize{
		host: host, id: record.ID,
		update:            host.Command(append(args, record.ID), "resize container"),
		checkShrinkMemory: record.State.mayRunProcesses() && (old <= 0 || uint64(old) > size.MemoryBytes),
		memoryBytes:       size.MemoryBytes,
	}, nil
}

// CheckContainerResizeMemory samples the charge immediately before dispatch.
// A cgroup v2 shrink can invoke the OOM killer. Usage may still grow between
// this sample and the engine enforcing the limit.
func CheckContainerResizeMemory(plan *ContainerResize, executor core.CommandExecutor) error {
	if !plan.checkShrinkMemory {
		return nil
	}
	command := plan.host.Command([]string{plan.host.Engine(), "exec", plan.id, "sh", "-c", containerMemorySample}, "read container memory usage")
	output, err := plan.execute(command, executor)
	if err != nil {
		return fmt.Errorf("check container memory usage: %w", err)
	}
	usage, err := strconv.ParseUint(strings.TrimSpace(string(output.Stdout)), 10, 64)
	if err != nil {
		return fmt.Errorf("read container memory usage: %w", err)
	}
	if usage >= plan.memoryBytes {
		return core.RefusalPreconditionf("The container is using %d bytes. Free memory or choose a higher limit.", usage)
	}
	return nil
}

func ApplyContainerResize(plan *ContainerResize, executor core.CommandExecutor) error {
	_, err := plan.execute(plan.update, executor)
	return err
}

// Both exec and update can race removal after inspection. Only absence
// of the immutable ID proves the edit can be deferred to the next creation.
func (plan *ContainerResize) execute(command core.CommandSpec, executor core.CommandExecutor) (core.CommandOutput, error) {
	output, err := ExecuteChecked(executor, command)
	if err == nil || executor.CancellationRequested() || errors.Is(err, core.ErrOperationCancelled) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return output, err
	}
	if record, inspectErr := inspect(&plan.host, plan.id, executor); inspectErr == nil && record == nil {
		return output, ErrRetainedContainerMissing
	}
	return output, err
}

// With the host cgroup namespace the mount can expose the whole hierarchy.
const containerMemorySample = `v2_charge=
while IFS=: read -r hierarchy controllers rel; do
    if [ "$hierarchy" = 0 ] && [ -z "$controllers" ]; then
        v2_charge="/sys/fs/cgroup$rel/memory.current"
    fi
    case ",$controllers," in
        *,memory,*)
            # A v1 shrink can fail with EBUSY. Only v2 can trigger an OOM kill here.
            printf '0\n'
            exit 0
            ;;
    esac
done < /proc/self/cgroup
if [ -z "$v2_charge" ]; then exit 1; fi
if [ -f "$v2_charge" ]; then exec cat "$v2_charge"; fi
if [ -f /sys/fs/cgroup/memory.current ]; then exec cat /sys/fs/cgroup/memory.current; fi
exit 1`
