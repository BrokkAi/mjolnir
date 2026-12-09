//go:build !linux

package worker

// ensureGitAdminDirs is Linux-only: bubblewrap, which materializes missing
// read-only paths as empty files, runs nowhere else.
func ensureGitAdminDirs(string, ...string) {}
