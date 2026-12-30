// Port of mj-targets/src/targets/resources.rs.

package targets

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const hostResourceUsageScript = `
memory_proc_root=${1:-/proc}
read_cpu() { awk '/^cpu / { total=0; for (i=2; i<=NF; i++) total += $i; print total, $5 + $6 }' /proc/stat; }
set -- $(read_cpu); total_before=$1; idle_before=$2
sleep 0.25
set -- $(read_cpu); total_after=$1; idle_after=$2
awk -v total="$((total_after - total_before))" -v idle="$((idle_after - idle_before))" \
    'BEGIN { if (total > 0) printf "cpu.percent=%.0f\n", (total - idle) * 100 / total }'
arc_size=0
arc_min=0
arcstats="$memory_proc_root/spl/kstat/zfs/arcstats"
if [ -r "$arcstats" ]; then
    set -- $(awk '
        $1 == "c_min" { arc_min = $3 }
        $1 == "size" { arc_size = $3 }
        END { printf "%.0f %.0f\n", arc_size, arc_min }
    ' "$arcstats")
    arc_size=$1
    arc_min=$2
fi
awk -v arc_size="$arc_size" -v arc_min="$arc_min" '
    /^MemTotal:/ { memory_total = $2 }
    /^MemAvailable:/ { memory_available = $2 }
    /^SwapTotal:/ { swap_total = $2 }
    /^SwapFree:/ { swap_free = $2 }
    END {
        memory_total *= 1024
        memory_available *= 1024
        # Like btop, count ARC above its minimum size as reclaimable cache.
        if (arc_size > arc_min) memory_available += arc_size - arc_min
        if (memory_available > memory_total) memory_available = memory_total
        printf "memory.current=%.0f\n", memory_total - memory_available
        printf "memory.max=%.0f\n", memory_total
        printf "memory.swap.current=%.0f\n", (swap_total - swap_free) * 1024
        printf "memory.swap.max=%.0f\n", swap_total * 1024
    }
' "$memory_proc_root/meminfo"
printf 'logical.cores=%s\n' "$(getconf _NPROCESSORS_ONLN 2>/dev/null || nproc)"
dmi=/sys/devices/virtual/dmi/id
if vendor=$(cat "$dmi/sys_vendor" 2>/dev/null) &&
   [ "$(printf '%s' "$vendor" | awk '{sub(/^[[:space:]]+/, ""); sub(/[[:space:]]+$/, ""); print}')" = 'Amazon EC2' ] &&
   product=$(cat "$dmi/product_name" 2>/dev/null) && [ -n "$product" ]; then
    printf 'ec2.instance_type=%s\n' "$product"
fi
`

const awsAllocatedCapacityScript = `
awk '/^MemTotal:/ { printf "memory.total=%.0f\n", $2 * 1024 }' /proc/meminfo
printf 'logical.cores=%s\n' "$(getconf _NPROCESSORS_ONLN 2>/dev/null || nproc)"
`

// ec2StoragePaths is where Mjolnir writes on an EC2 instance besides the paths
// of its sessions.
var ec2StoragePaths = [5]string{
	core.RemoteWorkersDirectory,
	core.RemoteProfilesDirectory,
	core.RemoteCacheDirectory,
	core.DefaultBuildCacheDirectory,
	core.TemporaryDirectory,
}

// Keep the OS identifier on the host. An unavailable ID or hash tool
// leaves the fingerprint unknown without losing the resource sample.
// Parenthesize case patterns so macOS /bin/sh (Bash 3.2 in POSIX mode)
// can parse this script when embedded inside $(...).
const machineFingerprintScript = `
machine_fingerprint() {
    case "$platform" in
        (Linux)
            id=$(cat /etc/machine-id) || return
            set -- sha256sum ;;
        (Darwin)
            id=$(ioreg -rd1 -c IOPlatformExpertDevice | awk -F'"' '$2 == "IOPlatformUUID" {print $4}') || return
            set -- shasum -a 256 ;;
        (*) return ;;
    esac
    id=$(printf '%s' "$id" | tr -d '-' | tr 'A-F' 'a-f') || return
    case "$id" in
        (*[!0-9a-f]*|00000000000000000000000000000000|ffffffffffffffffffffffffffffffff) return ;;
    esac
    [ "${#id}" = 32 ] || return
    digest=$(printf 'mjolnir:capacity:v1:%s:%s' "$platform" "$id" | "$@") || return
    printf 'machine.fingerprint=%s\n' "${digest%% *}"
}
platform=$(uname -s)
machine_fingerprint 2>/dev/null || :
`

