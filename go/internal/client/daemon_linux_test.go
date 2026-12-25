//go:build linux

package client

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

// leaderExitsReady makes the test binary a process whose leader thread
// exits while another thread runs on. It names the file to create once that
// thread has started.
const leaderExitsReady = "MJ_TEST_CLIENT_LEADER_EXITS_READY"

func init() {
	ready := os.Getenv(leaderExitsReady)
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

// The kernel shows the leader thread's state for the whole process, so an
// older daemon whose leader has exited reads `Z` while its other threads
// still run and hold its socket and store lock. An upgrade must keep waiting
// for that daemon until it waits only to be reaped.
func TestADaemonIsAliveWhileAThreadOutlivesItsLeader(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	child := exec.Command(executable)
	child.Env = append(os.Environ(), leaderExitsReady+"="+ready)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	pid := uint32(child.Process.Pid)
	leaderState := func() string {
		text, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(int(pid)), "stat"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(text)[strings.LastIndexByte(string(text), ')')+1:])[0]
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil && leaderState() == "Z" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the leader thread never exited")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ProcessIsZombie(pid) {
		t.Fatal("a process with a running thread is a zombie")
	}
	if !ProcessIsAlive(pid) {
		t.Fatal("a process with a running thread is not alive")
	}
}
