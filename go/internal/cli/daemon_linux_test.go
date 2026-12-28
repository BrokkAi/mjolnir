// Port of the Linux-only tests in mj-cli/src/daemon.rs
// (`#[cfg(target_os = "linux")]`).

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// acceptedWaiterService is the accepted outcome of a waiter service launch,
// failing the test for any other.
func acceptedWaiterService(t *testing.T, outcome waiterServiceOutcome) waiterServiceAccepted {
	t.Helper()
	accepted, ok := outcome.(waiterServiceAccepted)
	if !ok {
		t.Fatalf("expected an accepted service, got %#v", outcome)
	}
	return accepted
}

func TestDetachedDaemonCanLaunchAfterItsClientBinaryIsRemoved(t *testing.T) {
	const stage = "MJ_TEST_REMOVED_DAEMON_EXECUTABLE"
	if directory, ok := os.LookupEnv(stage); ok {
		if pathExists(filepath.Join(directory, "client")) {
			check(t, os.Remove(filepath.Join(directory, "client")))
			executable, err := daemonLaunchExecutable()
			check(t, err)
			command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
			_, err = core.SpawnDetached(command, filepath.Join(directory, "child.log"))
			check(t, err)
			deadline := time.Now().Add(10 * time.Second)
			for !pathExists(filepath.Join(directory, "launched")) {
				if !time.Now().Before(deadline) {
					t.Fatal("detached child did not launch")
				}
				time.Sleep(10 * time.Millisecond)
			}
		} else {
			check(t, os.WriteFile(filepath.Join(directory, "launched"), []byte("ok"), 0o644))
		}
		return
	}
	// Hard-linked beside the test binary rather than copied: a copy's write
	// descriptor is inherited by children other tests fork until they exec,
	// and exec of the copy in that window fails with ETXTBSY.
	testBinary, err := os.Executable()
	check(t, err)
	directory, err := os.MkdirTemp(filepath.Dir(testBinary), "removed-client")
	check(t, err)
	defer os.RemoveAll(directory)
	executable := filepath.Join(directory, "client")
	check(t, os.Link(testBinary, executable))
	command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
	command.Env = append(os.Environ(), stage+"="+directory)
	output, err := core.RunWithInput(command, nil)
	check(t, err)
	if !output.Status.Success() {
		t.Fatalf("%s\n%s", output.Stdout, output.Stderr)
	}
	if !pathExists(filepath.Join(directory, "launched")) {
		t.Fatal("the detached daemon did not launch")
	}
}

func TestCancelledStartupWaitDoesNotRetainTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon-start.lock")
	owner, err := acquireStartGuard(context.Background(), path)
	check(t, err)
	waiter := startAcquiring(exclusive(path))
	if finished, _ := waiter.within(50 * time.Millisecond); finished {
		t.Fatal("the waiter took a lock that was held")
	}
	waiter.cancel()
	if err := <-waiter.done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled waiter ended with %v", err)
	}
	owner.release()
	replacement := startAcquiring(exclusive(path))
	finished, err := replacement.within(2 * time.Second)
	if !finished {
		t.Fatal("the lock stayed held after the waiter was cancelled")
	}
	check(t, err)
	replacement.guard()
}

// Clients that only use the running daemon check it side by side, while a
// client starting or replacing the daemon excludes all of them, and they
// it. This is what lets a burst of reconnecting clients proceed together yet
// still wait for a handoff to publish its daemon.
func TestSharedHoldsOverlapAndExcludeAReplacingClient(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon-start.lock")
	first, err := acquireSharedStartGuard(context.Background(), path)
	check(t, err)
	second := startAcquiring(shared(path))
	finished, err := second.within(2 * time.Second)
	if !finished {
		t.Fatal("a second shared hold waited for the first")
	}
	check(t, err)
	replacing := startAcquiring(exclusive(path))
	if finished, _ := replacing.within(150 * time.Millisecond); finished {
		t.Fatal("an exclusive hold was granted beside shared ones")
	}
	first.release()
	second.guard()
	finished, err = replacing.within(2 * time.Second)
	if !finished {
		t.Fatal("the exclusive hold waited after the shared ones ended")
	}
	check(t, err)
	queued := startAcquiring(shared(path))
	if finished, _ := queued.within(150 * time.Millisecond); finished {
		t.Fatal("a shared hold was granted while a client was replacing the daemon")
	}
	queued.cancel()
	if err := <-queued.done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled shared hold = %v", err)
	}
	replacing.guard()
	last := startAcquiring(shared(path))
	finished, err = last.within(2 * time.Second)
	if !finished {
		t.Fatal("a shared hold waited after the replacement ended")
	}
	check(t, err)
	last.guard()
}

// The restart holds one guard across its stop and its start. That is only
// safe because the lock is not reentrant: a second acquisition inside the
// same process blocks exactly as another process would, so a restart that
// called ConnectOrStart again would wait on itself until the deadline.
func TestTheStartupLockIsNotReentrantWithinOneProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon-start.lock")
	held, err := acquireStartGuard(context.Background(), path)
	check(t, err)
	second := startAcquiring(exclusive(path))
	if finished, _ := second.within(100 * time.Millisecond); finished {
		t.Fatal("a second acquisition in this process must block while the first is held")
	}
	second.cancel()
	if err := <-second.done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled second acquisition = %v", err)
	}
	held.release()
	third := startAcquiring(exclusive(path))
	finished, err := third.within(2 * time.Second)
	if !finished {
		t.Fatal("the lock stayed held after its release")
	}
	check(t, err)
	third.guard()
}

