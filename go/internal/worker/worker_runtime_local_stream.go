// Part of the port of mj-core's LocalStream use in mj-worker/src/worker_runtime
// and stand_in_relay.rs: a local stream is a Unix socket connection, or on
// Windows an authenticated loopback TCP connection.

package worker

import (
	"errors"
	"net"
)

// localStreamWriter is a local stream's write half; CloseWrite ends the write
// direction only (Rust: AsyncWriteExt::shutdown).
type localStreamWriter struct{ net.Conn }

// CloseWrite ends the write direction of the stream.
func (w localStreamWriter) CloseWrite() error {
	return closeLocalStreamWrite(w.Conn)
}

// closeLocalStreamWrite half-closes a Unix or TCP stream.
func closeLocalStreamWrite(conn net.Conn) error {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return conn.Close()
}

// errStreamWouldBlock is a write attempt that found the peer's buffer full.
var errStreamWouldBlock = errors.New("local stream write would block")
