package worker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type parityCountingWriter struct {
	io.Writer
	writes int
}

func (w *parityCountingWriter) Write(p []byte) (int, error) { w.writes++; return w.Writer.Write(p) }

func TestBufferedLocalSocketRoundTripsLargeJsonFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.sock")
	listener, guard, err := core.BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Drop()
	defer listener.Close()
	type result struct {
		value map[string]any
		err   error
	}
	results := make(chan result, 1)
	go func() {
		pending, err := listener.AcceptPending()
		if err != nil {
			results <- result{err: err}
			return
		}
		conn, err := pending.Finish()
		if err != nil {
			results <- result{err: err}
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			results <- result{err: err}
			return
		}
		var value map[string]any
		if err := json.Unmarshal(line, &value); err != nil {
			results <- result{err: err}
			return
		}
		writer := bufio.NewWriter(conn)
		if err := json.NewEncoder(writer).Encode(value); err != nil {
			results <- result{err: err}
			return
		}
		if err := writer.Flush(); err != nil {
			results <- result{err: err}
			return
		}
		results <- result{value: value}
	}()
	conn, err := core.ConnectLocalStream(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	expected := map[string]any{"body": strings.Repeat("line\n", 32*1024)}
	encoded, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 64*1024 {
		t.Fatal("frame too small")
	}
	counter := &parityCountingWriter{Writer: conn}
	writer := bufio.NewWriter(counter)
	if err := json.NewEncoder(writer).Encode(expected); err != nil {
		t.Fatal(err)
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if counter.writes >= 128 {
		t.Fatal(fmt.Sprintf("unbuffered write count: %d", counter.writes))
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]any
	if err := json.Unmarshal(line, &actual); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatal("client value differs")
	}
	server := <-results
	if server.err != nil {
		t.Fatal(server.err)
	}
	if !reflect.DeepEqual(server.value, expected) {
		t.Fatal("server value differs")
	}
}
