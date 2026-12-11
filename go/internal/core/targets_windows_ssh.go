// Port of mj-core/src/targets/windows_ssh.rs.
//
// Commands for a Windows SSH host.
//
// OpenSSH for Windows hands the remote command line to `cmd.exe /c`, so a
// POSIX command never works there. Every generic builder in targets_ssh.go
// therefore refuses a Windows target when the command runs (see
// CommandSpec.RefuseUnsupportedHost); only the builders here produce a
// command a Windows host accepts, and each validates its input first.
//
// The quoting rules below were measured against OpenSSH_for_Windows 9.5p2
// with `cmd.exe` as the default shell:
//
//   - A quoted program followed by quoted arguments runs as written; wrapping
//     the whole line in a second pair of quotes fails.
//   - A backslash directly before a closing quote escapes it, so trailing
//     backslashes are doubled.
//   - `%NAME%` expands inside double quotes, and `"` cannot be escaped, so
//     both are rejected.
//   - PowerShell 5.1 drops an empty-string argument to a native program,
//     strips an embedded `"`, turns a trailing `\` into a quote, and passes
//     the program's output through the console code page. A native program is
//     therefore started with `ProcessStartInfo` instead (see
//     PowershellNativeCall): it is given the command line quoted as the
//     Windows runtime reads it, and keeps the raw stdout pipe.

package core

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// WindowsCmdMaxChars is the longest command line `cmd.exe` accepts.
const WindowsCmdMaxChars = 8191

// WindowsCommandKind is what a command says about the host it is addressed
// to.
type WindowsCommandKind int

const (
	// WindowsCommandGeneric: built by a POSIX builder.
	WindowsCommandGeneric WindowsCommandKind = iota
	// WindowsCommandDirect: a `cmd.exe` line that runs one program, built
	// from validated input.
	WindowsCommandDirect
	// WindowsCommandPowerShell: a PowerShell script, built from validated
	// input. Text holds the script as given, so the start marker can be
	// added before it is encoded.
	WindowsCommandPowerShell
	// WindowsCommandRefused: a Windows builder rejected its input; Text is
	// the reason, reported when the command would run.
	WindowsCommandRefused
)

// WindowsCommand is executor-local: a command rebuilt from a serialized plan
// is Generic, which a Windows host refuses, so a stale POSIX command can never
// reach `cmd.exe`.
type WindowsCommand struct {
	Kind WindowsCommandKind
	Text string
}

// RefuseUnsupportedHost fails a command that must not reach os.
//
// Every spawn goes through CommandSpec.OpenSSHSession, which calls this
// first, so the check runs for every executor and every entry point (plain,
// to-file, cleanup, no-deadline, streamed stdin), before anything is
// spawned, retried, or read from a caller's stream. The message names the
// command's final purpose.
func (c *CommandSpec) RefuseUnsupportedHost(os SshHostOs) error {
	switch c.windows.Kind {
	case WindowsCommandRefused:
		return fmt.Errorf("%s: %s", c.windows.Text, c.Purpose)
	case WindowsCommandGeneric:
		if os == SshHostOsWindows {
			return fmt.Errorf("not supported on Windows targets: %s", c.Purpose)
		}
	case WindowsCommandDirect, WindowsCommandPowerShell:
		if os == SshHostOsPosix {
			return fmt.Errorf("Windows command addressed to a POSIX host: %s", c.Purpose)
		}
	}
	return nil
}

// IsWindowsCommand reports whether this command was built for a Windows
// host.
func (c *CommandSpec) IsWindowsCommand() bool {
	return c.windows.Kind == WindowsCommandDirect || c.windows.Kind == WindowsCommandPowerShell
}

