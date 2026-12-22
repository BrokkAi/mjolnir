// Port of the cfg(unix) tests in mj-core/src/remove_tree.rs.

//go:build unix

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func removeTreeWrite(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
}

func removeTreeExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// removeTreeMust unwraps a removal result, failing the test on an error.
func removeTreeMust(t *testing.T) func(RemoveOutcome, error) RemoveOutcome {
	t.Helper()
	return func(outcome RemoveOutcome, err error) RemoveOutcome {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return outcome
	}
}

// Hard-won: #1712: fuse-overlayfs shifted readdir offsets when the same
// walk unlinked entries, so remove_dir_all skipped the tail and its final
// rmdir returned ENOTEMPTY.
func TestRemovalSnapshotsEachDirectoryOnceBeforeUnlinkingAnyEntry(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	for index := range 32 {
		removeTreeWrite(t, filepath.Join(root, fmt.Sprintf("note-%d.md", index)))
	}
	removeTreeWrite(t, filepath.Join(root, "nested/child.md"))
	calls := 0
	list := func(directory *os.File) ([]treeSnapshotEntry, error) {
		calls++
		names, err := collectTreeEntries(directory)
		if err != nil {
			return nil, err
		}
		// Emulate fuse-overlayfs re-listing a mutated directory: entries
		// behind an unlinked one move down and are no longer returned.
		if calls > 2 {
			names = names[:len(names)/2]
		}
		return names, nil
	}
	if outcome := removeTreeMust(t)(removeDirAllWith(root, list)); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if removeTreeExists(root) {
		t.Fatal("the tree survived")
	}
	if calls != 2 {
		t.Fatalf("each directory must be listed exactly once, before its entries are removed: %d listings", calls)
	}
}

func TestAnEntryCreatedAfterTheSnapshotIsLeftForTheNextSweep(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	removeTreeWrite(t, filepath.Join(root, "old.md"))
	list := func(directory *os.File) ([]treeSnapshotEntry, error) {
		names, err := collectTreeEntries(directory)
		if err != nil {
			return nil, err
		}
		// A writer recreates an entry after this directory was listed.
		removeTreeWrite(t, filepath.Join(root, "late.md"))
		return names, nil
	}
	if outcome := removeTreeMust(t)(removeDirAllWith(root, list)); !outcome.IsLeftovers() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(root, "late.md")) {
		t.Fatal("late.md is gone")
	}
	if outcome := removeTreeMust(t)(RemoveDirAll(root)); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if removeTreeExists(root) {
		t.Fatal("the tree survived the next sweep")
	}
}

// Hard-won: a leftover subtree must not stop cleanup of later siblings.
func TestAFileThatBecomesADirectoryIsLeftForTheNextSweep(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	removeTreeWrite(t, filepath.Join(root, "changing"))
	sibling := filepath.Join(root, "sibling")
	removeTreeWrite(t, filepath.Join(sibling, "note.md"))
	list := func(directory *os.File) ([]treeSnapshotEntry, error) {
		entries, err := collectTreeEntries(directory)
		if err != nil {
			return nil, err
		}
		if _, err := lstatAt(directory, "changing"); err == nil {
			// Replace the snapshotted file with a directory.
			if err := removeAt(directory, "changing", false); err != nil {
				return nil, err
			}
			if err := mkdirAt(directory, "changing"); err != nil {
				return nil, err
			}
			removeTreeWrite(t, filepath.Join(root, "changing/late.md"))
		}
		return entries, nil
	}
	if outcome := removeTreeMust(t)(removeDirAllWith(root, list)); !outcome.IsLeftovers() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(root, "changing/late.md")) {
		t.Fatal("changing/late.md is gone")
	}
	if removeTreeExists(sibling) {
		t.Fatal("the sibling survived")
	}
}

func TestALeftoverSubtreeDoesNotStopSiblingCleanup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	leftover := filepath.Join(root, "leftover")
	removeTreeWrite(t, filepath.Join(leftover, "marker"))
	siblingA := filepath.Join(root, "sibling-a")
	siblingB := filepath.Join(root, "sibling-b")
	removeTreeWrite(t, filepath.Join(siblingA, "note.md"))
	removeTreeWrite(t, filepath.Join(siblingB, "note.md"))
	list := func(directory *os.File) ([]treeSnapshotEntry, error) {
		entries, err := collectTreeEntries(directory)
		if err != nil {
			return nil, err
		}
		if _, err := lstatAt(directory, "marker"); err == nil {
			// Recreate an entry after this directory was snapshotted.
			removeTreeWrite(t, filepath.Join(leftover, "late.md"))
		}
		return entries, nil
	}
	if outcome := removeTreeMust(t)(removeDirAllWith(root, list)); !outcome.IsLeftovers() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(leftover, "late.md")) {
		t.Fatal("leftover/late.md is gone")
	}
	if removeTreeExists(siblingA) || removeTreeExists(siblingB) {
		t.Fatal("a sibling survived")
	}
}

func TestCheckedRemovalReportsALeftoverTree(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	list := func(directory *os.File) ([]treeSnapshotEntry, error) {
		names, err := collectTreeEntries(directory)
		if err != nil {
			return nil, err
		}
		removeTreeWrite(t, filepath.Join(root, "late.md"))
		return names, nil
	}
	outcome, err := removeDirAllWith(root, list)
	if err == nil {
		err = removeOutcomeChecked(outcome)
	}
	if !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("error = %v", err)
	}
	if !removeTreeExists(filepath.Join(root, "late.md")) {
		t.Fatal("late.md is gone")
	}
}

