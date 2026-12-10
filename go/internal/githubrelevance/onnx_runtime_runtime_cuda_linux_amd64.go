//go:build !android

// Port of the #[cfg(all(target_os = "linux", target_arch = "x86_64"))] part
// of mj-github-relevance/src/onnx_runtime/runtime.rs's select: the CUDA
// library probe.

package githubrelevance

import (
	"fmt"

	"github.com/ebitengine/purego"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// cudaSonames are the exact non-system dependencies from ldd of the pinned
// ORT 1.23.0 CUDA provider (not guessed CUDA package names).
var cudaSonames = []string{
	"libcublasLt.so.12",
	"libcublas.so.12",
	"libcurand.so.10",
	"libcufft.so.11",
	"libcudart.so.12",
	"libcudnn.so.9",
}

// probeCUDA opens the driver and then each dependency through the system
// loader, holding every handle until all are checked; no symbol is called.
// driver is false without libcuda.so.1; missing names the dependencies the
// loader could not open.
func probeCUDA() (missing []string, driver bool) {
	handle, err := purego.Dlopen("libcuda.so.1", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil, false
	}
	libraries := []uintptr{handle}
	defer func() {
		for _, library := range libraries {
			// A failed dlclose only leaves the library loaded.
			_ = purego.Dlclose(library)
		}
	}()
	for _, name := range cudaSonames {
		library, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if err != nil {
			missing = append(missing, name)
			continue
		}
		libraries = append(libraries, library)
	}
	return missing, true
}

// discoverGPUDevices enumerates the CUDA devices through the driver API
// (libcuda.so.1), so each index is the ordinal ONNX Runtime's CUDA provider
// sees under its CUDA_DEVICE_ORDER and CUDA_VISIBLE_DEVICES. cuInit
// initializes the driver API without creating a context or using VRAM. A
// missing driver, symbol or any failing call gives no devices.
func discoverGPUDevices() []core.GuardianGpuDevice {
	library, err := purego.Dlopen("libcuda.so.1", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil
	}
	// A failed dlclose only leaves the library loaded.
	defer func() { _ = purego.Dlclose(library) }()
	for _, symbol := range []string{"cuInit", "cuDeviceGetCount", "cuDeviceGet", "cuDeviceGetName"} {
		if _, err := purego.Dlsym(library, symbol); err != nil {
			return nil
		}
	}
	var initialize func(flags uint32) int32
	var countDevices func(count *int32) int32
	var getDevice func(device *int32, ordinal int32) int32
	var deviceName func(name *byte, length int32, device int32) int32
	purego.RegisterLibFunc(&initialize, library, "cuInit")
	purego.RegisterLibFunc(&countDevices, library, "cuDeviceGetCount")
	purego.RegisterLibFunc(&getDevice, library, "cuDeviceGet")
	purego.RegisterLibFunc(&deviceName, library, "cuDeviceGetName")
	var count int32
	if initialize(0) != 0 || countDevices(&count) != 0 || count <= 0 {
		return nil
	}
	var devices []core.GuardianGpuDevice
	for ordinal := int32(0); ordinal < count; ordinal++ {
		var device int32
		buffer := make([]byte, 256)
		if getDevice(&device, ordinal) != 0 || deviceName(&buffer[0], int32(len(buffer)), device) != 0 {
			return nil
		}
		name, ok := cudaDeviceName(buffer)
		if !ok {
			name = fmt.Sprintf("CUDA GPU %d", ordinal)
		}
		devices = append(devices, core.GuardianGpuDevice{Index: uint32(ordinal), Name: name})
	}
	return devices
}
