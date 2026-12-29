package checkpoint

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// KeepInventory accumulates the scratch a suspend or Move would discard.
type KeepInventory struct {
	Dirs    []core.KeepDir
	Bytes   uint64
	Skipped []core.SkipKeepSize
	// Incomplete means Bytes is a minimum, because something could not be
	// read. IncompleteSkips names the paths in Skipped with the same problem.
	Incomplete      bool
	IncompleteSkips []string
	move            *core.MoveKeep
}

func NewKeepInventory(move *core.MoveKeep) KeepInventory {
	k := KeepInventory{move: move}
	if move != nil {
		for _, path := range move.SkippedPaths() {
			k.Skipped = append(k.Skipped, core.SkipKeepSize{Path: path})
		}
	}
	return k
}

// A disappearing entry needs no consent. Any other read failure might
// hide scratch, so ask for consent without blocking the operation, and mark
// the sizes that leave it out. entry is relative to the directory the Move
// carries when moved is set; otherwise it can hold no excluded path.
func (k *KeepInventory) unreadable(err error, entry string, moved bool) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	slog.Debug("treating unreadable keep path as present", "error", err)
	k.Incomplete = true
	if !moved {
		return true
	}
	for _, skip := range k.Skipped {
		// An unreadable parent can hide the excluded path itself.
		affected := core.PathStartsWith(entry, skip.Path) || core.PathStartsWith(skip.Path, entry)
		if affected && !slices.Contains(k.IncompleteSkips, skip.Path) {
			k.IncompleteSkips = append(k.IncompleteSkips, skip.Path)
		}
	}
	return true
}

func (k *KeepInventory) Scan(checkout CheckoutKey, root string, dryRun bool) {
	absolute := root
	if !filepath.IsAbs(root) {
		path, err := core.AbsolutePath(root)
		if err != nil {
			slog.Debug("cannot resolve keep directory", "error", err)
		} else {
			absolute = path
		}
	}
	loose := core.KeepDir{Checkout: checkout, Path: absolute}
	holdsMoved := k.move != nil && core.PathStartsWith(k.move.Directory(), root)
	info, err := os.Lstat(absolute)
	if err != nil {
		// With a regular file named .mj there is no keep directory.
		if !errors.Is(err, syscall.ENOTDIR) && k.unreadable(err, "", holdsMoved) {
			k.Dirs = append(k.Dirs, loose)
		}
		return
	}
	if !info.IsDir() {
		k.Dirs = append(k.Dirs, loose)
		if dryRun {
			k.Bytes = core.SaturatingAddUint64(k.Bytes, uint64(info.Size()))
		}
		return
	}
	children, err := os.ReadDir(absolute)
	if err != nil {
		if k.unreadable(err, "", holdsMoved) {
			k.Dirs = append(k.Dirs, loose)
		}
		return
	}
	reportedLoose := false
	for _, child := range children {
		if !child.IsDir() {
			if reportedLoose && !dryRun {
				continue
			}
			size, present := k.keepFile(child, child.Name(), false, dryRun)
			k.Bytes = core.SaturatingAddUint64(k.Bytes, size)
			if present && !reportedLoose {
				k.Dirs = append(k.Dirs, loose)
				reportedLoose = true
			}
			continue
		}
		path := gitJoin(absolute, child.Name())
		moved := k.move != nil && k.move.Carries(root, child.Name())
		if k.scanSession(path, moved, dryRun) {
			k.Dirs = append(k.Dirs, core.KeepDir{Checkout: checkout, Path: path, SessionID: child.Name()})
		}
	}
}

// keepFile returns the size of child, measured only for a dry run, and
// whether there is something to discard.
func (k *KeepInventory) keepFile(child fs.DirEntry, entry string, moved, dryRun bool) (uint64, bool) {
	if !dryRun {
		return 0, true
	}
	info, err := child.Info()
	if err != nil {
		return 0, k.unreadable(err, entry, moved)
	}
	return uint64(info.Size()), true
}

