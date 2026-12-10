//go:build windows

// Port of mj-core/src/local_sockets.rs: the Windows local socket. Windows has
// no Unix domain socket the daemon and workers can rely on, so a listener is a
// loopback TCP port, found through a descriptor file at the socket's path. The
// descriptor holds a random secret; both ends prove it with a mutual HMAC
// handshake before a stream is returned.

package core

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// LogSocketOperation records an operation on a local socket and its result.
func LogSocketOperation(path, operation string, operationError error) {
	var errno any
	var errnoValue syscall.Errno
	if operationError != nil && errors.As(operationError, &errnoValue) {
		errno = int(errnoValue)
	}
	var errorText any
	if operationError != nil {
		errorText = operationError.Error()
	}
	slog.Info("local socket operation",
		"socket", path,
		"operation", operation,
		"success", operationError == nil,
		"errno", errno,
		"error", errorText,
		"pid", os.Getpid(),
	)
}

// socketDescriptor is the file at a local socket's path.
type socketDescriptor struct {
	Port  uint16 `json:"port"`
	Token string `json:"token"`
	PID   uint32 `json:"pid"`
	Birth string `json:"birth"`
}

func readSocketDescriptor(path string) (socketDescriptor, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return socketDescriptor{}, err
	}
	var descriptor socketDescriptor
	if err := json.Unmarshal(contents, &descriptor); err != nil {
		return socketDescriptor{}, err
	}
	valid := descriptor.Port != 0 && descriptor.PID != 0 && descriptor.Birth != "" && len(descriptor.Token) == 64
	for i := 0; valid && i < len(descriptor.Token); i++ {
		b := descriptor.Token[i]
		valid = b >= '0' && b <= '9' || b >= 'a' && b <= 'f'
	}
	if !valid {
		return socketDescriptor{}, errors.New("invalid local socket descriptor")
	}
	if _, err := decodeSocketSecret(descriptor.Token); err != nil {
		return socketDescriptor{}, err
	}
	return descriptor, nil
}

func decodeSocketSecret(token string) ([32]byte, error) {
	var secret [32]byte
	if len(token) != 64 {
		return secret, errors.New("invalid local socket token")
	}
	for i := 0; i < len(secret); i++ {
		high, okHigh := socketNibble(token[2*i])
		low, okLow := socketNibble(token[2*i+1])
		if !okHigh || !okLow {
			return secret, errors.New("invalid local socket token")
		}
		secret[i] = high<<4 | low
	}
	return secret, nil
}

func socketNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	}
	return 0, false
}

func socketAuthMessage(label, client, server []byte) []byte {
	message := make([]byte, 0, len(label)+len(client)+len(server))
	message = append(message, label...)
	message = append(message, client...)
	return append(message, server...)
}

func socketHMAC(secret [32]byte, message []byte) []byte {
	mac := hmac.New(sha256.New, secret[:])
	mac.Write(message)
	return mac.Sum(nil)
}

// DescriptorOwner is the process id and birth identity recorded in the
// descriptor at path, when it holds a valid one.
func DescriptorOwner(path string) (uint32, string, bool) {
	descriptor, err := readSocketDescriptor(path)
	if err != nil {
		return 0, "", false
	}
	return descriptor.PID, descriptor.Birth, true
}

// BindOwnedLocalListener binds a loopback TCP listener, writes its descriptor
// at path, and retains the path for cleanup.
func BindOwnedLocalListener(path string) (*LocalListener, *SocketGuard, error) {
	if !filepath.IsAbs(path) {
		directory, err := os.Getwd()
		if err != nil {
			return nil, nil, err
		}
		path = filepath.Join(directory, path)
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	port := uint16(inner.Addr().(*net.TCPAddr).Port)
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		_ = inner.Close()
		return nil, nil, fmt.Errorf("generate local socket token: %w", err)
	}
	pid := uint32(os.Getpid())
	birth, err := ProcessBirthIdentity(pid)
	if err != nil {
		_ = inner.Close()
		return nil, nil, err
	}
	encoded, err := json.Marshal(socketDescriptor{Port: port, Token: hex.EncodeToString(random[:]), PID: pid, Birth: birth})
	if err != nil {
		_ = inner.Close()
		return nil, nil, err
	}
	if err := AtomicWrite(path, encoded); err != nil {
		_ = inner.Close()
		return nil, nil, err
	}
	return &LocalListener{inner: inner, secret: random}, &SocketGuard{path: path}, nil
}

