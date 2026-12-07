// Port of mj-controller/src/migrate/transfer/fsops.rs.

// Filesystem helpers shared by the receiver's staging and publication code.

package controller

import (
	"os"
)

func symlinkMetadataOpt(path string) (os.FileInfo, error) {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs symlink_metadata_opt")
}

func fsopsExists(path string) (bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs exists")
}

// Remove a file, symlink or directory tree. A missing path is already
// removed. A read-only directory inside the tree (mode 0555, say) is made
// owner-writable first, so a tree this program made can always be removed.
func removePath(path string) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs remove_path")
}

func makeTreeOwnerWritable(path string) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs make_tree_owner_writable")
}

// `root/rel`, with every ancestor below `root` a real directory. An incoming
// symlink that is later named as a parent must never redirect a write to a
// path outside `root`, so a non-directory ancestor is replaced, not followed.
// With `create` false a missing or non-directory ancestor yields `None`.
func resolveInScope(root string, rel string, create bool) (string, bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs resolve_in_scope")
}

type publishMode int

const (
	// Rename into place; the source disappears.
	publishModeMove publishMode = iota
	// Leave the source so the publication can be repeated from it.
	publishModeCopy
)

// Put `src` at `dst`. Directories that exist on both sides are merged;
// anything else at `dst` is replaced. A missing `src` was already published.
func publishEntry(src string, dst string, mode publishMode) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs publish_entry")
}

// Create one directory that only its owner can enter, so a private directory
// is never visible with the default mode while its contents are placed. The
// real mode is applied once it is filled. Fails with `AlreadyExists` atomically.
func createDirOwnerOnly(dst string) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs create_dir_owner_only")
}

func collision(dst string, errorArg error) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs collision")
}

// Install `src` at `dst` only if nothing is there: the creation itself is the
// existence check, so an entry that appears concurrently is never replaced or
// merged into. `on_created` runs right after the entry at `dst` exists and
// before anything else is placed, so the caller can record that it owns it. A
// directory is created empty, recorded, and then filled.
func publishEntryNoReplace(src string, dst string, mode publishMode, onCreated func() error) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs publish_entry_no_replace")
}

func copyFileCreateNew(src string, dst string, source os.FileInfo) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs copy_file_create_new")
}

// Copy beside `dst` under a temporary name, then rename, so `dst` is either
// absent or complete.
func copyTreeIntoPlace(src string, dst string) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs copy_tree_into_place")
}

func copyTree(src string, dst string) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs copy_tree")
}

func syncDirectory(path string) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs sync_directory")
}

func setUnixMode(path string, mode uint32) error {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs set_unix_mode")
}

// Bytes available to this user on the filesystem holding `path`, or its
// nearest existing ancestor. `None` where the platform gives no answer.
func availableBytes(path string) (uint64, bool) {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs available_bytes")
}

func mtimeNs(metadata os.FileInfo) int64 {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs mtime_ns")
}

func unixMode(metadata os.FileInfo, def uint32) uint32 {
	panic("unported: mj-controller/src/migrate/transfer/fsops.rs unix_mode")
}
