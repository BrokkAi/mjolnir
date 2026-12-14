//go:build unix

// Port of the `#[cfg(unix)]` tests of mj-cli/tests/daemon_startup.rs that
// signal or stop daemon processes (the exit waiter, SIGSTOP, process groups).

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/cli"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func sendSignal(t testing.TB, pid int, number syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(pid, number); err != nil {
		t.Fatalf("signal %d of %d: %v", number, pid, err)
	}
}

// Hard-won: #1644: a daemon disappeared without its OS exit status being captured.
func TestDaemonWaiterRecordsSigkillAndSuccessorReportsItOnce(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	previous := startHostDaemon(t, storage)
	waiterPID := daemonWaiterPID(t, previous.Pid)
	launch := readDaemonLaunch(t, core.DataLayoutAt(data).DaemonLaunchSidecar())
	if launch.Pid != previous.Pid {
		t.Fatalf("the launch sidecar names daemon %d, want %d", launch.Pid, previous.Pid)
	}
	if !client.ProcessIsAlive(waiterPID) {
		t.Fatal("the waiter is not running")
	}
	previousLog := daemonDiagnosticLog(t, data, previous.Pid)

	sendSignal(t, int(previous.Pid), syscall.SIGKILL)
	path := filepath.Join(core.DaemonExitsDir(data), "launch-"+launch.LaunchID+".json")
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(waiterPID) }, "the waiter lingered after the daemon was killed")
	record, err := core.ReadDaemonExitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if record.Pid != previous.Pid {
		t.Fatalf("record pid %d, want %d", record.Pid, previous.Pid)
	}
	if record.WaiterPid == nil || *record.WaiterPid != waiterPID {
		t.Fatalf("record waiter pid %v, want %d", record.WaiterPid, waiterPID)
	}
	if record.LaunchID == nil || *record.LaunchID != launch.LaunchID {
		t.Fatalf("record launch id %v, want %s", record.LaunchID, launch.LaunchID)
	}
	if record.ExitCode != nil {
		t.Fatalf("record exit code %d, want none", *record.ExitCode)
	}
	if record.Signal == nil || *record.Signal != int32(syscall.SIGKILL) {
		t.Fatalf("record signal %v, want SIGKILL", record.Signal)
	}
	if record.SignalName == nil || *record.SignalName != "SIGKILL" {
		t.Fatalf("record signal name %v, want SIGKILL", record.SignalName)
	}
	if record.CoreDumped == nil || *record.CoreDumped {
		t.Fatalf("record core dumped %v, want false", record.CoreDumped)
	}

	successor := startHostDaemon(t, storage)
	logText, err := os.ReadFile(daemonDiagnosticLog(t, data, successor.Pid))
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	for _, line := range strings.Split(string(logText), "\n") {
		if strings.Contains(line, "terminated by signal SIGKILL (9)") {
			warnings = append(warnings, line)
		}
	}
	if len(warnings) != 1 {
		t.Fatalf("%d warnings, want 1: %s", len(warnings), logText)
	}
	for _, field := range []string{"WARN", "signal=9", `signal_name="SIGKILL"`, "core_dumped=false"} {
		if !strings.Contains(warnings[0], field) {
			t.Fatalf("missing %s: %s", field, warnings[0])
		}
	}
	archivedName, ok := core.CrashedDaemonLogName(filepath.Base(previousLog), &launch.LaunchID)
	if !ok {
		t.Fatalf("%s has no crashed name", previousLog)
	}
	archivedLog := filepath.Join(filepath.Dir(previousLog), archivedName)
	if exists(previousLog) {
		t.Fatal("the crashed daemon's log kept its name")
	}
	if !exists(archivedLog) {
		t.Fatal("the crashed daemon's log was not archived")
	}
	if exists(path) {
		t.Fatal("the exit record was reported more than once")
	}
}

