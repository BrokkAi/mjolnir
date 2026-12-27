package controller

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Git can repeat a credential in what it prints, so a failed check of Git on
// the project machine keeps only its status, on either kind of SSH host.
func TestCreateProjectGitCheckKeepsBackWhatGitPrinted(t *testing.T) {
	const marker = "MJ_TEST_CREATE_PROJECT_GIT_CHECK"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	// The Windows host's Git runs through the pinned helper.
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}},
	}})
	const secret = "SECRET-2781"
	printed := "fatal: https://me:" + secret + "@github.com/me/app.git\n"
	for _, host := range []struct {
		os   core.SshHostOs
		path string
		// answer is how the host reports Git's status 128.
		answer func(line string) core.CommandOutput
	}{
		{core.SshHostOsPosix, "/work/app", func(string) core.CommandOutput {
			return core.CommandOutput{Status: 128, Stderr: []byte(printed)}
		}},
		{core.SshHostOsWindows, `C:\work\app`, func(line string) core.CommandOutput {
			if line == "echo %PROCESSOR_ARCHITECTURE%" {
				return core.CommandOutput{Stdout: []byte("AMD64\r\n")}
			}
			return core.CommandOutput{Status: 128, Stderr: []byte("hel-run-start\n" + printed + "\nhel-run-exit: 128\n")}
		}},
	} {
		executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			return host.answer(command.Args[len(command.Args)-1]), nil
		}}
		ssh := core.SshTarget{Destination: "me@builder.invalid", Os: host.os}
		folder := &projectFolder{path: host.path, ssh: &ssh, git: workerstaging.NewProjectGit(executor, &ssh), executor: executor}
		filled, err := folder.prepare()
		if err == nil || filled || err.Error() != "git --version exited with status 128" {
			t.Errorf("host %q: filled %t, error %v, want only the status of git --version", host.os, filled, err)
		}
	}
}

// The Windows helper tells only whether the folder exists. One that Git
// refuses as no checkout, such as a folder whose .git is a bare repository,
// exists and must not be taken for a missing one to clone into.
func TestCreateProjectOnWindowsTakesOnlyAMissingFolderAsEmpty(t *testing.T) {
	const marker = "MJ_TEST_CREATE_PROJECT_WINDOWS_FOLDER"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}},
	}})
	for _, folder := range []struct {
		status int
		stderr string
		filled bool
	}{
		{core.WindowsGitMissingDirectoryStatus, core.WindowsGitMissingDirectorySentinel + "\n", false},
		{128, "fatal: this operation must be run in a work tree\n", true},
		{128, "fatal: not a git repository (or any of the parent directories): .git\n", true},
	} {
		calls := 0
		executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Args[len(command.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
				return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
			}
			// The first Git command is `git --version`; the second validates.
			if calls++; calls == 1 {
				return core.CommandOutput{Stdout: []byte("git version 2.47.1.windows.1\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
			}
			return core.CommandOutput{Status: folder.status, Stderr: []byte("hel-run-start\n" + folder.stderr + "\nhel-run-exit: " + strconv.Itoa(folder.status) + "\n")}, nil
		}}
		ssh := core.SshTarget{Destination: "me@builder.invalid", Os: core.SshHostOsWindows}
		project := &projectFolder{path: `C:\work\app`, ssh: &ssh, git: workerstaging.NewProjectGit(executor, &ssh), executor: executor}
		filled, err := project.prepare()
		if err != nil || filled != folder.filled || calls != 2 {
			t.Errorf("%q: filled %t, want %t, after %d Git commands: %v", folder.stderr, filled, folder.filled, calls, err)
		}
	}
}
