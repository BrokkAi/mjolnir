// Port of mj-worker/src/acp/antigravity_tasks.rs: the Unix file identity.

//go:build unix

package worker

import (
	"os"
	"syscall"
)

// antigravitySummaryIdentity is the summary database's device and inode.
func antigravitySummaryIdentity(meta os.FileInfo) [2]uint64 {
	stat, ok := meta.Sys().(*syscall.Stat_t)
	if !ok {
		return [2]uint64{}
	}
	return [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}
}
