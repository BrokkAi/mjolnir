// Port of mj-controller/src/migrate/transfer/fsops.rs.

// Filesystem helpers shared by the receiver's staging and publication code.

package controller

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func symlinkMetadataOpt(path string) (os.FileInfo, error) {
	metadata, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	return metadata, nil
}

func fsopsExists(path string) (bool, error) {
	metadata, err := symlinkMetadataOpt(path)
	return metadata != nil, err
}

// Remove a file, symlink or directory tree. A missing path is already
// removed. A read-only directory inside the tree (mode 0555, say) is made
// owner-writable first, so a tree this program made can always be removed.
func removePath(path string) error {
	metadata, err := symlinkMetadataOpt(path)
	if err != nil || metadata == nil {
		return err
	}
	if metadata.IsDir() {
		err := core.RemoveDirAllChecked(path)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		if err := makeTreeOwnerWritable(path); err != nil {
			return err
		}
		if err := core.RemoveDirAllChecked(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		return nil
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func makeTreeOwnerWritable(path string) error {
	metadata, err := symlinkMetadataOpt(path)
	if err != nil || metadata == nil {
		return err
	}
	if !metadata.IsDir() {
		return nil
	}
	if runtime.GOOS != "windows" {
		mode := unixMode(metadata, 0) & 0o7777
		if err := setUnixMode(path, mode|0o700); err != nil {
			return err
		}
	}
	children, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := makeTreeOwnerWritable(filepath.Join(path, child.Name())); err != nil {
			return err
		}
	}
	return nil
}

// `root/rel`, with every ancestor below `root` a real directory. An incoming
// symlink that is later named as a parent must never redirect a write to a
// path outside `root`, so a non-directory ancestor is replaced, not followed.
// With `create` false a missing or non-directory ancestor yields `None`.
func resolveInScope(root string, rel string, create bool) (string, bool, error) {
	if err := ValidateRelativePath(rel); err != nil {
		return "", false, err
	}
	current := root
	components := core.PathComponentTexts(rel)
	for index, component := range components {
		current = core.PathPush(current, component.Text)
		if index+1 == len(components) {
			break
		}
		metadata, err := symlinkMetadataOpt(current)
		if err != nil {
			return "", false, err
		}
		switch {
		case metadata != nil && metadata.IsDir():
		case metadata != nil && create:
			if err := os.Remove(current); err != nil {
				return "", false, fmt.Errorf("replace %s: %w", current, err)
			}
			if err := os.Mkdir(current, 0o777); err != nil {
				return "", false, fmt.Errorf("create %s: %w", current, err)
			}
		case metadata == nil && create:
			if err := os.Mkdir(current, 0o777); err != nil {
				return "", false, fmt.Errorf("create %s: %w", current, err)
			}
		default:
			return "", false, nil
		}
	}
	return current, true, nil
}

type publishMode int

const (
	// Rename into place; the source disappears.
	publishModeMove publishMode = iota
	// Leave the source so the publication can be repeated from it.
	publishModeCopy
)

// createDirectories is Rust's `create_dir_all` with its error context.
func createDirectories(directory string) error {
	if directory == "" {
		return nil
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return fmt.Errorf("create %s: %w", directory, err)
	}
	return nil
}

// Put `src` at `dst`. Directories that exist on both sides are merged;
// anything else at `dst` is replaced. A missing `src` was already published.
func publishEntry(src string, dst string, mode publishMode) error {
	source, err := symlinkMetadataOpt(src)
	if err != nil || source == nil {
		return err
	}
	if parent, ok := core.HostPathParent(dst); ok {
		if err := createDirectories(parent); err != nil {
			return err
		}
	}
	target, err := symlinkMetadataOpt(dst)
	if err != nil {
		return err
	}
	if source.IsDir() && target != nil && target.IsDir() {
		children, err := os.ReadDir(src)
		if err != nil {
			return fmt.Errorf("read %s: %w", src, err)
		}
		for _, child := range children {
			if err := publishEntry(filepath.Join(src, child.Name()), filepath.Join(dst, child.Name()), mode); err != nil {
				return err
			}
		}
		if mode == publishModeMove {
			if err := os.Remove(src); err != nil {
				return fmt.Errorf("remove %s: %w", src, err)
			}
		}
		return nil
	}
	if target != nil {
		if err := removePath(dst); err != nil {
			return err
		}
	}
	if mode == publishModeCopy {
		return copyTreeIntoPlace(src, dst)
	}
	err = os.Rename(src, dst)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.EXDEV):
		if err := copyTreeIntoPlace(src, dst); err != nil {
			return err
		}
		return removePath(src)
	}
	return fmt.Errorf("move %s to %s: %w", src, dst, err)
}

