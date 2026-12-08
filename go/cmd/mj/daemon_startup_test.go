// Port of mj-cli/tests/daemon_startup.rs, in this file the helpers and the
// tests of daemon launch, the exit waiter and `daemon stop`.
//
// A client that launches the daemon must explain why the daemon failed, not
// that the endpoint the daemon never published is missing.
//
// The incident: an auto-upgraded release `mj` launched its daemon against a
// store already migrated by a newer build. The daemon exited at once with the
// schema error in `daemon.log`, while the client dialed the absent
// `daemon.json` for its whole startup budget and then blamed that file.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func upgradeStorage(t *testing.T) *daemonStorage {
	t.Helper()
	root, err := os.MkdirTemp("", "mj-upgrade-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	data := filepath.Join(root, "data")
	config := filepath.Join(root, "config")
	if err := os.MkdirAll(config, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "config.toml"), []byte("version = 1\n[phone]\nenabled = false\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	return newDaemonStorage(t, root, config, data)
}

// upgradeCommand is `mj --instance upgrade-test args...` on the fixture's
// store.
func upgradeCommand(t testing.TB, storage *daemonStorage, args ...string) *exec.Cmd {
	t.Helper()
	command := mjCommand(t, append([]string{"--instance", "upgrade-test"}, args...)...)
	ownTestDaemons(command)
	setEnv(command, "MJ_DATA_DIR", filepath.Join(storage.path(), "data"))
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage.path(), "config"))
	return setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
}

func ordinaryStartupCommand(t testing.TB, storage *daemonStorage) *exec.Cmd {
	t.Helper()
	return upgradeCommand(t, storage, "daemon", "endpoint", "--json")
}

// runClientWithDeadlineErr runs one concurrent upgrade client with its
// output in a file and a deadline, and reports a client that outlives it as
// an error, so a goroutine can use it.
//
// A client whose output pipe a detached daemon inherited never reaches EOF,
// so waiting on pipes could outlast the whole CI job. Files and a bounded
// wait turn any such hang into a prompt failure that shows what the client
// printed.
func runClientWithDeadlineErr(command *exec.Cmd, log string) (*os.ProcessState, string, error) {
	file, err := os.Create(log)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	command.Stdin = nil
	command.Stdout = file
	command.Stderr = file
	if err := command.Start(); err != nil {
		return nil, "", err
	}
	done := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(done)
	}()
	read := func() string {
		text, _ := os.ReadFile(log)
		return string(text)
	}
	select {
	case <-done:
		return command.ProcessState, read(), nil
	case <-time.After(180 * time.Second):
		_ = command.Process.Kill()
		<-done
		return nil, "", fmt.Errorf("upgrade client did not exit within 180s: %s", read())
	}
}

// runClientWithDeadline is runClientWithDeadlineErr that fails the test.
func runClientWithDeadline(t testing.TB, command *exec.Cmd, log string) (*os.ProcessState, string) {
	t.Helper()
	status, output, err := runClientWithDeadlineErr(command, log)
	if err != nil {
		t.Fatal(err)
	}
	return status, output
}

