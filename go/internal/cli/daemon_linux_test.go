// Port of the Linux-only tests in mj-cli/src/daemon.rs
// (`#[cfg(target_os = "linux")]`).

package cli

import (
	"context"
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
)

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
	<-queued.done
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
	<-second.done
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
	choose := func() *daemonScope {
		return daemonScopeLauncherAt(env, true, 42, "tester", linger)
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
}

func TestWaiterServiceKeepsValuesOutOfArgumentsAndUsesClientInode(t *testing.T) {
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
	waiter, err := hostDaemonCommandWithScope(maps.Clone(environment), true, &daemonScope{systemdRun: systemdRun, runtimeDir: directory}, systemdOomSupport{scope: true, service: true})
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
	pid, _, controlEnvironment, launched, err := launchWaiterService(waiter, environment, true, systemdRun, directory, log, true)
	check(t, err)
	if !launched || pid == nil || *pid != 123 {
		t.Fatalf("launched %v, PID %v", launched, pid)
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
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing argument %q in %q", want, args)
		}
	}
	if strings.Contains(string(captured), "secret value") {
		t.Fatal("a value reached the arguments")
	}
	if !hasAdjacentArguments(argumentsBeforeSeparator(args), "-p", "OOMPolicy=continue") {
		t.Fatalf("the service lacks OOMPolicy=continue: %q", args)
	}
	// The environment arguments Rust builds for a restored login: every name
	// of the login environment plus the client's MJ_CONFIG_DIR, MJ_DATA_DIR
	// and MJ_INSTANCE and the selected runtime and bus, in key order; the
	// only removal is MJ_INSTANCE when it is not set.
	names := slices.Collect(maps.Keys(environment))
	names = append(names, "MJ_CONFIG_DIR", "MJ_DATA_DIR")
	_, instanceSet := os.LookupEnv("MJ_INSTANCE")
	if instanceSet {
		names = append(names, "MJ_INSTANCE")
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
	start := slices.Index(args, "Type=exec")
	end := slices.Index(args, "--working-directory="+waiter.Dir)
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("arguments %q", args)
	}
	if got := args[start+1 : end]; !slices.Equal(got, wantEnvironment) {
		t.Fatalf("environment arguments %q\nwant %q", got, wantEnvironment)
	}
	check(t, os.WriteFile(systemctl, []byte("#!/bin/sh\nprintf '0\\n'\n"), 0o755))
	pid, _, _, launched, err = launchWaiterService(waiter, environment, true, systemdRun, directory, log, false)
	check(t, err)
	if !launched || pid == nil || *pid != 0 {
		t.Fatalf("an exited service reports MainPID zero: launched %v, PID %v", launched, pid)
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
	waiter, err := hostDaemonCommandWithScope(maps.Clone(env), true, &daemonScope{systemdRun: run, runtimeDir: dir}, systemdOomSupport{})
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
		pid, _, _, launched, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
		check(t, err)
		if launched != entry.accepted {
			t.Fatalf("%q: launched %v", entry.reply, launched)
		}
		if launched && pid != nil {
			t.Fatalf("%q: PID %d", entry.reply, *pid)
		}
	}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\ncase \"$*\" in *show-environment*) exit 0;; *) exit 1;; esac\n"), 0o755))
	_, _, _, launched, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
	check(t, err)
	if !launched {
		t.Fatal("query failure with reachable manager stays ambiguous")
	}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\ncase \"$*\" in *show-environment*) exit 0;; *) echo 'Failed to connect to user scope bus via local transport: No such file or directory' >&2; exit 1;; esac\n"), 0o755))
	_, _, _, launched, err = launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
	check(t, err)
	if launched {
		t.Fatal("connection failure must fall back even if the bus recovers")
	}
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	_, _, _, launched, err = launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
	check(t, err)
	if launched {
		t.Fatal("unreachable manager must fall back")
	}
	check(t, os.Remove(ctl))
	_, _, _, launched, err = launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
	check(t, err)
	if !launched {
		t.Fatal("query spawn failure must stay accepted")
	}
}