// Create one directory that only its owner can enter, so a private directory
// is never visible with the default mode while its contents are placed. The
// real mode is applied once it is filled. Fails with `AlreadyExists` atomically.
func createDirOwnerOnly(dst string) error {
	if runtime.GOOS == "windows" {
		return os.Mkdir(dst, 0o777)
	}
	return os.Mkdir(dst, 0o700)
}

func collision(dst string, errorArg error) error {
	if errors.Is(errorArg, fs.ErrExist) {
		return fmt.Errorf("destination path already exists: %s; remove it or choose another instance", dst)
	}
	return fmt.Errorf("create %s: %w", dst, errorArg)
}

// Install `src` at `dst` only if nothing is there: the creation itself is the
// existence check, so an entry that appears concurrently is never replaced or
// merged into. `on_created` runs right after the entry at `dst` exists and
// before anything else is placed, so the caller can record that it owns it. A
// directory is created empty, recorded, and then filled.
func publishEntryNoReplace(src string, dst string, mode publishMode, onCreated func() error) error {
	source, err := symlinkMetadataOpt(src)
	if err != nil {
		return err
	}
	if source == nil {
		return fmt.Errorf("%s is missing", src)
	}
	if parent, ok := core.HostPathParent(dst); ok {
		if err := createDirectories(parent); err != nil {
			return err
		}
	}
	switch {
	case source.Mode()&fs.ModeSymlink != 0:
		if runtime.GOOS == "windows" {
			return fmt.Errorf("cannot publish symlink %s on this platform", src)
		}
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return collision(dst, err)
		}
		if err := onCreated(); err != nil {
			return err
		}
		if mode == publishModeMove {
			if err := os.Remove(src); err != nil {
				return err
			}
		}
	case source.IsDir():
		if err := createDirOwnerOnly(dst); err != nil {
			return collision(dst, err)
		}
		if err := onCreated(); err != nil {
			return err
		}
		children, err := os.ReadDir(src)
		if err != nil {
			return fmt.Errorf("read %s: %w", src, err)
		}
		for _, child := range children {
			if err := publishEntry(filepath.Join(src, child.Name()), filepath.Join(dst, child.Name()), mode); err != nil {
				return err
			}
		}
		if err := os.Chmod(dst, source.Mode()); err != nil {
			return err
		}
		if mode == publishModeMove {
			if err := os.Remove(src); err != nil {
				return fmt.Errorf("remove %s: %w", src, err)
			}
		}
	case source.Mode().IsRegular():
		// A hard link fails with `AlreadyExists` atomically. Where links are
		// not possible (another filesystem), a create-new copy does the same.
		linked := false
		if mode == publishModeMove {
			err := os.Link(src, dst)
			switch {
			case err == nil:
				linked = true
			case errors.Is(err, fs.ErrExist):
				return collision(dst, err)
			}
		}
		if !linked {
			if err := copyFileCreateNew(src, dst, source); err != nil {
				return err
			}
		}
		if err := onCreated(); err != nil {
			return err
		}
		if mode == publishModeMove {
			if err := os.Remove(src); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("cannot publish special file %s", src)
	}
	return nil
}

func copyFileCreateNew(src string, dst string, source os.FileInfo) error {
	output, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileModeFromUnix(unixMode(source, 0o666)))
	if err != nil {
		return collision(dst, err)
	}
	copied := func() error {
		input, err := os.Open(src)
		if err != nil {
			return err
		}
		defer input.Close() //nolint:errcheck // read-only handle
		if _, err := io.Copy(output, input); err != nil {
			return err
		}
		if err := output.Chmod(source.Mode()); err != nil {
			return err
		}
		return output.Sync()
	}()
	if closeErr := output.Close(); copied == nil {
		copied = closeErr
	}
	if copied != nil {
		// `create_new` made this file, so removing it cannot touch anything else.
		_ = os.Remove(dst)
		return fmt.Errorf("copy %s to %s: %w", src, dst, copied)
	}
	return nil
}

