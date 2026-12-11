// Port of the Linux branch of mj-daemon/src/pollers/capacity.rs
// `collect_local_capacity`: what Rust's sysinfo reads, read from /proc.

//go:build linux

package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// minimumCPUUpdateInterval is sysinfo's MINIMUM_CPU_UPDATE_INTERVAL on
// Linux: CPU usage is the change between two readings this far apart.
const minimumCPUUpdateInterval = 200 * time.Millisecond

// systemCapacity is one reading of this machine's CPU and memory.
type systemCapacity struct {
	cpuPercent       uint8
	memoryUsedBytes  uint64
	memoryTotalBytes uint64
	logicalCores     uint64
}

// cpuTimes is the aggregate `cpu` line of /proc/stat as sysinfo splits it:
// work is every state but idle and iowait.
type cpuTimes struct {
	work  uint64
	total uint64
}

// sampleSystemCapacity is sysinfo's refresh_memory, two refresh_cpu_usage
// calls a minimum interval apart, global_cpu_usage and the CPU count.
func sampleSystemCapacity() (systemCapacity, error) {
	first, cores, err := readCPUStat("/proc/stat")
	if err != nil {
		return systemCapacity{}, err
	}
	time.Sleep(minimumCPUUpdateInterval)
	second, _, err := readCPUStat("/proc/stat")
	if err != nil {
		return systemCapacity{}, err
	}
	total, available, err := readMemory("/proc/meminfo")
	if err != nil {
		return systemCapacity{}, err
	}
	return systemCapacity{
		cpuPercent:       cpuPercentBetween(first, second),
		memoryUsedBytes:  total - min(available, total),
		memoryTotalBytes: total,
		logicalCores:     uint64(cores),
	}, nil
}

// cpuPercentBetween is `global_cpu_usage().round().clamp(0.0, 100.0) as u8`.
func cpuPercentBetween(before, after cpuTimes) uint8 {
	total := after.total - min(before.total, after.total)
	work := after.work - min(before.work, after.work)
	if total == 0 {
		return 0
	}
	percent := float64(float64(work) / float64(total) * 100)
	return uint8(min(max(roundHalfAwayFromZero(percent), 0), 100))
}

// roundHalfAwayFromZero is f64::round.
func roundHalfAwayFromZero(value float64) float64 {
	if value < 0 {
		return -float64(int64(-value + 0.5))
	}
	return float64(int64(value + 0.5))
}

func readCPUStat(path string) (aggregate cpuTimes, cores int, err error) {
	file, err := os.Open(path)
	if err != nil {
		return cpuTimes{}, 0, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	found := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		if fields[0] != "cpu" {
			// cpu0, cpu1, ...: one per logical CPU.
			if _, numeric := strconv.Atoi(strings.TrimPrefix(fields[0], "cpu")); numeric == nil {
				cores++
			}
			continue
		}
		var values [10]uint64
		for index := 0; index < len(values) && index+1 < len(fields); index++ {
			value, parseErr := strconv.ParseUint(fields[index+1], 10, 64)
			if parseErr != nil {
				return cpuTimes{}, 0, fmt.Errorf("parse %s: %w", path, parseErr)
			}
			values[index] = value
		}
		// user nice system idle iowait irq softirq steal (guest times are
		// already part of user and nice).
		work := values[0] + values[1] + values[2] + values[5] + values[6] + values[7]
		aggregate = cpuTimes{work: work, total: work + values[3] + values[4]}
		found = true
	}
	if err := scanner.Err(); err != nil {
		return cpuTimes{}, 0, err
	}
	if !found {
		return cpuTimes{}, 0, fmt.Errorf("%s has no cpu line", path)
	}
	return aggregate, cores, nil
}

// readMemory is MemTotal and the memory available without swapping, in
// bytes: MemAvailable, or free, buffers and cache on a kernel without it.
func readMemory(path string) (total uint64, available uint64, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	values := map[string]uint64{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		name, rest, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		value, parseErr := strconv.ParseUint(fields[0], 10, 64)
		if parseErr != nil {
			continue
		}
		if len(fields) > 1 && fields[1] == "kB" {
			value *= 1024
		}
		values[name] = value
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, err
	}
	total, hasTotal := values["MemTotal"]
	if !hasTotal {
		return 0, 0, errors.New(path + " has no MemTotal")
	}
	if available, ok := values["MemAvailable"]; ok {
		return total, available, nil
	}
	return total, values["MemFree"] + values["Buffers"] + values["Cached"], nil
}
