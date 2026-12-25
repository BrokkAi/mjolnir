// Port of mj-worker/src/user_shell.rs: the Unix shell of a `!` command.

//go:build unix

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// userShellProgram is the shell that runs a `!` command: the session's
// `$SHELL` when it names a POSIX-compatible shell by absolute path,
// otherwise `/bin/sh`. The path is absolute so the child's own `PATH` (which
// a profile may point anywhere) is never searched for it.
func userShellProgram(environment map[string]string) (string, error) {
	posixShells := []string{"sh", "bash", "zsh", "dash", "ksh", "mksh", "ash"}
	shell := "/bin/sh"
	if candidate, ok := environment["SHELL"]; ok && filepath.IsAbs(candidate) &&
		slices.Contains(posixShells, filepath.Base(candidate)) {
		shell = candidate
	}
	if info, err := os.Stat(shell); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("shell %s not found", shell)
	}
	return shell, nil
}

// userShellCommand is the process that runs text in the session's shell, and
// that shell's path.
func userShellCommand(environment map[string]string, text string) (*exec.Cmd, string, error) {
	shell, err := userShellProgram(environment)
	if err != nil {
		return nil, "", err
	}
	return childCommand(shell, []string{"-c", githubCLILoginShellCommand(text)}, environment), shell, nil
}

// startUserShell starts command as the leader of a process group of its own,
// with its output on pipes.
func startUserShell(ctx context.Context, command *exec.Cmd) (stdout, stderr *os.File, tree userShellTree, err error) {
	setOwnProcessGroup(command)
	stdout, stderr, err = startWithOutputPipes(ctx, command)
	if err != nil {
		return nil, nil, nil, err
	}
	return stdout, stderr, core.NewProcessGroupGuard(command.Process.Pid), nil
}
