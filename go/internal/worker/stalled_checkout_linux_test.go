package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const heldCallsVariable = "MJ_TEST_HELD_CALLS"

// inAProcessOfItsOwn runs the calling test again in a process of its own, and
// answers whether this is that process. The filter of holdCalls stays for as
// long as the process does, and a failure can leave a process that does not
// even stop at a test's deadline.
func inAProcessOfItsOwn(t *testing.T) bool {
	if os.Getenv(heldCallsVariable) != "" {
		return true
	}
	command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	command.Env = append(os.Environ(), heldCallsVariable+"=1")
	output, err := core.RunBoundedWithInput(t.Context(), command, nil, 1<<20, time.Minute)
	if err != nil || !output.Status.Success() || !strings.Contains(string(output.Stdout), "--- PASS") {
		t.Fatalf("%v\n%s%s", err, output.Stdout, output.Stderr)
	}
	return false
}

// heldCall is a system call that waits for the test.
type heldCall struct {
	id   uint64
	call uint32
}

// holdCalls makes every later one of the system calls that this process and
// the processes it starts make wait, as a chdir into a file system that does
// not answer does. The first argument of each call is a path; one whose path is
// the root is not held. next waits for the next one to be held. letGo lets that one happen, unless its process has ended.
func holdCalls(t *testing.T, calls ...uint32) (next func() heldCall, letGo func(heldCall)) {
	filter := []unix.SockFilter{{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}}
	for _, call := range calls {
		filter = append(filter,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: call},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_USER_NOTIF})
	}
	filter = append(filter, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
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
	letGo = func(held heldCall) {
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
	held := make(chan heldCall)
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
			call := heldCall{id: notification[0], call: uint32(notification[2])}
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
	return func() heldCall { return <-held }, letGo
}

// Hard-won: #2384: a command started in a checkout whose file system did not
// answer stopped every other command of the worker, and then its garbage
// collector.
func TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse(t *testing.T) {
	if !inAProcessOfItsOwn(t) {
		return
	}
	// A collection waits for a start whose child is in chdir, and nothing would
	// let that chdir happen meanwhile. This test collects only between starts.
	debug.SetGCPercent(-1)
	checkout := t.TempDir()
	relay := utilMCPTestRelay(t, checkout)
	t.Cleanup(relay.Close)
	queue := newRuntimeEventQueue(64)
	events := RuntimeEventSenderFrom(queue)
	service := utilMCPTestService(t, checkout, relay, newDispatchWakeChannel())
	terminals, err := NewTerminalRegistry(events)
	if err != nil {
		t.Fatal(err)
	}
	shells := NewUserShellRegistry(checkout, map[string]string{}, events)
	defer shells.Close()
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	shell, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	mbx := filepath.Join(checkout, "mbx")
	if err := os.WriteFile(mbx, []byte("#!/bin/sh\n[ \"$*\" = 'exec --help' ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	next, letGo := holdCalls(t, unix.SYS_CHDIR)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := map[string]chan error{}
	start := func(name string, run func() error) {
		done := make(chan error, 1)
		ended[name] = done
		go func() { done <- run() }()
		next()
		t.Logf("%s is stuck", name)
		// A collection stops every thread, and the next start takes the lock
		// that a start holds.
		runtime.GC()
		if output, err := core.Capture(t.Context(), exec.Command(shell, "-c", "echo ran")); err != nil || string(output.Stdout) != "ran\n" {
			t.Errorf("beside a stuck %s: %q, %v", name, output.Stdout, err)
		}
	}
	start("ACP bridge", func() error {
		_, _, _, _, err := startBridgeProcess(ctx, &LaunchSpec{Command: shell, Cwd: checkout})
		return err
	})
	start("supervised bridge", func() error {
		_, err := startSupervisedBridge(ctx, &AcpSupervisorSpec{Command: shell, Cwd: checkout})
		return err
	})
	start("terminal", func() error {
		_, err := terminals.Create(ctx, TerminalSpawn{Command: "true", Cwd: checkout})
		return err
	})
	if supported, err := supportsMbxExec(mbx, map[string]string{}); err != nil || !supported {
		t.Errorf("the mbx probe answered %t, %v", supported, err)
	}
	start("monitor", func() error {
		_, err := utilMCPMonitorStart(service.service.ctx, service.service, jsonvalue.Object{
			{Key: "description", Value: "stuck"}, {Key: "command", Value: "true"},
		})
		return err
	})
	// A second one, so the first does not keep the monitors.
	start("second monitor", func() error {
		_, err := utilMCPMonitorStart(service.service.ctx, service.service, jsonvalue.Object{
			{Key: "description", Value: "stuck"}, {Key: "command", Value: "true"},
		})
		return err
	})
	// Both can be stopped, and stopping one ends its start.
	service.service.monitorsMu.Lock()
	stuckMonitors := slices.Collect(maps.Keys(service.service.monitors))
	service.service.monitorsMu.Unlock()
	if len(stuckMonitors) != 2 {
		t.Fatalf("%d stuck monitors are listed, not 2", len(stuckMonitors))
	}
	stopping, giveUp := context.WithTimeout(t.Context(), 10*time.Second)
	defer giveUp()
	if _, err := utilMCPMonitorStop(stopping, service.service, stuckMonitors[0]); err != nil {
		t.Errorf("stop a stuck monitor: %v", err)
	}
	// The client of a monitor call gives up, and never learns the monitor's ID.
	listed := func() int {
		return RelayWriteValue(relay, func(state *DurableRelay) int { return len(state.activeMonitors) })
	}
	others := listed()
	client, err := core.ConnectLocalStream(filepath.Join(checkout, UtilMCPSocket))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte(`{"tool":"monitor","arguments":{"description":"given up","command":"touch ran"}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	stuck := next()
	if listed() != others+1 {
		t.Errorf("%d monitors are registered, not %d", listed(), others+1)
	}
	client.Close() //nolint:errcheck // closing it is the point; nothing is unwritten
	for deadline := time.Now().Add(10 * time.Second); listed() != others; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the monitor still starts after its client has gone")
		}
	}
	letGo(stuck)

	// The coordinator starts a user shell and must get back to its events.
	shells.Start("shell", "true")
	next()
	runtime.GC()
	shells.Cancel("shell")
	if result := userShellFinished(t, queue.rx, 5*time.Second, "the user shell was not cancelled"); result.Status != core.UserShellStatusCancelled {
		t.Errorf("user shell: %+v", result)
	}

	cancel()
	service.Shutdown()
	for name, done := range ended {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), context.Canceled.Error()) {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s still waits after it was cancelled", name)
		}
	}
	// Every child was killed and is reaped.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		none, err := suspendNoChildren()
		if err != nil {
			t.Fatal(err)
		}
		if none {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a stuck command is still there")
		}
	}
	if _, err := os.Stat(filepath.Join(checkout, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command of the monitor nobody waited for ran: %v", err)
	}
}

// Cancelling a start ends it while the command cannot have run. Once it may
// run, it is its caller's, who would otherwise never stop and reap it.
func TestACancelledStartNeverRanItsCommand(t *testing.T) {
	if !inAProcessOfItsOwn(t) {
		return
	}
	// See TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse.
	debug.SetGCPercent(-1)
	shell, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	next, letGo := holdCalls(t, unix.SYS_CHDIR, unix.SYS_EXECVE)
	for _, permitted := range []bool{false, true} {
		directory := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		command := exec.Command(shell, "-c", ": > ran")
		command.Dir = directory
		started := make(chan error, 1)
		go func() { started <- core.SpawnChildInDirectory(ctx, command) }()
		// The process that enters the directory starts first. A program built
		// with the race detector can start itself once more.
		held := next()
		for ; held.call != unix.SYS_CHDIR; held = next() {
			letGo(held)
		}
		if permitted {
			letGo(held)
			held = next() // that process becomes the command
		}
		cancel()
		select {
		case err := <-started:
			if permitted && err != nil || !permitted && !errors.Is(err, context.Canceled) {
				t.Fatalf("permitted %t: %v", permitted, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("permitted %t: the start still waits", permitted)
		}
		if permitted {
			if err := command.Process.Kill(); err != nil {
				t.Errorf("stop the caller's process: %v", err)
			}
			if err := command.Wait(); command.ProcessState.ExitCode() != -1 {
				t.Errorf("the caller's process ended with %v", err)
			}
		}
		letGo(held)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if none, err := suspendNoChildren(); err != nil {
				t.Fatal(err)
			} else if none {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("permitted %t: the start left a process", permitted)
			}
		}
		if _, err := os.Stat(filepath.Join(directory, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("permitted %t: the command ran: %v", permitted, err)
		}
	}
}

// Whatever ends a client terminal also ends its start. A terminal whose command
// could already run then is killed, reaped and reported; any other one is
// forgotten.
func TestATerminalStoppedWhileItStartsLeavesNothingBehind(t *testing.T) {
	if !inAProcessOfItsOwn(t) {
		return
	}
	// See TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse.
	debug.SetGCPercent(-1)
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	next, letGo := holdCalls(t, unix.SYS_CHDIR, unix.SYS_EXECVE)
	attempt := func(stop string, permitted bool) {
		queue := newRuntimeEventQueue(64)
		terminals, err := NewTerminalRegistry(RuntimeEventSenderFrom(queue))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		spawn := TerminalSpawn{
			Command: ": > ran; kill -STOP $$", Cwd: t.TempDir(), OutputByteLimit: 1024,
			Env: [][2]string{{"PATH", os.Getenv("PATH")}},
		}
		started := make(chan error, 1)
		go func() {
			_, err := terminals.Create(ctx, spawn)
			started <- err
		}()
		held := next()
		for ; held.call != unix.SYS_CHDIR; held = next() {
			letGo(held)
		}
		if permitted {
			letGo(held)
			held = next() // the command may run now
		}
		// It is the registry's first terminal.
		id := "term-" + terminals.connectionID() + "-1"
		if snapshot, ok := terminals.Output(id); !ok || snapshot != (TerminalSnapshot{}) {
			t.Errorf("the output of a starting terminal is %+v, %t", snapshot, ok)
		}
		exit, ok := terminals.ExitReceiver(id)
		if !ok {
			t.Errorf("a starting terminal cannot be waited for")
		}
		switch stop {
		case "kill":
			if !terminals.Kill(id) {
				t.Errorf("a starting terminal cannot be killed")
			}
		case "turn":
			terminals.KillLive()
		case "release":
			supervisor, ok := terminals.Release(id)
			if !ok {
				t.Fatalf("a starting terminal cannot be released")
			}
			waiting, giveUp := context.WithTimeout(t.Context(), 10*time.Second)
			defer giveUp()
			if _, err := supervisor.Join(waiting); err != nil {
				t.Errorf("the released terminal does not end: %v", err)
			}
		case "connection":
			terminals.Shutdown(t.Context())
		case "request":
			cancel()
		}
		select {
		case err := <-started:
			if permitted && err != nil || !permitted && err == nil {
				t.Errorf("the start answered %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the start still waits")
		}
		waiting, giveUp := context.WithTimeout(t.Context(), 10*time.Second)
		defer giveUp()
		status := WaitForExit(waiting, exit)
		if waiting.Err() != nil || permitted != (status.Signal != nil) {
			t.Errorf("the terminal's exit is %+v, %v", status, waiting.Err())
		}
		if _, ok := terminals.Output(id); ok != (permitted && stop != "release" && stop != "connection") {
			t.Errorf("the terminal is registered: %t", ok)
		}
		letGo(held)
		closed := 0
		for {
			wait := 200 * time.Millisecond
			if permitted && closed == 0 {
				wait = 10 * time.Second
			}
			receiving, giveUp := context.WithTimeout(t.Context(), wait)
			event, ok := queue.rx.Recv(receiving)
			giveUp()
			if !ok {
				break
			}
			if _, ok := event.(core.RuntimeEventTerminalClosed); !ok {
				t.Errorf("reported %#v", event)
			}
			closed++
		}
		if permitted && closed != 1 || !permitted && closed != 0 {
			t.Errorf("the terminal's end was reported %d times", closed)
		}
		if _, err := os.Stat(filepath.Join(spawn.Cwd, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the command ran: %v", err)
		}
	}
	for _, stop := range []string{"kill", "turn", "release", "connection", "request"} {
		for _, permitted := range []bool{false, true} {
			t.Logf("%s, permitted %t", stop, permitted)
			attempt(stop, permitted)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if none, err := suspendNoChildren(); err != nil {
			t.Fatal(err)
		} else if none {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a stopped terminal left a process")
		}
	}
}

// Close ends and reaps a shell that it finds in the middle of its start, so
// nothing of it can write in a checkout that is then reported quiet. The caller
// that asked for the shell is refused (#2650).
func TestClosingSessionTerminalsReapsAShellThatIsStarting(t *testing.T) {
	if !inAProcessOfItsOwn(t) {
		return
	}
	// The thread that starts a process keeps its processor until the process
	// runs its program. The test needs others, and no collection meanwhile.
	runtime.GOMAXPROCS(max(4, runtime.GOMAXPROCS(0)))
	debug.SetGCPercent(-1)
	home := t.TempDir()
	shell := filepath.Join(home, "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\ntrap '' HUP\nread line\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	var released atomic.Bool
	terminals := NewSessionTerminals(home, func(core.RelaySessionTerminalOperation) (func(), error) {
		return func() { released.Store(true) }, nil
	})
	next, letGo := holdCalls(t, unix.SYS_EXECVE)
	started := make(chan error, 1)
	go func() {
		_, err := terminals.ensure(80, 24)
		started <- err
	}()
	held := next()
	closed := make(chan struct{})
	closeSessionTerminalsDuringAStart(t, terminals, closed)
	go func() {
		for ; ; held = next() {
			letGo(held)
		}
	}()
	acpTestsReceive(t, closed, 10*time.Second, "the terminals do not close")
	if none, err := suspendNoChildren(); err != nil || !none {
		t.Errorf("the closed terminals left a process: %v", err)
	}
	if !released.Load() {
		t.Error("the shell kept its admission")
	}
	if err := acpTestsReceive(t, started, 10*time.Second, "the start does not end"); err == nil {
		t.Error("the start that Close overtook answered a shell")
	}
}
