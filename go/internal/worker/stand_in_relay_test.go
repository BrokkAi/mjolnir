package worker

import (
	"bufio"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestBufferedLocalSocketRoundTripsLargeJsonFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.sock")
	listener, guard, err := core.BindOwnedLocalListener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Drop()
	defer listener.Close()
	body := strings.Repeat("line\n", 32*1024)
	expectedRequest := core.RelayRequestEnvelope{RequestID: "large-frame", ProtocolVersion: 1, Request: core.RelayRequestHello{ControllerVersion: body}}
	expectedResponse := core.RelayResponseEnvelope{RequestID: "large-frame", ProtocolVersion: 1, Body: core.RelayError(core.RelayErrorCodeInvalidRequest, body, false, nil)}
	type result struct {
		request *core.RelayRequestEnvelope
		err     error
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
		request, err := core.ReadRelayFrame(bufio.NewReader(conn))
		if err != nil {
			results <- result{err: err}
			return
		}
		if err := core.WriteRelayFrame(conn, expectedResponse); err != nil {
			results <- result{err: err}
			return
		}
		results <- result{request: request}
	}()
	conn, err := core.ConnectLocalStream(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Go serializes each whole frame before one write, so there is no buffered writer to count.
	encoded, err := core.SerdeJSON(expectedRequest)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 64*1024 {
		t.Fatal("frame too small")
	}
	if _, err := conn.Write(append(encoded, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var actual core.RelayResponseEnvelope
	if err := json.Unmarshal(line, &actual); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expectedResponse) {
		t.Fatal("response differs")
	}
	server := <-results
	if server.err != nil {
		t.Fatal(server.err)
	}
	if !reflect.DeepEqual(server.request, &expectedRequest) {
		t.Fatal("request differs")
	}
}
