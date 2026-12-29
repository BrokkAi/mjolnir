//go:build windows

// Port of mj-core/src/subprocess.rs: the Windows parts (process groups,
// kill-on-close job objects and detached spawning).

package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// windowsStillActive is STILL_ACTIVE, the exit code of a running process.
const windowsStillActive = 259

// ProcessIsAlive reports whether pid names a running process. A process this
// user may not query still exists.
func ProcessIsAlive(pid uint32) bool {
	if pid == 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == windowsStillActive
}

// prepareOwnedGroup gives command's child a process group of its own.
func prepareOwnedGroup(command *exec.Cmd) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

// killProcessGroup does nothing on Windows: the child's job object owns its
// descendants.
func killProcessGroup(int) {}

// terminateProcessGroup asks nothing on Windows: the only request a console
// program gets is a console event, and a captured child does not share this
// process's console.
func terminateProcessGroup(int, time.Duration) {}

// OwnedJob is a Windows job object that kills its processes when closed
// (Rust's OwnedJob).
type OwnedJob struct {
	handle uintptr
}

// childJob is the job an executor starts a child in.
type childJob = OwnedJob

func spawnOwnedChild(command *exec.Cmd) (*childJob, error) {
	return SpawnChildInJob(command)
}

// SpawnChildInJob starts a fresh exec.Command with file or null streams.
// The caller owns cancellation and calls command.Wait. Use
// SpawnChildWithOutput for writers that require a copying goroutine.
func SpawnChildInJob(command *exec.Cmd) (*OwnedJob, error) {
	stdin, inFile := command.Stdin.(*os.File)
	stdout, outFile := command.Stdout.(*os.File)
	stderr, errFile := command.Stderr.(*os.File)
	if (command.Stdin != nil && !inFile) || (command.Stdout != nil && !outFile) || (command.Stderr != nil && !errFile) {
		return nil, errors.New("job child requires file streams")
	}
	if command.Process != nil {
		return nil, errors.New("exec: already started")
	}
	if command.Cancel != nil {
		return nil, errors.New("use exec.Command and cancel the job through its owner")
	}
	if len(command.ExtraFiles) != 0 {
		return nil, syscall.EWINDOWS
	}
	var sys syscall.SysProcAttr
	if command.SysProcAttr != nil {
		sys = *command.SysProcAttr
		// A job start always returns a runnable child, as the old resume did.
		sys.CreationFlags &^= windows.CREATE_SUSPENDED
	}
	if sys.Token != 0 || sys.ParentProcess != 0 || sys.ProcessAttributes != nil || sys.ThreadAttributes != nil {
		return nil, errors.New("job children require the current parent and default security attributes")
	}
	// Assignment at creation prevents both a fast exit before assignment
	// and an orphan if the owner dies during startup (#2349).
	job, err := newKillOnCloseJob(nil)
	if err != nil {
		return nil, err
	}
	// Once CreateProcess returns, the child is in the worker's job, where
	// quiescence finds it; only the creation needs the spawn gate.
	var process *windows.ProcessInformation
	err = withWindowsSpawnGate(func() (err error) {
		process, err = createWindowsProcess(command, [3]*os.File{stdin, stdout, stderr}, sys, windows.Handle(job.handle))
		return err
	})
	if err != nil {
		job.close()
		return nil, ClassifyStartFailure(command, err)
	}
	defer func() { _ = windows.CloseHandle(process.Process) }()
	// Keep the original handle open so even an already-exited child's
	// PID cannot be reused while os.FindProcess acquires its handle.
	child, err := os.FindProcess(int(process.ProcessId))
	if err != nil {
		job.close()
		_, waitErr := windows.WaitForSingleObject(process.Process, windows.INFINITE)
		return nil, errors.Join(err, waitErr)
	}
	command.Process = child
	return job, nil
}

// SpawnChildWithOutput is SpawnChildInJob for captured output. The caller
// must use the returned wait function. Without Cmd.Start, Cmd.Wait reaps
// command.Process but knows nothing about our output pipes.
func SpawnChildWithOutput(command *exec.Cmd) (*OwnedJob, func() error, error) {
	return spawnWithOutputPipes(command)
}

