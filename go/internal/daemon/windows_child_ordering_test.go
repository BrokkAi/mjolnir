//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// installWindowsOrderingSSH makes the shared-connection check behave like ssh
// before dispatching the test-specific remote commands. The fake runs through
// the checked-in dispatcher: a test never execs a file it has just written
// (core.InstallFakeCommand).
func installWindowsOrderingSSH(t *testing.T, bin, script string) {
	t.Helper()
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDirectory, Directory: core.ShortTempDir(t)})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	script = strings.Replace(script, "#!/bin/sh\n", "#!/bin/sh\ncase \" $* \" in *\" -O check \"*) exit 0 ;; esac\n", 1)
	core.InstallScriptOnlyFake(bin, "ssh", script)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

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
 *tar.exe*) trap ': > "$MJ_TEST_CHILD_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; : > "$MJ_TEST_CHILD_UPLOAD"; cat >/dev/null; ` + core.TestShellGate(t, `"$MJ_TEST_CHILD_RELEASE"`) + `
 exit 1;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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

func TestWindowsChildCloseStopsBeforeAdmissionAfterPreparationFailure(t *testing.T) {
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
 *) trap ': > "$MJ_TEST_CLOSE_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; : > "$MJ_TEST_CLOSE_PROBE"; ` + core.TestShellGate(t, `"$MJ_TEST_CLOSE_RELEASE"`) + `
 exit 255;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	_, resume, remove := hookPair(&childCloseBeforeCommitTestHook)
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
	if err := <-done; err == nil {
		t.Fatal("close succeeded after preparation failed")
	}
	saved := resumeDurableRecord(t, child.ID)
	if saved.State != core.SessionStateParked {
		t.Fatalf("child state changed: %v", saved.State)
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
 *tar.exe*) trap ': > "$MJ_TEST_WAKE_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; printf x >> "$MJ_TEST_WAKE_UPLOAD"; cat >/dev/null; ` + core.TestShellGate(t, `"$MJ_TEST_WAKE_RELEASE"`) + `
 exit 1;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	go func() { defer close(finished); done <- state.UnparkSession(ctx, child.ID) }()
	pollDaemonTest(t, daemonTestWait, "wake helper upload", func() bool { _, err := os.Stat(marker); return err == nil })
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("wake upload held upgrade admission: %v", labels)
	}
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	waiterDone := make(chan error, 1)
	go func() { waiterDone <- state.UnparkSession(waiterCtx, child.ID) }()
	select {
	case err := <-waiterDone:
		t.Fatalf("second wake did not join preparation: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled wake waiter did not return")
	}
	upload, err := os.ReadFile(marker)
	if err != nil || string(upload) != "x" {
		t.Fatalf("preparation uploads = %q, %v", upload, err)
	}
	joinedDone := make(chan error, 1)
	go func() { joinedDone <- state.UnparkSession(ctx, child.ID) }()
	select {
	case err := <-joinedDone:
		t.Fatalf("joined wake returned before preparation ended: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	if err := state.UnparkSession(ctx, child.ID); err == nil {
		t.Fatal("wake admitted during handoff")
	} else if refusal, ok := core.RefusalOf(err); !ok {
		t.Fatalf("wake during handoff = %v", err)
	} else if code, _ := refusal.Code(); code != core.HandoffRefusalCode {
		t.Fatalf("wake during handoff = %v", err)
	}
	select {
	case err := <-done:
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("wake handoff error = %v", err)
		}
		code, _ := refusal.Code()
		if code != core.HandoffRefusalCode {
			t.Fatalf("wake handoff refusal = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handoff did not cancel wake preparation")
	}
	select {
	case err := <-joinedDone:
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("joined wake handoff error = %v", err)
		}
		if code, _ := refusal.Code(); code != core.HandoffRefusalCode {
			t.Fatalf("joined wake handoff error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("joined wake did not finish")
	}
	notices, err := store.LoadSessionNotices(child.ID)
	if err != nil || len(notices) != 0 {
		t.Fatalf("wake handoff notices = %v, %v", notices, err)
	}
}

func TestWindowsChildStartRepreparesChangedMachineSSHOptions(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	oldMarker, newMarker := filepath.Join(dir, "old"), filepath.Join(dir, "new")
	oldRelease, newRelease := filepath.Join(dir, "old-release"), filepath.Join(dir, "new-release")
	oldExit, newExit := filepath.Join(dir, "old-exit"), filepath.Join(dir, "new-exit")
	oldPID, newPID := filepath.Join(dir, "old-pid"), filepath.Join(dir, "new-pid")
	reportMarker := filepath.Join(dir, "report")
	t.Setenv("MJ_ORDER_REPORT", reportMarker)
	for name, value := range map[string]string{"MJ_ORDER_OLD": oldMarker, "MJ_ORDER_NEW": newMarker, "MJ_ORDER_OLD_RELEASE": oldRelease, "MJ_ORDER_NEW_RELEASE": newRelease, "MJ_ORDER_OLD_EXIT": oldExit, "MJ_ORDER_NEW_EXIT": newExit, "MJ_ORDER_OLD_PID": oldPID, "MJ_ORDER_NEW_PID": newPID} {
		t.Setenv(name, value)
	}
	releaseFakeSSH(t, oldRelease, oldMarker, oldExit, oldPID)
	releaseFakeSSH(t, newRelease, newMarker, newExit, newPID)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*)
   case "$*" in
    *IdentitiesOnly=yes*) trap ': > "$MJ_ORDER_OLD_EXIT"' 0; printf '%s' "$$" > "$MJ_ORDER_OLD_PID"; : > "$MJ_ORDER_OLD"; cat >/dev/null; ` + core.TestShellGate(t, `"$MJ_ORDER_OLD_RELEASE"`) + `
 exit 1;;
    *IdentitiesOnly=no*) trap ': > "$MJ_ORDER_NEW_EXIT"' 0; printf '%s' "$$" > "$MJ_ORDER_NEW_PID"; : > "$MJ_ORDER_NEW"; cat >/dev/null; ` + core.TestShellGate(t, `"$MJ_ORDER_NEW_RELEASE"`) + `
 exit 1;;
    *) exit 7;;
   esac;;
 *ensure-directory*) : > "$MJ_ORDER_REPORT"; exit 8;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows, ExtraArgs: []string{"-o", "IdentitiesOnly=yes"}}
	win := core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	config.Machines["box"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: `.local\share\hel\workspaces`}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("SSH options change")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "win"
	parent.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID}
	machine := core.MachineID("box")
	parent.MachineID = &machine
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	parent.TargetRuntime = &runtime
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		if err := os.WriteFile(oldRelease, nil, 0600); err != nil {
			t.Errorf("release old: %v", err)
		}
		if err := os.WriteFile(newRelease, nil, 0600); err != nil {
			t.Errorf("release new: %v", err)
		}
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("child start did not finish")
		}
	})
	go func() {
		defer close(finished)
		_, err := state.StartSubagentSession(ctx, sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "change-options", TaskName: "task", ProfileID: "codex", InitialPrompt: "work"})
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "old SSH preparation", func() bool { _, err := os.Stat(oldMarker); return err == nil })
	ssh.ExtraArgs = []string{"-o", "IdentitiesOnly=no"}
	config.Machines["box"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: `.local\share\hel\workspaces`}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldRelease, nil, 0600); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "new SSH preparation", func() bool { _, err := os.Stat(newMarker); return err == nil })
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("preparation held admission: %v", labels)
	}
	if _, err := os.Stat(reportMarker); !os.IsNotExist(err) {
		t.Fatalf("report command reached an unprepared host: %v", err)
	}
	cancel()
	if err := os.WriteFile(newRelease, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled child start succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child start did not stop")
	}
}

