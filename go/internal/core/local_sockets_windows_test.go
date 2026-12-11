//go:build windows

// Port of the `windows_tests` module in mj-core/src/local_sockets.rs.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// socketTestDial connects a raw TCP client, as the tests' `Stream::connect`.
func socketTestDial(t *testing.T, port uint16) *net.TCPConn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", itoa(uint64(port))), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn.(*net.TCPConn)
}

func socketTestAccept(t *testing.T, listener *LocalListener) *LocalPendingConn {
	t.Helper()
	pending, err := listener.AcceptPending()
	if err != nil {
		t.Fatal(err)
	}
	return pending
}

func TestMutualAuthPreservesPipelinedBytesAndHalfClose(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "control.sock")
	listener, guard, err := BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	other := filepath.Join(directory, "other.sock")
	otherListener, otherGuard, err := BindOwnedLocalListener(other)
	if err != nil {
		t.Fatal(err)
	}
	defer otherListener.Close()
	descriptor, err := readSocketDescriptor(path)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := decodeSocketSecret(descriptor.Token)
	if err != nil {
		t.Fatal(err)
	}
	client := socketTestDial(t, descriptor.Port)
	defer client.Close()
	pending := socketTestAccept(t, listener)
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- func() error {
			stream, err := pending.Finish()
			if err != nil {
				return err
			}
			defer stream.Close()
			var payload [7]byte
			if _, err := io.ReadFull(stream, payload[:]); err != nil {
				return err
			}
			if string(payload[:]) != "payload" {
				t.Errorf("payload = %q", payload)
			}
			if n, err := stream.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Errorf("read after half-close = %d, %v", n, err)
			}
			_, err = stream.Write(bytes.Repeat([]byte{7}, 256*1024))
			return err
		}()
	}()
	nonce := bytes.Repeat([]byte{4}, 32)
	if _, err := client.Write(nonce); err != nil {
		t.Fatal(err)
	}
	var response [64]byte
	if _, err := io.ReadFull(client, response[:]); err != nil {
		t.Fatal(err)
	}
	serverNonce, tag := response[:32], response[32:]
	if !bytesEqual(tag, socketHMAC(secret, socketAuthMessage([]byte("mj-local-server-v1"), nonce, serverNonce))) {
		t.Fatal("the server's tag does not verify")
	}
	data := append(socketHMAC(secret, socketAuthMessage([]byte("mj-local-client-v1"), nonce, serverNonce)), []byte("payload")...)
	if _, err := client.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 256*1024)
	if _, err := io.ReadFull(client, reply); err != nil {
		t.Fatal(err)
	}
	for _, b := range reply {
		if b != 7 {
			t.Fatal("the reply is not all 7s")
		}
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	guard.Drop()
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the descriptor outlived its guard")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("the other descriptor went too: %v", err)
	}
	otherGuard.Drop()
}

func bytesEqual(left, right []byte) bool { return bytes.Equal(left, right) }

func TestInvalidAndReflectedClientTagsAreRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	listener, guard, err := BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Drop()
	defer listener.Close()
	descriptor, err := readSocketDescriptor(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, reflected := range []bool{false, true} {
		client := socketTestDial(t, descriptor.Port)
		pending := socketTestAccept(t, listener)
		result := make(chan error, 1)
		go func() {
			stream, err := pending.Finish()
			if err == nil {
				stream.Close()
			}
			result <- err
		}()
		if _, err := client.Write(bytes.Repeat([]byte{3}, 32)); err != nil {
			t.Fatal(err)
		}
		var response [64]byte
		if _, err := io.ReadFull(client, response[:]); err != nil {
			t.Fatal(err)
		}
		tag := make([]byte, 32)
		if reflected {
			tag = response[32:]
		}
		if _, err := client.Write(tag); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err == nil {
			t.Fatalf("reflected=%v: the client was authenticated", reflected)
		}
		client.Close()
	}
}

func TestRogueServerCannotObtainClientAuthentication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	for mode := 0; mode < 4; mode++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		token := strings.Repeat("1a", 32)
		encoded, err := json.Marshal(socketDescriptor{
			Port:  uint16(listener.Addr().(*net.TCPAddr).Port),
			Token: token,
			PID:   1,
			Birth: "win:1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := listener.Accept()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			var nonce [32]byte
			if _, err := io.ReadFull(conn, nonce[:]); err != nil {
				t.Error(err)
				return
			}
			var response [64]byte
			switch mode {
			case 0:
				copy(response[:3], "OK\n")
			case 1:
				for i := range response {
					response[i] = 0x55
				}
			case 2:
				copy(response[:32], nonce[:])
				copy(response[32:], nonce[:])
			default:
				for i := range response[:32] {
					response[i] = 7
				}
				wrong := [32]byte{9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9}
				copy(response[32:], socketHMAC(wrong, socketAuthMessage([]byte("mj-local-server-v1"), nonce[:], response[:32])))
			}
			if _, err := conn.Write(response[:]); err != nil {
				t.Error(err)
				return
			}
			var extra [32]byte
			if n, _ := conn.Read(extra[:]); n != 0 {
				t.Errorf("mode %d: the client authenticated to a rogue server", mode)
			}
			secret, err := decodeSocketSecret(token)
			if err != nil || bytes.Equal(nonce[:], secret[:]) {
				t.Errorf("mode %d: nonce equals the secret (%v)", mode, err)
			}
		}()
		conn, err := ConnectLocalStream(path)
		if err == nil {
			conn.Close()
			t.Fatalf("mode %d: connected to a rogue server", mode)
		}
		if !strings.Contains(err.Error(), "unauthorized local socket server") {
			t.Fatalf("mode %d: %v", mode, err)
		}
		<-done
		listener.Close()
	}
}

func TestHandshakeTimeoutsDoNotLimitAuthenticatedIdleStreams(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	listener, guard, err := BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Drop()
	defer listener.Close()
	descriptor, err := readSocketDescriptor(path)
	if err != nil {
		t.Fatal(err)
	}
	stalled := socketTestDial(t, descriptor.Port)
	defer stalled.Close()
	if _, err := stalled.Write(bytes.Repeat([]byte{1}, 8)); err != nil {
		t.Fatal(err)
	}
	pending := socketTestAccept(t, listener)
	if _, err := pending.finishWithin(100 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- func() error {
			pending, err := listener.AcceptPending()
			if err != nil {
				return err
			}
			stream, err := pending.finishWithin(100 * time.Millisecond)
			if err != nil {
				return err
			}
			defer stream.Close()
			_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
			var buffer [7]byte
			if _, err := io.ReadFull(stream, buffer[:]); err != nil {
				return err
			}
			if string(buffer[:]) != "payload" {
				t.Errorf("buffer = %q", buffer)
			}
			return nil
		}()
	}()
	client, err := connectLocalStreamWithin(path, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	time.Sleep(200 * time.Millisecond)
	if _, err := client.Write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}

	rogue, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rogue.Close()
	encoded, err := json.Marshal(socketDescriptor{
		Port:  uint16(rogue.Addr().(*net.TCPAddr).Port),
		Token: strings.Repeat("1a", 32),
		PID:   1,
		Birth: "win:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	rogueDone := make(chan struct{})
	go func() {
		defer close(rogueDone)
		conn, err := rogue.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(300 * time.Millisecond)
	}()
	_, err = ConnectLocalStreamDeadline(path, time.Now().Add(100*time.Millisecond))
	var netErr net.Error
	if err == nil || !strings.Contains(err.Error(), "timed out") || !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("authentication timeout lost its cause: %v", err)
	}
	<-rogueDone
}
