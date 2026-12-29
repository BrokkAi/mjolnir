// Tests for #2161: a session's detached writer that leaves the worker's tree
// when the harness ends, and whose session marker the system will not show.

//go:build linux || darwin

package worker

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// hiddenWriterHelper is set in the environment of the test binary when it
// runs as a hidden writer: it hides its environment and stays until killed.
const hiddenWriterHelper = "MJ_TEST_HIDDEN_WRITER"

func TestSuspensionHiddenWriterHelper(t *testing.T) {
	if os.Getenv(hiddenWriterHelper) == "" {
		return
	}
	hideOwnEnvironment(t)
	time.Sleep(10 * time.Minute)
}

// startHiddenWriter starts a writer carrying sessionID's marker from a shell
// in a session of its own, as `setsid nohup writer &` from an agent's shell
// does, and returns once the writer has hidden its marker. The shell exits
// at once unless parentStays, when it stays until killed.
func startHiddenWriter(t *testing.T, sessionID string, parentStays bool) (processEntry, *exec.Cmd) {
	t.Helper()
	program, arguments := hiddenWriterCommand(t)
	quoted := make([]string, 0, len(arguments)+1)
	for _, word := range append([]string{program}, arguments...) {
		quoted = append(quoted, "'"+strings.ReplaceAll(word, "'", `'\''`)+"'")
	}
	script := strings.Join(quoted, " ") + " </dev/null >/dev/null 2>&1 & echo $!"
	if parentStays {
		script += "; exec /bin/sleep 600"
	}
	parent := exec.Command("/bin/sh", "-c", script)
	parent.Env = append(os.Environ(), hiddenWriterHelper+"=1", "MJ_SESSION_ID="+sessionID)
	parent.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatalf("start the writer's parent: %v", err)
	}
	t.Cleanup(func() {
		_ = parent.Process.Kill()
		_ = parent.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read the writer's pid: %v", err)
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32)
	if err != nil {
		t.Fatalf("read the writer's pid from %q: %v", line, err)
	}
	if !parentStays {
		if err := parent.Wait(); err != nil {
			t.Fatalf("the writer's parent failed: %v", err)
		}
	}
	writer := testSupportWaitFor("the hidden writer to start", func() processEntry {
		for {
			if entry, found, err := processTableLookup(uint32(pid)); err == nil && found && !entry.zombie && hiddenWriterReady(entry.pid) {
				return entry
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	t.Cleanup(func() { killIfStill(&writer) })
	if markedProcess(writer.pid, sessionID) {
		t.Fatalf("precondition: writer %d still shows its session marker", writer.pid)
	}
	return writer, parent
}

func killIfStill(process *processEntry) {
	if stillRunning(process) {
		_ = syscall.Kill(int(process.pid), syscall.SIGKILL)
	}
}

func stillRunning(process *processEntry) bool {
	now, found, err := processTableLookup(process.pid)
	return err == nil && found && now.isLiveInstanceOf(process)
}

// runAsWorker runs the test named by t in a child process of the test binary,
// which stands in for the worker: the drain stops every process the worker
// started. environment is added to the child's.
func runAsWorker(t *testing.T, gate string, environment ...string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1")
	command.Env = append(append(os.Environ(), gate+"=1"), environment...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	t.Logf("%s", output)
}

// The drain owns a recorded process that has left the worker's tree and
// shows no marker, as a macOS writer does once launchd adopts it, while it
// is the same process. It leaves an unrecorded process alone, and one whose
// pid was recorded with another start time.
func TestSuspendDrainStopsARecordedProcessOutsideTheWorkerTree(t *testing.T) {
	const gate = "MJ_TEST_RECORDED_OUTSIDE_TREE"
	const processes = "MJ_TEST_RECORDED_OUTSIDE_TREE_PIDS"
	if os.Getenv(gate) == "" {
		var started []processEntry
		for range 2 {
			command := exec.Command("/bin/sleep", "600")
			command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = command.Process.Kill()
				_ = command.Wait()
			})
			entry, found, err := processTableLookup(uint32(command.Process.Pid))
			if err != nil || !found {
				t.Fatalf("look up process %d: %v", command.Process.Pid, err)
			}
			started = append(started, entry)
		}
		recorded, unrelated := started[0], started[1]
		runAsWorker(t, gate, fmt.Sprintf("%s=%d,%d", processes, recorded.pid, unrelated.pid))
		if stillRunning(&recorded) {
			t.Fatalf("recorded process %d survived the drain", recorded.pid)
		}
		if !stillRunning(&unrelated) {
			t.Fatalf("the drain stopped process %d, recorded only with another start time", unrelated.pid)
		}
		return
	}
	relayTestsOwnOrphans(t)
	var entries []processEntry
	for _, field := range strings.Split(os.Getenv(processes), ",") {
		pid, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		entry, found, err := processTableLookup(uint32(pid))
		if err != nil || !found {
			t.Fatalf("look up process %d: %v", pid, err)
		}
		if entry.ppid == uint32(os.Getpid()) {
			t.Fatalf("precondition: process %d is this worker's child", pid)
		}
		entries = append(entries, entry)
	}
	recorded, unrelated := entries[0], entries[1]
	reused := unrelated
	reused.start++
	root := t.TempDir()
	id, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	capture := core.SuspendCapture{Operation: "op", Checkout: root, SkipCheckoutHolders: true}
	tree := &stopTree{members: []processEntry{recorded, reused}}
	if err := terminateSessionProcesses(root, id, &capture, drainLiveCheckout, nil, tree); err != nil {
		t.Fatal(err)
	}
}

// A1 of #2161, live: the harness's shell is still running when Suspend
// arrives and has a writer detached in a session of its own. Ending the
// harness ends the shell, so on macOS launchd adopts the writer, whose
// marker the system hides; the record taken before the harness ended still
// names it. An unrelated writer with a hidden marker survives.
func TestLiveSuspendStopsADetachedWriterReparentedOnShutdown(t *testing.T) {
	const gate = "MJ_TEST_REPARENTED_ON_SHUTDOWN"
	if os.Getenv(gate) == "" {
		other, err := core.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		unrelated, _ := startHiddenWriter(t, other, false)
		runAsWorker(t, gate)
		if !stillRunning(&unrelated) {
			t.Fatalf("the suspend stopped unrelated writer %d", unrelated.pid)
		}
		return
	}
	relayTestsOwnOrphans(t)
	root := t.TempDir()
	id, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	writer, shell := startHiddenWriter(t, id, true)
	tree := recordSessionTree()
	if tree == nil {
		t.Fatal("no record of the session's processes")
	}
	// The harness shutdown ends the shell.
	if err := shell.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = shell.Wait()
	if now, found, _ := processTableLookup(writer.pid); found {
		t.Logf("writer %d after its shell ended: parent %d, group %d, this worker %d", writer.pid, now.ppid, now.pgid, os.Getpid())
	}
	capture := core.SuspendCapture{Operation: "op", Checkout: root, SkipCheckoutHolders: true}
	if err := terminateSessionProcesses(root, id, &capture, drainLiveCheckout, nil, tree); err != nil {
		t.Fatal(err)
	}
	if stillRunning(&writer) {
		t.Fatalf("the session's detached writer %d survived the suspend", writer.pid)
	}
}
