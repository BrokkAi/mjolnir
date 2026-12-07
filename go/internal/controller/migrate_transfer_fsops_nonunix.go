// Port of the `#[cfg(not(unix))]` `unix_mode` of mj-controller/src/migrate/transfer/fsops.rs.

//go:build !unix

package controller

import "os"

// unixModeBits is the default where the platform has no Unix mode.
func unixModeBits(metadata os.FileInfo, def uint32) uint32 {
	return def
}
