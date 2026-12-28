package targets

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsGitPassesArgumentsAndEnvironmentToTargetRunner(t *testing.T) {
	called := false
	executor := RemoteGitExecutor{SSH: core.SshTarget{Os: core.SshHostOsWindows}, WindowsGit: func(_ core.CommandExecutor, _ *core.SshTarget, command *core.CommandSpec, _ string) (core.CommandOutput, error) {
		called = true
		if command.Args[0] != `--format=%H` || command.Env["GIT_CONFIG_NOSYSTEM"] != "1" {
			t.Fatalf("%+v", command)
		}
		return core.CommandOutput{Stdout: []byte("result")}, nil
	}}
	command := core.NewCommandSpec("git", []string{`--format=%H`})
	command.Env = map[string]string{"GIT_CONFIG_NOSYSTEM": "1"}
	output, err := executor.Execute(&command)
	if err != nil || !called || string(output.Stdout) != "result" {
		t.Fatalf("%+v %v", output, err)
	}
}

// The default-branch lookup on a project's remote host first asks that host
// whether Git there has an SSH command, and gets Mjolnir's batch-mode command
// when it has none, on a POSIX host and on a Windows one (#3140).
func TestRemoteHostDefaultBranchLookupKeepsTheDefaultSSHCommand(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "")
	if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
		t.Fatal(err)
	}
	advertised := core.CommandOutput{Stdout: []byte("ref: refs/heads/release\tHEAD\n0123456789012345678901234567890123456789\tHEAD\n")}
	for _, test := range []struct {
		name string
		host core.SshHostOs
	}{{"POSIX host", core.SshHostOsPosix}, {"Windows host", core.SshHostOsWindows}} {
		t.Run(test.name, func(t *testing.T) {
			var commands []string
			record := func(command *core.CommandSpec) (core.CommandOutput, error) {
				line := strings.Join(command.Args, " ")
				if value, ok := command.Env["GIT_SSH_COMMAND"]; ok {
					line += " GIT_SSH_COMMAND=" + value
				}
				commands = append(commands, line)
				if len(commands) == 1 {
					return core.CommandOutput{Status: 1}, nil
				}
				return advertised, nil
			}
			executor := &RemoteGitExecutor{
				Executor: &testExecutor{execute: record},
				SSH:      core.SshTarget{Destination: "project-host", Os: test.host},
				WindowsGit: func(_ core.CommandExecutor, _ *core.SshTarget, command *core.CommandSpec, _ string) (core.CommandOutput, error) {
					return record(command)
				},
			}
			source := core.ResolvedGitSource{Network: core.NetworkGitSource{FetchURL: "ssh://git@example.test/app.git"}, Checkout: "/srv/app", Remote: "origin"}
			branch, err := source.DefaultBranch(executor)
			if err != nil || branch != "release" {
				t.Fatalf("branch = %q, %v", branch, err)
			}
			if len(commands) != 2 || !strings.Contains(commands[0], "core.sshCommand") || !strings.Contains(commands[1], "ls-remote") || !strings.Contains(commands[1], "BatchMode=yes") {
				t.Fatalf("commands = %q, want config read then ls-remote with the batch-mode SSH command", commands)
			}
		})
	}
}