func TestAStrayFileIsRemovedThroughADirectoryHandle(t *testing.T) {
	directory := t.TempDir()
	parent, err := OpenDirNoFollow(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	removeTreeWrite(t, filepath.Join(directory, "stray"))
	if outcome := removeTreeMust(t)(RemoveEntryIn(parent, "stray")); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if removeTreeExists(filepath.Join(directory, "stray")) {
		t.Fatal("the stray file survived")
	}
}

func TestAChildRemovedThroughADirectoryHandleStaysConfined(t *testing.T) {
	directory := t.TempDir()
	parentPath := filepath.Join(directory, "candidates")
	if err := os.MkdirAll(parentPath, 0o777); err != nil {
		t.Fatal(err)
	}
	parent, err := OpenDirNoFollow(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	removeTreeWrite(t, filepath.Join(parentPath, "candidate/note.md"))
	outside := filepath.Join(directory, "outside")
	removeTreeWrite(t, filepath.Join(outside, "keep.md"))
	if err := os.Symlink(outside, filepath.Join(parentPath, "link")); err != nil {
		t.Fatal(err)
	}
	if outcome := removeTreeMust(t)(RemoveDirAllIn(parent, "candidate")); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if removeTreeExists(filepath.Join(parentPath, "candidate")) {
		t.Fatal("the candidate survived")
	}
	if outcome := removeTreeMust(t)(RemoveDirAllIn(parent, "link")); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(outside, "keep.md")) {
		t.Fatal("the link was followed")
	}
}

func TestASymlinkIsUnlinkedWithoutFollowingIt(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	removeTreeWrite(t, filepath.Join(target, "keep.md"))
	link := filepath.Join(directory, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if outcome := removeTreeMust(t)(RemoveDirAll(link)); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(target, "keep.md")) {
		t.Fatal("the link was followed")
	}
}

func TestADirectorySymlinkInsideTheTreeIsUnlinkedNotFollowed(t *testing.T) {
	directory := t.TempDir()
	tree := filepath.Join(directory, "tree")
	if err := os.MkdirAll(tree, 0o777); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(directory, "outside")
	removeTreeWrite(t, filepath.Join(outside, "keep.md"))
	if err := os.Symlink(outside, filepath.Join(tree, "link")); err != nil {
		t.Fatal(err)
	}
	if outcome := removeTreeMust(t)(RemoveDirAll(tree)); !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(outside, "keep.md")) {
		t.Fatal("the link was followed")
	}
}

func TestARootSwappedForASymlinkDuringTheWalkIsNotFollowed(t *testing.T) {
	directory := t.TempDir()
	root := filepath.Join(directory, "tree")
	removeTreeWrite(t, filepath.Join(root, "note.md"))
	outside := filepath.Join(directory, "outside")
	removeTreeWrite(t, filepath.Join(outside, "keep.md"))
	moved := filepath.Join(directory, "moved")
	swapped := false
	list := func(handle *os.File) ([]treeSnapshotEntry, error) {
		names, err := collectTreeEntries(handle)
		if err != nil {
			return nil, err
		}
		if !swapped {
			swapped = true
			// The walk has already opened this directory; replace its name
			// with a symlink before it removes the children.
			if err := os.Rename(root, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, root); err != nil {
				t.Fatal(err)
			}
		}
		return names, nil
	}
	if outcome := removeTreeMust(t)(removeDirAllWith(root, list)); !outcome.IsLeftovers() {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !removeTreeExists(filepath.Join(outside, "keep.md")) {
		t.Fatal("the swapped link was followed")
	}
}

func TestAReadOnlyDirectoryReportsPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		return
	}
	root := filepath.Join(t.TempDir(), "tree")
	locked := filepath.Join(root, "locked")
	removeTreeWrite(t, filepath.Join(locked, "note.md"))
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	err := RemoveDirAllChecked(root)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error = %v", err)
	}
	outside := t.TempDir()
	removeTreeWrite(t, filepath.Join(outside, "keep.md"))
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := RemoveOwnedDirAllChecked(root); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 || !removeTreeExists(filepath.Join(outside, "keep.md")) {
		t.Fatalf("cleanup followed a symlink: %v %v", info, err)
	}
}

func TestAnEmptyDirectoryWithoutSearchPermissionIsRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		return
	}
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o400); err != nil {
		t.Fatal(err)
	}
	outcome, err := RemoveDirAll(root)
	if removeTreeExists(root) {
		if chmodErr := os.Chmod(root, 0o700); chmodErr != nil {
			t.Fatal(chmodErr)
		}
	}
	if err != nil || !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v, %v", outcome, err)
	}
	if removeTreeExists(root) {
		t.Fatal("the tree survived")
	}
}

func TestADirectoryThatCannotBeUnlinkedReportsTheRealError(t *testing.T) {
	if os.Geteuid() == 0 {
		return
	}
	parent := filepath.Join(t.TempDir(), "parent")
	root := filepath.Join(parent, "tree")
	removeTreeWrite(t, filepath.Join(root, "note.md"))
	// Read and search, but not write: the tree can be emptied but not
	// unlinked from its parent.
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	err := RemoveDirAllChecked(root)
	if chmodErr := os.Chmod(parent, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error = %v", err)
	}
}

func TestRemovalDoesNotNeedToListTheParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	root := filepath.Join(parent, "tree")
	removeTreeWrite(t, filepath.Join(root, "note.md"))
	if err := os.Chmod(parent, 0o300); err != nil {
		t.Fatal(err)
	}
	outcome, err := RemoveDirAll(root)
	if chmodErr := os.Chmod(parent, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err != nil || !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v, %v", outcome, err)
	}
	if removeTreeExists(root) {
		t.Fatal("the tree survived")
	}
}
