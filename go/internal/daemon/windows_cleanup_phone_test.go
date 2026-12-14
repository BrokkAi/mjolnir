//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestCancelledPhoneCreateStopsWindowsCleanupPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "upload-started")
	t.Setenv("MJ_TEST_BLOCKED_UPLOAD", marker)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_BLOCKED_UPLOAD"; while :; do sleep 1; done;;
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
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(dir, "profile"))
	config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Cancelled Windows create")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	project := t.TempDir()
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	managed := false
	request := client.CreateSessionRequest{CreateManagedWorktree: &managed, Subagents: &policy, WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "winbox", AdditionalMounts: []core.AdditionalMount{}, Title: "cancel create"}
	control := NewLifecycleControl()
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	result := make(chan error, 1)
	go func() {
		_, _, _, err := state.StartCreateSessionControlled(t.Context(), request, control, publication, nil)
		result <- err
	}()
	pollDaemonTest(t, daemonTestWait, "blocked Windows upload", func() bool { _, err := os.Stat(marker); return err == nil })
	if !control.RequestCancel("phone cancelled") {
		t.Fatal("create did not accept cancellation")
	}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "cancel") {
			t.Fatalf("create result = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled create did not stop its upload promptly")
	}
}

func TestDestroyRefreshesOldWorkerBeforeCollection(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	entry, cutoff := filepath.Join(dir, "store-entry"), filepath.Join(dir, "cutoff")
	for _, path := range []string{entry, cutoff} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	old, threshold := time.Now().Add(-25*time.Hour), time.Now().Add(-24*time.Hour)
	if err := os.Chtimes(entry, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cutoff, threshold, threshold); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_STORE_ENTRY", entry)
	t.Setenv("MJ_TEST_STORE_CUTOFF", cutoff)
	collection := filepath.Join(dir, "collection-ran")
	t.Setenv("MJ_TEST_COLLECTION", collection)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *--hel-run*)
   if [ ! -e "$MJ_TEST_STORE_ENTRY" ]; then exit 1; fi
   case "$*" in
     *windows-store*ensure*) touch "$MJ_TEST_STORE_ENTRY";;
     *missing-control*) printf 'missing\n';;
   esac
   printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *stop*)
   : > "$MJ_TEST_COLLECTION"
   if [ "$MJ_TEST_STORE_ENTRY" -ot "$MJ_TEST_STORE_CUTOFF" ]; then rm "$MJ_TEST_STORE_ENTRY"; fi
   exit 1;;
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
	workspace, err := store.CreateWorkspace("Windows cleanup collection")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("windows-cleanup-collection", workspace.ID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if err := state.ForceDestroySession(t.Context(), session.ID, controller.BranchDispositionKeep); err != nil {
		t.Fatalf("destroy after collection: %v", err)
	}
	if current, err := store.LoadSessionRecord(session.ID); err != nil || current != nil {
		t.Fatalf("session after destroy: %+v, %v", current, err)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("prepared worker collected: %v", err)
	}
	if _, err := os.Stat(collection); err != nil {
		t.Fatalf("collection did not run during destroy: %v", err)
	}
}

