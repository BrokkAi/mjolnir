// Port of mj-targets/src/targets/resources.rs: Windows has no POSIX shell,
// so local storage is measured through its volume APIs. CPU and memory come
// from the kernel32 calls Rust's sysinfo makes; the daemon samples its own
// host with SampleWindowsHostCapacity, and `worker windows-host-capacity`
// prints it for a remote Windows host.

//go:build windows

package targets

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func measureLocalStorage(paths []string, _ core.CommandExecutor) (*string, []core.FilesystemSpace, error) {
	return nil, core.MeasureWindowsFilesystems(paths), nil
}

// windowsCPUUpdateInterval is sysinfo's MINIMUM_CPU_UPDATE_INTERVAL: CPU
// usage is the change between two readings this far apart.
const windowsCPUUpdateInterval = 200 * time.Millisecond

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
)

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

// windowsSystemTimes are the idle, kernel (which includes idle) and user
// times, in 100 ns units.
type windowsSystemTimes struct{ idle, kernel, user uint64 }

func readWindowsSystemTimes() (windowsSystemTimes, error) {
	var idle, kernel, user windows.Filetime
	result, _, err := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if result == 0 {
		return windowsSystemTimes{}, fmt.Errorf("GetSystemTimes: %w", err)
	}
	join := func(time windows.Filetime) uint64 {
		return uint64(time.HighDateTime)<<32 | uint64(time.LowDateTime)
	}
	return windowsSystemTimes{idle: join(idle), kernel: join(kernel), user: join(user)}, nil
}

// SampleWindowsHostCapacity reads this Windows machine's CPU use, memory and
// logical cores. It takes 200 ms: CPU use is measured over that interval.
func SampleWindowsHostCapacity() (core.DeploymentCapacityUsage, error) {
	first, err := readWindowsSystemTimes()
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	time.Sleep(windowsCPUUpdateInterval)
	second, err := readWindowsSystemTimes()
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	total := (second.kernel - first.kernel) + (second.user - first.user)
	idle := second.idle - first.idle
	var cpu uint8
	if total > 0 && idle <= total {
		cpu = uint8(min(float64(total-idle)/float64(total)*100+0.5, 100))
	}
	status := memoryStatusEx{length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	result, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 {
		return core.DeploymentCapacityUsage{}, fmt.Errorf("GlobalMemoryStatusEx: %w", err)
	}
	cores, err := core.WindowsOnlineCPUs()
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	return core.DeploymentCapacityUsage{
		CPUPercent:       &cpu,
		MemoryUsedBytes:  status.totalPhys - min(status.availPhys, status.totalPhys),
		MemoryTotalBytes: status.totalPhys,
		LogicalCores:     uint64(cores),
		Storage:          []core.HostStorageSample{},
	}, nil
}

// FormatWindowsHostCapacity is a reading in the lines ParseHostCapacity
// reads.
func FormatWindowsHostCapacity(usage core.DeploymentCapacityUsage) string {
	return fmt.Sprintf("cpu.percent=%d\nlogical.cores=%d\nmemory.max=%d\nmemory.current=%d\n",
		*usage.CPUPercent, usage.LogicalCores, usage.MemoryTotalBytes, usage.MemoryUsedBytes)
}