// The keep-alive is a timer, not a user action. It used to call
// ConnectOrStart, which is how a daemon stopped by a restart came back on
// the attached client's older build before the restart could start its own.
// Hard-won: cbbc2e0d: the unattended keep-alive restarted a daemon from a stale client executable.
func TestTheAttachmentKeepAliveReportsAMissingDaemonWithoutStartingOne(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_KEEP_ALIVE_NEVER_STARTS_A_DAEMON") {
		return
	}
	if pathExists(client.MetadataPath()) {
		t.Fatal("this isolated store starts without a daemon")
	}
	cancellation, cancel := context.WithCancel(context.Background())
	attachment := MaintainAttachment(cancellation, "keep-alive-test")
	// tokio's watch receiver sees a change made before it waits; asking for
	// the change channel before reading the value does the same here.
	changed := attachment.Presence.Changed()
	if attachment.Presence.Borrow() == (DaemonPresenceAttached{}) {
		select {
		case <-changed:
		case <-time.After(20 * time.Second):
			t.Fatal("the keep-alive reports within a few ticks")
		}
	}
	if _, missing := attachment.Presence.Borrow().(DaemonPresenceMissing); !missing {
		t.Fatalf("a missing daemon must be reported, not replaced: %#v", attachment.Presence.Borrow())
	}
	cancel()
	_, err := attachment.Task.Join(context.Background())
	check(t, err)
	// Starting a daemon begins by taking the startup lock, which creates
	// this file. Its absence is the proof that no start was attempted; the
	// missing metadata alone would only prove none succeeded.
	if pathExists(core.CurrentDataLayout().DaemonStartLock()) {
		t.Fatal("the keep-alive must never attempt to start a daemon")
	}
	if pathExists(client.MetadataPath()) {
		t.Fatal("the keep-alive must never start a daemon")
	}
}

func TestScopeSelectionChecksManagerProgramAndLinger(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	programs := filepath.Join(dir, "bin")
	linger := filepath.Join(dir, "linger")
	check(t, os.MkdirAll(filepath.Join(runtimeDir, "systemd"), 0o755))
	check(t, os.MkdirAll(programs, 0o755))
	check(t, os.MkdirAll(linger, 0o755))
	env := map[string]string{"PATH": programs, "XDG_RUNTIME_DIR": runtimeDir}
	// No account has this uid, so /run/user/<uid> is absent on any host (42
	// is gdm on Fedora, whose manager socket root can see).
	choose := func() *daemonScope {
		return daemonScopeLauncherAt(env, true, 4000000000, "tester", linger)
	}
	if choose() != nil {
		t.Fatal("missing manager socket")
	}
	check(t, os.WriteFile(filepath.Join(runtimeDir, "systemd/private"), nil, 0o644))
	if choose() != nil {
		t.Fatal("missing systemd-run")
	}
	program := filepath.Join(programs, "systemd-run")
	check(t, os.WriteFile(program, []byte("#!/bin/sh\n"), 0o644))
	check(t, os.Chmod(program, 0o755))
	if choose() != nil {
		t.Fatal("missing linger")
	}
	check(t, os.WriteFile(filepath.Join(linger, "tester"), nil, 0o644))
	if got := choose(); got == nil || *got != (daemonScope{systemdRun: program, runtimeDir: runtimeDir}) {
		t.Fatalf("%+v", got)
	}

	// `link/..` names the parent of the link's target, where the manager
	// socket is, not the directory holding the link.
	links := filepath.Join(dir, "links")
	check(t, os.MkdirAll(filepath.Join(runtimeDir, "sub"), 0o755))
	check(t, os.MkdirAll(links, 0o755))
	check(t, os.Symlink(filepath.Join(runtimeDir, "sub"), filepath.Join(links, "link")))
	env["XDG_RUNTIME_DIR"] = links + "/link/.."
	// The link's target is resolved, so a TMPDIR under a link is too.
	wantRuntimeDir, err := core.EvalSymlinks(runtimeDir)
	check(t, err)
	if got := choose(); got == nil || *got != (daemonScope{systemdRun: program, runtimeDir: wantRuntimeDir}) {
		t.Fatalf("link/..: %+v", got)
	}

	// XDG ignores a relative or empty value, so the uid's /run/user directory,
	// absent here, is checked rather than the working directory.
	t.Chdir(runtimeDir)
	for _, value := range []string{".", ""} {
		env["XDG_RUNTIME_DIR"] = value
		if got := choose(); got != nil {
			t.Fatalf("XDG_RUNTIME_DIR=%q: %+v", value, got)
		}
	}
}