// scanSession reports whether anything under root would be discarded. When a
// Move carries root, only what its exclusions leave out is discarded.
// Close each directory before entering the next, regardless of tree depth.
func (k *KeepInventory) scanSession(root string, moved, dryRun bool) bool {
	if moved && !k.move.SkipsBelow("") {
		return false
	}
	found := false
	pending := []string{""}
	for len(pending) > 0 && (dryRun || !found) {
		last := len(pending) - 1
		relative := pending[last]
		pending = pending[:last]
		if k.scanDirectory(root, relative, moved, dryRun, &pending) {
			found = true
		}
	}
	return found
}

// Read in batches so finding a file doesn't require listing the entire directory.
func (k *KeepInventory) scanDirectory(root, relative string, moved, dryRun bool, pending *[]string) bool {
	path := root
	if relative != "" {
		path = gitJoin(root, relative)
	}
	// A running agent can put a pipe or link here after the parent was listed.
	dir, err := openUntrackedFile(path)
	if err != nil {
		return k.unreadable(err, relative, moved)
	}
	defer dir.Close() //nolint:errcheck // read-only directory
	found := false
	for {
		children, err := dir.ReadDir(128)
		for _, child := range children {
			entry := gitJoin(relative, child.Name())
			// Test the listed name, as buildKeepTar does. Opening the typed
			// path would ignore case on macOS and Windows and find entries
			// that the tar carries.
			if moved && !k.move.Skips(entry) {
				if child.IsDir() && k.move.SkipsBelow(entry) {
					*pending = append(*pending, entry)
				}
				continue
			}
			if child.IsDir() {
				*pending = append(*pending, entry)
				continue
			}
			size, present := k.keepFile(child, entry, moved, dryRun)
			if present {
				if !dryRun {
					return true
				}
				found = true
			}
			k.Bytes = core.SaturatingAddUint64(k.Bytes, size)
			if !moved {
				continue
			}
			// Nested exclusions each show their own size, but a file counts
			// only once toward the total.
			for i := range k.Skipped {
				if skip := &k.Skipped[i]; core.PathStartsWith(entry, skip.Path) {
					skip.Bytes = core.SaturatingAddUint64(skip.Bytes, size)
				}
			}
		}
		if err == io.EOF {
			return found
		}
		if err != nil {
			return k.unreadable(err, relative, moved) || found
		}
	}
}

// moveKeepBlockers names the paths a Move carries but cannot copy. The copy
// runs after the source has stopped and ends at the first such path, so the
// Move must not start.
func moveKeepBlockers(keep core.MoveKeep) []core.SuspendBlocker {
	exclude := "leave it out of the Move with `" + core.MjCommand("move --skip <path>") + "` (Skip path on the web Move page), where <path> is relative to " + core.VisiblePath(keep.Directory())
	// An exclusion names something inside the session's directory, so it cannot
	// help with that directory or the ones above it.
	root := core.SuspendBlocker{
		Kind:   core.SuspendBlockerUncopyableKeepFiles,
		Remedy: "this must be a real directory that the session's user can list and search; fix its permissions, or replace the link or file with a directory",
	}
	unreadable := core.SuspendBlocker{
		Kind:   core.SuspendBlockerUncopyableKeepFiles,
		Remedy: "let the session's user read each file, and list and search each directory, or " + exclude,
	}
	unsupported := core.SuspendBlocker{
		Kind:   core.SuspendBlockerUncopyableKeepFiles,
		Remedy: "a Move copies only regular files and directories; remove each link or special file, or " + exclude,
	}
	refuse := func(relative string, err error) error {
		_, failedRead := errors.AsType[*fs.PathError](err)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The agent is still running, so an entry can disappear.
		case relative == "":
			root.Paths = append(root.Paths, keep.Directory())
		default:
			blocker := &unsupported
			if failedRead {
				blocker = &unreadable
			}
			blocker.Paths = append(blocker.Paths, gitJoin(keep.Directory(), relative))
			blocker.SkipPaths = append(blocker.SkipPaths, filepath.ToSlash(relative))
		}
		return nil
	}
	if path, err := checkKeepAncestors(keep.Directory()); err != nil {
		root.Paths = append(root.Paths, path)
	} else {
		_ = walkCarriedKeep(keep, "", refuse, func(string, fs.FileInfo, *os.File) error { return nil })
	}
	return slices.DeleteFunc([]core.SuspendBlocker{root, unreadable, unsupported}, func(b core.SuspendBlocker) bool { return len(b.Paths) == 0 })
}
