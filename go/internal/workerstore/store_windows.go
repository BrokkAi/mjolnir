//go:build windows

package workerstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// withWindowsStoreLock serializes publication, linking and collection
// across daemons sharing an account.
func withWindowsStoreLock(store string, fn func() error) error {
	return withWindowsStoreLockCancelled(store, nil, fn)
}

const windowsStoreLockRetry = 25 * time.Millisecond

// The SSH subcommand uses a blocking lock; local preparation may be cancelled.
func withWindowsStoreLockCancelled(store string, cancelled func() bool, fn func() error) (result error) {
	if cancelled != nil && cancelled() {
		return core.ErrOperationCancelled
	}
	if err := os.MkdirAll(store, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(store, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ov := new(windows.Overlapped)
	for {
		if cancelled != nil && cancelled() {
			return core.ErrOperationCancelled
		}
		flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
		if cancelled != nil {
			flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
		}
		err = windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, ov)
		if err == nil {
			break
		}
		if cancelled == nil || !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return err
		}
		if !core.SleepUnlessCancelled(windowsStoreLockRetry, cancelled) {
			return core.ErrOperationCancelled
		}
	}
	defer func() { result = errors.Join(result, windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ov)) }()
	if cancelled != nil && cancelled() {
		return core.ErrOperationCancelled
	}
	return fn()
}

// Windows SSH requires the built-in OpenSSH server (Windows 10 1809 or
// Server 2019 and later), whose NTFS supports POSIX deletion and ignoring the
// read-only attribute. DeleteFile
// rejects hardlinks to a mapped executable, including the caller's own image.
func removeWindowsStoreLink(path string) (result error) {
	// Delete the named reparse point itself, never its target.
	f, err := core.OpenWindowsFile(path, windows.DELETE, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	const deleteFlag, posixSemantics, ignoreReadOnly = uint32(1), uint32(2), uint32(0x10)
	flags := deleteFlag | posixSemantics | ignoreReadOnly
	err = windows.SetFileInformationByHandle(windows.Handle(f.Fd()), windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED) {
		filesystem := make([]uint16, 256)
		name := "unknown"
		if volumeErr := windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, nil, &filesystem[0], uint32(len(filesystem))); volumeErr == nil {
			name = windows.UTF16ToString(filesystem)
		}
		return fmt.Errorf("cannot remove worker store link %q: filesystem %s does not support POSIX deletion: %w", path, name, err)
	}
	return &os.PathError{Op: "remove", Path: path, Err: err}
}

func windowsLinkCount(path string) (count uint32, result error) {
	f, err := core.OpenWindowsFile(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return 0, err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return 0, err
	}
	return info.NumberOfLinks, nil
}

func windowsFileDigest(path string) (string, error) { return windowsFileDigestCancelled(path, nil) }

func windowsFileDigestCancelled(path string, cancelled func() bool) (digest string, result error) {
	f, err := core.OpenWindowsFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return "", err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	h := sha256.New()
	if _, err := io.Copy(h, cancellableWindowsReader{reader: f, cancelled: cancelled}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type cancellableWindowsReader struct {
	reader    io.Reader
	cancelled func() bool
}

func (r cancellableWindowsReader) Read(p []byte) (int, error) {
	if r.cancelled != nil && r.cancelled() {
		return 0, core.ErrOperationCancelled
	}
	return r.reader.Read(p)
}

// CopyWindowsUpload removes partial bytes if copying is cancelled or fails.
func CopyWindowsUpload(path string, input io.Reader, cancelled func() bool) (result error) {
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, removeWindowsStoreLink(path))
		}
	}()
	_, copyErr := io.Copy(output, cancellableWindowsReader{reader: input, cancelled: cancelled})
	return errors.Join(copyErr, output.Close())
}

func touchWindowsWorker(path string, now time.Time) (result error) {
	f, err := core.OpenWindowsFile(path, windows.FILE_WRITE_ATTRIBUTES, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	modified := windows.NsecToFiletime(now.UnixNano())
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, nil, &modified)
}

// EnsureWindowsStoreEntry validates and refreshes an entry under the store lock.
func EnsureWindowsStoreEntry(store, digest string) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return withWindowsStoreLock(store, func() error {
		entry := filepath.Join(store, digest, "hel.exe")
		actual, err := windowsFileDigest(entry)
		if errors.Is(err, os.ErrNotExist) {
			return ErrWindowsStoreDigestMismatch
		}
		if err != nil {
			return err
		}
		if actual != digest {
			return ErrWindowsStoreDigestMismatch
		}
		return touchWindowsWorker(entry, time.Now())
	})
}

func windowsDigestName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// promoteWindowsWorker atomically replaces the root with its staged hard link.
func promoteWindowsWorker(prepared, root string) error {
	old, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return os.Rename(prepared, root)
	}
	if err != nil {
		return err
	}
	next, err := os.Stat(prepared)
	if err != nil {
		return err
	}
	if os.SameFile(old, next) {
		return removeWindowsStoreLink(prepared)
	}
	count, err := windowsLinkCount(root)
	if err != nil {
		return err
	}
	if count < 2 {
		return errors.New("session was started by an earlier development build; destroy and recreate it")
	}
	return os.Rename(prepared, root)
}

