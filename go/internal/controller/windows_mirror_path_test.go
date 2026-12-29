package controller

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsMirrorAndLiveSyncUseTargetPaths(t *testing.T) {
	const child = "MJ_TEST_WINDOWS_MIRROR_PATHS"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	config.Targets["posix"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "windows"
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `C:\workspace`}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	for _, tc := range []struct {
		name, project, workspace, checkout string
	}{
		{name: "drive", project: `C:\work\checkout`, workspace: `C:\work`, checkout: `C:\work\checkout`},
		{name: "trailing_separator", project: `C:\work\checkout\`, workspace: `C:\work`, checkout: `C:\work\checkout`},
		{name: "unc", project: `\\server\share\checkout\`, workspace: `\\server\share`, checkout: `\\server\share\checkout`},
		{name: "posix_unchanged", project: `/work/checkout/`, workspace: `/work`, checkout: `/work/checkout`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session.ProjectDirectory = &tc.project
			if tc.name == "posix_unchanged" {
				posix := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces"})
				session.TargetRuntime = &posix
				session.TargetTemplateID = "posix"
				session.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: "/workspace/" + id}
			} else {
				session.TargetRuntime = &runtime
				session.TargetTemplateID = "windows"
				session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `C:\workspace\` + id}
			}
			state := core.NewStateState()
			state.Sessions.Insert(id, session)
			state.EnvironmentOwners.Insert(id, id)
			controller := Controller{Config: config, State: state}
			manifest := checkpoint.Manifest{Git: core.GitCaptureCaptured{}}
			_, templates, err := controller.mirrorRepositoryTemplates(&session, &manifest, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(templates) != 1 || templates[0].RelativeDestination != "checkout" {
				t.Fatalf("templates = %+v", templates)
			}
			repositories, err := controller.LiveSyncRepositories(id, core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			if len(repositories) != 1 || repositories[0].Checkout != tc.checkout {
				t.Fatalf("repositories = %+v, want checkout %q", repositories, tc.checkout)
			}
			layout, err := controller.SessionExportLayout(id, core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			if layout.WorkspaceRoot != tc.workspace {
				t.Fatalf("workspace root = %q, want %q", layout.WorkspaceRoot, tc.workspace)
			}
		})
	}
	for _, root := range []string{`\\server\share`, `\\server\share\`, `//server/share/`} {
		if parent, ok := core.ProjectParentForSSH(core.SshHostOsWindows, root); ok {
			t.Errorf("ProjectParentForSSH(Windows, %q) = %q, want no parent", root, parent)
		}
	}
	t.Run("share_root_checkout", func(t *testing.T) {
		project := `\\server\share`
		session.ProjectDirectory = &project
		session.TargetRuntime = &runtime
		session.TargetTemplateID = "windows"
		session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `C:\workspace\` + id}
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		state.EnvironmentOwners.Insert(id, id)
		controller := Controller{Config: config, State: state}
		if _, err := controller.SessionExportLayout(id, core.ProcessExecutor{}); err == nil {
			t.Fatal("share-root checkout must have no parent")
		}
	})
	project := `C:\work\checkout`
	session.ProjectDirectory = &project
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `C:\workspace\` + session.ID}
	session.TargetRuntime = &runtime
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	reportSession := store.CheckpointTestSession("child")
	relation := core.SubagentRecord{Kind: core.SubagentKindWorker, ChildSessionID: "child", ParentSessionID: id, TaskName: "report", ProfileID: "codex", InitialPrompt: "report", RequestKey: "report", CreatedAt: "2026-12-14T00:00:00Z"}
	if err := store.RegisterSubagentWithStartup(&reportSession, &relation, nil, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSubagentReportDir("child", `\\server\share\reports\child`); err != nil {
		t.Fatal(err)
	}
	loaded := Controller{Config: config, State: core.NewStateState()}
	loaded.State.Sessions.Insert(id, session)
	loaded.State.EnvironmentOwners.Insert(id, id)
	directories, err := loaded.checkpointReportDirectories(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(directories) != 1 || directories[0] != `\\server\share\reports\child` {
		t.Fatalf("report directories = %v", directories)
	}
}
