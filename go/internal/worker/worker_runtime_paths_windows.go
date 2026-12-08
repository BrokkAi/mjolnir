package worker

import (
	"fmt"
	"strings"
)

// Rust's Windows join_paths quotes entries containing a semicolon and
// rejects quotes, which cannot be represented in a PATH component.
func toolCacheJoinPaths(entries []string) (string, error) {
	parts := make([]string, len(entries))
	for i, entry := range entries {
		if strings.ContainsRune(entry, '"') {
			return "", fmt.Errorf("path segment contains quote")
		}
		if strings.ContainsRune(entry, ';') {
			entry = `"` + entry + `"`
		}
		parts[i] = entry
	}
	return strings.Join(parts, ";"), nil
}

// toolCacheSplitPaths is Rust's std::env::split_paths on Windows: entries
// separated by semicolons, where a double quote toggles a quoted run that may
// hold semicolons and is itself dropped.
func toolCacheSplitPaths(path string) []string {
	var entries []string
	var current strings.Builder
	quoted := false
	for _, character := range path {
		switch {
		case character == '"':
			quoted = !quoted
		case character == ';' && !quoted:
			entries = append(entries, current.String())
			current.Reset()
		default:
			current.WriteRune(character)
		}
	}
	return append(entries, current.String())
}
