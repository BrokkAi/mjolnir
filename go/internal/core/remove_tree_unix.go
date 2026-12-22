// Port of the `cfg(unix)` parts of mj-core/src/remove_tree.rs.

//go:build unix

package core

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// RemoveDirAll removes path without relying on a streaming readdir.
//
// Entries are collected per directory before any of them is removed, so a
// filesystem whose directory offsets shift during deletion cannot make the
// walk skip an entry it has not seen. A missing path is already removed; a
// symlink is unlinked rather than followed; any other non-directory is
// refused as not a directory, matching Rust's std::fs::remove_dir_all.
func RemoveDirAll(path string) (RemoveOutcome, error) {
	return removeDirAllWith(path, collectTreeEntries)
}

// RemoveOwnedDirAllChecked removes a managed tree whose directories may
// have been made read-only. The same no-follow handles used for removal
// are used to restore their owner-write bit.
func RemoveOwnedDirAllChecked(path string) error {
	outcome, err := removeDirAllWith(path, func(directory *os.File) ([]treeSnapshotEntry, error) {
		entries, err := collectTreeEntries(directory)
		if err != nil || len(entries) == 0 {
			return entries, err
		}
		var stat unix.Stat_t
		fd := int(directory.Fd())
		if err := unix.Fstat(fd, &stat); err != nil {
			return nil, &os.PathError{Op: "stat", Path: directory.Name(), Err: err}
		}
		if stat.Uid == uint32(os.Geteuid()) && stat.Mode&0o200 == 0 {
			if err := unix.Fchmod(fd, uint32(stat.Mode&0o7777)|0o200); err != nil {
				return nil, &os.PathError{Op: "chmod", Path: directory.Name(), Err: err}
			}
		}
		return entries, nil
	})
	if err != nil {
		return err
	}
	return removeOutcomeChecked(outcome)
}

type treeEntryKind int

const (
	treeEntryDirectory treeEntryKind = iota
	treeEntrySymlink
	treeEntryFile
	treeEntryUnknown
)

type treeSnapshotEntry struct {
	name string
	kind treeEntryKind
}

// treeLister lists a directory once, with the types readdir reported.
type treeLister func(directory *os.File) ([]treeSnapshotEntry, error)

func collectTreeEntries(directory *os.File) ([]treeSnapshotEntry, error) {
	listing, err := reopenDir(directory, directory.Name())
	if err != nil {
		return nil, err
	}
	defer listing.Close() //nolint:errcheck // read-only handle
	entries, err := listing.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	snapshot := make([]treeSnapshotEntry, 0, len(entries))
	for _, entry := range entries {
		kind := treeEntryUnknown
		switch mode := entry.Type(); {
		case mode.IsDir():
			kind = treeEntryDirectory
		case mode&fs.ModeSymlink != 0:
			kind = treeEntrySymlink
		case mode.IsRegular():
			kind = treeEntryFile
			// FIFOs, sockets, and filesystems that report an unknown type
			// are resolved with one metadata call when they are removed.
		}
		snapshot = append(snapshot, treeSnapshotEntry{name: entry.Name(), kind: kind})
	}
	return snapshot, nil
}

func removeDirAllWith(path string, list treeLister) (RemoveOutcome, error) {
	directory, missing, leftovers, err := openTreeRoot(path)
	if err != nil {
		return RemoveOutcome{}, err
	}
	if missing {
		return RemoveOutcomeRemoved, nil
	}
	if leftovers {
		return removeOutcomeLeftovers(path), nil
	}
	outcome, err := removeOpenDirContents(directory, path, list)
	// Removing by path, not through the handle, needs only write and search
	// permission on the parent.
	directory.Close() //nolint:errcheck // read-only handle
	switch {
	case err == nil && outcome.IsRemoved():
		return removeTreeRootPath(path)
	case err == nil:
		return outcome, nil
	case errors.Is(err, fs.ErrPermission):
		// The directory may be empty but not searchable. The standard
		// remover could still unlink it from a writable, searchable parent;
		// try the same, and leave any non-empty tree for the next sweep.
		root, rootErr := removeTreeRootPath(path)
		if rootErr != nil {
			return RemoveOutcome{}, rootErr
		}
		if root.IsRemoved() {
			// The directory was empty and only its listing was refused.
			return RemoveOutcomeRemoved, nil
		}
		// The tree is still non-empty; keep the permission error so a
		// caller can make a read-only tree writable and retry.
		return RemoveOutcome{}, err
	}
	return RemoveOutcome{}, err
}

