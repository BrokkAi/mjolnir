//go:build unix

// Port of the Unix tests in mj-cli/src/daemon/wait_exit.rs.
//
// These need Unix file locks and file identity: a child inherits the
// waiter's lock, and the waiter notices that its open lock file was unlinked
// or replaced. A Windows lock is not inherited, an open file cannot be
// replaced, and lockFileMatchesPath compares only existence there
// (daemon_wait_exit_windows.go), so a Windows version needs its own tests.

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWaiterRecordsNewDaemonLogAndExcludesPreexistingPidLog(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_WAITER_LOG_RECORD") {
		return
	}
	layout := core.CurrentDataLayout()
	check(t, os.MkdirAll(layout.LogsDir(), 0o755))
	old := "mj-daemon-20990101T000000.000Z-42.log"
	check(t, os.WriteFile(filepath.Join(layout.LogsDir(), old), []byte("old"), 0o644))
	prior := client.ExistingDaemonLogNames(layout.Root())
	if got := launchLogFile(layout.Root(), nil, 42, time.Now().UTC(), prior); got != nil {
		t.Fatalf("a log that existed before the launch was recorded: %q", *got)
	}
	id := strings.Repeat("a", 64)
	sidecar, err := json.Marshal(core.DaemonLaunch{Pid: 42, LaunchID: id, LogFile: &old})
	check(t, err)
	check(t, os.WriteFile(layout.DaemonLaunchSidecar(), sidecar, 0o644))
	if got := launchLogFile(layout.Root(), &id, 99, time.Now().UTC(), prior); got == nil || *got != old {
		t.Fatalf("the sidecar's log was not recorded: %v", got)
	}
	unrelated := strings.Repeat("b", 64)
	if got := launchLogFile(layout.Root(), &unrelated, 42, time.Now().UTC(), prior); got != nil {
		t.Fatalf("another launch's sidecar was used: %q", *got)
	}
	check(t, os.Remove(layout.DaemonLaunchSidecar()))
	check(t, waitExitRun(daemonWaitExitArgs{
		exitDir: layout.DaemonExitsDir(),
		command: []string{
			"/bin/sh",
			"-c",
			"printf log > \"$1/mj-daemon-20990101T000000.000Z-$$.log\"; exit 4",
			"sh",
			layout.LogsDir(),
		},
	}))
	entries, err := os.ReadDir(layout.DaemonExitsDir())
	check(t, err)
	if len(entries) != 1 {
		t.Fatalf("%d exit records", len(entries))
	}
	record, err := core.ReadDaemonExitRecord(filepath.Join(layout.DaemonExitsDir(), entries[0].Name()))
	check(t, err)
	if record.ExitCode == nil || *record.ExitCode != 4 {
		t.Fatalf("exit code %v", record.ExitCode)
	}
	want := fmt.Sprintf("mj-daemon-20990101T000000.000Z-%d.log", record.Pid)
	if record.LogFile == nil || *record.LogFile != want {
		t.Fatalf("log file %v, want %q", record.LogFile, want)
	}
}