func TestWindowsOwnedOrchestratorRefusedBeforeRegistration(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ssh-called")
	t.Setenv("MJ_ORCHESTRATOR_SSH_CALLED", marker)
	script := `#!/bin/sh
: > "$MJ_ORCHESTRATOR_SSH_CALLED"
exit 1
`
	installWindowsOrderingSSH(t, bin, script)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("orchestrator refusal")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	target := "win"
	request := core.SubagentToolRequest{RequestID: "windows-orchestrator", Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "task", Instructions: "work", Target: &target}}
	_, err = state.startOrchestratorSession(t.Context(), parent.ID, request, nil)
	if err == nil || !strings.Contains(err.Error(), "#1791") {
		t.Fatalf("Windows orchestrator error = %v", err)
	}
	children, err := store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 0 {
		t.Fatalf("children=%v err=%v", children, err)
	}
	deliveries, err := store.LoadStartupDeliveries()
	if err != nil || len(deliveries) != 0 {
		t.Fatalf("deliveries=%v err=%v", deliveries, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Windows host was contacted: %v", err)
	}
}

func TestWindowsWakeDrainClosesStagedCandidate(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	linked, blocked, cleaned := filepath.Join(dir, "linked"), filepath.Join(dir, "blocked"), filepath.Join(dir, "cleaned")
	release, exited, pidPath := filepath.Join(dir, "release"), filepath.Join(dir, "exited"), filepath.Join(dir, "pid")
	for k, v := range map[string]string{"MJ_WAKE_LINKED": linked, "MJ_WAKE_BLOCKED": blocked, "MJ_WAKE_CLEANED": cleaned, "MJ_WAKE_RELEASE": release, "MJ_WAKE_EXITED": exited, "MJ_WAKE_PID": pidPath} {
		t.Setenv(k, v)
	}
	releaseFakeSSH(t, release, blocked, exited, pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *windows-store*'"--operation" "digest"'*) printf '%064d\n' 0; exit 0;;
 *windows-store*'"--operation" "link"'*) cat >/dev/null; : > "$MJ_WAKE_LINKED"; exit 0;;
 *windows-store*'"--operation" "remove-pin"'*) : > "$MJ_WAKE_CLEANED"; exit 0;;
 *windows-store*'"--operation" "ensure"'*)
   if [ -e "$MJ_WAKE_LINKED" ]; then trap ': > "$MJ_WAKE_EXITED"' 0; printf '%s' "$$" > "$MJ_WAKE_PID"; : > "$MJ_WAKE_BLOCKED"; ` + core.TestShellGate(t, `"$MJ_WAKE_RELEASE"`) + `
 exit 1; fi
   printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *tar.exe*) cat >/dev/null; exit 0;;
 *windows-store*'"--operation" "verify"'*) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot := workerstaging.WorkerBinarySourceSnapshotCapture(filepath.Join(dir, "cache"), func(arch string, requirement workerstaging.WorkerBinaryRequirement) (workerstaging.WorkerBinaryAvailability, error) {
		if arch == "x86_64" && requirement == workerstaging.WorkerBinaryRequirementWindows {
			return workerstaging.WorkerBinaryAvailabilityLocal{Path: source}, nil
		}
		return nil, errors.New("fixture has only a Windows x86 worker")
	})
	workerstaging.PinnedWorkerBinarySources.Set(snapshot)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("wake candidate handoff")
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
	child.NoProjectMemory = false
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
			t.Errorf("release seed probe: %v", err)
		}
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("wake did not finish")
		}
	})
	go func() { defer close(finished); done <- state.UnparkSession(ctx, child.ID) }()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
