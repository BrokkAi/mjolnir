// Port of the tests of mj-worker-mcp/src/memory_mcp.rs (`cfg(all(test, unix))`).

package workermcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type halfCloseConn interface {
	net.Conn
	CloseWrite() error
}

func unixStreamPair(t *testing.T) (net.Conn, halfCloseConn) {
	t.Helper()
	listener := listenLocal(t, filepath.Join(core.ShortTempDir(t), "pair.sock"))
	defer listener.Close()
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, err := listener.Accept()
		accepted <- acceptResult{conn, err}
	}()
	client, err := core.ConnectLocalStream(listener.guard.Path())
	if err != nil {
		t.Fatal(err)
	}
	result := <-accepted
	if result.err != nil {
		client.Close()
		t.Fatal(result.err)
	}
	return result.conn, client.(halfCloseConn)
}

func memoryMCPSend(t *testing.T, stream net.Conn, id uint64, method string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestMcpRegistersHistoryToolsWithoutProjectDocumentTools(t *testing.T) {
	server, client := unixStreamPair(t)
	defer client.Close()
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	serving := make(chan error, 1)
	go func() {
		defer server.Close()
		socket := "/missing.sock"
		serving <- memoryMCPServe(&socket, server, server)
	}()

	output := bufio.NewReader(client)
	memoryMCPSend(t, client, 0, "initialize")
	line, err := output.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var initialized map[string]any
	if err := json.Unmarshal([]byte(line), &initialized); err != nil {
		t.Fatal(err)
	}
	if _, ok := mcpField(initialized, "result").(map[string]any)["instructions"]; ok {
		t.Fatal("the memory server must not send instructions")
	}
	if mcpField(initialized, "result", "serverInfo", "name") != "mj-memory" {
		t.Fatalf("%v", initialized)
	}
	memoryMCPSend(t, client, 1, "tools/list")
	if line, err = output.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := json.Unmarshal([]byte(line), &reply); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range mcpField(reply, "result", "tools").([]any) {
		names = append(names, mcpField(tool, "name").(string))
	}

	for _, name := range []string{"list", "read", "write"} {
		if slices.Contains(names, name) {
			t.Fatalf("unexpected document tool %s", name)
		}
	}
	if !slices.Equal(names, []string{"search_history", "read_session"}) {
		t.Fatalf("%q", names)
	}
	read := mcpField(mcpField(reply, "result", "tools").([]any)[1], "inputSchema", "properties").(map[string]any)
	for _, key := range []string{"tail", "before", "role", "max_message_chars"} {
		if _, ok := read[key]; !ok {
			t.Fatalf("read_session must expose %s", key)
		}
	}
	if got := mcpField(read, "max_message_chars", "minimum"); got != float64(0) {
		t.Fatalf("%v", got)
	}
	if got := mcpField(read, "max_message_chars", "maximum"); got != float64(64000) {
		t.Fatalf("%v", got)
	}
	if !slices.Contains(mcpField(read, "role", "enum").([]any), any("dialogue")) {
		t.Fatalf("%v", mcpField(read, "role", "enum"))
	}
	search := mcpField(mcpField(reply, "result", "tools").([]any)[0], "inputSchema", "properties").(map[string]any)
	if _, ok := search["session_id"]; ok {
		t.Fatal("alias must stay unadvertised")
	}
	if got := mcpField(search, "session_ids", "maxItems"); got != float64(50) {
		t.Fatalf("%v", got)
	}
	if got := mcpField(search, "limit", "maximum"); got != float64(50) {
		t.Fatalf("%v", got)
	}
	if got := mcpField(search, "context_messages", "maximum"); got != float64(5) {
		t.Fatalf("%v", got)
	}

	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serving:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal(fmt.Errorf("the server did not stop at end of input"))
	}
}

