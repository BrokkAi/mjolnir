//go:build windows

package worker

import (
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func processTreeCpuTime(root uint32) (time.Duration, error) {
	start, cpu, err := windowsProcessCPU(root)
	if err != nil {
		return 0, fmt.Errorf("read worker CPU time for pid %d: %w", root, err)
	}
	// Use only the job named for this exact root. An enclosing job can
	// also contain the caller, other workers, or unrelated processes.
	job, found, err := core.OpenWorkerJob(core.WorkerIdentity{Pid: root, Start: start})
	if err != nil {
		return 0, err
	}
	if found {
		defer job.Close()
		return job.CPUTime()
	}

	// Ordinary process roots have no cumulative job counter. Follow live
	// descendants as on Linux, rejecting parent IDs reused after birth.
	parents, err := windowsProcessParents()
	if err != nil {
		return 0, err
	}
	children := make(map[uint32][]uint32)
	for pid, parent := range parents {
		children[parent] = append(children[parent], pid)
	}
	pending := []core.WorkerIdentity{{Pid: root, Start: start}}
	seen := map[uint32]bool{root: true}
	for len(pending) != 0 {
		parent := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, pid := range children[parent.Pid] {
			if seen[pid] {
				continue
			}
			seen[pid] = true
			birth, used, err := windowsProcessCPU(pid)
			if err != nil || birth < parent.Start {
				continue // A child can exit or become inaccessible during the scan.
			}
			cpu += used
			pending = append(pending, core.WorkerIdentity{Pid: pid, Start: birth})
		}
	}
	return cpu, nil
}

func windowsProcessCPU(pid uint32) (uint64, time.Duration, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, 0, err
	}
	defer windows.CloseHandle(handle) //nolint:errcheck // query-only handle
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return 0, 0, err
	}
	// Filetime.Nanoseconds converts an absolute date to the Unix epoch.
	// Keep the birth in Windows ticks and treat the CPU fields as durations.
	ticks := func(ft windows.Filetime) uint64 {
		return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
	}
	return ticks(creation), time.Duration(ticks(kernel)+ticks(user)) * 100, nil
}

func onlineCpus() (uint32, error) {
	return core.WindowsOnlineCPUs()
}

func discoverContainerCpuCounter() (cpuCounter, error) {
	return nil, errors.New("container CPU sampling is not supported on this platform")
}
