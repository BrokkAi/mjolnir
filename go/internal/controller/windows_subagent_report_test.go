package controller

import (
	"errors"
	"log/slog"
	"slices"

	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsReportDirectoryUsesPinnedReadOnlyHelper(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_REPORT_RUNNER"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	digest := strings.Repeat("a", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/forbidden", SHA256: digest}}}})
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	var calls int
	missing := false
	removing := false
	executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		calls++
		line := strings.Join(command.Args, " ")
		if removing {
			if !strings.Contains(line, digest) || !strings.Contains(line, "remove-subagent-reports") || !strings.Contains(line, `C:\repo\.mj\agents`) || !strings.Contains(line, "--child") || !strings.Contains(line, "abcdef") {
				t.Fatalf("wrong removal command: %s", line)
			}
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		if !strings.Contains(line, digest) || !strings.Contains(line, "ensure-directory") || !strings.Contains(line, "--print-absolute") || !strings.Contains(line, "--exclude-in") {
			t.Fatalf("wrong command: %s", line)
		}
		if missing {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		return core.CommandOutput{Stdout: []byte("C:\\repo\\.mj\\agents\r\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	project := `C:\repo`
	got, err := prepareReportDir(executor, backend, "parent", `C:\repo\.mj\agents`, &project)
	if err != nil || got != `C:\repo\.mj\agents` || calls != 1 {
		t.Fatalf("directory=%q calls=%d err=%v", got, calls, err)
	}
	removing = true
	reports := []struct{ V0, V1 string }{{"abcdef", `C:\repo\.mj\agents\abcdef`}}
	if err := cleanupOwnedReports(&reclamation{environment: store.EnvironmentRecord{Placement: store.EnvironmentPlacement{ProjectDirectory: &project}}}, backend, "parent", reports, executor); err != nil {
		t.Fatal(err)
	}
	removing = false
	calls = 1
	missing = true
	_, err = prepareReportDir(executor, backend, "parent", `C:\repo\.mj\agents`, &project)
	if err == nil || !errors.Is(err, targets.ErrWindowsHelperUnavailable) || calls != 2 {
		t.Fatalf("missing helper: calls=%d err=%v", calls, err)
	}
}

func TestWindowsReportExportLayoutUsesTargetPaths(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "windows"
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `C:\workspace`}
	project := `C:\Users\dev\project`
	session.ProjectDirectory = &project
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	state.EnvironmentOwners.Insert(id, id)
	controller := Controller{Config: config, State: state}
	layout, err := controller.SessionExportLayout(id, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if layout.WorkspaceRoot != `C:\Users\dev` || len(layout.Repositories) != 1 || layout.Repositories[0].RelativeDestination != "project" || layout.ReportRoot != `C:\Users\dev\project\.mj\agents` {
		t.Fatalf("layout = %+v", layout)
	}
}

func TestWindowsParkHarvestStoppedLogin(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_LOGIN_RUNNER"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	const id = "0123456789abcdef0123456789abcdef"
	const workspace = `C:\workspace\` + id
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: workspace, SSH: &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows}}
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	session := store.CheckpointTestSession(id)
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &settings
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "windows"
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: workspace}
	project := `C:\Users\dev\project`
	session.ProjectDirectory = &project
	session.HarnessKind = core.HarnessKindCodex
	session.LastProfile = "codex-a"
	canonical := t.TempDir()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, canonical)
	loginPath := filepath.Join(canonical, "auth.json")
	stale := `{"auth_mode":"chatgpt","tokens":{"account_id":"a","access_token":"old","refresh_token":"old","id_token":"id"},"last_refresh":"2026-01-01T00:00:00Z"}`
	fresh := strings.ReplaceAll(strings.ReplaceAll(stale, "old", "fresh"), "01-01", "02-01")
	c := Controller{Config: config}
	c.State.Sessions.Insert(id, session)
	c.State.EnvironmentOwners.Insert(id, id)
	root, err := core.WorkerRoot(backend, id)
	requireNoError(t, err)
	launch, err := c.currentWorkerLaunchConfig(id, backend)
	requireNoError(t, err)
	want := core.SSHWindowsDirectCommandInHome(core.SshTrafficClassControl, backend.SSH, []string{
		targets.WindowsWorkerBinary(root), "worker", "windows-probe", "--root", core.TextForSSH(core.SshHostOsWindows, root),
		"--mode", "staged-login", "--home", core.TextForSSH(core.SshHostOsWindows, launch.HarnessHome), "--harness", "codex",
	})
	for _, tc := range []struct {
		name      string
		reply     core.CommandOutput
		wantLogin string
	}{
		{"installed worker", core.CommandOutput{Stdout: []byte(`{"profile_id":"codex-a"}` + "\x00" + fresh)}, fresh},
		{"older worker", core.CommandOutput{Status: 2, Stderr: []byte("usage: windows-probe: unknown mode staged-login")}, stale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireNoError(t, os.WriteFile(loginPath, []byte(stale), 0600))
			calls := 0
			executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				if command.Program != want.Program || !slices.Equal(command.Args, want.Args) || !command.SensitiveOutput {
					t.Fatalf("expected a sensitive installed worker probe, got %s %q (sensitive=%v)", command.Program, command.Args, command.SensitiveOutput)
				}
				return tc.reply, nil
			}}
			log := core.NewCapturedLog()
			previous := slog.Default()
			slog.SetDefault(slog.New(log))
			defer slog.SetDefault(previous)
			requireNoError(t, c.harvestParkedLogin(t.Context(), id, &session, backend, executor))
			got, err := os.ReadFile(loginPath)
			requireNoError(t, err)
			if calls != 1 || string(got) != tc.wantLogin {
				t.Fatalf("calls=%d login=%s", calls, got)
			}
			warnings := log.At(slog.LevelWarn)
			if tc.reply.Status == 0 {
				if len(warnings) != 0 {
					t.Fatalf("unexpected warnings: %v", warnings)
				}
			} else if len(warnings) != 1 || !strings.Contains(warnings[0], "could not pull parked native login") || !strings.Contains(warnings[0], "unknown mode staged-login") {
				t.Fatalf("missing older worker diagnostic: %v", warnings)
			}
		})
	}
}