func collectWindowsWorkers(store string, now time.Time) error {
	return withWindowsStoreLock(store, func() error { return collectWindowsWorkersLocked(store, now) })
}

func collectWindowsWorkersLocked(store string, now time.Time) error {
	_, err := collectWindowsEntries(context.Background(), store, now)
	return err
}

// CollectDormantWindowsStore skips the store on contention.
func CollectDormantWindowsStore(ctx context.Context, store string) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// The whole-file try-lock covers the first byte that publishers lock.
	lock, ok, err := core.TryAcquireFileLock(filepath.Join(store, ".lock"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errors.New("worker store busy")
	}
	defer lock.Drop()
	return collectWindowsEntries(ctx, store, time.Now())
}

func collectWindowsEntries(ctx context.Context, store string, now time.Time) (uint64, error) {
	var freed uint64
	entries, err := os.ReadDir(store)
	if err != nil {
		return freed, err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return freed, err
		}
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), ".retired-") {
			path := filepath.Join(store, e.Name())
			info, err := e.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return freed, err
			}
			if !info.ModTime().Before(now.Add(-24 * time.Hour)) {
				continue
			}
			count, err := windowsLinkCount(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return freed, err
			}
			if count != 1 {
				continue
			}
			if err := removeWindowsStoreLink(path); err == nil {
				freed += uint64(info.Size())
			} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				return freed, err
			}
			continue
		}
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(store, e.Name())
		if strings.HasPrefix(e.Name(), ".upload-") || strings.HasPrefix(e.Name(), ".transport-") {
			info, err := e.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return freed, err
			}
			if info.ModTime().Before(now.Add(-24 * time.Hour)) {
				if err := os.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
					return freed, err
				}
			}
			continue
		}
		if !windowsDigestName(e.Name()) {
			continue
		}
		path := filepath.Join(dir, "hel.exe")
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return freed, err
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(now.Add(-24*time.Hour)) {
			continue
		}
		count, err := windowsLinkCount(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return freed, err
		}
		if count != 1 {
			continue
		}
		if err := removeWindowsStoreLink(path); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				continue
			}
			return freed, err
		}
		freed += uint64(info.Size())
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return freed, err
		}
	}
	return freed, nil
}

// PublishAndLinkWindowsWorker verifies and publishes an upload, then pins it.
func PublishAndLinkWindowsWorker(store, upload, digest, root string) error {
	return PublishAndLinkWindowsWorkerWithSweep(store, upload, digest, root, "", nil)
}

// PublishAndLinkWindowsWorkerWithSweep pins the image and sweeps its session root in one lock.
func PublishAndLinkWindowsWorkerWithSweep(store, upload, digest, root, sweepRoot string, live []string) error {
	return PublishAndLinkWindowsWorkerForRoot(store, upload, digest, root, sweepRoot, live, false)
}

func PublishAndLinkWindowsWorkerForRoot(store, upload, digest, root, sweepRoot string, live []string, requireRoot bool) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return PublishAndLinkWindowsWorkerForRootCancelled(store, upload, digest, root, sweepRoot, live, requireRoot, nil)
}

func PublishAndLinkWindowsWorkerForRootCancelled(store, upload, digest, root, sweepRoot string, live []string, requireRoot bool, cancelled func() bool) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return withWindowsStoreLockCancelled(store, cancelled, func() error {
		entry := filepath.Join(store, digest, "hel.exe")
		actual, uploadErr := windowsFileDigestCancelled(upload, cancelled)
		if uploadErr != nil && !errors.Is(uploadErr, os.ErrNotExist) {
			return uploadErr
		}
		if uploadErr == nil && actual != digest {
			return errors.New("uploaded Mjolnir worker digest mismatch")
		}
		current, err := windowsFileDigestCancelled(entry, cancelled)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err != nil || current != digest {
			if uploadErr != nil {
				return fmt.Errorf("worker upload unavailable for publication: %w", uploadErr)
			}
			if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
				return err
			}
			if err == nil {
				retired, err := os.CreateTemp(store, ".retired-*")
				if err != nil {
					return err
				}
				name := retired.Name()
				if err := retired.Close(); err != nil {
					return err
				}
				if err := removeWindowsStoreLink(name); err != nil {
					return err
				}
				if err := os.Rename(entry, name); err != nil {
					return fmt.Errorf("retire damaged worker: %w", err)
				}
			}
			if err := os.Rename(upload, entry); err != nil {
				return fmt.Errorf("publish worker: %w", err)
			}
		}
		if err := touchWindowsWorker(entry, time.Now()); err != nil {
			return err
		}
		if root != "" {
			if err := linkWindowsEntry(entry, root, requireRoot); err != nil {
				return err
			}
		}
		if sweepRoot != "" {
			if err := sweepWindowsWorkerStagingsLocked(sweepRoot, live); err != nil {
				return err
			}
		}
		if err := collectWindowsWorkersLocked(store, time.Now()); err != nil {
			slog.Warn("could not collect unused Windows worker builds", "error", err.Error())
		}
		return nil
	})
}