func TestWaiterServiceKeepsValuesOutOfArgumentsAndUsesClientInode(t *testing.T) {
	t.Setenv("MJ_TELEMETRY_DSN", "https://example.invalid/private-dsn")
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("CI", "true")
	directory := t.TempDir()
	capture := filepath.Join(directory, "args")
	systemdRun := filepath.Join(directory, "systemd-run")
	systemctl := filepath.Join(directory, "systemctl")
	check(t, os.WriteFile(systemdRun, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$MJ_TEST_CAPTURE\"\n"), 0o644))
	check(t, os.WriteFile(systemctl, []byte("#!/bin/sh\nprintf '123\\n'\n"), 0o644))
	for _, path := range []string{systemdRun, systemctl} {
		check(t, os.Chmod(path, 0o755))
	}
	environment := map[string]string{
		"PATH":            directory,
		"MJ_TEST_CAPTURE": capture,
		"MJ_TEST_SECRET":  "secret value",
	}
	environment["XDG_RUNTIME_DIR"] = "login-runtime-conflict"
	environment["DBUS_SESSION_BUS_ADDRESS"] = "login-bus-conflict"
	// A session marker and a launcher name the login environment holds. The
	// waiter drops them, but after Rust's env_clear that records no removal,
	// so the service still receives the login values and unsets nothing.
	environment["MJ_SESSION_ID"] = "login-session"
	environment["MJ_DAEMON_TOKEN"] = "login-token"
	waiter, err := hostDaemonCommandWithScope(maps.Clone(environment), true, &daemonScope{systemdRun: systemdRun, runtimeDir: directory}, systemdOomSupport{scope: true, service: true}, nil)
	check(t, err)
	if !slices.Contains(waiter.Args[1:], "--scope") {
		t.Fatalf("waiter args %q", waiter.Args)
	}
	if !hasAdjacentArguments(waiter.Args[1:], "-p", "OOMPolicy=continue") {
		t.Fatalf("waiter args %q", waiter.Args)
	}
	selectedBus := "unix:path=" + directory + "/bus"
	for _, entry := range []string{"XDG_RUNTIME_DIR=" + directory, "DBUS_SESSION_BUS_ADDRESS=" + selectedBus} {
		if !slices.Contains(waiter.Env, entry) {
			t.Fatalf("waiter environment lacks %q", entry)
		}
	}
	// The waiter can carry stale values; systemd must still receive the
	// runtime and bus selected for this launch.
	waiter.Env = setCommandEnv(waiter.Env, "XDG_RUNTIME_DIR", "waiter-runtime-conflict")
	waiter.Env = setCommandEnv(waiter.Env, "DBUS_SESSION_BUS_ADDRESS", "waiter-bus-conflict")
	log := filepath.Join(directory, "daemon.log")
	outcome, err := launchWaiterService(waiter, environment, true, systemdRun, directory, log, true, nil)
	check(t, err)
	accepted := acceptedWaiterService(t, outcome)
	pid, controlEnvironment := accepted.pid, accepted.environment
	if pid == nil || *pid != 123 {
		t.Fatalf("PID %v", pid)
	}
	if controlEnvironment["XDG_RUNTIME_DIR"] != directory || controlEnvironment["DBUS_SESSION_BUS_ADDRESS"] != selectedBus {
		t.Fatalf("control environment %v", controlEnvironment)
	}
	if _, ok := controlEnvironment["MJ_TEST_SECRET"]; ok {
		t.Fatal("the control environment kept a login secret")
	}
	captured, err := os.ReadFile(capture)
	check(t, err)
	args := strings.Split(string(captured), "\n")
	for _, want := range []string{
		"--setenv=MJ_TEST_SECRET",
		"Type=exec",
		fmt.Sprintf("/proc/%d/exe", os.Getpid()),
		"--working-directory=" + waiter.Dir,
		"StandardOutput=append:" + log,
		"StandardError=append:" + log,
		"--setenv=MJ_CONFIG_DIR",
		"--setenv=MJ_DATA_DIR",
		"--setenv=DO_NOT_TRACK",
		"--setenv=CI",
		"--setenv=MJ_TELEMETRY_DSN",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing argument %q in %q", want, args)
		}
	}
	cleanEnvironment := 0
	for _, arg := range args {
		if arg == "--clean-environment" {
			cleanEnvironment++
		}
	}
	if cleanEnvironment != 1 {
		t.Fatalf("--clean-environment appears %d times in %q", cleanEnvironment, args)
	}
	if !slices.Contains(args, "--keep-env=MJ_TEST_SECRET") {
		t.Fatalf("missing --keep-env=MJ_TEST_SECRET in %q", args)
	}
	if strings.Contains(string(captured), "secret value") || strings.Contains(string(captured), "private-dsn") {
		t.Fatal("a value reached the arguments")
	}
	if !hasAdjacentArguments(argumentsBeforeSeparator(args), "-p", "OOMPolicy=continue") {
		t.Fatalf("the service lacks OOMPolicy=continue: %q", args)
	}
	// The environment arguments Rust builds for a restored login: every name
	// of the login environment plus the client's MJ_CONFIG_DIR, MJ_DATA_DIR,
	// MJ_INSTANCE, and MJ_DAEMON_PPROF_ADDR (when nonempty) and the selected
	// runtime and bus, in key order; MJ_INSTANCE and MJ_DAEMON_PPROF_ADDR are
	// explicitly unset when absent.
	names := slices.Collect(maps.Keys(environment))
	names = append(names, "MJ_CONFIG_DIR", "MJ_DATA_DIR", "DO_NOT_TRACK", "CI", "MJ_TELEMETRY_DSN")
	_, instanceSet := os.LookupEnv("MJ_INSTANCE")
	if instanceSet {
		names = append(names, "MJ_INSTANCE")
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == "MJ_DAEMON_PPROF_ADDR" })
	if os.Getenv("MJ_DAEMON_PPROF_ADDR") != "" {
		names = append(names, "MJ_DAEMON_PPROF_ADDR")
	}
	slices.Sort(names)
	names = slices.Compact(names)
	// The OOM policy, which this launch asked for, comes right after the
	// service type, as Rust adds it.
	wantEnvironment := []string{"-p", "OOMPolicy=continue"}
	for _, name := range names {
		wantEnvironment = append(wantEnvironment, "--setenv="+name)
	}
	if !instanceSet {
		wantEnvironment = append(wantEnvironment, "-p", "UnsetEnvironment=MJ_INSTANCE")
	}
	if os.Getenv("MJ_DAEMON_PPROF_ADDR") == "" {
		wantEnvironment = append(wantEnvironment, "-p", "UnsetEnvironment=MJ_DAEMON_PPROF_ADDR")
	}
	start := slices.Index(args, "Type=exec")
	end := slices.Index(args, "--working-directory="+waiter.Dir)
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("arguments %q", args)
	}
	if got := args[start+1 : end]; !slices.Equal(got, wantEnvironment) {
		t.Fatalf("environment arguments %q\nwant %q", got, wantEnvironment)
	}
	check(t, os.WriteFile(systemctl, []byte("#!/bin/sh\nprintf '0\\n'\n"), 0o755))
	outcome, err = launchWaiterService(waiter, environment, true, systemdRun, directory, log, false, nil)
	check(t, err)
	pid = acceptedWaiterService(t, outcome).pid
	if pid == nil || *pid != 0 {
		t.Fatalf("an exited service reports MainPID zero: PID %v", pid)
	}
	captured, err = os.ReadFile(capture)
	check(t, err)
	if slices.Contains(argumentsBeforeSeparator(strings.Split(string(captured), "\n")), "OOMPolicy=continue") {
		t.Fatalf("the service carries OOMPolicy=continue without support: %q", captured)
	}
	if client.ProcessIsAlive(*pid) {
		t.Fatal("PID zero is not alive")
	}
}

