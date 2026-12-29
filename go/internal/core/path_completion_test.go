// Port of the tests in mj-core/src/path_completion.rs.

package core

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"unicode/utf16"
)

// macOS filesystems reject invalid UTF-8 names before completion can read them.
func TestNonUTF8EntriesAreSkipped(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux filesystems accept invalid UTF-8 names")
	}
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "da\xff"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	prefix := directory + "/da"
	if got := LocalCompletions(prefix, CompletionKindAny); !slices.Equal(got, []string{directory + "/data/"}) {
		t.Fatalf("completions = %q", got)
	}
}

func TestLooksLikePathAcceptsSlashTildeDotAndWindowsDrives(t *testing.T) {
	for _, path := range []string{"/srv", "~/cache", "./here", "../there", "C:/users", `d:\x`} {
		if !LooksLikePath(path) {
			t.Errorf("%q is not a path", path)
		}
	}
	for _, other := range []string{
		"owner/repo",
		"https://example.invalid/repo.git",
		"git@example.invalid:owner/repo.git",
		"",
	} {
		if LooksLikePath(other) {
			t.Errorf("%q is a path", other)
		}
	}
}

// cmdUnicodeListing is what `cmd /u` writes for lines, each ending in CRLF,
// after output the outer shell's AutoRun printed in its own code page. The
// AutoRun text has an odd length, so the listing starts at an odd offset.
func cmdUnicodeListing(lines ...[]uint16) []byte {
	stdout := []byte("AutoRun says hi\r\n")
	for _, line := range lines {
		for _, unit := range append(line, '\r', '\n') {
			stdout = binary.LittleEndian.AppendUint16(stdout, unit)
		}
	}
	return stdout
}

func cmdLine(text string) []uint16 { return utf16.Encode([]rune(text)) }

