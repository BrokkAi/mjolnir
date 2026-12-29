// Port of the Windows branch of mj-daemon/src/pollers/capacity.rs
// `collect_local_capacity`. targets.SampleWindowsHostCapacity reads the
// kernel; this only gives its reading the daemon's shape.

//go:build windows

package daemon

import "github.com/BrokkAi/mjolnir/go/internal/targets"

// systemCapacity is one reading of this machine's CPU and memory.
type systemCapacity struct {
	cpuPercent       uint8
	memoryUsedBytes  uint64
	memoryTotalBytes uint64
	logicalCores     uint64
}

func sampleSystemCapacity() (systemCapacity, error) {
	usage, err := targets.SampleWindowsHostCapacity()
	if err != nil {
		return systemCapacity{}, err
	}
	return systemCapacity{
		cpuPercent:       *usage.CPUPercent,
		memoryUsedBytes:  usage.MemoryUsedBytes,
		memoryTotalBytes: usage.MemoryTotalBytes,
		logicalCores:     usage.LogicalCores,
	}, nil
}
