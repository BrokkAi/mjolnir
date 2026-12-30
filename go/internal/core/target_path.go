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
	"strconv"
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

// ProjectFileName is ProjectFileNameForSSH for a path whose target is not
// known: one Windows reads as absolute is taken for a Windows path, which a
// POSIX path such as `//srv/x` can also be. Where the target is known, use
// ProjectFileNameForSSH.
func ProjectFileName(path string) (string, bool) {
	if IsAbsoluteForSSH(SshHostOsWindows, path) {
		return ProjectFileNameForSSH(SshHostOsWindows, path)
	}
	// Absolute POSIX project paths keep literal backslashes even on
	// Windows. Relative input (such as a draft) follows host rules.
	if strings.HasPrefix(path, "/") {
		return ProjectFileNameForSSH(SshHostOsPosix, path)
	}
	return pathFileName(path)
}

// ProjectFileNameForSSH is the final name of a project path on a machine
// running os, as Path::file_name reads it there. A Windows path splits on both
// `/` and `\` on every controller, and a POSIX one keeps `\` in its names. A
// root has no name, except that a network share's root is named by its share
// (`share` for `\\server\share\`, also spelled `\\?\UNC\server\share\`).
func ProjectFileNameForSSH(os SshHostOs, path string) (string, bool) {
	components := pathComponentsForOS(path, os.IsWindows())
	if name, ok := lastFileName(components); ok {
		return name, true
	}
	// Only a root ends in a prefix or a root separator.
	if len(components) == 0 || components[len(components)-1].kind > pathComponentRootDir {
		return "", false
	}
	name, _, ok := windowsShare(components[0])
	return name, ok
}

// ProjectParentForSSH is the parent of a project path on a machine running
// os, as Path::parent reads it there. A parent that is a root keeps its
// separator: the parent of `D:/.git` is `D:/`, of `\\?\C:\x` is `\\?\C:\`, of
// `\\.\C:\x` is `\\.\C:\` and of `\\?\Volume{…}\x` is `\\?\Volume{…}\`. Only
// an ordinary network share's root is spelled as the share: the parent of
// `\\server\share\x` is `\\server\share`. A root has no parent.
func ProjectParentForSSH(os SshHostOs, path string) (string, bool) {
	components := pathComponentsForOS(path, os.IsWindows())
	parent, ok := componentsParent(path, components)
	if ok && len(components) == 3 && components[1].kind == pathComponentRootDir {
		if _, ordinary, share := windowsShare(components[0]); share && ordinary {
			parent = path[:components[0].end]
		}
	}
	return parent, ok
}

// windowsShare is the name of the network share a Windows volume component
// names, and whether the volume spells it ordinarily (`\\server\share`)
// rather than verbatim (`\\?\UNC\server\share`). ok is false for any other
// component, including a drive, device or volume GUID.
func windowsShare(component pathComponent) (name string, ordinary, ok bool) {
	if component.kind != pathComponentPrefix {
		return "", false, false
	}
	share, ok := WindowsDriveOrSharePath(component.text)
	if !ok || !strings.HasPrefix(share, `\\`) {
		return "", false, false
	}
	return share[strings.LastIndexByte(share, '\\')+1:], share == component.text, true
}

// IsProjectAbsolute is IsAbsoluteOnHostOrTarget, or an absolute Windows path
// (drive, network or verbatim): for the paths of a project whose target is not
// known, which may live on a Windows SSH target whatever this controller is.
// Where the target is known, use IsAbsoluteForSSH.
func IsProjectAbsolute(path string) bool {
	return IsAbsoluteOnHostOrTarget(path) || windowsPathIsAbsolute(path)
}