waiting:
	for {
		select {
		case err := <-done:
			t.Fatalf("wake ended before staging completed: %v", err)
		case <-deadline.C:
			t.Fatal("staged worker seed probe did not start")
		case <-tick.C:
			if _, err := os.Stat(blocked); err == nil {
				break waiting
			}
		}
	}
	if _, err := os.Stat(linked); err != nil {
		t.Fatalf("candidate was not staged: %v", err)
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	select {
	case err := <-done:
		if _, ok := core.RefusalOf(err); !ok {
			t.Fatalf("handoff error=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handoff did not cancel wake")
	}
	// The wait for the wake gives way to the drain at once; the wake itself
	// removes its staged candidate as its preparation ends.
	startupTestWaitUntil(t, 10*time.Second, "staged candidate removal", func() bool {
		_, err := os.Stat(cleaned)
		return err == nil
	})
}

func TestConcurrentWindowsWakesSharePreparationAndLaunch(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker, release, exited, pidPath := filepath.Join(dir, "upload"), filepath.Join(dir, "release"), filepath.Join(dir, "exited"), filepath.Join(dir, "pid")
	published := filepath.Join(dir, "published")
	for k, v := range map[string]string{"MJ_JOIN_UPLOAD": marker, "MJ_JOIN_RELEASE": release, "MJ_JOIN_EXITED": exited, "MJ_JOIN_PID": pidPath, "MJ_JOIN_PUBLISHED": published} {
		t.Setenv(k, v)
	}
	releaseFakeSSH(t, release, marker, exited, pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) trap ': > "$MJ_JOIN_EXITED"' 0; printf '%s' "$$" > "$MJ_JOIN_PID"; printf x >> "$MJ_JOIN_UPLOAD"; cat >/dev/null; ` + core.TestShellGate(t, `"$MJ_JOIN_RELEASE"`) + `
 : > "$MJ_JOIN_PUBLISHED"; exit 0;;
 *windows-store*'"--operation" "digest"'*) printf '%s\n' "$MJ_JOIN_DIGEST"; exit 0;;
 *windows-store*'"--operation" "ensure"'*) if [ ! -e "$MJ_JOIN_PUBLISHED" ]; then printf 'hel-run-missing\r\n'; exit 1; fi; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_JOIN_DIGEST", digest)
	snapshot := workerstaging.WorkerBinarySourceSnapshotCapture(filepath.Join(dir, "cache"), func(arch string, requirement workerstaging.WorkerBinaryRequirement) (workerstaging.WorkerBinaryAvailability, error) {
		if arch == "x86_64" && requirement == workerstaging.WorkerBinaryRequirementWindows {
			return workerstaging.WorkerBinaryAvailabilityLocal{Path: source}, nil
		}
		return nil, errors.New("fixture has only a Windows x86 worker")
	})
	workerstaging.PinnedWorkerBinarySources.Set(snapshot)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("joined Windows wake")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("1123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "win"
	child.NoProjectMemory = true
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
	var launches atomic.Int32
	acceptance, acceptanceWatch := async.NewWatch(&async.Result[struct{}]{})
	defer acceptance.Close()
	start := lifecycleStart{origin: core.LifecycleOriginAutomatic, phase: lifecyclePhaseExecuting{}}
	started, err := state.admitLifecycleMode(ctx, child.ID, lifecycleKindUnpark, start, acceptanceWatch, admissionModeReplay, false, boxedLifecycleWork(func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		launches.Add(1)
		return daemonLifecycleResultDone{}, nil
	}))
	if err != nil {
		acceptanceWatch.Close()
		t.Fatal(err)
	}
	defer started.acceptance.Close()
	watch := started.result
	defer watch.Close()
	cleanupWatch := watch.Clone()
	t.Cleanup(func() {
		defer cleanupWatch.Close()
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Errorf("release joined wake: %v", err)
		}
		cancel()
		cleanupCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if _, err := runtimeStateWaitLifecycleResult(cleanupCtx, cleanupWatch); errors.Is(err, context.DeadlineExceeded) {
			t.Error("joined wake did not stop")
		}
	})
	pollDaemonTest(t, daemonTestWait, "joined Windows preparation", func() bool { _, err := os.Stat(marker); return err == nil })
	// A queued person's request still takes precedence over automatic wakes.
	person := &lifecycleTicket{origin: core.LifecycleOriginPerson}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycleIntents[child.ID] = append(owner.lifecycleIntents[child.ID], person)
		return struct{}{}
	})
	err = state.UnparkSession(ctx, child.ID)
	(&lifecycleIntent{state: state, sessionID: child.ID, ticket: person}).Drop()
	if err == nil || !strings.Contains(err.Error(), "a person's lifecycle request is waiting") {
		t.Fatalf("wake with a person waiting: %v", err)
	}
	// Hold an automatic admission ticket at the registry boundary while the
	// other wakes arrive. It must not be mistaken for a person's request.
	ticket := &lifecycleTicket{origin: core.LifecycleOriginAutomatic}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycleIntents[child.ID] = append(owner.lifecycleIntents[child.ID], ticket)
		return struct{}{}
	})
	intent := &lifecycleIntent{state: state, sessionID: child.ID, ticket: ticket}
	defer intent.Drop()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	first, second := make(chan error, 1), make(chan error, 1)
	baseline := acceptance.ReceiverCount()
	go func() { first <- state.UnparkSession(firstCtx, child.ID) }()
	pollDaemonTest(t, daemonTestWait, "first wake joins lifecycle", func() bool {
		select {
		case err := <-first:
			t.Fatalf("first wake returned early: %v", err)
		default:
		}
		return acceptance.ReceiverCount() > baseline
	})
	baseline = acceptance.ReceiverCount()
	go func() { second <- state.UnparkSession(ctx, child.ID) }()
	pollDaemonTest(t, daemonTestWait, "second wake joins lifecycle", func() bool {
		select {
		case err := <-second:
			t.Fatalf("second wake returned early: %v", err)
		default:
		}
		return acceptance.ReceiverCount() > baseline
	})
	cancelFirst()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("joined wake: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("joined wake did not finish")
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, watch); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(marker)
	if err != nil || string(contents) != "x" || launches.Load() != 1 {
		t.Fatalf("uploads=%q launches=%d error=%v", contents, launches.Load(), err)
	}
}

