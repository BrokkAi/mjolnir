// Port of mj-core/src/path_input.rs.

// Interpretation of explicitly entered paths, without shell evaluation or I/O,
// and the user's home directory (UserHome), which reads the file system only
// to resolve a `..` after a link in it.

package core

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// UserHome is this user's home directory: the one owner of that answer in mj.
//
// On Windows, the shell's known-folder API ignores `USERPROFILE`. Node's
// `os.homedir()`, and so Claude Code, reads `USERPROFILE` first. Honouring
// it keeps mj on the same home as the agents it starts, and lets an isolated
// test instance relocate the home as `HOME` does on Unix.
//
// A `..` after a link in the home is resolved as the system resolves it
// (ResolveParentSteps), so the paths callers join under it name what the
// system reaches. That reads the file system, so the answer for an absolute
// home is remembered until the home as set changes: process start asks once
// (cli's run), and a screen that draws a path under the home never waits on
// the file system. A link retargeted while mj runs keeps its old target
// until restart, so paths built before and after agree. A relative home is
// returned as set, unresolved: what it names depends on the working
// directory, which the daemon changes, and ExpandHome refuses it anyway.
func UserHome() (string, bool) {
	home, ok := userHomeAsSet()
	if !ok {
		return "", false
	}
	if !filepath.IsAbs(home) {
		return home, true
	}
	resolvedHome.Lock()
	defer resolvedHome.Unlock()
	if !resolvedHome.known || resolvedHome.asSet != home {
		resolvedHome.asSet, resolvedHome.resolved, resolvedHome.known = home, ResolveParentSteps(home), true
	}
	return resolvedHome.resolved, true
}

// resolvedHome is UserHome's last answer for an absolute home.
var resolvedHome struct {
	sync.Mutex
	known           bool
	asSet, resolved string
}

// userHomeAsSet is UserHome as the environment or the account database
// spells it.
func userHomeAsSet() (string, bool) {
	if runtime.GOOS == "windows" {
		if profile := os.Getenv("USERPROFILE"); profile != "" && filepath.IsAbs(profile) {
			return profile, true
		}
	}
	// Rust's `dirs::home_dir`: a non-empty `HOME`, then the account database.
	if home := os.Getenv("HOME"); home != "" {
		return home, true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, true
	}
	if account, err := user.Current(); err == nil && account.HomeDir != "" {
		return account.HomeDir, true
	}
	return "", false
}

// NeedsHome is whether an input requests home expansion. Named users are not
// supported.
func NeedsHome(path string) (bool, error) {
	return NeedsHomeForSSH(ThisMachineOS(), path)
}

