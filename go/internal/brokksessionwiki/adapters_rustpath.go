// Go-only: the few std::path::Path operations the Muse and OpenCode adapters
// rely on, with Rust's component-wise semantics.

package brokksessionwiki

import (
	"os"
	"runtime"
	"strings"
)

func isPathSeparator(c byte) bool {
	return c == '/' || (runtime.GOOS == "windows" && c == '\\')
}

// rustComponents is Path::components as text: a leading separator becomes the
// root component "/", empty and `.` components disappear (except a leading
// `.`), `..` stays.
func rustComponents(path string) []string {
	var components []string
	rest := path
	if rest != "" && isPathSeparator(rest[0]) {
		components = append(components, "/")
	}
	first := true
	for len(rest) > 0 {
		end := 0
		for end < len(rest) && !isPathSeparator(rest[end]) {
			end++
		}
		segment := rest[:end]
		switch {
		case segment == "":
		case segment == "." && (!first || len(components) > 0):
		default:
			components = append(components, segment)
		}
		if segment != "" {
			first = false
		}
		if end < len(rest) {
			rest = rest[end+1:]
		} else {
			rest = ""
		}
	}
	return components
}

// rustParentPath is Path::parent: the path without its last component. It is
// false for the root and for the empty path, and the empty path for a single
// relative component.
func rustParentPath(path string) (string, bool) {
	components := rustComponents(path)
	if len(components) == 0 {
		return "", false
	}
	if len(components) == 1 && components[0] == "/" {
		return "", false
	}
	rest := components[:len(components)-1]
	if len(rest) == 0 {
		return "", true
	}
	if rest[0] == "/" {
		return "/" + strings.Join(rest[1:], string(os.PathSeparator)), true
	}
	return strings.Join(rest, string(os.PathSeparator)), true
}

// rustJoinPath is Path::join: an absolute rel replaces base, anything else is
// appended after one separator. Nothing is cleaned.
func rustJoinPath(base, rel string) string {
	if rel != "" && isPathSeparator(rel[0]) {
		return rel
	}
	if base == "" {
		return rel
	}
	if isPathSeparator(base[len(base)-1]) {
		return base + rel
	}
	return base + string(os.PathSeparator) + rel
}

// rustComparePaths is Path's Ord: component by component, so `a/b` sorts
// before `a-b` although `/` sorts after `-` in a plain string comparison.
func rustComparePaths(a, b string) int {
	left, right := rustComponents(a), rustComponents(b)
	for i := 0; i < len(left) && i < len(right); i++ {
		if c := strings.Compare(left[i], right[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(left) < len(right):
		return -1
	case len(left) > len(right):
		return 1
	}
	return 0
}

// rustPathsEqual is Path's Eq: equal component lists.
func rustPathsEqual(a, b string) bool { return rustComparePaths(a, b) == 0 }
