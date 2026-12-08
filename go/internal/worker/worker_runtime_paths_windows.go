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