func assertStopWaitsForWaiter(t *testing.T, storage *daemonStorage, daemonPID, waiterPID uint32) {
	t.Helper()
	sendSignal(t, int(waiterPID), syscall.SIGSTOP)
	// This is the waiter started by this isolated test.
	resumed := false
	resume := func() {
		if !resumed {
			resumed = true
			_ = syscall.Kill(int(waiterPID), syscall.SIGCONT)
		}
	}
	defer resume()
	logPath := filepath.Join(storage.path(), "stop-client.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	stopCommand := upgradeCommand(t, storage, "daemon", "stop")
	stopCommand.Stderr = logFile
	stop := spawn(t, stopCommand)
	deadline := time.Now().Add(20 * time.Second)
	for {
		output, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(output), "waiting for the daemon exit waiter") {
			break
		}
		if stop.tryWait() != nil {
			t.Fatalf("stop exited before waiting: %s", output)
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("stop never reported waiting: %s", output)
		}
		time.Sleep(time.Millisecond)
	}
	if client.ProcessIsAlive(daemonPID) {
		t.Fatal("the daemon is still alive while stop waits for its waiter")
	}
	if stop.tryWait() != nil {
		t.Fatal("stop returned before its waiter exited")
	}
	resume()
	deadline = time.Now().Add(20 * time.Second)
	for client.ProcessIsAlive(waiterPID) {
		if !time.Now().Before(deadline) {
			t.Fatal("waiter did not exit")
		}
		time.Sleep(time.Millisecond)
	}
	status := stop.wait()
	if !status.Success() {
		output, _ := os.ReadFile(logPath)
		t.Fatalf("%s", output)
	}
}

func TestDaemonStartupDoesNotWaitForPreviousExitWaiter(t *testing.T) {
	t.Parallel()
	assertDaemonStartupDoesNotWaitForPreviousExitWaiter(t, false)
}

func TestDaemonStartupHostFallbackDoesNotWaitForPreviousExitWaiter(t *testing.T) {
	t.Parallel()
	assertDaemonStartupDoesNotWaitForPreviousExitWaiter(t, true)
}

