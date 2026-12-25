package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

// peerConn is the peer's end of a connection. ended is closed when the server
// closes its own end, which a peer that does not read cannot see.
type peerConn struct {
	net.Conn
	ended <-chan struct{}
}

type servedConn struct {
	net.Conn
	end func()
}

func (c servedConn) Close() error {
	c.end()
	return c.Conn.Close()
}

// withPipeServer runs the server that both of the daemon's HTTP listeners use,
// on a synctest clock, and hands test the way to connect to it. A certificate
// makes it the viewer's TLS listener.
func withPipeServer(t *testing.T, certificate *tls.Certificate, test func(t *testing.T, connect func() peerConn)) {
	synctest.Test(t, func(t *testing.T) {
		options := newTestServer(t, anySnapshot()).options
		if certificate != nil {
			options.tlsConfig = &tls.Config{Certificates: []tls.Certificate{*certificate}}
		}
		options.SetSubagentBackend(&noEventsBackend{})
		closed, closeListener := context.WithCancel(t.Context())
		listener := &pipeListener{connections: make(chan net.Conn), closed: closed, close: closeListener}
		ctx, stop := context.WithCancel(t.Context())
		served := make(chan error, 1)
		go func() { served <- RunServerOnListener(ctx, options, listener) }()
		test(t, func() peerConn {
			ours, theirs := net.Pipe()
			ended := make(chan struct{})
			listener.connections <- servedConn{Conn: theirs, end: sync.OnceFunc(func() { close(ended) })}
			return peerConn{Conn: ours, ended: ended}
		})
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
}

// testCertificate is the self-signed one that httptest carries.
func testCertificate() *tls.Certificate {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	return &server.TLS.Certificates[0]
}

// Another container on the daemon's network reaches the HTTP port without a
// credential. Whatever it leaves unsent, its connection must end (#2606).
func TestAPeerWithoutACredentialCannotKeepAnIdleConnection(t *testing.T) {
	for _, test := range []struct {
		name   string
		sent   string
		limit  time.Duration
		answer string
	}{
		{name: "nothing", limit: headerTimeout},
		{name: "half a header", sent: "GET / HTTP/1.1\r\nHost: mj\r\n", limit: headerTimeout},
		{name: "no second request", sent: "GET /icon.svg HTTP/1.1\r\nHost: mj\r\n\r\n", limit: strangerTimeout, answer: "200 OK"},
		{name: "no HTTP/2 request", sent: http2Preface + http2Frame(4, 0, 0, ""), limit: strangerTimeout},
		{name: "refused body", sent: "POST /api/v1/sessions HTTP/1.1\r\nHost: mj\r\nContent-Length: 9\r\n\r\n", limit: strangerTimeout},
		{name: "refused body, wrong token", sent: "POST /api/v1/sessions HTTP/1.1\r\nHost: mj\r\nAuthorization: Bearer wrong\r\nContent-Length: 9\r\n\r\n", limit: strangerTimeout},
		{name: "refused chunked body", sent: "POST /api/v1/sessions HTTP/1.1\r\nHost: mj\r\nTransfer-Encoding: chunked\r\n\r\n", limit: strangerTimeout},
		{name: "body for an unknown path", sent: "POST /nowhere HTTP/1.1\r\nHost: mj\r\nContent-Length: 9\r\n\r\n", limit: strangerTimeout},
		{name: "sign-in body", sent: "POST /auth/session HTTP/1.1\r\nHost: mj\r\nContent-Type: application/json\r\nContent-Length: 9\r\n\r\n", limit: strangerTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			withPipeServer(t, nil, func(t *testing.T, connect func() peerConn) {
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

// The limit counts from the last byte, not from the start (#2606).
func TestAPeerWithoutACredentialIsClosedAfterItsLastByte(t *testing.T) {
	withPipeServer(t, nil, func(t *testing.T, connect func() peerConn) {
		peer := connect()
		defer peer.Close()
		reader := bufio.NewReader(peer)
		for i := range 5 {
			if i > 0 {
				time.Sleep(strangerTimeout - time.Second)
			}
			if _, err := io.WriteString(peer, "GET /icon.svg HTTP/1.1\r\nHost: mj\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, response.Body); err != nil {
				t.Fatal(err)
			}
		}
		last := time.Now()
		select {
		case <-peer.ended:
		case <-time.After(24 * time.Hour):
			t.Fatal("the connection was still open after a day")
		}
		if held := time.Since(last); held != strangerTimeout {
			t.Errorf("the connection stayed open for %v after its last byte, want %v", held, strangerTimeout)
		}
	})
}

// The timer's call can start just before a byte or a credential arrives and
// take the lock just after, and it can come early. Calling expire directly
// stands for that call.
func TestALateOrEarlyTimerDoesNotDecideOnOldState(t *testing.T) {
	for _, test := range []struct {
		name  string
		at    time.Duration
		event func(*strangerConn)
		// closes is when the connection must end, or zero for never.
		closes time.Duration
	}{
		{name: "after a credential", at: strangerTimeout - 1, event: (*strangerConn).recognize},
		{name: "after a byte", at: strangerTimeout - 1, event: func(c *strangerConn) { c.count(1) }, closes: 2*strangerTimeout - 1},
		{name: "early", at: time.Second, event: func(*strangerConn) {}, closes: strangerTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				closed, closeListener := context.WithCancel(t.Context())
				defer closeListener()
				listener := &pipeListener{connections: make(chan net.Conn, 1), closed: closed, close: closeListener}
				ours, theirs := net.Pipe()
				defer ours.Close()
				ended := make(chan struct{})
				listener.connections <- servedConn{Conn: theirs, end: sync.OnceFunc(func() { close(ended) })}
				accepted, err := strangerListener{listener}.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer accepted.Close()
				began := time.Now()
				time.Sleep(test.at)
				guarded := accepted.(*strangerConn)
				test.event(guarded)
				guarded.expire()
				select {
				case <-ended:
					if held := time.Since(began); held != test.closes {
						t.Errorf("the connection closed after %v, want %v", held, test.closes)
					}
				case <-time.After(24 * time.Hour):
					if test.closes != 0 {
						t.Errorf("the connection was still open after a day, want it closed after %v", test.closes)
					}
				}
			})
		})
	}
}

const http2Preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

func http2Frame(kind, flags, stream byte, payload string) string {
	return string([]byte{0, byte(len(payload) >> 8), byte(len(payload)), kind, flags, 0, 0, 0, stream}) + payload
}

// http2Get is a HEADERS frame with one GET, in HPACK without compression.
func http2Get(stream byte, path string) string {
	return http2Frame(1, 5, stream, "\x82\x86\x04"+string([]byte{byte(len(path))})+path+"\x01\x02mj")
}

// largestAsset is the path and size of the largest file that the viewer serves
// without a credential.
func largestAsset(t *testing.T) (path string, size int64) {
	t.Helper()
	const directory = "data/web/dist/assets"
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > size {
			path, size = "/assets/"+entry.Name(), info.Size()
		}
	}
	return path, size
}

// A peer can also stop taking part once its headers are complete: it leaves a
// body unsent, or does not take the answer. net/http answers the first two
// requests itself, so no handler sees them (#2606).
func TestAPeerWithoutACredentialCannotStallARequest(t *testing.T) {
	asset, _ := largestAsset(t)
	// The windows of one stream and of the connection, opened as far as they go.
	const wideOpen = "\x7f\xff\x00\x00"
	openWindows := http2Preface + http2Frame(4, 0, 0, "\x00\x04"+wideOpen) + http2Frame(8, 0, 0, wideOpen)
	for _, listener := range []struct {
		name        string
		certificate *tls.Certificate
	}{{name: "plain"}, {name: "TLS", certificate: testCertificate()}} {
		for _, test := range []struct {
			name     string
			protocol string
			sent     string
			reads    bool
		}{
			{name: "OPTIONS * with an unsent body", protocol: "http/1.1", sent: "OPTIONS * HTTP/1.1\r\nHost: mj\r\nContent-Length: 9\r\n\r\n", reads: true},
			{name: "unknown expectation with an unsent body", protocol: "http/1.1", sent: "POST / HTTP/1.1\r\nHost: mj\r\nExpect: x\r\nContent-Length: 9\r\n\r\n", reads: true},
			{name: "HTTP/1.1, nothing read", protocol: "http/1.1", sent: "GET " + asset + " HTTP/1.1\r\nHost: mj\r\n\r\n"},
			{name: "HTTP/2, no request and nothing read", protocol: "h2", sent: openWindows},
			{name: "HTTP/2, window never opened", protocol: "h2", sent: http2Preface + http2Frame(4, 0, 0, "") + http2Get(1, asset), reads: true},
			{name: "HTTP/2, nothing read", protocol: "h2", sent: openWindows + http2Get(1, asset)},
		} {
			t.Run(listener.name+", "+test.name, func(t *testing.T) {
				withPipeServer(t, listener.certificate, func(t *testing.T, connect func() peerConn) {
					served := connect()
					defer served.Close()
					var peer net.Conn = served
					began := time.Now()
					if listener.certificate != nil {
						secure := tls.Client(served, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{test.protocol}})
						if err := secure.Handshake(); err != nil {
							t.Fatal(err)
						}
						peer = secure
					}
					go func() { _, _ = io.WriteString(peer, test.sent) }()
					if test.reads {
						go func() { _, _ = io.Copy(io.Discard, peer) }()
					}
					select {
					case <-served.ended:
					case <-time.After(24 * time.Hour):
						t.Fatal("the connection was still open after a day")
					}
					if held := time.Since(began); held < strangerTimeout || held > strangerTimeout+time.Second {
						t.Errorf("the connection stayed open for %v, want %v", held, strangerTimeout)
					}
				})
			})
		}
	}
}

// The limits above must not reach a request that has a credential, however
// long it takes, nor cut off a client that reuses its connection.
func TestIdleLimitsSpareAuthenticatedRequestsAndReusedConnections(t *testing.T) {
	const authorized = " HTTP/1.1\r\nHost: mj\r\nAuthorization: Bearer test-api-token\r\n"

	t.Run("event stream", func(t *testing.T) {
		withPipeServer(t, nil, func(t *testing.T, connect func() peerConn) {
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
		withPipeServer(t, nil, func(t *testing.T, connect func() peerConn) {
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

	// 170 bytes a second is slower than any phone, and 33 minutes for the
	// largest asset, but the download never stops.
	t.Run("slow download without a credential", func(t *testing.T) {
		asset, size := largestAsset(t)
		withPipeServer(t, nil, func(t *testing.T, connect func() peerConn) {
			peer := connect()
			defer peer.Close()
			go func() { _, _ = io.WriteString(peer, "GET "+asset+" HTTP/1.1\r\nHost: mj\r\n\r\n") }()
			response, err := http.ReadResponse(bufio.NewReaderSize(peer, 1000), nil)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			var received int64
			for buffer := make([]byte, 1000); ; time.Sleep(6 * time.Second) {
				n, err := response.Body.Read(buffer)
				received += int64(n)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("the download ended after %v and %d of %d bytes: %v", time.Since(began), received, size, err)
				}
			}
			if received != size {
				t.Errorf("received %d bytes, want %d", received, size)
			}
		})
	})

	// The viewer loads its page, and only then sends a credential, on the same
	// connection. From then on the connection may be silent, between requests
	// and in a stream.
	for _, listener := range []struct {
		name        string
		certificate *tls.Certificate
		protocols   func(*http.Protocols)
		proto       string
	}{
		{name: "HTTP/1.1", protocols: func(p *http.Protocols) { p.SetHTTP1(true) }, proto: "HTTP/1.1"},
		{name: "HTTP/2", protocols: func(p *http.Protocols) { p.SetUnencryptedHTTP2(true) }, proto: "HTTP/2.0"},
		{name: "HTTP/1.1 over TLS", certificate: testCertificate(), protocols: func(p *http.Protocols) { p.SetHTTP1(true) }, proto: "HTTP/1.1"},
		{name: "HTTP/2 over TLS", certificate: testCertificate(), protocols: func(p *http.Protocols) { p.SetHTTP2(true) }, proto: "HTTP/2.0"},
	} {
		t.Run("silent for hours after a credential, "+listener.name, func(t *testing.T) {
			withPipeServer(t, listener.certificate, func(t *testing.T, connect func() peerConn) {
				dialled := 0
				// This client never closes an idle connection itself.
				transport := &http.Transport{
					Protocols:       new(http.Protocols),
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
					DialContext: func(context.Context, string, string) (net.Conn, error) {
						dialled++
						return connect(), nil
					},
				}
				listener.protocols(transport.Protocols)
				defer transport.CloseIdleConnections()
				scheme := "http"
				if listener.certificate != nil {
					scheme = "https"
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				do := func(method, path, token, body string) *http.Response {
					request, err := http.NewRequestWithContext(ctx, method, scheme+"://mj"+path, strings.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					if token != "" {
						request.Header.Set("Authorization", "Bearer "+token)
					}
					response, err := transport.RoundTrip(request)
					if err != nil {
						t.Fatal(err)
					}
					return response
				}
				for _, request := range []struct{ method, path, token, body string }{
					{method: http.MethodGet, path: "/icon.svg"},
					{method: http.MethodPost, path: "/nowhere", body: "body"},
					{method: http.MethodGet, path: "/icon.svg", token: "test-api-token"},
				} {
					response := do(request.method, request.path, request.token, request.body)
					if _, err := io.Copy(io.Discard, response.Body); err != nil {
						t.Fatal(err)
					}
					_ = response.Body.Close()
				}
				time.Sleep(time.Hour)
				stream := do(http.MethodGet, "/api/v1/events", "test-api-token", "")
				if stream.StatusCode != http.StatusOK || stream.Proto != listener.proto || dialled != 1 {
					t.Fatalf("stream: %s over %s on connection %d", stream.Status, stream.Proto, dialled)
				}
				ended := make(chan error, 1)
				go func() {
					_, err := io.Copy(io.Discard, stream.Body)
					ended <- err
				}()
				began := time.Now()
				select {
				case err := <-ended:
					t.Errorf("the event stream ended after %v: %v", time.Since(began), err)
				case <-time.After(time.Hour):
					// Closing the body while it is read would block on a mutex,
					// which stops the bubble's clock.
					cancel()
					<-ended //nolint:errcheck // the test cancelled the stream
				}
			})
		})
	}

	// net/http's client drops a connection it has not used for 90 seconds, and
	// must be the one that does.
	t.Run("reused connection", func(t *testing.T) {
		withPipeServer(t, nil, func(t *testing.T, connect func() peerConn) {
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
