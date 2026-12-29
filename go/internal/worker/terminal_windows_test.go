package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		if n, _ := fmt.Sscan(string(data), &leader, &child); n == 2 && !testProcessExists(leader) {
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
		t.Fatalf("expected leader exit 7 after the pipes closed, got %+v", status)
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
	// Keep an ambient echo.exe from hiding the built-in. System32 is also absent.
	t.Setenv("PATH", bin)
	root := os.Getenv("SystemRoot")
	check := func(t *testing.T, spawn TerminalSpawn, want string) {
		t.Helper()
		spawn.Cwd = cwd
		spawn.Env = [][2]string{
			{"SystemRoot", root},
			{"PATH", bin},
			{"FIXTURE_EXE", fixture.Command},
		}
		spawn.OutputByteLimit = 64 << 10
		id, err := registry.Create(t.Context(), spawn)
		if err != nil {
			t.Fatal(err)
		}
		exit, ok := registry.ExitReceiver(id)
		if !ok {
			t.Fatal("no exit receiver")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		status := WaitForExit(ctx, exit)
		output, ok := registry.Output(id)
		if !ok || status.ExitCode == nil || *status.ExitCode != 0 || output.Truncated || output.Output != want {
			t.Fatalf("exit %+v, truncated=%t, output = %q, want %q", status, output.Truncated, output.Output, want)
		}
	}
	for _, name := range []string{"tool.cmd", "tool"} {
		t.Run(name, func(t *testing.T) {
			args := []string{"first", "two words", "&", "%SystemRoot%", "last"}
			check(t, TerminalSpawn{Command: name, Args: args}, fmt.Sprintf("%q", args))
		})
	}
	t.Run("builtin", func(t *testing.T) {
		check(t, TerminalSpawn{Command: "echo", Args: []string{"hello", "world"}}, "hello world\r\n")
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