// linkWindowsEntry installs a store hard link atomically; caller holds the store lock.
func linkWindowsEntry(entry, root string, requireRoot bool) error {
	if !requireRoot {
		if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
			return err
		}
	}
	// Every creator holds the store lock, so no matching temporary link can
	// still belong to an active installation once we acquire it.
	entries, err := os.ReadDir(filepath.Dir(root))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), ".hel-link-") {
			continue
		}
		if err := removeWindowsStoreLink(filepath.Join(filepath.Dir(root), e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	entryInfo, err := os.Stat(entry)
	if err != nil {
		return err
	}
	rootInfo, err := os.Stat(root)
	if err == nil && os.SameFile(entryInfo, rootInfo) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(root), ".hel-link-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	if err := temp.Close(); err != nil {
		return err
	}
	if err := removeWindowsStoreLink(name); err != nil {
		return err
	}
	defer removeWindowsStoreLink(name)
	if err := os.Link(entry, name); err != nil {
		return err
	}
	return os.Rename(name, root)
}

// LinkWindowsWorker verifies and pins an existing image under the store lock.
func LinkWindowsWorker(store, digest, root string) error {
	return LinkWindowsWorkerWithSweep(store, digest, root, "", nil)
}

// LinkWindowsWorkerWithSweep pins an existing image and sweeps in one lock.
func LinkWindowsWorkerWithSweep(store, digest, root, sweepRoot string, live []string) error {
	return LinkWindowsWorkerForRoot(store, digest, root, sweepRoot, live, false)
}

func LinkWindowsWorkerForRoot(store, digest, root, sweepRoot string, live []string, requireRoot bool) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return LinkWindowsWorkerForRootCancelled(store, digest, root, sweepRoot, live, requireRoot, nil)
}

func LinkWindowsWorkerForRootCancelled(store, digest, root, sweepRoot string, live []string, requireRoot bool, cancelled func() bool) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return withWindowsStoreLockCancelled(store, cancelled, func() error {
		entry := filepath.Join(store, digest, "hel.exe")
		actual, err := windowsFileDigestCancelled(entry, cancelled)
		if err != nil {
			return err
		}
		if actual != digest {
			return ErrWindowsStoreDigestMismatch
		}
		if err := linkWindowsEntry(entry, root, requireRoot); err != nil {
			return err
		}
		if sweepRoot != "" {
			if err := sweepWindowsWorkerStagingsLocked(sweepRoot, live); err != nil {
				return err
			}
		}
		if err := collectWindowsWorkersLocked(store, time.Now()); err != nil {
			slog.Warn("could not collect unused Windows worker builds", "error", err.Error())
		}
		return nil
	})
}

// RemoveWindowsWorkerPin removes a unique link without serializing collection.
func RemoveWindowsWorkerPin(_ string, pin string) error {
	err := removeWindowsStoreLink(pin)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveWindowsUpload removes an upload after its publishing process exits.
func RemoveWindowsUpload(store, upload string) error {
	absoluteStore, err := filepath.Abs(store)
	if err != nil {
		return err
	}
	absoluteUpload, err := filepath.Abs(upload)
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Dir(absoluteUpload), absoluteStore) || !strings.HasPrefix(filepath.Base(absoluteUpload), ".upload-") {
		return errors.New("invalid worker upload directory")
	}
	return os.RemoveAll(absoluteUpload)
}

func sweepWindowsWorkerStagingsLocked(root string, live []string) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "hel.prepared-") && !strings.HasPrefix(name, "hel.store-") && !strings.HasPrefix(name, ".hel-link-") {
			continue
		}
		keep := false
		for _, l := range live {
			if name == l || name == l+".next" || strings.HasPrefix(name, l+".store-") {
				keep = true
				break
			}
		}
		if !keep {
			if err := removeWindowsStoreLink(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// WindowsFileDigest returns a SHA-256 without blocking renames.
func WindowsFileDigest(path string) (string, error) { return windowsFileDigest(path) }

// WindowsFileDigestCancelled hashes an image while observing cancellation.
func WindowsFileDigestCancelled(path string, cancelled func() bool) (string, error) {
	return windowsFileDigestCancelled(path, cancelled)
}

// WindowsWorkerSelfMatches hashes this running image using shared-delete access.
func WindowsWorkerSelfMatches(expected string) (bool, error) {
	if !windowsDigestName(expected) {
		return false, errors.New("invalid worker digest")
	}
	path, err := os.Executable()
	if err != nil {
		return false, err
	}
	actual, err := windowsFileDigest(path)
	if err != nil {
		return false, err
	}
	return actual == expected, nil
}

// PromoteWindowsWorker installs a previously pinned worker.
func PromoteWindowsWorker(prepared, root string) error { return promoteWindowsWorker(prepared, root) }
