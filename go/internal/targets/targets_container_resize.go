package targets

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PrepareContainerResize prepares an update for the owned container by immutable ID, including
// when stopped. The caller resolves target defaults first: update treats
// zero as unchanged, so it cannot remove an existing limit.
func PrepareContainerResize(locator *core.TargetsTargetLocator, sessionID string, allocation core.SessionResourceAllocation, executor core.CommandExecutor) (*core.CommandSpec, error) {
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
	return &command, nil
}

// ApplyContainerResize runs only the update prepared for the inspected container.
func ApplyContainerResize(command *core.CommandSpec, executor core.CommandExecutor) error {
	_, err := ExecuteChecked(executor, *command)
	return err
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
