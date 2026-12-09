// Part of the port of mj-core's LocalWriteHalf::try_write on Windows, where a
// local stream is an authenticated loopback TCP connection.

//go:build windows

package worker

import (
	"errors"
	"math"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fionbio is winsock2.h's FIONBIO, the control code that turns a socket's
// non-blocking mode on or off.
const fionbio = 0x8004667e

// tryWriteStream makes one write attempt on stream without waiting for the
// peer; a full buffer is errStreamWouldBlock.
//
// Go opens Windows sockets for overlapped I/O and leaves them in blocking
// mode, so a plain send would wait for the peer. The attempt therefore puts
// the socket in non-blocking mode for one synchronous send, which is what
// tokio's try_write does on its always non-blocking socket, and puts it back.
// It runs inside RawConn.Write, which holds the connection's write lock, so no
// other write meets the non-blocking socket; Go's own reads and writes are
// overlapped and do not depend on the mode.
func tryWriteStream(stream net.Conn, data []byte) (int, error) {
	conn, ok := stream.(syscall.Conn)
	if !ok {
		return 0, errors.New("relay stream has no raw socket")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, nil
	}
	var sent uint32
	var sendErr error
	if err := raw.Write(func(handle uintptr) bool {
		socket := windows.Handle(handle)
		if sendErr = setSocketNonBlocking(socket, true); sendErr != nil {
			return true
		}
		buffer := windows.WSABuf{Len: uint32(min(len(data), math.MaxInt32)), Buf: &data[0]}
		sendErr = windows.WSASend(socket, &buffer, 1, &sent, 0, nil, nil)
		// A socket left in non-blocking mode is not the connection the rest
		// of the worker was given, so failing to restore it fails the write.
		if restoreErr := setSocketNonBlocking(socket, false); restoreErr != nil && sendErr == nil {
			sendErr = restoreErr
		}
		// One attempt: a full buffer is the caller's to report, not this
		// call's to wait out.
		return true
	}); err != nil {
		return 0, err
	}
	switch {
	case errors.Is(sendErr, windows.WSAEWOULDBLOCK):
		return 0, errStreamWouldBlock
	case sendErr != nil:
		return 0, sendErr
	}
	return int(sent), nil
}

// setSocketNonBlocking is ioctlsocket(socket, FIONBIO, &mode).
func setSocketNonBlocking(socket windows.Handle, nonBlocking bool) error {
	var mode, returned uint32
	if nonBlocking {
		mode = 1
	}
	return windows.WSAIoctl(socket, fionbio, (*byte)(unsafe.Pointer(&mode)), uint32(unsafe.Sizeof(mode)), nil, 0, &returned, nil, 0)
}
