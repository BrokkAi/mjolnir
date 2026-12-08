// Port of the macOS branch of mj-daemon/src/pollers/capacity.rs
// `collect_local_capacity`: what Rust's sysinfo reads, read as the remote
// macOS capacity probe reads it (sysctl, vm_stat and top).

//go:build darwin

package daemon

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// systemCapacity is one reading of this machine's CPU and memory.
type systemCapacity struct {
	cpuPercent       uint8
	memoryUsedBytes  uint64
	memoryTotalBytes uint64
	logicalCores     uint64
}

var (
	darwinPageSize = regexp.MustCompile(`page size of (\d+) bytes`)
	darwinPages    = regexp.MustCompile(`^(Pages active|Pages wired down|Pages occupied by compressor):\s+(\d+)\.`)
	darwinCPUIdle  = regexp.MustCompile(`^CPU usage:.* ([0-9.]+)% idle`)
)

func darwinOutput(program string, args ...string) (string, error) {
	command := core.NewCommandSpec(program, args).WithPurpose("sample local capacity")
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		return "", err
	}
	if output.Status != 0 {
		return "", fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return core.LossyUTF8(output.Stdout), nil
}

// sampleSystemCapacity counts active, wired and compressed pages as used;
// inactive and speculative pages are reclaimable cache. top's second sample
// measures an interval, not uptime.
func sampleSystemCapacity() (systemCapacity, error) {
	totalText, err := darwinOutput("sysctl", "-n", "hw.memsize")
	if err != nil {
		return systemCapacity{}, err
	}
	total, err := strconv.ParseUint(strings.TrimSpace(totalText), 10, 64)
	if err != nil {
		return systemCapacity{}, fmt.Errorf("parse hw.memsize: %w", err)
	}
	coresText, err := darwinOutput("sysctl", "-n", "hw.logicalcpu")
	if err != nil {
		return systemCapacity{}, err
	}
	cores, err := strconv.ParseUint(strings.TrimSpace(coresText), 10, 64)
	if err != nil {
		return systemCapacity{}, fmt.Errorf("parse hw.logicalcpu: %w", err)
	}
	pages, err := darwinOutput("vm_stat")
	if err != nil {
		return systemCapacity{}, err
	}
	var pageSize, used uint64
	for _, line := range strings.Split(pages, "\n") {
		if match := darwinPageSize.FindStringSubmatch(line); match != nil {
			pageSize, _ = strconv.ParseUint(match[1], 10, 64)
		}
		if match := darwinPages.FindStringSubmatch(line); match != nil {
			count, _ := strconv.ParseUint(match[2], 10, 64)
			used += count
		}
	}
	if pageSize == 0 || total == 0 {
		return systemCapacity{}, fmt.Errorf("vm_stat did not report a page size")
	}
	cpuText, err := darwinOutput("top", "-l", "2", "-s", "1", "-n", "0")
	if err != nil {
		return systemCapacity{}, err
	}
	idle := -1.0
	for _, line := range strings.Split(cpuText, "\n") {
		if match := darwinCPUIdle.FindStringSubmatch(line); match != nil {
			idle, _ = strconv.ParseFloat(match[1], 64)
		}
	}
	if idle < 0 {
		return systemCapacity{}, fmt.Errorf("top did not report CPU usage")
	}
	return systemCapacity{
		cpuPercent:       uint8(min(max(100-idle+0.5, 0), 100)),
		memoryUsedBytes:  min(used*pageSize, total),
		memoryTotalBytes: total,
		logicalCores:     cores,
	}, nil
}