// CaptureUntilOwnerExits is Capture for a command that must not outlive this
// process, however this process ends. The job that spawnOwnedChild gives every
// command does that here. Windows closes it when this process ends.
//
// Once stdout or stderr passes maxBytes, the job is closed and the call fails.
func CaptureUntilOwnerExits(ctx context.Context, command *exec.Cmd, maxBytes int) (ProcessOutput, error) {
	// An ended ctx starts nothing, as in CaptureWithInput.
	if err := ctx.Err(); err != nil {
		return ProcessOutput{}, err
	}
	// A descendant can hold the output pipes for as long as it runs. Closing
	// the job then ends it.
	command.WaitDelay = ioDrainTimeout
	return captureLimited(ctx, command, maxBytes)
}

func newKillOnCloseJob(name *uint16) (*OwnedJob, error) {
	handle, err := windows.CreateJobObject(nil, name)
	if err != nil {
		return nil, fmt.Errorf("create job: %w", err)
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(handle, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = windows.CloseHandle(handle)
		return nil, fmt.Errorf("configure job: %w", err)
	}
	return &OwnedJob{handle: uintptr(handle)}, nil
}

// OwnedJobAssignCurrentProcessNamed puts this process in a new, named,
// kill-on-close job.
func OwnedJobAssignCurrentProcessNamed(name string) (*OwnedJob, error) {
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	job, err := newKillOnCloseJob(wide)
	if err != nil {
		return nil, err
	}
	current, err := windows.GetCurrentProcess()
	if err != nil {
		job.close()
		return nil, fmt.Errorf("assign worker job: %w", err)
	}
	if err := windows.AssignProcessToJobObject(windows.Handle(job.handle), current); err != nil {
		job.close()
		return nil, fmt.Errorf("assign worker job: %w", err)
	}
	return job, nil
}

// close is the job's Drop.
func (j *OwnedJob) close() {
	if j == nil || j.handle == 0 {
		return
	}
	_ = windows.CloseHandle(windows.Handle(j.handle))
	j.handle = 0
}

// Close releases the job handle, which kills what is still in it.
func (j *OwnedJob) Close() { j.close() }

// jobProcessIDList is JOBOBJECT_BASIC_PROCESS_ID_LIST, whose list follows the
// header.
type jobProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIdsInList  uint32
	ProcessIdList             [1]uintptr
}

// jobAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

const (
	jobObjectQuery     = 0x0004
	jobObjectTerminate = 0x0008
	processSynchronize = windows.SYNCHRONIZE
)

var (
	kernel32Jobs       = windows.NewLazySystemDLL("kernel32.dll")
	procIsProcessInJob = kernel32Jobs.NewProc("IsProcessInJob")
	procOpenJobObjectW = kernel32Jobs.NewProc("OpenJobObjectW")
)

// captureProcesses adds an owned handle of every process in the job that is
// not in processes yet, so their exit can be waited for after the job is
// gone. Handles it did not keep are closed.
// WorkerProcessIDs returns the raw process ID snapshot of a job.
func (j *OwnedJob) WorkerProcessIDs() ([]uint32, error) {
	offset := unsafe.Offsetof(jobProcessIDList{}.ProcessIdList)
	words := make([]uintptr, 16)
	for {
		bytes := uint32(len(words) * int(unsafe.Sizeof(uintptr(0))))
		err := windows.QueryInformationJobObject(windows.Handle(j.handle), windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&words[0])), bytes, nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			words = make([]uintptr, len(words)*2)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("query job process list: %w", err)
		}
		list := (*jobProcessIDList)(unsafe.Pointer(&words[0]))
		if list.NumberOfProcessIdsInList < list.NumberOfAssignedProcesses {
			words = make([]uintptr, len(words)*2)
			continue
		}
		count := int(list.NumberOfProcessIdsInList)
		if count > (int(bytes)-int(offset))/int(unsafe.Sizeof(uintptr(0))) {
			return nil, errors.New("invalid job process list length")
		}
		raw := unsafe.Slice((*uintptr)(unsafe.Add(unsafe.Pointer(&words[0]), offset)), count)
		ids := make([]uint32, 0, count)
		for _, value := range raw {
			if uint64(value) > uint64(^uint32(0)) {
				return nil, fmt.Errorf("job process id %d does not fit 32 bits", value)
			}
			ids = append(ids, uint32(value))
		}
		return ids, nil
	}
}

