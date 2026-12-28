//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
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
	// The upload hangs until it is cancelled. It also ends by itself once its
	// directory or this process is gone, which covers a killed test.
	t.Setenv("MJ_TEST_OWNER_PID", strconv.Itoa(os.Getpid()))
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_BLOCKED_UPLOAD"; while [ -e "$MJ_TEST_BLOCKED_UPLOAD" ] && kill -0 "$MJ_TEST_OWNER_PID" 2>/dev/null; do sleep 1; done;;
 *--hel-run*) printf 'hel-run-missing\r\n' >&2; exit 1;;
 *) exit 0;;
esac
`
	core.InstallScriptOnlyFake(bin, "ssh", script)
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
	finished := make(chan struct{})
	// However the test ends, the create and its upload end before the
	// directories they use are removed.
	t.Cleanup(func() {
		control.RequestCancel("test cleanup")
		select {
		case <-finished:
		case <-time.After(daemonTestWait):
			t.Error("create did not stop during cleanup")
		}
	})
	go func() {
		defer close(finished)
		_, _, _, err := state.StartCreateSessionControlled(t.Context(), request, control, publication, nil, false, core.ContainerSizeOverride{}, false)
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
   if [ ! -e "$MJ_TEST_STORE_ENTRY" ]; then printf 'hel-run-missing\r\n' >&2; exit 1; fi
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
	core.InstallScriptOnlyFake(bin, "ssh", script)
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
	done := startPhoneDestroy(t, state, parent.ID)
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
	installWindowsCleanupPreparationProbe(t, bin, marker)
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
	if err == nil || !strings.Contains(err.Error(), "still has open sessions") {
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

func TestPhoneSuspendWindowsPreparationFailure(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	installWindowsCleanupPreparationProbe(t, bin, marker)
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
	if _, ok := result.(server.ActionOutcomeFailed); !ok {
		t.Fatalf("phone suspend = %#v", result)
	}
	if _, ok := done.Recv(waitCtx); !ok {
		t.Fatal("phone suspend did not finish")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("phone preparation did not contact its host: %v", err)
	}
}

// Each entry point has its own real admission owner. Exercise them together
// so publication under any of those holds cannot regress independently.
func TestWindowsCleanupPreparationAcrossAdmissionEntryPoints(t *testing.T) {
	t.Run("startup_create", TestInterruptedWindowsCreatePreparesAfterStartupAndCleansUp)
	t.Run("startup_cleanup", TestWindowsFailedCreateCleanupPreparesOnceAndLeavesDurableRetryOnHandoff)
	t.Run("workspace_close", TestWorkspaceCloseRefusesWindowsMemberWithoutHostContact)
	t.Run("phone_suspend", TestPhoneSuspendWindowsPreparationFailure)
	for _, entry := range []string{"lifecycle", "force", "recovery", "reviewer", "orphan"} {
		t.Run(entry, func(t *testing.T) { checkWindowsDestroyAdmission(t, entry) })
	}
}

func TestStartDestroySessionWindowsAcceptance(t *testing.T) {
	for _, entry := range []string{"accept", "cancel"} {
		t.Run(entry, func(t *testing.T) { checkWindowsDestroyAdmission(t, entry) })
	}
}

func checkWindowsDestroyAdmission(t *testing.T, entry string) {
	t.Helper()
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := installWindowsRecoverySSH(t)
	const id = "0123456789abcdef0123456789abcdef"
	config := core.DefaultConfig()
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	config.Targets["winbox"] = template
	resumeMust(t, config.Save())
	if entry != "orphan" {
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		session.TargetTemplateID = "winbox"
		session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: template.WorkspacePrefix + "/" + id}
		settings := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &settings
		if entry == "recovery" {
			session.State = core.SessionStateError
			session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		}
		resumeSaveSession(t, &session)
	}
	state, gate, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	// Hold teardown at the session gate so even a fast failure is observable.
	slot, refusal := gate.TryEnterForeground(id, "test destroy", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer slot.Release()
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	accepted := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		var err error
		switch entry {
		case "lifecycle":
			_, err = state.startSessionLifecycle(ctx, client.SessionLifecycleRequestForceDestroy{SessionID: id})
		case "force":
			err = state.ForceDestroySession(ctx, id, controller.BranchDispositionKeep)
		case "reviewer":
			err = state.destroyReviewerChild(ctx, id)
		case "recovery":
			_, err = state.recoverDestruction(ctx, id, nil)
		case "orphan":
			_, err = state.DestroyRecovery(ctx, client.DestroyRecoveryRequest{SessionID: id, Confirmation: id, TargetID: "winbox"})
		default:
			var started startedLifecycle
			started, err = state.startDestroySession(ctx, id, controller.BranchDispositionKeep, lifecycleKindForceDestroy, destroyRequestAwaitingReceipt)
			if err == nil {
				_, err = started.confirmAcceptance(ctx)
				accepted <- err
				<-ctx.Done()
				_, err = waitStartedLifecycle(t.Context(), started)
			}
		}
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "Windows preparation", func() bool { _, err := os.Stat(fixture.entered); return err == nil })
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("preparation under admission %v", labels)
	}
	resumeMust(t, ensureNoActiveLifecycle(state))
	select {
	case err := <-accepted:
		t.Fatalf("acceptance returned during preparation: %v", err)
	default:
	}
	if entry == "cancel" {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel = %v", err)
		}
		record, err := store.ReadDurableSessionRecord(id)
		resumeMust(t, err)
		if record == nil || record.State != core.SessionStateRunning {
			t.Fatal("cancel changed session")
		}
		pid, err := os.ReadFile(fixture.pidPath)
		resumeMust(t, err)
		n, err := strconv.Atoi(string(pid))
		resumeMust(t, err)
		if !errors.Is(syscall.Kill(n, 0), syscall.ESRCH) {
			t.Fatal("SSH not reaped")
		}
		return
	}
	resumeMust(t, os.WriteFile(os.Getenv("MJ_TEST_CLOSE_RELEASE"), nil, 0600))
	pollDaemonTest(t, daemonTestWait, "destroy admission", func() bool {
		select {
		case err := <-done:
			t.Fatalf("finished before admission: %v", err)
		default:
		}
		return holdsDestroyAdmission()
	})
	// Preparation has ended; block the admitted teardown's first host call.
	if entry == "accept" {
		resumeMust(t, os.WriteFile(os.Getenv("MJ_TEST_TEARDOWN_HOLD"), nil, 0600))
	}
	slot.Release()
	if entry == "accept" {
		select {
		case err := <-accepted:
			resumeMust(t, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		pollDaemonTest(t, daemonTestWait, "teardown in flight", func() bool {
			_, err := os.Stat(os.Getenv("MJ_TEST_TEARDOWN_ENTERED"))
			return err == nil
		})
		if !holdsDestroyAdmission() {
			t.Fatalf("acceptance without destroy admission: %v", core.UpgradeGate().ActiveLabels())
		}
		resumeMust(t, os.Remove(os.Getenv("MJ_TEST_TEARDOWN_HOLD")))
		cancel()
	}
	select {
	case err := <-done:
		if entry == "lifecycle" {
			resumeMust(t, err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("destroy did not finish")
	}
	pollDaemonTest(t, daemonTestWait, "release destroy", func() bool { return len(core.UpgradeGate().ActiveLabels()) == 0 })
}

func holdsDestroyAdmission() bool {
	return strings.Contains(strings.Join(core.UpgradeGate().ActiveLabels(), ","), core.DestroyLabel)
}

// windowsRecoveryFixture records an idle-parked orchestrator child in
// Closing whose descendant lives on a Windows host, so its recovery prepares
// that host first. The fake SSH there touches entered and blocks until the
// test's cleanup writes release; on its exit it touches exited.
type windowsRecoveryFixture struct {
	state           *RuntimeState
	childID         string
	entered, exited string
	pidPath         string
	before          store.ActorSubmissionSnapshot
}

func installWindowsRecoverySSH(t *testing.T) windowsRecoveryFixture {
	t.Helper()
	dir := t.TempDir()
	marker, release, exited, pidPath := filepath.Join(dir, "entered"), filepath.Join(dir, "release"), filepath.Join(dir, "exited"), filepath.Join(dir, "pid")
	t.Setenv("MJ_TEST_CLOSE_PROBE", marker)
	t.Setenv("MJ_TEST_CLOSE_RELEASE", release)
	t.Setenv("MJ_TEST_CLOSE_EXITED", exited)
	t.Setenv("MJ_TEST_FAKE_SSH_PID", pidPath)
	releaseFakeSSH(t, release, marker, exited, pidPath)
	// While this file exists, calls after the release block, so a test can
	// hold an admitted teardown in flight.
	hold := filepath.Join(dir, "teardown-hold")
	t.Setenv("MJ_TEST_TEARDOWN_HOLD", hold)
	t.Setenv("MJ_TEST_TEARDOWN_ENTERED", filepath.Join(dir, "teardown-entered"))
	t.Cleanup(func() { _ = os.Remove(hold) })
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *) trap ': > "$MJ_TEST_CLOSE_EXITED"' 0; printf '%s' "$$" > "$MJ_TEST_FAKE_SSH_PID"; : > "$MJ_TEST_CLOSE_PROBE"; ` + core.TestShellGate(t, `"$MJ_TEST_CLOSE_RELEASE"`) + `
    if [ -e "$MJ_TEST_TEARDOWN_HOLD" ]; then : > "$MJ_TEST_TEARDOWN_ENTERED"; ` + core.TestShellWait(t, `[ -e "$MJ_TEST_TEARDOWN_HOLD" ]`) + `; fi
    case "$*" in
      *recovery-markers*) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
    esac
    exit 255;;
esac
`
	core.InstallScriptOnlyFake(dir, "ssh", script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}}}})
	return windowsRecoveryFixture{entered: marker, exited: exited, pidPath: pidPath}
}