// socketHandshakeError names a failed handshake step: a deadline is a timeout
// of the whole handshake, anything else says which peer was not authorized.
func socketHandshakeError(err error, unauthorized string) error {
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return fmt.Errorf("local socket authentication timed out: %w", err)
	}
	return fmt.Errorf("%s: %w", unauthorized, err)
}

// finishWithin authenticates the client: it sends a nonce, the server proves
// the secret over both nonces, and the client proves it back. Reads are exact,
// so bytes the client pipelined after its tag stay in the stream.
func (p *LocalPendingConn) finishWithin(timeout time.Duration) (net.Conn, error) {
	conn := p.conn
	fail := func(err error) (net.Conn, error) {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fail(err)
	}
	var client [32]byte
	if _, err := io.ReadFull(conn, client[:]); err != nil {
		return fail(socketHandshakeError(err, "unauthorized local socket client"))
	}
	var server [32]byte
	if _, err := rand.Read(server[:]); err != nil {
		return fail(fmt.Errorf("generate server nonce: %w", err))
	}
	tag := socketHMAC(p.secret, socketAuthMessage([]byte("mj-local-server-v1"), client[:], server[:]))
	if _, err := conn.Write(append(server[:], tag...)); err != nil {
		return fail(socketHandshakeError(err, "unauthorized local socket client"))
	}
	var clientTag [32]byte
	if _, err := io.ReadFull(conn, clientTag[:]); err != nil {
		return fail(socketHandshakeError(err, "unauthorized local socket client"))
	}
	expected := socketHMAC(p.secret, socketAuthMessage([]byte("mj-local-client-v1"), client[:], server[:]))
	if !hmac.Equal(expected, clientTag[:]) {
		return fail(errors.New("unauthorized local socket client"))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fail(err)
	}
	return conn, nil
}

// ConnectLocalStream connects to the local socket whose descriptor is at
// path and authenticates the server.
func ConnectLocalStream(path string) (net.Conn, error) {
	return connectLocalStreamWithin(path, authHandshakeTimeout)
}

func connectLocalStreamWithin(path string, timeout time.Duration) (net.Conn, error) {
	return ConnectLocalStreamDeadline(path, time.Now().Add(timeout))
}

// ConnectLocalStreamDeadline bounds both connection and authentication.
func ConnectLocalStreamDeadline(path string, deadline time.Time) (net.Conn, error) {
	maximum := time.Now().Add(authHandshakeTimeout)
	if deadline.IsZero() || maximum.Before(deadline) {
		deadline = maximum
	}
	descriptor, err := readSocketDescriptor(path)
	if err != nil {
		return nil, err
	}
	secret, err := decodeSocketSecret(descriptor.Token)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", descriptor.Port))
	if err != nil {
		return nil, socketHandshakeError(err, "connect local socket")
	}
	fail := func(err error) (net.Conn, error) {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fail(err)
	}
	var client [32]byte
	if _, err := rand.Read(client[:]); err != nil {
		return fail(fmt.Errorf("generate client nonce: %w", err))
	}
	if _, err := conn.Write(client[:]); err != nil {
		return fail(socketHandshakeError(err, "unauthorized local socket server"))
	}
	var response [64]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return fail(socketHandshakeError(err, "unauthorized local socket server"))
	}
	server, tag := response[:32], response[32:]
	expected := socketHMAC(secret, socketAuthMessage([]byte("mj-local-server-v1"), client[:], server))
	if !hmac.Equal(expected, tag) {
		return fail(errors.New("unauthorized local socket server"))
	}
	clientTag := socketHMAC(secret, socketAuthMessage([]byte("mj-local-client-v1"), client[:], server))
	if _, err := conn.Write(clientTag); err != nil {
		return fail(socketHandshakeError(err, "unauthorized local socket server"))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fail(err)
	}
	return conn, nil
}
