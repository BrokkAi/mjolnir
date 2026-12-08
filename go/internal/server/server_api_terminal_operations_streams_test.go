// An end-to-end test of the terminal streams over a real connection: the
// login terminal's output is written as it is produced (more than a pipe
// buffer of it), a failure of the stream cuts the connection instead of
// ending the body cleanly, and a client that goes away closes the stream.

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// scriptedStream is a TerminalStream the test feeds chunk by chunk.
type scriptedStream struct {
	chunks   chan TerminalChunk
	closed   chan struct{}
	closeOne sync.Once
}

func newScriptedStream() *scriptedStream {
	return &scriptedStream{chunks: make(chan TerminalChunk), closed: make(chan struct{})}
}

func (s *scriptedStream) Next(ctx context.Context) (TerminalChunk, bool) {
	select {
	case chunk, ok := <-s.chunks:
		return chunk, ok
	case <-ctx.Done():
		return TerminalChunk{}, false
	}
}

func (s *scriptedStream) Close() { s.closeOne.Do(func() { close(s.closed) }) }

// loginRecorder opens its scripted stream as the login terminal.
type loginRecorder struct {
	*profileBackend
	stream *scriptedStream
}

func (b *loginRecorder) TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, TerminalStream, error) {
	return "abc123", b.stream, nil
}

func TestLoginTerminalStreamsItsOutputAndCutsTheConnectionWhenTheStreamFails(t *testing.T) {
	stream := newScriptedStream()
	backend := &FakeBackend{dashboardBackend: &loginRecorder{profileBackend: &profileBackend{}, stream: stream}}
	options := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	options.options.SetLoopbackToken("terminal-token")
	httpServer := httptest.NewServer(serve(options.options))
	defer httpServer.Close()

	open := func() *http.Response {
		t.Helper()
		httpRequest, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/login-terminal",
			strings.NewReader(`{"profile_id":"codex","cols":80,"rows":24}`))
		if err != nil {
			t.Fatal(err)
		}
		httpRequest.Header.Set("Authorization", "Bearer terminal-token")
		httpRequest.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(httpRequest)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	response := open()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if got := response.Header.Get(client.LoginTerminalIDHeader); got != "abc123" {
		t.Fatalf("terminal id = %q", got)
	}
	if got := response.Header.Get("Content-Type"); got != "application/x-ndjson" {
		t.Fatalf("content type = %q", got)
	}
	if got := response.Header.Get("Content-Encoding"); got != "identity" {
		t.Fatalf("content encoding = %q", got)
	}

	// Output larger than a pipe buffer arrives as it is produced: each chunk
	// is read before the next is offered.
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 3*1024) // 48 KiB
	for round := 0; round < 4; round++ {
		select {
		case stream.chunks <- TerminalChunk{Bytes: chunk}:
		case <-time.After(within):
			t.Fatalf("round %d: the chunk was not taken", round)
		}
		received := make([]byte, len(chunk))
		if _, err := io.ReadFull(response.Body, received); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if !bytes.Equal(received, chunk) {
			t.Fatalf("round %d: the chunk differs", round)
		}
	}

	// A failure of the stream is not an end of output: the connection is cut,
	// so a reader sees an error where a finished stream reads as EOF.
	stream.chunks <- TerminalChunk{Err: errors.New("login terminal failed")}
	_, err := io.ReadAll(response.Body)
	if err == nil {
		t.Fatal("a failed stream ended the response as a complete one")
	}
	select {
	case <-stream.closed:
	case <-time.After(within):
		t.Fatal("the failed stream was never closed")
	}

	// A client that goes away closes the stream, which stops the work behind it.
	second := newScriptedStream()
	backend.dashboardBackend.(*loginRecorder).stream = second
	response = open()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	second.chunks <- TerminalChunk{Bytes: []byte("{}\n")}
	if _, err := io.ReadFull(response.Body, make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	select {
	case <-second.closed:
	case <-time.After(within):
		t.Fatal("the stream was not closed when the client went away")
	}
}
