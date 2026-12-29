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

func terminalCommand(spawn *TerminalSpawn, environment map[string]string) (*exec.Cmd, error) {
	var direct *exec.Cmd
	if len(spawn.Args) != 0 {
		direct = childCommand(spawn.Command, spawn.Args, environment)
	}
	line, err := windowsTerminalLine(spawn, direct)
	if err != nil {
		return nil, err
	}
	if line == "" {
		return direct, nil
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, fmt.Errorf("locate client terminal shell: %w", err)
	}
	command := childCommand(filepath.Join(system, "cmd.exe"), nil, environment)
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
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
