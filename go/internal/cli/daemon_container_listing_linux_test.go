package cli

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The listing script runs under a real shell against the kernel's process
// files. A process that ended but was never reaped is not live; one whose
// leader thread exited while another thread still runs is. A command name
// may hold a newline, and neither a live process nor a zombie may be misread
// for it.
func TestContainerListingScriptTellsAnEndedProcessFromOneWhoseLeaderExited(t *testing.T) {
	// start runs a Python fixture and returns the PID its first output line
	// names. Each fixture runs until its input closes, and a fixture that
	// made a zombie reaps it then, so none outlives the test even where PID 1
	// reaps nothing.
	start := func(script string) int {
		t.Helper()
		command := exec.Command("python3", "-I", "-c",
			"import ctypes, os, sys, threading\n"+
				"name = lambda text: ctypes.CDLL(None).prctl(15, text, 0, 0, 0)\n"+script)
		command.Stderr = os.Stderr
		input, err := command.StdinPipe()
		check(t, err)
		output, err := command.StdoutPipe()
		check(t, err)
		check(t, command.Start())
		t.Cleanup(func() {
			_ = input.Close()
			exited := make(chan error, 1)
			go func() { exited <- command.Wait() }()
			select {
			case err := <-exited:
				if err != nil {
					t.Errorf("fixture %d: %v", command.Process.Pid, err)
				}
			// Far longer than a fixture needs to reap its child and exit.
			case <-time.After(10 * time.Second):
				_ = command.Process.Kill()
				t.Errorf("fixture %d did not exit when its input closed (killed: %v)", command.Process.Pid, <-exited)
			}
		})
		line, err := bufio.NewReader(output).ReadString('\n')
		check(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		check(t, err)
		return pid
	}
	// zombieOf forks a child that renames itself to name and ends; the parent
	// reaps it only once its input closes.
	zombieOf := func(name string) int {
		return start("pid = os.fork()\n" +
			"if pid == 0:\n    name(" + name + "); os._exit(0)\n" +
			"print(pid, flush=True); sys.stdin.read(); os.waitpid(pid, 0)")
	}
	zombie := zombieOf("b'zombie'")
	namedZombie := zombieOf("b'z\\n1 S 2'")
	// The main thread exits alone, and the other ends the process once its
	// input closes. ctypes releases the GIL around the call.
	leaderExited := start("threading.Thread(target=lambda: (sys.stdin.read(), os._exit(0))).start()\n" +
		"print(os.getpid(), flush=True); ctypes.CDLL(None).pthread_exit(None)")
	// A live process whose name reads, cut at its newline, as a dead one.
	namedLive := start("name(b'a\\n) X'); print(os.getpid(), flush=True); sys.stdin.read()")

	stateOf := func(pid int) core.ProcStat {
		stat, running, err := core.ReadProcStat(uint32(pid))
		check(t, err)
		if !running {
			t.Fatalf("process %d is gone", pid)
		}
		return stat
	}
	for deadline := time.Now().Add(10 * time.Second); stateOf(zombie).State != 'Z' ||
		stateOf(namedZombie).State != 'Z' || stateOf(leaderExited).State != 'Z'; {
		if time.Now().After(deadline) {
			t.Fatalf("the fixtures did not reach state Z: %+v, %+v, %+v",
				stateOf(zombie), stateOf(namedZombie), stateOf(leaderExited))
		}
		time.Sleep(10 * time.Millisecond)
	}

	listed, err := exec.Command("sh", "-c", liveProcessesScript).Output()
	check(t, err)
	lines := strings.Split(strings.TrimSuffix(string(listed), "\n"), "\n")
	// Keep the shell, PID 1 and the fixtures, so the count is theirs.
	kept := []string{lines[0]}
	for _, line := range lines[1:] {
		pid, _, _ := strings.Cut(line, " ")
		switch pid {
		case lines[0], "1", strconv.Itoa(zombie), strconv.Itoa(namedZombie),
			strconv.Itoa(leaderExited), strconv.Itoa(namedLive):
			kept = append(kept, line)
		}
	}
	listing := strings.Join(kept, "\n")
	if len(kept) != 7 {
		t.Fatalf("listing has other rows than one for each process:\n%s", listing)
	}
	live, err := liveProcesses(listing)
	check(t, err)
	// PID 1, the process whose leader exited and the one with the odd name.
	if live != 3 {
		t.Fatalf("live = %d, want 3, from\n%s", live, listing)
	}
}