// Hard-won: #1718: an ambiguous service start raced an adopted fallback.
func TestAmbiguousSystemdStartOnlyFallsBackForInactiveOrMissingUnit(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "systemd-run")
	ctl := filepath.Join(dir, "systemctl")
	state := filepath.Join(dir, "state")
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\n/bin/cat \"$MJ_TEST_UNIT_STATE\"\n"), 0o755))
	for _, path := range []string{run, ctl} {
		check(t, os.Chmod(path, 0o755))
	}
	env := map[string]string{"PATH": dir, "MJ_TEST_UNIT_STATE": state}
	waiter, err := hostDaemonCommandWithScope(maps.Clone(env), true, &daemonScope{systemdRun: run, runtimeDir: dir}, systemdOomSupport{}, nil)
	check(t, err)
	if slices.Contains(waiter.Args[1:], "OOMPolicy=continue") {
		t.Fatalf("waiter args %q", waiter.Args)
	}
	for _, entry := range []struct {
		reply    string
		accepted bool
	}{
		{"LoadState=loaded\nActiveState=active\nJob=\n", true},
		{"LoadState=loaded\nActiveState=activating\nJob=\n", true},
		{"LoadState=loaded\nActiveState=reloading\nJob=\n", true},
		{"LoadState=loaded\nActiveState=inactive\nJob=7 /job/7\n", true},
		{"LoadState=loaded\nActiveState=inactive\nJob=\n", false},
		{"LoadState=loaded\nActiveState=failed\nJob=\n", false},
		{"LoadState=not-found\nActiveState=inactive\nJob=\n", false},
		{"unparseable\n", true},
	} {
		check(t, os.WriteFile(state, []byte(entry.reply), 0o644))
		result, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false, nil)
		check(t, err)
		_, unknown := result.(waiterServiceUnknown)
		if unknown != entry.accepted {
			t.Fatalf("%q: %#v", entry.reply, result)
		}
		if !entry.accepted {
			if _, rejected := result.(waiterServiceRejected); !rejected {
				t.Fatalf("%q: %#v", entry.reply, result)
			}
		}
	}
	unknown := func(message string) {
		t.Helper()
		result, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false, nil)
		check(t, err)
		if _, ok := result.(waiterServiceUnknown); !ok {
			t.Fatalf("%s: %#v", message, result)
		}
	}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\ncase \"$*\" in *show-environment*) exit 0;; *) exit 1;; esac\n"), 0o755))
	unknown("query failure with reachable manager stays ambiguous")
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\ncase \"$*\" in *show-environment*) exit 0;; *) echo 'Failed to connect to user scope bus via local transport: No such file or directory' >&2; exit 1;; esac\n"), 0o755))
	unknown("connection failure must fall back even if the bus recovers")
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	unknown("unreachable manager must fall back")
	check(t, os.Remove(ctl))
	unknown("query spawn failure must stay accepted")
}