// RemoveEntryIn removes a file, symlink, or directory name below an
// already-open parent. Unlike RemoveDirAllIn, a non-directory entry is
// unlinked instead of being refused.
func RemoveEntryIn(parent *os.File, name string) (RemoveOutcome, error) {
	mode, err := lstatAt(parent, name)
	if errors.Is(err, fs.ErrNotExist) {
		return RemoveOutcomeRemoved, nil
	}
	if err != nil {
		return RemoveOutcome{}, err
	}
	if mode.IsDir() {
		return RemoveDirAllIn(parent, name)
	}
	if err := removeTreeEntryFile(parent, name); err != nil {
		return RemoveOutcome{}, err
	}
	return removedTreeChildOrLeftover(parent, name, name)
}

// RemoveDirAllIn removes name below an already-open parent, anchoring every
// step to that handle. This is for a background cleaner that must not
// re-resolve the parent's path after the caller validated it.
func RemoveDirAllIn(parent *os.File, name string) (RemoveOutcome, error) {
	return removeDirAllInWith(parent, name, collectTreeEntries)
}

func removeDirAllInWith(parent *os.File, name string, list treeLister) (RemoveOutcome, error) {
	mode, err := lstatAt(parent, name)
	if errors.Is(err, fs.ErrNotExist) {
		return RemoveOutcomeRemoved, nil
	}
	if err != nil {
		return RemoveOutcome{}, err
	}
	if mode&fs.ModeSymlink != 0 {
		if err := removeTreeEntryFile(parent, name); err != nil {
			return RemoveOutcome{}, err
		}
		return removedTreeChildOrLeftover(parent, name, name)
	}
	if !mode.IsDir() {
		return RemoveOutcome{}, removeTreeNotADirectory(name)
	}
	directory, err := openDirNoFollow(parent, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case err != nil && treeIsNotDirectory(err):
		if err := removeTreeEntryFile(parent, name); err != nil {
			return RemoveOutcome{}, err
		}
		return RemoveOutcomeRemoved, nil
	case err != nil:
		return RemoveOutcome{}, err
	}
	outcome, err := removeOpenDirContents(directory, name, list)
	directory.Close() //nolint:errcheck // read-only handle
	switch {
	case err == nil && outcome.IsRemoved():
		return removeTreeChildDir(parent, name, name)
	case err == nil:
		return outcome, nil
	case errors.Is(err, fs.ErrPermission):
		child, childErr := removeTreeChildDir(parent, name, name)
		if childErr != nil {
			return RemoveOutcome{}, childErr
		}
		if child.IsRemoved() {
			return RemoveOutcomeRemoved, nil
		}
		return RemoveOutcome{}, err
	}
	return RemoveOutcome{}, err
}

func removeTreeChildDir(parent *os.File, name, display string) (RemoveOutcome, error) {
	err := removeAt(parent, name, true)
	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
		return removedTreeChildOrLeftover(parent, name, display)
	case errors.Is(err, syscall.ENOTEMPTY):
		return removeOutcomeLeftovers(display), nil
	}
	return RemoveOutcome{}, err
}

func removedTreeChildOrLeftover(parent *os.File, name, display string) (RemoveOutcome, error) {
	_, err := lstatAt(parent, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case err == nil:
		return removeOutcomeLeftovers(display), nil
	}
	return RemoveOutcome{}, err
}

