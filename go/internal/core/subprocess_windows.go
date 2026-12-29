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
	"runtime"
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

// spawnOwnedChild starts command inside a kill-on-close job. The child is
// assigned to the job before it runs: Windows refuses to assign a process
// that has already exited, so a quick command started first and assigned
// after could finish its work and still be reported as failed.
func spawnOwnedChild(command *exec.Cmd) (*childJob, error) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := SpawnChild(command); err != nil {
		return nil, err
	}
	job, err := resumeInJob(command.Process)
	if err != nil {
		killAndReap(command)
		return nil, err
	}
	return job, nil
}

// CaptureUntilOwnerExits is Capture for a command that must not outlive this
// process, however this process ends. The job that spawnOwnedChild gives every
// command does that here: Windows closes it when this process ends. A process
// that is killed after it created the command and before it assigned the job
// leaves the command behind, suspended, with none of its code run (#2349).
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

// killAndReap kills a started command and waits for it.
func killAndReap(command *exec.Cmd) {
	_ = command.Process.Kill()
	_ = command.Wait()
}

// OwnedJobAttachChild puts process in a new kill-on-close job.
func OwnedJobAttachChild(process *os.Process) (*OwnedJob, error) {
	handle, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create child job: %w", err)
	}
	job := &OwnedJob{handle: uintptr(handle)}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(handle, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		job.close()
		return nil, fmt.Errorf("configure child job: %w", err)
	}
	child, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(process.Pid))
	if err != nil {
		job.close()
		return nil, fmt.Errorf("missing child process handle: %w", err)
	}
	defer windows.CloseHandle(child)
	if err := windows.AssignProcessToJobObject(handle, child); err != nil {
		job.close()
		return nil, fmt.Errorf("assign child job: %w", err)
	}
	return job, nil
}

// OwnedJobAssignCurrentProcessNamed puts this process in a new, named,
// kill-on-close job.
func OwnedJobAssignCurrentProcessNamed(name string) (*OwnedJob, error) {
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateJobObject(nil, wide)
	if err != nil {
		return nil, fmt.Errorf("create worker job: %w", err)
	}
	job := &OwnedJob{handle: uintptr(handle)}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(handle, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		job.close()
		return nil, fmt.Errorf("configure worker job: %w", err)
	}
	current, err := windows.GetCurrentProcess()
	if err != nil {
		job.close()
		return nil, fmt.Errorf("assign worker job: %w", err)
	}
	if err := windows.AssignProcessToJobObject(handle, current); err != nil {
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
	jobObjectBasicAccountingInformation = 1
	jobObjectQuery                      = 0x0004
	jobObjectTerminate                  = 0x0008
	processSynchronize                  = windows.SYNCHRONIZE
)

var (
	kernel32Jobs       = windows.NewLazySystemDLL("kernel32.dll")
	procIsProcessInJob = kernel32Jobs.NewProc("IsProcessInJob")
	procOpenJobObjectW = kernel32Jobs.NewProc("OpenJobObjectW")

	procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")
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
		var info jobAccounting
		if err := windows.QueryInformationJobObject(windows.Handle(j.handle), jobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			teardownError = fmt.Errorf("query job: %w", err)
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

// SpawnChildInJob starts command suspended, assigns it to a kill-on-close
// job, then resumes its initial thread, so no descendant escapes the job.
func SpawnChildInJob(command *exec.Cmd) (*OwnedJob, error) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := SpawnChild(command); err != nil {
		return nil, fmt.Errorf("spawn suspended child: %w", err)
	}
	job, err := resumeInJob(command.Process)
	if err != nil {
		_ = command.Process.Kill()
		return nil, err
	}
	return job, nil
}

// resumeInJob assigns a process started suspended to a new job, then lets it
// run. NtResumeProcess resumes it through its handle: finding its thread with
// a Toolhelp snapshot walks every thread on the machine, which cost 45 ms for
// each child on a desktop PC.
func resumeInJob(process *os.Process) (*OwnedJob, error) {
	job, err := OwnedJobAttachChild(process)
	if err != nil {
		return nil, err
	}
	child, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, uint32(process.Pid))
	if err != nil {
		job.close()
		return nil, fmt.Errorf("open suspended child: %w", err)
	}
	defer windows.CloseHandle(child)
	if status, _, _ := procNtResumeProcess.Call(uintptr(child)); status != 0 {
		job.close()
		return nil, fmt.Errorf("resume child: %w", windows.NTStatus(status))
	}
	return job, nil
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
// The child inherits exactly those two handles
// (PROC_THREAD_ATTRIBUTE_HANDLE_LIST) and nothing else this process holds. A
// launcher run by an SSH server holds inheritable duplicates of the session's
// pipes, and a child that inherited one would keep the SSH session open for as
// long as it lives. exec.Cmd cannot express a handle list, so the process is
// created here; only the program, arguments, working directory and environment
// of command are used.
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
	logHandle := windows.Handle(log.Fd())
	if err := windows.SetHandleInformation(logHandle, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return 0, false, fmt.Errorf("make the worker log inheritable: %w", err)
	}
	nulName, err := windows.UTF16PtrFromString("NUL")
	if err != nil {
		return 0, false, err
	}
	inheritable := windows.SecurityAttributes{InheritHandle: 1}
	inheritable.Length = uint32(unsafe.Sizeof(inheritable))
	nul, err := windows.CreateFile(nulName, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		&inheritable, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, false, fmt.Errorf("open NUL for the worker: %w", err)
	}
	defer windows.CloseHandle(nul)

	commandLine, err := windowsCommandLine(command)
	if err != nil {
		return 0, false, err
	}
	environment := windowsEnvironmentBlock(command)
	var directory *uint16
	if command.Dir != "" {
		if directory, err = windows.UTF16PtrFromString(command.Dir); err != nil {
			return 0, false, err
		}
	}

	handles := [2]windows.Handle{nul, logHandle}
	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return 0, false, fmt.Errorf("initialize the process attribute list: %w", err)
	}
	defer attributes.Delete()
	if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]),
		unsafe.Sizeof(handles)); err != nil {
		return 0, false, fmt.Errorf("list the handles the worker inherits: %w", err)
	}
	var startup windows.StartupInfoEx
	startup.StartupInfo.Cb = uint32(unsafe.Sizeof(startup))
	startup.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	startup.StartupInfo.StdInput = handles[0]
	startup.StartupInfo.StdOutput = handles[1]
	startup.StartupInfo.StdErr = handles[1]
	startup.ProcThreadAttributeList = attributes.List()
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP)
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
	var environmentPointer *uint16
	if environment != nil {
		flags |= windows.CREATE_UNICODE_ENVIRONMENT
		environmentPointer = &environment[0]
	}
	var process windows.ProcessInformation
	err = windows.CreateProcess(nil, &commandLine[0], nil, nil, true, flags, environmentPointer, directory,
		&startup.StartupInfo, &process)
	runtime.KeepAlive(handles)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return 0, false, fmt.Errorf("enclosing Windows Job Object does not allow CREATE_BREAKAWAY_FROM_JOB: %w", err)
		}
		return 0, false, fmt.Errorf("spawn detached worker: %w", err)
	}
	_ = windows.CloseHandle(process.Process)
	_ = windows.CloseHandle(process.Thread)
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

