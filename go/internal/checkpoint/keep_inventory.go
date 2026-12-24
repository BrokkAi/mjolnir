package checkpoint

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// KeepInventory accumulates the scratch a suspend or Move would discard.
type KeepInventory struct {
	Dirs    []core.KeepDir
	Bytes   uint64
	Skipped []core.SkipKeepSize
	move    *core.MoveKeep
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
// hide scratch, so ask for consent without blocking the operation.
func unreadableKeep(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	slog.Debug("treating unreadable keep path as present", "error", err)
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
	info, err := os.Lstat(absolute)
	if err != nil {
		// With a regular file named .mj there is no keep directory.
		if !errors.Is(err, syscall.ENOTDIR) && unreadableKeep(err) {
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
		if unreadableKeep(err) {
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
			if keepFile(child, dryRun, &k.Bytes) && !reportedLoose {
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

func keepFile(child fs.DirEntry, dryRun bool, total *uint64) bool {
	if dryRun {
		info, err := child.Info()
		if err != nil {
			return unreadableKeep(err)
		}
		*total = core.SaturatingAddUint64(*total, uint64(info.Size()))
	}
	return true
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
		return unreadableKeep(err)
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
			var size uint64
			if keepFile(child, dryRun, &size) {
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
			return unreadableKeep(err) || found
		}
	}
}
