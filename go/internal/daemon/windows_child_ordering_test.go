//go:build !windows

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// releaseFakeSSH runs before the test directory is removed, including on failure.
func releaseFakeSSH(t *testing.T, release, entered, exited, pidPath string) {
	t.Helper()
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Errorf("release fake SSH: %v", err)
			return
		}
		if _, err := os.Stat(entered); os.IsNotExist(err) {
			return
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(exited); err == nil {
				return
			}
			if contents, err := os.ReadFile(pidPath); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(contents))); err == nil && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("fake SSH did not exit after release")
	})
}

func TestWindowsChildStartPublishesBeforeAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "upload")
	t.Setenv("MJ_TEST_CHILD_UPLOAD", marker)
	release := filepath.Join(dir, "upload-release")
	t.Setenv("MJ_TEST_CHILD_RELEASE", release)
	exited := filepath.Join(dir, "upload-exited")
	t.Setenv("MJ_TEST_CHILD_EXITED", exited)
	pidPath := filepath.Join(dir, "fake-ssh-pid")
	t.Setenv("MJ_TEST_FAKE_SSH_PID", pidPath)
	releaseFakeSSH(t, release, marker, exited, pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) trap ': > "$MJ_TEST_CHILD_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; : > "$MJ_TEST_CHILD_UPLOAD"; cat >/dev/null; while [ ! -e "$MJ_TEST_CHILD_RELEASE" ]; do sleep 1; done; exit 1;;
 *--hel-run*) exit 1;;
 *) exit 0;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("child preparation")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "win"
	parent.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID}
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	parent.TargetRuntime = &runtime
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	completed := runtimeTestSession("2123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateStopped)
	relation := runtimeTestSubagent(completed.ID, parent.ID)
	relation.RequestKey = "replay"
	if err := store.SaveSubagentSession(&completed, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	preflightCtx, preflightCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer preflightCancel()
	replay, err := state.StartSubagentSession(preflightCtx, sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "replay"})
	if err != nil || replay.ChildSessionID != completed.ID {
		t.Fatalf("completed replay: %+v, %v", replay, err)
	}
	// An invalid profile stops registration after the report-free preflight.
	_, _ = state.StartSubagentSession(preflightCtx, sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindReviewer, ParentSessionID: parent.ID, RequestKey: "report-free", TaskName: "review", ProfileID: "missing", InitialPrompt: "review"})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("report-free request or replay prepared helper: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Errorf("release child upload: %v", err)
		}
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			cancel()
			t.Error("child start did not finish after release")
		}
	})
	go func() {
		defer close(finished)
		_, err := state.StartSubagentSession(ctx, sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "start", TaskName: "task", ProfileID: "codex", InitialPrompt: "work"})
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "child helper upload", func() bool { _, err := os.Stat(marker); return err == nil })
	labels := core.UpgradeGate().ActiveLabels()
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("failed upload succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not finish after release")
	}
	if len(labels) != 0 {
		t.Fatalf("upload held upgrade admission: %v", labels)
	}
}

func TestWindowsChildCloseContinuesAfterPreparationFailure(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "probe")
	release := filepath.Join(dir, "release")
	logPath := filepath.Join(dir, "close.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logFile, nil)))
	defer slog.SetDefault(previousLogger)
	t.Setenv("MJ_TEST_CLOSE_PROBE", marker)
	t.Setenv("MJ_TEST_CLOSE_RELEASE", release)
	exited := filepath.Join(dir, "probe-exited")
	t.Setenv("MJ_TEST_CLOSE_EXITED", exited)
	pidPath := filepath.Join(dir, "fake-ssh-pid")
	t.Setenv("MJ_TEST_FAKE_SSH_PID", pidPath)
	releaseFakeSSH(t, release, marker, exited, pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *) trap ': > "$MJ_TEST_CLOSE_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; : > "$MJ_TEST_CLOSE_PROBE"; while [ ! -e "$MJ_TEST_CLOSE_RELEASE" ]; do sleep 1; done; exit 255;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("child close preparation")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("1123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "win"
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	child.TargetRuntime = &runtime
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	reached, resume, remove := hookPair(&childCloseBeforeCommitTestHook)
	defer remove()
	closeCtx, closeCancel := context.WithCancel(t.Context())
	defer closeCancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Errorf("release close probe: %v", err)
		}
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			if task := owner.lifecycle[child.ID]; task != nil {
				task.control.RequestCancel("test cleanup")
			}
			return struct{}{}
		})
		select {
		case resume <- struct{}{}:
		default:
		}
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			closeCancel()
			t.Error("child close did not finish after release")
		}
	})
	go func() {
		defer close(finished)
		done <- state.CloseSubagentRequest(closeCtx, child.ID, parent.ID, "close")
	}()
	pollDaemonTest(t, daemonTestWait, "close helper probe", func() bool { _, err := os.Stat(marker); return err == nil })
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("close preparation held upgrade admission: %v", labels)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitHook(t, reached, "close after failed helper preparation")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("unreachable host was not probed: %v", err)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "could not prepare Windows cleanup worker") {
		t.Fatalf("missing preparation warning: %s", logData)
	}
	control := withOwner(state, func(owner *runtimeStateOwner) LifecycleControl { return owner.lifecycle[child.ID].control })
	if !control.RequestCancel("test complete") {
		t.Error("close could not be cancelled")
	}
	resume <- struct{}{}
	if err := <-done; err == nil {
		t.Fatal("cancelled close unexpectedly succeeded")
	}
}

func TestWindowsWakePreparationYieldsToHandoff(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "upload")
	release := filepath.Join(dir, "release")
	exited := filepath.Join(dir, "exited")
	t.Setenv("MJ_TEST_WAKE_UPLOAD", marker)
	t.Setenv("MJ_TEST_WAKE_RELEASE", release)
	t.Setenv("MJ_TEST_WAKE_EXITED", exited)
	pidPath := filepath.Join(dir, "fake-ssh-pid")
	t.Setenv("MJ_TEST_FAKE_SSH_PID", pidPath)
	releaseFakeSSH(t, release, marker, exited, pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) trap ': > "$MJ_TEST_WAKE_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; : > "$MJ_TEST_WAKE_UPLOAD"; cat >/dev/null; while [ ! -e "$MJ_TEST_WAKE_RELEASE" ]; do sleep 1; done; exit 1;;
 *--hel-run*) exit 1;;
 *) exit 0;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("wake handoff")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("1123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "win"
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	child.TargetRuntime = &runtime
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Errorf("release wake upload: %v", err)
		}
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("wake did not finish after release")
		}
	})
	go func() { defer close(finished); done <- state.UnparkSubagent(ctx, child.ID) }()
	pollDaemonTest(t, daemonTestWait, "wake helper upload", func() bool { _, err := os.Stat(marker); return err == nil })
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("wake upload held upgrade admission: %v", labels)
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	if err := state.UnparkSubagent(ctx, child.ID); err == nil {
		t.Fatal("wake admitted during handoff")
	} else if refusal, ok := core.RefusalOf(err); !ok {
		t.Fatalf("wake during handoff = %v", err)
	} else if code, _ := refusal.Code(); code != core.HandoffRefusalCode || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("wake during handoff = %v", err)
	}
	select {
	case err := <-done:
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("wake handoff error = %v", err)
		}
		code, _ := refusal.Code()
		if code != core.HandoffRefusalCode || !strings.Contains(err.Error(), "retry") {
			t.Fatalf("wake handoff refusal = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handoff did not cancel wake preparation")
	}
}
