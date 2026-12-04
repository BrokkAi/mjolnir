//go:build !linux || !amd64 || android

package githubrelevance

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Port of mj-github-relevance/src/onnx_runtime/runtime.rs: only x86-64
// Linux probes CUDA in select.
func probeCUDA() (missing []string, driver bool) {
	return nil, false
}

// discoverGPUDevices: only x86-64 Linux enumerates CUDA devices.
func discoverGPUDevices() []core.GuardianGpuDevice {
	return nil
}