func TestWindowsWakePassesPreparedWorkerToRealCallback(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	linked, notice, cleaned := filepath.Join(dir, "linked"), filepath.Join(dir, "notice"), filepath.Join(dir, "cleaned")
	for k, v := range map[string]string{"MJ_WAKE_REAL_LINKED": linked, "MJ_WAKE_REAL_NOTICE": notice, "MJ_WAKE_REAL_CLEANED": cleaned} {
		t.Setenv(k, v)
	}
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in *win.test*) ;; *) exit 6;; esac
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *windows-store*'"--operation" "digest"'*) printf '%064d\n' 0; exit 0;;
 *windows-store*'"--operation" "link"'*) cat >/dev/null; : > "$MJ_WAKE_REAL_LINKED"; exit 0;;
 *windows-store*'"--operation" "remove-pin"'*) : > "$MJ_WAKE_REAL_CLEANED"; exit 0;;
 *remove-worker-root-file*) : > "$MJ_WAKE_REAL_NOTICE"; printf 'hel-run-start\nfixture notice failure\nhel-run-exit: 1\n' >&2; exit 1;;
 *windows-store*'"--operation" "ensure"'*|*windows-store*'"--operation" "verify"'*) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot := workerstaging.WorkerBinarySourceSnapshotCapture(filepath.Join(dir, "cache"), func(arch string, requirement workerstaging.WorkerBinaryRequirement) (workerstaging.WorkerBinaryAvailability, error) {
		if arch == "x86_64" && requirement == workerstaging.WorkerBinaryRequirementWindows {
			return workerstaging.WorkerBinaryAvailabilityLocal{Path: source}, nil
		}
		return nil, errors.New("fixture has only a Windows x86 worker")
	})
	workerstaging.PinnedWorkerBinarySources.Set(snapshot)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("real wake callback")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("1123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "win"
	child.NoProjectMemory = true
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	child.TargetRuntime = &runtime
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err = state.UnparkSession(ctx, child.ID)
	if err == nil || !strings.Contains(err.Error(), "fixture notice failure") {
		t.Fatalf("wake did not reach notice removal: %v", err)
	}
	for _, path := range []string{linked, notice, cleaned} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected wake marker %s: %v", path, err)
		}
	}
}