// captureProcesses holds identities of the members still in the given snapshot.
func (j *OwnedJob) captureProcesses(processes map[uint32]windows.Handle) error {
	ids, err := j.WorkerProcessIDs()
	if err != nil {
		return err
	}
	return j.captureProcessIDs(ids, processes)
}

func (j *OwnedJob) captureProcessIDs(ids []uint32, processes map[uint32]windows.Handle) error {
	var firstError error
	for _, pid := range ids {
		if _, held := processes[pid]; held {
			continue
		}
		handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|processSynchronize, false, pid)
		if err != nil {
			if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
				continue
			}
			if firstError == nil {
				firstError = fmt.Errorf("open job process %d: %w", pid, err)
			}
			continue
		}
		var inJob int32
		result, _, callError := procIsProcessInJob.Call(uintptr(handle), j.handle, uintptr(unsafe.Pointer(&inJob)))
		if result == 0 {
			_ = windows.CloseHandle(handle)
			if firstError == nil {
				firstError = fmt.Errorf("check job membership for process %d: %w", pid, callError)
			}
			continue
		}
		if inJob != 0 {
			processes[pid] = handle
		} else {
			_ = windows.CloseHandle(handle)
		}
	}
	return firstError
}

func (j *OwnedJob) accounting() (jobAccounting, error) {
	var info jobAccounting
	if err := windows.QueryInformationJobObject(windows.Handle(j.handle), windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return jobAccounting{}, fmt.Errorf("query job: %w", err)
	}
	return info, nil
}

// CPUTime includes the worker and all its descendants, even those that
// exited between samples. The kernel reports cumulative 100 ns intervals.
func (j *OwnedJob) CPUTime() (time.Duration, error) {
	info, err := j.accounting()
	if err != nil {
		return 0, err
	}
	return time.Duration(info.TotalUserTime+info.TotalKernelTime) * 100, nil
}

// Terminate terminates every process in the job without waiting for them to
// exit, for an owner that waits on the process it started.
func (j *OwnedJob) Terminate(exitCode uint32) error {
	if err := windows.TerminateJobObject(windows.Handle(j.handle), exitCode); err != nil {
		return fmt.Errorf("terminate job: %w", err)
	}
	return nil
}

// TerminateAndWait terminates every process in the job and waits, up to
// timeout, for the job to empty and for each process that was ever seen in it
// to exit.
func (j *OwnedJob) TerminateAndWait(exitCode uint32, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	processes := map[uint32]windows.Handle{}
	defer func() {
		for _, handle := range processes {
			_ = windows.CloseHandle(handle)
		}
	}()
	captureError := j.captureProcesses(processes)
	if err := windows.TerminateJobObject(windows.Handle(j.handle), exitCode); err != nil {
		return fmt.Errorf("terminate job: %w", err)
	}
	var teardownError error
	for {
		if err := j.captureProcesses(processes); err != nil && captureError == nil {
			captureError = err
		}
		info, err := j.accounting()
		if err != nil {
			teardownError = err
			break
		}
		if info.ActiveProcesses == 0 {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			teardownError = fmt.Errorf("job still has %d active processes", info.ActiveProcesses)
			break
		}
		time.Sleep(min(remaining, 25*time.Millisecond))
	}
	for pid, handle := range processes {
		millis := uint32(min(max(time.Until(deadline), 0).Milliseconds(), int64(^uint32(0)-1)))
		event, err := windows.WaitForSingleObject(handle, millis)
		switch {
		case err != nil:
			if teardownError == nil {
				teardownError = fmt.Errorf("wait for job process %d: %w", pid, err)
			}
		case event == windows.WAIT_OBJECT_0:
		case event == uint32(windows.WAIT_TIMEOUT):
			if teardownError == nil {
				teardownError = fmt.Errorf("job process %d did not exit before teardown deadline", pid)
			}
		default:
			if teardownError == nil {
				teardownError = fmt.Errorf("wait for job process %d: unexpected wait result %d", pid, event)
			}
		}
	}
	if captureError != nil {
		return captureError
	}
	return teardownError
}

// WorkerJobName is the name of the job a worker with this pid and process
// birth puts itself in.
func WorkerJobName(pid uint32, processBirth string) string {
	return workerObjectName("mj-worker", pid, processBirth)
}