// windowsLineWithStartMarker is the remote line of a Windows command with the
// start marker printed first, so a stream's writer can wait for the session to
// start (see SSHStartMarker) exactly as for a POSIX one. `cmd.exe` prints it
// with `echo` (its line ends in `\r\n`); PowerShell writes it to stdout
// itself, as ASCII with a bare `\n`.
func (c *CommandSpec) windowsLineWithStartMarker(line string) (string, error) {
	name := strings.TrimRightFunc(SSHStartMarker, unicode.IsSpace)
	switch c.windows.Kind {
	case WindowsCommandDirect:
		// No space before `&`: `echo` would print it.
		wrapped := fmt.Sprintf("echo %s& %s", name, line)
		if count := utf8.RuneCountInString(wrapped); count > WindowsCmdMaxChars {
			return "", fmt.Errorf("Windows command line is %d characters with the start marker, over cmd.exe's limit of %d",
				count, WindowsCmdMaxChars)
		}
		return wrapped, nil
	case WindowsCommandPowerShell:
		return PowershellEncodedCommand(fmt.Sprintf(
			"$__o = [Console]::OpenStandardOutput(); "+
				"$__b = [Text.Encoding]::ASCII.GetBytes('%s' + [char]10); "+
				"$__o.Write($__b, 0, $__b.Length); $__o.Flush(); %s", name, c.windows.Text))
	case WindowsCommandGeneric, WindowsCommandRefused:
		return "", fmt.Errorf("not a Windows command line: %s", c.Purpose)
	}
	panic("unclassified Windows command kind")
}

func (c CommandSpec) withWindowsState(state WindowsCommand) CommandSpec {
	c.windows = state
	return c
}

func rejectControlCharacters(what, value string) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("%s contains a line break or NUL character", what)
	}
	return nil
}

