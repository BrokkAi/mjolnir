package core

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/async"
)

const heldCallsVariable = "MJ_TEST_HELD_CALLS"

// heldCalls answers the calls that HoldCalls holds, in a process of its own,
// unless it could not start: heldCallsFailure says why. Only HoldCalls needs
// it, so only HoldCalls reports that.
var (
	heldCalls        *heldCallsThread
	heldCallsFailure error
)

// InAProcessOfItsOwn runs the calling test again in a process of its own, and
// answers whether this is that process. The filter of HoldCalls stays for as
// long as the process does, and a failure can leave a process that does not
// even stop at a test's deadline. That process is killed when the run that
// started it ends, even by a panic at the test binary's deadline.
func InAProcessOfItsOwn(t *testing.T) bool {
	if os.Getenv(heldCallsVariable) != "" {
		// The thread copies the descriptors open now, before the test opens
		// any or starts a process.
		if heldCalls == nil && heldCallsFailure == nil {
			heldCalls, heldCallsFailure = startHeldCallsThread()
		}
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
// the root is not held. Reading next waits for the next one to be held. letGo
// lets that one happen, unless its process has ended. Once this process ends,
// for any reason, every call still held fails. It needs InAProcessOfItsOwn,
// and holds calls once per process.
func HoldCalls(t *testing.T, calls ...uint32) (next <-chan HeldCall, letGo func(HeldCall)) {
	thread := heldCalls
	if heldCallsFailure != nil {
		t.Fatalf("start the thread that answers held calls: %v", heldCallsFailure)
	}
	if thread == nil || thread.holding {
		t.Fatal("HoldCalls holds calls once, in a process of its own")
	}
	thread.holding = true
	filter := []unix.SockFilter{{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}}
	for _, call := range calls {
		filter = append(filter,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: call},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_USER_NOTIF})
	}
	filter = append(filter, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	// Until a process that this one starts runs its program, it keeps the
	// thread that starts it, and that thread's processor. A call that it makes
	// meanwhile, such as an execve or the chdir of exec.Cmd.Dir, then holds
	// a processor until the thread that answers it gets another.
	// Each start the test holds at once needs one more.
	runtime.GOMAXPROCS(max(2, runtime.GOMAXPROCS(0)))
	thread.filter <- filter
	if err := <-thread.listening; err != nil {
		t.Fatalf("install the filter: %v", err)
	}
	letGo = func(held HeldCall) {
		answer := heldCallAnswer{id: held.id, err: make(chan error, 1)}
		_ = thread.answers.Send(answer) // nothing closes it
		var one [8]byte
		binary.NativeEndian.PutUint64(one[:], 1)
		if _, err := thread.wake.Write(one[:]); err != nil {
			t.Errorf("let a held call happen: %v", err)
			return
		}
		if err := <-answer.err; err != nil {
			t.Errorf("let a held call happen: %v", err)
		}
	}
	held := make(chan HeldCall)
	go func() {
		for {
			call, _ := thread.held.Recv(context.Background())
			held <- call
		}
	}()
	return held, letGo
}

// heldCallsThread is the thread that owns the listener of the filter of
// HoldCalls. Only its own descriptor table has the listener. A process that
// this one starts copies the table of the thread that starts it, and keeps the
// copy until its execve. Had that table the listener, a process held before
// its execve would keep the listener open, and so itself held, after this
// process had ended (#2846).
type heldCallsThread struct {
	holding   bool
	filter    chan []unix.SockFilter
	listening chan error
	// letGo queues an answer before it wakes the thread, so the thread never
	// waits for letGo.
	answers *async.Unbounded[heldCallAnswer]
	wake    *os.File
	wakeFD  int
	// held never waits for the test, so that the thread can always let a call
	// happen.
	held *async.Unbounded[HeldCall]
}

type heldCallAnswer struct {
	id  uint64
	err chan error
}

func startHeldCallsThread() (*heldCallsThread, error) {
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, err
	}
	thread := &heldCallsThread{
		filter:    make(chan []unix.SockFilter),
		listening: make(chan error),
		// The runtime uses the descriptors of its poller on any thread, so the
		// thread must copy them, and the poller must have them first. A file
		// that does not block, as wake does not, starts the poller.
		wake:    os.NewFile(uintptr(wake), "held calls"),
		wakeFD:  wake,
		answers: async.NewUnbounded[heldCallAnswer](),
		held:    async.NewUnbounded[HeldCall](),
	}
	started := make(chan error)
	go thread.run(started)
	if err := <-started; err != nil {
		_ = thread.wake.Close() // only this table has it, as the thread failed to copy the table
		return nil, err
	}
	return thread, nil
}

