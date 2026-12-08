// Port of the hosts of mj-daemon/src/pollers/capacity.rs
// `collect_local_capacity` that sysinfo supports and Mjolnir does not run on.

//go:build !linux && !darwin && !windows

package daemon

import "errors"

// systemCapacity is one reading of this machine's CPU and memory.
type systemCapacity struct {
	cpuPercent       uint8
	memoryUsedBytes  uint64
	memoryTotalBytes uint64
	logicalCores     uint64
}

func sampleSystemCapacity() (systemCapacity, error) {
	return systemCapacity{}, errors.New("local capacity sampling is not supported on this platform")
}
