//go:build !unix

// Port of the cfg(not(unix)) half of mj-checkpoint/src/live_sync.rs's
// identity.

package checkpoint

import "io/fs"

// liveSyncIdentity is absent where files have no inode: every append log
// is then staged whole.
func liveSyncIdentity(metadata fs.FileInfo) *string { return nil }
