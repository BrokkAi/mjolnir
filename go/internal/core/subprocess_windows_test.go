//go:build windows

// Port of the Windows test in mj-core/src/subprocess.rs.

package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Hard-won: #1235: A detached Windows daemon kept its launcher's stdout pipe, so capturing `mj daemon restart` output hung until the daemon exited.
func TestSpawnDetachedChildKeepsNoStandardHandleOfItsLauncher(t *testing.T) {
	// This test binary is its own launcher: run with this variable, the test
	// detaches a long-lived child and exits, as `mj daemon restart` does,
	// while its stdout is a pipe the outer test reads.
	const launcherLog = "MJ_TEST_DETACHED_LAUNCHER_LOG"
	if log := os.Getenv(launcherLog); log != "" {
		pid, err := SpawnDetached(exec.Command("ping", "-n", "60", "127.0.0.1"), log)
		if err != nil {
			t.Fatalf("detach the long-lived child: %v", err)
		}
		fmt.Printf("detached=%d\n", pid)
		return
	}
	launcher := exec.Command(os.Args[0], "-test.run", "^TestSpawnDetachedChildKeepsNoStandardHandleOfItsLauncher$", "-test.v")
	launcher.Env = append(os.Environ(), launcherLog+"="+filepath.Join(t.TempDir(), "child.log"))
	stdout, err := launcher.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := launcher.Start(); err != nil {
		t.Fatalf("start the launcher: %v", err)
	}
	outcome := make(chan string, 1)
	failed := make(chan error, 1)
	go func() {
		output, err := io.ReadAll(stdout)
		if err != nil {
			failed <- err
			return
		}
		outcome <- string(output)
	}()
	// The detached child pings for about a minute; EOF must come first.
	var output string
	select {
	case output = <-outcome:
	case err := <-failed:
		t.Fatalf("read the launcher's output: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the pipe must reach EOF while the detached child is still running")
	}
	_ = launcher.Wait()
	var pid string
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "detached="); ok {
			pid = rest
		}
	}
	if pid == "" {
		t.Fatalf("the launcher reports its child: %s", output)
	}
	if _, err := RunWithInput(exec.Command("taskkill", "/PID", pid, "/F"), nil); err != nil {
		t.Fatalf("stop the detached child: %v", err)
	}
}

func TestCaptureWithStdoutFileReadsLargeOutputAndExitStatus(t *testing.T) {
	output, err := CaptureWithStdoutFile(context.Background(), exec.Command("powershell.exe",
		"-NoProfile", "-NonInteractive", "-Command",
		"[Console]::OpenStandardOutput().Write([Text.Encoding]::ASCII.GetBytes('o' * 262144), 0, 262144); "+
			"[Console]::OpenStandardError().Write([Text.Encoding]::ASCII.GetBytes('e' * 262144), 0, 262144); exit 23"))
	if err != nil {
		t.Fatal(err)
	}
	if code := output.Status.ExitCode(); code != 23 {
		t.Fatalf("exit code %d", code)
	}
	if !bytes.Equal(output.Stdout, bytes.Repeat([]byte{'o'}, 262144)) {
		t.Fatalf("stdout %d bytes", len(output.Stdout))
	}
	if !bytes.Equal(output.Stderr, bytes.Repeat([]byte{'e'}, 262144)) {
		t.Fatalf("stderr %d bytes", len(output.Stderr))
	}
}

// A descendant can keep the output open long after the command has ended.
func TestAGuardedCommandDoesNotWaitForADescendantThatKeepsTheOutput(t *testing.T) {
	const role = "MJ_TEST_OUTPUT_KEEPER"
	if os.Getenv(role) != "" {
		keeper := exec.Command("ping", "-n", "60", "127.0.0.1")
		keeper.Stdout = os.Stdout
		if err := keeper.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Println("command-ended")
		return
	}
	command := exec.Command(os.Args[0], "-test.run", "^TestAGuardedCommandDoesNotWaitForADescendantThatKeepsTheOutput$", "-test.v")
	command.Env = append(os.Environ(), role+"=1")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	output, err := CaptureUntilOwnerExits(ctx, command, math.MaxInt)
	if err != nil {
		t.Fatalf("the capture waited for the descendant: %v", err)
	}
	if !output.Status.Success() || !strings.Contains(string(output.Stdout), "command-ended") {
		t.Fatalf("%s: %s%s", output.Status, output.Stdout, output.Stderr)
	}
}

