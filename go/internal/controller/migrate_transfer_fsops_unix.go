// Port of the `#[cfg(unix)]` parts of mj-controller/src/migrate/transfer/fsops.rs.

//go:build unix

package controller

import (
	"os"
	"syscall"
)

// unixModeBits is the permission, setuid, setgid and sticky bits of a file,
// as `PermissionsExt::mode() & 0o7777` reads them.
func unixModeBits(metadata os.FileInfo, def uint32) uint32 {
	stat, ok := metadata.Sys().(*syscall.Stat_t)
	if !ok {
		return def
	}
	return uint32(stat.Mode) & 0o7777
}
