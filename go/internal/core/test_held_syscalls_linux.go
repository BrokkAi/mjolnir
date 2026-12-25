package core

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const heldCallsVariable = "MJ_TEST_HELD_CALLS"

// InAProcessOfItsOwn runs the calling test again in a process of its own, and
// answers whether this is that process. The filter of HoldCalls stays for as
// long as the process does, and a failure can leave a process that does not
// even stop at a test's deadline. That process is killed when the run that
// started it ends, even by a panic at the test binary's deadline.
func InAProcessOfItsOwn(t *testing.T) bool {
	if os.Getenv(heldCallsVariable) != "" {
		return true
	}
	command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	command.Env = append(os.Environ(), heldCallsVariable+"=1")
	// The signal comes when the thread that started the process ends, so that
	// thread stays with this goroutine until the process has.
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	output, err := RunBoundedWithInput(t.Context(), command, nil, 1<<20, time.Minute)
	if err != nil || !output.Status.Success() || !strings.Contains(string(output.Stdout), "--- PASS") {
		t.Fatalf("%v\n%s%s", err, output.Stdout, output.Stderr)
	}
	return false
}

// HeldCall is a system call that waits for the test.
type HeldCall struct {
	id   uint64
	Call uint32
}

// HoldCalls makes every later one of the system calls that this process and
// the processes it starts make wait, as a chdir into a file system that does
// not answer does. The first argument of each call is a path; one whose path is
// the root is not held. Reading next waits for the next one to be held. letGo lets that one happen, unless its process has ended.
func HoldCalls(t *testing.T, calls ...uint32) (next <-chan HeldCall, letGo func(HeldCall)) {
	filter := []unix.SockFilter{{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}}
	for _, call := range calls {
		filter = append(filter,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: call},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_USER_NOTIF})
	}
	filter = append(filter, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// Until a process that this one starts runs its program, it keeps the
	// thread that starts it, and that thread's processor. A call that it makes
	// meanwhile, such as an execve or the chdir of exec.Cmd.Dir, then holds
	// a processor until the goroutine below answers it, which needs another.
	// Each start the test holds at once needs one more.
	runtime.GOMAXPROCS(max(2, runtime.GOMAXPROCS(0)))
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	// Without WAIT_KILLABLE_RECV a signal, such as one the Go runtime sends to
	// its own threads, makes the held call start over under a new ID.
	listener, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_NEW_LISTENER|unix.SECCOMP_FILTER_FLAG_WAIT_KILLABLE_RECV|unix.SECCOMP_FILTER_FLAG_TSYNC|unix.SECCOMP_FILTER_FLAG_TSYNC_ESRCH,
		uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		t.Fatalf("install the filter: %v", errno)
	}
	letGo = func(held HeldCall) {
		// struct seccomp_notif_resp.
		response := struct {
			id    uint64
			value int64
			errno int32
			flags uint32
		}{id: held.id, flags: unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE}
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, listener, unix.SECCOMP_IOCTL_NOTIF_SEND, uintptr(unsafe.Pointer(&response)))
		if errno != 0 && !errors.Is(errno, unix.ENOENT) {
			t.Errorf("let a held call happen: %v", errno)
		}
	}
	held := make(chan HeldCall)
	go func() {
		for {
			// struct seccomp_notif, which has to be zero. It starts with the
			// ID, the process and the call, whose arguments are at 4.
			var notification [10]uint64
			_, _, errno := unix.Syscall(unix.SYS_IOCTL, listener, unix.SECCOMP_IOCTL_NOTIF_RECV, uintptr(unsafe.Pointer(&notification)))
			if errors.Is(errno, unix.EINTR) || errors.Is(errno, unix.ENOENT) {
				continue
			}
			if errno != 0 {
				t.Errorf("wait for a held call: %v", errno)
				close(held)
				return
			}
			call := HeldCall{id: notification[0], Call: uint32(notification[2])}
			if memory, err := os.Open(fmt.Sprintf("/proc/%d/mem", uint32(notification[1]))); err == nil {
				path := make([]byte, 2)
				_, err := memory.ReadAt(path, int64(notification[4]))
				_ = memory.Close()
				if err == nil && string(path) == "/\x00" {
					letGo(call)
					continue
				}
			}
			held <- call
		}
	}()
	return held, letGo
}
