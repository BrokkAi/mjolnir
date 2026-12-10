//go:build windows

package workerstaging

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// withWindowsStoreLock serializes publication, linking and collection
// across daemons sharing an account.
func withWindowsStoreLock(store string, fn func() error) (result error) {
	if err := os.MkdirAll(store, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(store, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ov := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ov); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ov)) }()
	return fn()
}

func windowsLinkCount(path string) (count uint32, result error) {
	path, err := core.ExtendedLengthPath(path)
	if err != nil {
		return 0, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, err
	}
	defer func() { result = errors.Join(result, windows.CloseHandle(handle)) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, err
	}
	return info.NumberOfLinks, nil
}

// promoteWindowsWorker atomically replaces the root with its staged hard link.
func promoteWindowsWorker(prepared, root string) error {
	old, err := os.Stat(root)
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
	return withWindowsStoreLock(store, func() error {
		entries, err := os.ReadDir(store)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			path := filepath.Join(store, e.Name(), "hel.exe")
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
			if err := os.Remove(filepath.Dir(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	})
}

// publishAndLinkWindowsWorker publishes an uploaded image and links it while
// collection holds the same lock. The caller verifies the upload digest first.
func publishAndLinkWindowsWorker(store, upload, entry, root string) error {
	return withWindowsStoreLock(store, func() error {
		if _, err := os.Stat(entry); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
				return err
			}
			if err := os.Rename(upload, entry); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if err := os.Remove(upload); err != nil {
			return err
		}
		return os.Link(entry, root)
	})
}
