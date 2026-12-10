//go:build !unix && !windows

// Port of the cfg(not(unix)) half of mj-checkpoint/src/live_sync.rs's
// identity.

package checkpoint

import (
	"io/fs"
	"os"
)

// liveSyncIdentity is absent where files have no inode: every append log
// is then staged whole.
func liveSyncIdentity(_ *os.File, metadata fs.FileInfo) *string { return nil }