// NeedsHomeForSSH is NeedsHome for a path on an SSH host running os, read by
// that host's separators whatever this controller is: a Windows host also
// takes `~\`, and on a POSIX host `\` is an ordinary character.
func NeedsHomeForSSH(os SshHostOs, path string) (bool, error) {
	separators := "/"
	if os.IsWindows() {
		separators = `/\`
	}
	first := path
	if end := strings.IndexAny(path, separators); end >= 0 {
		first = path[:end]
	}
	if first == "~" {
		return true, nil
	}
	if strings.HasPrefix(first, "~") {
		return false, RefusalUnusablef("Named-user paths are unsupported; use ~/ or an explicit path.")
	}
	return false, nil
}

// ExpandHome expands only a leading home component; leave all other
// components intact.
func ExpandHome(path string, home *string) (string, error) {
	needs, err := NeedsHome(path)
	if err != nil {
		return "", err
	}
	if !needs {
		return path, nil
	}
	if err := usableHome(home); err != nil {
		return "", err
	}
	components := pathComponents(path)[1:]
	// A Windows target's home joins with `\`, whatever this controller is.
	if IsWindowsAbsolute(*home) {
		rest := make([]string, 0, len(components))
		for _, component := range components {
			rest = append(rest, component.text)
		}
		return joinBelowHomeForSSH(SshHostOsWindows, *home, rest)
	}
	rest := ""
	for _, component := range components {
		rest = rustPathPush(rest, component.text)
	}
	return Join(*home, rest), nil
}

// ExpandHomeForSSH is ExpandHome for a path on an SSH host running os, read
// and joined by that host's separators (see NeedsHomeForSSH).
func ExpandHomeForSSH(os SshHostOs, path string, home *string) (string, error) {
	needs, err := NeedsHomeForSSH(os, path)
	if err != nil {
		return "", err
	}
	if !needs {
		return path, nil
	}
	if err := usableHome(home); err != nil {
		return "", err
	}
	return joinBelowHomeForSSH(os, *home, namedComponentsForSSH(os, path)[1:])
}

// joinBelowHomeForSSH joins the components after `~` onto home by os's
// separators. On Windows none may hold a `:`: JoinForSSH would let a drive
// (`~/D:/repo`) replace home, and a stream is no directory.
func joinBelowHomeForSSH(os SshHostOs, home string, rest []string) (string, error) {
	if len(rest) == 0 {
		return home, nil
	}
	if os.IsWindows() && slices.ContainsFunc(rest, func(component string) bool { return strings.Contains(component, ":") }) {
		return "", refuseDriveBelowHome()
	}
	return JoinForSSH(os, home, strings.Join(rest, "/")), nil
}

func refuseDriveBelowHome() error {
	return RefusalUnusablef("Path below ~ must not name a drive or alternate stream.")
}

func usableHome(home *string) error {
	if home == nil {
		return errors.New("Cannot expand ~: the home directory is unavailable.")
	}
	if !IsProjectAbsolute(*home) {
		return errors.New("Cannot expand ~: the home directory must be absolute.")
	}
	return nil
}

// ExpandLocal is ExpandHome with this user's home. It asks for the home only
// when path starts with `~`.
func ExpandLocal(path string) (string, error) {
	if needs, err := NeedsHome(path); err != nil || !needs {
		return ExpandHome(path, nil)
	}
	home, ok := UserHome()
	if !ok {
		return ExpandHome(path, nil)
	}
	return ExpandHome(path, &home)
}

// ValidateAbsoluteInput keeps target-specific validation after resolution,
// but rejects unsafe drafts early.
func ValidateAbsoluteInput(path string) error {
	// A drive or network path names a Windows target's directory; the target
	// checks it again once it is known (`ValidateBareProjectPath`).
	if !IsProjectAbsolute(path) {
		// Read by POSIX separators on every machine, so a draft with a
		// Windows target's `~\` takes the branch below on Windows too.
		needs, err := NeedsHomeForSSH(SshHostOsPosix, path)
		if err != nil {
			// `~\` names a Windows target's directory as well, read by that
			// target's separators.
			if windowsHome, _ := NeedsHomeForSSH(SshHostOsWindows, path); !windowsHome {
				return err
			}
			if HasParentDirForSSH(SshHostOsWindows, path) {
				return RefusalUnusablef("Path must not contain '..'.")
			}
			if strings.Contains(path, ":") {
				return refuseDriveBelowHome()
			}
			return nil
		}
		if !needs {
			return RefusalUnusablef("Enter an absolute path or a path starting with ~/.")
		}
	}
	for _, component := range pathComponents(path) {
		if component.kind == pathComponentParentDir {
			return RefusalUnusablef("Path must not contain '..'.")
		}
	}
	return nil
}

// FromGitBytes interprets one path exactly as Git emitted it in `-z` output.
//
// Git writes raw bytes, which are not UTF-8 on every filesystem, so the
// platform's own path encoding decides how they are read.
func FromGitBytes(raw []byte) (string, error) {
	if runtime.GOOS != "windows" {
		return string(raw), nil
	}
	if !utf8.Valid(raw) {
		return "", errors.New("Git path is not UTF-8")
	}
	return string(raw), nil
}

// RustOsStrDebug is Rust's Debug for an OsStr, and so a Path, on Unix: a
// quoted string with the valid UTF-8 escaped as str's Debug escapes it (a
// single quote is left as it is, as Rust 1.99.1 prints it) and each invalid
// byte as `\xNN`.
func RustOsStrDebug(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "\\x%02X", text[0])
		default:
			quoted := RustDebugString(text[:size])
			b.WriteString(quoted[1 : len(quoted)-1])
		}
		text = text[size:]
	}
	b.WriteByte('"')
	return b.String()
}