func TestWaiterLockLivesUntilExitAndIsNotInheritedByChild(t *testing.T) {
	const child = "MJ_TEST_WAITER_LOCK_LIFETIME"
	id := strings.Repeat("c", 64)
	if root, ok := os.LookupEnv(child); ok {
		check(t, waitExitRun(daemonWaitExitArgs{
			exitDir:  filepath.Join(root, "daemon-exits"),
			launchID: &id,
			command: []string{
				"/bin/sh",
				"-c",
				"/bin/sh -c 'echo $$ > \"$MJ_TEST_WAITER_LOCK_LIFETIME/grandchild.pid\"; exec /bin/sleep 60' </dev/null >/dev/null 2>&1 & exit 0",
			},
		}))
		check(t, os.WriteFile(filepath.Join(root, "run-returned"), []byte("ready"), 0o644))
		for {
			time.Sleep(time.Hour)
		}
	}

	directory := t.TempDir()
	layout := core.DataLayoutAt(directory)
	check(t, os.MkdirAll(layout.DaemonLaunchesDir(), 0o755))
	path := layout.DaemonLaunchWaiterLock(id)
	created, err := os.Create(path)
	check(t, err)
	check(t, created.Close())
	executable, err := os.Executable()
	check(t, err)
	command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
	command.Env = append(os.Environ(), child+"="+directory)
	check(t, command.Start())
	grandchildPID := filepath.Join(directory, "grandchild.pid")
	waiterExited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(waiterExited)
	}()
	defer func() {
		_ = command.Process.Kill()
		<-waiterExited
		if text, err := os.ReadFile(grandchildPID); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				for range 200 {
					if !client.ProcessIsAlive(uint32(pid)) {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		}
	}()
	readGrandchild := func() (uint32, bool) {
		text, err := os.ReadFile(grandchildPID)
		if err != nil {
			return 0, false
		}
		pid, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
		return uint32(pid), err == nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, returned := os.Stat(filepath.Join(directory, "run-returned"))
		if _, known := readGrandchild(); returned == nil && known {
			break
		}
		select {
		case <-waiterExited:
			t.Fatal("waiter exited early")
		default:
		}
		if !time.Now().Before(deadline) {
			t.Fatal("waiter fixture did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	grandchild, _ := readGrandchild()
	if !client.ProcessIsAlive(grandchild) {
		t.Fatal("the daemon child is not running")
	}
	probe, err := os.OpenFile(path, os.O_RDWR, 0)
	check(t, err)
	defer probe.Close()
	locked, err := core.TryLockFile(probe, false)
	check(t, err)
	if locked {
		t.Fatal("the waiter does not hold its lock")
	}
	check(t, command.Process.Kill())
	<-waiterExited
	if !client.ProcessIsAlive(grandchild) {
		t.Fatal("the daemon child ended with the waiter")
	}
	locked, err = core.TryLockFile(probe, false)
	check(t, err)
	if !locked {
		t.Fatal("daemon child retained the waiter lock")
	}
	check(t, core.NewFileLock(probe).Release())
}

func TestWaiterDoesNotSpawnAfterItsOpenLockIsUnlinkedOrReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "waiter.lock")
	file, err := os.Create(path)
	check(t, err)
	defer file.Close()
	unlock := func() {
		t.Helper()
		check(t, core.UnlockFile(file))
	}
	matches, err := lockFileMatchesPath(file, path)
	check(t, err)
	if !matches {
		t.Fatal("a file at its path does not match it")
	}
	observation, err := waiterStartObservation(file, path)
	check(t, err)
	if observation != core.WaiterStartAcquired {
		t.Fatalf("observation %v", observation)
	}
	unlock()

	check(t, os.Remove(path))
	matches, err = lockFileMatchesPath(file, path)
	check(t, err)
	if matches {
		t.Fatal("an unlinked file matches its path")
	}
	missing, err := waiterStartObservation(file, path)
	check(t, err)
	if missing != core.WaiterStartMissing {
		t.Fatalf("observation %v", missing)
	}
	if core.WaiterAtStart(missing) != core.WaiterDecisionExit {
		t.Fatal("a waiter whose lock was unlinked spawned")
	}
	unlock()

	created, err := os.Create(path)
	check(t, err)
	check(t, created.Close())
	matches, err = lockFileMatchesPath(file, path)
	check(t, err)
	if matches {
		t.Fatal("a replaced file matches its path")
	}
	replaced, err := waiterStartObservation(file, path)
	check(t, err)
	if replaced != core.WaiterStartMissing {
		t.Fatalf("observation %v", replaced)
	}
	if core.WaiterAtStart(replaced) != core.WaiterDecisionExit {
		t.Fatal("a waiter whose lock was replaced spawned")
	}
	unlock()
}

func TestServiceWaiterDropsManagerEnvironmentNotInLaunch(t *testing.T) {
	const child = "MJ_TEST_WAITER_CLEAN_ENV"
	if root, ok := os.LookupEnv(child); ok {
		check(t, waitExitRun(daemonWaitExitArgs{
			exitDir:          filepath.Join(root, "daemon-exits"),
			cleanEnvironment: true,
			keepEnv:          []string{"HOME"},
			command: []string{
				"/bin/sh",
				"-c",
				"test -z \"${CLAUDE_CONFIG_DIR+x}\" && test \"$HOME\" = \"$1\" || exit 42",
				"sh",
				root,
			},
		}))
		entries, err := os.ReadDir(filepath.Join(root, "daemon-exits"))
		if err == nil && len(entries) > 0 {
			t.Fatal("the waiter recorded an exit of a daemon that ended normally")
		}
		return
	}
	directory := t.TempDir()
	executable, err := os.Executable()
	check(t, err)
	command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
	command.Env = []string{
		child + "=" + directory,
		"HOME=" + directory,
		"CLAUDE_CONFIG_DIR=/manager/real-profile",
	}
	output, err := core.RunWithInput(command, nil)
	check(t, err)
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
}
