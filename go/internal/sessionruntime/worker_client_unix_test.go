// The `#[cfg(unix)]` proxy-cancellation test of
// mj-session-runtime/src/worker_client/tests.rs.

//go:build unix

package sessionruntime

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1625: cancelling RelayClient::connect waited for detach grace on a detached thread and leaked sleep proxies on process exit.
func TestCancellingConnectBeforeHandshakeStopsProxyImmediately(t *testing.T) {
	temp := t.TempDir()
	fifo := filepath.Join(temp, "proxy-alive.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	spec := core.NewCommandSpec("sh", []string{"-c", `exec 3>"$FIFO"; exec sleep 600`})
	spec.Env = map[string]string{"FIFO": fifo}

	type opened struct {
		file *os.File
		err  error
	}
	opening := make(chan opened, 1)
	go func() {
		file, err := os.Open(fifo)
		opening <- opened{file, err}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	connected := make(chan struct{})
	go func() {
		defer close(connected)
		if client, err := connectWithTimeout(ctx, &spec, SessionID, 30*time.Second); err == nil {
			client.Close()
		}
	}()
	var reader *os.File
	select {
	case result := <-opening:
		if result.err != nil {
			t.Fatal(result.err)
		}
		reader = result.file
	case <-time.After(5 * time.Second):
		t.Fatal("proxy must open the sentinel FIFO")
	}
	defer reader.Close()

	cancel()
	<-connected

	// The kernel closes the proxy's write end of the FIFO as soon as the proxy
	// is killed, even if container PID 1 does not reap zombies. Confirm it
	// closes well before relayProxyDetachGrace.
	eof := make(chan int, 1)
	go func() {
		var buffer [1]byte
		count, _ := reader.Read(buffer[:])
		eof <- count
	}()
	select {
	case count := <-eof:
		if count != 0 {
			t.Fatalf("killed proxy must close the sentinel FIFO: read %d bytes", count)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancelled connect must kill its proxy immediately without waiting for detach grace")
	}
}
