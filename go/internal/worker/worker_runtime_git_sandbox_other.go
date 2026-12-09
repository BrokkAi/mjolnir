//go:build !linux

package worker

// sandboxMaterializesMissingReadOnly is false off Linux: sandboxes such as
// macOS Seatbelt deny paths in-kernel without creating host placeholder files.
const sandboxMaterializesMissingReadOnly = false

// ensureGitAdminDirs is Linux-only: bubblewrap, which materializes missing
// read-only paths as empty files, runs nowhere else.
func ensureGitAdminDirs(string, ...string) {}