// subprocessTestProcessExited opens pid with synchronize access.
func subprocessTestOpen(t *testing.T, pid uint32, access uint32) windows.Handle {
	t.Helper()
	handle, err := windows.OpenProcess(access, false, pid)
	if err != nil {
		t.Fatalf("open process %d: %v", pid, err)
	}
	return handle
}

func subprocessTestWaitFile(t *testing.T, path string, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestTerminatingJobWaitsForChildAndGrandchild(t *testing.T) {
	const role, ready = "MJ_JOB_TREE_TEST_ROLE", "MJ_JOB_TREE_TEST_READY"
	const test = "^TestTerminatingJobWaitsForChildAndGrandchild$"
	if current := os.Getenv(role); current != "" {
		if current == "child" {
			readyPath := os.Getenv(ready)
			gate := strings.TrimSuffix(readyPath, filepath.Ext(readyPath)) + ".gate"
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(gate); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("job assignment did not complete")
				}
				time.Sleep(25 * time.Millisecond)
			}
			grandchild := exec.Command(os.Args[0], "-test.run", test)
			grandchild.Env = append(os.Environ(), role+"=grandchild")
			if err := grandchild.Start(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(readyPath, []byte(strconv.Itoa(grandchild.Process.Pid)), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = grandchild.Wait()
		}
		time.Sleep(60 * time.Second)
		return
	}
	directory := t.TempDir()
	readyPath := filepath.Join(directory, "ready")
	command := exec.Command(os.Args[0], "-test.run", test)
	command.Env = append(os.Environ(), role+"=child", ready+"="+readyPath)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	job, err := OwnedJobAttachChild(command.Process)
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	if err := os.WriteFile(filepath.Join(directory, "ready.gate"), []byte("ready"), 0o644); err != nil {
		t.Fatal(err)
	}
	subprocessTestWaitFile(t, readyPath, "grandchild did not start")
	contents, err := os.ReadFile(readyPath)
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := strconv.ParseUint(string(contents), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	handle := subprocessTestOpen(t, uint32(grandchild), windows.SYNCHRONIZE)
	defer windows.CloseHandle(handle)
	if err := job.TerminateAndWait(1, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if event, _ := windows.WaitForSingleObject(handle, 0); event != windows.WAIT_OBJECT_0 {
		t.Fatalf("the grandchild is still running: %d", event)
	}
	_ = command.Wait()
}

func TestSuspendedCmdChildCapturesImmediateGrandchild(t *testing.T) {
	directory := t.TempDir()
	marker := filepath.Join(directory, "grandchild.pid")
	script := filepath.Join(directory, "launch.cmd")
	body := "@echo off\r\nstart \"\" /b powershell.exe -NoProfile -NonInteractive -Command " +
		"\"Set-Content -LiteralPath ($env:MJ_JOB_GRANDCHILD_MARKER + '.tmp') -Value $PID; " +
		"Move-Item -LiteralPath ($env:MJ_JOB_GRANDCHILD_MARKER + '.tmp') -Destination $env:MJ_JOB_GRANDCHILD_MARKER; " +
		"Start-Sleep -Seconds 60\"\r\nexit /b 0\r\n"
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(script)
	command.Env = append(os.Environ(), "MJ_JOB_GRANDCHILD_MARKER="+marker)
	job, err := SpawnChildInJob(command)
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	subprocessTestWaitFile(t, marker, "grandchild did not start")
	contents, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := strconv.ParseUint(strings.TrimSpace(string(contents)), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the launcher did not exit")
	}
	process := subprocessTestOpen(t, uint32(grandchild), windows.SYNCHRONIZE)
	defer windows.CloseHandle(process)
	if err := job.TerminateAndWait(1, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if event, _ := windows.WaitForSingleObject(process, 5000); event != windows.WAIT_OBJECT_0 {
		t.Fatalf("the grandchild is still running: %d", event)
	}
}

// A detached worker must not hold an inheritable handle of its launcher: an
// SSH server's pipe would keep the SSH session open until it exits.
func TestDetachedWorkerInheritsNoHandleItIsNotGiven(t *testing.T) {
	const role = "MJ_INHERIT_TEST_ROLE"
	const test = "^TestDetachedWorkerInheritsNoHandleItIsNotGiven$"
	switch os.Getenv(role) {
	case "sleeper":
		time.Sleep(60 * time.Second)
		return
	case "launcher":
		// A job that allows breakaway, as the SSH server's does.
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
			t.Fatal(err)
		}
		current, err := windows.GetCurrentProcess()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.AssignProcessToJobObject(job, current); err != nil {
			t.Fatal(err)
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetHandleInformation(windows.Handle(writer.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(os.Args[0], "-test.run", test, "-test.v")
		command.Env = append(os.Environ(), role+"=sleeper")
		pid, _, err := SpawnDetachedWorkerWindows(command, filepath.Join(t.TempDir(), "worker.log"), false)
		if err != nil {
			t.Fatal(err)
		}
		writer.Close()
		// With the write end closed here, only a child that inherited it could
		// keep the read end from EOF.
		read := make(chan error, 1)
		go func() {
			var one [1]byte
			n, err := reader.Read(one[:])
			if n != 0 {
				err = fmt.Errorf("read %d bytes", n)
			}
			read <- err
		}()
		select {
		case err := <-read:
			if err != io.EOF {
				t.Fatalf("read = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the pipe stayed open: the worker inherited its write end")
		}
		process, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
		if err != nil {
			t.Fatalf("the worker is gone: %v", err)
		}
		event, _ := windows.WaitForSingleObject(process, 0)
		_ = windows.TerminateProcess(process, 1)
		_ = windows.CloseHandle(process)
		if event != uint32(windows.WAIT_TIMEOUT) {
			t.Fatal("the worker exited before the pipe was checked")
		}
		return
	}
	command := exec.Command(os.Args[0], "-test.run", test, "-test.v")
	command.Env = append(os.Environ(), role+"=launcher")
	output, err := RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("launcher: %s%s", output.Stdout, output.Stderr)
	}
}

func TestDetachedWorkerBreaksAwayOnlyWhenJobAllowsIt(t *testing.T) {
	const role, markerVariable = "MJ_BREAKAWAY_TEST_ROLE", "MJ_BREAKAWAY_TEST_MARKER"
	const test = "^TestDetachedWorkerBreaksAwayOnlyWhenJobAllowsIt$"
	if current := os.Getenv(role); current != "" {
		if current == "detached" {
			if err := os.WriteFile(os.Getenv(markerVariable), []byte("started"), 0o644); err != nil {
				t.Fatal(err)
			}
			return
		}
		handle, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if current == "allowed" || current == "allowed-accepting" {
			limits.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
		}
		if _, err := windows.SetInformationJobObject(handle, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
			t.Fatal(err)
		}
		process, err := windows.GetCurrentProcess()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.AssignProcessToJobObject(handle, process); err != nil {
			t.Fatal(err)
		}
		marker := os.Getenv(markerVariable)
		command := exec.Command(os.Args[0], "-test.run", test)
		command.Env = append(os.Environ(), role+"=detached")
		_, stayedInJob, err := SpawnDetachedWorkerWindows(command, strings.TrimSuffix(marker, filepath.Ext(marker))+".log",
			current == "accepted" || current == "allowed-accepting")
		if current == "denied" {
			if err == nil || !strings.Contains(err.Error(), "does not allow CREATE_BREAKAWAY_FROM_JOB") {
				t.Fatalf("err = %v", err)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			subprocessTestWaitFile(t, marker, "detached worker did not start")
			// A launcher that accepts the job stays in it only when the job
			// forbids breakaway, and says so.
			if stayedInJob != (current == "accepted") {
				t.Fatalf("stayedInJob = %v in the %s case", stayedInJob, current)
			}
		}
		// Closing this job kills the helper itself; the handle is retained
		// until process exit.
		return
	}
	directory := t.TempDir()
	for _, current := range []string{"allowed", "denied", "accepted", "allowed-accepting"} {
		command := exec.Command(os.Args[0], "-test.run", test, "-test.v")
		command.Env = append(os.Environ(), role+"="+current, markerVariable+"="+filepath.Join(directory, current))
		output, err := RunWithInput(command, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !output.Status.Success() {
			t.Fatalf("helper %s: %s%s", current, output.Stdout, output.Stderr)
		}
	}
}

// Hard-won: ae3c25b9a: a child that exited before it was assigned to its job was reported as failed ("assign child job: Access is denied")
func TestQuickChildrenAreNeverReportedAsFailed(t *testing.T) {
	const callers, commands = 48, 15
	failures := make(chan error, callers*commands)
	var group sync.WaitGroup
	for range callers {
		group.Go(func() {
			for range commands {
				output, err := Capture(t.Context(), exec.Command("hostname"))
				if err == nil && !output.Status.Success() {
					err = fmt.Errorf("status %v", output.Status)
				}
				if err != nil {
					failures <- err
				}
			}
		})
	}
	group.Wait()
	close(failures)
	if count := len(failures); count != 0 {
		t.Fatalf("%d of %d quick commands were reported as failed, first: %v", count, callers*commands, <-failures)
	}
}
