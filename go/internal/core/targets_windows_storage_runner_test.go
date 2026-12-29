package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestWindowsStorageRunnerKeepsPathsPrivate(t *testing.T) {
	const path = `D:\private & 花`
	ssh := windowsHostTarget()
	probe := SSHWindowsStorageCommand(&ssh, []string{path})
	login := "UserProfile=C:\\Users\\花\r\nSystemRoot=C:\\Windows\r\nGIT=C:\\Program Files\\Git\\mingw64\\bin\\git.exe*C:\\Program Files\\Git\r\n"
	data, err := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune(login)))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	_, err = MeasureWindowsSSHStorage(&probe, func(command *CommandSpec) (CommandOutput, error) {
		calls++
		line := command.Args[len(command.Args)-1]
		if strings.Contains(line, path) || !command.SensitiveOutput || !command.IsWindowsCommand() {
			t.Fatalf("unsafe probe %q", line)
		}
		if calls == 1 {
			return CommandOutput{Stdout: data}, nil
		}
		input, ok := command.SensitiveStdin()
		if !ok || !bytes.Contains(input, []byte(path+"\x00")) || !strings.HasPrefix(line, `"C:\Program Files\Git\usr\bin\xargs.exe" "-0" "C:\Program Files\Git\usr\bin\stat.exe"`) {
			t.Fatalf("unexpected measurement %q, input %q", line, input)
		}
		return CommandOutput{Stderr: []byte(path)}, errors.New(path)
	})
	if calls != 2 || err == nil || strings.Contains(err.Error(), path) {
		t.Fatalf("calls=%d, err=%v", calls, err)
	}
}

func TestWindowsStorageRejectsBrokenLogin(t *testing.T) {
	for _, login := range []string{"USERPROFILE=C:\\Users\\dev\r\n", "USERPROFILE=C:\\Users\\dev\r\nSystemRoot=C:\\Windows", "USERPROFILE=C:\\Users\\dev\r\nSystemRoot=C:\\Windows\r\ninvalid\r\n"} {
		data, err := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune(login)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := windowsStorageLogin(data); err == nil {
			t.Fatalf("accepted %q", login)
		}
	}
}

func TestWindowsStorageSkipsUnusableGitEntries(t *testing.T) {
	ssh := windowsHostTarget()
	probe := SSHWindowsStorageCommand(&ssh, []string{`C:\work`})
	line := probe.Args[len(probe.Args)-1]
	for _, fragment := range []string{`where git.exe`, `if exist "%~fR\usr\bin\xargs.exe"`, `if exist "%~fR\usr\bin\stat.exe"`} {
		if !strings.Contains(line, fragment) {
			t.Errorf("login query lacks %q: %s", fragment, line)
		}
	}
	for _, layout := range []string{"cmd", "bin", `mingw64\bin`, `mingw32\bin`, `ucrt64\bin`, `clangarm64\bin`} {
		login := strings.Join([]string{
			`USERPROFILE=C:\Users\dev`, `SystemRoot=C:\Windows`,
			`GIT=C:\shims\git.exe*C:\`,
			`GIT=C:\chocolatey\bin\git.exe*C:\`,
			`GIT=C:\bad\cmd\other.exe*C:\bad`,
			`GIT=C:\Git\` + layout + `\git.exe*C:\Git`,
			`GIT=C:\later\cmd\git.exe*C:\later`, "",
		}, "\r\n")
		data, err := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune(login)))
		if err != nil {
			t.Fatal(err)
		}
		env, err := windowsStorageLogin(data)
		if err != nil || env["GITROOT"] != `C:\Git` {
			t.Errorf("layout %s: root %q, error %v", layout, env["GITROOT"], err)
		}
	}
}
