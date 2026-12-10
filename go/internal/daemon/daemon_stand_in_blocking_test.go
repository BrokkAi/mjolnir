package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A blocking stand-in plays a command that hangs: this test binary, copied
// under the name of a program the code under test starts (a `podman` it
// finds on PATH, an OpenSSH ProxyCommand). It writes more than a pipe buffer
// to its standard error, which the command's reader must drain, starts a
// child of its own that holds its standard output and error, records both
// process ids, and waits for the child, which sleeps for ten minutes. A test
// that cancels the command then checks that neither process outlived it,
// which only holds when the cancellation stops the command's whole process
// tree: its process group on Unix, its job object on Windows.
//
// It is this test binary rather than a shell script so that the ids it
// records are the operating system's on every host: the `$$` of Git for
// Windows' shell is an MSYS process id, which names no Windows process.
const (
	// blockingStandInMarker is the file beside a blocking stand-in that
	// names the directory it records its processes in.
	blockingStandInMarker = ".blocking-stand-in"
	// blockingStandInChild is the argument that runs the stand-in's child.
	blockingStandInChild = "--blocking-stand-in-child"
	// blockingStandInStarted is the file in that directory that lists the
	// stand-in's process id and its child's, one per line.
	blockingStandInStarted = "started"
)

func init() {
	executable, err := os.Executable()
	if err != nil {
		return
	}
	directory, err := os.ReadFile(strings.TrimSuffix(executable, ".exe") + blockingStandInMarker)
	if err != nil {
		return
	}
	if err := runBlockingStandIn(executable, string(directory)); err != nil {
		fmt.Fprintf(os.Stderr, "blocking stand-in: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runBlockingStandIn(executable, directory string) error {
	if len(os.Args) > 1 && os.Args[1] == blockingStandInChild {
		time.Sleep(10 * time.Minute)
		return nil
	}
	if _, err := os.Stderr.Write(make([]byte, 128<<10)); err != nil {
		return fmt.Errorf("write to standard error: %w", err)
	}
	child := exec.Command(executable, blockingStandInChild)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := core.SpawnChild(child); err != nil {
		return fmt.Errorf("start the child: %w", err)
	}
	// Renamed into place whole, so a reader never sees half the list.
	started := filepath.Join(directory, blockingStandInStarted)
	list := fmt.Sprintf("%d\n%d\n", os.Getpid(), child.Process.Pid)
	if err := os.WriteFile(started+".tmp", []byte(list), 0o666); err != nil {
		return err
	}
	if err := os.Rename(started+".tmp", started); err != nil {
		return err
	}
	if err := child.Wait(); err != nil {
		return fmt.Errorf("the child: %w", err)
	}
	return nil
}

// installBlockingStandIn copies this test binary into directory as the
// program name, a blocking stand-in that records its processes in state, and
// returns its path. A stand-in process that is still running when the test
// ends, which a failing test leaves, is killed then, before the test's
// directories are removed.
func installBlockingStandIn(t *testing.T, directory, name, state string) string {
	t.Helper()
	program := filepath.Join(directory, name)
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	if err := copyTestBinary(program); err != nil {
		t.Fatalf("install the blocking stand-in %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(directory, name+blockingStandInMarker), []byte(state), 0o666); err != nil {
		t.Fatalf("point the blocking stand-in %s at %s: %v", name, state, err)
	}
	t.Cleanup(func() {
		processes, _ := blockingStandInProcesses(t, state)
		for _, pid := range processes {
			if !client.ProcessIsAlive(pid) {
				continue
			}
			if process, err := os.FindProcess(int(pid)); err == nil {
				_ = process.Kill()
			}
		}
	})
	return program
}

// blockingStandInProcesses is the process ids a blocking stand-in that
// records in state has written, the stand-in's own first; false until it has
// started its child.
func blockingStandInProcesses(t *testing.T, state string) ([]uint32, bool) {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(state, blockingStandInStarted))
	if err != nil {
		return nil, false
	}
	var processes []uint32
	for _, line := range strings.Fields(string(text)) {
		pid, err := strconv.ParseUint(line, 10, 32)
		if err != nil {
			t.Fatalf("the blocking stand-in recorded %q", text)
		}
		processes = append(processes, uint32(pid))
	}
	return processes, true
}

// blockingStandInSurvivor is the first of processes still running once limit
// has passed, or zero when every one has exited.
func blockingStandInSurvivor(processes []uint32, limit time.Duration) uint32 {
	deadline := time.Now().Add(limit)
	for {
		survivor := uint32(0)
		for _, pid := range processes {
			if client.ProcessIsAlive(pid) {
				survivor = pid
				break
			}
		}
		if survivor == 0 || time.Now().After(deadline) {
			return survivor
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// proxyCommandProgram spells program as an OpenSSH ProxyCommand that runs it
// alone. OpenSSH on Unix and in Git for Windows runs a ProxyCommand with a
// POSIX shell; Windows' own OpenSSH starts it as a Windows command line,
// where a POSIX quote is not one. A slash path that needs no quoting reads
// the same to both, so on Windows a path that would need quoting is refused.
func proxyCommandProgram(t *testing.T, program string) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return core.PosixQuote(program)
	}
	word := filepath.ToSlash(program)
	if strings.ContainsFunc(word, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("/:._~-", r))
	}) {
		t.Fatalf("the ProxyCommand %q would need quoting, which a POSIX shell and Windows read differently", word)
	}
	return word
}