// WorkerStopEventName is the name of the event a worker with this pid and
// process birth waits on for a graceful stop, which Windows has in place of
// SIGTERM. Like the job's name it carries the birth, so a stop never signals
// a later process that reuses the pid.
func WorkerStopEventName(pid uint32, processBirth string) string {
	return workerObjectName("mj-worker-stop", pid, processBirth)
}

// workerObjectName is the session-local name of a kernel object that belongs
// to the worker with this pid and process birth.
func workerObjectName(prefix string, pid uint32, processBirth string) string {
	sanitized := strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return r
		}
		return '-'
	}, processBirth)
	return fmt.Sprintf(`Local\%s-%d-%s`, prefix, pid, sanitized)
}

// CreateNamedEvent creates the unsignaled manual-reset event called name,
// with the default security of this process's token and a handle that
// children do not inherit. A name another process already holds is an
// error, because the name must identify this process alone.
func CreateNamedEvent(name string) (windows.Handle, error) {
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateEvent(nil, 1, 0, wide)
	if err != nil {
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
		return 0, fmt.Errorf("create event %s: %w", name, err)
	}
	return handle, nil
}

// SignalNamedEvent sets the event called name; false when no such event
// exists.
func SignalNamedEvent(name string) (bool, error) {
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	handle, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, wide)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return false, nil
		}
		return false, fmt.Errorf("open event %s: %w", name, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	if err := windows.SetEvent(handle); err != nil {
		return false, fmt.Errorf("set event %s: %w", name, err)
	}
	return true, nil
}

// TerminateAndWaitNamedJob terminates the job called name and waits for it;
// false when no such job exists.
func TerminateAndWaitNamedJob(name string, timeout time.Duration) (bool, error) {
	job, found, err := OpenNamedJob(name)
	if err != nil || !found {
		return false, err
	}
	defer job.close()
	if err := job.TerminateAndWait(1, timeout); err != nil {
		return false, err
	}
	return true, nil
}

// OpenNamedJob opens the job called name to terminate and wait for it; false
// when no such job exists. While the handle is open the job outlives its
// other handles, so KILL_ON_JOB_CLOSE cannot start an unawaited teardown.
func OpenNamedJob(name string) (*OwnedJob, bool, error) {
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, false, err
	}
	handle, _, callError := procOpenJobObjectW.Call(uintptr(jobObjectTerminate|jobObjectQuery), 0, uintptr(unsafe.Pointer(wide)))
	if handle == 0 {
		if errors.Is(callError, windows.ERROR_FILE_NOT_FOUND) {
			return nil, false, nil
		}
		return nil, false, callError
	}
	return &OwnedJob{handle: handle}, true, nil
}

// ProcessBirthIdentity is the birth identity of process pid: its creation
// time.
func ProcessBirthIdentity(pid uint32) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	creation, err := processCreationTime(handle)
	if err != nil {
		return "", fmt.Errorf("get process times: %w", err)
	}
	return fmt.Sprintf("win:%d", creation), nil
}

func processCreationTime(handle windows.Handle) (uint64, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime), nil
}

// parseWindowsBirthFiletime is the creation time a Windows birth identity
// holds.
func parseWindowsBirthFiletime(birth string) (uint64, bool) {
	text, ok := strings.CutPrefix(birth, "win:")
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 64)
	return value, err == nil
}

// WaitForProcessExitByBirth waits, up to timeout, for the process pid whose
// birth identity is processBirth to exit, and reports whether it did. A
// process that is gone, or whose pid another process now holds, has exited.
// A timeout is not an error: it returns false.
func WaitForProcessExitByBirth(pid uint32, processBirth string, timeout time.Duration) (bool, error) {
	expected, ok := parseWindowsBirthFiletime(processBirth)
	if !ok {
		return false, errors.New("invalid Windows process birth identity")
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|processSynchronize, false, pid)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_FOUND) {
			return true, nil
		}
		return false, fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	birth, err := processCreationTime(handle)
	if err != nil {
		return false, fmt.Errorf("get process creation time: %w", err)
	}
	if birth != expected {
		return true, nil
	}
	millis := uint32(min(max(timeout, 0).Milliseconds(), int64(^uint32(0)-1)))
	event, err := windows.WaitForSingleObject(handle, millis)
	switch {
	case err != nil:
		return false, fmt.Errorf("wait for process exit: %w", err)
	case event == windows.WAIT_OBJECT_0:
		return true, nil
	case event == uint32(windows.WAIT_TIMEOUT):
		return false, nil
	default:
		return false, fmt.Errorf("wait for process %d: unexpected wait result %d", pid, event)
	}
}

