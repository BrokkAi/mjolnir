package workermcp

import (
	"net"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type testLocalListener struct {
	listener *core.LocalListener
	guard    *core.SocketGuard
}

func (l *testLocalListener) Accept() (net.Conn, error) {
	pending, err := l.listener.AcceptPending()
	if err != nil {
		return nil, err
	}
	return pending.Finish()
}
func (l *testLocalListener) Close() error                  { err := l.listener.Close(); l.guard.Drop(); return err }
func (l *testLocalListener) Addr() net.Addr                { return l.listener.Addr() }
func (l *testLocalListener) SetDeadline(t time.Time) error { return l.listener.SetDeadline(t) }
func listenLocal(t *testing.T, path string) *testLocalListener {
	t.Helper()
	l, g, err := core.BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	return &testLocalListener{l, g}
}