// windowsVolumeNameLen follows Go's Windows filepath volume rules without
// using the controller's operating system. It does not clean components.
func windowsVolumeNameLen(path string) int {
	separator := func(c byte) bool { return c == '/' || c == '\\' }
	prefix := func(path, want string) bool {
		if len(path) < len(want) {
			return false
		}
		for i := range want {
			if separator(want[i]) {
				if !separator(path[i]) {
					return false
				}
			} else if !strings.EqualFold(path[i:i+1], want[i:i+1]) {
				return false
			}
		}
		return len(path) == len(want) || separator(path[len(want)])
	}
	uncLen := func(start int) int {
		count := 0
		for i := start; i < len(path); i++ {
			if separator(path[i]) {
				count++
				if count == 2 {
					return i
				}
			}
		}
		return len(path)
	}
	valid := func(length int) int {
		for _, part := range strings.FieldsFunc(path[:length], func(r rune) bool { return r == '/' || r == '\\' }) {
			if part == ".." {
				return 0
			}
		}
		return length
	}
	switch {
	case len(path) >= 2 && path[1] == ':':
		return 2
	case len(path) == 0 || !separator(path[0]):
		return 0
	case prefix(path, `\\.`) || prefix(path, `\\?`) || prefix(path, `\??`):
		if len(path) == 3 {
			return 3
		}
		if prefix(path[4:], `UNC`) {
			return valid(uncLen(8))
		}
		for i := 4; i < len(path); i++ {
			if separator(path[i]) {
				return valid(i)
			}
		}
		return valid(len(path))
	case len(path) >= 2 && separator(path[1]):
		return valid(uncLen(2))
	default:
		return 0
	}
}