func newWindowsRecoveryFixture(t *testing.T) windowsRecoveryFixture {
	t.Helper()
	fixture := installWindowsRecoverySSH(t)
	workspace, err := store.CreateWorkspace("Windows recovery handoff")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "wake"
	localRuntime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	child.TargetRuntime = &localRuntime
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), childID)}

	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}

	grandchild := runtimeTestSession("33333333333333333333333333333333", workspace.ID, core.SessionStateStopped)
	grandchild.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + grandchild.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	grandchild.TargetRuntime = &settings
	resumeRegisterSubagent(t, &grandchild, runtimeTestSubagent(grandchild.ID, childID), false)
	if _, err := store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	grandchild.State = core.SessionStateRunning
	if err := store.SaveSession(&grandchild); err != nil {
		t.Fatal(err)
	}

	state := testRuntimeStateLoadingTheStore(t)
	before, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil || before.State == nil || *before.State != core.SessionStateClosing || !before.AutoSuspended {
		t.Fatalf("initial intent: %+v, %v", before, err)
	}
	fixture.state, fixture.childID, fixture.before = state, childID, before
	return fixture
}

func TestIdleParkedRecoveryRefusesChangedWakeTargetBeforeWindowsPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := newWindowsRecoveryFixture(t)
	child, err := store.LoadSubagent(fixture.childID)
	resumeMust(t, err)
	if child == nil || child.ParkedAt == nil {
		t.Fatal("missing park episode")
	}
	switchWakeTargetToWindows(t)
	resumeMust(t, os.WriteFile(os.Getenv("MJ_TEST_CLOSE_RELEASE"), nil, 0600))
	_, err = fixture.state.recoverSuspension(t.Context(), fixture.childID, nil)
	if err == nil || !strings.Contains(errorChainText(err), "#1957") {
		t.Fatalf("recovery refusal = %v, want cross-OS wake refusal", err)
	}
	requireIdleParkedRecoveryRollback(t, fixture.childID, *child.ParkedAt)
	if _, err := os.Stat(fixture.entered); !os.IsNotExist(err) {
		t.Fatalf("expected no Windows preparation, marker stat: %v", err)
	}
}

