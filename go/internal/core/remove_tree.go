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

package core

import (
	"fmt"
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
