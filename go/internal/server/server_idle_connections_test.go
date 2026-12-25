package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// pipeListener serves in-memory connections, so that a synctest bubble's clock
// drives the server's deadlines.
type pipeListener struct {
	connections chan net.Conn
	closed      context.Context
	close       context.CancelFunc
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed.Done():
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.close()
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// noEventsBackend has an empty event history. The real one reads the store,
// whose goroutines live outside the bubble.
type noEventsBackend struct{ viewerTestBackend }

func (*noEventsBackend) Events(context.Context, core.ApiEventFilter, *uint64) (core.ApiEventPage, error) {
	return core.ApiEventPage{}, nil
}

// withPipeServer runs the server that both of the daemon's HTTP listeners use,
// on a synctest clock, and hands test the way to connect to it.
func withPipeServer(t *testing.T, test func(t *testing.T, connect func() net.Conn)) {
	synctest.Test(t, func(t *testing.T) {
		options := newTestServer(t, anySnapshot()).options
		options.SetSubagentBackend(&noEventsBackend{})
		closed, closeListener := context.WithCancel(t.Context())
		listener := &pipeListener{connections: make(chan net.Conn), closed: closed, close: closeListener}
		ctx, stop := context.WithCancel(t.Context())
		served := make(chan error, 1)
		go func() { served <- RunServerOnListener(ctx, options, listener) }()
		test(t, func() net.Conn {
			ours, theirs := net.Pipe()
			listener.connections <- theirs
			return ours
		})
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
}

// Another container on the daemon's network reaches the HTTP port without a
// credential. Whatever it leaves unsent, its connection must end (#2606).
func TestAPeerWithoutACredentialCannotKeepAnIdleConnection(t *testing.T) {
	const http2Preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	for _, test := range []struct {
		name   string
		sent   string
		limit  time.Duration
		answer string
	}{
		{name: "nothing", limit: unauthenticatedTimeout},
		{name: "half a header", sent: "GET / HTTP/1.1\r\nHost: mj\r\n", limit: unauthenticatedTimeout},
		{name: "no second request", sent: "GET /icon.svg HTTP/1.1\r\nHost: mj\r\n\r\n", limit: keepAliveTimeout, answer: "200 OK"},
		{name: "no HTTP/2 request", sent: http2Preface + "\x00\x00\x00\x04\x00\x00\x00\x00\x00", limit: keepAliveTimeout},
		{name: "refused body", sent: "POST /api/v1/sessions HTTP/1.1\r\nHost: mj\r\nContent-Length: 9\r\n\r\n", limit: unauthenticatedTimeout, answer: "401 Unauthorized"},
		{name: "refused body, wrong token", sent: "POST /api/v1/sessions HTTP/1.1\r\nHost: mj\r\nAuthorization: Bearer wrong\r\nContent-Length: 9\r\n\r\n", limit: unauthenticatedTimeout, answer: "401 Unauthorized"},
		{name: "refused chunked body", sent: "POST /api/v1/sessions HTTP/1.1\r\nHost: mj\r\nTransfer-Encoding: chunked\r\n\r\n", limit: unauthenticatedTimeout, answer: "401 Unauthorized"},
		{name: "body for an unknown path", sent: "POST /nowhere HTTP/1.1\r\nHost: mj\r\nContent-Length: 9\r\n\r\n", limit: unauthenticatedTimeout, answer: "404 Not Found"},
		{name: "sign-in body", sent: "POST /auth/session HTTP/1.1\r\nHost: mj\r\nContent-Type: application/json\r\nContent-Length: 9\r\n\r\n", limit: unauthenticatedTimeout, answer: "400 Bad Request"},
	} {
		t.Run(test.name, func(t *testing.T) {
			withPipeServer(t, func(t *testing.T, connect func() net.Conn) {
				peer := connect()
				defer peer.Close()
				began := time.Now()
				go func() { _, _ = io.WriteString(peer, test.sent) }()
				// Longer than any of the limits: only the server can end the read.
				if err := peer.SetReadDeadline(began.Add(24 * time.Hour)); err != nil {
					t.Fatal(err)
				}
				answer, err := io.ReadAll(peer)
				if err != nil {
					t.Fatalf("the connection was still open after a day: %v", err)
				}
				// net/http takes up to a second more to say goodbye.
				if held := time.Since(began); held < test.limit || held > test.limit+time.Second {
					t.Errorf("the connection stayed open for %v, want %v", held, test.limit)
				}
				if !strings.Contains(string(answer), test.answer) {
					t.Errorf("answer = %q, want %s", answer, test.answer)
				}
			})
		})
	}
}

// The limits above must not reach a request that has a credential, however
// long it takes, nor cut off a client that reuses its connection.
func TestIdleLimitsSpareAuthenticatedRequestsAndReusedConnections(t *testing.T) {
	const authorized = " HTTP/1.1\r\nHost: mj\r\nAuthorization: Bearer test-api-token\r\n"

	t.Run("event stream", func(t *testing.T) {
		withPipeServer(t, func(t *testing.T, connect func() net.Conn) {
			peer := connect()
			defer peer.Close()
			if _, err := io.WriteString(peer, "GET /api/v1/events"+authorized+"\r\n"); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(peer), nil)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %s", response.Status)
			}
			began := time.Now()
			ended := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, response.Body)
				ended <- err
			}()
			select {
			case err := <-ended:
				t.Errorf("the event stream ended after %v: %v", time.Since(began), err)
			case <-time.After(time.Hour):
				_ = peer.Close()
				<-ended //nolint:errcheck // the test closed the stream
			}
		})
	})

	t.Run("slow upload", func(t *testing.T) {
		withPipeServer(t, func(t *testing.T, connect func() net.Conn) {
			peer := connect()
			defer peer.Close()
			// The answer shows that the server read the body to its end: the
			// JSON is invalid only there.
			body := strings.Repeat(" ", 9) + "x"
			go func() {
				_, _ = io.WriteString(peer, "POST /api/v1/wiki/search"+authorized+"Content-Type: application/json\r\nContent-Length: 10\r\n\r\n")
				for i := range body {
					time.Sleep(6 * time.Minute)
					_, _ = io.WriteString(peer, body[i:i+1])
				}
			}()
			response, err := http.ReadResponse(bufio.NewReader(peer), nil)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if want := "expected value at line 1 column 10"; !strings.Contains(string(answer), want) {
				t.Errorf("answer = %s %q, want %q", response.Status, answer, want)
			}
		})
	})

	// net/http's client drops a connection it has not used for 90 seconds, and
	// must be the one that does.
	t.Run("reused connection", func(t *testing.T) {
		withPipeServer(t, func(t *testing.T, connect func() net.Conn) {
			dialled := 0
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.Proxy = nil
			transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
				dialled++
				if dialled > 1 {
					return nil, errors.New("the daemon closed a connection its client still held")
				}
				return connect(), nil
			}
			defer transport.CloseIdleConnections()
			for range 3 {
				response, err := (&http.Client{Transport: transport}).Get("http://mj/icon.svg")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, response.Body); err != nil {
					t.Fatal(err)
				}
				if err := response.Body.Close(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(transport.IdleConnTimeout - time.Second)
			}
		})
	})
}
