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
//   - `%NAME%` expands inside double quotes, so each `%` of an argument is
//     written between them as `^%` (see writeWindowsArgument).
//   - `"` cannot be escaped, so it is rejected.

package core

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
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
	case WindowsCommandDirect:
		if os == SshHostOsPosix {
			return fmt.Errorf("Windows command addressed to a POSIX host: %s", c.Purpose)
		}
	}
	return nil
}

// IsWindowsCommand reports whether this command was built for a Windows
// host.
func (c *CommandSpec) IsWindowsCommand() bool {
	return c.windows.Kind == WindowsCommandDirect
}

// windowsLineWithStartMarker is the remote line of a Windows command with the
// start marker printed first, so a stream's writer can wait for the session to
// start (see SSHStartMarker) exactly as for a POSIX one. `cmd.exe` prints it
// with `echo` (its line ends in `\r\n`).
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
// It rejects an empty argument list, `"`, a line break or NUL, a trailing `\`
// on the program, and a line longer than WindowsCmdMaxChars.
func WindowsDirectCommandLine(args []string) (string, error) {
	return windowsCommandLine(args, true)
}

// WindowsShellCommandLine leaves plain words bare. Unlike an executable,
// a cmd.exe built-in such as echo sees the quotes themselves.
func WindowsShellCommandLine(args []string) (string, error) {
	return windowsCommandLine(args, false)
}

func windowsCommandLine(args []string, quoteAll bool) (string, error) {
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
		if index > 0 {
			line.WriteByte(' ')
		}
		if quoteAll || arg == "" || strings.ContainsAny(arg, " \t&|<>()^%!;,=") {
			writeWindowsArgument(&line, arg)
		} else {
			line.WriteString(arg)
		}
	}
	if count := utf8.RuneCountInString(line.String()); count > WindowsCmdMaxChars {
		return "", fmt.Errorf("Windows command line is %d characters, over cmd.exe's limit of %d", count, WindowsCmdMaxChars)
	}
	return line.String(), nil
}