func TestOomPolicySupportRequiresBothClientAndManagerVersions(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_SYSTEMD_OOM_VERSIONS") {
		return
	}
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	run := filepath.Join(dir, "systemd-run")
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nprintf '%s\\n' \"$MJ_TEST_MANAGER_VERSION\"\n"), 0o644))
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nprintf '%s\\n' \"$MJ_TEST_CLIENT_VERSION\"\n"), 0o644))
	for _, file := range []string{ctl, run} {
		check(t, os.Chmod(file, 0o755))
	}
	env := map[string]string{"PATH": dir}
	for _, entry := range []struct {
		manager, client string
		service, scope  bool
	}{
		{"239", "systemd 253", false, false},
		{"243", "systemd 253", true, false},
		{"252", "systemd 253", true, false},
		{"253 (distribution)", "systemd 253 (distribution)", true, true},
		{"253", "systemd 252", true, false},
		{"253", "systemd 242", false, false},
		{"invalid", "systemd 253", false, false},
		{"253", "invalid", false, false},
	} {
		env["MJ_TEST_MANAGER_VERSION"] = entry.manager
		env["MJ_TEST_CLIENT_VERSION"] = entry.client
		if got, want := probeSystemdOomSupport(run, env), (systemdOomSupport{service: entry.service, scope: entry.scope}); got != want {
			t.Fatalf("%q/%q: %+v, want %+v", entry.manager, entry.client, got, want)
		}
	}
	check(t, os.Remove(run))
	if got := probeSystemdOomSupport(run, env); got != (systemdOomSupport{}) {
		t.Fatalf("%+v", got)
	}
}

// hasAdjacentArguments reports whether first is directly followed by second
// in args, as Rust's `windows(2).any(..)`.
func hasAdjacentArguments(args []string, first, second string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == first && args[index+1] == second {
			return true
		}
	}
	return false
}

// argumentsBeforeSeparator is args up to the first "--", as Rust's
// `take_while(|arg| *arg != "--")`.
func argumentsBeforeSeparator(args []string) []string {
	if index := slices.Index(args, "--"); index >= 0 {
		return args[:index]
	}
	return args
}

// Hard-won: #1718: a stale user-manager socket stalled launch indefinitely.
func TestManagerProbeDetectsDisconnectionAndBoundsWait(t *testing.T) {
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	env := map[string]string{"PATH": dir}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	check(t, os.Chmod(ctl, 0o755))
	login := map[string]string{"PATH": dir}
	scope := &daemonScope{systemdRun: filepath.Join(dir, "systemd-run"), runtimeDir: dir}
	if probeUserManager(env) == nil {
		t.Fatal("a failing probe reports the manager unreachable")
	}
	if scopeWithLiveManager(login, true, scope) != nil {
		t.Fatal("an unreachable manager drops the scope")
	}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o755))
	started := time.Now()
	if err := probeUserManager(env); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("probe error %v", err)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the probe wait is bounded")
	}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	check(t, probeUserManager(env))
	if got := scopeWithLiveManager(login, true, scope); got == nil || *got != *scope {
		t.Fatalf("a live manager keeps the scope: %v", got)
	}
}

// A stalled systemd client must not hold launch past its deadline, and its
// process group must not survive it. Both pipes carry more than a pipe
// buffer so a serialized drain would deadlock.
func TestBoundedCommandDrainsPipesAndKillsAStalledClient(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	command := exec.Command("/bin/sh", "-c", fmt.Sprintf("printf '%%s' \"$$\" > \"%s\"\n"+
		"head -c 131072 /dev/zero\n"+
		"head -c 131072 /dev/zero >&2\n"+
		"exec /bin/sleep 30\n", pidFile))
	started := time.Now()
	output, err := core.RunWithDeadline(command, 2*time.Second, "systemd command")
	check(t, err)
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the deadline bounds the wait")
	}
	if output.Status != nil {
		t.Fatal("the stalled client was not killed")
	}
	if len(output.Stdout) != 131072 || len(output.Stderr) != 131072 {
		t.Fatalf("stdout %d, stderr %d bytes", len(output.Stdout), len(output.Stderr))
	}
	text, err := os.ReadFile(pidFile)
	check(t, err)
	pid, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	check(t, err)
	if client.ProcessIsAlive(uint32(pid)) {
		t.Fatal("stalled systemd client survived")
	}
}

// A timed-out systemd acknowledgement remains ambiguous even if the unit
// is not yet visible to a query.
func TestTimedOutSystemdQueriesKeepTheStartAmbiguous(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "systemd-run")
	ctl := filepath.Join(dir, "systemctl")
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o755))
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nprintf 'LoadState=loaded\\nActiveState=active\\nJob=\\n'\n"), 0o755))
	for _, path := range []string{run, ctl} {
		check(t, os.Chmod(path, 0o755))
	}
	environment := map[string]string{"PATH": dir}
	waiter, err := hostDaemonCommandWithScope(maps.Clone(environment), true, &daemonScope{systemdRun: run, runtimeDir: dir}, systemdOomSupport{}, nil)
	check(t, err)
	timeout := 300 * time.Millisecond
	settings := waiterServiceSettings{oomPolicy: false, startTimeout: timeout, queryTimeout: timeout}
	started := time.Now()
	outcome, err := launchWaiterServiceWithTimeouts(waiter, environment, true, run, dir, filepath.Join(dir, "log"), settings, nil)
	check(t, err)
	if _, ok := outcome.(waiterServiceUnknown); !ok {
		t.Fatalf("outcome %#v", outcome)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the start wait is bounded")
	}

	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nprintf 'LoadState=not-found\\nActiveState=inactive\\nJob=\\n'\n"), 0o755))
	outcome, err = launchWaiterServiceWithTimeouts(waiter, environment, true, run, dir, filepath.Join(dir, "log"), settings, nil)
	check(t, err)
	if _, ok := outcome.(waiterServiceUnknown); !ok {
		t.Fatalf("outcome %#v", outcome)
	}

	// A successful start whose MainPID query stalls has an unknown PID,
	// not a dead unit.
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o755))
	started = time.Now()
	outcome, err = launchWaiterServiceWithTimeouts(waiter, environment, true, run, dir, filepath.Join(dir, "log"), settings, nil)
	check(t, err)
	if accepted := acceptedWaiterService(t, outcome); accepted.pid != nil {
		t.Fatalf("PID %d", *accepted.pid)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the MainPID wait is bounded")
	}
}

