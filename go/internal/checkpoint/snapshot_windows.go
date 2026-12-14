//go:build windows

// Port of the Windows half of mj-checkpoint/src/snapshot.rs's
// hash_file_metadata.

package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"lukechampine.com/blake3"
)

// hashFileIdentity hashes the file's creation time as Rust's Debug prints a
// Windows SystemTime. Stable Rust has no Windows file-index accessor. Git's
// lockfile rename gives each occurrence a new creation timestamp with 100 ns
// precision.
func hashFileIdentity(identity *blake3.Hasher, metadata fs.FileInfo) error {
	attributes, ok := metadata.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return errors.New("file metadata has no creation time")
	}
	intervals := int64(attributes.CreationTime.HighDateTime)<<32 | int64(attributes.CreationTime.LowDateTime)
	identity.Write(fmt.Appendf(nil, "SystemTime { intervals: %d }", intervals))
	return nil
}

// openUntrackedFile opens path for reading.
func openUntrackedFile(path string) (*os.File, error) {
	return os.Open(path)
}

// hashOpenedFileMode hashes the open file's attributes, as Rust's
// MetadataExt::file_attributes gives them.
func hashOpenedFileMode(identity *blake3.Hasher, opened fs.FileInfo) error {
	attributes, ok := opened.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return errors.New("file metadata has no attributes")
	}
	mode := attributes.FileAttributes
	identity.Write([]byte{byte(mode >> 24), byte(mode >> 16), byte(mode >> 8), byte(mode)})
	return nil
}