// Copy beside `dst` under a temporary name, then rename, so `dst` is either
// absent or complete.
func copyTreeIntoPlace(src string, dst string) error {
	name, ok := core.HostPathFileName(dst)
	if !ok {
		return errors.New("publication target has no name")
	}
	name += fmt.Sprintf(".mj-migrate-tmp-%d", os.Getpid())
	temporary := filepath.Join(filepath.Dir(dst), name)
	if err := removePath(temporary); err != nil {
		return err
	}
	if err := copyTree(src, temporary); err != nil {
		_ = removePath(temporary)
		return err
	}
	if err := os.Rename(temporary, dst); err != nil {
		return fmt.Errorf("rename %s into place: %w", temporary, err)
	}
	return nil
}

func copyTree(src string, dst string) error {
	metadata, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", src, err)
	}
	switch {
	case metadata.Mode()&fs.ModeSymlink != 0:
		if runtime.GOOS == "windows" {
			return fmt.Errorf("cannot publish symlink %s on this platform", src)
		}
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
	case metadata.IsDir():
		if err := createDirOwnerOnly(dst); err != nil {
			return fmt.Errorf("create %s: %w", dst, err)
		}
		children, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := copyTree(filepath.Join(src, child.Name()), filepath.Join(dst, child.Name())); err != nil {
				return err
			}
		}
		if err := os.Chmod(dst, metadata.Mode()); err != nil {
			return err
		}
	case metadata.Mode().IsRegular():
		if err := copyFileWithPermissions(src, dst); err != nil {
			return fmt.Errorf("copy %s to %s: %w", src, dst, err)
		}
		file, err := os.Open(dst)
		if err != nil {
			return err
		}
		syncErr := file.Sync()
		closeErr := file.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	default:
		return fmt.Errorf("cannot publish special file %s", src)
	}
	return nil
}

// copyFileWithPermissions is Rust's `std::fs::copy`: the contents of src
// replace dst, which takes src's permissions.
func copyFileWithPermissions(src string, dst string) error {
	input, err := os.Open(src)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	metadata, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, metadata.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	if copyErr == nil {
		copyErr = output.Chmod(metadata.Mode())
	}
	if closeErr := output.Close(); copyErr == nil {
		copyErr = closeErr
	}
	return copyErr
}

func syncDirectory(path string) error {
	return core.SyncDirectory(path)
}

func setUnixMode(path string, mode uint32) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := os.Chmod(path, fileModeFromUnix(mode)); err != nil {
		return fmt.Errorf("set mode on %s: %w", path, err)
	}
	return nil
}

// fileModeFromUnix is the Go file mode for the permission, setuid, setgid and
// sticky bits of a Unix mode.
func fileModeFromUnix(mode uint32) os.FileMode {
	converted := os.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		converted |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		converted |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		converted |= os.ModeSticky
	}
	return converted
}

// Bytes available to this user on the filesystem holding `path`, or its
// nearest existing ancestor. `None` where the platform gives no answer.
func availableBytes(path string) (uint64, bool) {
	probe := path
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent, ok := core.HostPathParent(probe)
		if !ok {
			return 0, false
		}
		probe = parent
	}
	return availableBytesOn(probe)
}

func mtimeNs(metadata os.FileInfo) int64 {
	modified := metadata.ModTime()
	if modified.Before(time.Unix(0, 0)) {
		return 0
	}
	nanos := modified.UnixNano()
	// UnixNano overflows past the year 2262, where Rust saturates.
	if modified.After(time.Unix(0, math.MaxInt64)) {
		return math.MaxInt64
	}
	return nanos
}

func unixMode(metadata os.FileInfo, def uint32) uint32 {
	return unixModeBits(metadata, def)
}
