//go:build !windows

// Port of the Unix half of mj-checkpoint/src/snapshot.rs's
// hash_file_metadata.

package checkpoint

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"lukechampine.com/blake3"
)

// hashFileIdentity hashes the file's device and inode numbers.
func hashFileIdentity(identity *blake3.Hasher, metadata fs.FileInfo) error {
	stat, ok := metadata.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("file metadata has no device and inode numbers")
	}
	identity.Write(snapshotBigEndian64(uint64(stat.Dev)))
	identity.Write(snapshotBigEndian64(uint64(stat.Ino)))
	return nil
}

// openUntrackedFile opens path for reading without following a symlink or
// waiting on a special file.
func openUntrackedFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// hashOpenedFileMode hashes the open file's mode, as Rust's
// MetadataExt::mode gives it.
func hashOpenedFileMode(identity *blake3.Hasher, opened fs.FileInfo) error {
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("file metadata has no mode")
	}
	mode := uint32(stat.Mode)
	identity.Write([]byte{byte(mode >> 24), byte(mode >> 16), byte(mode >> 8), byte(mode)})
	return nil
}