// SSHHostCapacityCommand samples a host's CPU and memory. Its free space is
// measured by SSHHostStorageCommand, a command of its own: `df` on a mount
// that stops answering hangs until the probe's deadline, and that must not
// cost the host its CPU and memory reading.
func SSHHostCapacityCommand(ssh *core.SshTarget) core.CommandSpec {
	const purpose = "sample deployment host capacity"
	if ssh.Os.IsWindows() {
		// The pinned host helper needs the login's architecture first.
		// The capacity poller runs both steps through the worker store.
		return SSHPlatformProbe(ssh).WithPurpose(purpose)
	}
	script := fmt.Sprintf("set -eu\n%s\ncase $platform in\nDarwin)\n%s\n;;\nLinux)\n%s\n;;\n*) echo 'unsupported host operating system for capacity sampling' >&2; exit 1;;\nesac",
		machineFingerprintScript, darwinHostResourceUsageScript, hostResourceUsageScript)
	return core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"sh", "-c", script, "mj-capacity"}).WithPurpose(purpose)
}

// SSHHostStorageCommand measures the free space at each of storagePaths on a
// host (relative paths are under the SSH user's home).
func SSHHostStorageCommand(ssh *core.SshTarget, storagePaths []string) core.CommandSpec {
	const purpose = "measure deployment host free space"
	if ssh.Os.IsWindows() {
		return core.SSHWindowsStorageCommand(ssh, storagePaths).WithPurpose(purpose)
	}
	words := append([]string{"sh", "-c", core.StorageProbeScript, "mj-storage"}, storagePaths...)
	return core.SSHCommand(core.SshTrafficClassControl, ssh, words).WithPurpose(purpose)
}

// SSHNitroHostCapacityCommand is SSHHostCapacityCommand for a host with
// Nitro sandbox targets: the same sample, then the sandbox memory pool from
// the Nitro Enclaves driver as `memory.pool.total=` and `memory.pool.free=`
// lines, in bytes.
//
// Sandbox memory comes from the pool reserved at boot, so the pool is the
// sandboxes' budget for admission. The driver's counters are host-wide and
// readable by every user, so every login reports the same pool, whatever it
// runs and whether or not the engine is installed. A host without the
// driver's memory pool reports physical memory alone; a memory pool whose
// counters cannot be read fails the sample, rather than passing physical
// memory off as the pool.
func SSHNitroHostCapacityCommand(ssh *core.SshTarget) core.CommandSpec {
	command := SSHHostCapacityCommand(ssh)
	if len(command.Args) == 0 {
		panic("an SSH command ends with the remote command line")
	}
	last := len(command.Args) - 1
	command.Args[last] = fmt.Sprintf(`%[1]s && if [ -d %[2]s/mem_pool ]; then total=$(cat %[2]s/mem_pool/total) && free=$(cat %[2]s/mem_pool/free) || exit 1; printf 'memory.pool.total=%%s\nmemory.pool.free=%%s\n' "$total" "$free"; fi`,
		command.Args[last], core.NitroEnclavesSysfs)
	return command
}

// vm_stat reports pages, whose size differs between Intel and Apple silicon.
// Count active, wired and compressed pages as used; inactive/speculative
// pages are reclaimable cache. top's second sample measures an interval, not
// uptime.

