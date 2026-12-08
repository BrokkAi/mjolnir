// Port of the Windows branch of mj-daemon/src/pollers/capacity.rs
// `collect_local_capacity`: what Rust's sysinfo reads, read from the kernel32
// calls it makes.

//go:build windows

package daemon

import (
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// minimumCPUUpdateInterval is sysinfo's MINIMUM_CPU_UPDATE_INTERVAL: CPU
// usage is the change between two readings this far apart.
const minimumCPUUpdateInterval = 200 * time.Millisecond

// systemCapacity is one reading of this machine's CPU and memory.
type systemCapacity struct {
	cpuPercent       uint8
	memoryUsedBytes  uint64
	memoryTotalBytes uint64
	logicalCores     uint64
}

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

// systemTimes are the idle, kernel (which includes idle) and user times,
// in 100 ns units.
type systemTimes struct{ idle, kernel, user uint64 }

func readSystemTimes() (systemTimes, error) {
	var idle, kernel, user windows.Filetime
	result, _, err := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if result == 0 {
		return systemTimes{}, fmt.Errorf("GetSystemTimes: %w", err)
	}
	join := func(time windows.Filetime) uint64 {
		return uint64(time.HighDateTime)<<32 | uint64(time.LowDateTime)
	}
	return systemTimes{idle: join(idle), kernel: join(kernel), user: join(user)}, nil
}

func sampleSystemCapacity() (systemCapacity, error) {
	first, err := readSystemTimes()
	if err != nil {
		return systemCapacity{}, err
	}
	time.Sleep(minimumCPUUpdateInterval)
	second, err := readSystemTimes()
	if err != nil {
		return systemCapacity{}, err
	}
	total := (second.kernel - first.kernel) + (second.user - first.user)
	idle := second.idle - first.idle
	var cpu uint8
	if total > 0 && idle <= total {
		cpu = uint8(min(float64(float64(total-idle)/float64(total)*100)+0.5, 100))
	}
	status := memoryStatusEx{length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	result, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 {
		return systemCapacity{}, fmt.Errorf("GlobalMemoryStatusEx: %w", err)
	}
	return systemCapacity{
		cpuPercent:       cpu,
		memoryUsedBytes:  status.totalPhys - min(status.availPhys, status.totalPhys),
		memoryTotalBytes: status.totalPhys,
		logicalCores:     uint64(runtime.NumCPU()),
	}, nil
}
