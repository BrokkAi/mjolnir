// Port of the Unix `IndexStamp::identity` of brokk-sessionwiki 0.34.30
// src/adapters/kimi.rs (macOS).

//go:build darwin

package brokksessionwiki

import (
	"os"
	"syscall"
)

// kimiFileIdentity is (device, inode, ctime seconds, ctime nanoseconds): an
// atomic replacement of the index changes it even when the length and mtime
// are preserved.
func kimiFileIdentity(_ string, info os.FileInfo) [4]int64 {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return [4]int64{}
	}
	return [4]int64{int64(stat.Dev), int64(stat.Ino), int64(stat.Ctimespec.Sec), int64(stat.Ctimespec.Nsec)}
}