// Hard-won: #1718: an unknown MainPID masked a later exited unit.
func TestUnknownWaiterRechecksUnitOnEachLivenessPoll(t *testing.T) {
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	state := filepath.Join(dir, "state")
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\n/bin/cat \"$MJ_TEST_UNIT_STATE\"\n"), 0o755))
	check(t, os.Chmod(ctl, 0o755))
	environment := map[string]string{"PATH": dir, "MJ_TEST_UNIT_STATE": state}
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       &daemonServiceUnit{unit: "mj-daemon-test", runtimeDir: dir, environment: environment},
		servicePIDUnknown: true,
		startedAt:         nil,
		priorDaemonLogs:   map[string]struct{}{},
		launchID:          nil,
	}
	check(t, os.WriteFile(state, []byte("LoadState=loaded\nActiveState=active\nJob=\n"), 0o644))
	if !launched.isAlive(context.Background()) {
		t.Fatal("an active unit is alive")
	}
	for _, reply := range []string{
		"LoadState=loaded\nActiveState=inactive\nJob=\n",
		"LoadState=loaded\nActiveState=failed\nJob=\n",
		"LoadState=not-found\nActiveState=inactive\nJob=\n",
	} {
		check(t, os.WriteFile(state, []byte(reply), 0o644))
		if launched.isAlive(context.Background()) {
			t.Fatalf("%q is not alive", reply)
		}
	}
}

// Hard-won: #1718: cleanup tried stopping units already collected by systemd.
func TestFailedWaiterStopsOnlyAStillLoadedService(t *testing.T) {
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	state := filepath.Join(dir, "state")
	stopped := filepath.Join(dir, "stopped")
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\ncase \"$*\" in *show*) /bin/cat \"$MJ_TEST_UNIT_STATE\";; *stop*) : > \"$MJ_TEST_STOPPED\";; esac\n"), 0o755))
	check(t, os.Chmod(ctl, 0o755))
	environment := map[string]string{"PATH": dir, "MJ_TEST_UNIT_STATE": state, "MJ_TEST_STOPPED": stopped}
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       &daemonServiceUnit{unit: "mj-daemon-test", runtimeDir: dir, environment: environment},
		servicePIDUnknown: true,
		startedAt:         nil,
		priorDaemonLogs:   map[string]struct{}{},
		launchID:          nil,
	}
	check(t, os.WriteFile(state, []byte("not-found\n"), 0o644))
	launched.stopFailedService(context.Background())
	if pathExists(stopped) {
		t.Fatal("a collected unit is not stopped")
	}
	check(t, os.WriteFile(state, []byte("loaded\n"), 0o644))
	launched.stopFailedService(context.Background())
	if !pathExists(stopped) {
		t.Fatal("a loaded unit is stopped")
	}
}

func TestFailedWaiterServiceCleanupBoundsShowAndStop(t *testing.T) {
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	check(t, os.WriteFile(ctl, []byte(""), 0o755))
	marker := filepath.Join(dir, "reached")
	environment := map[string]string{"PATH": dir, "MJ_TEST_REACHED": marker}
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       &daemonServiceUnit{unit: "mj-daemon-test", runtimeDir: dir, environment: environment},
		servicePIDUnknown: true,
		startedAt:         nil,
		priorDaemonLogs:   map[string]struct{}{},
		launchID:          nil,
	}
	for _, script := range []string{
		"#!/bin/sh\n: > \"$MJ_TEST_REACHED\"; exec /bin/sleep 30\n",
		"#!/bin/sh\ncase \"$*\" in *show*) echo loaded;; *stop*) : > \"$MJ_TEST_REACHED\"; exec /bin/sleep 30;; esac\n",
	} {
		check(t, os.WriteFile(ctl, []byte(script), 0o755))
		finished := make(chan struct{})
		go func() {
			launched.stopFailedService(context.Background())
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(systemdQueryTimeout + 3*time.Second):
			t.Fatal("service cleanup did not time out")
		}
		if !pathExists(marker) {
			t.Fatal("systemctl did not reach the stalled operation")
		}
		check(t, os.Remove(marker))
	}
}

