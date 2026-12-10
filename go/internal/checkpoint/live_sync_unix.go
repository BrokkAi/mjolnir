//go:build unix

// Port of the cfg(unix) half of mj-checkpoint/src/live_sync.rs's identity.

package checkpoint

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// liveSyncIdentity is the file's device and inode numbers, which change when
// the file is replaced. Absent when the metadata has neither.
func liveSyncIdentity(_ *os.File, metadata fs.FileInfo) *string {
	stat, ok := metadata.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	identity := fmt.Sprintf("%d:%d", uint64(stat.Dev), uint64(stat.Ino))
	return &identity
}
