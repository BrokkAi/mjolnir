// Part of the port of mj-core's LocalWriteHalf::try_write on Unix, where a
// local stream is a Unix domain socket.

//go:build unix

package worker

import (
	"errors"
	"net"
	"syscall"
)

// tryWriteStream makes one write attempt on stream without waiting; a full
// buffer is errStreamWouldBlock.
func tryWriteStream(stream net.Conn, data []byte) (int, error) {
	conn, ok := stream.(syscall.Conn)
	if !ok {
		return 0, errors.New("relay stream has no raw socket")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	for {
		var count int
		var writeErr error
		if err := raw.Write(func(fd uintptr) bool {
			count, writeErr = syscall.Write(int(fd), data)
			// One attempt: a full buffer is the caller's to report, not
			// this call's to wait out.
			return true
		}); err != nil {
			return 0, err
		}
		switch {
		case errors.Is(writeErr, syscall.EINTR):
			continue
		case errors.Is(writeErr, syscall.EAGAIN):
			return 0, errStreamWouldBlock
		case writeErr != nil:
			return 0, writeErr
		}
		return count, nil
	}
}
