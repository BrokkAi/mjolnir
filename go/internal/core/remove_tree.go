// Port of mj-core/src/remove_tree.rs.
//
// Recursive directory removal that snapshots each directory before
// unlinking.
//
// A streaming recursive removal walks a directory with `readdir` and unlinks
// entries as it goes. On fuse-overlayfs, unlinking an entry can shift the
// offsets of the entries behind it; the walk then skips part of the tail,
// and the final `rmdir` fails with ENOTEMPTY even though the tree was
// quiescent (#1712). Collecting every name in a directory before removing
// any of them keeps the walk independent of that mutation.
//
// On Unix the walk is anchored to open directory handles and uses no-follow
// opens, so a directory swapped for a symlink while it runs cannot redirect
// deletion into the link target. It never lists a parent directory to remove
// a known child, so a writable, searchable parent that is not readable still
// works. Windows delegates to the standard remover, which already handles
// directory links, read-only files, and open handles natively. Removal is
// best effort by design: a directory that still has entries after the pass
// is reported as leftovers and kept for the next sweep, never treated as a
// reason to fail a committed operation.
//
// RemoveTreeUnless is the removal that a caller can stop partway through.

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// RemoveOutcome is what one recursive removal pass did: the path and
// everything below it is gone, or was already absent (Removed); or at least
// one entry below LeftoversPath survived, so the path remains (Leftovers).
type RemoveOutcome struct {
	leftovers     bool
	LeftoversPath string
}

// RemoveOutcomeRemoved is the outcome of a removal that left nothing.
var RemoveOutcomeRemoved = RemoveOutcome{}

// removeOutcomeLeftovers is the outcome of a removal that left path.
func removeOutcomeLeftovers(path string) RemoveOutcome {
	return RemoveOutcome{leftovers: true, LeftoversPath: path}
}

func (o RemoveOutcome) IsRemoved() bool   { return !o.leftovers }
func (o RemoveOutcome) IsLeftovers() bool { return o.leftovers }

// removeTreeError is an io::Error of a given kind with its own message: the
// message is what it displays, and errors.Is sees the errno of its kind.
type removeTreeError struct {
	message string
	kind    syscall.Errno
}

func (e *removeTreeError) Error() string { return e.message }
func (e *removeTreeError) Unwrap() error { return e.kind }

func removeTreeNotADirectory(path string) error {
	return &removeTreeError{message: fmt.Sprintf("%s is not a directory", path), kind: syscall.ENOTDIR}
}

// RemoveDirAllChecked is RemoveDirAll, but a leftover tree is an error.
//
// Use this where the tree must be gone before the caller continues, such as
// a staging directory that is about to be replaced. Cleanup and garbage
// collection use RemoveDirAll and leave leftovers for the next sweep.
func RemoveDirAllChecked(path string) error {
	outcome, err := RemoveDirAll(path)
	if err != nil {
		return err
	}
	return removeOutcomeChecked(outcome)
}

func removeOutcomeChecked(outcome RemoveOutcome) error {
	if outcome.IsLeftovers() {
		return &removeTreeError{
			message: fmt.Sprintf("%s still has entries after removal", outcome.LeftoversPath),
			kind:    syscall.ENOTEMPTY,
		}
	}
	return nil
}

// RemoveTreeUnless removes path and everything below it, asking cancelled
// (nil: never) before each entry and returning ErrOperationCancelled once it
// answers true. A cancelled or failed removal leaves the rest of the tree in
// place, so calling it again removes what is left; a missing path is already
// removed, and nothing is ever created.
//
// path is removed as an entry of its parent directory, and each directory is
// entered through an os.Root, so no step can reach outside path. Only a plain
// directory is entered: a symlink, a Windows junction or other reparse point
// (ModeIrregular), or a file is removed by name. A directory without owner
// write permission (on Windows, the read-only attribute) gets it back before
// it is emptied, and the os.Root removal on Windows ignores the read-only
// attribute, as os.RemoveAll does. The first error stops the walk and names
// the full path.
func RemoveTreeUnless(path string, cancelled func() bool) error {
	stop := func() error {
		if cancelled != nil && cancelled() {
			return ErrOperationCancelled
		}
		return nil
	}
	path = filepath.Clean(path)
	parentPath, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("cannot remove %s: it is not an entry of a parent directory", path)
	}
	if err := stop(); err != nil {
		return err
	}
	parent, err := os.OpenRoot(filepath.Clean(parentPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close() //nolint:errcheck // read-only handle
	return removeRootEntry(parent, name, stop)
}

// removeRootEntry removes name below directory and, for a plain directory,
// everything below it.
func removeRootEntry(directory *os.Root, name string, stop func() error) error {
	info, err := directory.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return rootEntryError(directory, name, err)
	}
	if info.Mode().Type() == fs.ModeDir {
		if perm := info.Mode().Perm(); perm&0o200 == 0 {
			if err := directory.Chmod(name, perm|0o200); err != nil {
				return rootEntryError(directory, name, err)
			}
		}
		child, err := directory.OpenRoot(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return rootEntryError(directory, name, err)
		}
		err = removeRootContents(child, stop)
		child.Close() //nolint:errcheck // read-only handle
		if err != nil {
			return err
		}
		if err := stop(); err != nil {
			return err
		}
	}
	if err := directory.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return rootEntryError(directory, name, err)
	}
	return nil
}

// removeRootContents empties directory, listing it whole before removing
// anything (see the top of this file).
func removeRootContents(directory *os.Root, stop func() error) error {
	listing, err := directory.Open(".")
	if err != nil {
		return err
	}
	entries, err := listing.ReadDir(-1)
	listing.Close() //nolint:errcheck // read-only handle
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := stop(); err != nil {
			return err
		}
		if err := removeRootEntry(directory, entry.Name(), stop); err != nil {
			return err
		}
	}
	return nil
}

// rootEntryError names name by its full path rather than relative to
// directory.
func rootEntryError(directory *os.Root, name string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &fs.PathError{Op: pathErr.Op, Path: filepath.Join(directory.Name(), name), Err: pathErr.Err}
	}
	return fmt.Errorf("%s: %w", filepath.Join(directory.Name(), name), err)
}