// forwardedQuery serves one history request from a stand-in worker and
// returns the query it received.
func forwardedQuery(t *testing.T, arguments jsonvalue.Object, name string) core.HistoryQuery {
	t.Helper()
	socket := filepath.Join(core.ShortTempDir(t), "history.sock")
	listener := listenLocal(t, socket)
	defer listener.Close()
	type received struct {
		query core.HistoryQuery
		err   error
	}
	worker := make(chan received, 1)
	go func() {
		stream, err := listener.Accept()
		if err != nil {
			worker <- received{err: err}
			return
		}
		defer stream.Close()
		line, err := bufio.NewReader(stream).ReadString('\n')
		if err != nil {
			worker <- received{err: err}
			return
		}
		var envelope core.RelayRequestEnvelope
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			worker <- received{err: err}
			return
		}
		request, ok := envelope.Request.(core.RelayRequestHistoryQuery)
		if !ok {
			worker <- received{err: fmt.Errorf("expected a history query, got %T", envelope.Request)}
			return
		}
		response, err := json.Marshal(core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHistoryResult{Result: core.HistoryResult{
				RequestID: "r", Value: json.RawMessage(`{"ok":true}`), IsError: false,
			}}},
		})
		if err == nil {
			_, err = stream.Write(append(response, '\n'))
		}
		worker <- received{query: request.Query, err: err}
	}()
	client := newHistoryClient(&socket)
	value, isError, err := client.call(jsonvalue.Object{{Key: "name", Value: name}, {Key: "arguments", Value: arguments}})
	if err != nil {
		t.Fatal(err)
	}
	if isError {
		t.Fatalf("%v", value)
	}
	got := <-worker
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.query
}

func TestSearchHistoryAcceptsBothSessionSpellingsAndLegacyToolsStillDispatch(t *testing.T) {
	query := forwardedQuery(t, jsonvalue.Object{
		{Key: "query", Value: "quokka"},
		{Key: "session_ids", Value: []any{"a", "b"}},
		{Key: "session_id", Value: "b"},
	}, "search_history")
	search, ok := query.(core.HistoryQuerySearchHistory)
	if !ok {
		t.Fatalf("expected SearchHistory, got %T", query)
	}
	if search.Limit != 20 {
		t.Fatalf("limit %d", search.Limit)
	}
	if got := core.MergedSearchHistorySessionIDs(*search.SessionIDs, search.SessionID); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("%q", got)
	}
	if _, ok := forwardedQuery(t, jsonvalue.Object{{Key: "query", Value: "x"}}, "search_sessions").(core.HistoryQuerySearchSessions); !ok {
		t.Fatal("search_sessions no longer dispatches")
	}
	if _, ok := forwardedQuery(t, jsonvalue.Object{{Key: "session_id", Value: "s"}, {Key: "query", Value: "x"}}, "search_session").(core.HistoryQuerySearchSession); !ok {
		t.Fatal("search_session no longer dispatches")
	}
	// Retired from tools/list, but resumed transcripts can still call it.
	if _, ok := forwardedQuery(t, jsonvalue.Object{{Key: "session_id", Value: "s"}}, "get_session_brief").(core.HistoryQueryGetSessionBrief); !ok {
		t.Fatal("get_session_brief no longer dispatches")
	}
	client := newHistoryClient(nil)
	for _, removed := range []struct {
		name      string
		arguments jsonvalue.Object
	}{
		{"trace_file", jsonvalue.Object{{Key: "path", Value: "src/lib.rs"}}},
		{"session_files", jsonvalue.Object{{Key: "session_id", Value: "s"}}},
		{"blame_file", jsonvalue.Object{{Key: "path", Value: "src/lib.rs"}, {Key: "start_line", Value: 1}, {Key: "end_line", Value: 1}}},
	} {
		_, _, err := client.call(jsonvalue.Object{{Key: "name", Value: removed.name}, {Key: "arguments", Value: removed.arguments}})
		if err == nil || !strings.Contains(err.Error(), "unknown variant") {
			t.Fatalf("%s: %v", removed.name, err)
		}
	}
}