// A Windows host lists a directory with one cmd.exe line. The path reaches it
// only inside double quotes, with each `%` outside them, and never ends in a
// `\`; the listing comes back as UTF-16. Candidates keep the directory as
// typed and end a directory with the separator typed last.
func TestWindowsSSHCompletionListsOneDirectoryInOneCmdLine(t *testing.T) {
	const prefix = `cd /d "%USERPROFILE%" && cd /d `
	const directories = ` && "%SystemRoot%\System32\cmd.exe" /d /u /c "set DIRCMD=& echo mj:directories& dir /b /a:d"`
	const withFiles = ` && "%SystemRoot%\System32\cmd.exe" /d /u /c "set DIRCMD=& echo mj:directories& dir /b /a:d & echo mj:files& dir /b /a:-d"`
	for _, test := range []struct {
		name, typed string
		kind        CompletionKind
		line        string
		stdout      []byte
		want        []string
	}{
		{
			name:  "drive path, directories, names matched without case",
			typed: `C:\Users\Jörg\pro`,
			kind:  CompletionKindDirectories,
			line:  prefix + `"C:\Users\Jörg\."` + directories,
			stdout: cmdUnicodeListing(cmdLine("mj:directories"), cmdLine("projects"), cmdLine("PROTO"), cmdLine("AppData"),
				// An unpaired surrogate is not text; U+FFFD itself is a character.
				append(cmdLine("pro"), 0xD800), cmdLine("pro\uFFFDx")),
			want: []string{`C:\Users\Jörg\PROTO\`, `C:\Users\Jörg\projects\`, "C:\\Users\\Jörg\\pro\uFFFDx\\"},
		},
		{
			name:  "drive root with forward slashes, any kind",
			typed: `C:/`,
			kind:  CompletionKindAny,
			line:  prefix + `"C:\."` + withFiles,
			stdout: cmdUnicodeListing(cmdLine("mj:directories"), cmdLine("Program Files"), cmdLine("Users"),
				cmdLine("mj:files"), cmdLine("pagefile.sys"), cmdLine("report\uFFFD.txt"), append(cmdLine("bad"), 0xDC00)),
			want: []string{"C:/Program Files/", "C:/Users/", "C:/pagefile.sys", "C:/report\uFFFD.txt"},
		},
		{
			name:  "cmd metacharacters and Unicode",
			typed: `D:\100%\a&b (x)^!y!\`,
			kind:  CompletionKindAny,
			line:  prefix + `"D:\100"^%"\a&b (x)^!y!\."` + withFiles,
			stdout: cmdUnicodeListing(cmdLine("mj:directories"), cmdLine("資料"), cmdLine("x y"),
				cmdLine("mj:files"), cmdLine("100%.txt"), cmdLine("a&b.txt")),
			want: []string{`D:\100%\a&b (x)^!y!\100%.txt`, `D:\100%\a&b (x)^!y!\a&b.txt`, `D:\100%\a&b (x)^!y!\x y\`, `D:\100%\a&b (x)^!y!\資料\`},
		},
		{
			name:   "relative to the profile directory",
			typed:  `Doc`,
			kind:   CompletionKindDirectories,
			line:   prefix + `"."` + directories,
			stdout: cmdUnicodeListing(cmdLine("mj:directories"), cmdLine("Documents"), cmdLine("Downloads")),
			want:   []string{`Documents\`},
		},
		{
			name:  "a directory cmd could not enter",
			typed: `C:\missing\`,
			kind:  CompletionKindAny,
			line:  prefix + `"C:\missing\."` + withFiles,
			want:  []string{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lines []string
			executor := &sshExecuteOnly{execute: func(command *CommandSpec) (CommandOutput, error) {
				if err := command.RefuseUnsupportedHost(SshHostOsWindows); err != nil {
					return CommandOutput{}, err
				}
				lines = append(lines, command.Args[len(command.Args)-1])
				return CommandOutput{Status: 1, Stdout: test.stdout}, nil
			}}
			ssh := SshTarget{Destination: "win.test", Os: SshHostOsWindows}
			got, err := SSHCompletions(&ssh, test.typed, test.kind, executor)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(lines, []string{test.line}) {
				t.Fatalf("lines = %q, want %q", lines, test.line)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("completions = %q, want %q", got, test.want)
			}
		})
	}
}

// No Windows directory has a `"`, a line break or a NUL in its name, and cmd.exe
// could not take one inside quotes: such text completes to nothing, and no
// command is sent.
func TestWindowsSSHCompletionSendsNoCommandForAnUnquotablePath(t *testing.T) {
	executor := &sshExecuteOnly{execute: func(command *CommandSpec) (CommandOutput, error) {
		t.Fatalf("ran %q", command.Args)
		return CommandOutput{}, nil
	}}
	ssh := SshTarget{Destination: "win.test", Os: SshHostOsWindows}
	for _, typed := range []string{`C:\a"b\`, "C:\\a\r\nb\\", "C:\\a\x00\\"} {
		got, err := SSHCompletions(&ssh, typed, CompletionKindAny, executor)
		if err != nil || len(got) != 0 {
			t.Fatalf("%q: completions = %q, %v", typed, got, err)
		}
	}
}

// A Windows host matches names as it compares them, so the text they share
// extends what was typed in another case or with the other separator; the
// names themselves must share it in one case, as a directory there may tell
// them apart by case. A POSIX host's names differ in case.
func TestCommonInsertForSSHExtendsWindowsTextAsTheHostComparesNames(t *testing.T) {
	for _, test := range []struct {
		os         SshHostOs
		typed      string
		candidates []string
		want       string
	}{
		{SshHostOsWindows, `C:\p`, []string{`C:\Projects\`, `C:\Proposals\`}, `C:\Pro`},
		{SshHostOsWindows, `c:\p`, []string{`C:\Projects\`, `C:\Proposals\`}, `C:\Pro`},
		{SshHostOsWindows, `C:\p`, []string{`C:\PROFILES\`, `C:\projects\`}, ""},
		{SshHostOsWindows, `c:/work/f`, []string{`c:/work/FooBar/`, `c:/work/fooBaz/`}, ""},
		{SshHostOsWindows, `C:\work\f`, []string{`C:\work\FooBar\`}, `C:\work\FooBar\`},
		{SshHostOsWindows, `~\p`, []string{"~/Projects/", "~/Proposals/"}, "~/Pro"},
		{SshHostOsWindows, `C:\x`, []string{`C:\Projects\`, `C:\Proposals\`}, ""},
		{SshHostOsPosix, "/srv/p", []string{"/srv/Projects/", "/srv/Proposals/"}, ""},
	} {
		got := CommonInsertForSSH(test.os, test.typed, test.candidates)
		if test.want == "" && got != nil || test.want != "" && (got == nil || *got != test.want) {
			t.Errorf("%s %q %q: insert = %v, want %q", test.os, test.typed, test.candidates, got, test.want)
		}
	}
}
