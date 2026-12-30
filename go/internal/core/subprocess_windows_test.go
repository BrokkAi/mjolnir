//go:build windows

// Port of the Windows test in mj-core/src/subprocess.rs.

package core

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

// Make an unrelated handle inheritable before spawning. Check for EOF
// while the child is still running to catch unrestricted inheritance.
func inheritableTestPipe(t *testing.T) (*os.File, func()) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	t.Cleanup(func() { _ = writer.Close() })
	if err := windows.SetHandleInformation(windows.Handle(writer.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		t.Fatal(err)
	}
	return writer, func() {
		t.Helper()
		_ = writer.Close()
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
			t.Fatal("the pipe stayed open: the child inherited its write end")
		}
	}
}

// The image fails after the startup handles have been duplicated. A leaked
// duplicate would keep the pipe open even after the caller closes its end.
func TestFailedJobStartReleasesInheritedHandles(t *testing.T) {
	command := exec.Command(filepath.Join(t.TempDir(), "missing.exe"))
	writer, checkEOF := inheritableTestPipe(t)
	command.Stdout = writer
	job, err := spawnOwnedChild(command)
	if err == nil {
		job.Close()
		_ = command.Wait()
		t.Fatal("missing program started")
	}
	if !IsProgramNotFound(err) || command.Process != nil || job != nil {
		t.Fatalf("job = %v, process = %v, start error = %v", job, command.Process, err)
	}
	if _, err := writer.Stat(); err != nil {
		t.Fatalf("caller lost its write end: %v", err)
	}
	checkEOF()
}

func TestTerminatingJobWaitsForChildAndGrandchild(t *testing.T) {
	const test = "^TestTerminatingJobWaitsForChildAndGrandchild$"
	launch := func(next, path string) *exec.Cmd {
		return exec.Command(os.Args[0], "-test.run", test, "--", next, path)
	}
	var current, path string
	if args := flag.Args(); len(args) == 2 {
		current, path = args[0], args[1]
	}
	switch current {
	case "owner":
		// The parent kills us while Capture is waiting. No cleanup can run.
		output, err := Capture(t.Context(), launch("child", path))
		t.Fatalf("capture ended early: %v, %s%s", err, output.Stdout, output.Stderr)
	case "child":
		grandchild := launch("grandchild", path)
		if err := grandchild.Start(); err != nil {
			t.Fatal(err)
		}
		pids := fmt.Sprintf("%d %d", os.Getpid(), grandchild.Process.Pid)
		if err := os.WriteFile(path+".tmp", []byte(pids), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
		_ = grandchild.Wait()
		time.Sleep(60 * time.Second)
		return
	case "grandchild":
		time.Sleep(60 * time.Second)
		return
	}

	tree := func(t *testing.T, path string) []windows.Handle {
		t.Helper()
		subprocessTestWaitFile(t, path, "grandchild did not start")
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var child, grandchild uint32
		if _, err := fmt.Sscan(string(contents), &child, &grandchild); err != nil {
			t.Fatal(err)
		}
		var handles []windows.Handle
		for _, pid := range []uint32{child, grandchild} {
			h := subprocessTestOpen(t, pid, windows.SYNCHRONIZE|windows.PROCESS_TERMINATE)
			t.Cleanup(func() {
				_ = windows.TerminateProcess(h, 1)
				_ = windows.CloseHandle(h)
			})
			if event, err := windows.WaitForSingleObject(h, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
				t.Fatalf("process %d exited before termination: %d, %v", pid, event, err)
			}
			handles = append(handles, h)
		}
		return handles
	}
	t.Run("terminate", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ready")
		command := launch("child", path)
		_, checkEOF := inheritableTestPipe(t)
		job, err := spawnOwnedChild(command)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			job.Close()
			_ = command.Wait()
		}()
		handles := tree(t, path)
		checkEOF()
		if err := job.TerminateAndWait(1, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		for _, h := range handles {
			if event, err := windows.WaitForSingleObject(h, 0); err != nil || event != windows.WAIT_OBJECT_0 {
				t.Fatalf("job member still running after TerminateAndWait: %d, %v", event, err)
			}
		}
	})
	t.Run("owner loss", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ready")
		owner := launch("owner", path)
		owner.Stdout, owner.Stderr = os.Stdout, os.Stderr
		if err := owner.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = owner.Process.Kill()
			_ = owner.Wait()
		}()
		handles := tree(t, path)
		if err := owner.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		for _, h := range handles {
			targetsAwaitExit(t, h, "job member outlived its owner")
		}
	})
}

