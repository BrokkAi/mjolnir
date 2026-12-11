package targets

import (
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