// WindowsPathWithoutVerbatimPrefix gives a drive or UNC name its ordinary
// spelling for comparison or display. Keep the original path for filesystem
// operations. Other device namespaces have no ordinary spelling.
func WindowsPathWithoutVerbatimPrefix(path string) string {
	rest, ok := strings.CutPrefix(path, `\\?\`)
	if !ok {
		return path
	}
	if len(rest) >= 2 && rest[1] == ':' && isSSHASCIILetter(rest[0]) && (len(rest) == 2 || rest[2] == '\\') {
		return rest
	}
	if len(rest) > 4 && strings.EqualFold(rest[:4], `UNC\`) {
		server, share, _ := strings.Cut(rest[4:], `\`)
		if server != "" && share != "" && share[0] != '\\' {
			return `\\` + rest[4:]
		}
	}
	return path
}

// IsWindowsVerbatimFilesystemPath recognizes an extended drive or UNC path
// whose components can be joined without reinterpreting raw slashes or dots.
func IsWindowsVerbatimFilesystemPath(path string) bool {
	ordinary := WindowsPathWithoutVerbatimPrefix(path)
	if ordinary == path || len(ordinary) == 2 || strings.Contains(path, "/") {
		return false
	}
	for name := range strings.SplitSeq(path, `\`) {
		if name == "." || name == ".." {
			return false
		}
	}
	return true
}

// IsWindowsAbsolute is whether `path` starts at a drive root of a Windows
// target (`C:\` or `C:/`), whatever this controller's operating system is.
func IsWindowsAbsolute(path string) bool {
	return len(path) >= 3 &&
		(path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z') &&
		path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

func windowsPathIsAbsolute(path string) bool {
	volume := windowsVolumeNameLen(path)
	if volume == 0 {
		return false
	}
	if len(path) >= 2 && isPathSeparatorForOS(path[0], true) && isPathSeparatorForOS(path[1], true) {
		return true
	}
	return len(path) > volume && isPathSeparatorForOS(path[volume], true)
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

// IsAbsoluteForSSH is IsAbsolute for a target of the given operating system:
// whether that machine reads path as absolute. On Windows that is every path
// Windows reads so, including a network, verbatim or device path; it refuses a
// drive-relative `C:x` and a path that starts at the current drive's root. On
// POSIX `\` is an ordinary character, also when this controller is Windows.
// Where the path must name a project directory, use IsFilesystemPathForSSH.
func IsAbsoluteForSSH(os SshHostOs, path string) bool {
	switch os {
	case SshHostOsPosix:
		return strings.HasPrefix(path, "/")
	case SshHostOsWindows:
		return windowsPathIsAbsolute(path)
	}
	panic("unclassified SSH host os " + string(os))
}

// IsFilesystemPathForSSH is whether path is absolute and on a drive or share
// of a machine running os, so that it can name a project directory there. On
// POSIX that is IsAbsoluteForSSH. On Windows it is WindowsDriveOrSharePath.
func IsFilesystemPathForSSH(os SshHostOs, path string) bool {
	if os == SshHostOsWindows {
		_, ok := WindowsDriveOrSharePath(path)
		return ok
	}
	return IsAbsoluteForSSH(os, path)
}

// WindowsDriveOrSharePath recognizes a Windows path on a drive (`C:\x`,
// `C:/x`) or below a network share (`\\server\share\x`, `//server/share/x`),
// also spelled verbatim (`\\?\C:\x`, `\\?\UNC\server\share\x`), and returns its
// ordinary spelling with `\`. ok is false for any other path, including a device
// namespace (`\\.\pipe\x`), a volume GUID path (`\\?\Volume{…}\x`) and an
// incomplete network name (`\\`, `\\server`), which Windows reads as absolute.
func WindowsDriveOrSharePath(path string) (ordinary string, ok bool) {
	if !windowsPathIsAbsolute(path) {
		return "", false
	}
	ordinary = WindowsPathWithoutVerbatimPrefix(TextForSSH(SshHostOsWindows, path))
	if IsWindowsAbsolute(ordinary) {
		return ordinary, true
	}
	rest, network := strings.CutPrefix(ordinary, `\\`)
	server, share, _ := strings.Cut(rest, `\`)
	if network && server != "" && server != "." && server != "?" && share != "" && share[0] != '\\' {
		return ordinary, true
	}
	return "", false
}

// TextForSSH is Text for a target of the given operating system: a Windows
// target spells every path with `\`.
func TextForSSH(os SshHostOs, path string) string {
	switch os {
	case SshHostOsPosix:
		return path
	case SshHostOsWindows:
		return strings.ReplaceAll(path, "/", `\`)
	}
	panic("unclassified SSH host os " + string(os))
}

// WritablePathForSSH reads one writable_paths entry for a machine running os;
// ok is false for one that names no directory there. An absolute path is
// returned as written. For one that starts with `~/`, belowHome is true and
// path is relative to the login's home: it is built from its components, so it
// is never empty and no later reader can take it for an absolute path.
func WritablePathForSSH(os SshHostOs, entry string) (path string, belowHome, ok bool) {
	if HasParentDirForSSH(os, entry) {
		return "", false, false
	}
	rest, belowHome := cutHomeForSSH(os, entry)
	if !belowHome {
		return entry, false, IsAbsoluteForSSH(os, entry)
	}
	path, ok = pathBelowHomeForSSH(os, rest)
	return path, ok, ok
}

// WorkspacePrefixForSSH reads the workspace_prefix of a machine running os. ok
// is false for one that names no directory of its own there: a root, the home
// directory itself, a path with `..`, or on Windows a path below home with a
// `:` or a root without a drive. An absolute path is returned without trailing
// separators. Any other path, with or without a leading `~/`, is below the
// login's home and is returned relative to it, where ssh and scp start. That
// path goes to programs as an argument, so one whose first name would read as
// an option or as home itself starts with `./`.
func WorkspacePrefixForSSH(os SshHostOs, prefix string) (path string, ok bool) {
	if strings.ContainsRune(prefix, 0) || HasParentDirForSSH(os, prefix) {
		return "", false
	}
	separators, belowRoot := "/", prefix
	if os.IsWindows() {
		separators = `/\`
	}
	if !workspacePrefixIsAbsolute(os, prefix) {
		rest, belowHome := cutHomeForSSH(os, prefix)
		if !belowHome && (prefix == "~" || strings.IndexAny(prefix, separators) == 0) {
			return "", false
		}
		path, ok = pathBelowHomeForSSH(os, rest)
		if strings.HasPrefix(path, "-") || strings.HasPrefix(path, "~") {
			path = "./" + path
		}
		return path, ok
	}
	if os.IsWindows() {
		belowRoot = prefix[len(`C:\`):]
	}
	if len(namedComponentsForSSH(os, belowRoot)) == 0 {
		return "", false
	}
	return strings.TrimRight(prefix, separators), true
}

// workspacePrefixIsAbsolute is whether a workspace prefix is an absolute path
// that WorkspacePrefixForSSH keeps as written: on Windows a drive path only,
// because it slices off the drive root. A network or verbatim prefix is read
// as a path below home and refused there.
func workspacePrefixIsAbsolute(os SshHostOs, prefix string) bool {
	if os.IsWindows() {
		return IsWindowsAbsolute(prefix)
	}
	return IsAbsoluteForSSH(os, prefix)
}

// cutHomeForSSH is what follows a leading `~/` in target text, and whether
// there is one. Windows also spells it `~\`.
func cutHomeForSSH(os SshHostOs, path string) (rest string, belowHome bool) {
	rest, belowHome = strings.CutPrefix(path, "~/")
	if !belowHome && os.IsWindows() {
		rest, belowHome = strings.CutPrefix(path, `~\`)
	}
	return rest, belowHome
}

// pathBelowHomeForSSH builds a path relative to the login's home from the
// components of rest, so the result cannot be read as an absolute path. ok is
// false when rest names home itself, or on Windows a drive or a file stream.
// The caller has refused `..`.
func pathBelowHomeForSSH(os SshHostOs, rest string) (path string, ok bool) {
	components := namedComponentsForSSH(os, rest)
	if len(components) == 0 || os.IsWindows() && strings.Contains(rest, ":") {
		return "", false
	}
	return strings.Join(components, "/"), true
}

// namedComponentsForSSH is ComponentsForSSH without `.` components.
func namedComponentsForSSH(os SshHostOs, path string) []string {
	return slices.DeleteFunc(ComponentsForSSH(os, path), func(component string) bool { return component == "." })
}

// ComponentsForSSH splits a target path without discarding dot components.
// Empty components from roots and repeated separators are omitted.
func ComponentsForSSH(os SshHostOs, path string) []string {
	switch os {
	case SshHostOsPosix:
		return strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	case SshHostOsWindows:
		return strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	default:
		panic("unclassified SSH host os " + string(os))
	}
}

// ParentForSSH returns the target-side parent using the target's separators.
func ParentForSSH(os SshHostOs, target string) string {
	if os == SshHostOsPosix {
		trimmed := strings.TrimRight(target, "/")
		if trimmed == "" {
			if target != "" {
				return "/"
			}
			return "."
		}
		i := strings.LastIndexByte(trimmed, '/')
		if i < 0 {
			return "."
		}
		if i == 0 {
			return "/"
		}
		return trimmed[:i]
	}
	if os != SshHostOsWindows {
		panic("unclassified SSH host os " + string(os))
	}
	text := TextForSSH(os, target)
	root := windowsTargetRootLength(text)
	trimmed := strings.TrimRight(text, `\`)
	if root > 0 && len(trimmed) <= root {
		return text[:root]
	}
	if trimmed == "" {
		if text != "" {
			return `\`
		}
		return "."
	}
	i := strings.LastIndexByte(trimmed, '\\')
	if i < 0 {
		return "."
	}
	if i < root {
		return text[:root]
	}
	return trimmed[:i]
}

// windowsTargetRootLength is the length of the root of a Windows path: its
// volume (windowsVolumeNameLen) and the separator after it, if any. It does
// not clean any path component.
func windowsTargetRootLength(text string) int {
	root := windowsVolumeNameLen(text)
	if root < len(text) && isPathSeparatorForOS(text[root], true) {
		root++
	}
	return root
}

// StripPrefixForSSH returns a target-relative suffix. Windows comparison is
// spelling-exact and normalizes separators only, so it cannot widen access.
func StripPrefixForSSH(os SshHostOs, target, base string) (string, bool) {
	if os == SshHostOsPosix {
		original := base
		base = strings.TrimRight(base, "/")
		if base == "" {
			if original != "" {
				suffix, ok := strings.CutPrefix(target, "/")
				return suffix, ok
			}
			return target, true
		}
		if target == base {
			return "", true
		}
		suffix, ok := strings.CutPrefix(target, base+"/")
		return suffix, ok
	}
	if os != SshHostOsWindows {
		panic("unclassified SSH host os " + string(os))
	}
	target = TextForSSH(os, target)
	base = strings.TrimRight(TextForSSH(os, base), `\`)
	if target == base {
		return "", true
	}
	if base == "" || !strings.HasPrefix(target, base+`\`) {
		return "", false
	}
	return strings.ReplaceAll(target[len(base)+1:], `\`, "/"), true
}

// JoinForSSH is Join for a target of the given operating system. A Windows
// target joins with `\`, and a `relative` absolute there (IsAbsoluteForSSH:
// a drive, network, verbatim or device path) replaces the base.
func JoinForSSH(os SshHostOs, base, relative string) string {
	switch os {
	case SshHostOsPosix:
		if strings.HasPrefix(relative, "/") {
			return relative
		}
		if base != "" && !strings.HasSuffix(base, "/") {
			base += "/"
		}
		return base + relative
	case SshHostOsWindows:
		relative = TextForSSH(os, relative)
		if windowsPathIsAbsolute(relative) {
			return relative
		}
		joined := TextForSSH(os, base)
		if joined != "" && relative != "" && !strings.HasSuffix(joined, `\`) {
			joined += `\`
		}
		return joined + relative
	}
	panic("unclassified SSH host os " + string(os))
}

// ResolveChildDirectoryForSSH folds a borrowed child's working directory using
// the target machine's component rules without cleaning dot components.
func ResolveChildDirectoryForSSH(os SshHostOs, base, relative string) string {
	if os != SshHostOsWindows {
		return JoinForSSH(os, base, relative)
	}
	joined := base
	if !windowsPathIsAbsolute(base) {
		joined = TextForSSH(os, base)
	}
	for _, component := range pathComponentsForOS(relative, true) {
		joined = rustPathPushForOS(joined, component.text, true)
	}
	return joined
}

// Normalize is `path` with `.` removed and `..` resolved lexically, without
// touching the filesystem. A `..` at the root is dropped, as the OS does; a
// leading `..` of a relative path is kept. Use it before comparing target
// paths, so that `/cache/../outside` is not taken for a path under `/cache`.
func Normalize(path string) string {
	var kept []pathComponent
	for _, component := range pathComponents(path) {
		switch component.kind {
		case pathComponentCurDir:
		case pathComponentParentDir:
			last := len(kept) - 1
			switch {
			case last >= 0 && kept[last].kind == pathComponentNormal:
				kept = kept[:last]
			case last >= 0 && (kept[last].kind == pathComponentRootDir || kept[last].kind == pathComponentPrefix):
			default:
				kept = append(kept, component)
			}
		default:
			kept = append(kept, component)
		}
	}
	if runtime.GOOS == "windows" && !filepath.IsAbs(path) {
		// A target path keeps POSIX separators on a Windows controller, as
		// in Join: a cache directory on a Linux host must not come back as
		// `/srv/mbx-cache\targets` (#1293).
		normalized := ""
		for _, component := range kept {
			switch {
			case component.kind == pathComponentRootDir:
				normalized += "/"
			case normalized != "" && !strings.HasSuffix(normalized, "/"):
				normalized += "/" + component.text
			default:
				normalized += component.text
			}
		}
		return normalized
	}
	normalized := ""
	for _, component := range kept {
		normalized = rustPathPush(normalized, component.text)
	}
	return normalized
}

// IsWithin is whether `path` lies at or below `base`, compared lexically
// after Normalize.
func IsWithin(path, base string) bool {
	return pathStartsWith(Normalize(path), Normalize(base))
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
// comes first and both separators count.
func pathComponents(path string) []pathComponent {
	var components []pathComponent
	position := 0
	if runtime.GOOS == "windows" {
		if volume := filepath.VolumeName(path); volume != "" {
			components = append(components, pathComponent{kind: pathComponentPrefix, text: volume, start: 0, end: len(volume)})
			position = len(volume)
		}
	}
	hasRoot := position < len(path) && isPathSeparator(path[position])
	if hasRoot {
		components = append(components, pathComponent{kind: pathComponentRootDir, text: path[position : position+1], start: position, end: position + 1})
		position++
	}
	first := true
	for position <= len(path) {
		end := position
		for end < len(path) && !isPathSeparator(path[end]) {
			end++
		}
		part := path[position:end]
		switch {
		case part == "":
		case part == ".":
			// Only a relative path without a prefix keeps a leading `.`.
			if first && len(components) == 0 {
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

func isPathSeparatorForOS(b byte, windows bool) bool {
	return b == '/' || (windows && b == '\\')
}

// pathComponentsForOS applies the same component rules to a target path.
func pathComponentsForOS(path string, windows bool) []pathComponent {
	var components []pathComponent
	position := 0
	if windows {
		length := windowsVolumeNameLen(path)
		if length != 0 {
			volume := strings.ReplaceAll(path[:length], "/", `\`)
			components = append(components, pathComponent{kind: pathComponentPrefix, text: volume, start: 0, end: length})
			position = length
		}
	}
	hasRoot := position < len(path) && isPathSeparatorForOS(path[position], windows)
	if hasRoot {
		components = append(components, pathComponent{kind: pathComponentRootDir, text: path[position : position+1], start: position, end: position + 1})
		position++
	}
	first := true
	for position <= len(path) {
		end := position
		for end < len(path) && !isPathSeparatorForOS(path[end], windows) {
			end++
		}
		part := path[position:end]
		switch {
		case part == "":
		case part == ".":
			if first && len(components) == 0 {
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
	if runtime.GOOS == "windows" {
		if filepath.IsAbs(part) || filepath.VolumeName(part) != "" {
			return part
		}
		if part != "" && isPathSeparator(part[0]) {
			return rootedOnVolume(filepath.VolumeName(base), part)
		}
		if base != "" && !isPathSeparator(base[len(base)-1]) {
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

func rustPathPushForOS(base, part string, windows bool) string {
	if windows {
		if windowsPathIsAbsolute(part) || windowsVolumeNameLen(part) != 0 {
			return part
		}
		if part != "" && isPathSeparatorForOS(part[0], true) {
			return rootedOnVolume(strings.ReplaceAll(base[:windowsVolumeNameLen(base)], "/", `\`), part)
		}
		if base != "" && !isPathSeparatorForOS(base[len(base)-1], true) {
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

// rootedOnVolume puts the rooted `part` on a Windows `volume`. Windows takes a
// verbatim `\\?\` path as written, where `/` does not separate, so what follows
// that prefix is written with `\`.
func rootedOnVolume(volume, part string) string {
	if strings.HasPrefix(volume, `\\?\`) {
		part = strings.ReplaceAll(part, "/", `\`)
	}
	return volume + part
}

// pathParent is Rust's `Path::parent`: the text before the last component,
// or false for a path that ends in its root or prefix, or is empty.
func pathParent(path string) (string, bool) {
	return componentsParent(path, pathComponents(path))
}

// componentsParent is pathParent of path split into components.
func componentsParent(path string, components []pathComponent) (string, bool) {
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
	return lastFileName(pathComponents(path))
}

func lastFileName(components []pathComponent) (string, bool) {
	if len(components) == 0 || components[len(components)-1].kind != pathComponentNormal {
		return "", false
	}
	return components[len(components)-1].text, true
}

// canonicalWindowsPrefix preserves verbatim spelling while normalizing
// separators in other Windows prefixes. Disk letters compare case-insensitively.
func canonicalWindowsPrefix(prefix string) (bool, string) {
	verbatim := strings.HasPrefix(prefix, `\\?\`)
	if !verbatim {
		prefix = strings.ReplaceAll(prefix, "/", `\`)
	}
	drive := 0
	if verbatim {
		drive = 4
	}
	if len(prefix) == drive+2 && prefix[drive+1] == ':' {
		letter := prefix[drive]
		if letter >= 'a' && letter <= 'z' {
			prefix = prefix[:drive] + string(letter-'a'+'A') + prefix[drive+1:]
		}
	}
	return verbatim, prefix
}

// comparePaths is Rust's `Path` ordering, which compares by component.
// Paths that compare 0 are what Rust's `Path ==` calls equal: a trailing or
// repeated separator, or an inner `.`, does not make two paths differ.
func comparePaths(a, b string) int {
	left, right := comparisonComponents(a), comparisonComponents(b)
	for i := 0; i < len(left) && i < len(right); i++ {
		if order := compareComponents(left[i], right[i]); order != 0 {
			return order
		}
	}
	return len(left) - len(right)
}

// HostPathKey identifies the equivalence class used by HostPathEqual.
func HostPathKey(path string) string {
	var key strings.Builder
	for _, component := range comparisonComponents(path) {
		value := component.text
		if component.kind == pathComponentRootDir {
			value = ""
		} else if runtime.GOOS == "windows" && component.kind == pathComponentPrefix {
			verbatim, canonical := canonicalWindowsPrefix(value)
			value = strconv.FormatBool(verbatim) + ":" + canonical
		}
		key.WriteString(strconv.Itoa(int(component.kind)))
		key.WriteByte(':')
		key.WriteString(strconv.Itoa(len(value)))
		key.WriteByte(':')
		key.WriteString(value)
	}
	return key.String()
}

// comparisonComponents is pathComponents for comparing paths. A UNC or
// device prefix (`\\server\share`, `\\.\COM1`) is a root of its own, so
// one written without a separator after it gets the root it implies, and
// `\\server\share` equals `\\server\share\` (#1909). A drive (`C:`) is
// relative to that drive's current directory, and a verbatim `\\?\` path
// is taken as written, so neither gains a root.
func comparisonComponents(path string) []pathComponent {
	components := pathComponents(path)
	if runtime.GOOS != "windows" || len(components) == 0 || components[0].kind != pathComponentPrefix {
		return components
	}
	prefix := components[0].text
	implicitRoot := len(prefix) > 2 && isPathSeparator(prefix[0]) && isPathSeparator(prefix[1]) &&
		!strings.HasPrefix(prefix, `\\?\`)
	if !implicitRoot || (len(components) > 1 && components[1].kind == pathComponentRootDir) {
		return components
	}
	root := pathComponent{kind: pathComponentRootDir, start: components[0].end, end: components[0].end}
	return append([]pathComponent{components[0], root}, components[1:]...)
}

// compareComponents orders two components at the same position: by kind,
// then by text, with Windows prefixes compared in their canonical spelling
// and every root equal to every other.
func compareComponents(left, right pathComponent) int {
	if left.kind != right.kind {
		return int(left.kind) - int(right.kind)
	}
	if left.kind == pathComponentRootDir {
		return 0
	}
	a, b := left.text, right.text
	if runtime.GOOS == "windows" && left.kind == pathComponentPrefix {
		av, an := canonicalWindowsPrefix(a)
		bv, bn := canonicalWindowsPrefix(b)
		if av != bv {
			if av {
				return -1
			}
			return 1
		}
		a, b = an, bn
	}
	return strings.Compare(a, b)
}

// ComparePaths is Rust's `Path` ordering for callers outside this package
// (a BTreeMap<PathBuf, _> iterates in this order): negative, zero or positive
// as a sorts before, equal to or after b.
func ComparePaths(a, b string) int { return comparePaths(a, b) }

// pathStripPrefix is Rust's `Path::strip_prefix`: the rest of `path`, as it
// is spelled there, after the components of `base`; false when `base` is not
// a component prefix of `path`.
func pathStripPrefix(path, base string) (string, bool) {
	if !pathStartsWith(path, base) {
		return "", false
	}
	left, prefix := comparisonComponents(path), len(comparisonComponents(base))
	if prefix == len(left) {
		return "", true
	}
	return path[left[prefix].start:], true
}

// pathStartsWith is Rust's `Path::starts_with`: whether `base` is a
// component prefix of `path`. Components compare as comparePaths compares
// them, so a path is within every spelling of a base it equals.
func pathStartsWith(path, base string) bool {
	left, right := comparisonComponents(path), comparisonComponents(base)
	if len(right) > len(left) {
		return false
	}
	for i := range right {
		if compareComponents(left[i], right[i]) != 0 {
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
