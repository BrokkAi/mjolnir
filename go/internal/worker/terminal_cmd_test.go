package worker

import (
	"os"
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
	for name, bare := range map[string]bool{
		"echo": true, "cmd.exe": true, "": false, `.\tools\setup`: false, `C:cmd.exe`: false, "bin/cmd": false,
	} {
		if windowsTerminalBare(name) != bare {
			t.Errorf("bare program %q: want %t", name, bare)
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
	t.Setenv("PATH", filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
	spawn := TerminalSpawn{Command: filepath.Base(exe), Args: []string{"arg"}, Cwd: t.TempDir()}
	for _, env := range []map[string]string{nil, {"PATH": ""}, {"PATH": t.TempDir()}, {"PATH": "."}} {
		cmd, err := terminalCommand(&spawn, env)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(cmd.Path) == spawn.Command {
			t.Errorf("environment %v selected worker-only executable %q", env, cmd.Path)
		}
	}
}
