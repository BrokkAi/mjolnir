//go:build windows

package worker

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// A structured request carries literal arguments. Only a whole command
// line needs cmd.exe, whose /s /c takes the text between the outer quotes.
func terminalCommand(spawn *TerminalSpawn, environment map[string]string) (*exec.Cmd, error) {
	if len(spawn.Args) != 0 {
		return childCommand(spawn.Command, spawn.Args, environment), nil
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, fmt.Errorf("locate client terminal shell: %w", err)
	}
	command := childCommand(filepath.Join(system, "cmd.exe"), nil, environment)
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /v:off /s /c "` + spawn.Command + `"`}
	return command, nil
}

func finishTerminalTree(tree userShellTree) { tree.Close() }

// terminalExitFromStatus reports the exit code only; there are no signals.
// Rust reads the code as an i32, so a code past i32's range (a Windows
// NTSTATUS such as 0xC0000005) has no u32 form and is reported as absent.
func terminalExitFromStatus(state *os.ProcessState) TerminalExit {
	code := state.ExitCode()
	if code < 0 || code > math.MaxInt32 {
		return TerminalExit{}
	}
	exitCode := uint32(code)
	return TerminalExit{ExitCode: &exitCode}
}