// runCaptured is mj_core::subprocess::run_with_input(command, &[]).
func runCaptured(t testing.TB, command *exec.Cmd) core.ProcessOutput {
	t.Helper()
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// Hard-won: a06334f2e2: redirected bare mj started the daemon and consumed first-launch placement.
func TestRedirectedBareMjLeavesFirstLaunchPlacementUnset(t *testing.T) {
	root, err := os.MkdirTemp("", "mj-bare-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	config := filepath.Join(root, "config")
	data := filepath.Join(root, "data")
	for _, directory := range []string{config, data} {
		if err := os.Mkdir(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	newDaemonStorage(t, root, config, data)
	command := ownTestDaemons(mjCommand(t, "--instance", "redirected-bare-mj"))
	setEnv(command, "MJ_CONFIG_DIR", config)
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	output := runCaptured(t, command)
	if !output.Status.Success() {
		t.Fatalf("%s: %s", output.Status, output.Stderr)
	}
	lines := strings.Split(strings.TrimSuffix(string(output.Stdout), "\n"), "\n")
	want := []string{"Welcome to Mjolnir", "Run `mj doctor` for non-interactive validation."}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("stdout lines %q, want %q", lines, want)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("bare mj started a daemon")
	}
	if exists(filepath.Join(data, "mj.sqlite3")) {
		t.Fatal("bare mj created the store")
	}
}

// A configured Apple runtime is started by the real daemon startup path.
// The fake CLI holds its start operation until this test observes a
// successful management request, proving that the daemon does not wait for
// the external service before it begins serving.
func TestDaemonStartsAStoppedAppleContainerRuntimeWithoutDelayingServing(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Rust compiles this test for macOS only")
	}
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	config := filepath.Join(storage.path(), "config")
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	tools := filepath.Join(storage.path(), "bin")
	if err := os.Mkdir(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(storage.path(), "container-calls.log")
	started := filepath.Join(storage.path(), "container-started")
	ready := filepath.Join(storage.path(), "container-ready")
	release := filepath.Join(storage.path(), "container-release")
	core.InstallFakeCommand(tools, "container", `printf '%s\n' "$*" >> "$MJ_TEST_CONTAINER_LOG"
if [ "$*" = "system status --format json" ]; then
  if [ -f "$MJ_TEST_CONTAINER_READY" ]; then
    printf '%s\n' '{"status":"running"}'
    exit 0
  fi
  printf '%s\n' '{"status":"unregistered"}'
  exit 1
fi
if [ "$1 $2" = "system start" ] && [ "$3" = "--enable-kernel-install" ]; then
  : > "$MJ_TEST_CONTAINER_STARTED"
  while [ ! -f "$MJ_TEST_CONTAINER_RELEASE" ]; do
    /bin/sleep 0.05
  done
  : > "$MJ_TEST_CONTAINER_READY"
  exit 0
fi
exit 64
`)
	path := tools + ":/usr/bin:/bin:/usr/sbin:/sbin"
	daemonCommand := ownTestDaemons(mjCommand(t, "daemon-run"))
	setEnv(daemonCommand, "MJ_DATA_DIR", data)
	setEnv(daemonCommand, "MJ_CONFIG_DIR", config)
	setEnv(daemonCommand, "PATH", path)
	setEnv(daemonCommand, "MJ_TEST_CONTAINER_LOG", log)
	setEnv(daemonCommand, "MJ_TEST_CONTAINER_STARTED", started)
	setEnv(daemonCommand, "MJ_TEST_CONTAINER_READY", ready)
	setEnv(daemonCommand, "MJ_TEST_CONTAINER_RELEASE", release)
	setEnv(daemonCommand, "MJOLNIR_NO_UPDATE_CHECK", "1")
	daemon := spawn(t, daemonCommand)

	deadline := time.Now().Add(30 * time.Second)
	for !exists(started) {
		if daemon.tryWait() != nil {
			t.Fatal("the daemon exited before starting Apple container")
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon never asked to start Apple container")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// The fake start remains blocked. A management response therefore proves
	// the real daemon startup task ran beside, not inside, its serving path.
	for {
		status := ownTestDaemons(mjCommand(t, "daemon", "status"))
		setEnv(status, "MJ_DATA_DIR", data)
		setEnv(status, "MJ_CONFIG_DIR", config)
		setEnv(status, "MJOLNIR_NO_UPDATE_CHECK", "1")
		output := runCaptured(t, status)
		if output.Status.Success() && strings.Contains(string(output.Stdout), " started ") {
			break
		}
		if daemon.tryWait() != nil {
			t.Fatal("the daemon exited before it began serving")
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon never began serving while Apple container started")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if exists(ready) {
		t.Fatal("the fake container service completed before the serving check")
	}

	if err := os.WriteFile(release, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	for !exists(ready) {
		if daemon.tryWait() != nil {
			t.Fatal("the daemon exited while starting Apple container")
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon never completed Apple container startup")
		}
		time.Sleep(25 * time.Millisecond)
	}
	// `start` creates `ready` before it exits. The status probe that verifies
	// the started service is a third CLI invocation after that, so wait for it
	// rather than reading concurrently with the daemon's next step.
	for {
		calls, _ := os.ReadFile(log)
		if len(strings.Split(strings.TrimSuffix(string(calls), "\n"), "\n")) >= 3 && len(calls) > 0 {
			break
		}
		if daemon.tryWait() != nil {
			t.Fatal("the daemon exited before verifying Apple container")
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon never verified Apple container after starting it")
		}
		time.Sleep(25 * time.Millisecond)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(calls), "system status --format json\nsystem start --enable-kernel-install\nsystem status --format json\n") {
		t.Fatalf("unexpected container CLI sequence:\n%s", calls)
	}

	stop := ownTestDaemons(mjCommand(t, "daemon", "stop"))
	setEnv(stop, "MJ_DATA_DIR", data)
	setEnv(stop, "MJ_CONFIG_DIR", config)
	setEnv(stop, "MJOLNIR_NO_UPDATE_CHECK", "1")
	stopped := runCaptured(t, stop)
	if !stopped.Status.Success() {
		t.Fatalf("daemon stop failed: %s", stopped.Stderr)
	}
	exitDeadline := time.Now().Add(30 * time.Second)
	var status *os.ProcessState
	for status = daemon.tryWait(); status == nil; status = daemon.tryWait() {
		if !time.Now().Before(exitDeadline) {
			daemon.kill()
			t.Fatal("the daemon did not exit after daemon stop")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !status.Success() {
		t.Fatalf("daemon exited with %v", status)
	}
}

// In `ps` the daemon was listed as `/proc/self/exe daemon-run`, so a person
// could not find it by the name `mj` (launch finding R13-9). It is started
// through `/proc/self/exe` so that it runs the client's own inode, and now
// carries `mj` as its program name.
// Hard-won: 3374ef7ddf: Launch finding R13-9 found `/proc/self/exe daemon-run` made the daemon impossible to find as `mj`; the test checks its published process argv.
func TestTheDaemonIsListedAsMjDaemonRun(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Rust compiles this test for Linux only")
	}
	storage := upgradeStorage(t)
	command := setEnv(ordinaryStartupCommand(t, storage), "XDG_RUNTIME_DIR", storage.path())
	output := runCaptured(t, command)
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	metadata := readDaemonMetadata(t, filepath.Join(storage.path(), "data/daemon.json"))
	commandLine, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", metadata.Pid))
	if err != nil {
		t.Fatal(err)
	}
	arguments := strings.Split(string(commandLine), "\x00")[:2]
	if arguments[0] != "mj" || arguments[1] != "daemon-run" {
		t.Fatalf("daemon argv starts %q, want [mj daemon-run]", arguments)
	}
}

func startHostDaemon(t *testing.T, storage *daemonStorage) client.DaemonMetadata {
	t.Helper()
	command := upgradeCommand(t, storage)
	agentIsolationUnder(t, storage.path()).apply(command)
	setEnv(command, "RUST_LOG", "info")
	setEnv(command, "XDG_RUNTIME_DIR", storage.path())
	command.Args = append(command.Args, "daemon", "endpoint", "--json")
	status, output := runClientWithDeadline(t, command, filepath.Join(storage.path(), "start-client.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	return readDaemonMetadata(t, filepath.Join(storage.path(), "data/daemon.json"))
}

// daemonWaiterPID is the parent of the daemon, the exit waiter that launched
// it.
func daemonWaiterPID(t testing.TB, daemonPID uint32) uint32 {
	t.Helper()
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", daemonPID))
	if err == nil {
		text := string(stat)
		fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
		parent, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		return uint32(parent)
	}
	output := runCaptured(t, exec.Command("ps", "-o", "ppid=", "-p", strconv.FormatUint(uint64(daemonPID), 10)))
	parent, err := strconv.ParseUint(strings.TrimSpace(string(output.Stdout)), 10, 32)
	if err != nil {
		t.Fatalf("the daemon %d has no parent: %v", daemonPID, err)
	}
	return uint32(parent)
}

func waitForDaemonExit(t testing.TB, ready func() bool, failure string) {
	t.Helper()
	waitUntil(t, time.Now().Add(10*time.Second), 20*time.Millisecond, ready, "%s", failure)
}

func waitForManualDaemonReady(t testing.TB, ready func() bool, failure string) {
	t.Helper()
	waitUntil(t, time.Now().Add(30*time.Second), 20*time.Millisecond, ready, "%s", failure)
}

func daemonDiagnosticLog(t testing.TB, data string, pid uint32) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(data, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := core.ParseDaemonLogName(entry.Name())
		if name != nil && name.Pid != nil && *name.Pid == pid && !name.Crashed {
			return filepath.Join(data, "logs", entry.Name())
		}
	}
	t.Fatalf("no diagnostic log of daemon %d in %s", pid, data)
	return ""
}

func readDaemonLaunch(t testing.TB, path string) core.DaemonLaunch {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var launch core.DaemonLaunch
	if err := json.Unmarshal(body, &launch); err != nil {
		t.Fatal(err)
	}
	return launch
}

func sendSignal(t testing.TB, pid int, number syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(pid, number); err != nil {
		t.Fatalf("signal %d of %d: %v", number, pid, err)
	}
}

// Hard-won: #1644: a daemon disappeared without its OS exit status being captured.
func TestDaemonWaiterRecordsSigkillAndSuccessorReportsItOnce(t *testing.T) {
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
	assertDaemonStartupDoesNotWaitForPreviousExitWaiter(t, false)
}

func TestDaemonStartupHostFallbackDoesNotWaitForPreviousExitWaiter(t *testing.T) {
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

// rerunTest is the command that runs only the named test of this test
// binary again as a child process (Rust: current_exe with `--exact name`).
func rerunTest(t testing.TB, name string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return newCommand(executable, "-test.run=^"+name+"$", "-test.count=1")
}

func TestDaemonStartupRejectsLaunchAfterClientIsKilled(t *testing.T) {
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
	storage := upgradeStorage(t)
	daemon := startHostDaemon(t, storage)
	pid := int(daemon.Pid)
	// The PID belongs to this fixture's stopped daemon.
	killDaemon := func() { _ = syscall.Kill(pid, syscall.SIGKILL) }
	t.Cleanup(killDaemon)
	sendSignal(t, pid, syscall.SIGSTOP)
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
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
	status, output = runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop", "--force"),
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
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	daemon := startHostDaemon(t, storage)
	waiter := daemonWaiterPID(t, daemon.Pid)
	commandLine, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", waiter))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(commandLine), "\x00"), "\x00")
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
	status, output := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "stop"),
		filepath.Join(storage.path(), "stop-client.log"))
	if !status.Success() {
		t.Fatal(output)
	}
	if client.ProcessIsAlive(daemon.Pid) {
		t.Fatal("the daemon is still alive after stop")
	}
	status, output = runWaiter("stale-waiter.log")
	if !status.Success() {
		t.Fatal(output)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("a stale waiter started a daemon")
	}
	if exists(filepath.Join(data, "daemon-exits")) {
		t.Fatal("a stale waiter wrote an exit record")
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

func TestCleanDaemonStopWritesNoExitRecordOrSuccessorWarning(t *testing.T) {
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	previous := startHostDaemon(t, storage)
	waiterPID := daemonWaiterPID(t, previous.Pid)
	assertStopWaitsForWaiter(t, storage, previous.Pid, waiterPID)
	if exists(core.DaemonExitsDir(data)) {
		t.Fatal("a clean stop wrote an exit record")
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

func TestTheDaemonLaunchMovesFromTheCallerToItsOwnUserScope(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Rust compiles this test for Linux only")
	}
	runtimeDirectory, ok := os.LookupEnv("XDG_RUNTIME_DIR")
	if !ok {
		t.Skip("skipping systemd user scope test without XDG_RUNTIME_DIR")
	}
	userSubtree := fmt.Sprintf("/user@%d.service/", os.Geteuid())
	parentCgroups, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	user, err := harnessinstall.AccountName()
	if err != nil || !exists(filepath.Join("/var/lib/systemd/linger", user)) {
		t.Skip("skipping systemd user scope test without lingering")
	}
	probe := exec.Command("systemd-run", "--user", "--scope", "--quiet", "--collect", "--", "/bin/true")
	probeOutput, probeErr := core.RunWithInput(probe, nil)
	if !exists(filepath.Join(runtimeDirectory, "systemd/private")) || probeErr != nil || !probeOutput.Status.Success() {
		t.Skip("skipping systemd user scope test without a reachable user manager")
	}

	storage := upgradeStorage(t)
	if err := os.WriteFile(filepath.Join(storage.path(), "config/config.toml"), []byte(`version = 18
[phone]
enabled = false
[targets.podman]
kind = "podman"
pull_policy = "never"
[targets.docker]
kind = "docker"
pull_policy = "never"
`), 0o666); err != nil {
		t.Fatal(err)
	}
	command := upgradeCommand(t, storage)
	agentIsolationUnder(t, storage.path()).apply(command)
	command.Args = append(command.Args, "daemon", "endpoint", "--json")
	output := runCaptured(t, command)
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	metadata := readDaemonMetadata(t, filepath.Join(storage.path(), "data/daemon.json"))
	cgroups, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", metadata.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cgroups), userSubtree) {
		t.Fatalf("%s", cgroups)
	}
	if string(cgroups) == string(parentCgroups) {
		t.Fatalf("daemon inherited the caller's unit: %s", cgroups)
	}
	commandLine, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", metadata.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if arguments := strings.Split(string(commandLine), "\x00"); len(arguments) < 2 || arguments[1] != "daemon-run" {
		t.Fatalf("daemon argv %q", arguments)
	}
}
