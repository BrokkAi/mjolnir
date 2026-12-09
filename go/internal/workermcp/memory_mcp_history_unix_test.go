// Port of the tests of mj-worker-mcp/src/memory_mcp/history.rs
// (`cfg(all(test, unix))`).

//go:build unix

package workermcp

import (
	"bufio"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A worker that has been silent past the daemon-presence grace answers a
// history query with a structured refusal. mj-memory must render that as
// the same daemon_unavailable shape and as a tool error.
func TestADaemonUnavailableHistoryResultRendersAsAToolError(t *testing.T) {
	socket := filepath.Join(core.ShortTempDir(t), "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	unavailable := core.NewHistoryDaemonUnavailable("search_history", 45)
	worker := make(chan error, 1)
	go func() {
		worker <- func() error {
			stream, err := listener.Accept()
			if err != nil {
				return err
			}
			defer stream.Close()
			line, err := bufio.NewReader(stream).ReadString('\n')
			if err != nil {
				return err
			}
			var request core.RelayRequestEnvelope
			if err := json.Unmarshal([]byte(line), &request); err != nil {
				return err
			}
			body, err := json.Marshal(core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: request.ProtocolVersion,
				Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHistoryResult{
					Result: unavailable.Result(request.RequestID),
				}},
			})
			if err != nil {
				return err
			}
			_, err = stream.Write(append(body, '\n'))
			return err
		}()
	}()
	client := newHistoryClient(&socket)
	value, isError, err := client.call(jsonvalue.Object{
		{Key: "name", Value: "search_history"},
		{Key: "arguments", Value: jsonvalue.Object{{Key: "query", Value: "needle"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
	if !isError {
		t.Fatalf("%v", value)
	}
	object := value.(jsonvalue.Object)
	field := func(key string) any {
		member, _ := object.Get(key)
		return member
	}
	if field("status") != "daemon_unavailable" {
		t.Fatalf("%v", value)
	}
	if field("accepted") != false {
		t.Fatalf("%v", value)
	}
	if field("tool") != "search_history" {
		t.Fatalf("%v", value)
	}
	want, err := jsonvalue.Parse([]byte("45"))
	if err != nil {
		t.Fatal(err)
	}
	if !jsonvalue.Equal(field("daemon_disconnected_seconds"), want) {
		t.Fatalf("%v", value)
	}
	if field("will_notify_on_return") != true {
		t.Fatalf("%v", value)
	}
	text, _ := field("error").(string)
	if !strings.Contains(text, "not collecting this session's requests") {
		t.Fatalf("%v", value)
	}
}
