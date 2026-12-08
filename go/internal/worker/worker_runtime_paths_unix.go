// Port of the Unix `std::env::split_paths` and `join_paths` that
// mj-worker/src/worker_runtime/tool_cache.rs relies on.

//go:build !windows

package worker

import (
	"fmt"
	"os"
	"strings"
)

// toolCacheSplitPaths is Rust's std::env::split_paths on Unix: every entry
// between separators, the empty ones included.
func toolCacheSplitPaths(path string) []string {
	return strings.Split(path, string(os.PathListSeparator))
}

// toolCacheJoinPaths is Rust's std::env::join_paths on Unix.
func toolCacheJoinPaths(entries []string) (string, error) {
	for _, entry := range entries {
		if strings.ContainsRune(entry, os.PathListSeparator) {
			return "", fmt.Errorf("path segment contains separator `%c`", os.PathListSeparator)
		}
	}
	return strings.Join(entries, string(os.PathListSeparator)), nil
}
