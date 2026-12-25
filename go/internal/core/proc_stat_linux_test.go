//go:build linux

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// procStatLeaderExitsReady makes the test binary a process whose leader
// thread exits while another thread runs on. It names the file to create
// once that thread has started.
const procStatLeaderExitsReady = "MJ_TEST_CORE_LEADER_EXITS_READY"

func init() {
	ready := os.Getenv(procStatLeaderExitsReady)
	if ready == "" {
		return
	}
	// Initialization runs on the main thread, the thread-group leader, and
	// locking the thread here keeps this goroutine on it.
	runtime.LockOSThread()
	go func() {
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			os.Exit(1)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}()
	// SYS_EXIT ends only the calling thread, unlike exit_group.
	for {
		_, _, _ = syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
	}
}

// procStatLeaderState is the state field of pid's stat, which is its leader
// thread's.
func procStatLeaderState(t *testing.T, pid int) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(text)[strings.LastIndexByte(string(text), ')')+1:])[0]
}

func procStatWaitFor(t *testing.T, description string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The kernel shows the leader thread's state for the whole process, so a
// process whose leader has exited reads `Z` while its other threads still
// run and hold its files and locks. A worker in that state has not exited,
// and suspend must keep waiting for it; once its last thread is gone and it
// waits only to be reaped, it has.
func TestAWorkerIsAliveWhileAThreadOutlivesItsLeaderAndGoneAsAZombie(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	child := exec.Command(executable)
	child.Env = append(os.Environ(), procStatLeaderExitsReady+"="+ready)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	pid := child.Process.Pid
	start, err := orphanStartTicks(uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	identity := WorkerIdentity{Pid: uint32(pid), Start: start}
	procStatWaitFor(t, "the leader thread to exit", func() bool {
		_, err := os.Stat(ready)
		return err == nil && procStatLeaderState(t, pid) == "Z"
	})
	alive, err := identity.IsAlive()
	if err != nil || !alive {
		t.Fatalf("a worker with a running thread read as alive=%v, err=%v", alive, err)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// Nothing reaps the child until the cleanup's Wait, so it stays a
	// zombie with only its leader left.
	procStatWaitFor(t, "the killed worker to finish exiting", func() bool {
		alive, err := identity.IsAlive()
		if err != nil {
			t.Fatal(err)
		}
		return !alive
	})
	if state := procStatLeaderState(t, pid); state != "Z" {
		t.Fatalf("the exited, unreaped worker reads state %q", state)
	}
}

// testProcStat is pid's stat, or false once the process is gone. Tests ask
// its Zombie, not its State, whether the process has exited.
func testProcStat(t *testing.T, pid int) (ProcStat, bool) {
	t.Helper()
	stat, found, err := ReadProcStat(uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	return stat, found
}