func TestIdleParkedRecoveryYieldsToHandoffDuringWindowsPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := newWindowsRecoveryFixture(t)
	state, childID, marker, before := fixture.state, fixture.childID, fixture.entered, fixture.before
	done := make(chan error, 1)
	go func() { _, err := state.recoverSuspension(t.Context(), childID, nil); done <- err }()
	pollDaemonTest(t, daemonTestWait, "recovery preparation", func() bool { _, err := os.Stat(marker); return err == nil })
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	select {
	case err := <-done:
		if !isUpgradeHandoffRefusal(err) {
			t.Fatalf("recovery = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("recovery did not yield")
	}
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil || snapshot.State == nil || *snapshot.State != core.SessionStateClosing || !snapshot.AutoSuspended || !reflect.DeepEqual(before.CloseKind, snapshot.CloseKind) {
		t.Fatalf("durable intent changed: %+v, %v", snapshot, err)
	}
}

func startPhoneDestroy(t *testing.T, state *RuntimeState, id string) *async.Unbounded[phoneActionDone] {
	t.Helper()
	hold, err := core.UpgradeDestroyActivity(id)
	if err != nil {
		t.Fatal(err)
	}
	action := server.ControllerActionDestroy{SessionID: id}
	done := async.NewUnbounded[phoneActionDone]()
	spawnPhoneAction(t.Context(), phoneActionSpawn{action: action, actionID: 1, control: phoneActionControlForAction(action), sessionID: &id, upgradeWork: hold, sessions: state.sessionManager, daemonRuntime: state, done: done})
	return done
}