func TestCapturePreservesWindowsLaunchOptions(t *testing.T) {
	const key = "MJ_CAPTURE_DIR"
	const alias = "alternate program"
	const test = "^TestCapturePreservesWindowsLaunchOptions$"
	args := []string{"-test.run", test, "--", "", "café 雪", "trailing slash \\", "quote\\\"here"}
	if dir := os.Getenv(key); dir != "" || flag.NArg() != 0 {
		if os.Args[0] != alias || !slices.Equal(os.Args[1:], args) {
			t.Fatalf("argv = %q", os.Args)
		}
		if cwd, err := os.Getwd(); err != nil || !strings.EqualFold(cwd, dir) {
			t.Fatalf("cwd = %q, want %q: %v", cwd, dir, err)
		}
		count := 0
		for _, entry := range os.Environ() {
			if name, _, _ := strings.Cut(entry, "="); strings.EqualFold(name, key) {
				count++
			}
		}
		if count != 1 || os.Getenv("SYSTEMROOT") == "" {
			t.Fatalf("%d entries for %s, SYSTEMROOT = %q", count, key, os.Getenv("SYSTEMROOT"))
		}
		var startup windows.StartupInfo
		if err := windows.GetStartupInfo(&startup); err != nil {
			t.Fatal(err)
		}
		if startup.Flags&windows.STARTF_USESHOWWINDOW == 0 || startup.ShowWindow != windows.SW_HIDE {
			t.Fatal("HideWindow was lost")
		}
		// CREATE_NO_WINDOW gives a console program a console without a
		// window, so a code page is set and only the window is missing.
		if window, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call(); window != 0 {
			t.Fatal("child has a console window despite CREATE_NO_WINDOW")
		}
		return
	}
	dir := filepath.Join(t.TempDir(), "working 雪")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []bool{false, true} {
		command := exec.Command(os.Args[0], args...)
		command.Args[0] = alias
		command.Dir = dir
		command.Env = []string{"", key + "=old", strings.ToLower(key) + "=" + dir}
		command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		if raw {
			command.SysProcAttr.CmdLine = windows.ComposeCommandLine(command.Args)
			command.Args = []string{"ignored", "-invalid"}
		}
		output, err := Capture(t.Context(), command)
		if err != nil || !output.Status.Success() {
			t.Fatalf("raw command line %t: %v, %s%s", raw, err, output.Stdout, output.Stderr)
		}
	}
}

func TestCmdChildCapturesImmediateGrandchild(t *testing.T) {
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
		_, checkEOF := inheritableTestPipe(t)
		command := exec.Command(os.Args[0], "-test.run", test, "-test.v")
		command.Env = append(os.Environ(), role+"=sleeper")
		pid, _, err := SpawnDetachedWorkerWindows(command, filepath.Join(t.TempDir(), "worker.log"), false)
		if err != nil {
			t.Fatal(err)
		}
		checkEOF()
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

// In a worker, a spawn that waits holds up neither the worker's other spawns,
// through either start path, nor their refusal once sealing begins (#2618).
func TestWindowsWorkerSpawnThatWaitsHoldsUpOnlySealing(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MJ_SPAWN_GATE_WORKER") == "" {
		// The gate seals for good, so a worker of its own runs the test.
		helper := exec.Command(exe, "-test.run=^TestWindowsWorkerSpawnThatWaitsHoldsUpOnlySealing$", "-test.v")
		helper.Env = append(os.Environ(), "MJ_SPAWN_GATE_WORKER=1")
		output, err := RunWithInput(helper, nil)
		if err != nil || !output.Status.Success() {
			t.Fatalf("worker: %v\n%s\n%s", err, output.Stdout, output.Stderr)
		}
		return
	}
	identity, err := CurrentWorkerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// The job owns this process; the OS closes its handle on process exit.
	if _, err := OwnedJobAssignCurrentProcessNamed(WorkerJobName(identity.Pid, fmt.Sprintf("win:%d", identity.Start))); err != nil {
		t.Fatal(err)
	}
	EnableWindowsWorkerSpawnGate()
	gate := windowsWorkerSpawns.Load()
	release, waiting := startWaitingSpawn(t, gate)

	spawn := func(inJob bool) error {
		command := exec.Command(exe, "-test.run=^$")
		var job *OwnedJob
		result := make(chan error, 1)
		go func() {
			if !inJob {
				result <- SpawnChild(command)
				return
			}
			var err error
			job, err = SpawnChildInJob(command)
			result <- err
		}()
		if err := receiveSpawnGateStep(t, result, "a worker spawn while another spawn waits"); err != nil {
			return err
		}
		// Closing the job kills what is still in it, so wait first.
		defer job.Close()
		return command.Wait()
	}
	for _, inJob := range []bool{false, true} {
		if err := spawn(inJob); err != nil {
			t.Fatalf("spawn (in its own job: %v): %v", inJob, err)
		}
	}

	sealed := make(chan struct{})
	go func() {
		SealWindowsWorkerSpawns()
		close(sealed)
	}()
	deadline := time.Now().Add(spawnGateWait)
	for !spawnGateIsSealed(gate) {
		if time.Now().After(deadline) {
			t.Fatal("sealing did not close admission while a spawn waits")
		}
		time.Sleep(time.Millisecond)
	}
	for _, inJob := range []bool{false, true} {
		if err := spawn(inJob); err == nil {
			t.Fatalf("a spawn (in its own job: %v) started after sealing began", inJob)
		}
	}
	select {
	case <-sealed:
		t.Fatal("sealing returned before the admitted spawn did")
	default:
	}
	release()
	if err := receiveSpawnGateStep(t, waiting, "the admitted spawn"); err != nil {
		t.Fatal(err)
	}
	receiveSpawnGateStep(t, sealed, "sealing after the admitted spawn returned")
}