// openTreeRoot opens the tree root directly, without following a symlink in
// its last component and without opening (or listing) its parent. missing
// and leftovers report a root that a removed symlink left absent or
// occupied.
func openTreeRoot(path string) (directory *os.File, missing, leftovers bool, err error) {
	// Classify without opening: opening a FIFO or socket for reading would
	// block, and they are files to unlink rather than trees to walk.
	unlinkLink := func() (*os.File, bool, bool, error) {
		if err := removeTreePathFile(path); err != nil {
			return nil, false, false, err
		}
		outcome, err := removedTreeOrLeftover(path)
		if err != nil {
			return nil, false, false, err
		}
		return nil, outcome.IsRemoved(), outcome.IsLeftovers(), nil
	}
	info, statErr := os.Lstat(path)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		return nil, true, false, nil
	case statErr != nil:
		return nil, false, false, statErr
	case info.Mode()&fs.ModeSymlink != 0:
		return unlinkLink()
	case !info.IsDir():
		return nil, false, false, removeTreeNotADirectory(path)
	}
	file, openErr := OpenDirNoFollow(path)
	if openErr == nil {
		return file, false, false, nil
	}
	info, statErr = os.Lstat(path)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		return nil, true, false, nil
	case statErr != nil:
		return nil, false, false, statErr
	case info.Mode()&fs.ModeSymlink != 0:
		return unlinkLink()
	case !info.IsDir():
		return nil, false, false, removeTreeNotADirectory(path)
	}
	// A real directory that could not be opened (permissions, a busy
	// mount) is a real failure, not "already removed".
	return nil, false, false, openErr
}

// OpenDirNoFollow opens path as a directory without following a symlink in
// its last component. The returned handle can anchor later removals to this
// directory. The open itself requires a directory (O_DIRECTORY): a FIFO
// swapped in after a metadata check is then rejected instead of blocking a
// read-only open forever.
func OpenDirNoFollow(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close() //nolint:errcheck // read-only handle
		return nil, err
	}
	if !info.IsDir() {
		file.Close() //nolint:errcheck // read-only handle
		return nil, removeTreeNotADirectory(path)
	}
	return file, nil
}

func removeTreePathFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func removeTreeRootPath(path string) (RemoveOutcome, error) {
	err := unix.Rmdir(path)
	if err != nil {
		err = &os.PathError{Op: "rmdir", Path: path, Err: err}
	}
	switch {
	case err == nil:
		// A replacement may already occupy the name again.
		return removedTreeOrLeftover(path)
	case errors.Is(err, fs.ErrNotExist),
		// Entries appeared after our snapshot, or the name was replaced by a
		// non-directory: leave the path for the sweep.
		errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.ENOTDIR):
		_, statErr := os.Lstat(path)
		switch {
		case statErr == nil:
			return removeOutcomeLeftovers(path), nil
		case errors.Is(statErr, fs.ErrNotExist):
			return RemoveOutcomeRemoved, nil
		}
		return RemoveOutcome{}, err
	}
	// The caller emptied the tree but could not unlink it (for example a
	// parent without write permission). Preserve the real failure instead of
	// turning it into a "leftovers" result.
	return RemoveOutcome{}, err
}

func removedTreeOrLeftover(path string) (RemoveOutcome, error) {
	_, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case err == nil:
		return removeOutcomeLeftovers(path), nil
	}
	return RemoveOutcome{}, err
}

