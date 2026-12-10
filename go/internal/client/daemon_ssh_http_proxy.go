// Port of mj-client/src/daemon/ssh_http_proxy.rs.
//
// Bind the remote bearer credential to a proven HTTP/1.1 connection.
//
// The client side is net/http's server where Rust has hyper's, and it takes
// a few inputs differently: it answers an unknown `Expect` with 417 and a
// request without Host with 400 instead of forwarding them, answers
// `OPTIONS *` itself, and forwards a `//x` request target as `://x`
// (URL.RequestURI). Mjolnir's own clients never send any of these.

package client

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SshHttpProxy serves a process-private loopback HTTP endpoint and forwards
// each client connection over its own upstream connection to the SSH
// forward, attaching the remote bearer token only after that very upstream
// connection proved it reaches the daemon.
type SshHttpProxy struct {
	address netip.AddrPort
	token   string
	server  *http.Server
	// accept ends when the server stops accepting.
	accept chan struct{}

	mu sync.Mutex
	// upstreams is the upstream of each client connection.
	upstreams map[net.Conn]*sshProxyUpstream
	stopped   bool
}

type sshUpstreamTarget struct {
	address      netip.AddrPort
	host         string
	remoteToken  string
	remoteBearer string
	proxyBearer  string
}

// sshProxyUpstream is a client connection's slot for its proven upstream
// connection; requests on one client connection take it in turn.
type sshProxyUpstream struct {
	// mu serializes the client connection's requests.
	mu sync.Mutex
	// state guards connection and closed, and is held only briefly, so
	// closing never waits for a request in flight.
	state      sync.Mutex
	connection *sshProvenConnection
	closed     bool
}

// sshProvenConnection is one upstream HTTP/1.1 connection that answered the
// identity challenge.
type sshProvenConnection struct {
	conn   net.Conn
	reader *bufio.Reader
	// idle receives the result of the read that watches the idle
	// connection: data or an error while no response is pending means the
	// connection cannot carry another request (hyper's SendRequest::ready).
	idle chan error
}

type sshProxyConnKey struct{}

// startSshHTTPProxy is Rust's SshHttpProxy::start.
func startSshHTTPProxy(address netip.AddrPort, remoteToken string) (*SshHttpProxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind the SSH HTTP proxy: %w", err)
	}
	proxyAddress, err := netip.ParseAddrPort(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	token, err := proofNonce()
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	target := &sshUpstreamTarget{
		address:      address,
		host:         address.String(),
		remoteToken:  remoteToken,
		remoteBearer: "Bearer " + remoteToken,
		proxyBearer:  "Bearer " + token,
	}
	proxy := &SshHttpProxy{
		address:   proxyAddress,
		token:     token,
		accept:    make(chan struct{}),
		upstreams: map[net.Conn]*sshProxyUpstream{},
	}
	proxy.server = &http.Server{
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			upstream, _ := request.Context().Value(sshProxyConnKey{}).(*sshProxyUpstream)
			if err := sshProxyForward(writer, request, target, upstream); err != nil {
				slog.Debug("SSH HTTP proxy upstream failed", "error", err)
			}
		}),
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			upstream := &sshProxyUpstream{}
			proxy.mu.Lock()
			if proxy.stopped {
				upstream.closed = true
			} else {
				proxy.upstreams[conn] = upstream
			}
			proxy.mu.Unlock()
			return context.WithValue(ctx, sshProxyConnKey{}, upstream)
		},
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state != http.StateClosed && state != http.StateHijacked {
				return
			}
			proxy.mu.Lock()
			upstream := proxy.upstreams[conn]
			delete(proxy.upstreams, conn)
			proxy.mu.Unlock()
			if upstream != nil {
				upstream.close()
			}
		},
		ErrorLog: slogErrorLog(),
	}
	go func() {
		defer close(proxy.accept)
		if err := proxy.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("SSH HTTP proxy accept failed", "error", err)
		}
	}()
	return proxy, nil
}

// endpoint is the proxy's base URL and its process-private bearer token.
func (p *SshHttpProxy) endpoint() (string, string) {
	return "http://" + p.address.String(), p.token
}

// stop closes the listener and every client and upstream connection, and
// waits for the accept loop to end.
func (p *SshHttpProxy) stop() {
	p.mu.Lock()
	p.stopped = true
	upstreams := p.upstreams
	p.upstreams = map[net.Conn]*sshProxyUpstream{}
	p.mu.Unlock()
	if err := p.server.Close(); err != nil {
		slog.Warn("SSH HTTP proxy shutdown failed", "error", err)
	}
	for _, upstream := range upstreams {
		upstream.close()
	}
	<-p.accept
}

