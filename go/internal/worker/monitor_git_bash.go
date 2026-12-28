package worker

import (
	"fmt"
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// monitorGitBash looks past the session's Git launchers without changing
// the environment the monitor command will inherit.
func monitorGitBash(environment map[string]string) (string, error) {
	finder := launcher{env: environment}
	finder.bin, _ = finder.env.get(githubCLIBinEnv)
	return finder.monitorGitBash()
}

func (l *launcher) monitorGitBash() (string, error) {
	var bash string
	var firstErr error
	l.walkPath("git.exe", func(git string) bool {
		shell, err := core.GitForWindowsShell(git, "bash.exe")
		if err == nil {
			bash = shell
			return true
		}
		if firstErr == nil {
			firstErr = err
		}
		return false
	})
	if bash != "" {
		return bash, nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("git.exe on session PATH: %w", exec.ErrNotFound)
	}
	return "", fmt.Errorf("find Git for Windows bash for monitor: %w", firstErr)
}
