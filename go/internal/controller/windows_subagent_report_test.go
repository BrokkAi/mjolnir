package controller

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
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
			return core.CommandOutput{Status: 1}, nil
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
	data := []byte(core.WorkerBuildStamp())
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, data, 0600))
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	key := workerstaging.WorkerBinarySourceKey{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{key: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}}}})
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
	requireNoError(t, os.WriteFile(loginPath, []byte(stale), 0600))
	c := Controller{Config: config}
	c.State.Sessions.Insert(id, session)
	c.State.EnvironmentOwners.Insert(id, id)
	root, err := core.WorkerRoot(backend, id)
	requireNoError(t, err)
	launch, err := c.currentWorkerLaunchConfig(id, backend)
	requireNoError(t, err)
	var verified, published bool
	executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			return core.CommandOutput{}, err
		}
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		line := strings.Join(command.Args, " ")
		switch command.Purpose {
		case "verify shared Mjolnir worker":
			if !strings.Contains(line, "windows-store") || !strings.Contains(line, "ensure") || !strings.Contains(line, digest) {
				t.Fatalf("unexpected verification %s", line)
			}
			verified = true
			const mismatch = workerstore.WindowsStoreDigestMismatchExitCode
			return core.CommandOutput{Status: mismatch, Stderr: []byte(fmt.Sprintf("hel-run-start\n\nhel-run-exit: %d\n", mismatch))}, nil
		case "publish and link Mjolnir worker":
			published = true
			return core.CommandOutput{}, nil
		}
		if !strings.Contains(line, "windows-probe") {
			return core.CommandOutput{}, nil
		}
		if !verified || !published {
			t.Fatal("read before helper preparation")
		}
		if strings.Contains(line, "claude") {
			return core.CommandOutput{Stdout: []byte(`{"profile_id":"claude"}` + "\x00" + `{"claudeAiOauth":{"accessToken":"new","refreshToken":"grant"}}`), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		for _, arg := range []string{digest, "windows-probe", "--mode", "staged-login", "--root", core.TextForSSH(core.SshHostOsWindows, root), "--home", core.TextForSSH(core.SshHostOsWindows, launch.HarnessHome), "--harness", "codex"} {
			if !strings.Contains(line, arg) {
				t.Fatalf("missing %q in %s", arg, line)
			}
		}
		return core.CommandOutput{Stdout: []byte(`{"profile_id":"codex-a"}` + "\x00" + fresh), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	executor.executeWithStdin = func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		_, err := io.Copy(io.Discard, input)
		return core.CommandOutput{}, err
	}
	noCommands := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		t.Fatalf("unexpected %s", command.Purpose)
		return core.CommandOutput{}, nil
	}}
	skipped := session
	skipped.State = core.SessionStateParked
	c.State.Sessions.Insert(id, skipped)
	requireNoError(t, c.PrepareParkLoginRead(t.Context(), id, noCommands))
	claude := session
	claude.HarnessKind = core.HarnessKindClaude
	claude.LastProfile = "claude"
	c.Config.Profiles["claude"] = core.NewHarnessProfile(claude.HarnessKind, t.TempDir())
	c.State.Sessions.Insert(id, claude)
	// A sign-in inside a Claude session can leave a refresh grant.
	requireNoError(t, c.PrepareParkLoginRead(t.Context(), id, executor))
	// Read the grant without installing it in a host's Claude Keychain.
	claudeLaunch, err := c.currentWorkerLaunchConfig(id, backend)
	requireNoError(t, err)
	ops := targets.OperationsFor(backend, workerstaging.ControlWorker{})
	_, grant, err := ops.ReadStagedLogin(executor, root, claudeLaunch.HarnessHome, claude.HarnessKind)
	requireNoError(t, err)
	if !core.CredentialHoldsRefreshToken(claude.HarnessKind, grant) {
		t.Fatal("missing Claude grant")
	}
	verified, published = false, false
	c.State.Sessions.Insert(id, session)
	requireNoError(t, c.PrepareParkLoginRead(t.Context(), id, executor))
	adopted, err := c.harvestStoppedLogin(t.Context(), id, &session, backend, executor)
	requireNoError(t, err)
	got, err := os.ReadFile(loginPath)
	requireNoError(t, err)
	if !adopted || string(got) != fresh {
		t.Fatalf("adopted=%v login=%s", adopted, got)
	}
}
