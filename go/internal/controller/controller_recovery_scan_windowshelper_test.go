package controller

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsBareSSHOrphanScanUsesPinnedHelper(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_RECOVERY_SCAN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	installIsolatedWriter(t)
	const sessionID = "0123456789abcdef0123456789abcdef"
	digest := strings.Repeat("a", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/forbidden", SHA256: digest}},
	}})
	config := core.DefaultConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: `.local\share\hel\workspaces`,
	}
	controller := Controller{Config: config, State: core.NewStateState()}
	// The recorded path is read as Windows does, whatever this controller is.
	workspace := `D:\work\` + sessionID
	ownership := `{"version":3,"workspace_id":"default","session_id":"` + sessionID + `","profile_id":"codex","bundle_id":"project","target_template_id":"winbox"}` + "\n\"present\"\n" + `{"session_id":"` + sessionID + `","workspace":"D:\\work\\` + sessionID + `"}` + "\n\"ok\"\n"
	var commands []string
	executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		line := strings.Join(command.Args, " ")
		commands = append(commands, line)
		if !strings.Contains(line, digest) || !strings.Contains(line, "--hel-run") {
			t.Fatalf("orphan scan bypassed the pinned helper: %s", line)
		}
		switch {
		case strings.Contains(line, "windows-probe") && strings.Contains(line, "recovery-markers"):
			return core.CommandOutput{
				Stdout: []byte(`.local\share\hel\workers\` + sessionID + `\ownership.json` + "\r\n"),
				Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n"),
			}, nil
		case strings.Contains(line, "windows-probe") && strings.Contains(line, "ownership"):
			return core.CommandOutput{
				Stdout: []byte(ownership),
				Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n"),
			}, nil
		default:
			t.Fatalf("unexpected orphan scan command: %s", line)
			return core.CommandOutput{}, nil
		}
	}}
	scan := controller.ScanOrphanWorkers(executor, true)
	if len(scan.Candidates) != 1 {
		t.Fatalf("candidates = %+v, warnings = %v", scan.Candidates, scan.Warnings)
	}
	candidate := scan.Candidates[0]
	if candidate.SessionID != sessionID || candidate.TargetTemplateID != "winbox" {
		t.Fatalf("candidate = %+v", candidate)
	}
	if candidate.Ownership == nil || candidate.Ownership.ProfileID != "codex" || candidate.Ownership.BundleID != "project" {
		t.Fatalf("ownership = %+v", candidate.Ownership)
	}
	locator, ok := candidate.Locator.(core.TargetLocatorSshBare)
	if !ok || locator.Host != "win.test" || locator.Workspace != workspace {
		t.Fatalf("locator = %+v", candidate.Locator)
	}
	if len(commands) != 2 {
		t.Fatalf("commands = %v", commands)
	}
}
