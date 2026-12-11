// The tests of mj-worker/src/exit_record.rs check a file's identity where
// the platform has one: the inode on Unix, the file index on Windows.

//go:build !unix && !windows

package worker

import "testing"

// exitRecordInode has no file identity to report here.
func exitRecordInode(*testing.T, string) (uint64, bool) { return 0, false }
