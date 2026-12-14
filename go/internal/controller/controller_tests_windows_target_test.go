// Port of the Windows-target refusal tests of
// mj-controller/src/controller/tests.rs.

package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func windowsTargetConfig() core.Config {
	config := registrationConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:         "win.test",
			User:         nil,
			IdentityFile: nil,
			ExtraArgs:    nil,
			Os:           core.SshHostOsWindows,
		},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
	return config
}

func TestCheckpointSuspendResumeAndMoveAreRefusedForAWindowsTargetBeforeAnythingRuns(t *testing.T) {
	config := windowsTargetConfig()
	windowsID := "11111111111111111111111111111111"
	posixID := "22222222222222222222222222222222"
	state := core.NewStateState()
	for _, entry := range [][2]string{{windowsID, "winbox"}, {posixID, "podman"}} {
		session := store.CheckpointTestSession(entry[0])
		session.TargetTemplateID = entry[1]
		runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets[entry[1]])
		session.TargetRuntime = &runtime
		state.Sessions.Insert(entry[0], session)
	}
	controller := &Controller{Config: config, State: state}
	executor := &RefusingExecutor{Value: "a refused operation"}
	refused := func(err error, operation string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", operation)
		}
		if !strings.HasSuffix(err.Error(), operation+" is not yet supported on Windows targets") {
			t.Fatalf("%s: %s", operation, err.Error())
		}
	}
	// The session runs on a Windows host.
	_, err := controller.SuspendPreflight(windowsID, true, false, false, executor)
	refused(err, "checkpoint and suspend")
	_, err = controller.ResumeSessionControlled(context.Background(), windowsID, "codex", "podman", store.SessionResumeOptions{}, executor)
	refused(err, "resume")
	// The destination of a resume or Move is one.
	_, err = controller.ResumeSessionControlled(context.Background(), posixID, "codex", "winbox", store.SessionResumeOptions{}, executor)
	refused(err, "resume")
	winbox := "winbox"
	refused(controller.EnsureSupportedOnWindowsTarget(posixID, &winbox, "move"), "move")
	podman := "podman"
	requireNoError(t, controller.EnsureSupportedOnWindowsTarget(posixID, &podman, "move"))
}

func TestUnknownSSHSourceIsNotTreatedAsWindows(t *testing.T) {
	config := windowsTargetConfig()
	state := core.NewStateState()
	session := store.CheckpointTestSession("unknown-ssh-source")
	session.TargetTemplateID = "removed"
	session.TargetRuntime = nil
	session.Target = core.TargetLocatorSshBare{Host: "removed.test", Workspace: "/missing/unknown-ssh-source"}
	state.Sessions.Insert(session.ID, session)
	controller := &Controller{Config: config, State: state}
	if err := controller.EnsureSupportedOnWindowsTarget(session.ID, nil, "move"); err != nil {
		t.Fatalf("unknown OS refused: %v", err)
	}
	// A configured template alone does not record where this session ran.
	session.Target = nil
	session.TargetTemplateID = "winbox"
	state.Sessions.Insert(session.ID, session)
	if err := controller.EnsureSupportedOnWindowsTarget(session.ID, nil, "move"); err != nil {
		t.Fatalf("unrecorded source refused: %v", err)
	}
	winbox := "winbox"
	if err := controller.EnsureSupportedOnWindowsTarget(session.ID, &winbox, "move"); !IsWindowsTargetUnsupported(err) {
		t.Fatalf("Windows destination = %v", err)
	}
}

func TestAManagedCloneOnAWindowsTargetIsRefusedWhenTheSessionIsRegistered(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_WINDOWS_MANAGED_CLONE") {
		return
	}
	installIsolatedWriter(t)
	controller := &Controller{Config: windowsTargetConfig(), State: core.NewStateState()}
	repository := `C:\Users\dev\repo`
	managed := true
	options := launchOptions(nil)
	options.CreateManagedWorktree = &managed
	options.ProjectDirectory = &repository
	_, err := controller.RegisterSessionWithResources("codex", "", "winbox", "windows session", options)
	requireErrorContains(t, err, "#1791")
	// `branch` and `base` pick a starting revision only a managed clone has.
	for _, choice := range []struct{ branch, base *string }{{ctlStr("topic"), nil}, {nil, ctlStr("main")}} {
		options := launchOptions(nil)
		options.Branch = choice.branch
		options.Base = choice.base
		options.ProjectDirectory = &repository
		_, err := controller.RegisterSessionWithResources("codex", "", "winbox", "windows session", options)
		requireErrorContains(t, err, "cannot choose its starting revision")
	}
	if !controller.State.Sessions.IsEmpty() {
		t.Fatal("a refused registration left a session")
	}
}

// A harness whose launcher needs a POSIX shell is refused before any session
// record exists, not when the worker would start.
func TestAHarnessWithNoWindowsLaunchIsRefusedWhenTheSessionIsRegistered(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_WINDOWS_HARNESS") {
		return
	}
	installIsolatedWriter(t)
	config := windowsTargetConfig()
	for _, entry := range []struct {
		id   string
		kind core.HarnessKind
	}{
		{"opencode", core.HarnessKindOpenCode},
		{"dsh", core.HarnessKindDsh},
		{"antigravity", core.HarnessKindAntigravity},
	} {
		config.Profiles[entry.id] = core.NewHarnessProfile(entry.kind, "/home/dev/.harness")
	}
	controller := &Controller{Config: config, State: core.NewStateState()}
	for _, id := range []string{"opencode", "dsh", "antigravity"} {
		repository := `C:\Users\dev\repo`
		options := launchOptions(nil)
		options.ProjectDirectory = &repository
		_, err := controller.RegisterSessionWithResources(id, "", "winbox", "windows session", options)
		if err == nil || !strings.Contains(err.Error(), "not yet supported on Windows targets") {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if !controller.State.Sessions.IsEmpty() {
		t.Fatal("a refused registration left a session")
	}
}