// windowsCommandLine is the program and arguments of command as one
// NUL-terminated command line, quoted so CommandLineToArgvW (and the MSVC
// runtime) read the arguments back.
func windowsCommandLine(command *exec.Cmd) ([]uint16, error) {
	program := command.Path
	if program == "" && len(command.Args) > 0 {
		program = command.Args[0]
	}
	arguments := []string{program}
	if len(command.Args) > 1 {
		arguments = append(arguments, command.Args[1:]...)
	}
	var line []uint16
	for index, argument := range arguments {
		units := utf16.Encode([]rune(argument))
		if slices.Contains(units, 0) {
			return nil, fmt.Errorf("a command line argument contains a NUL: %q", argument)
		}
		if index > 0 {
			line = append(line, ' ')
		}
		plain := len(units) > 0 && !slices.ContainsFunc(units, func(unit uint16) bool {
			return unit == 0x20 || unit == 0x09 || unit == 0x0A || unit == 0x0B || unit == 0x22
		})
		if plain {
			line = append(line, units...)
			continue
		}
		line = append(line, '"')
		backslashes := 0
		for _, unit := range units {
			if unit == '\\' {
				backslashes++
				continue
			}
			if unit == '"' {
				// Backslashes before a quote are doubled, and the quote escaped.
				line = appendRepeated(line, '\\', backslashes*2+1)
			} else {
				line = appendRepeated(line, '\\', backslashes)
			}
			backslashes = 0
			line = append(line, unit)
		}
		// Backslashes before the closing quote are doubled.
		line = appendRepeated(line, '\\', backslashes*2)
		line = append(line, '"')
	}
	return append(line, 0), nil
}

func appendRepeated(line []uint16, unit uint16, count int) []uint16 {
	for i := 0; i < count; i++ {
		line = append(line, unit)
	}
	return line
}

// windowsEnvironmentBlock is command's environment as a Unicode block, or nil
// when command sets none and the child inherits this process's. Names compare
// case-insensitively on Windows; the sorted order the block requires follows
// from the map.
func windowsEnvironmentBlock(command *exec.Cmd) []uint16 {
	if command.Env == nil {
		return nil
	}
	variables := map[string]string{}
	for _, entry := range command.Env {
		// A name may start with `=` (`=C:`), so the separator is the first
		// `=` after the first character.
		start := min(1, len(entry))
		separator := strings.IndexByte(entry[start:], '=')
		if separator < 0 {
			continue
		}
		name := entry[:separator+start]
		variables[strings.ToUpper(name)] = entry
	}
	names := make([]string, 0, len(variables))
	for name := range variables {
		names = append(names, name)
	}
	slices.Sort(names)
	var block []uint16
	for _, name := range names {
		block = append(block, utf16.Encode([]rune(variables[name]))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	if len(block) == 1 {
		block = append(block, 0)
	}
	return block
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
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, identity.Pid)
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
	if err := windows.TerminateProcess(handle, 1); err != nil {
		// The process may have exited between the wait and termination.
		wait, waitErr := windows.WaitForSingleObject(handle, 0)
		if waitErr == nil && wait == windows.WAIT_OBJECT_0 {
			return nil
		}
		return fmt.Errorf("terminate job process %d: %w", identity.Pid, err)
	}
	return nil
}

// SupervisedPipeChildSpawnUntilOwnerExits uses the same kill-on-close job
// as every supervised child on Windows.
func SupervisedPipeChildSpawnUntilOwnerExits(command *exec.Cmd) (*SupervisedPipeChild, error) {
	return SupervisedPipeChildSpawn(command)
}