// slogErrorLog routes net/http's own connection errors to debug logging,
// as hyper's are.
func slogErrorLog() *log.Logger {
	return slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)
}

// close closes the upstream connection, ending any request on it, and
// refuses later requests.
func (u *sshProxyUpstream) close() {
	u.state.Lock()
	defer u.state.Unlock()
	u.closed = true
	if u.connection != nil {
		u.connection.close()
		u.connection = nil
	}
}

// current is the proven connection, or nil; closed reports a closed slot.
func (u *sshProxyUpstream) current() (connection *sshProvenConnection, closed bool) {
	u.state.Lock()
	defer u.state.Unlock()
	return u.connection, u.closed
}

// set installs connection, closing it instead when the slot closed
// meanwhile.
func (u *sshProxyUpstream) set(connection *sshProvenConnection) bool {
	u.state.Lock()
	defer u.state.Unlock()
	if u.closed {
		if connection != nil {
			connection.close()
		}
		return false
	}
	u.connection = connection
	return true
}

// drop closes and forgets connection if it is still the slot's.
func (u *sshProxyUpstream) drop(connection *sshProvenConnection) {
	u.state.Lock()
	defer u.state.Unlock()
	connection.close()
	if u.connection == connection {
		u.connection = nil
	}
}

func sshProxyEmpty(writer http.ResponseWriter, status int) {
	writer.Header().Set("Content-Length", "0")
	writer.WriteHeader(status)
}