func removeOpenDirContents(directory *os.File, root string, list treeLister) (RemoveOutcome, error) {
	// The whole list, including the types reported by readdir, is taken
	// before the first removal. This keeps a shifting offset from hiding an
	// entry and avoids a metadata syscall for the common case.
	entries, err := list(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return RemoveOutcomeRemoved, nil
	}
	if err != nil {
		return RemoveOutcome{}, err
	}
	leftovers := false
	for _, entry := range entries {
		switch entry.kind {
		case treeEntryDirectory:
			outcome, err := removeTreeDirectoryEntry(directory, root, entry.name, list)
			if err != nil {
				return RemoveOutcome{}, err
			}
			leftovers = leftovers || outcome.IsLeftovers()
		case treeEntrySymlink, treeEntryFile:
			left, err := removeTreeEntryOrLeftover(directory, entry.name)
			if err != nil {
				return RemoveOutcome{}, err
			}
			leftovers = leftovers || left
		case treeEntryUnknown:
			mode, err := lstatAt(directory, entry.name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return RemoveOutcome{}, err
			}
			if mode.IsDir() {
				outcome, err := removeTreeDirectoryEntry(directory, root, entry.name, list)
				if err != nil {
					return RemoveOutcome{}, err
				}
				leftovers = leftovers || outcome.IsLeftovers()
			} else {
				left, err := removeTreeEntryOrLeftover(directory, entry.name)
				if err != nil {
					return RemoveOutcome{}, err
				}
				leftovers = leftovers || left
			}
		}
	}
	// A leftover subtree must not stop the rest of this directory from being
	// cleaned up. The parent cannot be removed while it remains, so report it
	// after visiting every sibling.
	if leftovers {
		return removeOutcomeLeftovers(root), nil
	}
	return RemoveOutcomeRemoved, nil
}

func removeTreeDirectoryEntry(directory *os.File, root, name string, list treeLister) (RemoveOutcome, error) {
	child, err := openDirNoFollow(directory, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case err != nil && treeIsNotDirectory(err):
		// A directory that changed into a file or symlink after the snapshot
		// is unlinked; the no-follow open never enters the link target.
		left, err := removeTreeEntryOrLeftover(directory, name)
		if err != nil {
			return RemoveOutcome{}, err
		}
		if left {
			return removeOutcomeLeftovers(root), nil
		}
		return RemoveOutcomeRemoved, nil
	case err != nil:
		return RemoveOutcome{}, err
	}
	outcome, err := removeOpenDirContents(child, root, list)
	child.Close() //nolint:errcheck // read-only handle
	switch {
	case err == nil && outcome.IsLeftovers():
		return outcome, nil
	case err != nil && errors.Is(err, fs.ErrPermission):
		// The child may be empty but not searchable; the parent handle can
		// still unlink it by name. Still non-empty: preserve the permission
		// error so cleanup can retry after making a read-only tree writable.
		removeErr := removeAt(directory, name, true)
		if removeErr == nil || errors.Is(removeErr, fs.ErrNotExist) {
			return RemoveOutcomeRemoved, nil
		}
		return RemoveOutcome{}, err
	case err != nil:
		return RemoveOutcome{}, err
	}
	removeErr := removeAt(directory, name, true)
	switch {
	case removeErr == nil, errors.Is(removeErr, fs.ErrNotExist):
		return RemoveOutcomeRemoved, nil
	case errors.Is(removeErr, syscall.ENOTEMPTY):
		return removeOutcomeLeftovers(root), nil
	}
	return RemoveOutcome{}, removeErr
}

// removeTreeEntryOrLeftover removes a non-directory entry, or reports it as
// a leftover if it became a directory after the snapshot. A cached file or
// symlink type can race with a writer that replaces it; that must not abort
// cleanup of later siblings.
func removeTreeEntryOrLeftover(directory *os.File, name string) (bool, error) {
	err := removeTreeEntryFile(directory, name)
	if err == nil {
		return false, nil
	}
	mode, statErr := lstatAt(directory, name)
	switch {
	case statErr == nil && mode.IsDir():
		return true, nil
	case errors.Is(statErr, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

func removeTreeEntryFile(directory *os.File, name string) error {
	if err := removeAt(directory, name, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func treeIsNotDirectory(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}
