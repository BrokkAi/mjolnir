//go:build windows

package workerbin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"golang.org/x/sys/windows"
)

func TestWindowsRunnerDispatchHelper(t *testing.T) {
	if os.Getenv("MJ_RUNNER_DISPATCH_HELPER") != "1" {
		return
	}
	args := []string{"hel.exe", "worker"}
	if os.Getenv("MJ_RUNNER_MODE") == "1" {
		args = append(args, "--hel-run")
	}
	operation := os.Getenv("MJ_TEST_OPERATION")
	if operation == "" {
		operation = "remove-pin"
	}
	os.Args = append(args, "windows-store", "--operation", operation, "--store", os.Getenv("MJ_TEST_STORE"), "--root", os.Getenv("MJ_TEST_PIN"))
	if operation == "try-link" {
		os.Args = append(os.Args, "--expected-digest", strings.Repeat("a", 64))
	}
	os.Exit(Main())
}

func TestWindowsRunnerLockHolder(t *testing.T) {
	dir := os.Getenv("MJ_TEST_RUNNER_LOCK_HOLDER")
	if dir == "" {
		return
	}
	file, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		os.Exit(2)
	}
	defer file.Close()
	ov := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ov); err != nil {
		os.Exit(3)
	}
	if err := os.WriteFile(filepath.Join(dir, "ready"), []byte("ready"), 0600); err != nil {
		os.Exit(4)
	}
	for {
		time.Sleep(time.Second)
	}
}

func TestWindowsDirectTryLinkReportsBusy(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(executable, "-test.run=^TestWindowsRunnerLockHolder$")
	holder.Env = append(os.Environ(), "MJ_TEST_RUNNER_LOCK_HOLDER="+dir)
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Process.Kill(); _ = holder.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock holder did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "-test.run=^TestWindowsRunnerDispatchHelper$")
	command.Env = append(os.Environ(), "MJ_RUNNER_DISPATCH_HELPER=1", "MJ_TEST_OPERATION=try-link", "MJ_TEST_STORE="+dir, "MJ_TEST_PIN="+filepath.Join(dir, "pin"))
	output, err := core.RunWithInput(command, nil)
	if err != nil || output.Status.ExitCode() != workerstaging.WindowsStoreBusyExitCode {
		t.Fatalf("status=%v stderr=%s err=%v", output.Status, output.Stderr, err)
	}
}

func TestWindowsRunnerDispatchRemovesPin(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, runner := range []bool{true, false} {
		t.Run(map[bool]string{true: "runner", false: "direct"}[runner], func(t *testing.T) {
			dir := t.TempDir()
			pin := filepath.Join(dir, "pin.exe")
			if err := os.WriteFile(pin, []byte("pin"), 0600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(executable, "-test.run=^TestWindowsRunnerDispatchHelper$")
			mode := "0"
			if runner {
				mode = "1"
			}
			command.Env = append(os.Environ(), "MJ_RUNNER_DISPATCH_HELPER=1", "MJ_RUNNER_MODE="+mode, "MJ_TEST_STORE="+filepath.Join(dir, "store"), "MJ_TEST_PIN="+pin)
			output, err := core.RunWithInput(command, nil)
			if err != nil || !output.Status.Success() {
				t.Fatalf("dispatch: %s %v", output.Stderr, err)
			}
			if _, err := os.Stat(pin); !os.IsNotExist(err) {
				t.Fatalf("pin still exists: %v", err)
			}
			stderr := string(output.Stderr)
			if runner && (!strings.HasPrefix(stderr, "hel-run-start\n") || !strings.HasSuffix(stderr, "hel-run-exit: 0\n")) {
				t.Fatalf("missing runner markers: %q", stderr)
			}
			if !runner && strings.Contains(stderr, "hel-run-") {
				t.Fatalf("direct command emitted markers: %q", stderr)
			}
		})
	}
}
