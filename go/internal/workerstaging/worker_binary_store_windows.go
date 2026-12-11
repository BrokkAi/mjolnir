//go:build windows

package workerstaging

import (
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

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// withWindowsStoreLock serializes publication, linking and collection
// across daemons sharing an account.
func withWindowsStoreLock(store string, fn func() error) (result error) {
	return withWindowsStoreLockMode(store, false, fn)
}

func withWindowsStoreLockMode(store string, noWait bool, fn func() error) (result error) {
	if err := os.MkdirAll(store, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(store, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ov := new(windows.Overlapped)
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if noWait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, ov); err != nil {
		if noWait && errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return ErrWindowsStoreBusy
		}
		return err
	}
	defer func() { result = errors.Join(result, windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ov)) }()
	return fn()
}

func openWindowsShared(path string, access uint32) (*os.File, error) {
	path, err := core.ExtendedLengthPath(path)
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func windowsLinkCount(path string) (count uint32, result error) {
	f, err := openWindowsShared(path, windows.FILE_READ_ATTRIBUTES)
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

func windowsFileDigest(path string) (digest string, result error) {
	f, err := openWindowsShared(path, windows.GENERIC_READ)
	if err != nil {
		return "", err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func touchWindowsWorker(path string, now time.Time) (result error) {
	f, err := openWindowsShared(path, windows.FILE_WRITE_ATTRIBUTES)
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
		if err != nil {
			return err
		}
		if actual != digest {
			return errors.New("stored Mjolnir worker digest mismatch")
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
		return os.Remove(prepared)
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
	entries, err := os.ReadDir(store)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), ".retired-") {
			path := filepath.Join(store, e.Name())
			info, err := e.Info()
			if err != nil {
				return err
			}
			if !info.ModTime().Before(now.Add(-24 * time.Hour)) {
				continue
			}
			count, err := windowsLinkCount(path)
			if err != nil {
				return err
			}
			if count != 1 {
				continue
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				return err
			}
			continue
		}
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(store, e.Name())
		if strings.HasPrefix(e.Name(), ".upload-") {
			info, err := e.Info()
			if err != nil {
				return err
			}
			if info.ModTime().Before(now.Add(-24 * time.Hour)) {
				if err := os.RemoveAll(dir); err != nil && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
					return err
				}
			}
			continue
		}
		if !windowsDigestName(e.Name()) {
			continue
		}
		path := filepath.Join(dir, "hel.exe")
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.ModTime().Before(now.Add(-24 * time.Hour)) {
			continue
		}
		count, err := windowsLinkCount(path)
		if err != nil {
			return err
		}
		if count != 1 {
			continue
		}
		if err := os.Remove(path); err != nil {
			if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				continue
			}
			return err
		}
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// PublishAndLinkWindowsWorker verifies and publishes an upload, then pins it.
func PublishAndLinkWindowsWorker(store, upload, digest, root string) error {
	return PublishAndLinkWindowsWorkerWithSweep(store, upload, digest, root, "", nil)
}

// PublishAndLinkWindowsWorkerWithSweep pins the image and sweeps its session root in one lock.
func PublishAndLinkWindowsWorkerWithSweep(store, upload, digest, root, sweepRoot string, live []string) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return withWindowsStoreLock(store, func() error {
		entry := filepath.Join(store, digest, "hel.exe")
		actual, uploadErr := windowsFileDigest(upload)
		if uploadErr != nil && !errors.Is(uploadErr, os.ErrNotExist) {
			return uploadErr
		}
		if uploadErr == nil && actual != digest {
			return errors.New("uploaded Mjolnir worker digest mismatch")
		}
		current, err := windowsFileDigest(entry)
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
				if err := os.Remove(name); err != nil {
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
			if err := linkWindowsEntry(entry, root); err != nil {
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
func linkWindowsEntry(entry, root string) error {
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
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
		if err := os.Remove(filepath.Join(filepath.Dir(root), e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	if err := os.Remove(name); err != nil {
		return err
	}
	defer os.Remove(name)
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
	return linkWindowsWorkerWithSweep(store, digest, root, sweepRoot, live, false)
}

// TryLinkWindowsWorkerWithSweep never waits for another store owner.
func TryLinkWindowsWorkerWithSweep(store, digest, root, sweepRoot string, live []string) error {
	return linkWindowsWorkerWithSweep(store, digest, root, sweepRoot, live, true)
}

func linkWindowsWorkerWithSweep(store, digest, root, sweepRoot string, live []string, noWait bool) error {
	if !windowsDigestName(digest) {
		return errors.New("invalid worker digest")
	}
	return withWindowsStoreLockMode(store, noWait, func() error {
		entry := filepath.Join(store, digest, "hel.exe")
		actual, err := windowsFileDigest(entry)
		if err != nil {
			return err
		}
		if actual != digest {
			return errors.New("stored Mjolnir worker digest mismatch")
		}
		if err := linkWindowsEntry(entry, root); err != nil {
			return err
		}
		if sweepRoot != "" {
			return sweepWindowsWorkerStagingsLocked(sweepRoot, live)
		}
		return nil
	})
}

// RemoveWindowsWorkerPin removes a pin under the store lock. A running image
// still has its store name while its pin is removed.
func RemoveWindowsWorkerPin(store, pin string) error {
	return withWindowsStoreLock(store, func() error {
		err := os.Remove(pin)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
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
	return withWindowsStoreLock(store, func() error { return os.RemoveAll(absoluteUpload) })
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
			if err := os.Remove(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// WindowsFileDigest returns a SHA-256 without blocking renames.
func WindowsFileDigest(path string) (string, error) { return windowsFileDigest(path) }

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

// CollectWindowsWorkers removes aged, unreferenced worker images.
func CollectWindowsWorkers(store string, now time.Time) error {
	return collectWindowsWorkers(store, now)
}
