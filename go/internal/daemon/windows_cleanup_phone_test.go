//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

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
   printf 'hel-run-start\nhel-run-exit: 0\n' >&2; exit 0;;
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

func TestPhoneDestroyMissingWindowsWorkerPreparesAfterAdmissionAndRetries(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	upload, allow, published := filepath.Join(root, "upload"), filepath.Join(root, "allow"), filepath.Join(root, "published")
	t.Setenv("MJ_TEST_FAKE_UPLOAD", upload)
	t.Setenv("MJ_TEST_FAKE_ALLOW", allow)
	t.Setenv("MJ_TEST_FAKE_PUBLISHED", published)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_FAKE_UPLOAD"; while [ ! -e "$MJ_TEST_FAKE_ALLOW" ]; do sleep 0.01; done; exit 0;;
 *windows-store*publish*) : > "$MJ_TEST_FAKE_PUBLISHED"; exit 0;;
 *--hel-run*) if [ ! -e "$MJ_TEST_FAKE_PUBLISHED" ]; then exit 1; fi; printf 'hel-run-start\nhel-run-exit: 0\n' >&2; case "$*" in *missing-control*) printf 'missing\n';; esac; exit 0;;
 *windows-store*) exit 0;;
 *stop*) if [ -e "$MJ_TEST_FAKE_PUBLISHED" ]; then exit 0; else exit 1; fi;;
 *) exit 0;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(root, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	workspace, err := store.CreateWorkspace("Phone Windows destroy")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("phone-windows-destroy", workspace.ID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	environment, err := store.SessionEnvironment(session.ID)
	if err != nil || environment == nil {
		t.Fatalf("environment=%+v err=%v", environment, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	hold, err := core.UpgradeDestroyActivity(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	action := server.ControllerActionDestroy{SessionID: session.ID}
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	var replies pendingActionReplies
	replies.accept(1, action, reply)
	accepted, err := answer.Recv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := accepted.(server.ActionOutcomeAccepted); !ok {
		t.Fatalf("phone acceptance = %#v", accepted)
	}
	// A joined retirement failure must still carry the missing-helper sentinel.
	if !errors.Is(errors.Join(errors.New("another worker"), workerstaging.WindowsCleanupPreparationFailure(workerstaging.ErrWindowsWorkerNeedsPreparation)), workerstaging.ErrWindowsWorkerNeedsPreparation) {
		t.Fatal("joined missing-helper sentinel was lost")
	}
	done := async.NewUnbounded[phoneActionDone]()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	spawnPhoneAction(ctx, phoneActionSpawn{action: action, actionID: 1, control: phoneActionControlForAction(action), sessionID: &session.ID, upgradeWork: hold, lifecycleFailurePrefix: core.DestructionFailurePrefix, sessions: state.sessionManager, daemonRuntime: state, done: done})
	waitCtx, stop := context.WithTimeout(t.Context(), daemonTestWait)
	defer stop()
	outcome, ok := done.Recv(waitCtx)
	if !ok || outcome.failure == nil {
		t.Fatalf("phone destroy outcome: %+v", outcome)
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateError || current.LastError == nil || !strings.Contains(*current.LastError, "current worker build") || !strings.Contains(*current.LastError, "destroy this session again") {
		t.Fatalf("failed destroy state: %+v, %v", current, err)
	}
	pollDaemonTest(t, daemonTestWait, "background upload", func() bool { _, err := os.Stat(upload); return err == nil })
	labels := core.UpgradeGate().ActiveLabels()
	if slices.Contains(labels, core.DestroyLabel) || slices.Contains(labels, "workspace close") || slices.Contains(labels, "session lifecycle") || slices.Contains(labels, "web action") {
		t.Fatalf("upload started under cleanup admission: %v", labels)
	}
	if err := os.WriteFile(allow, nil, 0600); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "worker publication", func() bool { _, err := os.Stat(published); return err == nil })
	if err := state.ForceDestroySession(waitCtx, session.ID, controller.BranchDispositionKeep); err != nil {
		t.Fatalf("retry destroy: %v", err)
	}
	current, err = store.LoadSessionRecord(session.ID)
	if err != nil || current != nil {
		t.Fatalf("session after retry: %+v, %v", current, err)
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
	t.Run("phone_destroy", TestPhoneDestroyMissingWindowsWorkerPreparesAfterAdmissionAndRetries)
}