const darwinHostResourceUsageScript = `
export LC_ALL=C
memory_total=$(sysctl -n hw.memsize)
cores=$(sysctl -n hw.logicalcpu)
pages=$(vm_stat)
cpu=$(top -l 2 -s 1 -n 0)
printf '%s\n' "$pages" | awk -v total="$memory_total" '
    /page size of/ { page_size = $8 }
    /^Pages active:/ { active = $3 }
    /^Pages wired down:/ { wired = $4 }
    /^Pages occupied by compressor:/ { compressed = $5 }
    END {
        if (page_size <= 0 || total <= 0) exit 1
        used = (active + wired + compressed) * page_size
        if (used > total) used = total
        printf "memory.current=%.0f\nmemory.max=%.0f\n", used, total
    }'
printf '%s\n' "$cpu" | awk '
    /^CPU usage:/ { idle = $7; found = 1 }
    END {
        if (!found) exit 1
        printf "cpu.percent=%.2f\n", 100 - idle
    }'
printf 'logical.cores=%s\n' "$cores"
`

// AWSAllocatedCapacityCommand samples the instance's CPU and memory totals.
func AWSAllocatedCapacityCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	if locator.Kind != core.TargetsTargetLocatorAwsEc2 {
		return core.CommandSpec{}, errors.New("AWS allocated-capacity probes require an EC2 locator")
	}
	args := []string{"sh", "-c", awsAllocatedCapacityScript}
	return core.CommandOnLocator(core.SshTrafficClassControl, locator, sessionID, args, "sample EC2 allocated capacity")
}

// StorageSamples is the storage lines of a probe's output, as one sample for
// host.
func StorageSamples(output []byte, host string) []core.HostStorageSample {
	home, filesystems := core.ParseStorageLines(output)
	if len(filesystems) == 0 {
		return []core.HostStorageSample{}
	}
	return []core.HostStorageSample{{Host: host, Home: home, Filesystems: filesystems}}
}

// MeasureLocalStorage is the home and the filesystems under paths on this
// machine: what the daemon's capacity service and doctor both report for
// local targets. Unix runs core.StorageProbeScript through executor; Windows
// has no POSIX shell, so it asks its volume APIs.
func MeasureLocalStorage(paths []string, executor core.CommandExecutor) (*string, []core.FilesystemSpace, error) {
	return measureLocalStorage(paths, executor)
}

