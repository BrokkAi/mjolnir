//go:build windows

// Port of the Windows test of mj-core/src/targets.rs's pollable_pipe.

package core

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Hard-won: 88b69fb: a preserved descendant held Windows output readers after cancellation.
func TestWindowsCancelledCommandDrainsLargeOutputWithPreservedDescendant(t *testing.T) {
	const role = "MJ_TEST_PRESERVED_PIPE_ROLE"
	const pidFile = "MJ_TEST_PRESERVED_PIPE_PID"
	const readyFile = "MJ_TEST_PRESERVED_PIPE_READY"
	self := []string{"-test.run=^TestWindowsCancelledCommandDrainsLargeOutputWithPreservedDescendant$", "-test.v"}
	switch os.Getenv(role) {
	case "descendant":
		os.Stdout.Write(bytes.Repeat([]byte("x"), 128*1024))
		os.Stdout.Sync()
		if err := os.WriteFile(os.Getenv(readyFile), []byte("ready"), 0o666); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		return
	case "leader":
		child := exec.Command(os.Args[0], self...)
		child.Env = append(os.Environ(), role+"=descendant")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := SpawnChild(child); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv(pidFile), []byte(strconv.Itoa(child.Process.Pid)), 0o666); err != nil {
			t.Fatal(err)
		}
		_ = child.Wait()
		return
	}

	// The test owns the intentionally preserved process even if an
	// assertion fails. Waiting on its handle observes termination.
	terminate := func(handle windows.Handle) {
		if err := windows.TerminateProcess(handle, 1); err != nil {
			if event, _ := windows.WaitForSingleObject(handle, 0); event != windows.WAIT_OBJECT_0 {
				t.Logf("could not terminate test descendant: %v", err)
			}
		}
		if event, _ := windows.WaitForSingleObject(handle, 5000); event != windows.WAIT_OBJECT_0 {
			t.Log("test descendant did not terminate")
		}
		windows.CloseHandle(handle)
	}
	directory := t.TempDir()
	pidPath := filepath.Join(directory, "pid")
	readyPath := filepath.Join(directory, "ready")
	command := NewCommandSpec(os.Args[0], self).PreserveChildrenOnCancel()
	command.Env[role] = "leader"
	command.Env[pidFile] = pidPath
	command.Env[readyFile] = readyPath
	cancelled := new(atomic.Bool)
	executor := NewCancellableProcessExecutor(cancelled)
	type result struct {
		output CommandOutput
		err    error
	}
	results := make(chan result, 1)
	go func() {
		output, err := executor.Execute(&command)
		results <- result{output, err}
	}()
	descendantOwned := false
	// The leader may have published the child before the test could take
	// its handle, including on an early failure.
	defer func() {
		cancelled.Store(true)
		if !descendantOwned {
			if text, err := os.ReadFile(pidPath); err == nil {
				if pid, err := strconv.ParseUint(string(text), 10, 32); err == nil {
					if handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
						terminate(handle)
					}
				}
			}
		}
		<-results
	}()
	deadline := time.Now().Add(10 * time.Second)
	var pid uint64
	for {
		if text, err := os.ReadFile(pidPath); err == nil {
			if value, err := strconv.ParseUint(string(text), 10, 32); err == nil {
				pid = value
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("descendant did not start")
		}
		time.Sleep(25 * time.Millisecond)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatalf("open descendant: %v", err)
	}
	descendantOwned = true
	released := false
	defer func() {
		if !released {
			terminate(handle)
		}
	}()
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("descendant did not finish writing output")
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancelled.Store(true)
	var finished result
	select {
	case finished = <-results:
		results <- finished
	case <-time.After(10 * time.Second):
		// Close the inherited pipe before joining the failed command.
		released = true
		terminate(handle)
		t.Fatal("cancelled command did not release its output readers")
	}
	if finished.err == nil || !strings.Contains(finished.err.Error(), "operation cancelled") {
		t.Fatalf("error %v", finished.err)
	}
	if event, _ := windows.WaitForSingleObject(handle, 0); event != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("the preserved descendant ended: %d", event)
	}
	released = true
	terminate(handle)
}
