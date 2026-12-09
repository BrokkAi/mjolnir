// Port of mj-core/src/target_path.rs.

// Paths on the machine a session runs on.
//
// Every session target is a POSIX machine: a Linux container, an SSH or EC2
// host, or this machine when it is Unix (a Windows controller runs no local
// sessions). The controller keeps those paths as strings like its own, but
// they mean POSIX paths on every controller. On Windows, filepath.IsAbs
// requires a drive or UNC prefix and joining inserts `\`, so neither may
// decide or render a target path; these functions do.

package core

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// IsAbsolute is whether `path` starts at the POSIX root of its target. On
// Unix this is filepath.IsAbs.
func IsAbsolute(path string) bool {
	if runtime.GOOS != "windows" {
		return strings.HasPrefix(path, "/")
	}
	// Rust's first component is RootDir only without a drive or UNC prefix.
	return filepath.VolumeName(path) == "" && (strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\`))
}

// ValidateHostBare validates the recorded root of an SSH host's data layout
// and a session id.
func ValidateHostBare(dataRoot, sessionID string) error {
	components := pathComponents(dataRoot)
	hasParent, hasNormal := false, false
	for _, component := range components {
		switch component.kind {
		case pathComponentParentDir:
			hasParent = true
		case pathComponentNormal:
			hasNormal = true
		default:
		}
	}
	if !IsAbsolute(dataRoot) || hasParent || !hasNormal {
		return errors.New("invalid host-bare data root")
	}
	parts := pathComponents(sessionID)
	if len(parts) != 1 || parts[0].kind != pathComponentNormal {
		return errors.New("invalid host-bare session id")
	}
	return nil
}

// IsAbsoluteOnHostOrTarget is whether `path` is absolute on this controller
// or on a session target. For records and drafts that may name either side,
// such as a mount source on a local or an SSH container host; the side that
// uses the path checks it again. A drive path is not one on a POSIX
// controller: a POSIX container mount source or cache directory must stay a
// POSIX path on every controller (see IsProjectAbsolute).
func IsAbsoluteOnHostOrTarget(path string) bool {
	return filepath.IsAbs(path) || IsAbsolute(path)
}

// ProjectFileName is the final name of a project path. A drive path splits on
// both `/` and `\` on every controller, where Path::file_name would not on a
// POSIX one; a drive root has none.
func ProjectFileName(path string) (string, bool) {
	if !IsWindowsAbsolute(path) {
		return pathFileName(path)
	}
	trimmed := strings.TrimRight(path, `/\`)
	cut := strings.LastIndexAny(trimmed, `/\`)
	if cut < 0 || len(trimmed) <= 2 {
		return "", false
	}
	return trimmed[cut+1:], true
}

// ProjectParent is the parent of a project path. A drive path is cut at its
// last `/` or `\` on every controller and keeps its root: the parent of
// `D:/.git` is `D:/`, and a drive root has no parent.
func ProjectParent(path string) (string, bool) {
	if !IsWindowsAbsolute(path) {
		return pathParent(path)
	}
	trimmed := strings.TrimRight(path, `/\`)
	if len(trimmed) <= 2 {
		return "", false
	}
	cut := strings.LastIndexAny(trimmed, `/\`)
	if cut < 0 {
		return "", false
	}
	prefix := trimmed[:cut]
	if len(prefix) == 2 {
		// `D:` alone is not a root: keep the separator.
		return trimmed[:cut+1], true
	}
	return prefix, true
}

// IsProjectAbsolute is IsAbsoluteOnHostOrTarget, or a Windows drive path: for
// the paths of a project, which may live on a Windows SSH target whatever
// this controller is.
func IsProjectAbsolute(path string) bool {
	return IsAbsoluteOnHostOrTarget(path) || IsWindowsAbsolute(path)
}

// IsWindowsAbsolute is whether `path` starts at a drive root of a Windows
// target (`C:\` or `C:/`), whatever this controller's operating system is.
func IsWindowsAbsolute(path string) bool {
	return len(path) >= 3 &&
		(path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z') &&
		path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

// HasParentDirForSSH is whether `path` has a `..` component when read as
// target text. A Windows target takes both `/` and `\` as separators, so
// both split here on every controller; a POSIX path keeps `\` as an ordinary
// file name character.
func HasParentDirForSSH(os SshHostOs, path string) bool {
	// The text is split rather than read as components, which would also
	// split on `\` when this controller is Windows.
	var parts []string
	switch os {
	case SshHostOsPosix:
		parts = strings.Split(path, "/")
	case SshHostOsWindows:
		parts = strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	}
	return slices.Contains(parts, "..")
}

// IsAbsoluteForSSH is IsAbsolute for a target of the given operating system.
func IsAbsoluteForSSH(os SshHostOs, path string) bool {
	switch os {
	case SshHostOsPosix:
		return IsAbsolute(path)
	case SshHostOsWindows:
		return IsWindowsAbsolute(path)
	}
	panic("unclassified SSH host os " + string(os))
}

// TextForSSH is Text for a target of the given operating system: a Windows
// target spells every path with `\`.
func TextForSSH(os SshHostOs, path string) string {
	switch os {
	case SshHostOsPosix:
		return Text(path)
	case SshHostOsWindows:
		return strings.ReplaceAll(path, "/", `\`)
	}
	panic("unclassified SSH host os " + string(os))
}

// JoinForSSH is Join for a target of the given operating system. A Windows
// target joins with `\`, and an absolute `relative` replaces the base.
func JoinForSSH(os SshHostOs, base, relative string) string {
	switch os {
	case SshHostOsPosix:
		return Join(base, relative)
	case SshHostOsWindows:
		relative = TextForSSH(os, relative)
		if IsWindowsAbsolute(relative) {
			return relative
		}
		joined := TextForSSH(os, base)
		for _, part := range strings.Split(relative, `\`) {
			if part == "" || part == "." {
				continue
			}
			if joined != "" && !strings.HasSuffix(joined, `\`) {
				joined += `\`
			}
			joined += part
		}
		return joined
	}
	panic("unclassified SSH host os " + string(os))
}

// Normalize is `path` with `.` removed and `..` resolved lexically, without
// touching the filesystem. A `..` at the root is dropped, as the OS does; a
// leading `..` of a relative path is kept. Use it before comparing target
// paths, so that `/cache/../outside` is not taken for a path under `/cache`.
func Normalize(path string) string {
	return normalizeForOS(path, runtime.GOOS == "windows")
}

func normalizeForOS(path string, windows bool) string {
	normalized := ""
	for _, component := range pathComponentsForOS(path, windows) {
		switch component.kind {
		case pathComponentCurDir:
		case pathComponentParentDir:
			existing := pathComponentsForOS(normalized, windows)
			if len(existing) == 0 {
				normalized = rustPathPushForOS(normalized, "..", windows)
				continue
			}
			switch existing[len(existing)-1].kind {
			case pathComponentNormal:
				normalized, _ = pathParentForOS(normalized, windows)
			case pathComponentRootDir, pathComponentPrefix:
			default:
				normalized = rustPathPushForOS(normalized, "..", windows)
			}
		default:
			normalized = rustPathPushForOS(normalized, component.text, windows)
		}
	}
	return normalized
}

// IsWithin is whether `path` lies at or below `base`, compared lexically
// after Normalize.
func IsWithin(path, base string) bool {
	return isWithinForOS(path, base, runtime.GOOS == "windows")
}

func isWithinForOS(path, base string, windows bool) bool {
	return pathStartsWithForOS(normalizeForOS(path, windows), normalizeForOS(base, windows), windows)
}

// Join joins `relative` onto `base`. When `base` is a target path, absolute
// or relative to the target user's home (as SSH and EC2 worker roots are),
// the result keeps POSIX separators on a Windows controller too, so it reads
// the same wherever it is shown or sent. Only a base this controller would
// call absolute, with a Windows drive or UNC prefix, is joined as a host
// path. Like Rust's Path::join, it does not clean the result.
func Join(base string, relative string) string {
	if runtime.GOOS != "windows" {
		return rustPathPush(base, relative)
	}
	if filepath.IsAbs(base) {
		// Pushed part by part: `relative` is often Git's `/`-separated text,
		// and a verbatim `\\?\` base would keep a `/` as a file name
		// character.
		joined := base
		for _, component := range pathComponents(relative) {
			joined = rustPathPush(joined, component.text)
		}
		return joined
	}
	// As with Path::join, an absolute `relative` replaces the base.
	if IsAbsolute(relative) {
		return Text(relative)
	}
	joined := Text(base)
	for _, component := range pathComponents(relative) {
		if joined != "" && !strings.HasSuffix(joined, "/") {
			joined += "/"
		}
		joined += component.text
	}
	return joined
}

// Text is the POSIX text of a target path, for an argv element or a remote
// command. A path with a Windows drive or UNC prefix is this controller's
// own, as in Join, and keeps its spelling.
func Text(path string) string {
	// Only Windows joins components with `\`; on POSIX a backslash is an
	// ordinary file name character and must survive.
	if runtime.GOOS == "windows" && !filepath.IsAbs(path) {
		return strings.ReplaceAll(path, `\`, "/")
	}
	return path
}

// The helpers below reproduce Rust std::path semantics on path text, so
// ported code decides and renders paths exactly as the Rust build does.

// pathComponentKind is Rust's `std::path::Component` variant, in its derived
// order.
type pathComponentKind int

const (
	pathComponentPrefix pathComponentKind = iota
	pathComponentRootDir
	pathComponentCurDir
	pathComponentParentDir
	pathComponentNormal
)

// pathComponent is one Rust path component and its byte span in the text.
type pathComponent struct {
	kind       pathComponentKind
	text       string
	start, end int
}

func isPathSeparator(b byte) bool {
	return b == '/' || (runtime.GOOS == "windows" && b == '\\')
}

// pathComponents is Rust's `Path::components`: repeated separators and `.`
// after the first component are dropped, a leading `.` of a relative path is
// kept as CurDir, and `..` is ParentDir. On Windows a drive or UNC prefix
// comes first; verbatim bodies preserve dots and treat only backslash as a separator.
func pathComponents(path string) []pathComponent {
	return pathComponentsForOS(path, runtime.GOOS == "windows")
}

// windowsPrefix describes Rust's Windows Prefix variants in their derived order.
// Parsing is independent of the host OS so the same rules can be tested on Unix.
type windowsPathPrefix struct {
	length, kind  int
	first, second string
}

func windowsPrefix(path string) windowsPathPrefix {
	sep := func(b byte) bool { return b == '/' || b == '\\' }
	drive := func(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }
	disk := func(b byte) string {
		if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		return string(b)
	}
	part := func(start int, verbatim bool) (string, int) {
		end := start
		for end < len(path) && !(path[end] == '\\' || (!verbatim && path[end] == '/')) {
			end++
		}
		return path[start:end], end
	}
	if len(path) >= 2 && drive(path[0]) && path[1] == ':' {
		return windowsPathPrefix{2, 5, disk(path[0]), ""}
	}
	if len(path) < 2 || !sep(path[0]) || !sep(path[1]) {
		return windowsPathPrefix{}
	}
	if strings.HasPrefix(path, `\\?\`) {
		if len(path) >= 8 && path[4:7] == "UNC" && sep(path[7]) {
			server, end := part(8, true)
			share := ""
			if end < len(path) {
				share, _ = part(end+1, true)
			}
			n := 8 + len(server)
			if share != "" {
				n += 1 + len(share)
			}
			return windowsPathPrefix{n, 1, server, share}
		}
		if len(path) >= 6 && drive(path[4]) && path[5] == ':' && (len(path) == 6 || sep(path[6])) {
			return windowsPathPrefix{6, 2, disk(path[4]), ""}
		}
		name, end := part(4, true)
		return windowsPathPrefix{end, 0, name, ""}
	}
	if len(path) >= 4 && path[2] == '.' && sep(path[3]) {
		name, end := part(4, false)
		return windowsPathPrefix{end, 3, name, ""}
	}
	server, end := part(2, false)
	if server == "" || end == len(path) {
		return windowsPathPrefix{}
	}
	share, end := part(end+1, false)
	if share == "" {
		return windowsPathPrefix{}
	}
	return windowsPathPrefix{end, 4, server, share}
}

func pathComponentsForOS(path string, windows bool) []pathComponent {
	verbatim := windows && strings.HasPrefix(path, `\\?\`)
	separator := func(b byte) bool { return b == '/' && !verbatim || windows && b == '\\' }
	var components []pathComponent
	position := 0
	if windows {
		if n := windowsPrefix(path).length; n != 0 {
			components = append(components, pathComponent{kind: pathComponentPrefix, text: path[:n], start: 0, end: n})
			position = n
		}
	}
	hasRoot := position < len(path) && (path[position] == '/' || windows && path[position] == '\\')
	if hasRoot {
		components = append(components, pathComponent{kind: pathComponentRootDir, text: path[position : position+1], start: position, end: position + 1})
		position++
	} else if windows && position > 2 && !verbatim {
		// Non-verbatim UNC and device prefixes have an implicit root.
		components = append(components, pathComponent{kind: pathComponentRootDir, text: `\`, start: position, end: position})
	}
	first := true
	for position <= len(path) {
		end := position
		for end < len(path) && !separator(path[end]) {
			end++
		}
		part := path[position:end]
		switch {
		case part == "":
		case part == ".":
			// Verbatim paths retain every dot; other paths retain only a leading dot.
			if verbatim || (first && len(components) == 0) {
				components = append(components, pathComponent{kind: pathComponentCurDir, text: part, start: position, end: end})
			}
		case part == "..":
			components = append(components, pathComponent{kind: pathComponentParentDir, text: part, start: position, end: end})
		default:
			components = append(components, pathComponent{kind: pathComponentNormal, text: part, start: position, end: end})
		}
		first = false
		position = end + 1
	}
	return components
}

// rustPathPush is Rust's `PathBuf::push` (and so `Path::join`): an absolute
// part replaces the base, otherwise a separator is added unless the base is
// empty or already ends in one. It does not clean the result.
func rustPathPush(base, part string) string {
	return rustPathPushForOS(base, part, runtime.GOOS == "windows")
}

func rustPathPushForOS(base, part string, windows bool) string {
	if windows {
		if windowsPrefix(part).length != 0 {
			return part
		}
		if strings.HasPrefix(base, `\\?\`) && part != "" {
			buf := pathComponentsForOS(base, true)
			for _, c := range pathComponentsForOS(part, true) {
				switch c.kind {
				case pathComponentRootDir:
					buf = append(buf[:1], c)
				case pathComponentCurDir:
				case pathComponentParentDir:
					if len(buf) > 0 && buf[len(buf)-1].kind == pathComponentNormal {
						buf = buf[:len(buf)-1]
					}
				default:
					buf = append(buf, c)
				}
			}
			var res strings.Builder
			needSep := false
			for _, c := range buf {
				if needSep && c.kind != pathComponentRootDir {
					res.WriteByte('\\')
				}
				if c.kind == pathComponentRootDir {
					res.WriteByte('\\')
				} else {
					res.WriteString(c.text)
				}
				switch c.kind {
				case pathComponentRootDir:
					needSep = false
				case pathComponentPrefix:
					needSep = windowsPrefix(c.text).kind != 5 && len(c.text) > 0
				default:
					needSep = true
				}
			}
			return res.String()
		}
		if part != "" && (part[0] == '/' || part[0] == '\\') {
			return base[:windowsPrefix(base).length] + part
		}
		if base != "" && base[len(base)-1] != '/' && base[len(base)-1] != '\\' {
			base += `\`
		}
		return base + part
	}
	if strings.HasPrefix(part, "/") {
		return part
	}
	if base != "" && !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + part
}

// pathParent is Rust's `Path::parent`: the text before the last component,
// or false for a path that ends in its root or prefix, or is empty.
func pathParent(path string) (string, bool) {
	return pathParentForOS(path, runtime.GOOS == "windows")
}

func pathParentForOS(path string, windows bool) (string, bool) {
	components := pathComponentsForOS(path, windows)
	if len(components) == 0 {
		return "", false
	}
	last := components[len(components)-1]
	if last.kind == pathComponentPrefix || last.kind == pathComponentRootDir {
		return "", false
	}
	if len(components) == 1 {
		return "", true
	}
	return path[:components[len(components)-2].end], true
}

// pathFileName is Rust's `Path::file_name`: the last component when it is a
// normal name.
func pathFileName(path string) (string, bool) {
	components := pathComponents(path)
	if len(components) == 0 || components[len(components)-1].kind != pathComponentNormal {
		return "", false
	}
	return components[len(components)-1].text, true
}

// comparePaths is Rust's `Path` ordering, which compares by component.
// Paths that compare 0 are what Rust's `Path ==` calls equal: a trailing or
// repeated separator, or an inner `.`, does not make two paths differ.
func comparePaths(a, b string) int {
	return comparePathsForOS(a, b, runtime.GOOS == "windows")
}

func comparePathComponent(left, right pathComponent, windows bool) int {
	if left.kind != right.kind {
		return int(left.kind) - int(right.kind)
	}
	if left.kind == pathComponentRootDir {
		return 0
	}
	if windows && left.kind == pathComponentPrefix {
		a, b := windowsPrefix(left.text), windowsPrefix(right.text)
		if a.kind != b.kind {
			return a.kind - b.kind
		}
		if order := strings.Compare(a.first, b.first); order != 0 {
			return order
		}
		return strings.Compare(a.second, b.second)
	}
	return strings.Compare(left.text, right.text)
}

func comparePathsForOS(a, b string, windows bool) int {
	left, right := pathComponentsForOS(a, windows), pathComponentsForOS(b, windows)
	for i := 0; i < len(left) && i < len(right); i++ {
		if order := comparePathComponent(left[i], right[i], windows); order != 0 {
			return order
		}
	}
	return len(left) - len(right)
}

// ComparePaths is Rust's `Path` ordering for callers outside this package
// (a BTreeMap<PathBuf, _> iterates in this order): negative, zero or positive
// as a sorts before, equal to or after b.
func ComparePaths(a, b string) int { return comparePaths(a, b) }

// pathStripPrefix is Rust's `Path::strip_prefix`: the rest of `path`, as it
// is spelled there, after the components of `base`; false when `base` is not
// a component prefix of `path`.
func pathStripPrefix(path, base string) (string, bool) {
	return pathStripPrefixForOS(path, base, runtime.GOOS == "windows")
}

func pathStripPrefixForOS(path, base string, windows bool) (string, bool) {
	if !pathStartsWithForOS(path, base, windows) {
		return "", false
	}
	left, prefix := pathComponentsForOS(path, windows), len(pathComponentsForOS(base, windows))
	if prefix == len(left) {
		return "", true
	}
	return path[left[prefix].start:], true
}

// pathStartsWith is Rust's `Path::starts_with`: whether `base` is a
// component prefix of `path`.
func pathStartsWith(path, base string) bool {
	return pathStartsWithForOS(path, base, runtime.GOOS == "windows")
}

func pathStartsWithForOS(path, base string, windows bool) bool {
	left, right := pathComponentsForOS(path, windows), pathComponentsForOS(base, windows)
	if len(right) > len(left) {
		return false
	}
	for i := range right {
		if comparePathComponent(left[i], right[i], windows) != 0 {
			return false
		}
	}
	return true
}

// HostPathParent is Rust's `Path::parent` on this host's path rules.
func HostPathParent(path string) (string, bool) { return pathParent(path) }

// HostPathFileName is Rust's `Path::file_name` on this host's path rules.
func HostPathFileName(path string) (string, bool) { return pathFileName(path) }

// HostPathEqual is Rust's `Path ==`: equal component by component.
func HostPathEqual(a, b string) bool { return comparePaths(a, b) == 0 }

// HostPathSingleNormal is the name when Rust's `Path::components` of path
// is exactly one normal component (a bare file name).
func HostPathSingleNormal(path string) (string, bool) {
	components := pathComponents(path)
	if len(components) != 1 || components[0].kind != pathComponentNormal {
		return "", false
	}
	return components[0].text, true
}
