package worker

import (
	"os/exec"
	"strings"
	"testing"
)

func TestWindowsTerminalCommandLine(t *testing.T) {
	const script = `echo "hello world" & echo second`
	const shell = `cmd.exe /d /v:off /s /c "`
	batchArgs := []string{"install", "two words", "a&b", "%VAR%"}
	const batchTail = ` install "two words" "a&b" ""^%"VAR"^%"""`
	for _, tc := range []struct {
		program string
		args    []string
		path    string
		want    string
	}{
		{script, nil, "", shell + script + `"`},
		{"cmd.exe", []string{"/c", script}, "", `cmd.exe /s /c "echo "hello world" & echo second"`},
		{"cmd", []string{"/d", "/C", script}, "", `cmd.exe /d /s /c "echo "hello world" & echo second"`},
		{`C:\Windows\System32\CMD.EXE`, []string{"/S", "/c", "echo", "one", "two"}, "", `cmd.exe /S /c "echo one two"`},
		{"cmd.exe", []string{"/d invalid", "/c", script}, "cmd.exe", ""},
		{"cmd.exe", []string{"/c"}, "cmd.exe", ""},
		{"tool.CmD", batchArgs, "tool.CmD", shell + "tool.CmD" + batchTail},
		{"tool.BAT", batchArgs, "tool.BAT", shell + "tool.BAT" + batchTail},
		{"npm", batchArgs, `C:\Program Files\npm.cmd`, shell + `"C:\Program Files\npm.cmd"` + batchTail},
		{"echo", []string{"hello"}, "", shell + `echo hello"`},
		{`bin\missing`, []string{"hello"}, "", ""},
		{"native", []string{`a"b&%VAR%`, "line\nbreak", strings.Repeat("x", 9000)}, `bin\native.exe`, ""},
	} {
		direct := &exec.Cmd{Path: tc.path}
		if tc.path == "" {
			direct.Path, direct.Err = tc.program, exec.ErrNotFound
		}
		got, err := windowsTerminalLine(&TerminalSpawn{Command: tc.program, Args: tc.args}, direct)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v, want %q", tc.program, got, err, tc.want)
		}
	}
}

func TestWindowsTerminalRejectsUnsafeShellArguments(t *testing.T) {
	for _, arg := range []string{"a\rb", "a\nb", "a\x00b", `a" & echo second`} {
		spawn := TerminalSpawn{Command: "tool.cmd", Args: []string{arg}}
		if line, err := windowsTerminalLine(&spawn, &exec.Cmd{Path: spawn.Command}); err == nil || line != "" {
			t.Errorf("accepted %q as %q", arg, line)
		}
	}
}
