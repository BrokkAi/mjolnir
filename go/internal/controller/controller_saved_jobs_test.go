package controller

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// After an upgrade of mj a Windows host does not have the new build's helper,
// which the saved-jobs check runs (#2259). The check only says so; preparing
// uploads the helper once, and the worker upgrade that may follow links the
// same store entry instead of uploading it again.
func TestSavedClaudeJobsUseTheHelperThatPreparationPutOnWindows(t *testing.T) {
	const marker = "MJ_TEST_SAVED_JOBS_WINDOWS_HELPER"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	installIsolatedWriter(t)
	const windowsID, posixID = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	digest, err := core.WorkerExecutableDigest(source)
	requireNoError(t, err)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	config := core.DefaultConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	state := core.NewStateState()
	project := `C:\work\repo`
	for id, ssh := range map[string]core.SshConnection{
		windowsID: {Host: "win.test", Os: core.SshHostOsWindows},
		posixID:   {Host: "posix.test"},
	} {
		template := core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: ".local/share/hel/workspaces"}
		config.Targets[ssh.Host] = template
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		session.LastProfile, session.HarnessKind = "claude", core.HarnessKindClaude
		session.TargetTemplateID, session.TargetRuntime = ssh.Host, &runtime
		session.Target = core.TargetLocatorSshBare{Host: ssh.Host, Workspace: "workspace/" + id}
		session.ProjectDirectory = &project
		session.NoProjectMemory = true
		state.Sessions.Insert(id, session)
		state.EnvironmentOwners.Insert(id, id)
	}
	controller := Controller{Config: config, State: state}

	const completed = "hel-run-start\n\nhel-run-exit: 0\n"
	published, uploads, commands, schedule := false, 0, 0, "absent\n"
	executor := &checkpointTestsExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			commands++
			line := strings.Join(command.Args, " ")
			switch {
			case command.Purpose == "detect target platform":
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			case command.Purpose == "publish and link Mjolnir worker":
				published = true
			case strings.Contains(line, "--hel-run") && !(published && strings.Contains(line, digest)):
				return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
			case strings.Contains(line, "claude-jobs"):
				return core.CommandOutput{Stdout: []byte(schedule), Stderr: []byte(completed)}, nil
			}
			return core.CommandOutput{Stderr: []byte(completed)}, nil
		},
		executeWithStdin: func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
			if command.Purpose == "stage replacement Mjolnir worker" {
				uploads++
			}
			_, err := io.Copy(io.Discard, input)
			return core.CommandOutput{}, err
		},
	}
	if _, err := controller.HasSavedClaudeJobs(t.Context(), windowsID, executor); !errors.Is(err, targets.ErrWindowsHelperUnavailable) || uploads != 0 {
		t.Fatalf("check without a helper: err=%v uploads=%d", err, uploads)
	}
	for range 2 {
		requireNoError(t, controller.PrepareWindowsHelper(t.Context(), windowsID, executor))
	}
	if uploads != 1 {
		t.Fatalf("preparing twice uploaded %d times", uploads)
	}
	for _, want := range []bool{false, true} {
		if want {
			schedule = "present\n"
		}
		if saved, err := controller.HasSavedClaudeJobs(t.Context(), windowsID, executor); err != nil || saved != want {
			t.Fatalf("saved jobs = %v, %v; want %v", saved, err, want)
		}
	}

	backend, _, err := controller.workerPlacement(t.Context(), windowsID)
	requireNoError(t, err)
	worker, err := workerstaging.WorkerInstallForTarget(&backend, executor)
	requireNoError(t, err)
	staged, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, windowsID, worker)
	requireNoError(t, err)
	staged.Close()
	if uploads != 1 {
		t.Fatalf("the worker upgrade uploaded the prepared build again: %d uploads", uploads)
	}

	commands = 0
	requireNoError(t, controller.PrepareWindowsHelper(t.Context(), posixID, executor))
	if commands != 0 {
		t.Fatalf("a POSIX host was contacted %d times for a helper it does not need", commands)
	}
}
