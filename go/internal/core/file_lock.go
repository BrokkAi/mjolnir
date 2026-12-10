// Port of mj-core/src/file_lock.rs.
//
// File locks whose release belongs to their owner, even across fork.

package core

import (
	"errors"
	"log/slog"
	"os"
	"time"
)

// FileLock owns an already locked file. Explicit unlock releases the open
// file description's lock even if an unrelated fork still holds a
// descriptor.
type FileLock struct {
	file *os.File
}

// AcquireFileLockBlocking acquires a path's exclusive lock, creating the file
// if needed, and waits for its owner (Rust FileLock::acquire_blocking).
func AcquireFileLockBlocking(path string) (*FileLock, error) {
	file, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := lockFileBlocking(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return NewFileLock(file), nil
}

// TryAcquireFileLock tries to acquire a path's exclusive lock without waiting
// for its owner (Rust FileLock::try_acquire). The lock is nil, and the second
// result false, when another holder has it.
func TryAcquireFileLock(path string) (*FileLock, bool, error) {
	file, err := openLockFile(path)
	if err != nil {
		return nil, false, err
	}
	locked, err := tryLockFile(file)
	if err != nil {
		_ = file.Close()
		return nil, false, err
	}
	if !locked {
		_ = file.Close()
		return nil, false, nil
	}
	return NewFileLock(file), true, nil
}

// openLockFile opens path for reading and writing, creating it with mode
// 0600 if needed and never truncating it.
func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

// NewFileLock transfers ownership immediately after successfully locking file.
func NewFileLock(file *os.File) *FileLock {
	return &FileLock{file: file}
}

// TryLockFile is Rust's File::try_lock (shared false) or
// File::try_lock_shared (shared true): the lock without waiting, false when
// another holder excludes it (TryLockError::WouldBlock). A successful caller
// hands file to NewFileLock.
func TryLockFile(file *os.File, shared bool) (bool, error) {
	if shared {
		return tryLockFileShared(file)
	}
	return tryLockFile(file)
}

// UnlockFile is Rust's File::unlock: it releases the lock TryLockFile took and
// leaves file open, for a caller that goes on using the file. A lock handed
// to NewFileLock is released through the FileLock, which closes the file.
func UnlockFile(file *os.File) error {
	return fileUnlock(file)
}

// AcquireFileLockCancellable waits for an exclusive lock on file, checking
// cancellation between attempts (Rust FileLock::acquire_cancellable).
func AcquireFileLockCancellable(file *os.File, cancelled func() bool) (*FileLock, error) {
	for {
		if cancelled() {
			return nil, errors.New("file lock wait cancelled")
		}
		locked, err := tryLockFile(file)
		if err != nil {
			return nil, err
		}
		if locked {
			return NewFileLock(file), nil
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// File inspects the locked file without duplicating ownership of its lock.
func (l *FileLock) File() *os.File {
	if l.file == nil {
		panic("file lock has not been released")
	}
	return l.file
}

// Release releases now and reports an unlock failure to the caller.
func (l *FileLock) Release() error {
	file := l.File()
	l.file = nil
	return unlockAndClose(file)
}

// unlockAndClose ends the lock's ownership of file. Rust's FileLock owns its
// File, so releasing the lock drops the File and closes it; Go has no drop,
// and a handle left to the garbage collector keeps the lock file, and the
// directory it is in, from being removed or replaced on Windows. A caller
// that also closes the file finds it closed, which is not an error here.
func unlockAndClose(file *os.File) error {
	err := fileUnlock(file)
	if closeErr := file.Close(); err == nil && closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
		err = closeErr
	}
	return err
}

// Drop is Rust's Drop: release if still held, logging a failure. Call it
// with defer on every path that does not Release.
func (l *FileLock) Drop() {
	if l.file == nil {
		return
	}
	file := l.file
	l.file = nil
	if err := unlockAndClose(file); err != nil {
		slog.Warn("could not release file lock", "error", err)
	}
}

// Close releases the lock if still held and closes its file, so the
// descriptor does not wait for a finalizer. Closing twice is harmless.
func (l *FileLock) Close() error {
	if l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	return errors.Join(fileUnlock(file), file.Close())
}

// CloseKeepingInherited closes only this handle, leaving the lock held by any
// inherited handles until their last close. Unlike Close, it never unlocks.
func (l *FileLock) CloseKeepingInherited() error {
	if l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	return file.Close()
}

// AcquireFileLockPathCancellable acquires a path's exclusive lock, creating
// the file if needed, checking cancellation between attempts.
func AcquireFileLockPathCancellable(path string, cancelled func() bool) (*FileLock, error) {
	file, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	lock, err := AcquireFileLockCancellable(file, cancelled)
	if err != nil {
		_ = file.Close()
	}
	return lock, err
}
