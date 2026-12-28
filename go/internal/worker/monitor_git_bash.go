package worker

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// monitorGitBash looks past the session's Git launchers without changing
// the environment the monitor command will inherit.
func monitorGitBash(environment map[string]string) (string, error) {
	finder := launcher{env: environment}
	finder.bin, _ = finder.env.get(githubCLIBinEnv)
	git, err := finder.lookPath("git.exe")
	if err != nil {
		return "", fmt.Errorf("find Git for Windows bash for monitor: git.exe on session PATH: %w", err)
	}
	bash, err := core.GitForWindowsShell(git, "bash.exe")
	if err != nil {
		return "", fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	}
	return bash, nil
}
