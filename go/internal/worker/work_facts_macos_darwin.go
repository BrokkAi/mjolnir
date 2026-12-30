// Port of mj-worker/src/work_facts/macos.rs: the scan itself, which Rust
// builds on macOS only (#[cfg(target_os = "macos")]; here the _darwin file
// suffix).

package worker

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// darwinZombie is the process state of a zombie (sys/proc.h SZOMB).
const darwinZombie = 5

// procPidPathMaxSize is PROC_PIDPATHINFO_MAXSIZE (4 * MAXPATHLEN) from
// <libproc.h>.
const procPidPathMaxSize = 4096

var (
	procPidPathOnce sync.Once
	procPidPathFn   func(pid int32, buffer unsafe.Pointer, bufferSize uint32) int32
)

// darwinProcessExecutablePath reads the kernel-owned vnode path of pid's
// executable through libSystem's proc_pidpath (PROC_PIDPATHINFO), without cgo.
// Unlike ps argv[0] or kern.procargs2, a process cannot rewrite it with exec -a.
func darwinProcessExecutablePath(pid uint32) (string, bool) {
	procPidPathOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if err != nil {
			return
		}
		sym, err := purego.Dlsym(lib, "proc_pidpath")
		if err != nil {
			return
		}
		purego.RegisterFunc(&procPidPathFn, sym)
	})
	if procPidPathFn == nil || pid == 0 || pid > math.MaxInt32 {
		return "", false
	}
	var buf [procPidPathMaxSize]byte
	n := procPidPathFn(int32(pid), unsafe.Pointer(&buf[0]), uint32(len(buf)))
	if n <= 0 || int(n) > len(buf) {
		return "", false
	}
	path := string(buf[:n])
	if nul := strings.IndexByte(path, 0); nul >= 0 {
		path = path[:nul]
	}
	if path == "" || !strings.HasPrefix(path, "/") {
		return "", false
	}
	return path, true
}

// ownExecutablePath reads this worker's own kernel-owned vnode path through
// proc_pidpath so OwnExe stays anchored to the running image even if the
// launch symlink is retargeted during an upgrade.
func ownExecutablePath() *string {
	if path, ok := darwinProcessExecutablePath(uint32(os.Getpid())); ok {
		return &path
	}
	return nil
}

// readTable is every process the scan may consider, from the kernel's process
// list and two ps listings, and the reader for the survivors.
//
// The kernel's list gives the start time to the microsecond. The ages of ps
// are whole seconds, too coarse to tell a helper of the harness from what the
// agent started within a second of it.
func readTable(sessionID string) (ProcessTable, error) {
	sampledMs := core.EpochMillis()
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return ProcessTable{}, fmt.Errorf("list processes: %w", err)
	}
	// Read after the list, so this scan's own ps is not in it, and a process
	// without a line here has exited since.
	lines := func(arguments []string) (map[uint32]string, error) {
		output, err := ps(arguments)
		if err != nil {
			return nil, err
		}
		byPid := map[uint32]string{}
		for _, line := range rustLines(output) {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			if pid, err := strconv.ParseUint(fields[0], 10, 32); err == nil {
				byPid[uint32(pid)] = line
			}
		}
		return byPid, nil
	}
	environmentLines, err := lines(environmentListing)
	if err != nil {
		return ProcessTable{}, err
	}
	commandLines, err := lines(commandListing)
	if err != nil {
		return ProcessTable{}, err
	}
	wanted := "MJ_SESSION_ID=" + sessionID
	me := uint32(os.Geteuid())
	var rows []ProcRow
	commands := map[uint32]string{}
	for index := range processes {
		process := &processes[index]
		pid, ppid := uint32(process.Proc.P_pid), uint32(process.Eproc.Ppid)
		line, running := commandLines[pid]
		if !running {
			continue
		}
		command := strings.Join(strings.Fields(line)[1:], " ")
		if ppid == uint32(os.Getpid()) && (command == ownPsCommand(commandListing) || command == ownPsCommand(environmentListing)) {
			continue
		}
		var environmentLine *string
		if line, ok := environmentLines[pid]; ok {
			environmentLine = &line
		}
		commands[pid] = command
		started := process.Proc.P_starttime
		rows = append(rows, ProcRow{
			Pid:    pid,
			Ppid:   ppid,
			Pgid:   uint32(process.Eproc.Pgid),
			AgeMs:  max(sampledMs-(started.Sec*1000+int64(started.Usec)/1000), 0),
			Zombie: process.Proc.P_stat == darwinZombie,
			Marker: classifyMarker(environmentLine, command, process.Eproc.Ucred.Uid == me, wanted),
		})
	}
	reader := newProcessReader(func(row *ProcRow) Described {
		command := commands[row.Pid]
		var exe *string
		exeAuthoritative := false
		if path, ok := darwinProcessExecutablePath(row.Pid); ok {
			exe = &path
			exeAuthoritative = true
		}
		identity, err := core.ProcessBirthIdentity(row.Pid)
		gone := false
		if err != nil {
			identity = ""
			// Gone only when the kernel confirms no such process;
			// any other failure (a permission refusal) keeps it
			// reported.
			gone = syscall.Kill(int(row.Pid), 0) == syscall.ESRCH
		}
		return Described{Command: command, Exe: exe, ExeAuthoritative: exeAuthoritative, Identity: identity, Gone: gone}
	})
	return ProcessTable{
		Rows:      rows,
		Reader:    reader,
		SampledMs: sampledMs,
		// Both ends of an age are cut to the millisecond.
		ResolutionMs: 1,
	}, nil
}
