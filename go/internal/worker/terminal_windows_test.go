package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The leader can exit while its descendant holds both pipes. Stop must
// still reach the descendant, but never the worker or another terminal.
func TestWindowsTerminalJobSurvivesLeaderExit(t *testing.T) {
	reports, _ := newRuntimeEventChannel(16)
	registry, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Shutdown(context.Background())
	dir := filepath.Join(t.TempDir(), "terminal with spaces")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	start := func(action ...string) string {
		t.Helper()
		spawn := terminalProgram(t, TerminalSpawn{}, action...)
		spawn.Cwd = dir
		spawn.OutputByteLimit = 256 << 10
		id, err := registry.Create(t.Context(), spawn)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	sibling := start("sleep")
	const name = "child & parent %SystemRoot%.txt"
	id := start("orphan", name)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var leader, child int
	for {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		if n, _ := fmt.Sscan(string(data), &leader, &child); n == 2 && processHasEnded(leader) {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("leader never exited or literal file name missing: %q", data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !testProcessExists(child) || !registry.Kill(id) {
		t.Fatal("terminal lost its live descendant")
	}
	exit, _ := registry.ExitReceiver(id)
	if status := WaitForExit(ctx, exit); status.ExitCode == nil || *status.ExitCode != 7 {
		t.Fatalf("expected leader exit 7 after the pipes closed, got %s", toValueJSON(t, status))
	}
	assertProcessesAreGone(t, []int{child})
	output, _ := registry.Output(id)
	if output.Truncated || strings.Count(output.Output, "a") != 128<<10 || strings.Count(output.Output, "b") != 128<<10 {
		t.Fatalf("lost terminal output: %d bytes, truncated=%t", len(output.Output), output.Truncated)
	}
	if other, ok := registry.Output(sibling); !ok || other.Exit != nil {
		t.Fatalf("sibling also stopped: %+v", other.Exit)
	}
}

// processHasEnded says whether the process is signaled as ended. Its exit code
// can be read a moment earlier, and ending its job in that moment still
// replaces the code.
func processHasEnded(pid int) bool {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER) // no such process
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	event, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && event == windows.WAIT_OBJECT_0
}

func TestWindowsTerminalCommandArguments(t *testing.T) {
	reports, _ := newRuntimeEventChannel(32)
	registry, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Shutdown(context.Background())

	cwd := t.TempDir()
	bin := filepath.Join(cwd, "tools with spaces")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	fixture := terminalProgram(t, TerminalSpawn{}, "argv")
	shim := `@"%FIXTURE_EXE%" "-test.run=^TestTerminalFixture$" -- mj-terminal-fixture argv %*` + "\r\n"
	if err := os.WriteFile(filepath.Join(bin, "tool.cmd"), []byte(shim), 0600); err != nil {
		t.Fatal(err)
	}
	// Only the worker's PATH contains echo.exe. The terminal must use the built-in.
	ambient := t.TempDir()
	if err := os.WriteFile(filepath.Join(ambient, "echo.exe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ambient)
	root := os.Getenv("SystemRoot")
	env := [][2]string{
		{"SystemRoot", root},
		{"PATH", bin},
		{"FIXTURE_EXE", fixture.Command},
	}
	check := func(t *testing.T, spawn TerminalSpawn, want string) {
		t.Helper()
		spawn.Cwd = cwd
		spawn.Env = env
		spawn.OutputByteLimit = 64 << 10
		checkTerminalOutput(t, registry, spawn, want)
	}
	for _, name := range []string{"tool.cmd", "tool", `.\tools with spaces\tool`, filepath.Join(bin, "tool")} {
		t.Run(name, func(t *testing.T) {
			args := []string{"first", "two words", "&", "%SystemRoot%", "last"}
			check(t, TerminalSpawn{Command: name, Args: args}, fmt.Sprintf("%q", args))
		})
	}
	t.Run("builtin", func(t *testing.T) {
		check(t, TerminalSpawn{Command: "echo", Args: []string{"hello", "world"}}, "hello world\r\n")
	})
	t.Run("mkdir", func(t *testing.T) {
		const dir = "dir with spaces"
		check(t, TerminalSpawn{Command: "mkdir", Args: []string{dir}}, "")
		info, err := os.Stat(filepath.Join(cwd, dir))
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			t.Fatalf("%q is not a directory", dir)
		}
	})
	t.Run("raw echo", func(t *testing.T) {
		check(t, TerminalSpawn{Command: "echo hello world"}, "hello world\r\n")
	})
	t.Run("raw quoted path", func(t *testing.T) {
		check(t, TerminalSpawn{Command: `"` + filepath.Join(bin, "tool.cmd") + `"`}, "[]")
	})
	t.Run("missing explicit cmd.exe", func(t *testing.T) {
		spawn := TerminalSpawn{
			Command: filepath.Join(cwd, "missing", "cmd.exe"),
			Args:    []string{"/c", "exit /b 0"},
			Cwd:     cwd,
			Env:     env,
		}
		if _, err := registry.Create(t.Context(), spawn); err == nil {
			t.Fatal("created terminal for missing cmd.exe")
		}
	})
	t.Run("explicit cmd.exe path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "custom shell", "cmd.exe")
		if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		spawn := TerminalSpawn{Command: path, Args: []string{"/c", "exit /b 0"}, Cwd: cwd}
		cmd, err := terminalCommand(&spawn, map[string]string{"PATH": bin, "SystemRoot": root})
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Path != path {
			t.Fatalf("cmd.Path = %q, want %q", cmd.Path, path)
		}
		if cmd.SysProcAttr == nil || cmd.SysProcAttr.CmdLine != `"`+path+`" /s /c "exit /b 0"` {
			t.Fatalf("explicit cmd.exe command line = %+v", cmd.SysProcAttr)
		}
	})
	t.Run("cmd.exe", func(t *testing.T) {
		// echo includes the space before the command separator.
		check(t, TerminalSpawn{Command: "cmd.exe", Args: []string{"/c", `echo "hello world" & echo second`}}, "\"hello world\" \r\nsecond\r\n")
	})
	t.Run("native", func(t *testing.T) {
		args := []string{`a"b`, "%SystemRoot%", "&", "line\nbreak", strings.Repeat("x", 9000)}
		fixture.Args = append(fixture.Args, args...)
		check(t, fixture, fmt.Sprintf("%q", args))
	})
}

func TestWindowsTerminalRelativePathUsesSpawnCwd(t *testing.T) {
	cwd := t.TempDir()
	bin := filepath.Join(cwd, "tools")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	const arg = `embedded"quote`
	fixture := terminalProgram(t, TerminalSpawn{}, "argv", arg)
	tool := filepath.Join(bin, "tool.exe")
	if err := copyReloadFile(fixture.Command, tool, 0700); err != nil {
		t.Fatal(err)
	}

	reports, _ := newRuntimeEventChannel(16)
	registry, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Shutdown(context.Background())
	for _, decoy := range []bool{false, true} {
		t.Run(fmt.Sprintf("workerDecoy=%t", decoy), func(t *testing.T) {
			t.Chdir(t.TempDir())
			if decoy {
				if err := os.Mkdir("tools", 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join("tools", "tool.cmd"), []byte("@exit /b 17\r\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			root := os.Getenv("SystemRoot")
			spawn := TerminalSpawn{
				Command:         "tool",
				Args:            fixture.Args,
				Cwd:             cwd,
				Env:             [][2]string{{"Path", "tools"}, {"SystemRoot", root}},
				OutputByteLimit: 4096,
			}
			cmd, err := terminalCommand(&spawn, map[string]string{"Path": "tools", "SystemRoot": root})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.EqualFold(cmd.Path, tool) || cmd.Args[0] != "tool" || !slices.Contains(cmd.Env, "Path=tools") {
				t.Fatalf("expected %q with argv[0]=tool and Path=tools, got path %q, args %q, env %q", tool, cmd.Path, cmd.Args, cmd.Env)
			}
			checkTerminalOutput(t, registry, spawn, fmt.Sprintf("%q", []string{arg}))
		})
	}
}

func TestWindowsTerminalRejectsEmptyCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"arg"}} {
		if cmd, err := terminalCommand(&TerminalSpawn{Args: args}, nil); err == nil || cmd != nil {
			t.Fatalf("empty command with args %q returned %v, %v", args, cmd, err)
		}
	}
}
