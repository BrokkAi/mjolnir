// Port of mj-core/src/path_completion.rs.

// Path completion primitives shared by every surface that edits a path.
//
// Completion is a text protocol: the caller passes the text a user typed and
// receives candidates in the same shape. Nothing here decides which host
// owns a path; the caller names the host and supplies the executor.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxCandidates is the most candidates any completion returns. A longer list
// is not readable in a popup, and the caller reports that more matches
// exist.
const MaxCandidates = 50

// CompletionKind is what a path field accepts. The zero value is the Rust
// default, CompletionKindDirectories.
type CompletionKind int

const (
	// Only directories, each with a trailing separator.
	CompletionKindDirectories CompletionKind = iota
	// Directories and files. Directories keep the trailing separator.
	CompletionKindAny
)

func (k CompletionKind) MarshalText() ([]byte, error) {
	switch k {
	case CompletionKindDirectories:
		return []byte("directories"), nil
	case CompletionKindAny:
		return []byte("any"), nil
	}
	return nil, fmt.Errorf("invalid CompletionKind %d", int(k))
}

func (k *CompletionKind) UnmarshalText(text []byte) error {
	switch string(text) {
	case "directories":
		*k = CompletionKindDirectories
	case "any":
		*k = CompletionKindAny
	default:
		return fmt.Errorf("unknown variant `%s`, expected `directories` or `any`", text)
	}
	return nil
}

// CompletionHost is the machine whose filesystem a path belongs to. A sealed
// interface over CompletionHostLocal, CompletionHostTarget and
// CompletionHostMachine, serialized as serde's externally tagged enum with
// the Rust variant names.
//
//sumtype:decl
type CompletionHost interface {
	isCompletionHost()
}

// CompletionHostLocal is the machine running the controller.
type CompletionHostLocal struct{}

// CompletionHostTarget is the machine behind a configured target template.
type CompletionHostTarget struct{ ID string }

// CompletionHostMachine is a configured machine, which owns a home directory
// of its own.
type CompletionHostMachine struct{ Machine Machine }

func (CompletionHostLocal) isCompletionHost()   {}
func (CompletionHostTarget) isCompletionHost()  {}
func (CompletionHostMachine) isCompletionHost() {}

func (CompletionHostLocal) MarshalJSON() ([]byte, error) { return []byte(`"Local"`), nil }

func (h CompletionHostTarget) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"Target": h.ID})
}

func (h CompletionHostMachine) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]Machine{"Machine": h.Machine})
}

// UnmarshalCompletionHostJSON decodes a CompletionHost for other packages
// (mj-client's DaemonAction::CompletePath carries one).
func UnmarshalCompletionHostJSON(data []byte) (CompletionHost, error) {
	return unmarshalCompletionHost(data)
}

// unmarshalCompletionHost decodes serde's externally tagged form.
func unmarshalCompletionHost(data []byte) (CompletionHost, error) {
	var unit string
	if err := json.Unmarshal(data, &unit); err == nil {
		if unit == "Local" {
			return CompletionHostLocal{}, nil
		}
		return nil, fmt.Errorf("unknown variant `%s`, expected one of `Local`, `Target`, `Machine`", unit)
	}
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return nil, err
	}
	if len(tagged) != 1 {
		return nil, errors.New("invalid type: expected a CompletionHost map with a single key")
	}
	for variant, content := range tagged {
		switch variant {
		case "Target":
			var id string
			if err := json.Unmarshal(content, &id); err != nil {
				return nil, err
			}
			return CompletionHostTarget{ID: id}, nil
		case "Machine":
			machine, err := UnmarshalMachineJSON(content)
			if err != nil {
				return nil, err
			}
			return CompletionHostMachine{Machine: machine}, nil
		case "Local":
			return nil, errors.New("invalid type: unit variant `Local` given content")
		default:
			return nil, fmt.Errorf("unknown variant `%s`, expected one of `Local`, `Target`, `Machine`", variant)
		}
	}
	panic("unreachable")
}

// PathCompletion is one answer to a completion request.
type PathCompletion struct {
	Candidates []string `json:"candidates"`
	// The single match, or the longer shared prefix a client may insert.
	Insert *string `json:"insert"`
	// Whether matches were dropped to reach MaxCandidates.
	Truncated bool `json:"truncated"`
}

// MarshalJSON writes no candidates as `[]`, as serde writes an empty Vec.
func (c PathCompletion) MarshalJSON() ([]byte, error) {
	type wire PathCompletion
	c.Candidates = nonNilStrings(c.Candidates)
	return SerdeJSON(wire(c))
}

