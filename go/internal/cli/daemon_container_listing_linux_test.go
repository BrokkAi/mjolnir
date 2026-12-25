package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The listing script runs under a real shell against the kernel's stat
// texts. A process that ended but was never reaped is not live; one whose
// leader thread exited while another thread still runs is.
func TestContainerListingScriptTellsAnEndedProcessFromOneWhoseLeaderExited(t *testing.T) {
	start := func(name string, args ...string) *exec.Cmd {
		t.Helper()
		command := exec.Command(name, args...)
		command.Stderr = os.Stderr
		return command
	}
	// The shell's child ends, and the sleep that replaces the shell never
	// reaps it.
	zombieParent := start("sh", "-c", "sleep 0 & echo $!; exec sleep 30")
	output, err := zombieParent.StdoutPipe()
	check(t, err)
	check(t, zombieParent.Start())
	t.Cleanup(func() { _ = zombieParent.Process.Kill(); _ = zombieParent.Wait() })
	var zombie int
	if _, err := fmt.Fscan(output, &zombie); err != nil {
		t.Fatal(err)
	}
	// The main thread exits alone; ctypes releases the GIL around the call.
	leaderExited := start("python3", "-I", "-c",
		"import ctypes, threading, time; threading.Thread(target=time.sleep, args=(30,)).start(); ctypes.CDLL(None).pthread_exit(None)")
	check(t, leaderExited.Start())
	t.Cleanup(func() { _ = leaderExited.Process.Kill(); _ = leaderExited.Wait() })

	stateOf := func(pid int) core.ProcStat {
		stat, running, err := core.ReadProcStat(uint32(pid))
		check(t, err)
		if !running {
			t.Fatalf("process %d is gone", pid)
		}
		return stat
	}
	for deadline := time.Now().Add(10 * time.Second); stateOf(zombie).State != 'Z' || stateOf(leaderExited.Process.Pid).State != 'Z'; {
		if time.Now().After(deadline) {
			t.Fatalf("the fixtures did not reach state Z: %+v, %+v", stateOf(zombie), stateOf(leaderExited.Process.Pid))
		}
		time.Sleep(10 * time.Millisecond)
	}

	listed, err := exec.Command("sh", "-c", liveProcessesScript).Output()
	check(t, err)
	lines := strings.Split(strings.TrimSuffix(string(listed), "\n"), "\n")
	// Keep the shell, PID 1 and the two fixtures, so the count is theirs.
	kept := []string{lines[0]}
	for _, line := range lines[1:] {
		pid, _, _ := strings.Cut(line, " ")
		switch pid {
		case lines[0], "1", strconv.Itoa(zombie), strconv.Itoa(leaderExited.Process.Pid):
			kept = append(kept, line)
		}
	}
	if len(kept) != 5 {
		t.Fatalf("listing lacks a row:\n%s", strings.Join(kept, "\n"))
	}
	live, err := liveProcesses(strings.Join(kept, "\n"))
	check(t, err)
	// PID 1 and the process whose leader exited.
	if live != 2 {
		t.Fatalf("live = %d, want 2, from\n%s", live, strings.Join(kept, "\n"))
	}
}
