// Port of the tests in mj-core/src/targets/windows_ssh.rs.

package core

import (
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func windowsHostTarget() SshTarget {
	return SshTarget{Destination: "dev@win.test", SSHArgs: []string{"-p", "2222"}, Os: SshHostOsWindows}
}

// The probes behind these expectations ran on OpenSSH_for_Windows 9.5p2 with
// cmd.exe as the default shell (see the module documentation).
func TestADirectWindowsCommandQuotesEveryArgumentAndRefusesWhatCmdWouldReinterpret(t *testing.T) {
	// No outer pair of quotes, every argument quoted, and `& | < > ^ ( )` stay
	// literal inside them.
	got, err := WindowsDirectCommandLine([]string{`C:\Program Files\Git\git.exe`, "a&b|c<d>e^f(g)", ""})
	if err != nil || got != `"C:\Program Files\Git\git.exe" "a&b|c<d>e^f(g)" ""` {
		t.Fatalf("got %q, %v", got, err)
	}
	// A backslash before a closing quote would escape it: double the run.
	got, err = WindowsDirectCommandLine([]string{`C:\a b\hel.exe`, `C:\foo bar\`, `x\\`})
	if err != nil || got != `"C:\a b\hel.exe" "C:\foo bar\\" "x\\\\"` {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, row := range []struct {
		rejected string
		argv     []string
	}{
		{"no program", []string{}},
		{"empty program", []string{""}},
		{"program ending in a backslash", []string{`C:\dir\`}},
		{"double quote", []string{"git", `say "hi"`}},
		{"carriage return", []string{"git", "a\rb"}},
		{"line feed", []string{"git", "a\nb"}},
		{"NUL", []string{"git", "a\x00b"}},
	} {
		if _, err := WindowsDirectCommandLine(row.argv); err == nil {
			t.Errorf("%s: want an error", row.rejected)
		}
	}
	// 8191 characters is cmd.exe's limit, counting the quotes.
	atLimit := strings.Repeat("x", WindowsCmdMaxChars-2)
	if line, err := WindowsDirectCommandLine([]string{atLimit}); err != nil || len(line) != WindowsCmdMaxChars {
		t.Fatalf("len %d, %v", len(line), err)
	}
	if _, err := WindowsDirectCommandLine([]string{atLimit + "x"}); err == nil {
		t.Fatal("a line over the limit was accepted")
	}
}

// windowsPercentArguments are arguments cmd.exe would change if their `%`
// were not kept from it. TestCmdKeepsAPercentInEveryArgument runs the same
// ones through the real cmd.exe.
var windowsPercentArguments = []string{
	`C:\work\100% complete`, `%TEMP%`, `C:\%TEMP%`, `%TEMP%\`, `%TEMP:~0,5%`, `%TEMP:a=b%`,
	`%`, `%%`, `%%TEMP%%`, `100%`, `%100`, `a\%b`, `x\%\`, `a&b%(c)^d|e<f>g!h`, `%TEMP%&%PATH%`, `日本語 %TEMP%`, "",
}

// windowsPercentVariables are set on the fake host, so an expansion shows.
var windowsPercentVariables = map[string]string{
	"USERPROFILE": `C:\Users\dev`, "SystemRoot": `C:\Windows`, "TEMP": "EXPANDED", "PATH": "EXPANDED",
}

// Hard-won: #2053: every command naming a path with `%` was refused.
func TestAPercentInAWindowsArgumentReachesTheProgramUnexpanded(t *testing.T) {
	line, err := WindowsDirectCommandLine([]string{"git", "-C", `C:\work\100% complete`, `C:\%TEMP%`})
	if want := `"git" "-C" "C:\work\100"^%" complete" "C:\\"^%"TEMP"^%""`; err != nil || line != want {
		t.Fatalf("got %q, %v; want %q", line, err, want)
	}
	ssh := windowsHostTarget()
	// Every argument by itself, then all of them on one line.
	rows := [][]string{append([]string{`C:\100% tools\%TEMP%\hel.exe`}, windowsPercentArguments...), {`C:\100% tools\hel.exe`}}
	for _, argument := range windowsPercentArguments {
		rows = append(rows, []string{"hel.exe", argument})
	}
	for _, args := range rows {
		for _, built := range []struct {
			command CommandSpec
			want    [][]string
		}{
			{SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, args), [][]string{args}},
			{SSHWindowsDirectCommandInHome(SshTrafficClassControl, &ssh, args), [][]string{{"cd", "/d", `C:\Users\dev`}, args}},
			{SSHWindowsDirectCommandInHomeReportingMissing(SshTrafficClassControl, &ssh, args), [][]string{{"cd", "/d", `C:\Users\dev`}, args}},
			{SSHWindowsSystemTarCommandInHome(SshTrafficClassBulk, &ssh, args), [][]string{{"cd", "/d", `C:\Users\dev`}, append([]string{`C:\Windows\System32\tar.exe`}, args...)}},
		} {
			if err := built.command.RefuseUnsupportedHost(SshHostOsWindows); err != nil {
				t.Fatal(err)
			}
			line := built.command.Args[len(built.command.Args)-1]
			marked, err := built.command.windowsLineWithStartMarker(line)
			if err != nil {
				t.Fatal(err)
			}
			for line, want := range map[string][][]string{
				line:   built.want,
				marked: append([][]string{{"echo", strings.TrimSpace(SSHStartMarker)}}, built.want...),
			} {
				if got, err := FakeWindowsCommandLine(line, windowsPercentVariables); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("%s\n got %q, %v\nwant %q", line, got, err, want)
				}
			}
		}
	}
}

// windowsRefusalExecutor is the executor entry points a refused command must
// not get past.
type windowsRefusalExecutor interface {
	Execute(*CommandSpec) (CommandOutput, error)
	ExecuteCleanup(*CommandSpec) (CommandOutput, error)
	ExecuteCleanupWithTimeout(*CommandSpec, time.Duration) (CommandOutput, error)
	ExecuteWithoutDeadline(*CommandSpec) (CommandOutput, error)
	ExecuteToFile(*CommandSpec, *os.File) (CommandOutput, error)
	ExecuteWithStdin(*CommandSpec, io.Reader) (CommandOutput, error)
	ExecuteWithStdinWithoutDeadline(*CommandSpec, io.Reader) (CommandOutput, error)
}

// readFlag records that the caller's stream was read.
type readFlag struct{ read bool }

func (r *readFlag) Read([]byte) (int, error) {
	r.read = true
	return 0, io.EOF
}

func assertWindowsRefused(t *testing.T, executor windowsRefusalExecutor, command *CommandSpec, purpose string) {
	t.Helper()
	expected := "not supported on Windows targets: " + purpose
	refused := func(err error, entry string) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: want an error", entry)
			return
		}
		root := err
		for errors.Unwrap(root) != nil {
			root = errors.Unwrap(root)
		}
		if root.Error() != expected {
			t.Errorf("%s: %q, want %q", entry, root.Error(), expected)
		}
	}
	_, err := executor.Execute(command)
	refused(err, "execute")
	_, err = executor.ExecuteCleanup(command)
	refused(err, "execute_cleanup")
	_, err = executor.ExecuteCleanupWithTimeout(command, 5*time.Second)
	refused(err, "execute_cleanup_with_timeout")
	_, err = executor.ExecuteWithoutDeadline(command)
	refused(err, "execute_without_deadline")
	file, openError := os.CreateTemp(t.TempDir(), "refused")
	if openError != nil {
		t.Fatal(openError)
	}
	defer file.Close()
	_, err = executor.ExecuteToFile(command, file)
	refused(err, "execute_to_file")
	// A refused command never reads the caller's stream.
	flag := &readFlag{}
	_, err = executor.ExecuteWithStdin(command, flag)
	refused(err, "execute_with_stdin")
	_, err = executor.ExecuteWithStdinWithoutDeadline(command, flag)
	refused(err, "execute_with_stdin_without_deadline")
	if flag.read {
		t.Error("a refused command read the caller's stream")
	}
}

func TestEveryGenericCommandForAWindowsHostIsRefusedByEveryExecutorBeforeItRuns(t *testing.T) {
	ssh := windowsHostTarget()
	locator := TargetsTargetLocator{
		Kind:      TargetsTargetLocatorSshBare,
		SSH:       &ssh,
		Workspace: `.local\share\hel\workspaces\session`,
	}
	// The purpose is read when the command runs, so a later `purpose` is the
	// one reported; the direct-argv form is the one that would otherwise
	// create a directory named `-p` on the host.
	mkdir := LocatorCommand(SshTrafficClassControl, &locator, []string{"mkdir", "-p", "workspace"}).WithPurpose("create workspace")
	generic := SSHCommand(SshTrafficClassBulk, &ssh, []string{"uname", "-sm"}).WithPurpose("detect platform")
	probeTarget := windowsHostTarget()
	probe := SSHConnectivityProbe(&probeTarget)
	if err := probe.RefuseUnsupportedHost(SshHostOsWindows); err != nil {
		t.Fatalf("the connectivity probe is a Windows command: %v", err)
	}
	for _, row := range []struct {
		command CommandSpec
		purpose string
	}{{mkdir, "create workspace"}, {generic, "detect platform"}} {
		command := row.command
		assertWindowsRefused(t, ProcessExecutor{}, &command, row.purpose)
		assertWindowsRefused(t, NewCancellableProcessExecutor(new(atomic.Bool)), &command, row.purpose)
		assertWindowsRefused(t, NewBoundedProcessExecutor(5*time.Second), &command, row.purpose)
	}
}

func TestAWindowsBuilderRefusesUnsafeInputWhenItRunsAndOnlyForAWindowsHost(t *testing.T) {
	ssh := windowsHostTarget()
	unsafeArgument := SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, []string{"git", `a"b`}).WithPurpose("clone")
	err := unsafeArgument.RefuseUnsupportedHost(SshHostOsWindows)
	if err == nil || !strings.Contains(err.Error(), "double quote") || !strings.HasSuffix(err.Error(), ": clone") {
		t.Fatalf("%v", err)
	}

	fine := SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, []string{"git", "--version"})
	if got := fine.Args[len(fine.Args)-1]; got != `"git" "--version"` {
		t.Fatalf("line = %q", got)
	}
	if err := fine.RefuseUnsupportedHost(SshHostOsWindows); err != nil {
		t.Fatal(err)
	}
	// A Windows command line never reaches a POSIX host's shell.
	if fine.RefuseUnsupportedHost(SshHostOsPosix) == nil {
		t.Fatal("a Windows command reached a POSIX host")
	}
}

func TestAMachineFileNamesAWindowsHostWithOs(t *testing.T) {
	config := configTestFromTOML(t, fmt.Sprintf("version = %d\n[machines.win]\nkind = \"ssh\"\nhost = \"win.test\"\nos = \"windows\"\n", ConfigVersion))
	machine, ok := config.Machines["win"].(MachineSsh)
	if !ok {
		t.Fatalf("machine = %#v", config.Machines["win"])
	}
	if machine.SSH.Os != SshHostOsWindows {
		t.Fatalf("os = %q", machine.SSH.Os)
	}
	configTestContains(t, configTestTOML(t, config), `os = "windows"`)
}

// Real PowerShell 5.1 ends a single-quoted string at any of these five
// characters, so a typographic quote in a path could otherwise run a command.
func TestApowershellLiteralDoublesEveryCharacterThatEndsASingleQuotedString(t *testing.T) {
	for _, row := range [][2]string{
		{"C:\\Users\\O\u2019Brien\\repo", "'C:\\Users\\O\u2019\u2019Brien\\repo'"},
		{"a'\u2018\u2019\u201A\u201Bb", "'a''\u2018\u2018\u2019\u2019\u201A\u201A\u201B\u201Bb'"},
		// The injection payload stays inside the string, with no lone quote.
		{"x\u2019; Write-Output INJECTED; \u2018y", "'x\u2019\u2019; Write-Output INJECTED; \u2018\u2018y'"},
		// Typographic double quotes need no escape inside single quotes.
		{"p \u201Cq\u201D \u201Er\u201F", "'p \u201Cq\u201D \u201Er\u201F'"},
	} {
		got, err := powershellLiteral(row[0])
		if err != nil || got != row[1] {
			t.Errorf("powershellLiteral(%q) = %q, %v; want %q", row[0], got, err, row[1])
		}
	}

}

// The start marker is what lets a stream's writer wait for the session before
// it reads the caller's input.
func TestAWindowsCommandPrintsTheStartMarkerFirstInTheWayItsShellCan(t *testing.T) {
	ssh := windowsHostTarget()
	name := strings.TrimRight(SSHStartMarker, "\n")
	// `cmd.exe`: `echo`, with no space before `&`, which it would print.
	direct := SSHWindowsDirectCommandInHome(SshTrafficClassControl, &ssh, []string{`C:\Windows\System32\tar.exe`, "-xf", "-"})
	line, err := direct.windowsLineWithStartMarker(direct.Args[len(direct.Args)-1])
	if err != nil {
		t.Fatal(err)
	}
	want := `echo ` + name + `& cd /d "%USERPROFILE%" && "C:\Windows\System32\tar.exe" "-xf" "-"`
	if line != want {
		t.Fatalf("line = %q", line)
	}
	// The line may use the whole of cmd.exe's allowance, marker included.
	room := WindowsCmdMaxChars - len("echo "+name+"& ")
	// A line of exactly `length` characters: a quoted `C:\ppp...` program.
	lineOf := func(length int) CommandSpec {
		program := `C:\` + strings.Repeat("p", length-5)
		return SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, []string{program})
	}
	fits := lineOf(room)
	if got := len(fits.Args[len(fits.Args)-1]); got != room {
		t.Fatalf("line is %d characters, want %d", got, room)
	}
	if _, err := fits.windowsLineWithStartMarker(fits.Args[len(fits.Args)-1]); err != nil {
		t.Fatal(err)
	}
	over := lineOf(room + 1)
	if got := len(over.Args[len(over.Args)-1]); got > WindowsCmdMaxChars {
		t.Fatalf("line is %d characters", got)
	}
	if _, err := over.windowsLineWithStartMarker(over.Args[len(over.Args)-1]); err == nil || !strings.Contains(err.Error(), "start marker") {
		t.Fatalf("%v", err)
	}

}

// `cmd.exe` starts the profile-relative command in the profile directory, and a
// bad argument is still refused.
func TestADirectCommandInTheProfileDirectoryChangesIntoItAndRefusesWhatItCannotQuote(t *testing.T) {
	args := []string{`C:\tools\hel.exe`, "worker", `.local\share\hel\root`}
	got, err := WindowsDirectCommandLineInHome(args)
	if err != nil || got != `cd /d "%USERPROFILE%" && "C:\tools\hel.exe" "worker" ".local\share\hel\root"` {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{`a"b`, "a\nb"} {
		if _, err := WindowsDirectCommandLineInHome([]string{"x.exe", bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestWindowsStoreDigestCommand(t *testing.T) {
	ssh := windowsHostTarget()
	const path = `worker & store\%TEMP%\hel.exe`
	cmd := SSHWindowsStoreDigestCommand(&ssh, path)
	if err := cmd.RefuseUnsupportedHost(SshHostOsWindows); err != nil {
		t.Fatal(err)
	}
	got, err := FakeWindowsCommandLine(cmd.Args[len(cmd.Args)-1], windowsPercentVariables)
	want := [][]string{{"cd", "/d", `C:\Users\dev`}, {`C:\Windows\System32\certutil.exe`, "-hashfile", path, "SHA256"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
	for _, invalid := range []string{"", `worker"file`, "entry\n", strings.Repeat("x", WindowsCmdMaxChars/2)} {
		cmd := SSHWindowsStoreDigestCommand(&ssh, invalid)
		if cmd.RefuseUnsupportedHost(SshHostOsWindows) == nil {
			t.Errorf("accepted invalid path of length %d", len(invalid))
		}
	}
}