// SpawnDetachedWorkerWindows starts command detached from this process, its
// job and its console, with stdin on NUL and stdout and stderr appended to
// logPath.
//
// The child inherits only NUL and the log. Inheriting a launcher pipe
// held by an SSH server could keep the session open for the worker's life.
//
// The child leaves the job this process runs in (CREATE_BREAKAWAY_FROM_JOB),
// so that an SSH server ending its session's job does not end the worker.
// When that job does not allow it, the launch fails, because a worker that
// ends with the session is a failure the caller must see. A caller whose own
// daemon shares this job passes acceptEnclosingJob: the worker then starts
// inside the job and ends with it, as the daemon does, and stayedInJob says
// so. Only the innermost job is read: it decides whether the flag is allowed.
func SpawnDetachedWorkerWindows(command *exec.Cmd, logPath string, acceptEnclosingJob bool) (pid uint32, stayedInJob bool, err error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, false, err
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, false, err
	}
	defer log.Close()
	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP)
	if acceptEnclosingJob {
		breakaway, stays, err := enclosingJobBreakaway()
		if err != nil {
			return 0, false, err
		}
		if breakaway {
			flags |= windows.CREATE_BREAKAWAY_FROM_JOB
		}
		stayedInJob = stays
	} else {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	process, err := createWindowsProcess(command, [3]*os.File{nil, log, log}, syscall.SysProcAttr{CreationFlags: flags}, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return 0, false, fmt.Errorf("enclosing Windows Job Object does not allow CREATE_BREAKAWAY_FROM_JOB: %w", err)
		}
		return 0, false, fmt.Errorf("spawn detached worker: %w", err)
	}
	_ = windows.CloseHandle(process.Process)
	return process.ProcessId, stayedInJob, nil
}

// enclosingJobBreakaway reads how a child of this process can leave the job
// this process runs in. breakaway is whether CREATE_BREAKAWAY_FROM_JOB is
// allowed (always true outside a job, where it does nothing); stays is
// whether the child cannot leave and so ends with the job. A job that only
// allows silent breakaway needs no flag, and the flag is refused there.
func enclosingJobBreakaway() (breakaway, stays bool, err error) {
	var inJob int32
	result, _, callError := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&inJob)))
	if result == 0 {
		return false, false, fmt.Errorf("check whether this process runs in a job: %w", callError)
	}
	if inJob == 0 {
		return true, false, nil
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	// A null job handle names the job of the calling process.
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil); err != nil {
		return false, false, fmt.Errorf("query the job this process runs in: %w", err)
	}
	flags := limits.BasicLimitInformation.LimitFlags
	allowed := flags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0
	silent := flags&windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK != 0
	return allowed, !allowed && !silent, nil
}

