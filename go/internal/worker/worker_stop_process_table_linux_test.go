// Port of the tests of mj-worker/src/worker_stop/process_table.rs.
//
// Linux only: they parse /proc/<pid>/stat. A Windows worker stops its tree
// through its job object instead of a process table.

package worker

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
const leaderExitsReady = "MJ_TEST_LEADER_EXITS_READY"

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

func TestACommandNameWithSpacesAndParenthesesDoesNotShiftTheFields(t *testing.T) {
	entry, found, err := processTableParse(42, "42 (a) b (c) S 7 9 9 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 123456 0 0")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("process not found")
	}
	if entry.ppid != 7 || entry.pgid != 9 || entry.start != 123456 {
		t.Fatalf("%+v", entry)
	}
	if entry.zombie {
		t.Fatal("not a zombie")
	}
}

func TestADeadProcessReadsAsGone(t *testing.T) {
	dead := "238378 (exe) X 0 -1 -1 0 -1 4210764 0 0 0 0 0 0 0 0 20 0 1 0 0 0 0"
	if _, found, err := processTableParse(238378, dead); err != nil || found {
		t.Fatalf("a dead process read as found=%v, err=%v", found, err)
	}
	if _, found, err := processTableParse(238378, ""); err != nil || found {
		t.Fatalf("an empty stat read as found=%v, err=%v", found, err)
	}
}

// The kernel shows the leader's state for the whole process. A leader that
// exited reads `Z` while the process's other threads still run and hold its
// files, as every thread but the last does for a while after SIGKILL. A
// drain that took that `Z` for a finished exit returned early (#2662).
func TestAProcessIsNotAZombieWhileAThreadOutlivesItsLeader(t *testing.T) {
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
		text, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(child.Process.Pid), "stat"))
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(string(text)[strings.LastIndexByte(string(text), ')')+1:])
		return fields[0]
	}
	testSupportWaitFor("the leader thread to exit", func() struct{} {
		for {
			if _, err := os.Stat(ready); err == nil && leaderState() == "Z" {
				return struct{}{}
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	entry, found, err := processTableLookup(pid)
	if err != nil || !found || entry.zombie {
		t.Fatalf("a process with a running thread read as found=%v, zombie=%v, err=%v", found, entry.zombie, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	testSupportWaitFor("the killed process to finish exiting", func() struct{} {
		for {
			entry, found, err := processTableLookup(pid)
			if err != nil {
				t.Error(err)
				return struct{}{}
			}
			if !found || entry.zombie {
				return struct{}{}
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}
