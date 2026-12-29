//go:build unix || windows

package worker

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func terminalProgram(t *testing.T, unix TerminalSpawn, action ...string) TerminalSpawn {
	t.Helper()
	if runtime.GOOS != "windows" {
		return unix
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return TerminalSpawn{Command: exe, Args: append([]string{"-test.run=^TestTerminalFixture$", "--", "mj-terminal-fixture"}, action...)}
}

func terminalScript(t *testing.T, script string, action ...string) map[string]any {
	t.Helper()
	spawn := terminalProgram(t, TerminalSpawn{Command: "/bin/sh", Args: []string{"-c", script}}, action...)
	return map[string]any{"sessionId": "scripted", "command": spawn.Command, "args": spawn.Args}
}

// TestTerminalFixture runs as a Windows terminal child. Exit before the
// testing package appends PASS to the terminal's captured output.
func TestTerminalFixture(t *testing.T) {
	if flag.Arg(0) != "mj-terminal-fixture" {
		return
	}
	switch flag.Arg(1) {
	case "argv":
		fmt.Printf("%q", flag.Args()[2:])
	case "path":
		fmt.Print("path=", os.Getenv("PATH"))
	case "env":
		for _, key := range []string{"HOME", "CARGO_MANIFEST_DIR"} {
			value, ok := os.LookupEnv(key)
			if !ok {
				value = "unset"
			}
			fmt.Print(value, "|")
		}
		fmt.Print(os.Getenv("SESSION_SETTING"))
	case "touch":
		if err := os.WriteFile(flag.Arg(2), nil, 0600); err != nil {
			t.Fatal(err)
		}
	case "tail":
		fmt.Print(strings.Repeat("0123456789abcdef", 32768), "TAIL-MARKER")
	case "tree", "orphan":
		// Only the orphan keeps the pipes open after its parent exits.
		child := exec.Command(os.Args[0], os.Args[1], "--", "mj-terminal-fixture", "sleep")
		if flag.Arg(1) == "orphan" {
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
			fmt.Print(strings.Repeat("a", 128<<10))
			fmt.Fprint(os.Stderr, strings.Repeat("b", 128<<10))
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(flag.Arg(2), fmt.Appendf(nil, "%d %d", os.Getpid(), child.Process.Pid), 0600); err != nil {
			t.Fatal(err)
		}
		if flag.Arg(1) == "orphan" {
			os.Exit(7)
		}
		if err := child.Wait(); err != nil {
			t.Fatal(err)
		}
	case "running":
		fmt.Print("running")
		fallthrough
	case "sleep":
		time.Sleep(5 * time.Minute)
	case "exit":
	default:
		t.Fatalf("unknown terminal action %q", flag.Arg(1))
	}
	os.Exit(0)
}

func assertTerminalKilled(t *testing.T, status any) {
	t.Helper()
	field, absent, want := "signal", "exitCode", any("SIGKILL")
	if runtime.GOOS == "windows" {
		field, absent, want = "exitCode", "signal", float64(1)
	}
	if acpTestsGet(status, field) != want || acpTestsHas(status, absent) {
		t.Fatalf("killed terminal status %v", status)
	}
}
