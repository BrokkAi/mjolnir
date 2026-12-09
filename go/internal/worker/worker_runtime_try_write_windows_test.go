//go:build windows

package worker

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// The backpressure test that drives tryWriteStream through the worker
// (TestQuiescenceBackpressuredReplyReleasesShutdown) is Linux only, as its
// Rust original was (`#[cfg(target_os = "linux")]`), so this is the only
// place the Windows attempt meets a full socket: a loopback TCP pair, which
// is what a local stream is on Windows.
func TestTryWriteStreamReportsAFullLoopbackSocketWithoutWaitingForThePeer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// The worker's connection has a read pending while it replies; the
	// attempts below must not disturb it.
	type read struct {
		data []byte
		err  error
	}
	pending := make(chan read, 1)
	go func() {
		data := make([]byte, 5)
		_, err := io.ReadFull(server, data)
		pending <- read{data, err}
	}()

	// Nobody reads the client, so the peer's buffers fill and an attempt
	// must say so instead of waiting; an attempt that waited would hang here.
	filler := make([]byte, 65536)
	filled := 0
	giveUp := time.Now().Add(time.Minute)
	for {
		count, err := tryWriteStream(server, filler)
		if errors.Is(err, errStreamWouldBlock) {
			break
		}
		if err != nil {
			t.Fatalf("fill socket after %d bytes: %v", filled, err)
		}
		if count == 0 {
			t.Fatalf("socket closed while filling after %d bytes", filled)
		}
		filled += count
		if time.Now().After(giveUp) {
			t.Fatalf("the socket still accepted writes after %d bytes", filled)
		}
	}
	if filled <= len(filler) {
		t.Fatalf("the socket pushed back after only %d bytes", filled)
	}

	// Once the peer has read everything, the socket has room again and the
	// same attempt delivers.
	if _, err := io.CopyN(io.Discard, client, int64(filled)); err != nil {
		t.Fatalf("drain %d bytes: %v", filled, err)
	}
	count, err := tryWriteStream(server, []byte("after"))
	if err != nil || count != len("after") {
		t.Fatalf("write after the peer drained = %d, %v", count, err)
	}

	// The connection is still an ordinary one for the rest of the worker: a
	// plain write goes out behind the attempt's bytes, and the read that was
	// pending all along completes.
	if _, err := server.Write([]byte("plain")); err != nil {
		t.Fatalf("plain write after the attempts: %v", err)
	}
	received := make([]byte, len("afterplain"))
	if _, err := io.ReadFull(client, received); err != nil || string(received) != "afterplain" {
		t.Fatalf("peer read %q, %v", received, err)
	}
	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-pending:
		if got.err != nil || string(got.data) != "hello" {
			t.Fatalf("pending read = %q, %v", got.data, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the read pending during the attempts never completed")
	}
}
