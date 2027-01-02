// Port of the Windows-target refusal tests of
// mj-controller/src/controller/tests.rs.

package controller

import (
	"reflect"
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

func TestWindowsSuspendResumeAndMovePlacementPolicy(t *testing.T) {
	config := windowsTargetConfig()
	windowsID := "11111111111111111111111111111111"
	posixID := "22222222222222222222222222222222"
	state := core.NewStateState()
	for _, entry := range [][2]string{{windowsID, "winbox"}, {posixID, "podman"}} {
		session := store.CheckpointTestSession(entry[0])
		session.State = core.SessionStateError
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
		if !strings.Contains(err.Error(), "#1957") && !strings.Contains(err.Error(), "#1795") {
			t.Fatalf("%s: %s", operation, err.Error())
		}
	}
	windowsBefore := *state.Sessions.GetShared(windowsID)
	posixBefore := *state.Sessions.GetShared(posixID)
	// The session runs on a Windows host.
	requireNoError(t, controller.EnsureSupportedOnWindowsTarget(windowsID, nil, "suspend"))
	for _, tc := range []struct{ id, target string }{{windowsID, "podman"}, {posixID, "winbox"}} {
		_, err := controller.ResumeSessionControlled(t.Context(), tc.id, "codex", tc.target, store.SessionResumeOptions{}, executor)
		refused(err, "resume")
		_, repairErr := controller.PreflightResumeRepair(t.Context(), tc.id, nil, tc.target, executor)
		_, sourcesErr := controller.PreflightResumeRepositorySources(t.Context(), tc.id, nil, tc.target, executor)
		for _, preflight := range []error{repairErr, sourcesErr} {
			refusal, ok := core.RefusalOf(preflight)
			if !ok || !refusal.IsFinal() || preflight.Error() != err.Error() {
				t.Errorf("resume on %s: preflight=%v admission=%v", tc.target, preflight, err)
			}
		}
	}
	if !reflect.DeepEqual(windowsBefore, *state.Sessions.GetShared(windowsID)) || !reflect.DeepEqual(posixBefore, *state.Sessions.GetShared(posixID)) {
		t.Fatal("cross-OS refusal changed session state")
	}
	winbox, podman := "winbox", "podman"
	requireNoError(t, controller.EnsureSupportedOnWindowsTarget(windowsID, &winbox, "resume"))
	original := config.Targets["winbox"].(core.TargetTemplateSshBare)
	controller.Config.Targets["same-host"] = original
	sameHost := "same-host"
	requireNoError(t, controller.EnsureSupportedOnWindowsTarget(windowsID, &sameHost, "resume"))
	repointed := original
	repointed.SSH.Host = "other.test"
	controller.Config.Targets["winbox"] = repointed
	if err := controller.EnsureSupportedOnWindowsTarget(windowsID, &winbox, "resume"); err == nil {
		t.Fatal("repointed Windows placement was accepted")
	}
	controller.Config.Targets["winbox"] = original
	redirected := original
	redirected.SSH.ExtraArgs = []string{"-o", "HostName=other.example"}
	controller.Config.Targets["winbox"] = redirected
	if err := controller.EnsureSupportedOnWindowsTarget(windowsID, &winbox, "resume"); err == nil || !strings.Contains(err.Error(), "connection settings changed") {
		t.Fatalf("HostName redirect was accepted: %v", err)
	}
	controller.Config.Targets["winbox"] = original
	requireNoError(t, controller.EnsureSupportedOnWindowsTarget(windowsID, &winbox, "resume"))
	// Preparation decides whether a Move keeps the session's environment. A
	// Windows Move is supported only when it does (#1794); one between targets
	// is not (#1795).
	requireNoError(t, controller.EnsureWindowsMoveInPlace(windowsID, nil, true))
	requireNoError(t, controller.EnsureWindowsMoveInPlace(windowsID, &winbox, true))
	refused(controller.EnsureWindowsMoveInPlace(windowsID, nil, false), "move")
	refused(controller.EnsureWindowsMoveInPlace(windowsID, &podman, false), "move")
	refused(controller.EnsureWindowsMoveInPlace(posixID, &winbox, false), "move")
	requireNoError(t, controller.EnsureWindowsMoveInPlace(posixID, &podman, false))
	requireNoError(t, controller.EnsureSupportedOnWindowsTarget(windowsID, nil, "move"))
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
	if err := controller.EnsureWindowsMoveInPlace(session.ID, nil, false); err != nil {
		t.Fatalf("unknown OS refused: %v", err)
	}
	// A configured template alone does not record where this session ran.
	session.Target = nil
	session.TargetTemplateID = "winbox"
	state.Sessions.Insert(session.ID, session)
	if err := controller.EnsureWindowsMoveInPlace(session.ID, nil, false); err != nil {
		t.Fatalf("unrecorded source refused: %v", err)
	}
	winbox := "winbox"
	if err := controller.EnsureWindowsMoveInPlace(session.ID, &winbox, false); !IsWindowsTargetUnsupported(err) {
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
		{"dsh", core.HarnessKindDsh},
		{"antigravity", core.HarnessKindAntigravity},
	} {
		config.Profiles[entry.id] = core.NewHarnessProfile(entry.kind, "/home/dev/.harness")
	}
	controller := &Controller{Config: config, State: core.NewStateState()}
	for _, id := range []string{"dsh", "antigravity"} {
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

func TestWindowsOwnPlacementOrchestratorRefused(t *testing.T) {
	config := windowsTargetConfig()
	state := core.NewStateState()
	id := "33333333333333333333333333333333"
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "winbox"
	runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["winbox"])
	session.TargetRuntime = &runtime
	state.Sessions.Insert(id, session)
	state.Subagents.Insert(id, core.SubagentMetadata{ChildSessionID: id, Orchestrator: true})
	state.EnvironmentOwners.Insert(id, id)
	c := &Controller{Config: config, State: state}
	for _, operation := range []string{"suspend", "resume", "move"} {
		if err := c.EnsureSupportedOnWindowsTarget(id, nil, operation); err == nil {
			t.Errorf("%s accepted", operation)
		}
	}
}
