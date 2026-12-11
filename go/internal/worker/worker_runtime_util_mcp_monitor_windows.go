// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: a
// Windows monitor shell and Windows ExitStatus Debug.

//go:build windows

package worker

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// utilMCPMonitorCommand uses the Git for Windows bash that runs agent shell
// commands, found beside the Git for Windows sh used by our fixtures.
func utilMCPMonitorCommand(environment map[string]string, text string) (*exec.Cmd, error) {
	path, ok := core.LookupEnvironment(environment, "PATH")
	if !ok || path == "" {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: session PATH is unavailable")
	}
	lookup := maps.Clone(environment)
	for key := range lookup {
		if strings.EqualFold(key, "PATH") {
			delete(lookup, key)
		}
	}
	lookup["PATH"] = path
	git := childCommand("git.exe", []string{"--exec-path"}, lookup)
	selected, err := filepath.Abs(filepath.Dir(git.Path))
	if err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	}
	found := false
	for _, directory := range filepath.SplitList(path) {
		if directory == "" {
			directory = "."
		}
		absolute, err := filepath.Abs(directory)
		if err == nil && strings.EqualFold(filepath.Clean(absolute), filepath.Clean(selected)) {
			found = true
			break
		}
	}
	if !found || git.Err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: git.exe is not on the session PATH")
	}
	shell, err := core.POSIXShellFromGit(git)
	if err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	}
	bash := filepath.Join(filepath.Dir(shell), "bash.exe")
	if info, err := os.Stat(bash); err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Git for Windows bash is not a regular file: %s", bash)
	}
	return childCommand(bash, []string{"-c", text}, environment), nil
}

// utilMCPSuccessStatusDebug is Rust's Debug of a successful ExitStatus.
const utilMCPSuccessStatusDebug = "ExitStatus(ExitStatus(0))"

// utilMCPExitStatusDebug is Rust's Debug of the ExitStatus of a failed wait.
func utilMCPExitStatusDebug(state *exec.ExitError) (string, bool) {
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("ExitStatus(ExitStatus(%d))", status.ExitCode), true
}
