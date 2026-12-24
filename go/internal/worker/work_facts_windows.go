// Port of mj-worker/src/work_facts.rs: the process scan on Windows, which
// lists the worker's job object.

//go:build windows

package worker

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// windowsStartResolutionMs is how coarse a process's creation time and the
// wall clock can be: the longest interval of the system timer, 15.625 ms.
const windowsStartResolutionMs = 16

// readTable lists the members of the worker's job object. Windows does not
// show another process's environment, so the session's marker cannot be read.
// The kernel keeps every process the harness starts in the job, orphans
// included, which is stronger evidence than the marker.
func readTable(string) (ProcessTable, error) {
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
	parents, err := windowsProcessParents()
	if err != nil {
		return ProcessTable{}, err
	}

	starts := make(map[uint32]uint64, len(members))
	for _, member := range members {
		starts[member.Pid] = member.Start
	}
	sampledMs := core.EpochMillis()
	rows := make([]ProcRow, 0, len(members))
	described := make(map[uint32]Described, len(members))
	for _, member := range members {
		image, running, err := windowsProcessImage(member.Pid)
		if err != nil {
			return ProcessTable{}, err
		}
		if !running {
			continue
		}
		// Windows keeps the ID of a parent that has exited, and may give it
		// to a newer process. A parent younger than its child is not one.
		parent := parents[member.Pid]
		if start, inJob := starts[parent]; inJob && start > member.Start {
			parent = 0
		}
		created := windows.Filetime{LowDateTime: uint32(member.Start), HighDateTime: uint32(member.Start >> 32)}
		rows = append(rows, ProcRow{
			Pid:    member.Pid,
			Ppid:   parent,
			AgeMs:  max(core.SaturatingSubInt64(sampledMs, created.Nanoseconds()/1_000_000), 0),
			Marker: WorkFactsMarkerPresent,
		})
		described[member.Pid] = Described{
			Command:          image,
			Exe:              &image,
			ExeAuthoritative: true,
			Identity:         fmt.Sprintf("win:%d", member.Start),
		}
	}
	return ProcessTable{
		Rows:         rows,
		Reader:       newProcessReader(func(row *ProcRow) Described { return described[row.Pid] }),
		SampledMs:    sampledMs,
		ResolutionMs: windowsStartResolutionMs,
	}, nil
}

// windowsProcessParents is the parent recorded for every process of the host.
func windowsProcessParents() (map[uint32]uint32, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("snapshot process parents: %w", err)
	}
	defer windows.CloseHandle(snapshot) //nolint:errcheck // a snapshot that was only read
	parents := map[uint32]uint32{}
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[entry.ProcessID] = entry.ParentProcessID
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("read process parent snapshot: %w", err)
	}
	return parents, nil
}

// windowsProcessImage is the executable of pid; running is false when the
// process exited after the job was listed.
func windowsProcessImage(pid uint32) (image string, running bool, err error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("open process %d to read its executable: %w", pid, err)
	}
	defer windows.CloseHandle(handle) //nolint:errcheck // a handle that was only read
	// The longest path Windows supports, in UTF-16 units.
	buffer := make([]uint16, 32_768)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
		if wait, waitErr := windows.WaitForSingleObject(handle, 0); waitErr == nil && wait == windows.WAIT_OBJECT_0 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read the executable of process %d: %w", pid, err)
	}
	return windows.UTF16ToString(buffer[:size]), true, nil
}
