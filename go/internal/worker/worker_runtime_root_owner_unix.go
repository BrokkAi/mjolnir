// Port of mj-worker/src/worker_runtime/root_owner.rs: the `cfg(unix)`
// methods (descriptor inheritance across the login re-exec and the startup
// log redirection), and Rust's File::try_lock and unlock (flock(2)).

//go:build unix

package worker

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/unix"
)

// LegacyControlSocketLive checks for workers that predate worker.lock.
// The daemon must never switch its working directory to reach a long socket.
func LegacyControlSocketLive(root string) (bool, error) {
	path := filepath.Join(root, "control.sock")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return false, fmt.Errorf("expected a control socket at %s", path)
	}
	if len(path) > core.UnixSocketPathLimit() {
		return probeLongControlSocket(path)
	}
	return dialLegacyControlSocket(path)
}

func dialLegacyControlSocket(path string) (bool, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		if legacyControlSocketStale(err) {
			return false, nil
		}
		return false, err
	}
	_ = conn.Close()
	return true, nil
}

func legacyControlSocketStale(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ECONNREFUSED)
}

// rootOwnerTryLock takes file's lock without waiting; false when another
// open file description holds a conflicting one.
func rootOwnerTryLock(file *os.File, shared bool) (bool, error) {
	how := unix.LOCK_EX
	if shared {
		how = unix.LOCK_SH
	}
	var err error
	for {
		err = unix.Flock(int(file.Fd()), how|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// rootOwnerUnlock is Rust's File::unlock.
func rootOwnerUnlock(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

// SetReexecInheritance marks the lock descriptor inheritable or not. The
// descriptor is inherited only by login re-exec, never by harnesses.
func (o *WorkerRootOwner) SetReexecInheritance(inherit bool) (int, error) {
	fd := int(o.file.File().Fd())
	flags := unix.FD_CLOEXEC
	if inherit {
		flags = 0
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, flags); err != nil {
		return 0, fmt.Errorf("set worker lock inheritance: %w", err)
	}
	return fd, nil
}

// WorkerRootOwnerFromReexec recovers the descriptor carried by the worker's
// own login re-exec.
func WorkerRootOwnerFromReexec(root string, fd int, attempt string) (*WorkerRootOwner, error) {
	if fd < 3 {
		return nil, errors.New("invalid worker root lock descriptor")
	}
	// Check existence before constructing the descriptor's owning File.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		return nil, errors.New("worker root lock descriptor was not inherited")
	}
	// The hidden CLI argument transfers this descriptor exactly once.
	file := os.NewFile(uintptr(fd), filepath.Join(root, "worker.lock"))
	lock := core.NewFileLock(file)
	release := func() {
		lock.Drop()
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
	}
	root, err := core.Canonicalize(root)
	if err != nil {
		release()
		return nil, err
	}
	actual, err := file.Stat()
	if err != nil {
		release()
		return nil, err
	}
	expected, err := os.Stat(filepath.Join(root, "worker.lock"))
	if err != nil {
		release()
		return nil, err
	}
	actualStat, actualOK := actual.Sys().(*syscall.Stat_t)
	expectedStat, expectedOK := expected.Sys().(*syscall.Stat_t)
	if !actualOK || !expectedOK || actualStat.Dev != expectedStat.Dev || actualStat.Ino != expectedStat.Ino {
		release()
		return nil, errors.New("inherited worker lock belongs to another root")
	}
	locked, err := rootOwnerTryLock(file, false)
	if err == nil && !locked {
		err = unix.EWOULDBLOCK
	}
	if err != nil {
		release()
		return nil, fmt.Errorf("retain inherited worker root ownership: %w", err)
	}
	owner := newWorkerRootOwner(root, lock)
	owner.attempt = attempt
	if _, err := owner.SetReexecInheritance(false); err != nil {
		owner.Release()
		return nil, err
	}
	return owner, nil
}

// PrepareStartup redirects stderr into worker.log. A fresh start first copies
// the previous run's worker.log, which may end in a panic trace, to
// worker.previous.log, then truncates worker.log in place. Copying rather
// than renaming keeps worker.log where it is throughout, so it never goes
// missing. When the copy fails, the new run appends to worker.log instead,
// so the previous run's output is not lost and the tail is still the
// current run's. Only the owner may replace the shared diagnostic log or
// startup records.
func (o *WorkerRootOwner) PrepareStartup(reexec bool) error {
	keepExisting := reexec
	if !reexec {
		o.ClearStartupRecords()
		if err := o.keepPreviousLog(); err != nil {
			core.DiagnosticStderr("Mjolnir: could not keep the previous worker.log; appending to it: %v", err)
			keepExisting = true
		}
	}
	flags := os.O_CREATE | os.O_WRONLY
	if keepExisting {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	log, err := os.OpenFile(filepath.Join(o.root, "worker.log"), flags, 0o666)
	if err != nil {
		core.DiagnosticStderr("Mjolnir: could not open worker.log; retaining inherited stderr: %v", err)
		return nil
	}
	defer log.Close() //nolint:errcheck // dup2 made stderr its own copy; nothing is written through this descriptor
	// dup2 installs the open log as stderr; log remains valid here.
	if err := unix.Dup2(int(log.Fd()), unix.Stderr); err != nil {
		core.DiagnosticStderr("Mjolnir: could not redirect worker log: %v", err)
	}
	return nil
}

// keepPreviousLog streams worker.log into worker.previous.log, replacing it
// atomically, so a failed copy never leaves a partial previous log.
func (o *WorkerRootOwner) keepPreviousLog() error {
	source, err := os.Open(filepath.Join(o.root, "worker.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer source.Close() //nolint:errcheck // read-only handle
	root, err := core.ConfinedDirOpenRoot(o.root)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // directory handle: nothing is written through it
	if _, err := root.WriteAtomicallyFromReader("worker.previous.log", source, nil, core.PublishReplace); err != nil {
		return err
	}
	return nil
}
