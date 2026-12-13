//go:build !windows

package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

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
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_CHILD_UPLOAD"; while [ ! -e "$MJ_TEST_CHILD_RELEASE" ]; do sleep 1; done; exit 1;;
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
	replay, err := state.StartSubagentSession(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "replay"})
	if err != nil || replay.ChildSessionID != completed.ID {
		t.Fatalf("completed replay: %+v, %v", replay, err)
	}
	// An invalid profile stops registration after the report-free preflight.
	_, _ = state.StartSubagentSession(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindReviewer, ParentSessionID: parent.ID, RequestKey: "report-free", TaskName: "review", ProfileID: "missing", InitialPrompt: "review"})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("report-free request or replay prepared helper: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := state.StartSubagentSession(ctx, sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "start", TaskName: "task", ProfileID: "codex", InitialPrompt: "work"})
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "child helper upload", func() bool { _, err := os.Stat(marker); return err == nil })
	labels := core.UpgradeGate().ActiveLabels()
	cancel()
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled upload succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not cancel")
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
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *) : > "$MJ_TEST_CLOSE_PROBE"; while [ ! -e "$MJ_TEST_CLOSE_RELEASE" ]; do sleep 1; done; exit 255;;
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
	done := make(chan error, 1)
	go func() { done <- state.CloseSubagentRequest(t.Context(), child.ID, parent.ID, "close") }()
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