func TestOomPolicySupportRequiresBothClientAndManagerVersions(t *testing.T) {
	dir := t.TempDir()
	ctl := filepath.Join(dir, "systemctl")
	run := filepath.Join(dir, "systemd-run")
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
		check(t, os.WriteFile(ctl, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", entry.manager)), 0o644))
		check(t, os.WriteFile(run, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", entry.client)), 0o644))
		for _, file := range []string{ctl, run} {
			check(t, os.Chmod(file, 0o755))
		}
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
	script := filepath.Join(dir, "stall")
	pidFile := filepath.Join(dir, "pid")
	check(t, os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\n"+
		"printf '%%s' \"$$\" > \"%s\"\n"+
		"head -c 131072 /dev/zero\n"+
		"head -c 131072 /dev/zero >&2\n"+
		"exec /bin/sleep 30\n", pidFile)), 0o755))
	check(t, os.Chmod(script, 0o755))
	started := time.Now()
	output, err := core.RunWithDeadline(exec.Command(script), 2*time.Second, "systemd command")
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

// A timed-out systemd acknowledgement is ambiguous: unless systemd proves
// the unit is absent, launch waits for the instance owner instead of
// starting a second detached waiter.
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
	waiter, err := hostDaemonCommandWithScope(maps.Clone(environment), true, &daemonScope{systemdRun: run, runtimeDir: dir}, systemdOomSupport{})
	check(t, err)
	timeout := 300 * time.Millisecond
	started := time.Now()
	pid, _, _, launched, err := launchWaiterServiceWithTimeouts(waiter, environment, true, run, dir, filepath.Join(dir, "log"), false, timeout, timeout)
	check(t, err)
	if !launched {
		t.Fatal("a timed-out start must stay ambiguous")
	}
	if pid != nil {
		t.Fatalf("PID %d", *pid)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the start wait is bounded")
	}

	// A successful start whose MainPID query stalls has an unknown PID,
	// not a dead unit.
	check(t, os.WriteFile(run, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	check(t, os.WriteFile(ctl, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o755))
	started = time.Now()
	pid, _, _, launched, err = launchWaiterServiceWithTimeouts(waiter, environment, true, run, dir, filepath.Join(dir, "log"), false, timeout, timeout)
	check(t, err)
	if !launched {
		t.Fatal("an accepted start must still be followed")
	}
	if pid != nil {
		t.Fatalf("PID %d", *pid)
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
		racingOwner:       false,
		servicePIDUnknown: true,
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
		racingOwner:       false,
		servicePIDUnknown: true,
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
	waiter, err := hostDaemonCommandWithScope(maps.Clone(env), true, &daemonScope{systemdRun: run, runtimeDir: dir}, systemdOomSupport{})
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
		pid, unit, environment, launched, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
		check(t, err)
		if !launched || pid != nil {
			t.Fatalf("launched %v, PID %v", launched, pid)
		}
		launchedDaemon := &launchedDaemon{
			pid:               0,
			logOffset:         0,
			container:         nil,
			serviceUnit:       &daemonServiceUnit{unit: unit, runtimeDir: dir, environment: environment},
			racingOwner:       false,
			servicePIDUnknown: true,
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
	_, _, _, _, err := launchWaiterService(waiter, env, true, run, dir, filepath.Join(dir, "log"), false)
	check(t, err)
	captured, err := os.ReadFile(capture)
	check(t, err)
	want := strings.ReplaceAll(strings.ReplaceAll(filepath.Join(data, "daemon-exits"), "$", "$$"), "%", "%%")
	if !slices.Contains(strings.Split(string(captured), "\n"), want) {
		t.Fatalf("missing escaped argument %q in %q", want, captured)
	}
}