// WindowsDirectCommandLine is one `cmd.exe` command line that runs `args[0]`
// with the remaining arguments, every one in double quotes.
//
// It rejects an empty argument list, `"`, `%`, a line break or NUL, a
// trailing `\` on the program, and a line longer than WindowsCmdMaxChars.
func WindowsDirectCommandLine(args []string) (string, error) {
	if len(args) == 0 || args[0] == "" {
		return "", errors.New("a Windows command needs a program")
	}
	program := args[0]
	if strings.HasSuffix(program, `\`) {
		return "", fmt.Errorf("Windows program path %s ends with a backslash", debugString(program))
	}
	var line strings.Builder
	for index, arg := range args {
		if err := rejectControlCharacters("a Windows command argument", arg); err != nil {
			return "", err
		}
		if strings.Contains(arg, `"`) {
			return "", fmt.Errorf("Windows command argument %s contains a double quote", debugString(arg))
		}
		if strings.Contains(arg, "%") {
			return "", fmt.Errorf("Windows command argument %s contains a percent sign, which cmd.exe expands", debugString(arg))
		}
		if index > 0 {
			line.WriteByte(' ')
		}
		line.WriteByte('"')
		line.WriteString(arg)
		// A backslash run before the closing quote would escape it.
		trailing := len(arg) - len(strings.TrimRight(arg, `\`))
		line.WriteString(strings.Repeat(`\`, trailing))
		line.WriteByte('"')
	}
	if count := utf8.RuneCountInString(line.String()); count > WindowsCmdMaxChars {
		return "", fmt.Errorf("Windows command line is %d characters, over cmd.exe's limit of %d", count, WindowsCmdMaxChars)
	}
	return line.String(), nil
}

// PowershellEncodedCommand is the `cmd.exe` command line that runs script in
// PowerShell 5.1 without a profile, prompt, or progress output, and stops at
// the first error.
//
// The script travels as base64 of its UTF-16LE text, so it needs no quoting.
// It fails when the line would exceed WindowsCmdMaxChars.
func PowershellEncodedCommand(script string) (string, error) {
	full := "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; " + script
	line := "powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand " +
		powershellEncoded(full)
	if len(line) > WindowsCmdMaxChars {
		return "", fmt.Errorf("PowerShell command line is %d characters, over cmd.exe's limit of %d; shorten the script",
			len(line), WindowsCmdMaxChars)
	}
	return line, nil
}

// powershellEncoded is script as PowerShell's `-EncodedCommand` takes it:
// base64 of its UTF-16LE text.
func powershellEncoded(script string) string {
	units := utf16.Encode([]rune(script))
	utf16le := make([]byte, 0, len(units)*2)
	for _, unit := range units {
		utf16le = append(utf16le, byte(unit), byte(unit>>8))
	}
	return base64.StdEncoding.EncodeToString(utf16le)
}

// WindowsTerminalShell is the words that start an interactive PowerShell in
// cwd, for a pseudo-terminal: what a Windows worker runs as the session
// terminal, where a POSIX worker runs a login shell. cwd may be relative to
// the profile directory, as the paths of an SSH bare session are. A
// directory that cannot be entered leaves the shell in the profile directory
// with PowerShell's own error on the screen.
func WindowsTerminalShell(cwd string) ([]string, error) {
	directory, err := PowershellLiteral(cwd)
	if err != nil {
		return nil, err
	}
	script := "Set-Location -LiteralPath $HOME; Set-Location -LiteralPath " + directory
	return []string{"powershell.exe", "-NoLogo", "-NoExit", "-EncodedCommand", powershellEncoded(script)}, nil
}

// DecodePowershellCommand is the script a PowershellEncodedCommand line
// carries, including the preferences it prepends. For tests that inspect what
// a command would run.
func DecodePowershellCommand(line string) (string, error) {
	encoded := line[strings.LastIndexByte(line, ' ')+1:]
	if !strings.HasPrefix(line, "powershell.exe ") {
		return "", errors.New("not a PowerShell command line")
	}
	bytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	units := make([]uint16, 0, (len(bytes)+1)/2)
	for index := 0; index < len(bytes); index += 2 {
		unit := uint16(bytes[index])
		if index+1 < len(bytes) {
			unit |= uint16(bytes[index+1]) << 8
		}
		units = append(units, unit)
	}
	for index := 0; index < len(units); index++ {
		switch {
		case units[index] >= 0xD800 && units[index] < 0xDC00:
			if index+1 >= len(units) || units[index+1] < 0xDC00 || units[index+1] >= 0xE000 {
				return "", errors.New("invalid utf-16: lone surrogate found")
			}
			index++
		case units[index] >= 0xDC00 && units[index] < 0xE000:
			return "", errors.New("invalid utf-16: lone surrogate found")
		}
	}
	return string(utf16.Decode(units)), nil
}

// PowershellLiteral is value as a PowerShell single-quoted string literal.
//
// PowerShell's lexer ends a single-quoted string at any of five characters:
// the ASCII apostrophe and the typographic ones below. Doubling each keeps it
// in the string (checked on PowerShell 5.1); typographic double quotes need no
// escape inside single quotes.
func PowershellLiteral(value string) (string, error) {
	if strings.ContainsRune(value, 0) {
		return "", errors.New("a PowerShell string cannot contain NUL")
	}
	var literal strings.Builder
	literal.Grow(len(value) + 2)
	literal.WriteByte('\'')
	for _, character := range value {
		literal.WriteRune(character)
		switch character {
		case '\'', '\u2018', '\u2019', '\u201A', '\u201B':
			literal.WriteRune(character)
		}
	}
	literal.WriteByte('\'')
	return literal.String(), nil
}

// WindowsProcessArguments is args as one Windows command line tail: each
// argument in double quotes, with the backslashes before a `"` doubled and the
// `"` escaped, and those before the closing quote doubled (the rule
// `CommandLineToArgvW` and the C runtime read back). An empty argument is
// `""`.
func WindowsProcessArguments(args []string) string {
	var line strings.Builder
	for index, arg := range args {
		if index > 0 {
			line.WriteByte(' ')
		}
		line.WriteByte('"')
		backslashes := 0
		for _, character := range arg {
			switch character {
			case '\\':
				backslashes++
			case '"':
				line.WriteString(strings.Repeat(`\`, backslashes*2+1))
				line.WriteByte('"')
				backslashes = 0
			default:
				line.WriteString(strings.Repeat(`\`, backslashes))
				line.WriteRune(character)
				backslashes = 0
			}
		}
		line.WriteString(strings.Repeat(`\`, backslashes*2))
		line.WriteByte('"')
	}
	return line.String()
}

// PowershellNativeCall is a PowerShell statement that runs the native program
// `program` with args and exits with its status when that is not zero.
//
// The program is started with `ProcessStartInfo` and no redirection, so it
// is created with the arguments exactly as WindowsProcessArguments quotes them
// (an empty one, a `"`, a trailing `\` and `%` arrive as written) and writes
// to the session's own stdout, bytes unchanged. The environment set in the
// script before it (`$env:NAME = ...`) is inherited. It rejects an empty
// program, a trailing `\` on it, and a line break or NUL.
func PowershellNativeCall(program string, args []string) (string, error) {
	if program == "" {
		return "", errors.New("a native call needs a program")
	}
	if strings.HasSuffix(program, `\`) {
		return "", fmt.Errorf("PowerShell native program %s ends with a backslash", debugString(program))
	}
	for _, arg := range append([]string{program}, args...) {
		if err := rejectControlCharacters("a PowerShell native argument", arg); err != nil {
			return "", err
		}
	}
	programLiteral, err := PowershellLiteral(program)
	if err != nil {
		return "", err
	}
	argumentsLiteral, err := PowershellLiteral(WindowsProcessArguments(args))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$__psi = New-Object Diagnostics.ProcessStartInfo; $__psi.FileName = %s; "+
		"$__psi.Arguments = %s; $__psi.UseShellExecute = $false; "+
		"$__p = [Diagnostics.Process]::Start($__psi); $__p.WaitForExit(); "+
		"$__ec = $__p.ExitCode; $__p.Dispose(); if ($__ec -ne 0) { exit $__ec }",
		programLiteral, argumentsLiteral), nil
}

// windowsLine is a built remote line and the state it gives its command, or
// the error that built none.
type windowsLine struct {
	line  string
	state WindowsCommand
	err   error
}

func windowsSSHCommand(class SshTrafficClass, ssh *SshTarget, built windowsLine) CommandSpec {
	line, state := built.line, built.state
	if built.err != nil {
		line, state = "", WindowsCommand{Kind: WindowsCommandRefused, Text: built.err.Error()}
	}
	args := append([]string{}, ssh.SSHArgs...)
	args = append(args, ssh.Destination, line)
	return NewCommandSpec("ssh", args).WithSSHSession(ssh, class).withWindowsState(state)
}

// SSHWindowsDirectCommand runs args directly on a Windows host: program first,
// no shell features. Input WindowsDirectCommandLine rejects makes a command
// that fails when it would run, naming the reason.
func SSHWindowsDirectCommand(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	line, err := WindowsDirectCommandLine(args)
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// SSHWindowsDirectCommandInHome is SSHWindowsDirectCommand for paths relative
// to the user's profile directory. OpenSSH may start the shell elsewhere
// (`C:\Windows`), so the line first changes into `%USERPROFILE%`, the base
// `POWERSHELL_HOME_PATH` uses for the same relative paths. A failed `cd`
// skips the program and exits non-zero.
func SSHWindowsDirectCommandInHome(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	line, err := WindowsDirectCommandLineInHome(args)
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// SSHWindowsOptionalDirectCommandInHome runs args only when its program exists.
// A missing liveness worker prints dead; other missing controls succeed silently.
func SSHWindowsOptionalDirectCommandInHome(class SshTrafficClass, ssh *SshTarget, args []string, missingDead bool) CommandSpec {
	direct, err := WindowsDirectCommandLine(args)
	var program string
	if err == nil {
		program, err = WindowsDirectCommandLine(args[:1])
	}
	absent := "exit /b 0"
	if missingDead {
		absent = "echo dead"
	}
	line := `cd /d "%USERPROFILE%" && if exist ` + program + " (" + direct + ") else (" + absent + ")"
	if err == nil && utf8.RuneCountInString(line) > WindowsCmdMaxChars {
		err = fmt.Errorf("Windows command line exceeds cmd.exe's limit of %d", WindowsCmdMaxChars)
	}
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// SSHWindowsSystemTarCommandInHome runs the OS-provided tar, independent of PATH.
func SSHWindowsSystemTarCommandInHome(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	argv := append([]string{"tar.exe"}, args...)
	direct, err := WindowsDirectCommandLine(argv)
	if err == nil {
		direct = `"%SystemRoot%\System32\tar.exe"` + strings.TrimPrefix(direct, `"tar.exe"`)
	}
	line := `cd /d "%USERPROFILE%" && ` + direct
	if err == nil && utf8.RuneCountInString(line) > WindowsCmdMaxChars {
		err = fmt.Errorf("Windows command line exceeds cmd.exe's limit of %d", WindowsCmdMaxChars)
	}
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// SSHWindowsRecordCommandInHome reads one fixed worker record, or null.
func SSHWindowsRecordCommandInHome(class SshTrafficClass, ssh *SshTarget, path string) CommandSpec {
	record, err := windowsRecordFragment(path)
	line := `cd /d "%USERPROFILE%" && ` + record
	if err == nil && utf8.RuneCountInString(line) > WindowsCmdMaxChars {
		err = fmt.Errorf("Windows command line exceeds cmd.exe's limit of %d", WindowsCmdMaxChars)
	}
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// SSHWindowsWorkerProbeCommandInHome reads fixed worker records and holder.
func SSHWindowsWorkerProbeCommandInHome(class SshTrafficClass, ssh *SshTarget, root, startup, exit string) CommandSpec {
	start, err := windowsRecordFragment(startup)
	var end, program, holder string
	if err == nil {
		end, err = windowsRecordFragment(exit)
	}
	if err == nil {
		program, err = WindowsDirectCommandLine([]string{root + `\hel.exe`})
	}
	if err == nil {
		holder, err = WindowsDirectCommandLine([]string{root + `\hel.exe`, "worker", "holder", "--root", root})
	}
	line := `cd /d "%USERPROFILE%" && (echo {"startup": && (` + start + `) && echo ,"exit": && (` + end + `) && echo ,"pids":[ && (if exist ` + program + ` ((` + holder + ` 2>nul) || ver >nul) else (ver >nul)) && echo ]})`
	if err == nil && utf8.RuneCountInString(line) > WindowsCmdMaxChars {
		err = fmt.Errorf("Windows command line exceeds cmd.exe's limit of %d", WindowsCmdMaxChars)
	}
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

func windowsRecordFragment(path string) (string, error) {
	quoted, err := WindowsDirectCommandLine([]string{path})
	if err != nil {
		return "", err
	}
	return `if exist ` + quoted + ` (for %I in (` + quoted + `) do @if %~zI GTR 0 (type ` + quoted + `) else (echo null)) else (echo null)`, nil
}

// WindowsDirectCommandLineInHome is WindowsDirectCommandLine after a change
// into the profile directory.
func WindowsDirectCommandLineInHome(args []string) (string, error) {
	// The caller's arguments are validated (no `%`, `"` or line break) by the
	// builder; the `%USERPROFILE%` here is the one expansion we want.
	direct, err := WindowsDirectCommandLine(args)
	if err != nil {
		return "", err
	}
	line := `cd /d "%USERPROFILE%" && ` + direct
	if count := utf8.RuneCountInString(line); count > WindowsCmdMaxChars {
		return "", fmt.Errorf("Windows command line is %d characters, over cmd.exe's limit of %d", count, WindowsCmdMaxChars)
	}
	return line, nil
}

func windowsDirect(line string, err error) windowsLine {
	if err != nil {
		return windowsLine{err: err}
	}
	return windowsLine{line: line, state: WindowsCommand{Kind: WindowsCommandDirect}}
}

func windowsPowershell(script string, err error) windowsLine {
	if err != nil {
		return windowsLine{err: err}
	}
	line, err := PowershellEncodedCommand(script)
	if err != nil {
		return windowsLine{err: err}
	}
	return windowsLine{line: line, state: WindowsCommand{Kind: WindowsCommandPowerShell, Text: script}}
}

// SSHWindowsPowershellCommand runs the script in PowerShell on a Windows
// host. Input PowershellEncodedCommand rejects (and a non-nil scriptErr, the
// error that built no script) makes a command that fails when it would run,
// naming the reason.
func SSHWindowsPowershellCommand(class SshTrafficClass, ssh *SshTarget, script string, scriptErr error) CommandSpec {
	return windowsSSHCommand(class, ssh, windowsPowershell(script, scriptErr))
}

// SSHWindowsProbeCommand is SSHProbeCommand for a Windows host: a read-only
// PowerShell script that never prompts and never accepts an unknown host key.
func SSHWindowsProbeCommand(ssh *SshTarget, script string, scriptErr error, purpose string) CommandSpec {
	return probeState(ssh, windowsPowershell(script, scriptErr), purpose, sshProbeLineCommand)
}

// SSHWindowsValidationCommand is SSHValidationCommand for a Windows host: a
// PowerShell script that validates a target quickly.
func SSHWindowsValidationCommand(ssh *SshTarget, script string, scriptErr error, purpose string) CommandSpec {
	return probeState(ssh, windowsPowershell(script, scriptErr), purpose, sshValidationLineCommand)
}

func probeState(
	ssh *SshTarget,
	built windowsLine,
	purpose string,
	build func(*SshTarget, string, string) CommandSpec,
) CommandSpec {
	if built.err != nil {
		return build(ssh, "", purpose).withWindowsState(WindowsCommand{Kind: WindowsCommandRefused, Text: built.err.Error()})
	}
	return build(ssh, built.line, purpose).withWindowsState(built.state)
}

// SSHWindowsDirectProbeCommand is SSHWindowsProbeCommand for a program run
// directly instead of a PowerShell script: a read-only, fail-fast probe on a
// Windows host.
func SSHWindowsDirectProbeCommand(ssh *SshTarget, args []string, purpose string) CommandSpec {
	line, err := WindowsDirectCommandLine(args)
	return probeState(ssh, windowsDirect(line, err), purpose, sshProbeLineCommand)
}
