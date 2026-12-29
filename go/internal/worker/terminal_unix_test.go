// Port of the `cfg(unix)` tests of mj-worker/src/terminal.rs.

//go:build unix || windows

package worker

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestTerminalEnvironmentIsCompleteNotAnAmbientOverlay(t *testing.T) {
	reports, _ := newRuntimeEventChannel(16)
	registry, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARGO_MANIFEST_DIR", "ambient")
	spawn := terminalProgram(t, TerminalSpawn{
		Command: `printf '%s|%s|%s' "${HOME-unset}" "${CARGO_MANIFEST_DIR-unset}" "$SESSION_SETTING"`,
	}, "env")
	spawn.Env = [][2]string{{"SESSION_SETTING", "explicit"}}
	spawn.Cwd = cwd
	spawn.OutputByteLimit = 4096
	id, err := registry.Create(t.Context(), spawn)
	if err != nil {
		t.Fatal(err)
	}
	exit, ok := registry.ExitReceiver(id)
	if !ok {
		t.Fatal("no exit receiver")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	WaitForExit(ctx, exit)
	if ctx.Err() != nil {
		t.Fatal("the terminal did not exit")
	}
	snapshot, ok := registry.Output(id)
	if !ok || snapshot.Output != "unset|unset|explicit" {
		t.Fatalf("output = %q", snapshot.Output)
	}
	registry.Shutdown(context.Background())
}

// A harness restart or worker replacement opens a new ACP connection with a
// new registry, while the session transcript keeps every earlier terminal
// id. Kimi Code's ACP adapter starts every `Bash` call in a client terminal,
// so a reused id attaches the new command's output to a tool call from
// before the restart.
// Hard-won: 69fc70a7: terminal IDs were reused across Kimi connection restarts.
func TestANewConnectionNeverReusesAnEarlierConnectionsTerminalID(t *testing.T) {
	reports, _ := newRuntimeEventChannel(16)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	spawn := func() TerminalSpawn {
		command := "true"
		if runtime.GOOS == "windows" {
			command = "exit /b 0"
		}
		return TerminalSpawn{Command: command, Cwd: cwd, OutputByteLimit: 1024}
	}
	beforeRestart, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	afterRestart, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	create := func(registry *TerminalRegistry) string {
		id, err := registry.Create(t.Context(), spawn())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := create(beforeRestart)
	second := create(beforeRestart)
	restarted := create(afterRestart)

	if first == second || first == restarted || second == restarted {
		t.Fatalf("ids repeat: %s %s %s", first, second, restarted)
	}
	beforeRestart.Shutdown(context.Background())
	afterRestart.Shutdown(context.Background())
}

func TestTerminalRawCommandReportsShellExitCode(t *testing.T) {
	runner := startScriptedRuntime(t)
	defer runner.stop(t)
	command := "exit 23"
	if runtime.GOOS == "windows" {
		command = "exit /b 23"
	}
	id := createTerminal(t, &runner.agent, map[string]any{"sessionId": "scripted", "command": command, "args": []string{}})
	exited := runner.agent.call(t, "terminal/wait_for_exit", terminalParams(id))
	if acpTestsGet(exited, "result", "exitCode") != float64(23) || acpTestsHas(exited, "result", "signal") {
		t.Fatalf("exit %v", exited)
	}
}

func checkTerminalOutput(t *testing.T, registry *TerminalRegistry, spawn TerminalSpawn, want string) {
	t.Helper()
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

func TestTerminalStartsWithIsolatedPath(t *testing.T) {
	reports, _ := newRuntimeEventChannel(16)
	registry, err := NewTerminalRegistry(reports)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Shutdown(context.Background())
	for _, path := range []string{t.TempDir(), ""} {
		spawn := terminalProgram(t, TerminalSpawn{Command: `printf 'path=%s' "$PATH"`}, "path")
		spawn.Env = [][2]string{{"PATH", path}}
		spawn.Cwd = t.TempDir()
		spawn.OutputByteLimit = 4096
		checkTerminalOutput(t, registry, spawn, "path="+path)
	}
}
