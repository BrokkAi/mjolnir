package worker

import (
	"net"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// testLocalListener serves a worker's local socket in a test the way a
// worker does (core.BindOwnedLocalListener), so the product's
// core.ConnectLocalStream reaches it: a Unix socket at the path, or on
// Windows a loopback port named by a descriptor file at the path.
type testLocalListener struct{ listener *core.LocalListener }

func testListenLocal(t *testing.T, path string) *testLocalListener {
	t.Helper()
	listener, _, err := core.BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	return &testLocalListener{listener: listener}
}

// Accept accepts the next connection and authenticates it as a worker does.
func (l *testLocalListener) Accept() (net.Conn, error) {
	pending, err := l.listener.AcceptPending()
	if err != nil {
		return nil, err
	}
	return pending.Finish()
}

// Close stops listening; the socket's file stays, as a worker's does until
// its guard removes it.
func (l *testLocalListener) Close() error { return l.listener.Close() }
