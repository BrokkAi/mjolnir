// Port of mj-core/src/local_sockets.rs: log_socket_operation, SocketGuard and
// bind_owned_unix_listener, which exist only on Unix.

//go:build unix

package core

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// LogSocketOperation records what the filesystem says about a socket path
// around an operation on it. It captures both sides: overlay filesystems can
// report a successful operation while subsequent path lookup still exposes
// an old inode.
func LogSocketOperation(path, operation string, operationError error) {
	info, lookupError := os.Lstat(path)
	attributes := []any{
		"socket", path,
		"operation", operation,
		"success", operationError == nil,
		"errno", socketErrno(operationError),
		"error", socketErrorText(operationError),
	}
	var stat *syscall.Stat_t
	if lookupError == nil {
		stat, _ = info.Sys().(*syscall.Stat_t)
	}
	if stat != nil {
		attributes = append(attributes,
			"inode", stat.Ino,
			"links", uint64(stat.Nlink),
			"mode", uint32(stat.Mode),
			"device", uint64(stat.Dev),
			"file_type", info.Mode().Type().String(),
		)
	} else {
		attributes = append(attributes, "inode", nil, "links", nil, "mode", nil, "device", nil, "file_type", nil)
	}
	attributes = append(attributes,
		"lookup_errno", socketErrno(lookupError),
		"pid", os.Getpid(),
	)
	slog.Info("unix socket operation", attributes...)
}

// socketErrno is the OS error number behind err, or nil.
func socketErrno(err error) any {
	var errno syscall.Errno
	if err != nil && errors.As(err, &errno) {
		return int(errno)
	}
	return nil
}

func socketErrorText(err error) any {
	if err == nil {
		return nil
	}
	return err.Error()
}

// BindOwnedUnixListener binds an owner-only worker socket and retains its
// full path for cleanup.
func BindOwnedUnixListener(path string) (*net.UnixListener, *SocketGuard, error) {
	if !filepath.IsAbs(path) {
		directory, err := os.Getwd()
		if err != nil {
			return nil, nil, err
		}
		// PathBuf::join: appended as written, not cleaned.
		if !strings.HasSuffix(directory, string(filepath.Separator)) {
			directory += string(filepath.Separator)
		}
		path = directory + path
	}
	listener, err := BindUnixListener(path)
	if err != nil {
		return nil, nil, err
	}
	guard := &SocketGuard{path: path}
	if err := os.Chmod(guard.path, 0o600); err != nil {
		_ = listener.Close()
		guard.Drop()
		return nil, nil, fmt.Errorf("restrict unix socket %s: %w", guard.path, err)
	}
	return listener, guard, nil
}

// BindOwnedLocalListener binds an owner-only worker socket and retains its
// full path for cleanup. On Unix it is a Unix domain socket.
func BindOwnedLocalListener(path string) (*LocalListener, *SocketGuard, error) {
	listener, guard, err := BindOwnedUnixListener(path)
	if err != nil {
		return nil, nil, err
	}
	return &LocalListener{inner: listener}, guard, nil
}

// finishWithin: a Unix socket needs no handshake, and its peer is the owner
// by file permission.
func (p *LocalPendingConn) finishWithin(time.Duration) (net.Conn, error) {
	return p.conn, nil
}

// ConnectLocalStream connects to the local socket at path.
func ConnectLocalStream(path string) (net.Conn, error) {
	return ConnectUnixStream(path)
}

// ConnectLocalStreamDeadline bounds connection establishment by deadline.
func ConnectLocalStreamDeadline(path string, deadline time.Time) (net.Conn, error) {
	return withShortSocketName(path, func(short string) (net.Conn, error) {
		return (&net.Dialer{Deadline: deadline}).Dial("unix", short)
	})
}
