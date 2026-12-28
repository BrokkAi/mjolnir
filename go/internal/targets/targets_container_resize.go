package targets

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ContainerResize binds the update and any subsequent readback to the same container.
type ContainerResize struct {
	host              core.ImageHost
	id, sessionID     string
	update            core.CommandSpec
	checkShrinkMemory bool
	memoryBytes       uint64
}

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
	size, ok := allocation.(core.SessionResourceAllocationContainer)
	if !ok || size.Validate() != nil {
		return nil, errors.New("container update needs positive CPU and memory limits")
	}
	if size.MemoryBytes > math.MaxInt64/2 || size.Cpus > math.MaxInt64/1_000_000_000 {
		return nil, errors.New("container limits are too large")
	}
	host, name, err := hostAndName(locator)
	if err != nil {
		return nil, err
	}
	if host.Kind == core.ImageHostSshNitro {
		return nil, errors.New("Nitro sandboxes do not support container update")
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

	// Both engines default memory+swap to twice memory at creation. Docker
	// rejects growth past the old ceiling unless both change together.
	args := []string{host.Engine(), "update", "--cpus", strconv.FormatUint(size.Cpus, 10),
		"--memory", strconv.FormatUint(size.MemoryBytes, 10)}
	old := record.HostConfig.Memory
	if swap := record.HostConfig.MemorySwap; swap > 0 {
		ceiling := 2 * size.MemoryBytes
		if old > 0 && uint64(old) == size.MemoryBytes && uint64(swap) >= size.MemoryBytes {
			ceiling = uint64(swap)
		}
		args = append(args, "--memory-swap", strconv.FormatUint(ceiling, 10))
	}
	return &ContainerResize{
		host: host, id: record.ID, sessionID: sessionID,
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
	output, err := ExecuteChecked(executor, command)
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

// ApplyContainerResize reports uncertainty when the update may have run
// but the executor or SSH transport lost its result.
func ApplyContainerResize(plan *ContainerResize, executor core.CommandExecutor) (uncertain bool, err error) {
	output, err := executor.Execute(&plan.update)
	if err != nil {
		return true, err
	}
	_, err = CheckOutput(&plan.update, output)
	return plan.host.SSH != nil && output.Status == 255, err
}

// InspectContainerSize reads the owned container's current limits by ID.
func InspectContainerSize(plan *ContainerResize, executor core.CommandExecutor) (core.SessionResourceAllocationContainer, error) {
	var zero core.SessionResourceAllocationContainer
	record, err := inspect(&plan.host, plan.id, executor)
	if err != nil {
		return zero, err
	}
	if record == nil {
		return zero, ErrRetainedContainerMissing
	}
	if record.ID != plan.id {
		return zero, errors.New("container inspection returned a different ID")
	}
	if err := owned(record, plan.sessionID); err != nil {
		return zero, err
	}
	size, ok := record.HostConfig.containerSize()
	if !ok {
		return zero, fmt.Errorf("expected positive whole CPUs and memory limits, got NanoCpus=%d Memory=%d", record.HostConfig.NanoCpus, record.HostConfig.Memory)
	}
	return size, nil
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