func (c *PathCompletion) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "candidates", "truncated"); err != nil {
		return err
	}
	type wire PathCompletion
	return unmarshalDenyUnknown(data, (*wire)(c))
}

// LooksLikePath is whether text asks to be read as a filesystem path rather
// than a URL or an `owner/repo` shorthand. The same predicate decides it in
// remote_git.
func LooksLikePath(text string) bool {
	return strings.HasPrefix(text, "/") ||
		strings.HasPrefix(text, "~") ||
		strings.HasPrefix(text, ".") ||
		isWindowsAbsolutePath(text)
}

// LocalCompletions completes an on-disk path without spawning a shell.
func LocalCompletions(prefix string, kind CompletionKind) []string {
	// This host's separators: `/`, and also `\` on Windows, where a typed
	// `C:\Users\me\pr` or a verbatim `\\?\C:\...` path has no `/` to split
	// on. The directory keeps the separator as typed.
	directory, fragment := "", prefix
	if end := strings.LastIndexFunc(prefix, func(c rune) bool { return c < utf8.RuneSelf && isPathSeparator(byte(c)) }); end >= 0 {
		// Every separator is one ASCII byte.
		directory, fragment = prefix[:end+1], prefix[end+1:]
	}
	lookup := directory
	if lookup == "" {
		lookup = "."
	}
	entries, err := os.ReadDir(lookup)
	if err != nil {
		slog.Debug("path completion directory could not be read", "path", lookup, "error", err)
		return []string{}
	}
	matches := []string{}
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			slog.Debug("path completion skipped a non-UTF-8 directory entry", "path", rustPathPush(lookup, name))
			continue
		}
		if !strings.HasPrefix(name, fragment) {
			continue
		}
		// Rust's `Path::is_dir` follows a link to what it names.
		info, err := os.Stat(rustPathPush(lookup, name))
		isDirectory := err == nil && info.IsDir()
		switch {
		case isDirectory:
			matches = append(matches, directory+name+"/")
		case kind == CompletionKindAny:
			matches = append(matches, directory+name)
		}
	}
	slices.Sort(matches)
	return slices.Compact(matches)
}

// SSHCompletions completes a path through the configured SSH target.
//
// The SSH connection timeout and noninteractive mode keep a completion
// request from blocking a screen when a host is unavailable. On a POSIX host
// the login shell only starts sh, which gets the prefix as arguments.
func SSHCompletions(ssh *SshTarget, prefix string, kind CompletionKind, executor CommandExecutor) ([]string, error) {
	if prefix == "" {
		return []string{}, nil
	}
	if ssh.Os.IsWindows() {
		return sshWindowsCompletions(ssh, prefix, kind, executor)
	}
	directory, fragment := "", prefix
	if end := strings.LastIndexByte(prefix, '/'); end >= 0 {
		directory, fragment = prefix[:end+1], prefix[end+1:]
	}
	lookup := directory
	if lookup == "" {
		lookup = "."
	}
	command := sshCompletionCommand(ssh, RemoteCommandLine([]string{"sh", "-c", sshCompletionScript, "mj-complete", lookup, FindLiteral.Replace(fragment) + "*"}))
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return []string{}, nil
	}
	matches := []string{}
	for name := range strings.SplitAfterSeq(string(output.Stdout), "\x00") {
		name, ended := strings.CutSuffix(name, "\x00")
		if !ended || !utf8.ValidString(name) || !strings.HasPrefix(name, fragment) ||
			kind == CompletionKindDirectories && !strings.HasSuffix(name, "/") {
			continue
		}
		matches = append(matches, directory+name)
	}
	slices.Sort(matches)
	return slices.Compact(matches), nil
}

// sshCompletionCommand runs remoteLine for a completion: fail-fast, and on a
// shared connection only when one is already up.
func sshCompletionCommand(ssh *SshTarget, remoteLine string) CommandSpec {
	args := slices.Clone(ssh.SSHArgs)
	args = append(args,
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=3",
		"-o", "ServerAliveInterval=2",
		"-o", "ServerAliveCountMax=1",
	)
	PushConnectionReuseArgs(&args, ssh)
	args = append(args, ssh.Destination, remoteLine)
	return NewCommandSpec("ssh", args).
		WithSSHDestination(ssh.Destination).
		WithUnsharedSSHHost(ssh).
		WithPurpose("complete remote mount directory")
}

