// Port of the tests of mj-worker/src/worker_stop/process_table.rs.
//
// Linux only: they parse /proc/<pid>/stat. A Windows worker stops its tree
// through its job object instead of a process table.

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

func TestSuspendDistinguishesUninterruptibleSleep(t *testing.T) {
	entry, found, err := processTableParse(42, "42 (mise) D 7 9 9 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 123456 0 0")
	if err != nil || !found || !entry.kernelWait {
		t.Fatalf("uninterruptible sleep: %+v, found=%v, err=%v", entry, found, err)
	}
}

func TestADeadProcessReadsAsGone(t *testing.T) {
	dead := "238378 (exe) X 0 -1 -1 0 -1 4210764 0 0 0 0 0 0 0 0 20 0 1 0 0 0 0"
	if _, found, err := processTableParse(238378, dead); err != nil || found {
		t.Fatalf("a dead process read as found=%v, err=%v", found, err)
	}
	// Read while its parent reaped it: the state is still `Z`, the fields
	// after it are the kernel's placeholders (#3159).
	reaped := "33647 (sleep) Z 0 -1 -1 0 -1 4228108 28 0 0 0 0 0 0 0 15 -5 0 0 23959813 0 0 0 0 0 0 0 0 0 0 0 0 1 0 0 17 15 0 0 0 0 0 0 0 0 0 0 0 0 9\n"
	if _, found, err := processTableParse(33647, reaped); err != nil || found {
		t.Fatalf("a process read while it was reaped read as found=%v, err=%v", found, err)
	}
	if _, found, err := processTableParse(238378, ""); err != nil || found {
		t.Fatalf("an empty stat read as found=%v, err=%v", found, err)
	}
}

// spawnLeaderExited starts the test binary, as prepare adjusts its command,
// as a process whose leader thread has exited while another thread runs on,
// and returns once the leader reads `Z`.
func spawnLeaderExited(t *testing.T, prepare func(*exec.Cmd)) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	child := exec.Command(executable)
	child.Env = os.Environ()
	if prepare != nil {
		prepare(child)
	}
	child.Env = append(child.Env, leaderExitsReady+"="+ready)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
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
	return child
}

// The kernel shows the leader's state for the whole process. A leader that
// exited reads `Z` while the process's other threads still run and hold its
// files, as every thread but the last does for a while after SIGKILL. A
// drain that took that `Z` for a finished exit returned early (#2662).
func TestAProcessIsNotAZombieWhileAThreadOutlivesItsLeader(t *testing.T) {
	child := spawnLeaderExited(t, nil)
	pid := uint32(child.Process.Pid)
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

// Once the leader has exited, the process's environment and open files no
// longer show under its own /proc directory, only under its threads'. The
// checkpoint drain must still find the session's marker there and stop the
// process, and must still refuse an unmarked process that holds a file in
// the checkout open (#2855).
func TestTheCheckpointDrainSeesAProcessWhoseLeaderExited(t *testing.T) {
	// drain starts a checkpoint drain of a fresh checkout with the process
	// spawn starts.
	drain := func(t *testing.T, spawn func(checkout, id string) *exec.Cmd) (*exec.Cmd, error) {
		root := t.TempDir()
		checkout := t.TempDir()
		id, err := core.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		capture := core.SuspendCapture{Operation: "op", Checkout: checkout}
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
			t.Fatal(err)
		}
		child := spawn(checkout, id)
		return child, quiesceCheckpointCheckout(root, id, &capture)
	}
	t.Run("marked", func(t *testing.T) {
		child, err := drain(t, func(checkout, id string) *exec.Cmd {
			return spawnLeaderExited(t, func(child *exec.Cmd) {
				child.Dir = checkout
				child.Env = append(child.Env, "MJ_SESSION_ID="+id)
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		if entry, found, err := processTableLookup(uint32(child.Process.Pid)); err != nil || found && !entry.zombie {
			t.Fatalf("the marked process survived the drain: found=%v, err=%v", found, err)
		}
	})
	// Only an inherited descriptor ties this process to the checkout; its
	// working directory is elsewhere.
	t.Run("unmarked", func(t *testing.T) {
		child, err := drain(t, func(checkout, _ string) *exec.Cmd {
			held, err := os.Create(filepath.Join(checkout, "held"))
			if err != nil {
				t.Fatal(err)
			}
			// This test process must not hold the file itself during the drain.
			defer held.Close() //nolint:errcheck // read-only use: nothing was written
			return spawnLeaderExited(t, func(child *exec.Cmd) {
				child.Dir = t.TempDir()
				child.ExtraFiles = []*os.File{held}
			})
		})
		comm, readErr := os.ReadFile(filepath.Join("/proc", strconv.Itoa(child.Process.Pid), "comm"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		named := fmt.Sprintf("%d %s", child.Process.Pid, strings.TrimSpace(string(comm)))
		if err == nil || !strings.Contains(err.Error(), named) {
			t.Fatalf("the drain did not name %q, the process that holds a file in the checkout: %v", named, err)
		}
	})
}
