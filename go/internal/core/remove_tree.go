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
	"io"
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
// (nil: never) before each entry and each batch of a directory listing, and
// returning ErrOperationCancelled once it answers true. A cancelled or failed
// removal leaves the rest of the tree in place, so calling it again removes
// what is left; a missing path is already removed, and nothing is ever
// created.
//
// path must name an entry of its own: "", ".", "..", a path ending in "." or
// ".." or a separator (which resolves a link), and a volume are refused with
// EINVAL before anything is touched. Each entry is first deleted on its own,
// as os.RemoveAll does, so a file, a link, a Windows junction or an empty
// directory goes in one call that needs no further access. Only a plain
// directory that is still there is entered, through an os.Root verified to be
// that directory (openVerifiedRoot), so no step reaches outside path. The
// first error stops the walk and names the full path.
func RemoveTreeUnless(path string, cancelled func() bool) error {
	if path == "" || os.IsPathSeparator(path[len(path)-1]) || filepath.Base(path) == "." || filepath.Base(path) == ".." ||
		filepath.Dir(path) == path || path == filepath.VolumeName(path) {
		return &fs.PathError{Op: "remove", Path: path, Err: syscall.EINVAL}
	}
	stop := func() error {
		if cancelled != nil && cancelled() {
			return ErrOperationCancelled
		}
		return nil
	}
	if err := stop(); err != nil {
		return err
	}
	return removeTreeEntry(treeEntry{
		path:   path,
		remove: func() error { return os.Remove(path) },
		lstat:  func() (fs.FileInfo, error) { return os.Lstat(path) },
		open:   func() (*os.Root, error) { return os.OpenRoot(path) },
	}, stop)
}

// treeEntry is one entry of a removal: by its path at the top, and through
// its parent's os.Root below. path is the full path, for errors.
type treeEntry struct {
	path   string
	remove func() error
	lstat  func() (fs.FileInfo, error)
	open   func() (*os.Root, error)
}

func removeTreeEntry(entry treeEntry, stop func() error) error {
	removeErr := entry.remove()
	if removeErr == nil || errors.Is(removeErr, fs.ErrNotExist) {
		return nil
	}
	info, err := entry.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode().Type() != fs.ModeDir {
		// Not a directory to empty: the deletion's own failure, such as a
		// file another process holds, is the answer.
		return rootEntryError(entry.path, removeErr)
	}
	root, err := openVerifiedRoot(info, entry.path, entry.open)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return rootEntryError(entry.path, err)
	}
	err = removeRootContents(root, stop)
	root.Close() //nolint:errcheck // read-only handle
	if err != nil {
		return err
	}
	if err := stop(); err != nil {
		return err
	}
	if err := entry.remove(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return rootEntryError(entry.path, err)
	}
	return nil
}

// openVerifiedRoot opens the directory info describes, at display. A link
// swapped in after the Lstat would make open reach another directory, so a
// root that is not the same file as info is refused; the next removal finds
// the link and unlinks it. (On Windows, os.Lstat records the identity only
// when SameFile asks, by opening the path without following a reparse point,
// so a link there never matches the directory open reached through it.) The
// owner write permission, or the Windows read-only attribute, is restored
// through the verified handle so the directory can be emptied and removed.
func openVerifiedRoot(info fs.FileInfo, display string, open func() (*os.Root, error)) (*os.Root, error) {
	root, err := open()
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	switch {
	case err != nil:
		err = fmt.Errorf("%s: %w", display, err)
	case !os.SameFile(info, opened):
		err = fmt.Errorf("cannot remove %s: it was replaced while it was being removed", display)
	case opened.Mode().Perm()&0o200 == 0:
		if chmodErr := root.Chmod(".", opened.Mode().Perm()|0o200); chmodErr != nil {
			err = fmt.Errorf("%s: %w", display, chmodErr)
		}
	}
	if err != nil {
		root.Close() //nolint:errcheck // read-only handle
		return nil, err
	}
	return root, nil
}

// removeRootContents empties directory. Its whole listing is taken before
// anything in it is removed (see the top of this file).
func removeRootContents(directory *os.Root, stop func() error) error {
	names, err := listRoot(directory, stop)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := stop(); err != nil {
			return err
		}
		err := removeTreeEntry(treeEntry{
			path:   filepath.Join(directory.Name(), name),
			remove: func() error { return directory.Remove(name) },
			lstat:  func() (fs.FileInfo, error) { return directory.Lstat(name) },
			open:   func() (*os.Root, error) { return directory.OpenRoot(name) },
		}, stop)
		if err != nil {
			return err
		}
	}
	return nil
}

// listRoot reads the names in directory in batches, asking stop between
// them. The batch is the one os.RemoveAll reads (reqSize in removeall_at.go).
func listRoot(directory *os.Root, stop func() error) ([]string, error) {
	listing, err := directory.Open(".")
	if err != nil {
		return nil, err
	}
	defer listing.Close() //nolint:errcheck // read-only handle
	var names []string
	for {
		if err := stop(); err != nil {
			return nil, err
		}
		batch, err := listing.Readdirnames(1024)
		names = append(names, batch...)
		switch {
		case errors.Is(err, io.EOF):
			return names, nil
		case err != nil:
			return nil, rootEntryError(directory.Name(), err)
		}
	}
}

// rootEntryError names an os.Root error by the entry's full path rather than
// relative to its directory.
func rootEntryError(full string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &fs.PathError{Op: pathErr.Op, Path: full, Err: pathErr.Err}
	}
	return err
}
