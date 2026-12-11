//go:build !linux || !amd64 || android

package githubrelevance

import "github.com/BrokkAi/mjolnir/go/internal/core"

// discoverGPUDevices: only x86-64 Linux enumerates CUDA devices.
func discoverGPUDevices() []core.GuardianGpuDevice {
	return nil
}
