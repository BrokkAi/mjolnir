//go:build !windows

package targets

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRemoteGitUsesHostSSHSettings(t *testing.T) {
	for _, tc := range []struct {
		name                                                  string
		global, operator, misleading, controller, wantDefault bool
	}{
		{"global", true, false, false, false, false},
		{"executable", false, false, false, false, false},
		{"operator", false, true, false, false, false},
		{"GIT_CONFIG", false, false, true, false, true},
		{"controller", false, false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The controller's askpass policy does not reach the host either.
			t.Setenv("SSH_ASKPASS_REQUIRE", "never")
			t.Setenv("GIT_SSH_COMMAND", "controller")
			if !tc.controller {
				if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
					t.Fatal(err)
				}
			}
			home := t.TempDir()
			file := filepath.Join(home, "ignored ' file")
			if tc.global {
				file = filepath.Join(home, ".gitconfig")
			}
			if err := os.WriteFile(file, []byte("[core]\nsshCommand = host\n"), 0600); err != nil {
				t.Fatal(err)
			}
			env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1"}
			t.Setenv("GIT_SSH", "controller")
			if tc.name == "executable" {
				env = append(env, "GIT_SSH=host")
			}
			if tc.operator {
				env = append(env, "GIT_SSH_COMMAND=")
			}
			if tc.misleading {
				env = append(env, "GIT_CONFIG="+file)
			}
			calls := 0
			remote := &RemoteGitExecutor{SSH: core.SshTarget{Destination: "host", Os: core.SshHostOsPosix}, Executor: &testExecutor{execute: func(c *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				sh := exec.Command("sh", "-c", c.Args[len(c.Args)-1])
				sh.Dir = home
				sh.Env = env
				out, err := core.RunWithInput(sh, nil)
				if err != nil {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{Status: out.Status.ExitCode(), Stdout: out.Stdout, Stderr: out.Stderr}, nil
			}}}
			cmd := core.NewCommandSpec("git", []string{"-C", home, "fetch"})
			if err := core.UnattendedNetworkGit(&cmd, remote); err != nil {
				t.Fatal(err)
			}
			value, set := cmd.Env["GIT_SSH_COMMAND"]
			if set != tc.wantDefault || set && value != core.NonInteractiveGitSSHCommand {
				t.Errorf("GIT_SSH_COMMAND = %q, want default %v", value, tc.wantDefault)
			}
			if cmd.Env["SSH_ASKPASS_REQUIRE"] != "force" || cmd.Env["SSH_ASKPASS"] != "false" {
				t.Errorf("prompt guard = %q %q, want force false", cmd.Env["SSH_ASKPASS_REQUIRE"], cmd.Env["SSH_ASKPASS"])
			}
			if calls != 1 {
				t.Errorf("got %d host reads, want 1", calls)
			}
			if tc.misleading {
				read := core.NewCommandSpec("git", []string{"config", "--get", "core.sshCommand"})
				read.Env = map[string]string{"GIT_CONFIG": file}
				read.EnvRemove = []string{"GIT_CONFIG"}
				if out, err := remote.Execute(&read); err != nil || out.Status != 1 {
					t.Fatalf("EnvRemove: %+v, %v", out, err)
				}
			}
		})
	}
}
