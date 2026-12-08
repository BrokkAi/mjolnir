// Part of the port of mj-core's LocalWriteHalf::try_write on Windows, where a
// local stream is an authenticated loopback TCP connection.

//go:build windows

package worker

import (
	"errors"
	"net"
	"time"
)

// tryWriteDeadline is how long an attempt may take to hand bytes to the
// socket. A Windows socket here is in blocking mode, so a write that finds
// room returns at once and one that finds none would wait for the peer; the
// deadline turns that wait into errStreamWouldBlock.
const tryWriteDeadline = time.Millisecond

// tryWriteStream makes one write attempt on stream without waiting for the
// peer; a full buffer is errStreamWouldBlock.
func tryWriteStream(stream net.Conn, data []byte) (int, error) {
	if err := stream.SetWriteDeadline(time.Now().Add(tryWriteDeadline)); err != nil {
		return 0, err
	}
	count, err := stream.Write(data)
	if resetErr := stream.SetWriteDeadline(time.Time{}); resetErr != nil && err == nil {
		err = resetErr
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		if count == 0 {
			return 0, errStreamWouldBlock
		}
		return count, nil
	}
	return count, err
}
