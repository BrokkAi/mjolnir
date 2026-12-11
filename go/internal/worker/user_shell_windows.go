// The Windows shell of a `!` command: Windows PowerShell, which every
// Windows host has. Rust's worker had none there.

//go:build windows

package worker

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// userShellEnvironmentValue is the session's value for a variable, whose
// name Windows compares without regard to case.
func userShellEnvironmentValue(environment map[string]string, name string) (string, bool) {
	for key, value := range environment {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

// userShellSystemRoot is the Windows directory: the session's `SystemRoot`,
// or this worker's own when the session names none.
func userShellSystemRoot(environment map[string]string) string {
	if root, ok := userShellEnvironmentValue(environment, "SystemRoot"); ok && filepath.IsAbs(root) {
		return root
	}
	return os.Getenv("SystemRoot")
}

// userShellProgram is the shell that runs a `!` command: Windows PowerShell
// at its fixed place below the Windows directory. The path is absolute so
// the child's own `PATH` (which a profile may point anywhere) is never
// searched for it.
func userShellProgram(environment map[string]string) (string, error) {
	shell := filepath.Join(userShellSystemRoot(environment), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if info, err := os.Stat(shell); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("shell %s not found", shell)
	}
	return shell, nil
}

// userShellScript is text as PowerShell runs it for a `!` command. Progress
// records would arrive as CLIXML on stderr. PowerShell exits 0 or 1 whatever
// a program it ran exited with, so the last statement's failure is passed on
// as `sh -c` passes it on: the program's exit code, or 1 for a failed
// PowerShell command.
func userShellScript(text string) string {
	return "$ProgressPreference = 'SilentlyContinue'\n" + text +
		"\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }\n"
}

// userShellCommand is the process that runs text in PowerShell, and that
// shell's path. The script travels as base64 of its UTF-16LE text, so it
// needs no quoting. PowerShell does not start without `SystemRoot`.
func userShellCommand(environment map[string]string, text string) (*exec.Cmd, string, error) {
	shell, err := userShellProgram(environment)
	if err != nil {
		return nil, "", err
	}
	units := utf16.Encode([]rune(userShellScript(text)))
	script := make([]byte, 0, len(units)*2)
	for _, unit := range units {
		script = append(script, byte(unit), byte(unit>>8))
	}
	environment = maps.Clone(environment)
	if _, ok := userShellEnvironmentValue(environment, "SystemRoot"); !ok {
		applyEnvOverrides(environment, map[string]string{"SystemRoot": userShellSystemRoot(environment)})
	}
	return childCommand(shell, []string{
		"-NoLogo", "-NoProfile", "-NonInteractive", "-InputFormat", "None", "-OutputFormat", "Text",
		"-EncodedCommand", base64.StdEncoding.EncodeToString(script),
	}, environment), shell, nil
}

// userShellJob is the job object that holds the shell and all it started.
type userShellJob struct {
	job *core.OwnedJob
}

func (j userShellJob) Kill() {
	if err := j.job.Terminate(1); err != nil {
		slog.Warn("could not terminate a user shell's job", "error", err.Error())
	}
}

func (j userShellJob) Close() { j.job.Close() }

// startUserShell starts command inside a job object of its own, with its
// output on pipes. The shell starts suspended and joins the job before it
// runs, so nothing it starts escapes the job.
func startUserShell(command *exec.Cmd) (stdout, stderr *os.File, tree userShellTree, err error) {
	var job *core.OwnedJob
	stdout, stderr, err = startWithOutputPipesUsing(command, func(command *exec.Cmd) error {
		started, err := core.SpawnChildInJob(command)
		job = started
		return err
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return stdout, stderr, userShellJob{job: job}, nil
}