// WindowsApplication resolves the image separately from argv[0]. As in
// os/exec, a relative Path is relative to Dir and never searched on PATH.
func WindowsApplication(command *exec.Cmd) (string, error) {
	if command.Err != nil {
		return "", command.Err
	}
	path := command.Path
	if path == "" {
		return "", errors.New("exec: no command")
	}
	if path == "." || path == ".." {
		return "", &exec.Error{Name: path, Err: exec.ErrNotFound}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return "", syscall.EINVAL
	}
	if !filepath.IsAbs(path) {
		if command.Dir != "" {
			dir, err := filepath.Abs(command.Dir)
			if err != nil {
				return "", err
			}
			volume := filepath.VolumeName(path)
			switch {
			case os.IsPathSeparator(path[0]):
				path = filepath.VolumeName(dir) + path
			case volume == "" || strings.EqualFold(volume, filepath.VolumeName(dir)):
				path = filepath.Join(dir, path[len(volume):])
			}
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		path = absolute
	}
	for _, ext := range executableExtensions(pathext()) {
		if strings.EqualFold(filepath.Ext(path), ext) {
			return path, nil
		}
	}
	return exec.LookPath(path)
}

// windowsEnvironmentBlock encodes the case-insensitive, last-value-wins
// environment from Cmd.Environ, including SYSTEMROOT. Environ silently
// drops entries containing NUL, which Start would reject.
func windowsEnvironmentBlock(command *exec.Cmd) ([]uint16, error) {
	for _, entry := range command.Env {
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, errors.New("exec: environment variable contains NUL")
		}
	}
	env := command.Environ()
	key := func(entry string) string {
		// A drive's current directory has a name like "=C:".
		start := min(1, len(entry))
		name, _, _ := strings.Cut(entry[start:], "=")
		return strings.ToUpper(entry[:start+len(name)])
	}
	slices.SortFunc(env, func(a, b string) int {
		return strings.Compare(key(a), key(b))
	})
	var block []uint16
	for _, entry := range env {
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	if len(block) == 1 {
		block = append(block, 0)
	}
	return block, nil
}

// duplicateStandardHandle pins file through duplication, without changing
// its inheritance bit or detaching it from the runtime poller.
func duplicateStandardHandle(file *os.File, input bool) (windows.Handle, error) {
	if file == nil {
		mode := os.O_WRONLY
		if input {
			mode = os.O_RDONLY
		}
		nul, err := os.OpenFile(os.DevNull, mode, 0)
		if err != nil {
			return 0, err
		}
		defer nul.Close() //nolint:errcheck // NUL has no data to flush
		file = nul
	}
	conn, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var duplicate windows.Handle
	var dupErr error
	if err := conn.Control(func(fd uintptr) {
		if fd != 0 {
			current := windows.CurrentProcess()
			dupErr = windows.DuplicateHandle(current, windows.Handle(fd), current, &duplicate, 0, true, windows.DUPLICATE_SAME_ACCESS)
		}
	}); err != nil {
		return 0, err
	}
	return duplicate, dupErr
}

// createWindowsProcess owns the temporary inheritable handles and the
// initial thread handle. The caller owns the returned process handle.
func createWindowsProcess(command *exec.Cmd, files [3]*os.File, sys syscall.SysProcAttr, job windows.Handle) (*windows.ProcessInformation, error) {
	path, err := WindowsApplication(command)
	if err != nil {
		return nil, err
	}
	application, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	line := sys.CmdLine
	if line == "" {
		args := slices.Clone(command.Args)
		if len(args) == 0 {
			args = []string{command.Path}
		}
		for i, arg := range args {
			args[i] = syscall.EscapeArg(arg)
		}
		line = strings.Join(args, " ")
	}
	commandLine, err := windows.UTF16PtrFromString(line)
	if err != nil {
		return nil, err
	}
	var directory *uint16
	if command.Dir != "" {
		if directory, err = windows.UTF16PtrFromString(command.Dir); err != nil {
			return nil, err
		}
	}
	environment, err := windowsEnvironmentBlock(command)
	if err != nil {
		return nil, err
	}

	attributes, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return nil, fmt.Errorf("initialize process attribute list: %w", err)
	}
	defer attributes.Delete()
	if job != 0 {
		// WinBase.h: ProcThreadAttributeValue(JobList = 13, FALSE, TRUE, FALSE).
		const procThreadAttributeJobList = 0x0002000d
		if err := attributes.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
			return nil, fmt.Errorf("set child job list: %w", err)
		}
	}

	var startup windows.StartupInfoEx
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.Flags = windows.STARTF_USESTDHANDLES
	if sys.HideWindow {
		startup.Flags |= windows.STARTF_USESHOWWINDOW
		startup.ShowWindow = windows.SW_HIDE
	}
	var handles []windows.Handle
	if !sys.NoInheritHandles {
		// Never change inheritance on a caller's files. Only the duplicates
		// explicitly listed below and requested extra handles may escape.
		var std [3]windows.Handle
		for i, file := range files {
			if i == 2 && file != nil && file == files[1] {
				std[i] = std[1]
				continue
			}
			std[i], err = duplicateStandardHandle(file, i == 0)
			if err != nil {
				return nil, fmt.Errorf("duplicate standard handle %d: %w", i, err)
			}
			if std[i] != 0 {
				defer func() { _ = windows.CloseHandle(std[i]) }()
				handles = append(handles, std[i])
			}
		}
		startup.StdInput, startup.StdOutput, startup.StdErr = std[0], std[1], std[2]
		for _, handle := range sys.AdditionalInheritedHandles {
			if h := windows.Handle(handle); h != 0 && !slices.Contains(handles, h) {
				handles = append(handles, h)
			}
		}
	}
	if len(handles) != 0 {
		if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]),
			uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
			return nil, fmt.Errorf("set inherited handles: %w", err)
		}
	}
	startup.ProcThreadAttributeList = attributes.List()
	flags := sys.CreationFlags | windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT
	var process windows.ProcessInformation
	if err := windows.CreateProcess(application, commandLine, nil, nil, len(handles) != 0, flags, &environment[0],
		directory, &startup.StartupInfo, &process); err != nil {
		return nil, &os.PathError{Op: "fork/exec", Path: path, Err: err}
	}
	_ = windows.CloseHandle(process.Thread)
	return &process, nil
}

