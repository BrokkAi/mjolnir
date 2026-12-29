//go:build windows

package worker

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"golang.org/x/sys/windows"
)

func terminalCommand(spawn *TerminalSpawn, environment map[string]string) (*exec.Cmd, error) {
	if spawn.Command == "" {
		return nil, errors.New("empty client terminal command")
	}
	// With no separate arguments the command is shell text, as on Unix.
	if len(spawn.Args) == 0 {
		return terminalScriptCommand(spawn.Command, environment)
	}

	program := spawn.Command
	var direct *exec.Cmd
	if windowsTerminalBare(program) {
		// Only the lookup sees an absolute PATH. The child gets the original.
		cwd, err := filepath.Abs(spawn.Cwd)
		if err != nil {
			return nil, err
		}
		path, hasPath := core.LookupEnvironment(environment, "PATH")
		path, err = resolveRelativePathEntries(path, cwd)
		if err != nil {
			return nil, err
		}
		if resolved, found := harnessinstall.FindExecutableOnPath(program, path, hasPath); found {
			program = resolved
		} else if strings.EqualFold(program, "cmd") || strings.EqualFold(program, "cmd.exe") {
			direct, err = terminalSystemCmd(spawn.Args, environment)
			if err != nil {
				return nil, err
			}
		} else {
			return terminalShellWords(program, spawn.Args, environment)
		}
	}
	if direct == nil {
		direct = childCommand(program, spawn.Args, environment)
	}
	direct.Args[0] = spawn.Command
	direct.Dir = spawn.Cwd
	path, err := core.WindowsApplication(direct)
	if err != nil {
		return nil, err
	}
	direct.Path = path
	if windowsTerminalBatch(direct.Path) {
		return terminalShellWords(direct.Path, spawn.Args, environment)
	}
	if strings.EqualFold(filepath.Base(direct.Path), "cmd.exe") {
		line, err := explicitCmdLine(syscall.EscapeArg(direct.Path), spawn.Args)
		if err != nil {
			return nil, err
		}
		if line != "" {
			direct.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
		}
	}
	return direct, nil
}

func terminalShellWords(program string, args []string, environment map[string]string) (*exec.Cmd, error) {
	line, err := core.WindowsShellCommandLine(slices.Concat([]string{program}, args))
	if err != nil {
		return nil, err
	}
	return terminalScriptCommand(line, environment)
}

func terminalScriptCommand(script string, environment map[string]string) (*exec.Cmd, error) {
	command, err := terminalSystemCmd(nil, environment)
	if err != nil {
		return nil, err
	}
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /v:off /s /c "` + script + `"`}
	return command, nil
}

func terminalSystemCmd(args []string, environment map[string]string) (*exec.Cmd, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, fmt.Errorf("locate client terminal shell: %w", err)
	}
	return childCommand(filepath.Join(system, "cmd.exe"), args, environment), nil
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