// measureUnixStorage runs core.StorageProbeScript over paths through
// executor (Rust's Unix branch of measure_local_storage).
func measureUnixStorage(paths []string, executor core.CommandExecutor) (*string, []core.FilesystemSpace, error) {
	probe := core.NewCommandSpec("sh", []string{"-c", core.StorageProbeScript, "mj-storage"}).
		WithPurpose("measure local free space")
	probe.Args = append(probe.Args, paths...)
	output, err := executor.Execute(&probe)
	if err != nil {
		return nil, nil, err
	}
	if output.Status != 0 {
		return nil, nil, fmt.Errorf("%s failed with status %d: %s", probe.Purpose, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	home, filesystems := core.ParseStorageLines(output.Stdout)
	return home, filesystems, nil
}

// ParseHostCapacity reads SSHHostCapacityCommand's output. It has no storage:
// SSHHostStorageCommand measures that.
func ParseHostCapacity(output []byte) (core.DeploymentCapacityUsage, error) {
	values := parseKeyValues(output)
	total, err := parseRequiredU64(values, "memory.max")
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	used, err := parseRequiredU64(values, "memory.current")
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	_, hasPoolTotal := values["memory.pool.total"]
	_, hasPoolFree := values["memory.pool.free"]
	memoryPool := hasPoolTotal || hasPoolFree
	var physicalMemory *core.HostMemoryUsage
	if memoryPool {
		physicalMemory = &core.HostMemoryUsage{UsedBytes: used, TotalBytes: total}
		if total, err = parseRequiredU64(values, "memory.pool.total"); err != nil {
			return core.DeploymentCapacityUsage{}, err
		}
		free, err := parseRequiredU64(values, "memory.pool.free")
		if err != nil {
			return core.DeploymentCapacityUsage{}, err
		}
		if free > total {
			return core.DeploymentCapacityUsage{}, errors.New("capacity probe reported more free sandbox pool memory than the pool holds")
		}
		used = total - free
	}
	fingerprint := values["machine.fingerprint"]
	if !core.IsLowerHexSha256(fingerprint) {
		fingerprint = ""
	}
	var instanceType *string
	if value, ok := values["ec2.instance_type"]; ok && value != "" {
		instanceType = &value
	}
	cpuText, err := requiredValue(values, "cpu.percent")
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	cpu, err := parsePercent(cpuText)
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	cores, err := parseRequiredU64(values, "logical.cores")
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	return core.DeploymentCapacityUsage{
		MachineFingerprint: fingerprint,
		EC2InstanceType:    instanceType,
		PhysicalMemory:     physicalMemory,
		MemoryPool:         memoryPool,
		CPUPercent:         &cpu,
		MemoryUsedBytes:    used,
		MemoryTotalBytes:   total,
		LogicalCores:       cores,
		Storage:            []core.HostStorageSample{},
	}, nil
}

func ParseAWSAllocatedCapacity(output []byte) (core.DeploymentCapacityUsage, error) {
	values := parseKeyValues(output)
	memoryTotal, err := parseRequiredU64(values, "memory.total")
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	cores, err := parseRequiredU64(values, "logical.cores")
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	return core.DeploymentCapacityUsage{
		MemoryTotalBytes: memoryTotal,
		LogicalCores:     cores,
		Storage:          []core.HostStorageSample{},
	}, nil
}

func parseKeyValues(output []byte) map[string]string {
	values := map[string]string{}
	for _, line := range libLines(lossyText(output)) {
		if key, value, ok := strings.Cut(line, "="); ok {
			values[key] = strings.TrimSpace(value)
		}
	}
	return values
}

func requiredValue(values map[string]string, key string) (string, error) {
	value, ok := values[key]
	if !ok {
		return "", fmt.Errorf("capacity probe did not expose %s", key)
	}
	return value, nil
}

func parseRequiredU64(values map[string]string, key string) (uint64, error) {
	text, err := requiredValue(values, key)
	if err != nil {
		return 0, err
	}
	value, err := libParseU64(text)
	if err != nil {
		return 0, fmt.Errorf("capacity probe reported invalid %s: %w", key, err)
	}
	return value, nil
}

func parsePercent(value string) (uint8, error) {
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, fmt.Errorf("invalid percentage %s: invalid float literal", core.RustDebugString(value))
	}
	if math.IsInf(parsed, 0) || math.IsNaN(parsed) {
		// Rust formats the parsed float here: inf, -inf or NaN.
		text := "NaN"
		switch {
		case math.IsInf(parsed, 1):
			text = "inf"
		case math.IsInf(parsed, -1):
			text = "-inf"
		}
		return 0, fmt.Errorf("invalid percentage %s", text)
	}
	return uint8(min(max(math.Round(parsed), 0), 100)), nil
}

func ValidateResourceAllocation(targetKind core.ResourceAllocationKind, allocation core.SessionResourceAllocation) error {
	switch allocation := allocation.(type) {
	case nil:
		return nil
	case core.SessionResourceAllocationContainer:
		if err := allocation.Validate(); err != nil {
			return core.RefusalUnusablef("a container size needs a CPU count and a memory size above zero").Wrap(err)
		}
		if targetKind == core.ResourceAllocationKindContainer {
			return nil
		}
	case core.SessionResourceAllocationAwsEc2:
		if err := allocation.Validate(); err != nil {
			return core.RefusalUnusablef("an EC2 resource allocation needs an instance type, a CPU count and a memory size").Wrap(err)
		}
		if targetKind == core.ResourceAllocationKindAwsEc2 {
			return nil
		}
	}
	if targetKind == core.ResourceAllocationKindFixed {
		return core.RefusalUnusablef("bare targets have fixed host resources").WithCode(core.BareTargetFixedResourcesCode)
	}
	return core.RefusalUnusablef("this resource allocation does not match the selected runtime; give a container size only to a container runtime, or leave the size out")
}