// writeWindowsArgument writes arg in double quotes, with each `%` outside them
// as `^%`: `100% done` becomes `"100"^%" done"`.
//
// `cmd.exe` expands `%NAME%` before it reads quotes and carets. A `"` follows
// every `%` written here, so the name it looks up starts with a quote, which
// no variable's does, and a command line (unlike a batch file) keeps the text
// of an unknown variable. `cmd.exe` then drops the caret, and the program's
// argument parser joins the pieces into one argument.
func writeWindowsArgument(line *strings.Builder, arg string) {
	for index, piece := range strings.Split(arg, "%") {
		if index > 0 {
			line.WriteString("^%")
		}
		line.WriteByte('"')
		line.WriteString(piece)
		// A backslash run before the closing quote would escape it.
		trailing := len(piece) - len(strings.TrimRight(piece, `\`))
		line.WriteString(strings.Repeat(`\`, trailing))
		line.WriteByte('"')
	}
}

// powershellEncoded is script as PowerShell's `-EncodedCommand` takes it:
// base64 of its UTF-16LE text.
func powershellEncoded(script string) string {
	return base64.StdEncoding.EncodeToString(utf16LE(script))
}

// utf16LE is text as UTF-16LE, the encoding `cmd /u` writes.
func utf16LE(text string) []byte {
	units := utf16.Encode([]rune(text))
	data := make([]byte, 0, len(units)*2)
	for _, unit := range units {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	return data
}

// DecodeUTF16LE reads what `cmd /u` writes. It fails on an odd number of
// bytes; an unpaired surrogate becomes U+FFFD.
func DecodeUTF16LE(data []byte) (string, bool) {
	units, ok := utf16LEUnits(data)
	return string(utf16.Decode(units)), ok
}

// utf16LEUnits is data's UTF-16LE code units, or false for an odd number of
// bytes.
func utf16LEUnits(data []byte) ([]uint16, bool) {
	if len(data)%2 != 0 {
		return nil, false
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(data[i*2:])
	}
	return units, true
}

// WindowsTerminalShell is the words that start an interactive PowerShell in
// cwd, for a pseudo-terminal: what a Windows worker runs as the session
// terminal, where a POSIX worker runs a login shell. cwd may be relative to
// the profile directory, as the paths of an SSH bare session are. A
// directory that cannot be entered leaves the shell in the profile directory
// with PowerShell's own error on the screen.
func WindowsTerminalShell(cwd string) ([]string, error) {
	directory, err := powershellLiteral(cwd)
	if err != nil {
		return nil, err
	}
	script := "Set-Location -LiteralPath $HOME; Set-Location -LiteralPath " + directory
	return []string{"powershell.exe", "-NoLogo", "-NoExit", "-EncodedCommand", powershellEncoded(script)}, nil
}

// powershellLiteral is value as a PowerShell single-quoted string literal.
//
// PowerShell's lexer ends a single-quoted string at any of five characters:
// the ASCII apostrophe and the typographic ones below. Doubling each keeps it
// in the string (checked on PowerShell 5.1); typographic double quotes need no
// escape inside single quotes.
func powershellLiteral(value string) (string, error) {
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

// SSHWindowsEnvironmentProbe runs one of the fixed cmd environment probes.
func SSHWindowsEnvironmentProbe(class SshTrafficClass, ssh *SshTarget, home bool) CommandSpec {
	line := `echo %PROCESSOR_ARCHITECTURE%`
	if home {
		line = `cmd /d /u /c "set USERPROFILE"`
	}
	return windowsSSHCommand(class, ssh, windowsDirect(line, nil))
}

// SSHWindowsDirectCommandInHome is SSHWindowsDirectCommand for paths relative
// to the user's profile directory. OpenSSH may start the shell elsewhere
// (`C:\Windows`), so the line first changes into `%USERPROFILE%`, the base
// the worker uses for the same relative paths. A failed `cd`
// skips the program and exits non-zero.
func SSHWindowsDirectCommandInHome(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	line, err := WindowsDirectCommandLineInHome(args)
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

const windowsMissingProgram = "hel-run-missing"
const windowsMissingBranch = " (echo " + windowsMissingProgram + "& exit /b 1) else "

// SSHWindowsDirectCommandInHomeReportingMissing reports a missing executable
// from the branch that skips dispatch. A later lookup cannot prove whether
// an earlier command ran. The program must be a path, not a PATH lookup.
func SSHWindowsDirectCommandInHomeReportingMissing(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	var guard strings.Builder
	if len(args) != 0 {
		guard.WriteString("if not exist ")
		writeWindowsArgument(&guard, args[0])
		guard.WriteString(windowsMissingBranch)
	}
	line, err := windowsDirectCommandLineInHome(args, guard.String())
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// WindowsWorkerStart splits stderr at the worker's first standalone start line.
func WindowsWorkerStart(stderr []byte) (before, after []byte, started bool) {
	offset := 0
	for line := range bytes.Lines(stderr) {
		if bytes.Equal(line, []byte("hel-run-start\n")) || bytes.Equal(line, []byte("hel-run-start\r\n")) {
			return stderr[:offset], stderr[offset+len(line):], true
		}
		offset += len(line)
	}
	return nil, nil, false
}

// WindowsProgramMissing tolerates SSH diagnostics on stderr, but a started
// command can itself print the refusal on stdout and exit 1.
func WindowsProgramMissing(output CommandOutput) bool {
	if output.Status != 1 || string(output.Stdout) != windowsMissingProgram+"\r\n" {
		return false
	}
	_, _, started := WindowsWorkerStart(output.Stderr)
	return !started
}

const windowsEmptyProgram = "hel-run-empty"
const windowsDigestBranch = " (echo " + windowsMissingProgram + ") else for %I in ("

// SSHWindowsStoreDigestCommand inspects an entry without executing it.
// certutil cannot hash an empty file, so cmd reports that case directly. cmd
// echoes the body of a `for` it runs from its command line unless the body
// starts with `@`, and the echo would hide that report.
func SSHWindowsStoreDigestCommand(ssh *SshTarget, entry string) CommandSpec {
	path, err := WindowsDirectCommandLine([]string{entry})
	direct := "if not exist " + path + windowsDigestBranch + path +
		`) do @if "%~zI"=="0" (echo ` + windowsEmptyProgram + `) else "%SystemRoot%\System32\certutil.exe" -hashfile ` + path + " SHA256"
	line, err := windowsLineInHome(direct, err)
	return windowsSSHCommand(SshTrafficClassControl, ssh, windowsDirect(line, err))
}

// WindowsStoreDigestMismatch accepts only an explicit miss, an empty file,
// or one unambiguous digest. certutil localizes the surrounding lines.
func WindowsStoreDigestMismatch(output CommandOutput, expected string) bool {
	if output.Status != 0 {
		return false
	}
	stdout := string(output.Stdout)
	if stdout == windowsMissingProgram+"\r\n" || stdout == windowsEmptyProgram+"\r\n" {
		return true
	}
	var digest string
	for line := range strings.SplitSeq(stdout, "\n") {
		hash := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(line), " ", ""))
		if IsLowerHexSha256(hash) {
			if digest != "" {
				return false
			}
			digest = hash
		}
	}
	return digest != "" && !strings.EqualFold(digest, expected)
}

// WindowsHomeEntered is the line SSHWindowsDirectCommandInHomeReportingEntry
// prints once the `cd` into the profile directory has succeeded.
const WindowsHomeEntered = "home-entered"

// SSHWindowsDirectCommandInHomeReportingEntry is SSHWindowsDirectCommandInHome
// that prints WindowsHomeEntered after the `cd` and before the program starts.
// A failed `cd`, like many programs, exits 1; output without that line says
// the program never ran.
func SSHWindowsDirectCommandInHomeReportingEntry(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	line, err := windowsDirectCommandLineInHome(args, "echo "+WindowsHomeEntered+"&& ")
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// SSHWindowsSystemTarCommandInHome runs the OS-provided tar, independent of PATH.
func SSHWindowsSystemTarCommandInHome(class SshTrafficClass, ssh *SshTarget, args []string) CommandSpec {
	argv := append([]string{"tar.exe"}, args...)
	direct, err := WindowsDirectCommandLine(argv)
	if err == nil {
		direct = `"%SystemRoot%\System32\tar.exe"` + strings.TrimPrefix(direct, `"tar.exe"`)
	}
	line, err := windowsLineInHome(direct, err)
	return windowsSSHCommand(class, ssh, windowsDirect(line, err))
}

// WindowsDirectCommandLineInHome is WindowsDirectCommandLine after a change
// into the profile directory.
func WindowsDirectCommandLineInHome(args []string) (string, error) {
	return windowsDirectCommandLineInHome(args, "")
}

// windowsDirectCommandLineInHome runs between the `cd` and the program,
// joined by `&&` so each step runs only after the one before it succeeded.
func windowsDirectCommandLineInHome(args []string, between string) (string, error) {
	// The builder keeps `cmd.exe` from expanding the caller's arguments; the
	// `%USERPROFILE%` here is the one expansion we want.
	direct, err := WindowsDirectCommandLine(args)
	return windowsLineInHome(between+direct, err)
}

func windowsLineInHome(direct string, err error) (string, error) {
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

// SSHWindowsDirectProbeCommand is a read-only, fail-fast Windows probe.
func SSHWindowsDirectProbeCommand(ssh *SshTarget, args []string, purpose string) CommandSpec {
	line, err := WindowsDirectCommandLine(args)
	return probeState(ssh, windowsDirect(line, err), purpose, sshProbeLineCommand)
}

// SSHWindowsStorageCommand discovers the login environment before a worker
// exists. set prints values without interpreting shell metacharacters. Let
// cmd /u emit the where results too, so stdout has a single encoding.
func SSHWindowsStorageCommand(ssh *SshTarget, paths []string) CommandSpec {
	// Wrappers and toolchain binaries are one or two levels below the
	// install root. Pair the candidate with the root where both tools
	// exist so gitForWindowsRoot can verify the layout. Windows paths
	// cannot contain '*'.
	const line = `cmd /d /u /c "set USERPROFILE&set LOCALAPPDATA&set TMP&set TEMP&set SYSTEMROOT&` +
		`for /f "delims=" %G in ('where git.exe') do @for %R in ("%~dpG.." "%~dpG..\..") do ` +
		`@if exist "%~fR\usr\bin\xargs.exe" if exist "%~fR\usr\bin\stat.exe" echo GIT=%G*%~fR"`
	probe := windowsSSHCommand(SshTrafficClassControl, ssh, windowsDirect(line, nil))
	probe.windowsStoragePaths = slices.Clone(paths)
	probe.SensitiveOutput = true
	return probe
}

// WindowsStoragePaths returns the planned operands kept out of the SSH line.
func (c *CommandSpec) WindowsStoragePaths() []string { return slices.Clone(c.windowsStoragePaths) }

func windowsStorageLogin(data []byte) (map[string]string, error) {
	invalid := errors.New("invalid Windows storage login response")
	units := make([]uint16, len(data)/2)
	if n, err := binary.Decode(data, binary.LittleEndian, units); err != nil || n != len(data) {
		return nil, invalid
	}
	runes := utf16.Decode(units)
	env, ok := strings.CutSuffix(string(runes), "\r\n")
	if !ok || !slices.Equal(utf16.Encode(runes), units) {
		return nil, invalid
	}
	login := make(map[string]string)
	for line := range strings.SplitSeq(env, "\r\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" || strings.ContainsAny(line, "\x00\r\n") {
			return nil, invalid
		}
		key = strings.ToUpper(key)
		switch key {
		case "USERPROFILE", "LOCALAPPDATA", "TMP", "TEMP", "SYSTEMROOT":
			if _, duplicate := login[key]; duplicate {
				return nil, invalid
			}
		case "GIT":
			if login["GITROOT"] != "" {
				continue
			}
			git, tools, paired := strings.Cut(value, "*")
			if !paired || !IsAbsoluteForSSH(SshHostOsWindows, git) {
				continue
			}
			name, _ := ProjectFileNameForSSH(SshHostOsWindows, git)
			root, ok := gitForWindowsRoot(git)
			if ok && strings.EqualFold(name, "git.exe") && strings.EqualFold(root, tools) {
				login["GITROOT"] = root
			}
			continue
		default:
			// set also reports longer variable names sharing the prefix.
			continue
		}
		login[key] = value
	}
	for _, key := range []string{"USERPROFILE", "SYSTEMROOT"} {
		if !IsAbsoluteForSSH(SshHostOsWindows, login[key]) {
			return nil, fmt.Errorf("missing or invalid Windows %s", key)
		}
	}
	return login, nil
}

// MeasureWindowsSSHStorage follows discovery with one NUL-delimited batch.
// Executor errors can contain private names from either command's output.
func MeasureWindowsSSHStorage(probe *CommandSpec, run func(*CommandSpec) (CommandOutput, error)) (HostStorageSample, error) {
	var empty HostStorageSample
	if probe.SSHSession == nil {
		return empty, errors.New("Windows storage requires an SSH target")
	}
	ssh := &probe.SSHSession.Target
	out, err := run(probe)
	if err != nil {
		return empty, errors.New("Windows storage login query failed over SSH")
	}
	if out.Status != 0 {
		return empty, fmt.Errorf("Windows storage login query exited with status %d", out.Status)
	}
	login, err := windowsStorageLogin(out.Stdout)
	if err != nil {
		return empty, err
	}
	root := login["GITROOT"]
	if root == "" {
		return empty, errors.New("could not locate Git for Windows with xargs and stat on PATH")
	}
	input, parse, err := windowsStorageBatch(probe.windowsStoragePaths, login)
	if err != nil {
		return empty, err
	}
	command := SSHWindowsDirectCommand(SshTrafficClassControl, ssh, []string{
		JoinForSSH(SshHostOsWindows, root, `usr\bin\xargs.exe`), "-0",
		JoinForSSH(SshHostOsWindows, root, `usr\bin\stat.exe`), "-f", `--printf=%n\t%i\t%S\t%b\t%f\t%a\0`, "--",
	}).WithSensitiveStdin(input).WithPurpose(probe.Purpose)
	command.SensitiveOutput = true
	if !command.IsWindowsCommand() {
		return empty, errors.New("invalid Windows storage tool command line")
	}
	out, err = run(&command)
	if err != nil {
		return empty, errors.New("Windows storage stat failed over SSH")
	}
	return parse(out)
}