// sshWindowsCompletions completes a path on a Windows host. The text splits at
// its last `/` or `\`, and a candidate keeps the directory as typed: a
// directory ends with the separator typed last, or `\` when there is none.
// Names match without regard to case, as the host resolves them, and a path
// without a drive is relative to the profile directory, as in
// windowsLineInHome.
func sshWindowsCompletions(ssh *SshTarget, prefix string, kind CompletionKind, executor CommandExecutor) ([]string, error) {
	directory, fragment, separator := "", prefix, `\`
	if end := strings.LastIndexAny(prefix, `/\`); end >= 0 {
		directory, fragment, separator = prefix[:end+1], prefix[end+1:], prefix[end:end+1]
	}
	line, err := windowsCompletionLine(directory, kind)
	if err != nil {
		// cmd.exe cannot take such a path in quotes, and no Windows
		// directory has one: nothing completes it.
		slog.Debug("path completion directory cannot be named on a Windows host", "path", directory, "error", err)
		return []string{}, nil
	}
	command := sshCompletionCommand(ssh, line).withWindowsState(WindowsCommand{Kind: WindowsCommandDirect})
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	directories, files := parseWindowsCompletionListing(output.Stdout)
	matches := []string{}
	for _, name := range directories {
		if _, ok := cutWindowsPrefix(name, fragment); ok {
			matches = append(matches, directory+name+separator)
		}
	}
	for _, name := range files {
		if _, ok := cutWindowsPrefix(name, fragment); ok && kind == CompletionKindAny {
			matches = append(matches, directory+name)
		}
	}
	slices.Sort(matches)
	return slices.Compact(matches), nil
}

// The lines a Windows completion listing prints before its directories and
// its files. A `:` is in no file name, so neither can be an entry.
const (
	windowsCompletionDirectories = "mj:directories"
	windowsCompletionFiles       = "mj:files"
)

// windowsCompletionLine is the cmd.exe line that lists directory on a Windows
// host: after windowsCompletionDirectories each directory, a link or junction
// to one included, then, for CompletionKindAny, after windowsCompletionFiles
// each other entry, hidden ones included. `cmd /u` writes the names as UTF-16
// whatever the host's code page is.
//
// The path is the line's only input. It reaches only the outer cmd.exe, as a
// WindowsDirectCommandLine argument of `cd`, and ends in `.`, which names the
// directory itself, so it never ends in `\`. The inner cmd.exe is named by its
// absolute path, never looked up in the directory it lists.
func windowsCompletionLine(directory string, kind CompletionKind) (string, error) {
	path, err := WindowsDirectCommandLine([]string{TextForSSH(SshHostOsWindows, directory+".")})
	// Cleared DIRCMD keeps the switches a user presets for dir, such as /s,
	// /l or /p, out of the listing.
	listing := "set DIRCMD=& echo " + windowsCompletionDirectories + "& dir /b /a:d"
	if kind == CompletionKindAny {
		listing += " & echo " + windowsCompletionFiles + "& dir /b /a:-d"
	}
	return windowsLineInHome(`cd /d `+path+` && "%SystemRoot%\System32\cmd.exe" /d /u /c "`+listing+`"`, err)
}

// parseWindowsCompletionListing reads what windowsCompletionLine prints. The
// listing starts at its first line, after anything the outer shell's AutoRun
// printed; without it, `cd` failed and there is nothing to list. A name with
// an unpaired surrogate, which no text can spell, is skipped.
func parseWindowsCompletionListing(stdout []byte) (directories, files []string) {
	start := bytes.Index(stdout, utf16LE(windowsCompletionDirectories+"\r\n"))
	if start < 0 {
		return nil, nil
	}
	units, ok := utf16LEUnits(stdout[start:])
	if !ok {
		slog.Debug("path completion listing is not UTF-16", "bytes", len(stdout)-start)
		return nil, nil
	}
	var section *[]string
	// No file name has a line break, and neither unit is half of a
	// surrogate pair, so the units split into lines as they are.
	for _, line := range splitUTF16Lines(units) {
		name := utf16.Decode(line)
		switch text := string(name); {
		case text == windowsCompletionDirectories:
			section = &directories
		case text == windowsCompletionFiles:
			section = &files
		case text != "" && section != nil && slices.Equal(utf16.Encode(name), line):
			*section = append(*section, text)
		}
	}
	return directories, files
}

// splitUTF16Lines splits units at each LF, dropping a CR before it.
func splitUTF16Lines(units []uint16) [][]uint16 {
	var lines [][]uint16
	for len(units) > 0 {
		end := slices.Index(units, '\n')
		if end < 0 {
			end = len(units)
		}
		line := units[:end]
		if n := len(line); n > 0 && line[n-1] == '\r' {
			line = line[:n-1]
		}
		lines = append(lines, line)
		units = units[min(end+1, len(units)):]
	}
	return lines
}

// sameWindowsName is whether a and b are one character in a Windows path,
// as the host compares them: either separator, and letters without regard
// to case (rune by rune, like NTFS's upcase table).
func sameWindowsName(a, b rune) bool {
	return sameWindowsCharacter(a, b) || unicode.ToUpper(a) == unicode.ToUpper(b)
}

// sameWindowsCharacter is whether a and b are one character in a Windows
// path spelled the same way: either separator, but letters in their case.
func sameWindowsCharacter(a, b rune) bool {
	return a == b || (a == '/' || a == '\\') && (b == '/' || b == '\\')
}

// cutWindowsPrefix is strings.CutPrefix with sameWindowsName.
func cutWindowsPrefix(text, prefix string) (string, bool) {
	for _, want := range prefix {
		got, size := utf8.DecodeRuneInString(text)
		if size == 0 || !sameWindowsName(got, want) {
			return "", false
		}
		text = text[size:]
	}
	return text, true
}

// StripWindowsPrefixIgnoringCase is StripPrefixForSSH on a Windows path with
// names compared as the host compares them (see sameWindowsName). It shapes
// completion text only; nothing may decide access with it, because
// StripPrefixForSSH's exact spelling is what keeps a prefix from widening.
func StripWindowsPrefixIgnoringCase(target, base string) (string, bool) {
	rest, ok := cutWindowsPrefix(target, strings.TrimRight(base, `/\`))
	if !ok {
		return "", false
	}
	if rest == "" {
		return "", true
	}
	if rest[0] != '/' && rest[0] != '\\' {
		return "", false
	}
	return strings.ReplaceAll(rest[1:], `\`, "/"), true
}

// sshCompletionScript prints the names in directory $1 that match the find
// pattern $2, each ending with a NUL, with `/` after a directory or a link to
// one. find reads the names as they are, whatever ls would print (#2697). As in
// LocalCompletions, `*` also matches a name that starts with a dot. One line,
// which csh accepts in quotes.
const sshCompletionScript = `CDPATH= cd -P -- "$1" 2>/dev/null || exit 0; ` +
	`export LC_ALL=C; exec find . -mindepth 1 -maxdepth 1 -name "$2" -exec sh -c 'for path do ` +
	`if [ -d "$path" ]; then printf "%s/\0" "${path#./}"; else printf "%s\0" "${path#./}"; fi; done' sh {} +`

// CommonInsert returns the single match or the extra shared path prefix
// that a client can insert without choosing between candidates.
func CommonInsert(prefix string, candidates []string) *string {
	exact := func(a, b rune) bool { return a == b }
	return commonInsert(prefix, candidates, exact, exact)
}

// CommonInsertForSSH is CommonInsert for candidates from an SSH host running
// os. A Windows host matched them to the typed text as it compares names
// (sameWindowsName), so that text extends the same way. The candidates must
// agree with each other in case, though: a directory there may tell `FooBar`
// from `fooBaz`, and a shared `FooBa` would lead to only one of them.
func CommonInsertForSSH(os SshHostOs, prefix string, candidates []string) *string {
	if os.IsWindows() {
		return commonInsert(prefix, candidates, sameWindowsCharacter, sameWindowsName)
	}
	return CommonInsert(prefix, candidates)
}

// commonInsert is the prefix on which every candidate agrees, if it extends
// prefix: agree compares candidates with each other, extends compares that
// prefix with the typed text.
func commonInsert(prefix string, candidates []string, agree, extends func(a, b rune) bool) *string {
	if len(candidates) == 0 {
		return nil
	}
	first := candidates[0]
	if len(candidates) == 1 {
		return &first
	}
	common := []rune(first)
	for _, next := range candidates[1:] {
		other := []rune(next)
		n := 0
		for n < len(common) && n < len(other) && agree(common[n], other[n]) {
			n++
		}
		common = common[:n]
	}
	typed := []rune(prefix)
	if len(common) <= len(typed) {
		return nil
	}
	for index, character := range typed {
		if !extends(character, common[index]) {
			return nil
		}
	}
	text := string(common)
	return &text
}
