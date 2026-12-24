package checkpoint

import (
	"errors"
	"io"
	"io/fs"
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

// keepPresent decides whether an entry that failed to open or stat is scratch
// to discard. A running agent can delete one during the scan. One that cannot
// be read is still there, so it needs consent but must not block a suspend.
func keepPresent(err error) (bool, error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case errors.Is(err, fs.ErrPermission):
		return true, nil
	}
	return false, err
}

func (k *KeepInventory) Scan(checkout CheckoutKey, root string, dryRun bool) error {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	children, err := os.ReadDir(root)
	if err != nil {
		present, err := keepPresent(err)
		if present {
			k.Dirs = append(k.Dirs, core.KeepDir{Checkout: checkout, Path: absolute})
		}
		return err
	}
	loose := false
	for _, child := range children {
		path := filepath.Join(absolute, child.Name())
		if !child.IsDir() {
			if !loose {
				k.Dirs = append(k.Dirs, core.KeepDir{Checkout: checkout, Path: absolute})
				loose = true
			}
			if dryRun {
				info, err := child.Info()
				if err != nil {
					if _, err := keepPresent(err); err != nil {
						return err
					}
					continue
				}
				k.Bytes = core.SaturatingAddUint64(k.Bytes, uint64(info.Size()))
			}
			continue
		}
		var found bool
		if k.move != nil && k.move.Carries(root, child.Name()) {
			found, err = k.scanSkipped(path, dryRun)
		} else {
			found, err = scanKeepTree(path, dryRun, &k.Bytes)
		}
		if err != nil {
			return err
		}
		if found {
			k.Dirs = append(k.Dirs, core.KeepDir{Checkout: checkout, Path: path})
		}
	}
	return nil
}

// Visit only exclusions in the directory being transferred. Never follow a
// symlink on the way to an exclusion. Nested exclusions get their own size,
// but count only once toward the total.
func (k *KeepInventory) scanSkipped(root string, dryRun bool) (bool, error) {
	found := false
	var parent string
	for i, skip := range k.Skipped {
		path := root
		var info fs.FileInfo
		for _, part := range strings.Split(filepath.ToSlash(skip.Path), "/") {
			if info != nil && !info.IsDir() {
				info = nil
				break
			}
			path = filepath.Join(path, part)
			var err error
			info, err = os.Lstat(path)
			if err != nil {
				present, err := keepPresent(err)
				if err != nil {
					return false, err
				}
				found = found || present
				info = nil
				break
			}
		}
		if info == nil {
			continue
		}
		var size uint64
		if info.IsDir() {
			present, err := scanKeepTree(path, dryRun, &size)
			if err != nil {
				return false, err
			}
			if !present {
				continue
			}
		} else {
			size = uint64(info.Size())
		}
		if !dryRun {
			return true, nil
		}
		found = true
		k.Skipped[i].Bytes = core.SaturatingAddUint64(k.Skipped[i].Bytes, size)
		if parent == "" || !core.PathStartsWith(skip.Path, parent) {
			parent = skip.Path
			k.Bytes = core.SaturatingAddUint64(k.Bytes, size)
		}
	}
	return found, nil
}

// scanKeepTree looks for a file anywhere below root and, for a dry run, adds up
// the sizes. It closes each directory before it enters the next, so the depth
// of the tree doesn't matter.
func scanKeepTree(root string, dryRun bool, total *uint64) (bool, error) {
	found := false
	pending := []string{root}
	for len(pending) > 0 && (dryRun || !found) {
		last := len(pending) - 1
		directory := pending[last]
		pending = pending[:last]
		present, err := scanKeepDirectory(directory, dryRun, total, &pending)
		if err != nil {
			return false, err
		}
		found = found || present
	}
	return found, nil
}

// scanKeepDirectory reads in batches so finding a file doesn't require sorting
// or even listing the rest of a large directory. Only a dry run needs file
// metadata.
func scanKeepDirectory(path string, dryRun bool, total *uint64, pending *[]string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return keepPresent(err)
	}
	defer dir.Close() //nolint:errcheck // read-only directory
	found := false
	for {
		children, err := dir.ReadDir(128)
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			present, err := keepPresent(err)
			return found || present, err
		}
		for _, child := range children {
			if child.IsDir() {
				*pending = append(*pending, filepath.Join(path, child.Name()))
				continue
			}
			found = true
			if !dryRun {
				return true, nil
			}
			info, err := child.Info()
			if err != nil {
				if _, err := keepPresent(err); err != nil {
					return false, err
				}
				continue
			}
			*total = core.SaturatingAddUint64(*total, uint64(info.Size()))
		}
	}
}