// Hard-won: #1718: systemd created daemon logs with permissive default mode.
func TestServicePreparesOwnerOnlyLogBeforeStart(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "new", "daemon.log")
	check(t, prepareDaemonLog(log))
	info, err := os.Stat(log)
	check(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	check(t, os.Chmod(log, 0o644))
	check(t, prepareDaemonLog(log))
	info, err = os.Stat(log)
	check(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
}

// Hard-won: #1718: failed or malformed MainPID queries were mistaken for exit.
func TestUnknownSystemdMainPIDKeepsWaitingWithoutStoppingTheUnit(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "systemd-run")
	ctl := filepath.Join(dir, "systemctl")
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	check(t, os.Chmod(run, 0o755))
	env := map[string]string{"PATH": dir}
	waiter, err := hostDaemonCommandWithScope(maps.Clone(env), true, &daemonScope{systemdRun: run, runtimeDir: dir}, systemdOomSupport{}, nil)
	check(t, err)
	for _, script := range []*string{
		pointer("#!/bin/sh\nprintf 'invalid\\n'\n"),
		pointer("#!/bin/sh\nexit 1\n"),
		nil,
	} {
		if script != nil {
			check(t, os.WriteFile(ctl, []byte(*script), 0o755))
			check(t, os.Chmod(ctl, 0o755))
		} else {
			check(t, os.Remove(ctl))
		}
		outcome, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false, nil)
		check(t, err)
		accepted := acceptedWaiterService(t, outcome)
		if accepted.pid != nil {
			t.Fatalf("PID %v", accepted.pid)
		}
		launchedDaemon := &launchedDaemon{
			pid:               0,
			logOffset:         0,
			container:         nil,
			serviceUnit:       &daemonServiceUnit{unit: accepted.unit, runtimeDir: dir, environment: accepted.environment},
			servicePIDUnknown: true,
			startedAt:         nil,
			priorDaemonLogs:   map[string]struct{}{},
			launchID:          nil,
		}
		if !launchedDaemon.isAlive(context.Background()) {
			t.Fatal("an unknown service PID keeps waiting")
		}
	}
}

// Hard-won: #1718: systemd expanded literal path components in waiter arguments.
func TestWaiterServiceEscapesLiteralDataDirectoryArguments(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "systemd-run")
	ctl := filepath.Join(dir, "systemctl")
	capture := filepath.Join(dir, "args")
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$MJ_TEST_CAPTURE\"\n"), 0o755))
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nprintf '123\\n'\n"), 0o755))
	for _, path := range []string{run, ctl} {
		check(t, os.Chmod(path, 0o755))
	}
	data := filepath.Join(dir, "${HOME}", "%h")
	env := map[string]string{"PATH": dir, "MJ_TEST_CAPTURE": capture, "MJ_DATA_DIR": data}
	waiter := exec.Command("/bin/true", "daemon-wait-exit", "--exit-dir", filepath.Join(data, "daemon-exits"))
	waiter.Dir = dir
	_, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false, nil)
	check(t, err)
	captured, err := os.ReadFile(capture)
	check(t, err)
	want := strings.ReplaceAll(strings.ReplaceAll(filepath.Join(data, "daemon-exits"), "$", "$$"), "%", "%%")
	if !slices.Contains(strings.Split(string(captured), "\n"), want) {
		t.Fatalf("missing escaped argument %q in %q", want, captured)
	}
}

func TestFailedServiceFallsBackOnlyIfWaiterLaunchIsUnclaimed(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_SERVICE_LAUNCH_CLAIM") {
		return
	}
	dir := t.TempDir()
	run := filepath.Join(dir, "systemd-run")
	ctl := filepath.Join(dir, "systemctl")
	state := filepath.Join(dir, "state")
	lock := filepath.Join(dir, "waiter.lock")
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\n/bin/cat \"$MJ_TEST_UNIT_STATE\"\n"), 0o755))
	for _, path := range []string{run, ctl} {
		check(t, os.Chmod(path, 0o755))
	}
	environment := map[string]string{"PATH": dir, "MJ_TEST_UNIT_STATE": state}
	waiter := exec.Command("/bin/true")
	waiter.Dir = dir
	launch := func() waiterServiceOutcome {
		t.Helper()
		outcome, err := launchWaiterServiceWithTimeouts(waiter, environment, true, run, dir, filepath.Join(dir, "log"),
			waiterServiceSettings{oomPolicy: false, startTimeout: 2 * time.Second, queryTimeout: 2 * time.Second}, &lock)
		check(t, err)
		return outcome
	}
	for _, reply := range []string{
		"LoadState=loaded\nActiveState=inactive\nJob=\n",
		"LoadState=not-found\nActiveState=inactive\nJob=\n",
	} {
		check(t, os.WriteFile(state, []byte(reply), 0o644))
		check(t, os.WriteFile(lock, []byte(""), 0o644))
		if outcome := launch(); !isRejectedWaiterService(outcome) {
			t.Fatalf("an unclaimed launch is rejected: %#v", outcome)
		}
		held, err := core.AcquireFileLockBlocking(lock)
		check(t, err)
		if outcome := launch(); !isUnknownWaiterService(outcome) {
			t.Fatalf("a locked launch stays ambiguous: %#v", outcome)
		}
		dropFileLock(held)
		check(t, os.WriteFile(lock, []byte("123\n"), 0o644))
		if outcome := launch(); !isUnknownWaiterService(outcome) {
			t.Fatalf("a claimed launch stays ambiguous: %#v", outcome)
		}
		check(t, os.Remove(lock))
		if outcome := launch(); !isUnknownWaiterService(outcome) {
			t.Fatalf("a missing launch lock stays ambiguous: %#v", outcome)
		}
	}
}

func isRejectedWaiterService(outcome waiterServiceOutcome) bool {
	_, ok := outcome.(waiterServiceRejected)
	return ok
}

func isUnknownWaiterService(outcome waiterServiceOutcome) bool {
	_, ok := outcome.(waiterServiceUnknown)
	return ok
}

