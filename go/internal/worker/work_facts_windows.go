// Port of mj-worker/src/work_facts.rs: the Windows worker-job scan.

//go:build windows

package worker

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

var procQueryFullProcessImageNameW = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryFullProcessImageNameW")

func readTable(_ string) (ProcessTable, error) {
	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		return ProcessTable{}, err
	}
	job, found, err := core.OpenWorkerJob(identity)
	if err != nil {
		return ProcessTable{}, err
	}
	if !found {
		return ProcessTable{}, errors.New("worker job object is not available")
	}
	defer job.Close()
	ids, err := job.WorkerProcessIDs()
	if err != nil {
		return ProcessTable{}, fmt.Errorf("list worker job processes: %w", err)
	}
	members, err := job.WorkerMembers(ids)
	if err != nil {
		return ProcessTable{}, fmt.Errorf("inspect worker job processes: %w", err)
	}

	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return ProcessTable{}, fmt.Errorf("snapshot process parents: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	parents := map[uint32]uint32{}
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[entry.ProcessID] = entry.ParentProcessID
	}
	if err != nil && !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return ProcessTable{}, fmt.Errorf("read process parent snapshot: %w", err)
	}

	sampledMs := core.EpochMillis()
	rows := make([]ProcRow, 0, len(members))
	described := make(map[uint32]Described, len(members))
	for _, member := range members {
		exe, err := windowsProcessImageName(member.Pid)
		if err != nil {
			return ProcessTable{}, err
		}
		created := windows.Filetime{
			LowDateTime:  uint32(member.Start),
			HighDateTime: uint32(member.Start >> 32),
		}
		createdMs := created.Nanoseconds() / 1_000_000
		rows = append(rows, ProcRow{
			Pid:   member.Pid,
			Ppid:  parents[member.Pid],
			AgeMs: max(core.SaturatingSubInt64(sampledMs, createdMs), 0),
			// Job membership is kernel-enforced attribution, including orphans.
			// selectProcesses still excludes the worker, observers, and harness.
			Marker: WorkFactsMarkerPresent,
		})
		described[member.Pid] = Described{
			Command:          exe,
			Exe:              &exe,
			ExeAuthoritative: true,
			Identity:         fmt.Sprintf("win:%d", member.Start),
		}
	}
	return ProcessTable{
		Rows: rows,
		Reader: newProcessReader(func(row *ProcRow) Described {
			return described[row.Pid]
		}),
		SampledMs:    sampledMs,
		ResolutionMs: 1,
	}, nil
}

func windowsProcessImageName(pid uint32) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", fmt.Errorf("open process %d for executable inspection: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	buffer := make([]uint16, 32_768)
	size := uint32(len(buffer))
	result, _, callErr := procQueryFullProcessImageNameW.Call(
		uintptr(handle), 0, uintptr(unsafe.Pointer(&buffer[0])), uintptr(unsafe.Pointer(&size)),
	)
	if result == 0 {
		return "", fmt.Errorf("query executable path for process %d: %w", pid, callErr)
	}
	return windows.UTF16ToString(buffer[:size]), nil
}