func TestWindowsChildStartDrainCancelsAndReapsUpload(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker, pidPath := filepath.Join(dir, "upload"), filepath.Join(dir, "pid")
	t.Setenv("MJ_START_DRAIN_MARKER", marker)
	t.Setenv("MJ_START_DRAIN_PID", pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; printf '%s' "$$" > "$MJ_START_DRAIN_PID"; : > "$MJ_START_DRAIN_MARKER"; exec sleep 60;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	workspace, err := store.CreateWorkspace("child start drain")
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
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
			return
		case <-time.After(2 * time.Second):
		}
		if text, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
				if proc, err := os.FindProcess(pid); err == nil {
					_ = proc.Kill()
				}
			}
		}
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("child start did not finish")
		}
	})
	go func() {
		defer close(finished)
		_, err := state.StartSubagentSession(ctx, sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "drain", TaskName: "task", ProfileID: "codex", InitialPrompt: "work"})
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "blocked child helper upload", func() bool { _, err := os.Stat(marker); return err == nil })
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	select {
	case err := <-done:
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("start drain error = %v", err)
		}
		if code, _ := refusal.Code(); code != core.HandoffRefusalCode {
			t.Fatalf("start drain refusal = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("drain did not cancel child upload")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("upload process %d remains: %v", pid, err)
	}
	children, err := store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 0 {
		t.Fatalf("children = %v, %v", children, err)
	}
}

func TestWindowsChildCloseDrainCancelsAndReapsUpload(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker, pidPath := filepath.Join(dir, "upload"), filepath.Join(dir, "pid")
	t.Setenv("MJ_CLOSE_DRAIN_MARKER", marker)
	t.Setenv("MJ_CLOSE_DRAIN_PID", pidPath)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; printf '%s' "$$" > "$MJ_CLOSE_DRAIN_PID"; : > "$MJ_CLOSE_DRAIN_MARKER"; exec sleep 60;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	workspace, err := store.CreateWorkspace("child close drain")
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
	child := runtimeTestSession("1123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "win"
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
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
		cancel()
		select {
		case <-finished:
			return
		case <-time.After(2 * time.Second):
		}
		if text, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
				if proc, err := os.FindProcess(pid); err == nil {
					_ = proc.Kill()
				}
			}
		}
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("child close did not finish")
		}
	})
	go func() {
		defer close(finished)
		err := state.CloseSubagentRequest(ctx, child.ID, parent.ID, "drain")
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "blocked close helper upload", func() bool { _, err := os.Stat(marker); return err == nil })
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	select {
	case err := <-done:
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("close drain error = %v", err)
		}
		if code, _ := refusal.Code(); code != core.HandoffRefusalCode {
			t.Fatalf("close drain refusal = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("drain did not cancel close upload")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("upload process %d remains: %v", pid, err)
	}
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("close admitted during drain: %v", labels)
	}
	if state, found, err := store.LoadSessionState(child.ID); err != nil || !found || state != core.SessionStateParked {
		t.Fatalf("child after drain: %v, %v, %v", state, found, err)
	}
}