func sshProxyForward(writer http.ResponseWriter, request *http.Request, target *sshUpstreamTarget, upstream *sshProxyUpstream) error {
	authorization := request.Header.Values("Authorization")
	authenticated := false
	switch {
	case len(authorization) == 0:
	case len(authorization) == 1 &&
		subtle.ConstantTimeCompare([]byte(authorization[0]), []byte(target.proxyBearer)) == 1:
		authenticated = true
	default:
		sshProxyEmpty(writer, http.StatusUnauthorized)
		return nil
	}
	if upstream == nil {
		sshProxyEmpty(writer, http.StatusBadGateway)
		return errors.New("the client connection has no upstream slot")
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	errStopped := errors.New("the SSH HTTP proxy stopped")
	connection, closed := upstream.current()
	if closed {
		sshProxyEmpty(writer, http.StatusBadGateway)
		return errStopped
	}
	if connection != nil && !connection.ready() {
		upstream.drop(connection)
		connection = nil
	}
	if connection == nil {
		proven, err := sshConnectProven(request.Context(), target)
		if err != nil {
			sshProxyEmpty(writer, http.StatusBadGateway)
			return err
		}
		if !upstream.set(proven) {
			sshProxyEmpty(writer, http.StatusBadGateway)
			return errStopped
		}
		connection = proven
	}

	outgoing := &http.Request{
		Method:        request.Method,
		URL:           &url.URL{Opaque: request.RequestURI},
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        request.Header.Clone(),
		Host:          target.host,
		ContentLength: request.ContentLength,
		Body:          request.Body,
	}
	if request.ContentLength == 0 {
		outgoing.Body = http.NoBody
	}
	sshStripConnectionHeaders(outgoing.Header)
	outgoing.Header.Del("Host")
	outgoing.Header.Del("Authorization")
	if authenticated {
		outgoing.Header.Set("Authorization", target.remoteBearer)
	}
	if _, present := outgoing.Header["User-Agent"]; !present {
		// Request.Write would otherwise add Go's own user agent.
		outgoing.Header["User-Agent"] = nil
	}
	// A client that goes away abandons its request, as hyper drops the
	// service future and with it the upstream exchange: closing the
	// connection ends the wait for the answer or the copy of its body.
	stopCancel := context.AfterFunc(request.Context(), connection.close)
	response, err := connection.roundTrip(outgoing)
	if err != nil {
		stopCancel()
		// The daemon may have received the request. Reconnect on the next
		// request without replaying this one.
		upstream.drop(connection)
		sshProxyEmpty(writer, http.StatusBadGateway)
		return fmt.Errorf("send request on the proven SSH HTTP connection: %w", err)
	}
	sshStripConnectionHeaders(response.Header)
	headers := writer.Header()
	for name, values := range response.Header {
		headers[name] = values
	}
	if _, present := headers["Content-Type"]; !present {
		// The answer passes through as it came: no sniffed content type.
		headers["Content-Type"] = nil
	}
	if response.ContentLength >= 0 {
		headers.Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	}
	writer.WriteHeader(response.StatusCode)
	_, copyErr := io.Copy(writer, response.Body)
	if closeErr := response.Body.Close(); copyErr == nil {
		copyErr = closeErr
	}
	clientGone := !stopCancel()
	if copyErr != nil || response.Close || clientGone {
		// An unread body, a closing answer or an abandoned request leaves
		// the connection unusable.
		upstream.drop(connection)
	} else {
		connection.watchIdle()
	}
	return copyErr
}

// sshConnectProven connects to the forward and has it answer the identity
// challenge on that connection before any request carries the remote token.
func sshConnectProven(ctx context.Context, target *sshUpstreamTarget) (*sshProvenConnection, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", target.address.String())
	if err != nil {
		return nil, err
	}
	connection := &sshProvenConnection{conn: conn, reader: bufio.NewReader(conn)}
	proven, err := func() (bool, error) {
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		nonce, err := proofNonce()
		if err != nil {
			return false, err
		}
		challenge := &http.Request{
			Method:     http.MethodGet,
			URL:        &url.URL{Opaque: "/api/v1/prove?nonce=" + nonce},
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     http.Header{"User-Agent": nil},
			Host:       "127.0.0.1",
			Body:       http.NoBody,
		}
		response, err := connection.roundTrip(challenge)
		if err != nil {
			return false, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return false, fmt.Errorf("SSH HTTP forward refused the identity challenge (%s)", httpStatusDisplay(response.StatusCode))
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, maxProofResponseBytes+1))
		if err != nil {
			return false, fmt.Errorf("read SSH HTTP identity proof: %w", err)
		}
		if len(body) > maxProofResponseBytes {
			return false, errors.New("read SSH HTTP identity proof: length limit exceeded")
		}
		proof, ok := decodeHTTPProof(body)
		if !ok {
			return false, errors.New("decode SSH HTTP identity proof")
		}
		if !VerifyHTTPAPIProof(target.remoteToken, nonce, proof.Mac) {
			return false, errors.New("SSH HTTP forward submitted an invalid identity proof")
		}
		return !response.Close, nil
	}()
	if err == nil && !proven {
		err = errors.New("the SSH HTTP forward closed its proven connection")
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	// The caller sends its request at once; the idle watch starts after its
	// answer.
	return connection, nil
}

// roundTrip writes request and reads its final response head; the caller
// reads the body to its end before the next request. Interim 1xx answers
// other than 101 are skipped, as hyper's client skips them, so a client's
// `Expect: 100-continue` never turns the 100 into the answer.
func (c *sshProvenConnection) roundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Write(c.conn); err != nil {
		return nil, err
	}
	for {
		response, err := http.ReadResponse(c.reader, request)
		if err != nil {
			return nil, err
		}
		if response.StatusCode >= 100 && response.StatusCode < 200 &&
			response.StatusCode != http.StatusSwitchingProtocols {
			continue
		}
		return response, nil
	}
}

// watchIdle starts the read that notices the upstream closing, or sending
// anything, while no request is pending.
func (c *sshProvenConnection) watchIdle() {
	idle := make(chan error, 1)
	c.idle = idle
	go func() {
		_, err := c.reader.Peek(1)
		idle <- err
	}()
}

// ready reports whether the idle connection can carry another request; it
// stops the idle watch either way.
func (c *sshProvenConnection) ready() bool {
	select {
	case <-c.idle: //nolint:errcheck // data or an error alike means the upstream did not stay idle
		return false
	default:
	}
	_ = c.conn.SetReadDeadline(time.Now())
	err := <-c.idle
	_ = c.conn.SetReadDeadline(time.Time{})
	return errors.Is(err, os.ErrDeadlineExceeded)
}

func (c *sshProvenConnection) close() {
	_ = c.conn.Close()
}

// sshStripConnectionHeaders removes hop-by-hop headers: each hop handles
// framing and connection lifetime independently.
func sshStripConnectionHeaders(headers http.Header) {
	for _, value := range headers.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				headers.Del(name)
			}
		}
	}
	for _, name := range []string{
		"connection",
		"keep-alive",
		"proxy-connection",
		"proxy-authenticate",
		"proxy-authorization",
		"te",
		"trailer",
		"transfer-encoding",
		"upgrade",
	} {
		headers.Del(name)
	}
}