func (thread *heldCallsThread) run(started chan<- error) {
	// The thread is never unlocked, so it never runs another goroutine, and it
	// ends with this one. The runtime starts no thread from a locked one, but
	// from one it starts at the first lock, here while the table is shared.
	runtime.LockOSThread()
	// /proc/self is the view of the thread-group leader, and code that reopens
	// a descriptor through /proc/self/fd needs it to show the shared table.
	// The leader stays locked here, and the goroutine below runs elsewhere.
	if unix.Gettid() == unix.Getpid() {
		go thread.run(started)
		select {}
	}
	// A copy of the whole table, so that the runtime keeps its descriptors.
	// The range is empty, so nothing is closed. Unlike unshare, close_range
	// is allowed by Docker's default seccomp profile.
	err := unix.CloseRange(math.MaxUint32, math.MaxUint32, unix.CLOSE_RANGE_UNSHARE)
	started <- err
	if err != nil {
		return
	}
	filter := <-thread.filter
	listener, err := listen(filter)
	thread.listening <- err
	if err != nil {
		return
	}
	// The test learns of a failure here only from a panic: nothing would answer
	// its held calls.
	if err := thread.answer(listener); err != nil {
		panic(fmt.Sprintf("answer held calls: %v", err))
	}
}

func listen(filter []unix.SockFilter) (int, error) {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return 0, err
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// Without WAIT_KILLABLE_RECV a signal, such as one the Go runtime sends to
	// its own threads, makes the held call start over under a new ID.
	listener, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_NEW_LISTENER|unix.SECCOMP_FILTER_FLAG_WAIT_KILLABLE_RECV|unix.SECCOMP_FILTER_FLAG_TSYNC|unix.SECCOMP_FILTER_FLAG_TSYNC_ESRCH,
		uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		return 0, errno
	}
	return int(listener), nil
}

// answer receives held calls and the answers of letGo until this process ends.
func (thread *heldCallsThread) answer(listener int) error {
	waiting := []unix.PollFd{{Fd: int32(listener), Events: unix.POLLIN}, {Fd: int32(thread.wakeFD), Events: unix.POLLIN}}
	for {
		if _, err := unix.Poll(waiting, -1); errors.Is(err, unix.EINTR) {
			continue
		} else if err != nil {
			return err
		}
		// POLLERR alone means that a signal interrupted the poll.
		if waiting[1].Revents&unix.POLLIN != 0 {
			var count [8]byte
			if _, err := unix.Read(thread.wakeFD, count[:]); err != nil && !errors.Is(err, unix.EINTR) && !errors.Is(err, unix.EAGAIN) {
				return err
			}
			for answer, ok, _ := thread.answers.TryRecv(); ok; answer, ok, _ = thread.answers.TryRecv() {
				answer.err <- letHeldCallHappen(listener, answer.id)
			}
		}
		if waiting[0].Revents&unix.POLLIN == 0 {
			continue
		}
		// struct seccomp_notif, which has to be zero. It starts with the ID,
		// the process and the call, whose arguments are at 4.
		var notification [10]uint64
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(listener), unix.SECCOMP_IOCTL_NOTIF_RECV, uintptr(unsafe.Pointer(&notification)))
		if errors.Is(errno, unix.EINTR) || errors.Is(errno, unix.ENOENT) {
			continue
		}
		if errno != 0 {
			return errno
		}
		call := HeldCall{id: notification[0], Call: uint32(notification[2])}
		if pathIsTheRoot(uint32(notification[1]), notification[4]) {
			if err := letHeldCallHappen(listener, call.id); err != nil {
				return err
			}
			continue
		}
		_ = thread.held.Send(call) // nothing closes it
	}
}

// pathIsTheRoot answers whether the path at address in the memory of the
// process is the root. It reads it with system calls of its own, not an
// os.File, so that the descriptor stays in the thread's table and out of the
// runtime's poller. Docker's default seccomp profile refuses process_vm_readv.
func pathIsTheRoot(process uint32, address uint64) bool {
	memory, err := unix.Open(fmt.Sprintf("/proc/%d/mem", process), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(memory) }()
	path := make([]byte, 2)
	for {
		n, err := unix.Pread(memory, path, int64(address))
		if !errors.Is(err, unix.EINTR) {
			return err == nil && n == len(path) && string(path) == "/\x00"
		}
	}
}

// letHeldCallHappen lets the call happen, unless its process has ended.
func letHeldCallHappen(listener int, id uint64) error {
	// struct seccomp_notif_resp.
	response := struct {
		id    uint64
		value int64
		errno int32
		flags uint32
	}{id: id, flags: unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE}
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(listener), unix.SECCOMP_IOCTL_NOTIF_SEND, uintptr(unsafe.Pointer(&response)))
		if !errors.Is(errno, unix.EINTR) {
			if errno != 0 && !errors.Is(errno, unix.ENOENT) {
				return errno
			}
			return nil
		}
	}
}
