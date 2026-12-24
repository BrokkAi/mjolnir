package worker

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const stalledCheckoutVariable = "MJ_TEST_STALLED_CHECKOUT"

// holdDirectoryChanges makes every later chdir of this process and of the
// processes it starts wait, as one into a file system that does not answer
// does. next waits for the next one to be held and answers its ID. letGo lets
// that one happen, unless its process has ended.
func holdDirectoryChanges(t *testing.T) (next func() uint64, letGo func(uint64)) {
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: unix.SYS_CHDIR},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_USER_NOTIF},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	listener, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_NEW_LISTENER|unix.SECCOMP_FILTER_FLAG_TSYNC|unix.SECCOMP_FILTER_FLAG_TSYNC_ESRCH,
		uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		t.Fatalf("install the filter: %v", errno)
	}
	next = func() uint64 {
		// struct seccomp_notif, which has to be zero and starts with the ID.
		var notification [10]uint64
		for {
			_, _, errno := unix.Syscall(unix.SYS_IOCTL, listener, unix.SECCOMP_IOCTL_NOTIF_RECV, uintptr(unsafe.Pointer(&notification)))
			if errno == 0 {
				return notification[0]
			}
			if !errors.Is(errno, unix.EINTR) && !errors.Is(errno, unix.ENOENT) {
				t.Errorf("wait for a chdir: %v", errno)
				return 0
			}
		}
	}
	letGo = func(id uint64) {
		// struct seccomp_notif_resp.
		response := struct {
			id    uint64
			value int64
			errno int32
			flags uint32
		}{id: id, flags: unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE}
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, listener, unix.SECCOMP_IOCTL_NOTIF_SEND, uintptr(unsafe.Pointer(&response)))
		if errno != 0 && !errors.Is(errno, unix.ENOENT) {
			t.Errorf("let a chdir happen: %v", errno)
		}
	}
	return next, letGo
}

// Hard-won: #2384: a command started in a checkout whose file system did not
// answer stopped every other command of the worker, and then its garbage
// collector.
func TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse(t *testing.T) {
	if os.Getenv(stalledCheckoutVariable) == "" {
		// The filter stays for as long as the process does, and a failure can
		// leave a process that does not even stop at a test's deadline.
		command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		command.Env = append(os.Environ(), stalledCheckoutVariable+"=1")
		output, err := core.RunBoundedWithInput(t.Context(), command, nil, 1<<20, time.Minute)
		if err != nil || !output.Status.Success() || !strings.Contains(string(output.Stdout), "--- PASS") {
			t.Fatalf("%v\n%s%s", err, output.Stdout, output.Stderr)
		}
		return
	}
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
	next, letGo := holdDirectoryChanges(t)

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
	start("mbx probe", func() error {
		_, err := supportsMbxExec(ctx, shell, checkout, map[string]string{})
		return err
	})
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
