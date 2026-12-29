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
