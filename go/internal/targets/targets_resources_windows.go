// Port of mj-targets/src/targets/resources.rs: Windows has no POSIX shell,
// so local storage is measured through its volume APIs. The daemon and
// remote worker use the same native CPU and memory sampler.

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
	kernel32                         = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx         = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetActiveProcessorGroupCount = kernel32.NewProc("GetActiveProcessorGroupCount")
	procNtQuerySystemInformationEx   = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtQuerySystemInformationEx")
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

// GetSystemTimes measures just the calling thread's group on large hosts.
// Query each group explicitly, using its USHORT index as the input buffer.
func readWindowsSystemTimes() (windowsSystemTimes, error) {
	if err := procNtQuerySystemInformationEx.Find(); err != nil {
		return windowsSystemTimes{}, err
	}
	groups, _, _ := procGetActiveProcessorGroupCount.Call()
	if uint16(groups) == 0 {
		return windowsSystemTimes{}, fmt.Errorf("no active Windows processor groups")
	}
	var times windowsSystemTimes
	for group := range uint16(groups) {
		processors, err := windowsGroupPerformance(group)
		if err != nil {
			return windowsSystemTimes{}, fmt.Errorf("processor group %d: %w", group, err)
		}
		if err := times.addGroup(processors); err != nil {
			return windowsSystemTimes{}, err
		}
	}
	return times, nil
}

func windowsGroupPerformance(group uint16) ([]windowsProcessorPerformance, error) {
	const systemProcessorPerformanceInformation = 8
	const size = uint32(unsafe.Sizeof(windowsProcessorPerformance{}))
	count := windows.GetActiveProcessorCount(group)
	if count == 0 {
		return nil, fmt.Errorf("no active processors")
	}
	for attempt := 0; ; attempt++ {
		processors := make([]windowsProcessorPerformance, count)
		var length uint32
		result, _, _ := procNtQuerySystemInformationEx.Call(
			systemProcessorPerformanceInformation, uintptr(unsafe.Pointer(&group)), unsafe.Sizeof(group),
			uintptr(unsafe.Pointer(&processors[0])), uintptr(count*size), uintptr(unsafe.Pointer(&length)))
		status := windows.NTStatus(result)
		if status == windows.STATUS_INFO_LENGTH_MISMATCH && attempt == 0 && length > 0 && length%size == 0 {
			count = length / size
			continue
		}
		if status != 0 {
			return nil, fmt.Errorf("NtQuerySystemInformationEx: %w", status)
		}
		if length == 0 || length%size != 0 || length > count*size {
			return nil, fmt.Errorf("invalid processor information length %d", length)
		}
		return processors[:length/size], nil
	}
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
	cpu, err := windowsCPUPercent(first, second)
	if err != nil {
		return core.DeploymentCapacityUsage{}, err
	}
	status := memoryStatusEx{length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	result, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 {
		return core.DeploymentCapacityUsage{}, fmt.Errorf("GlobalMemoryStatusEx: %w", err)
	}
	return core.DeploymentCapacityUsage{
		CPUPercent:       &cpu,
		MemoryUsedBytes:  status.totalPhys - min(status.availPhys, status.totalPhys),
		MemoryTotalBytes: status.totalPhys,
		LogicalCores:     second.cores,
		Storage:          []core.HostStorageSample{},
	}, nil
}

// FormatWindowsHostCapacity is a reading in the lines ParseHostCapacity
// reads.
func FormatWindowsHostCapacity(usage core.DeploymentCapacityUsage) string {
	return fmt.Sprintf("cpu.percent=%d\nlogical.cores=%d\nmemory.max=%d\nmemory.current=%d\n",
		*usage.CPUPercent, usage.LogicalCores, usage.MemoryTotalBytes, usage.MemoryUsedBytes)
}
