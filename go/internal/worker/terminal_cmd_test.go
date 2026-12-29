package worker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsTerminalCommandLine(t *testing.T) {
	const script = `echo "hello world" & echo second`
	const shell = `"C:\My Tools\cmd.exe"`
	for _, tc := range []struct {
		program string
		args    []string
		want    string
	}{
		{"cmd.exe", []string{"/c", script}, `cmd.exe /s /c "echo "hello world" & echo second"`},
		{"cmd", []string{"/d", "/C", script}, `cmd /d /s /c "echo "hello world" & echo second"`},
		{shell, []string{"/S", "/c", "echo", "one", "two"}, shell + ` /S /c "echo one two"`},
		{"cmd.exe", []string{"/d invalid", "/c", script}, ""},
		{"cmd.exe", []string{"/c"}, ""},
	} {
		got, err := explicitCmdLine(tc.program, tc.args)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v, want %q", tc.program, got, err, tc.want)
		}
	}
}

func TestWindowsTerminalResolvedPrograms(t *testing.T) {
	for _, path := range []string{`C:\tools with spaces\tool.CmD`, `C:\Program Files\npm.cmd`, `C:\tool.BAT`} {
		if !windowsTerminalBatch(path) {
			t.Errorf("did not recognize batch file %s", path)
		}
	}
	if windowsTerminalBatch(`C:\bin\tool.cmd.exe`) {
		t.Fatal("native executable classified as batch")
	}
	for _, tc := range []struct {
		command string
		err     error
		want    bool
	}{
		{"echo", exec.ErrNotFound, true},
		{"echo", exec.ErrDot, false},
		{"echo", os.ErrPermission, false},
		{`.\tools\setup`, exec.ErrNotFound, false},
		{`C:cmd.exe`, exec.ErrNotFound, false},
		{"bin/cmd", exec.ErrNotFound, false},
	} {
		err := &exec.Error{Name: tc.command, Err: tc.err}
		if got := windowsTerminalLookupMiss(tc.command, err); got != tc.want {
			t.Errorf("lookup miss for %v = %t, want %t", err, got, tc.want)
		}
	}
}

func TestWindowsTerminalShellWords(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"echo", "hello"}, "echo hello"},
		{[]string{"mkdir", "dir with spaces"}, `mkdir "dir with spaces"`},
		{[]string{`C:\Program Files\npm.cmd`, "install", "two words", "a&b", "%VAR%"},
			`"C:\Program Files\npm.cmd" install "two words" "a&b" ""^%"VAR"^%""`},
	} {
		if got, err := core.WindowsShellCommandLine(tc.args); err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v, want %q", tc.args, got, err, tc.want)
		}
	}
}

func TestWindowsTerminalRejectsUnsafeShellArguments(t *testing.T) {
	for _, arg := range []string{"a\rb", "a\nb", "a\x00b", `a" & echo second`} {
		if line, err := core.WindowsShellCommandLine([]string{"tool.cmd", arg}); err == nil || line != "" {
			t.Errorf("accepted %q as %q", arg, line)
		}
	}
}

func TestChildCommandKeepsSuppliedPathOnMiss(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("PATH", filepath.Dir(exe))
	for _, path := range []string{t.TempDir(), "."} {
		cmd := childCommand(filepath.Base(exe), nil, map[string]string{"PATH": path})
		if !errors.Is(cmd.Err, exec.ErrNotFound) {
			t.Errorf("PATH %q: got %q, %v, want lookup miss", path, cmd.Path, cmd.Err)
		}
	}
}
