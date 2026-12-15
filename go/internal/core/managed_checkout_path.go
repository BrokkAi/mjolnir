// Target-aware path rules for a managed checkout record.
//
// A managed checkout on this machine follows this controller's path rules,
// including case-insensitive component comparison on Windows. A checkout on
// an SSH host keeps the POSIX rules the record format has always used.

package core

import (
	"runtime"
	"strings"
)

func managedCheckoutTargetUsesWindows(target ManagedWorktreeTarget) bool {
	switch target.(type) {
	case ManagedWorktreeTargetLocal:
		return runtime.GOOS == "windows"
	case ManagedWorktreeTargetSsh:
		return false
	}
	return false
}

// managedCheckoutStripPrefix is Path::strip_prefix with the comparison rules
// of a managed checkout target. It returns the remaining component texts in
// path spelling.
func managedCheckoutStripPrefix(path, base string, windows bool) ([]string, bool) {
	parts := pathComponentsForOS(path, windows)
	prefix := pathComponentsForOS(base, windows)
	if len(prefix) > len(parts) {
		return nil, false
	}
	for index := range prefix {
		if !managedCheckoutComponentsEqual(parts[index], prefix[index], windows) {
			return nil, false
		}
	}
	rest := make([]string, 0, len(parts)-len(prefix))
	for _, component := range parts[len(prefix):] {
		rest = append(rest, component.text)
	}
	return rest, true
}

func managedCheckoutComponentsEqual(a, b pathComponent, windows bool) bool {
	if a.kind != b.kind {
		return false
	}
	if a.kind == pathComponentRootDir {
		return true
	}
	if windows {
		return strings.EqualFold(a.text, b.text)
	}
	return a.text == b.text
}

func managedCheckoutComponentsListEqual(a, b []pathComponent, windows bool) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if !managedCheckoutComponentsEqual(a[index], b[index], windows) {
			return false
		}
	}
	return true
}

func managedCheckoutPathEqual(a, b string, windows bool) bool {
	return managedCheckoutComponentsListEqual(pathComponentsForOS(a, windows), pathComponentsForOS(b, windows), windows)
}

// ManagedCheckoutPathStartsWith reports whether path is base or lies below it
// under the path rules of target.
func ManagedCheckoutPathStartsWith(target ManagedWorktreeTarget, path, base string) bool {
	_, ok := managedCheckoutStripPrefix(path, base, managedCheckoutTargetUsesWindows(target))
	return ok
}
