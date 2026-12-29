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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
	root := newTempRoot(t, "mj-upgrade-")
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
	command, err = startClientCommand(command)
	if err != nil {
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

// startClientCommand starts a client, retrying only while exec reports
// ETXTBSY. Another test goroutine can fork while a copied executable's write
// descriptor is still open, and its child inherits that descriptor until its
// own exec closes it; the condition clears on its own. An exec.Cmd cannot be
// started twice, so a retry clones its launch fields.
func startClientCommand(command *exec.Cmd) (*exec.Cmd, error) {
	delay := time.Millisecond
	for {
		err := command.Start()
		if err == nil || !errors.Is(err, syscall.ETXTBSY) {
			return command, err
		}
		command = cloneClientCommand(command)
		time.Sleep(delay)
		delay = min(delay*2, 50*time.Millisecond)
	}
}

func cloneClientCommand(command *exec.Cmd) *exec.Cmd {
	var args []string
	if len(command.Args) > 1 {
		args = command.Args[1:]
	}
	cloned := exec.Command(command.Path, args...)
	cloned.Args = slices.Clone(command.Args)
	cloned.Env = slices.Clone(command.Env)
	cloned.Dir = command.Dir
	cloned.Stdin = command.Stdin
	cloned.Stdout = command.Stdout
	cloned.Stderr = command.Stderr
	cloned.ExtraFiles = command.ExtraFiles
	cloned.SysProcAttr = command.SysProcAttr
	cloned.WaitDelay = command.WaitDelay
	return cloned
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

func TestRemovedCommandSuggestsTheInstanceSelectedByTheFlag(t *testing.T) {
	t.Parallel()
	command := mjCommand(t, "--instance=-work", "close")
	setEnv(command, "MJ_CONFIG_DIR", t.TempDir())
	setEnv(command, "MJ_INSTANCE", "other")
	output := runCaptured(t, command)
	if output.Status.ExitCode() != 2 || !strings.Contains(string(output.Stderr), "`mj --instance=-work suspend`") ||
		!strings.Contains(string(output.Stderr), "`mj --instance=-work destroy`") {
		t.Fatalf("%s: %s", output.Status, output.Stderr)
	}
}

// Hard-won: a06334f2e2: redirected bare mj started the daemon and consumed first-launch placement.
func TestRedirectedBareMjLeavesFirstLaunchPlacementUnset(t *testing.T) {
	t.Parallel()
	root := newTempRoot(t, "mj-bare-")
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
	want := []string{"Welcome to Mjolnir", "Run `mj --instance=redirected-bare-mj doctor` for non-interactive validation."}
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
	t.Parallel()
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
  `+core.TestShellGate(t, `"$MJ_TEST_CONTAINER_RELEASE"`)+`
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
	t.Parallel()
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

func TestTheDaemonLaunchMovesFromTheCallerToItsOwnUserScope(t *testing.T) {
	t.Parallel()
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

// rerunTest is the command that runs only the named test of this test
// binary again as a child process (Rust: current_exe with `--exact name`).
// The child has no `mj` build.
func rerunTest(t testing.TB, name string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return setEnv(newCommand(executable, "-test.run=^"+name+"$", "-test.count=1"), rerunVariable, "1")
}

func TestDaemonUnreadableConfigPreservesTelemetryConsent(t *testing.T) {
	t.Setenv("CI", "false")
	t.Setenv("DO_NOT_TRACK", "0")
	storage := upgradeStorage(t)
	config := filepath.Join(storage.path(), "config", "config.toml")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(storage.path(), "data", "telemetry")
	consent := strings.Repeat("a", 32)
	pending := filepath.Join(root, "pending", consent, "event.json")
	if err := os.MkdirAll(filepath.Dir(pending), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "consent"), []byte(consent), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pending, []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	logsDir := filepath.Join(storage.path(), "data", "logs")
	if err := os.MkdirAll(logsDir, 0700); err != nil {
		t.Fatal(err)
	}
	crash := filepath.Join(logsDir, "mj-daemon-20261211T000000Z-123.crash")
	if err := os.WriteFile(crash, []byte("mj-crash {}\npanic: x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := runCaptured(t, upgradeCommand(t, storage, "daemon-run"))
	if result.Status.Success() {
		t.Fatal("daemon accepted unreadable config")
	}
	if !strings.Contains(string(result.Stderr), config) {
		t.Fatalf("config path missing from error: %s", result.Stderr)
	}
	logs, err := filepath.Glob(filepath.Join(storage.path(), "data", "logs", "mj-daemon-*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("daemon logs: %v %v", logs, err)
	}
	diagnostic, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(diagnostic), "telemetry decided") || !strings.Contains(string(diagnostic), "configuration error") {
		t.Fatalf("telemetry decision missing: %s", diagnostic)
	}
	if _, err := os.Stat(crash); err != nil {
		t.Fatalf("crash not retained: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "consent")); err != nil || string(data) != consent {
		t.Fatalf("consent changed: %q %v", data, err)
	}
	if data, err := os.ReadFile(pending); err != nil || string(data) != "pending" {
		t.Fatalf("pending changed: %q %v", data, err)
	}
}

func TestDaemonRecoversConfigRenameBeforeStartupSnapshot(t *testing.T) {
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(storage.path(), "config", "config.toml")
	config := core.DefaultConfig()
	config.Phone.Enabled = false
	config.Profiles["old"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(storage.path(), "profile"))
	if err := config.SaveTo(configPath); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(data, "config-rename.json")
	if err := os.WriteFile(journal, []byte(`{"kind":"profile","old_id":"old","new_id":"new"}`), 0600); err != nil {
		t.Fatal(err)
	}
	startHostDaemon(t, storage)
	recovered, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := recovered.Profiles["new"]; !ok {
		t.Fatal("rename was not recovered")
	}
	if _, ok := recovered.Profiles["old"]; ok {
		t.Fatal("old profile remains")
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("rename journal remains: %v", err)
	}
	stopped := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
	if !stopped.Status.Success() {
		t.Fatal(stopped.Stderr)
	}
}