// isBrokenPipe is whether a write failed because the reader is gone.
func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA)
}

// SignalProcessGroup sends signal to the process group led by pid. Windows
// has no process-group signals.
func SignalProcessGroup(pid int, signal syscall.Signal) error {
	return fmt.Errorf("signalling process group %d is only supported on Unix", pid)
}

func groupSignalErrorIsIgnorable(error) bool { return false }

func spawnDetachedPlatform(command *exec.Cmd) (uint32, error) {
	disinheritStandardHandles()
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	// A hidden console and a process group of its own, as setsid gives a
	// Unix child its own session: Ctrl-C in the launcher's terminal and
	// closing it do not reach the child, and the console programs it runs
	// open no window.
	command.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP
	if err := SpawnChild(command); err != nil {
		return 0, fmt.Errorf("spawn detached child process: %w", err)
	}
	pid := uint32(command.Process.Pid)
	// Windows has no zombie state: releasing the handle leaves the process
	// running.
	_ = command.Process.Release()
	return pid, nil
}

// disinheritStandardHandles keeps this process's standard handles out of
// every child that is not handed them explicitly. A detached child that
// kept the launcher's stdout pipe would hold it open for its whole life, so
// a script reading `mj daemon restart` output would wait for the daemon to
// exit. Children given these handles still get them, as duplicates.
func disinheritStandardHandles() {
	for _, id := range []uint32{windows.STD_INPUT_HANDLE, windows.STD_OUTPUT_HANDLE, windows.STD_ERROR_HANDLE} {
		handle, err := windows.GetStdHandle(id)
		if err == nil && handle != 0 && handle != windows.InvalidHandle {
			_ = windows.SetHandleInformation(handle, windows.HANDLE_FLAG_INHERIT, 0)
		}
	}
}

func inheritedDescriptorLimit() int { return 3 }

func markInheritedDescriptorsCloexec(int) {}

func markRangeCloexec() bool { return false }

func markListedDescriptorsCloexec() bool { return false }

// raiseOpenFileLimitImpl: Windows has no descriptor limit to raise.
func raiseOpenFileLimitImpl() error { return nil }

func openFileLimitTarget(hard uint64) (uint64, error) { return hard, nil }

// ForegroundGroup is the login terminal's foreground hand-off, which
// Windows does not have.
type ForegroundGroup struct{}

func foregroundGroupPrepare(*exec.Cmd) (*ForegroundGroup, error) { return nil, nil }

// Close restores nothing.
func (g *ForegroundGroup) Close() {}

// subprocessAnonymousFile is tempfile::tempfile(): a file in the temporary
// directory that Windows deletes when its last handle closes, so nothing is
// left behind.
func subprocessAnonymousFile() (*os.File, error) {
	for {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, err
		}
		path := filepath.Join(os.TempDir(), ".tmp"+hex.EncodeToString(random[:]))
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return nil, err
		}
		handle, err := windows.CreateFile(name,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.CREATE_NEW,
			windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
		if errors.Is(err, windows.ERROR_FILE_EXISTS) {
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		return os.NewFile(uintptr(handle), path), nil
	}
}

// OpenWorkerJob opens the job belonging to the exact worker birth identity.
// A missing job means its last handle closed and kill-on-close took effect.
func OpenWorkerJob(identity WorkerIdentity) (*OwnedJob, bool, error) {
	name := WorkerJobName(identity.Pid, fmt.Sprintf("win:%d", identity.Start))
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, false, err
	}
	handle, _, callError := procOpenJobObjectW.Call(uintptr(jobObjectQuery), 0, uintptr(unsafe.Pointer(wide)))
	if handle == 0 {
		if errors.Is(callError, windows.ERROR_FILE_NOT_FOUND) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("open worker job: %w", callError)
	}
	return &OwnedJob{handle: handle}, true, nil
}