func TestWindowsChildCloseRetryJoinsBeforeHostPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker, pidPath := filepath.Join(dir, "ssh-called"), filepath.Join(dir, "pid")
	t.Setenv("MJ_CLOSE_RETRY_MARKER", marker)
	t.Setenv("MJ_CLOSE_RETRY_PID", pidPath)
	script := `#!/bin/sh
printf '%s' "$$" > "$MJ_CLOSE_RETRY_PID"
: > "$MJ_CLOSE_RETRY_MARKER"
exec sleep 60
`
	installWindowsOrderingSSH(t, bin, script)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("close retry")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	const childID = "1123456789abcdef0123456789abcdef"
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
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
	encoded, err := core.SerdeJSON([]string{parent.ID, "close-retry"})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	started, err := state.admitPermanentCloseLifecycle(ctx, child.ID, lifecycleKindSuspend, lifecycleStartRequest(string(encoded), nil, nil).automatic(), nil, true,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(entered)
			<-release
			return nil, errors.New("original close failure")
		})
	if err != nil {
		t.Fatal(err)
	}
	defer started.acceptance.Close()
	defer started.result.Close()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("original close did not start")
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	retry, finished := make(chan error, 1), make(chan struct{})
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		cancel()
		select {
		case <-finished:
			return
		case <-time.After(2 * time.Second):
		}
		if text, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
				if proc, err := os.FindProcess(pid); err == nil {
					_ = proc.Kill()
				}
			}
		}
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("close retry did not finish")
		}
	})
	go func() {
		defer close(finished)
		retry <- state.CloseSubagentRequest(ctx, child.ID, parent.ID, "close-retry")
	}()
	select {
	case err := <-retry:
		t.Fatalf("retry returned before original close: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("retry contacted Windows host: %v", err)
	}
	releaseOnce.Do(func() { close(release) })
	var retryErr error
	select {
	case retryErr = <-retry:
	case <-time.After(10 * time.Second):
		t.Fatal("retry did not join original close")
	}
	_, originalErr := runtimeStateWaitLifecycleResult(ctx, started.result)
	if originalErr == nil || retryErr == nil || !strings.Contains(retryErr.Error(), "original close failure") || !strings.Contains(originalErr.Error(), "original close failure") {
		t.Fatalf("original=%v retry=%v", originalErr, retryErr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("retry contacted Windows host: %v", err)
	}
}

func TestWindowsWakeProbeDeadlineAllowsFreshWake(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "probes")
	t.Setenv("MJ_WAKE_PROBES", marker)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*)
   if [ ! -e "$MJ_WAKE_PROBES" ]; then printf x > "$MJ_WAKE_PROBES"; exec sleep 60; fi
   printf x >> "$MJ_WAKE_PROBES"; exit 1;;
 *) exit 1;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("wake timeout")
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
	control := NewLifecycleControl()
	task := lifecycleTask{state: state, sessionID: child.ID, operationControl: control, cancelled: control.Cancelled}
	prepared, err := task.prepareUnparkWorker(t.Context(), time.Second)
	if err == nil {
		err = prepared.Err
	}
	prepared.Close()
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("wake preparation timeout = %v", err)
	}
	if err := state.UnparkSession(t.Context(), child.ID); err == nil {
		t.Fatal("wake with failed probe unexpectedly succeeded")
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "xx" {
		t.Fatalf("fresh wake probes = %q, %v", data, err)
	}
}

func TestWindowsChildStartRefusesDrainAfterPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "calls")
	t.Setenv("MJ_START_RACE_CALLS", marker)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
