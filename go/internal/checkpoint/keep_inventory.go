package checkpoint

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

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
	// Split without cleaning: a symlink followed by .. can lead to a
	// different checkout. Lstat both components without a trailing slash.
	parent, _ := filepath.Split(absolute)
	if parent != "" {
		info, err := os.Lstat(parent[:len(parent)-1])
		if err != nil {
			if unreadableKeep(err) {
				k.Dirs = append(k.Dirs, loose)
			}
			return
		}
		if !info.IsDir() {
			return
		}
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		if unreadableKeep(err) {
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
		var found bool
		if k.move != nil && k.move.Carries(root, child.Name()) {
			found = k.scanSkipped(path, dryRun)
		} else {
			found = scanKeepTree(path, dryRun, &k.Bytes)
		}
		if found {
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

// Visit only exclusions in the directory being transferred. Never follow a
// symlink on the way to an exclusion. Nested exclusions get their own size,
// but count only once toward the total.
func (k *KeepInventory) scanSkipped(root string, dryRun bool) bool {
	found := false
	var parent string
	for i, skip := range k.Skipped {
		path := root
		var info fs.FileInfo
		for part := range strings.SplitSeq(filepath.ToSlash(skip.Path), "/") {
			if info != nil && !info.IsDir() {
				info = nil
				break
			}
			path = gitJoin(path, part)
			var err error
			info, err = os.Lstat(path)
			if err != nil {
				if unreadableKeep(err) {
					if !dryRun {
						return true
					}
					found = true
				}
				info = nil
				break
			}
		}
		if info == nil {
			continue
		}
		var size uint64
		if info.IsDir() {
			if !scanKeepTree(path, dryRun, &size) {
				continue
			}
		} else {
			size = uint64(info.Size())
		}
		if !dryRun {
			return true
		}
		found = true
		k.Skipped[i].Bytes = core.SaturatingAddUint64(k.Skipped[i].Bytes, size)
		if parent == "" || !core.PathStartsWith(skip.Path, parent) {
			parent = skip.Path
			k.Bytes = core.SaturatingAddUint64(k.Bytes, size)
		}
	}
	return found
}

// Close each directory before entering the next, regardless of tree depth.
func scanKeepTree(root string, dryRun bool, total *uint64) bool {
	found := false
	pending := []string{root}
	for len(pending) > 0 && (dryRun || !found) {
		last := len(pending) - 1
		directory := pending[last]
		pending = pending[:last]
		if scanKeepDirectory(directory, dryRun, total, &pending) {
			found = true
		}
	}
	return found
}

// Read in batches so finding a file doesn't require listing the entire directory.
func scanKeepDirectory(path string, dryRun bool, total *uint64, pending *[]string) bool {
	dir, err := os.Open(path)
	if err != nil {
		return unreadableKeep(err)
	}
	defer dir.Close() //nolint:errcheck // read-only directory
	found := false
	for {
		children, err := dir.ReadDir(128)
		for _, child := range children {
			if child.IsDir() {
				*pending = append(*pending, gitJoin(path, child.Name()))
			} else if keepFile(child, dryRun, total) {
				if !dryRun {
					return true
				}
				found = true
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
