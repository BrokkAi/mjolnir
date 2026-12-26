package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestReadLaunchConfigSelectsRootState(t *testing.T) {
	root := t.TempDir()
	enableFencedWorkerFixture(t)
	core.InstallFakeWorker(root, "hel", "#!/bin/sh\nexit 0\n")
	legacy := []byte(`{"session_id":"legacy","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	fenced := []byte(`{"session_id":"fenced","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	// Compare returned bytes: callers must publish precisely the settings read.
	for name, body := range map[string][]byte{"launch.json": legacy, core.FencedWorkerSettingsFile: fenced} {
		if err := os.WriteFile(filepath.Join(root, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	for _, tc := range []struct {
		fenced bool
		want   string
	}{{false, string(legacy)}, {true, string(fenced)}} {
		if tc.fenced {
			if err := os.WriteFile(filepath.Join(root, worker.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"accepted"}`), 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, got, err := readLaunchConfig(&backend, "session", root, core.ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Fatalf("got %s, want %s", got, tc.want)
		}
	}
}

func TestRemoteWindowsReadLaunchConfigUsesNativeProbe(t *testing.T) {
	const marker = "MJ_WINDOWS_SETTINGS_READER_TEST"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	digest := strings.Repeat("a", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: digest}}}})
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	for _, id := range []string{"legacy", "fenced"} {
		failProbe := false
		body := []byte(`{"session_id":"` + id + `","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"C:\\workspace","execution_policy":"configured_approvals"}`)
		executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "detect target platform" {
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			}
			line := strings.Join(command.Args, " ")
			if command.Purpose == "inspect worker launch state" {
				if id == "fenced" {
					return core.CommandOutput{}, nil
				}
				return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
			}
			if strings.Contains(line, "finish-cutover") {
				return core.CommandOutput{Stdout: []byte("published\n")}, nil
			}
			if strings.Contains(line, "read-launch") {
				record := `{"revision":0}`
				if id == "fenced" {
					record = `{"revision":1,"state":"cutover"}`
				}
				return core.CommandOutput{Stdout: []byte(record), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
			}
			layout := core.WorkerRootLayouts(id == "fenced")
			if !strings.Contains(line, digest) || !strings.Contains(line, "windows-probe") || !strings.Contains(line, "--settings-name") || !strings.Contains(line, layout.Settings) {
				t.Fatalf("unexpected Windows command: %s", line)
			}
			if failProbe {
				return core.CommandOutput{Status: 9, Stderr: []byte("hel-run-start\nsettings access denied\nhel-run-exit: 9\n")}, nil
			}
			return core.CommandOutput{Stdout: body, Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}}
		launch, got, err := readLaunchConfig(backend, "session", `C:\worker`, executor)
		if err != nil || launch.SessionID != id || string(got) != string(body) {
			t.Fatalf("launch=%+v settings=%s err=%v", launch, got, err)
		}
		failProbe = true
		_, _, err = readLaunchConfig(backend, "session", `C:\worker`, executor)
		if err == nil || !strings.Contains(err.Error(), "settings") || !strings.Contains(err.Error(), "9") || !strings.Contains(err.Error(), "settings access denied") {
			t.Fatalf("settings probe error = %v", err)
		}
	}
}

func TestReadLaunchConfigFinishesInterruptedCutover(t *testing.T) {
	root := t.TempDir()
	body := []byte(`{"session_id":"legacy","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	if err := os.WriteFile(filepath.Join(root, "launch.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	_, got, err := readLaunchConfig(&backend, "session", root, core.ProcessExecutor{})
	if err != nil || string(got) != string(body) {
		t.Fatalf("settings=%s error=%v", got, err)
	}
}