printf '%s\n' "$*" >> "$MJ_START_RACE_CALLS"
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *ensure-directory*) printf 'C:\\work\\reports\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *windows-store*'"--operation" "ensure"'*) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	config.Profiles["codex"] = loggedInCodexProfile(t, filepath.Join(dir, "codex"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("child start handoff")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "win"
	parent.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID}
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	parent.TargetRuntime = &runtime
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	project := `C:\work\repo`
	parent.ProjectDirectory = &project
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	request := sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "race", TaskName: "task", ProfileID: "codex", InitialPrompt: "work", Category: "straightforward"}
	prepared, err := prepareChildReportHost(t.Context(), request)
	if err != nil || prepared.locator == nil {
		t.Fatalf("preparation = %+v, %v", prepared, err)
	}
	// A competing request registers the child after we prepared the parent.
	completed := runtimeTestSession("2123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateStopped)
	relation := runtimeTestSubagent(completed.ID, parent.ID)
	relation.RequestKey = request.RequestKey
	if err := store.SaveSubagentSession(&completed, &relation); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	core.UpgradeGate().BeginDraining()
	t.Cleanup(core.UpgradeGate().ExpireDrainForTest)
	_, err = state.startSubagentSessionPrepared(t.Context(), request, prepared, false)
	if !errors.Is(err, errWindowsCreateDestinationChanged) {
		t.Fatalf("expected to re-prepare the registered child during drain, got %v", err)
	}
	replayed, err := state.StartSubagentSession(t.Context(), request)
	if err != nil || replayed.ChildSessionID != completed.ID {
		t.Fatalf("completed replay during drain = %v, %v", replayed, err)
	}
	_, err = state.StartSubagentSession(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindReviewer, ParentSessionID: parent.ID, RequestKey: "review", TaskName: "review", ProfileID: "codex", InitialPrompt: "review"})
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("new report-free reviewer during drain = %v", err)
	}
	fresh := request
	fresh.RequestKey = "fresh"
	_, err = state.startSubagentSessionPrepared(t.Context(), fresh, prepared, false)
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("start during drain = %v", err)
	}
	after, err := os.ReadFile(marker)
	if err != nil || string(after) != string(before) {
		t.Fatalf("SSH during admission: before=%q after=%q, %v", before, after, err)
	}
	children, err := store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 1 || children[0] != completed.ID {
		t.Fatalf("children during drain = %v, %v", children, err)
	}
	// A replay whose child disappeared during preparation must not create
	// a replacement under the admission reserved for durable work.
	replayHost, err := prepareChildReportHost(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSession(completed.ID); err != nil {
		t.Fatal(err)
	}
	missing, err := state.startSubagentSessionPrepared(t.Context(), request, replayHost, true)
	if err != nil || missing != nil {
		t.Fatalf("vanished replay during drain = %v, %v", missing, err)
	}
	children, err = store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 0 {
		t.Fatalf("children after replay disappeared = %v, %v", children, err)
	}
	core.UpgradeGate().ExpireDrainForTest()
	child, err := state.StartSubagentSession(t.Context(), fresh)
	if err != nil {
		t.Fatalf("start after drain: %v", err)
	}
	children, err = store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 1 || children[0] != child.ChildSessionID {
		t.Fatalf("children after drain = %v, %v", children, err)
	}
}

func TestChildCloseRefusesDrainAfterPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "calls")
	t.Setenv("MJ_CLOSE_RACE_CALLS", marker)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