func assertDaemonStartupDoesNotWaitForPreviousExitWaiter(t *testing.T, fallback bool) {
	t.Helper()
	storage := upgradeStorage(t)
	previous := startHostDaemon(t, storage)
	launch := readDaemonLaunch(t, filepath.Join(storage.path(), "data/daemon-launch"))
	waiter := daemonWaiterPID(t, previous.Pid)
	sendSignal(t, int(waiter), syscall.SIGSTOP)
	// The test created this waiter in its isolated instance.
	t.Cleanup(func() { _ = syscall.Kill(int(waiter), syscall.SIGCONT) })
	resumed := false
	resume := func() {
		if !resumed {
			resumed = true
			_ = syscall.Kill(int(waiter), syscall.SIGCONT)
		}
	}
	sendSignal(t, int(previous.Pid), syscall.SIGKILL)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(previous.Pid) }, "old daemon did not exit")
	logPath := filepath.Join(storage.path(), "successor-client.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	command := upgradeCommand(t, storage)
	if fallback {
		if err := os.WriteFile(filepath.Join(storage.path(), "config/config.toml"),
			[]byte("version = 1\n[phone]\nenabled = false\n[daemon]\nruntime = \"podman\"\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(storage.path(), "fake-bin")
		if err := os.Mkdir(bin, 0o777); err != nil {
			t.Fatal(err)
		}
		core.InstallFakeCommand(bin, "podman", "exit 1")
		setEnv(command, "PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	setEnv(command, "XDG_RUNTIME_DIR", storage.path())
	command.Args = append(command.Args, "daemon", "endpoint", "--json")
	command.Stderr = logFile
	successor := spawn(t, command)
	deadline := time.Now().Add(20 * time.Second)
	var status *os.ProcessState
	for status = successor.tryWait(); status == nil; status = successor.tryWait() {
		if !time.Now().Before(deadline) {
			output, _ := os.ReadFile(logPath)
			t.Fatalf("successor waited for old waiter: %s", output)
		}
		time.Sleep(time.Millisecond)
	}
	if !status.Success() {
		output, _ := os.ReadFile(logPath)
		t.Fatalf("%s", output)
	}
	if !client.ProcessIsAlive(waiter) {
		t.Fatal("old waiter should remain paused")
	}
	metadata := readDaemonMetadata(t, filepath.Join(storage.path(), "data/daemon.json"))
	if metadata.Pid == previous.Pid {
		t.Fatal("the successor did not replace the killed daemon")
	}
	resume()
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(waiter) }, "old waiter did not finish")
	exit := filepath.Join(storage.path(), "data/daemon-exits", "launch-"+launch.LaunchID+".json")
	record, err := core.ReadDaemonExitRecord(exit)
	if err != nil {
		t.Fatal(err)
	}
	if record.LaunchID == nil || *record.LaunchID != launch.LaunchID {
		t.Fatalf("record launch id %v, want %s", record.LaunchID, launch.LaunchID)
	}
	stopped, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-successor.log"))
	if !stopped.Success() {
		t.Fatal(output)
	}
	if fallback {
		if err := os.WriteFile(filepath.Join(storage.path(), "config/config.toml"),
			[]byte("version = 1\n[phone]\nenabled = false\n"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	next := startHostDaemon(t, storage)
	logText, err := os.ReadFile(daemonDiagnosticLog(t, filepath.Join(storage.path(), "data"), next.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logText), launch.LaunchID) {
		t.Fatalf("late exit was not attributed to its launch: %s", logText)
	}
	if exists(exit) {
		t.Fatal("the late exit record was not consumed")
	}
}

func TestDaemonStartupWithoutLaunchIDKeepsManualLaunchCompatible(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	daemon := spawn(t, upgradeCommand(t, storage, "daemon-run"))
	waitForManualDaemonReady(t, func() bool { return exists(filepath.Join(data, "daemon.json")) }, "manual daemon did not publish metadata")
	if exists(filepath.Join(data, "daemon-launches")) {
		t.Fatal("a manual daemon created launch state")
	}
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "endpoint", "--json"),
		filepath.Join(storage.path(), "manual-endpoint.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "manual-stop.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if !daemon.wait().Success() {
		t.Fatal("the manual daemon did not exit cleanly")
	}
}

func TestDaemonStartupKeepsAnotherLiveWaiterWithoutBlocking(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	layout := core.DataLayoutAt(data)
	if err := os.MkdirAll(layout.DaemonLaunchesDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("b", 64)
	waiterPath := layout.DaemonLaunchWaiterLock(id)
	created, err := os.Create(waiterPath)
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	marker := filepath.Join(storage.path(), "old-waiter-child")
	command := upgradeCommand(t, storage, "daemon-wait-exit", "--exit-dir", filepath.Join(data, "daemon-exits"),
		"--launch-id", id, "--", "/bin/sh", "-c", `printf '%s' "$$" > "$1"; exec /bin/sleep 120`, "old-waiter", marker)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	old := spawn(t, command)
	// The test created this process group for the fixture.
	t.Cleanup(func() { _ = syscall.Kill(-int(old.id()), syscall.SIGKILL) })
	waitForDaemonExit(t, func() bool {
		text, err := os.ReadFile(marker)
		if err != nil {
			return false
		}
		_, err = strconv.ParseInt(string(text), 10, 32)
		return err == nil
	}, "old waiter did not start its child")
	text, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	oldChild, err := strconv.ParseInt(string(text), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	daemon := startHostDaemon(t, storage)
	if !exists(waiterPath) {
		t.Fatal("cleanup removed a live waiter's lock")
	}
	file, err := os.OpenFile(waiterPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		t.Fatal(err)
	}
	if locked {
		t.Fatal("the live waiter's lock could be taken")
	}
	assertStopWaitsForWaiter(t, storage, daemon.Pid, daemonWaiterPID(t, daemon.Pid))
	sendSignal(t, int(oldChild), syscall.SIGTERM)
	if !old.wait().Success() {
		t.Fatal("the old waiter did not exit cleanly")
	}
}

func TestDaemonStopIgnoresAPredecessorsSidecarForAManualDaemon(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	layout := core.DataLayoutAt(data)
	if err := os.MkdirAll(layout.DaemonLaunchesDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("c", 64)
	file, err := os.OpenFile(layout.DaemonLaunchWaiterLock(id), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil || !locked {
		t.Fatalf("could not lock the predecessor's waiter lock: %v", err)
	}
	predecessor := core.NewFileLock(file)
	t.Cleanup(predecessor.Drop)
	daemon := spawn(t, upgradeCommand(t, storage, "daemon-run"))
	waitForManualDaemonReady(t, func() bool { return exists(layout.DaemonJSON()) }, "manual daemon did not publish metadata")
	metadata := readDaemonMetadata(t, layout.DaemonJSON())
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "endpoint", "--json"),
		filepath.Join(storage.path(), "manual-endpoint.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	old, err := json.Marshal(core.DaemonLaunch{Pid: metadata.Pid, LaunchID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(layout.DaemonLaunchSidecar(), old); err != nil {
		t.Fatal(err)
	}
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "manual-stop.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if strings.Contains(output, "waiting for the daemon exit waiter") {
		t.Fatal(output)
	}
	if !exists(layout.DaemonLaunchSidecar()) {
		t.Fatal("stop removed a predecessor's sidecar")
	}
	if !daemon.wait().Success() {
		t.Fatal("the manual daemon did not exit cleanly")
	}
}

// holdLaunchLocks is the body of the child process the next test re-runs
// itself as: it takes the startup lock, the launch admission and the waiter
// lock of launch id under root, says so, and then waits to be killed.
func holdLaunchLocks(t *testing.T, root, id string) {
	layout := core.DataLayoutAt(filepath.Join(root, "data"))
	if err := os.MkdirAll(layout.DaemonLaunchesDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	startup, err := os.OpenFile(layout.DaemonStartLock(), os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	if locked, err := core.TryLockFile(startup, false); err != nil || !locked {
		t.Fatalf("lock the startup lock: %v", err)
	}
	_ = core.NewFileLock(startup)
	admission, err := os.OpenFile(layout.DaemonLaunchLock(id), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	if locked, err := core.TryLockFile(admission, false); err != nil || !locked {
		t.Fatalf("lock the launch admission: %v", err)
	}
	_ = core.NewFileLock(admission)
	waiter, err := os.Create(layout.DaemonLaunchWaiterLock(id))
	if err != nil {
		t.Fatal(err)
	}
	waiter.Close()
	if err := os.WriteFile(filepath.Join(root, "launch-held"), []byte("ready"), 0o666); err != nil {
		t.Fatal(err)
	}
	select {}
}

func TestDaemonStartupRejectsLaunchAfterClientIsKilled(t *testing.T) {
	t.Parallel()
	const childVariable = "MJ_TEST_KILLED_LAUNCH_CLIENT"
	id := strings.Repeat("a", 64)
	if root, ok := os.LookupEnv(childVariable); ok {
		holdLaunchLocks(t, root, id)
	}
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	launcherCommand := rerunTest(t, "TestDaemonStartupRejectsLaunchAfterClientIsKilled")
	setEnv(launcherCommand, childVariable, storage.path())
	launcher := spawn(t, launcherCommand)
	waitUntil(t, time.Now().Add(20*time.Second), time.Millisecond, func() bool {
		if launcher.tryWait() != nil {
			t.Fatal("launch client exited before admission")
		}
		return exists(filepath.Join(storage.path(), "launch-held"))
	}, "launch client did not acquire admission")
	// This child holds the isolated launch and startup locks.
	sendSignal(t, int(launcher.id()), syscall.SIGKILL)
	if launcher.wait().Success() {
		t.Fatal("the killed launch client reported success")
	}
	status, output := runClientWithDeadline(t,
		upgradeCommand(t, storage, "daemon-wait-exit", "--exit-dir", filepath.Join(data, "daemon-exits"),
			"--launch-id", id, "--", mjExecutable(t).executable, "daemon-run"),
		filepath.Join(storage.path(), "dead-launch-waiter.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if !strings.Contains(output, "daemon launch was superseded") {
		t.Fatal(output)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("a superseded launch published a daemon")
	}
	if exists(filepath.Join(data, "daemon-exits")) {
		t.Fatal("a superseded launch wrote an exit record")
	}
	daemon := startHostDaemon(t, storage)
	if exists(core.DataLayoutAt(data).DaemonLaunchLock(id)) {
		t.Fatal("the dead launch's admission was not cleaned")
	}
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-after-dead-launch.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if client.ProcessIsAlive(daemon.Pid) {
		t.Fatal("the daemon is still alive after stop")
	}
}

func TestDaemonStopReportsAlreadyStoppedAfterADaemonCrash(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	daemon := startHostDaemon(t, storage)
	sendSignal(t, int(daemon.Pid), syscall.SIGKILL)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(daemon.Pid) }, "crashed daemon did not exit")
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-after-crash.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if !strings.Contains(output, "already stopped") {
		t.Fatal(output)
	}
	if strings.Contains(output, "exit waiter could not be confirmed") {
		t.Fatal(output)
	}
}

func TestDaemonStopForceReportsHungProcessWithoutWaitingForWaiter(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	daemon := startHostDaemon(t, storage)
	pid := int(daemon.Pid)
	// The PID belongs to this fixture's stopped daemon.
	killDaemon := func() { _ = syscall.Kill(pid, syscall.SIGKILL) }
	t.Cleanup(killDaemon)
	sendSignal(t, pid, syscall.SIGSTOP)
	graceful := upgradeCommand(t, storage, "daemon", "stop")
	graceful.Env = append(graceful.Env, "MJ_TEST_STOP_TIMEOUT_MS=500")
	status, output := runClientWithDeadline(t, graceful,
		filepath.Join(storage.path(), "hung-graceful-stop.log"))
	if status.Success() {
		t.Fatal(output)
	}
	if !strings.Contains(output, "did not acknowledge") {
		t.Fatal(output)
	}
	if !strings.Contains(output, "--force") {
		t.Fatal(output)
	}
	force := upgradeCommand(t, storage, "daemon", "stop", "--force")
	force.Env = append(force.Env, "MJ_TEST_STOP_TIMEOUT_MS=500")
	status, output = runClientWithDeadline(t, force,
		filepath.Join(storage.path(), "hung-stop.log"))
	killDaemon()
	if status.Success() {
		t.Fatal(output)
	}
	if !strings.Contains(output, strconv.Itoa(pid)) {
		t.Fatal(output)
	}
	if !strings.Contains(output, "still running") {
		t.Fatal(output)
	}
	if strings.Contains(output, "waiting for the daemon exit waiter") {
		t.Fatal(output)
	}
}

func TestDaemonStopAbsentRevokesLaunchBeforeLateDaemon(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	layout := core.DataLayoutAt(data)
	if err := os.MkdirAll(layout.DaemonLaunchesDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("d", 64)
	admission, err := core.AcquireFileLockBlocking(layout.DaemonLaunchLock(id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admission.Drop)
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "absent-stop.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if exists(layout.DaemonLaunchLock(id)) {
		t.Fatal("stop did not revoke the absent launch")
	}
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon-run", "--launch-id", id),
		filepath.Join(storage.path(), "late-daemon.log"))
	if status.ExitCode() != 76 {
		t.Fatalf("exit %d, want 76: %s", status.ExitCode(), output)
	}
	if exists(layout.DaemonJSON()) {
		t.Fatal("a revoked launch published a daemon")
	}
}

func TestDaemonStopWithCorruptLaunchSidecarStillStops(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	daemon := startHostDaemon(t, storage)
	layout := core.DataLayoutAt(filepath.Join(storage.path(), "data"))
	if err := os.WriteFile(layout.DaemonLaunchSidecar(), []byte("invalid json"), 0o666); err != nil {
		t.Fatal(err)
	}
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "corrupt-sidecar-stop.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if strings.Contains(output, "could not identify the daemon exit waiter") {
		t.Fatal(output)
	}
	if client.ProcessIsAlive(daemon.Pid) {
		t.Fatal("the daemon is still alive after stop")
	}
}

// holdWaiterLock is the body of the child process the duplicate waiter test
// re-runs itself as: it holds the exclusive waiter lock of launch id, says
// so, and waits to be killed.
func holdWaiterLock(t *testing.T, root, id string) {
	layout := core.DataLayoutAt(filepath.Join(root, "data"))
	lock, err := core.AcquireFileLockBlocking(layout.DaemonLaunchWaiterLock(id))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Drop()
	if err := os.WriteFile(filepath.Join(root, "service-locked"), []byte("ready"), 0o666); err != nil {
		t.Fatal(err)
	}
	select {}
}

func TestDaemonStartupDuplicateWaiterExitsWithoutQueueing(t *testing.T) {
	t.Parallel()
	const fixture = "MJ_TEST_SERVICE_WAITER_LOCK"
	id := strings.Repeat("c", 64)
	if root, ok := os.LookupEnv(fixture); ok {
		holdWaiterLock(t, root, id)
	}
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	layout := core.DataLayoutAt(data)
	if err := os.MkdirAll(layout.DaemonLaunchesDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	admission, err := core.AcquireFileLockBlocking(layout.DaemonLaunchLock(id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admission.Drop)
	created, err := os.Create(layout.DaemonLaunchWaiterLock(id))
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	serviceCommand := rerunTest(t, "TestDaemonStartupDuplicateWaiterExitsWithoutQueueing")
	setEnv(serviceCommand, fixture, storage.path())
	service := spawn(t, serviceCommand)
	waitForDaemonExit(t, func() bool { return exists(filepath.Join(storage.path(), "service-locked")) }, "service did not acquire waiter lock")
	logFile, err := os.Create(filepath.Join(storage.path(), "fallback-waiter.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	fallbackCommand := upgradeCommand(t, storage, "daemon-wait-exit", "--exit-dir", filepath.Join(data, "daemon-exits"),
		"--launch-id", id, "--", mjExecutable(t).executable, "daemon-run")
	fallbackCommand.Stderr = logFile
	fallback := spawn(t, fallbackCommand)
	waitForDaemonExit(t, func() bool { return fallback.tryWait() != nil }, "duplicate waiter did not exit")
	service.kill()
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("a duplicate waiter started a daemon")
	}
	if err := admission.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonStopRejectsStaleWaiters(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	daemon := startHostDaemon(t, storage)
	waiter := daemonWaiterPID(t, daemon.Pid)
	// Rust read the waiter's arguments through sysinfo, on every Unix; the
	// build's own reader does the same, where /proc exists on Linux only.
	args, ok := cli.ProcessCommandLine(uint32(waiter))
	if !ok {
		t.Fatalf("the waiter %d has no readable command line", waiter)
	}
	token := ""
	for index := 0; index+1 < len(args); index++ {
		if args[index] == "--launch-id" {
			token = args[index+1]
			break
		}
	}
	if token == "" {
		t.Fatalf("the waiter's command line names no launch: %q", args)
	}
	if exists(filepath.Join(data, "daemon-launches", "launch-"+token+".lock")) {
		t.Fatal("a live launch kept its admission lock")
	}
	marker := filepath.Join(storage.path(), "unexpected-daemon")
	runWaiter := func(log string) (*os.ProcessState, string) {
		command := upgradeCommand(t, storage, "daemon-wait-exit", "--exit-dir", filepath.Join(data, "daemon-exits"),
			"--launch-id", token, "--", "/bin/sh", "-c", `touch "$1"`, "test", marker)
		return runClientWithDeadline(t, command, filepath.Join(storage.path(), log))
	}
	status, stopOutput := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-client.log"))
	if !status.Success() {
		t.Fatal(stopOutput)
	}
	if client.ProcessIsAlive(daemon.Pid) {
		t.Fatal("the daemon is still alive after stop")
	}
	status, output := runWaiter("stale-waiter.log")
	if !status.Success() {
		t.Fatal(output)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("a stale waiter started a daemon")
	}
	if exists(filepath.Join(data, "daemon-exits")) {
		// The stale waiter's command exits 0, so a record here is the
		// original waiter's report of an abnormal daemon exit; the record and
		// the daemon's stderr say which.
		t.Fatalf("a stale waiter wrote an exit record\n%s\nstop client:\n%s\nstale waiter:\n%s",
			exitRecordsAndDaemonStderr(data), stopOutput, output)
	}
	if exists(marker) {
		t.Fatal("a stale waiter ran its command")
	}
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-after-stale.log"))
	if !status.Success() {
		t.Fatal(output)
	}

	successor := startHostDaemon(t, storage)
	oldWaiter := core.DataLayoutAt(data).DaemonLaunchWaiterLock(token)
	if exists(oldWaiter) {
		t.Fatal("completed waiter's lock was not cleaned")
	}
	status, output = runWaiter("cleaned-waiter.log")
	if !status.Success() {
		t.Fatal(output)
	}

	if exists(marker) {
		t.Fatal("a cleaned waiter ran its command")
	}
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-successor.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if client.ProcessIsAlive(successor.Pid) {
		t.Fatal("the successor is still alive after stop")
	}
}

// exitRecordsAndDaemonStderr shows the exit records in data's daemon-exits
// and the daemon's stderr (daemon.log, where a panic or a fatal runtime
// error lands), for a test that found a record it did not expect.
func exitRecordsAndDaemonStderr(data string) string {
	var text strings.Builder
	directory := core.DaemonExitsDir(data)
	entries, err := os.ReadDir(directory)
	if err != nil {
		fmt.Fprintf(&text, "read %s: %v\n", directory, err)
	}
	for _, entry := range entries {
		record, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			fmt.Fprintf(&text, "read exit record %s: %v\n", entry.Name(), err)
			continue
		}
		fmt.Fprintf(&text, "exit record %s: %s\n", entry.Name(), record)
	}
	stderrPath := core.DataLayoutAt(data).DaemonLog()
	stderr, err := os.ReadFile(stderrPath)
	if err != nil {
		fmt.Fprintf(&text, "read daemon stderr %s: %v\n", stderrPath, err)
	} else {
		fmt.Fprintf(&text, "daemon stderr %s:\n%s\n", stderrPath, stderr)
	}
	return text.String()
}

func TestCleanDaemonStopWritesNoExitRecordOrSuccessorWarning(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	previous := startHostDaemon(t, storage)
	waiterPID := daemonWaiterPID(t, previous.Pid)
	assertStopWaitsForWaiter(t, storage, previous.Pid, waiterPID)
	if exists(core.DaemonExitsDir(data)) {
		t.Fatalf("a clean stop wrote an exit record\n%s", exitRecordsAndDaemonStderr(data))
	}
	successor := startHostDaemon(t, storage)
	logText, err := os.ReadFile(daemonDiagnosticLog(t, data, successor.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logText), "previous_pid=") {
		t.Fatalf("%s", logText)
	}
	if strings.Contains(string(logText), "did not shut down cleanly") {
		t.Fatalf("%s", logText)
	}
	if info, err := os.Stat(daemonDiagnosticLog(t, data, previous.Pid)); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the stopped daemon's log is gone")
	}
}

func TestLosingTheDaemonStoreLockExitsWith75AndWritesNoExitRecord(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	owner := startHostDaemon(t, storage)
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon-run"),
		filepath.Join(storage.path(), "manual-daemon.log"))
	if int32(status.ExitCode()) != core.StoreOwnedExitCode {
		t.Fatalf("exit %d, want %d: %s", status.ExitCode(), core.StoreOwnedExitCode, output)
	}
	if !strings.Contains(output, "another Mjolnir controller is already using") {
		t.Fatal(output)
	}

	exitDir := core.DaemonExitsDir(filepath.Join(storage.path(), "data"))
	status, output = runClientWithDeadline(t,
		upgradeCommand(t, storage, "daemon-wait-exit", "--exit-dir", exitDir, "--", mjExecutable(t).executable, "daemon-run"),
		filepath.Join(storage.path(), "losing-waiter.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if !strings.Contains(output, "another Mjolnir controller is already using") {
		t.Fatal(output)
	}
	if exists(exitDir) {
		t.Fatal("losing the store lock wrote an exit record")
	}
	if !client.ProcessIsAlive(owner.Pid) {
		t.Fatal("the owner stopped")
	}
}

func TestDaemonWaiterIgnoresShutdownSignalsAndRecordsANonzeroExit(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	exitDir := core.DaemonExitsDir(data)
	childMarker := filepath.Join(storage.path(), "child-pid")
	command := upgradeCommand(t, storage, "daemon-wait-exit", "--exit-dir", exitDir, "--",
		"/bin/sh", "-c", `echo "$$" > "$1"; read -r line; exit 23`, "daemon-fixture", childMarker)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	waiter := spawn(t, command)
	waiterPID := waiter.id()
	var childPID uint64
	waitForDaemonExit(t, func() bool {
		text, err := os.ReadFile(childMarker)
		if err != nil {
			return false
		}
		childPID, err = strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
		return err == nil
	}, "the waiter did not launch its child")
	for _, signalNumber := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		// The waiter is the test's child. Its child is blocked on stdin.
		sendSignal(t, int(waiterPID), signalNumber)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}

	var status *os.ProcessState
	waitForDaemonExit(t, func() bool {
		status = waiter.tryWait()
		return status != nil
	}, "the waiter did not reap its child")
	if !status.Success() {
		t.Fatalf("the waiter exited with %v", status)
	}
	record, err := core.ReadDaemonExitRecord(filepath.Join(exitDir, fmt.Sprintf("%d.json", childPID)))
	if err != nil {
		t.Fatal(err)
	}
	if uint64(record.Pid) != childPID {
		t.Fatalf("record pid %d, want %d", record.Pid, childPID)
	}
	if record.WaiterPid == nil || *record.WaiterPid != waiterPID {
		t.Fatalf("record waiter pid %v, want %d", record.WaiterPid, waiterPID)
	}
	if record.ExitCode == nil || *record.ExitCode != 23 {
		t.Fatalf("record exit code %v, want 23", record.ExitCode)
	}
	if record.Signal != nil {
		t.Fatalf("record signal %d, want none", *record.Signal)
	}
	if exists(filepath.Join(data, "logs")) {
		t.Fatal("the waiter opened a process log")
	}
}

func TestStartClientCommandRetriesTextFileBusy(t *testing.T) {
	// The script prints the physical working directory, and macOS reaches its
	// temporary directory through a symlink.
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "script.sh")
	mustWrite(t, path, []byte("#!/bin/sh\nprintf '%s|%s|%s\\n' \"$1\" \"$TEST_ENV\" \"$PWD\"\n"), 0o755)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Holding the executable open for writing makes exec answer ETXTBSY. The
	// retry succeeds once the writer closes, as it does when another test's
	// forked child finishes execing.
	closed := make(chan struct{})
	go func() {
		time.Sleep(25 * time.Millisecond)
		_ = writer.Close()
		close(closed)
	}()
	var output bytes.Buffer
	command := exec.Command(path, "argument")
	command.Env = append(os.Environ(), "TEST_ENV=value")
	command.Dir = directory
	command.Stdout = &output
	command.Stderr = &output
	started, err := startClientCommand(command)
	if err != nil {
		t.Fatalf("start a busy executable: %v", err)
	}
	if err := started.Wait(); err != nil {
		t.Fatalf("wait for the started command: %v (%s)", err, output.String())
	}
	<-closed
	want := "argument|value|" + directory + "\n"
	if output.String() != want {
		t.Fatalf("output = %q, want %q", output.String(), want)
	}

	missing := exec.Command(filepath.Join(directory, "missing"))
	if _, err := startClientCommand(missing); err == nil || errors.Is(err, syscall.ETXTBSY) {
		t.Fatalf("missing executable error = %v, want a non-ETXTBSY error", err)
	}
}