func TestPhoneDestroyChildFailureSettlesParent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Phone child destroy")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("phone-parent-child-failure", workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), parent.ID)}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("phone-failing-child", workspace.ID, core.SessionStateRunning)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), child.ID)}
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	state := testRuntimeStateLoadingTheStore(t)
	key, err := core.SerdeJSON([]any{lifecycleKindForceDestroy.label(), false, false})
	if err != nil {
		t.Fatal(err)
	}
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	release, ready := make(chan struct{}), make(chan struct{})
	started, err := state.admitPreparedLifecycle(t.Context(), child.ID, lifecycleKindForceDestroy, destroyRequestAccepted.lifecycleStart(string(key), nil), acceptance,
		func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			accepted.SendReplace(&async.Result[struct{}]{})
			close(ready)
			<-release
			return nil, core.RefusalPreconditionf("child cleanup failed")
		})
	if err != nil {
		t.Fatal(err)
	}
	defer started.result.Close()
	defer started.acceptance.Close()
	defer started.dropDestroyAdmission()
	<-ready
	baseline := accepted.ReceiverCount()
	hold, err := core.UpgradeDestroyActivity(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	action := server.ControllerActionDestroy{SessionID: parent.ID}
	done := async.NewUnbounded[phoneActionDone]()
	spawnPhoneAction(t.Context(), phoneActionSpawn{action: action, actionID: 1, control: phoneActionControlForAction(action), sessionID: &parent.ID, upgradeWork: hold, lifecycleFailureKind: core.SessionFailureDestruction, sessions: state.sessionManager, daemonRuntime: state, done: done})
	pollDaemonTest(t, daemonTestWait, "phone destroy joins child", func() bool { return accepted.ReceiverCount() > baseline })
	close(release)
	waitCtx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	outcome, ok := done.Recv(waitCtx)
	if !ok || outcome.failure == nil {
		t.Fatalf("phone destroy outcome: %+v", outcome)
	}
	current, err := store.LoadSessionRecord(parent.ID)
	if err != nil || current == nil || current.State != core.SessionStateError {
		t.Fatalf("parent did not settle in Error: %+v, %v", current, err)
	}
	if current.FailureKind() != core.SessionFailureDestruction {
		t.Fatalf("phone destroy failure kind = %q", current.FailureKind())
	}
	if _, public := current.PublicError(); !public {
		t.Fatal("phone destroy failure is not public")
	}
}

func TestWorkspaceCloseRefusesWindowsMemberWithoutHostContact(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	script := "#!/bin/sh\nprintf called > " + core.PosixQuote(marker) + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	workspace, err := store.CreateWorkspace("Windows workspace member")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("workspace-windows-member", workspace.ID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	err = state.CloseWorkspace(t.Context(), workspace.ID)
	if err == nil || !strings.Contains(err.Error(), "suspend is not yet supported on Windows targets") {
		t.Fatalf("workspace close = %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("refused Windows member contacted its host: %v", err)
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateRunning {
		t.Fatalf("refused member changed: %+v, %v", current, err)
	}
}

func TestPhoneSuspendWindowsRefusesWithoutHostContact(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	script := "#!/bin/sh\nprintf called > " + core.PosixQuote(marker) + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	workspace, err := store.CreateWorkspace("Phone Windows suspend")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("phone-windows-suspend", workspace.ID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	hold, err := core.UpgradeActivity("web action")
	if err != nil {
		t.Fatal(err)
	}
	action := server.ControllerActionSuspend{SessionID: session.ID}
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	done := async.NewUnbounded[phoneActionDone]()
	spawnPhoneAction(t.Context(), phoneActionSpawn{action: action, actionID: 1, control: phoneActionControlForAction(action), sessionID: &session.ID, upgradeWork: hold, admissionReply: reply, sessions: state.sessionManager, daemonRuntime: state, done: done})
	waitCtx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	result, err := answer.Recv(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.(server.ActionOutcomeRefused); !ok {
		t.Fatalf("phone suspend = %#v", result)
	}
	if _, ok := done.Recv(waitCtx); !ok {
		t.Fatal("phone suspend did not finish")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("refused phone suspend contacted its host: %v", err)
	}
}

// Each entry point has its own real admission owner. Exercise them together
// so publication under any of those holds cannot regress independently.
func TestWindowsCleanupPreparationAcrossAdmissionEntryPoints(t *testing.T) {
	t.Run("startup_create", TestInterruptedWindowsCreatePreparesAfterStartupAndCleansUp)
	t.Run("startup_cleanup", TestWindowsFailedCreateCleanupPreparesOnceAndLeavesDurableRetryOnHandoff)
	t.Run("workspace_close", TestWorkspaceCloseRefusesWindowsMemberWithoutHostContact)
	t.Run("phone_suspend", TestPhoneSuspendWindowsRefusesWithoutHostContact)
}