printf '%s\n' "$*" >> "$MJ_CLOSE_RACE_CALLS"
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("close handoff after preparation")
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		name, parent, child string
		windows             bool
	}{
		{"windows", "0123456789abcdef0123456789abcdef", "1123456789abcdef0123456789abcdef", true},
		{"local", "2123456789abcdef0123456789abcdef", "3123456789abcdef0123456789abcdef", false},
	} {
		t.Run(spec.name, func(t *testing.T) {
			parent := runtimeTestSession(spec.parent, workspace.ID, core.SessionStateRunning)
			child := runtimeTestSession(spec.child, workspace.ID, core.SessionStateParked)
			if spec.windows {
				child.TargetTemplateID = "win"
				child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
				runtime := core.TargetRuntimeSettingsFromTemplate(win)
				child.TargetRuntime = &runtime
			} else {
				child.TargetTemplateID = "local"
				child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "worker", child.ID)}
				runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["local"])
				child.TargetRuntime = &runtime
			}
			if err := store.SaveSession(&parent); err != nil {
				t.Fatal(err)
			}
			relation := runtimeTestSubagent(child.ID, parent.ID)
			if err := store.SaveSubagentSession(&child, &relation); err != nil {
				t.Fatal(err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			reached, resume, remove := hookPair(&childClosePreparedTestHook)
			defer remove()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done, finished := make(chan error, 1), make(chan struct{})
			t.Cleanup(func() {
				cancel()
				select {
				case resume <- struct{}{}:
				default:
				}
				select {
				case <-finished:
				case <-time.After(10 * time.Second):
					t.Error("close did not stop")
				}
			})
			go func() { defer close(finished); done <- state.CloseSubagentRequest(ctx, child.ID, parent.ID, "race") }()
			waitHook(t, reached, "close prepared")
			before, err := os.ReadFile(marker)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if spec.windows && len(before) == 0 {
				t.Fatal("Windows host was not prepared")
			}
			if !spec.windows && len(before) > 0 {
				t.Fatal("local preparation contacted SSH")
			}
			core.UpgradeGate().BeginDraining()
			t.Cleanup(core.UpgradeGate().ExpireDrainForTest)
			resume <- struct{}{}
			select {
			case err := <-done:
				if !isUpgradeHandoffRefusal(err) {
					t.Fatalf("close during drain = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("close did not refuse")
			}
			after, err := os.ReadFile(marker)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("SSH during close admission: %q -> %q", before, after)
			}
			if state, found, err := store.LoadSessionState(child.ID); err != nil || !found || state != core.SessionStateParked {
				t.Fatalf("child after refusal = %v, %v, %v", state, found, err)
			}
			remove()
			core.UpgradeGate().ExpireDrainForTest()
			if err := state.CloseSubagentRequest(t.Context(), child.ID, parent.ID, "race"); err != nil {
				t.Fatalf("close retry: %v", err)
			}
			if state, found, err := store.LoadSessionState(child.ID); err != nil || !found || state != core.SessionStateStopped {
				t.Fatalf("child after retry = %v, %v, %v", state, found, err)
			}
		})
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func TestChildCloseRepreparesChangedPlacement(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "calls")
	t.Setenv("MJ_CLOSE_RACE_CALLS", marker)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
printf '%s\n' "$*" >> "$MJ_CLOSE_RACE_CALLS"
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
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
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("close handoff after preparation")
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		name, parent, child string
		windows             bool
	}{
		{"windows", "0123456789abcdef0123456789abcdef", "1123456789abcdef0123456789abcdef", true},
	} {
		t.Run(spec.name, func(t *testing.T) {
			parent := runtimeTestSession(spec.parent, workspace.ID, core.SessionStateRunning)
			child := runtimeTestSession(spec.child, workspace.ID, core.SessionStateParked)
			if spec.windows {
				child.TargetTemplateID = "win"
				child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
				runtime := core.TargetRuntimeSettingsFromTemplate(win)
				child.TargetRuntime = &runtime
			} else {
				child.TargetTemplateID = "local"
				child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "worker", child.ID)}
				runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["local"])
				child.TargetRuntime = &runtime
			}
			if err := store.SaveSession(&parent); err != nil {
				t.Fatal(err)
			}
			relation := runtimeTestSubagent(child.ID, parent.ID)
			if err := store.SaveSubagentSession(&child, &relation); err != nil {
				t.Fatal(err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			reached, resume, remove := hookPair(&childClosePreparedTestHook)
			defer remove()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done, finished := make(chan error, 1), make(chan struct{})
			t.Cleanup(func() {
				cancel()
				select {
				case resume <- struct{}{}:
				default:
				}
				select {
				case <-finished:
				case <-time.After(10 * time.Second):
					t.Error("close did not stop")
				}
			})
			go func() { defer close(finished); done <- state.CloseSubagentRequest(ctx, child.ID, parent.ID, "race") }()
			waitHook(t, reached, "close prepared")
			before, err := os.ReadFile(marker)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if spec.windows && len(before) == 0 {
				t.Fatal("Windows host was not prepared")
			}
			if !spec.windows && len(before) > 0 {
				t.Fatal("local preparation contacted SSH")
			}
			child.Target = core.TargetLocatorSshBare{Host: "other.test", Workspace: `workspaces\` + parent.ID, WorkerID: &child.ID}
			updated := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
			child.TargetRuntime = &updated
			if err := store.SaveSession(&child); err != nil {
				t.Fatal(err)
			}
			remove()
			againReached, againResume, removeAgain := hookPair(&childClosePreparedTestHook)
			defer removeAgain()
			resume <- struct{}{}
			waitHook(t, againReached, "reprepared child close")
			if current, found, err := store.LoadSessionState(child.ID); err != nil || !found || current != core.SessionStateParked {
				t.Fatalf("stale preparation committed child state: %v, %v, %v", current, found, err)
			}
			removeAgain()
			againResume <- struct{}{}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("reprepared child close: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("child close did not finish")
			}
			after, err := os.ReadFile(marker)
			if err != nil || !strings.Contains(string(after), "other.test") {
				t.Fatalf("new host not prepared: %s, %v", after, err)
			}
			if state, found, err := store.LoadSessionState(child.ID); err != nil || !found || state != core.SessionStateStopped {
				t.Fatalf("child after retry = %v, %v, %v", state, found, err)
			}
		})
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func TestWindowsWakeWithMissingPinnedWorkerGivesNeutralGuidance(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	// Override the isolated test's fake worker so preparation still has no build.
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(dir, "missing.exe"))
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf 'MJOLNIR-SSH-SESSION-STARTED\\nAMD64\\n'\n"
	installWindowsOrderingSSH(t, bin, script)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Error: "no worker at daemon startup"},
	}})
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = win
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("wake missing pin")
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
	err = state.UnparkSession(t.Context(), child.ID)
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("wake error is not a refusal: %v", err)
	}
	message := refusal.Message()
	if !strings.Contains(message, "restart the Mjolnir daemon") || !strings.Contains(message, "try again") || strings.Contains(strings.ToLower(message), "destroy") {
		t.Fatalf("wake refusal = %q", message)
	}
}
