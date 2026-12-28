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
	host           core.ImageHost
	id, sessionID  string
	update         core.CommandSpec
	AlreadyApplied bool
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

	// A cgroup v2 shrink can invoke the OOM killer. Check the current
	// charge (engine stats round and subtract cache). Usage may still grow
	// between the sample and the update.
	if old := record.HostConfig.Memory; record.State.mayRunProcesses() && (old <= 0 || uint64(old) > size.MemoryBytes) {
		command := host.Command([]string{host.Engine(), "exec", record.ID, "sh", "-c", containerMemorySample}, "read container memory usage")
		output, err := ExecuteChecked(executor, command)
		if err != nil {
			return nil, fmt.Errorf("check container memory usage: %w", err)
		}
		usage, err := strconv.ParseUint(strings.TrimSpace(string(output.Stdout)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read container memory usage: %w", err)
		}
		if usage >= size.MemoryBytes {
			return nil, core.RefusalPreconditionf("The container is using %d bytes. Free memory or choose a higher limit.", usage)
		}
	}

	// Both engines default memory+swap to twice memory at creation. Docker
	// rejects growth past the old ceiling unless both change together.
	args := []string{host.Engine(), "update", "--cpus", strconv.FormatUint(size.Cpus, 10),
		"--memory", strconv.FormatUint(size.MemoryBytes, 10)}
	if record.HostConfig.MemorySwap > 0 {
		args = append(args, "--memory-swap", strconv.FormatUint(2*size.MemoryBytes, 10))
	}
	command := host.Command(append(args, record.ID), "resize container")
	current, concrete := record.HostConfig.containerSize()
	return &ContainerResize{host: host, id: record.ID, sessionID: sessionID, update: command, AlreadyApplied: concrete && current == size}, nil
}

// ApplyContainerResize reports uncertainty when the update may have run
// but the executor or SSH transport lost its result.
func ApplyContainerResize(plan *ContainerResize, executor core.CommandExecutor) (uncertain bool, err error) {
	if plan.AlreadyApplied {
		return false, nil
	}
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
const containerMemorySample = `while IFS=: read -r hierarchy controllers rel; do
    case "$hierarchy:$controllers" in
        0:) mount=/sys/fs/cgroup; charge=memory.current ;;
        *:memory) mount=/sys/fs/cgroup/memory; charge=memory.usage_in_bytes ;;
        *) continue ;;
    esac
    file="$mount$rel/$charge"
    if [ -f "$file" ]; then exec cat "$file"; fi
    if [ -f "$mount/$charge" ]; then exec cat "$mount/$charge"; fi
done < /proc/self/cgroup
exit 1`
