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
	// start runs a fixture and returns the PID its first output line names.
	start := func(name string, args ...string) (*exec.Cmd, int) {
		t.Helper()
		command := exec.Command(name, args...)
		command.Stderr = os.Stderr
		output, err := command.StdoutPipe()
		check(t, err)
		check(t, command.Start())
		t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
		line, err := bufio.NewReader(output).ReadString('\n')
		check(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		check(t, err)
		return command, pid
	}
	const setName = "import ctypes, os, sys, threading, time; name = lambda text: ctypes.CDLL(None).prctl(15, text, 0, 0, 0); "
	// The shell's child ends, and the sleep that replaces the shell never
	// reaps it.
	_, zombie := start("sh", "-c", "sleep 0 & echo $!; exec sleep 30")
	// The same, for a child whose name holds a newline.
	_, namedZombie := start("python3", "-I", "-c", setName+
		"pid = os.fork()\nif pid == 0:\n    name(b'z\\n1 S 2'); os._exit(0)\nprint(pid, flush=True); os.execvp('sleep', ['sleep', '30'])")
	// The main thread exits alone; ctypes releases the GIL around the call.
	_, leaderExited := start("python3", "-I", "-c", setName+
		"threading.Thread(target=time.sleep, args=(30,)).start(); print(os.getpid(), flush=True); ctypes.CDLL(None).pthread_exit(None)")
	// A live process whose name reads, cut at its newline, as a dead one.
	_, namedLive := start("python3", "-I", "-c", setName+
		"name(b'a\\n) X'); print(os.getpid(), flush=True); time.sleep(30)")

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