func TestRejectedServiceFallbackRechecksUserManager(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_FALLBACK_REPROBES_MANAGER") {
		return
	}
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	run := filepath.Join(dir, "systemd-run")
	live := filepath.Join(dir, "live")
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nif [ \"$2\" = show-environment ]; then test -f \"$MJ_TEST_MANAGER\"; else echo 255; fi\n"), 0o755))
	check(t, os.WriteFile(run, []byte("#!/bin/sh\necho 'systemd 255'\n"), 0o755))
	for _, path := range []string{ctl, run} {
		check(t, os.Chmod(path, 0o755))
	}
	environment := map[string]string{
		"PATH":            dir,
		"MJ_TEST_MANAGER": live,
		"MJ_DAEMON_TOKEN": "discard me",
	}
	scope := &daemonScope{systemdRun: run, runtimeDir: dir}
	id := strings.Repeat("a", 64)
	check(t, os.WriteFile(live, []byte(""), 0o644))
	if scopeWithLiveManager(environment, true, scope) == nil {
		t.Fatal("a live manager keeps the scope")
	}
	check(t, os.Remove(live))
	direct, err := buildDetachedFallbackCommand(maps.Clone(environment), true, scope, id)
	check(t, err)
	args := direct.Args[1:]
	if slices.Contains(args, "--scope") {
		t.Fatalf("the scope survived a dead manager: %q", args)
	}
	if !hasAdjacentArguments(args, "--launch-id", id) {
		t.Fatalf("no launch ID in %q", args)
	}
	if args[len(args)-1] != "daemon-run" {
		t.Fatalf("last argument %q", args[len(args)-1])
	}
	for _, entry := range direct.Env {
		if strings.HasPrefix(entry, "MJ_DAEMON_TOKEN=") {
			t.Fatalf("launcher environment %q survived", entry)
		}
	}

	check(t, os.WriteFile(live, []byte(""), 0o644))
	scoped, err := buildDetachedFallbackCommand(maps.Clone(environment), true, scope, id)
	check(t, err)
	args = scoped.Args[1:]
	if !slices.Contains(args, "--scope") {
		t.Fatalf("a live manager keeps the scope: %q", args)
	}
	if !slices.Contains(args, run) {
		t.Fatalf("the launcher %q is missing in %q", run, args)
	}
	if !hasAdjacentArguments(args, "--launch-id", id) {
		t.Fatalf("no launch ID in %q", args)
	}
	for _, entry := range scoped.Env {
		if strings.HasPrefix(entry, "MJ_DAEMON_TOKEN=") {
			t.Fatalf("launcher environment %q survived", entry)
		}
	}
}

func TestRejectedServiceWithFailedFallbackReportsExitPromptly(t *testing.T) {
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       nil,
		servicePIDUnknown: false,
		startedAt:         nil,
		priorDaemonLogs:   map[string]struct{}{},
		launchID:          nil,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	outcome := waitForReadyDaemon(ctx,
		launched.isAlive,
		func(context.Context) (struct{}, error) { return struct{}{}, errors.New("not ready") },
		func(time.Duration) {},
	)
	if ctx.Err() != nil {
		t.Fatal("a rejected service must not wait for the readiness deadline")
	}
	if outcome.kind != startupOutcomeExited {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestDoctorSmokeReportsImageWait(t *testing.T) {
	const image = "example.invalid/doctor:1"
	const want = "Waiting for image " + image + " to finish downloading"
	const child = "MJ_TEST_DOCTOR_IMAGE_WAIT"
	if os.Getenv(child) == "" {
		root := t.TempDir()
		check(t, os.WriteFile(filepath.Join(root, "docker"), []byte(`#!/bin/sh
echo '{"ServerVersion":"28","OSType":"linux"}'
`), 0755))
		check(t, os.WriteFile(filepath.Join(root, "sh"), []byte("#!/bin/sh\nexit 0\n"), 0755))
		targets.NewIsolatedTest(t.Name()).IsolatedStore(root).Env(child, "1").
			Env("HOME", root).Env("TMPDIR", root).Env("PATH", root).Run(t)
		return
	}
	check(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0700))
	check(t, os.WriteFile(core.ConfigPath(), []byte(fmt.Sprintf(`version = %d
[targets.docker]
kind = "docker"
machine = "local"
image = %q
`, core.ConfigVersion, image)), 0600))
	lock := targets.ImagePullMutex(&core.ImageHost{Kind: core.ImageHostLocalDocker}, image)
	guard, err := targets.HoldImagePull(lock, func() bool { return false }, func() {})
	check(t, err)
	defer guard.Release()

	report, err := os.CreateTemp(t.TempDir(), "report")
	check(t, err)
	defer report.Close()
	stdout := os.Stdout
	os.Stdout = report
	defer func() { os.Stdout = stdout }()
	captureNoticeStderr()
	done := make(chan error, 1)
	go func() { done <- doctor(t.Context(), doctorArgs{smoke: true, json: true}) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		terminalNotices.mu.Lock()
		waiting := slices.Contains(*terminalNotices.stderr, want)
		terminalNotices.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("doctor did not report %q before release", want)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	guard.Release()
	result := <-done // Other prerequisites are intentionally missing.
	output, err := os.ReadFile(report.Name())
	check(t, err)
	if notices := takeNoticeStderr(); !slices.Equal(notices, []string{want}) {
		t.Errorf("stderr notices %q, want only %q", notices, want)
	}
	if !json.Valid(output) {
		t.Fatalf("invalid JSON on stdout (doctor returned %v): %s", result, output)
	}
}
