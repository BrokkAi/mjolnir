package targets

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsGitPassesArgumentsAndEnvironmentToTargetRunner(t *testing.T) {
	called := false
	executor := RemoteGitExecutor{SSH: core.SshTarget{Os: core.SshHostOsWindows}, WindowsGit: func(_ core.CommandExecutor, _ *core.SshTarget, command *core.CommandSpec) (core.CommandOutput, error) {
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

// Git on a project's remote host gets its own environment and only the
// variables a command sets, so a core.sshCommand read there would not answer
// for the network command that follows (#3103). The default-branch lookup on
// such a host is not preceded by one and reaches the remote with Mjolnir's
// batch-mode SSH command, on a POSIX host and on a Windows one.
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
				return advertised, nil
			}
			executor := &RemoteGitExecutor{
				Executor: &testExecutor{execute: record},
				SSH:      core.SshTarget{Destination: "project-host", Os: test.host},
				WindowsGit: func(_ core.CommandExecutor, _ *core.SshTarget, command *core.CommandSpec) (core.CommandOutput, error) {
					return record(command)
				},
			}
			source := core.ResolvedGitSource{Network: core.NetworkGitSource{FetchURL: "ssh://git@example.test/app.git"}, Checkout: "/srv/app", Remote: "origin"}
			branch, err := source.DefaultBranch(executor)
			if err != nil || branch != "release" {
				t.Fatalf("branch = %q, %v", branch, err)
			}
			if len(commands) != 1 || !strings.Contains(commands[0], "ls-remote") || !strings.Contains(commands[0], "BatchMode=yes") {
				t.Fatalf("commands = %q, want one ls-remote with the batch-mode SSH command", commands)
			}
		})
	}
}