// WorkerMembers resolves the still-live members of a raw process snapshot.
func (j *OwnedJob) WorkerMembers(ids []uint32) ([]WorkerIdentity, error) {
	processes := make(map[uint32]windows.Handle)
	defer func() {
		for _, handle := range processes {
			_ = windows.CloseHandle(handle)
		}
	}()
	if err := j.captureProcessIDs(ids, processes); err != nil {
		return nil, err
	}
	members := make([]WorkerIdentity, 0, len(processes))
	for pid, handle := range processes {
		wait, err := windows.WaitForSingleObject(handle, 0)
		if err != nil {
			return nil, fmt.Errorf("check job process %d: %w", pid, err)
		}
		if wait == windows.WAIT_OBJECT_0 {
			continue
		}
		if wait != uint32(windows.WAIT_TIMEOUT) {
			return nil, fmt.Errorf("unexpected job process wait result %d", wait)
		}
		start, err := processCreationTime(handle)
		if err != nil {
			return nil, fmt.Errorf("identify job process %d: %w", pid, err)
		}
		members = append(members, WorkerIdentity{Pid: pid, Start: start})
	}
	return members, nil
}

// TerminateWorkerMember pins the process, checks its birth and job membership,
// and terminates the handle rather than a potentially reused process ID.
func (j *OwnedJob) TerminateWorkerMember(identity WorkerIdentity) error {
	return j.withWorkerMember(identity, windows.PROCESS_TERMINATE, func(handle windows.Handle) error {
		if err := windows.TerminateProcess(handle, 1); err != nil {
			return fmt.Errorf("terminate job process %d: %w", identity.Pid, err)
		}
		return nil
	})
}

// WorkerMemberImage returns the executable only for a live member of this
// job with the requested birth identity.
func (j *OwnedJob) WorkerMemberImage(identity WorkerIdentity) (image string, found bool, err error) {
	err = j.withWorkerMember(identity, 0, func(handle windows.Handle) error {
		// The longest path Windows supports, in UTF-16 units.
		buffer := make([]uint16, 32_768)
		size := uint32(len(buffer))
		if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
			return fmt.Errorf("read the executable of process %d: %w", identity.Pid, err)
		}
		image = windows.UTF16ToString(buffer[:size])
		found = true
		return nil
	})
	return image, found, err
}

// Keep the same handle from the identity checks through the operation so
// PID reuse cannot redirect it to another process.
func (j *OwnedJob) withWorkerMember(identity WorkerIdentity, access uint32, use func(windows.Handle) error) error {
	handle, err := windows.OpenProcess(access|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, identity.Pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open job process %d: %w", identity.Pid, err)
	}
	defer windows.CloseHandle(handle)
	start, err := processCreationTime(handle)
	if err != nil {
		return fmt.Errorf("identify job process %d: %w", identity.Pid, err)
	}
	if start != identity.Start {
		return nil
	}
	var inJob int32
	result, _, callError := procIsProcessInJob.Call(uintptr(handle), j.handle, uintptr(unsafe.Pointer(&inJob)))
	if result == 0 {
		return fmt.Errorf("check job membership for process %d: %w", identity.Pid, callError)
	}
	if inJob == 0 {
		return nil
	}
	wait, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return fmt.Errorf("check job process %d: %w", identity.Pid, err)
	}
	if wait == windows.WAIT_OBJECT_0 {
		return nil
	}
	if wait != uint32(windows.WAIT_TIMEOUT) {
		return fmt.Errorf("unexpected job process wait result %d", wait)
	}
	if err := use(handle); err != nil {
		// The process may have exited after the wait.
		wait, waitErr := windows.WaitForSingleObject(handle, 0)
		if waitErr == nil && wait == windows.WAIT_OBJECT_0 {
			return nil
		}
		return err
	}
	return nil
}

// SupervisedPipeChildSpawnUntilOwnerExits uses the same kill-on-close job
// as every supervised child on Windows.
func SupervisedPipeChildSpawnUntilOwnerExits(command *exec.Cmd) (*SupervisedPipeChild, error) {
	return SupervisedPipeChildSpawn(command)
}
