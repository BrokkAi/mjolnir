// Port of the tests in mj-core/src/targets/windows_ssh.rs.

package core

import (
	"errors"
	"fmt"
	"io"
	"os"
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
		{"percent expansion", []string{"git", "%TEMP%"}},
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

func TestAPowershellCommandIsEncodedBoundedAndStopsOnAFailedNativeProgram(t *testing.T) {
	line, err := PowershellEncodedCommand("Write-Output 'é'")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand ") {
		t.Fatal(line)
	}
	script, err := DecodePowershellCommand(line)
	if err != nil {
		t.Fatal(err)
	}
	if want := "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; Write-Output 'é'"; script != want {
		t.Fatalf("script = %q", script)
	}
	if _, err := PowershellEncodedCommand(strings.Repeat("x", 4000)); err == nil {
		t.Fatal("a script over the limit was accepted")
	}

	// Started with `ProcessStartInfo`, every argument quoted as the runtime
	// reads it (`'` doubled in the PowerShell literal), the exit status kept.
	call, err := PowershellNativeCall("git", []string{"-C", `C:\it's here\`, "", `a"b`})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(call, "$__psi.FileName = 'git'") {
		t.Fatal(call)
	}
	if !strings.Contains(call, `$__psi.Arguments = '"-C" "C:\it''s here\\" "" "a\"b"'`) {
		t.Fatal(call)
	}
	if !strings.Contains(call, "$__psi.UseShellExecute = $false") {
		t.Fatal(call)
	}
	if strings.Contains(call, "RedirectStandardOutput") || strings.Contains(call, "& '") {
		t.Fatal(call)
	}
	if !strings.HasSuffix(call, "if ($__ec -ne 0) { exit $__ec }") {
		t.Fatal(call)
	}
	// An empty argument, `"`, a trailing `\`, `%` and `C:\` all arrive as written.
	quoted := WindowsProcessArguments([]string{"", "a\"b", "x\\", "C:\\", "%TEMP%", "a\\\"b", "d\\\\"})
	if want := "\"\" \"a\\\"b\" \"x\\\\\" \"C:\\\\\" \"%TEMP%\" \"a\\\\\\\"b\" \"d\\\\\\\\\""; quoted != want {
		t.Fatalf("quoted = %q", quoted)
	}
	// Only a program that cannot be named, or a line break, is refused.
	for _, row := range []struct{ rejected, program, argument string }{
		{"empty program", "", "x"},
		{"trailing backslash on the program", `C:\tools\`, "x"},
		{"carriage return", "git", "a\rb"},
		{"line feed", "git", "a\nb"},
		{"NUL", "git", "a\x00b"},
	} {
		if _, err := PowershellNativeCall(row.program, []string{row.argument}); err == nil {
			t.Errorf("%s: want an error", row.rejected)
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
	unsafeArgument := SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, []string{"git", "%TEMP%"}).WithPurpose("clone")
	err := unsafeArgument.RefuseUnsupportedHost(SshHostOsWindows)
	if err == nil || !strings.Contains(err.Error(), "percent sign") || !strings.HasSuffix(err.Error(), ": clone") {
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
func TestAPowershellLiteralDoublesEveryCharacterThatEndsASingleQuotedString(t *testing.T) {
	for _, row := range [][2]string{
		{"C:\\Users\\O\u2019Brien\\repo", "'C:\\Users\\O\u2019\u2019Brien\\repo'"},
		{"a'\u2018\u2019\u201A\u201Bb", "'a''\u2018\u2018\u2019\u2019\u201A\u201A\u201B\u201Bb'"},
		// The injection payload stays inside the string, with no lone quote.
		{"x\u2019; Write-Output INJECTED; \u2018y", "'x\u2019\u2019; Write-Output INJECTED; \u2018\u2018y'"},
		// Typographic double quotes need no escape inside single quotes.
		{"p \u201Cq\u201D \u201Er\u201F", "'p \u201Cq\u201D \u201Er\u201F'"},
	} {
		got, err := PowershellLiteral(row[0])
		if err != nil || got != row[1] {
			t.Errorf("PowershellLiteral(%q) = %q, %v; want %q", row[0], got, err, row[1])
		}
	}
	call, err := PowershellNativeCall("C:\\p.exe", []string{"O\u2019Brien"})
	if err != nil || !strings.Contains(call, "\"O\u2019\u2019Brien\"") {
		t.Fatalf("%q, %v", call, err)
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

	// PowerShell: the script writes the marker to stdout itself, as ASCII.
	script := SSHWindowsPowershellCommand(SshTrafficClassControl, &ssh, "[Console]::Out.Write('x')", nil)
	line, err = script.windowsLineWithStartMarker(script.Args[len(script.Args)-1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "powershell.exe ") {
		t.Fatal(line)
	}
	decoded, err := DecodePowershellCommand(line)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decoded, "GetBytes('"+name+"' + [char]10)") || !strings.Contains(decoded, "OpenStandardOutput()") ||
		!strings.HasSuffix(decoded, "[Console]::Out.Write('x')") {
		t.Fatal(decoded)
	}
	// A script that fits only without the marker is refused, not truncated.
	big := SSHWindowsPowershellCommand(SshTrafficClassControl, &ssh, strings.Repeat("x", 3000), nil)
	if got := len(big.Args[len(big.Args)-1]); got > WindowsCmdMaxChars {
		t.Fatalf("line is %d characters", got)
	}
	if _, err := big.windowsLineWithStartMarker(big.Args[len(big.Args)-1]); err == nil {
		t.Fatal("a script over the limit with the marker was accepted")
	}
}

// `cmd.exe` starts the profile-relative command in the profile directory, and a
// bad argument is still refused.
func TestADirectCommandInTheProfileDirectoryChangesIntoItAndRefusesWhatCmdWouldExpand(t *testing.T) {
	args := []string{`C:\tools\hel.exe`, "worker", `.local\share\hel\root`}
	got, err := WindowsDirectCommandLineInHome(args)
	if err != nil || got != `cd /d "%USERPROFILE%" && "C:\tools\hel.exe" "worker" ".local\share\hel\root"` {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{"%TEMP%", `a"b`, "a\nb"} {
		if _, err := WindowsDirectCommandLineInHome([]string{"x.exe", bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
