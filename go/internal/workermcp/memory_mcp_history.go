// Port of mj-worker-mcp/src/memory_mcp/history.rs.

// History tools and their connection-only worker transport.

package workermcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// historyClient forwards history tool calls to the worker's history socket.
// Rust clones share it; in Go it is shared by pointer.
type historyClient struct {
	// socket is the worker's history socket; nil when the tools are
	// unavailable.
	socket  *string
	stopped atomic.Bool
	mu      sync.Mutex
	// streams are the in-flight queries' connections by request id, so stop
	// can end them.
	streams map[string]net.Conn
}

func newHistoryClient(socket *string) *historyClient {
	return &historyClient{socket: socket, streams: map[string]net.Conn{}}
}

func (c *historyClient) enabled() bool { return c.socket != nil }

// stop refuses new queries and shuts down every in-flight connection.
func (c *historyClient) stop() {
	c.stopped.Store(true)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, stream := range c.streams {
		if err := stream.Close(); err != nil {
			slog.Debug("closing history connection", "error", err)
		}
	}
}

// call answers one history tools/call. A failed forward is a tool error the
// model sees, not a protocol error.
func (c *historyClient) call(params any) (any, bool, error) {
	object, _ := params.(jsonvalue.Object)
	nameValue, _ := object.Get("name")
	name, ok := nameValue.(string)
	if !ok {
		return nil, false, errors.New("missing history tool name")
	}
	arguments, ok := object.Get("arguments")
	if !ok {
		arguments = jsonvalue.Object{}
	}
	query, err := decodeMemoryCall(name, arguments)
	if err != nil {
		return nil, false, err
	}
	result, err := c.send(query)
	if err != nil {
		return jsonvalue.Object{{Key: "error", Value: err.Error()}}, true, nil
	}
	value, err := jsonvalue.Parse(result.Value)
	if err != nil {
		return jsonvalue.Object{{Key: "error", Value: fmt.Sprintf("decode history result: %v", err)}}, true, nil
	}
	// The worker answers a daemon-outage refusal with the structured payload
	// in a successful history result. It is still a tool error, and every
	// caller must see it as one.
	daemonUnavailable := false
	if object, ok := value.(jsonvalue.Object); ok {
		if status, ok := object.Get("status"); ok {
			daemonUnavailable = status == core.DaemonUnavailableStatus
		}
	}
	return value, result.IsError || daemonUnavailable, nil
}

// send forwards query to the worker and returns its result.
func (c *historyClient) send(query core.HistoryQuery) (core.HistoryResult, error) {
	if c.socket == nil {
		return core.HistoryResult{}, errors.New("history tools are unavailable; resume with a current controller")
	}
	id, err := core.NewSessionID()
	if err != nil {
		return core.HistoryResult{}, err
	}
	stream, err := core.ConnectLocalStream(*c.socket)
	if err != nil {
		return core.HistoryResult{}, err
	}
	defer stream.Close()
	connection := timeoutConn{conn: stream, read: core.QueryTimeout + 2*time.Second, write: 5 * time.Second}
	if err := c.register(id, stream); err != nil {
		return core.HistoryResult{}, err
	}
	defer c.unregister(id)
	envelope, err := json.Marshal(core.RelayRequestEnvelope{
		RequestID:       id,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestHistoryQuery{Query: query},
	})
	if err != nil {
		return core.HistoryResult{}, err
	}
	if _, err := connection.Write(append(envelope, '\n')); err != nil {
		return core.HistoryResult{}, err
	}
	var line []byte
	read, complete, err := core.ReadBoundedLine(bufio.NewReader(connection), &line, core.MaxResponseBytes+4096)
	if err != nil {
		return core.HistoryResult{}, err
	}
	if read == 0 {
		return core.HistoryResult{}, errors.New("worker closed the history connection")
	}
	if !complete {
		return core.HistoryResult{}, errors.New("worker returned an incomplete history frame")
	}
	var response core.RelayResponseEnvelope
	if err := json.Unmarshal(line, &response); err != nil {
		return core.HistoryResult{}, err
	}
	if response.RequestID != id {
		return core.HistoryResult{}, errors.New("history reply identity mismatch")
	}
	if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
		if payload, isHistory := ok.Payload.(core.RelayResponsePayloadHistoryResult); isHistory {
			return payload.Result, nil
		}
	}
	return core.HistoryResult{}, fmt.Errorf("worker refused history query: %s", relayResponseBodyDebug(response.Body))
}

// register records an in-flight query's stream so stop can end it, unless
// the server is stopping or already has as many queries as a worker serves.
func (c *historyClient) register(id string, stream net.Conn) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped.Load() {
		return errors.New("memory MCP server is stopping")
	}
	if len(c.streams) >= core.MaxPending {
		return errors.New("too many concurrent history queries")
	}
	c.streams[id] = stream
	return nil
}

func (c *historyClient) unregister(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.streams, id)
}

// relayResponseBodyDebug renders a relay response body as Rust's `{:?}`
// shows it, for the refusals the history and mailbox hook clients report.
func relayResponseBodyDebug(body core.RelayResponseBody) string {
	switch body := body.(type) {
	case core.RelayResponseBodyError:
		detail := "None"
		if body.Error.Detail != nil {
			detail = fmt.Sprintf("Some(%+v)", body.Error.Detail)
		}
		return fmt.Sprintf("Error { error: RelayProtocolError { code: %s, message: %s, retryable: %t, detail: %s } }",
			relayErrorCodeDebug(body.Error.Code), mcpDebugString(body.Error.Message), body.Error.Retryable, detail)
	case core.RelayResponseBodyOk:
		return fmt.Sprintf("Ok { payload: %s }", relayResponsePayloadDebug(body.Payload))
	}
	return fmt.Sprintf("%+v", body)
}

// relayResponsePayloadDebug names a payload as Rust's `{:?}` does, with its
// fields in Go's form.
func relayResponsePayloadDebug(payload core.RelayResponsePayload) string {
	name := fmt.Sprintf("%T", payload)
	name = name[strings.LastIndexByte(name, '.')+1:]
	name = strings.TrimPrefix(name, "RelayResponsePayload")
	return name + " " + fmt.Sprintf("%+v", payload)
}

// relayErrorCodeDebug is a relay error code's Rust variant name.
func relayErrorCodeDebug(code core.RelayErrorCode) string {
	var name strings.Builder
	for _, word := range strings.Split(string(code), "_") {
		if word != "" {
			name.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
	}
	return name.String()
}

// historyShutdownReader ends remote calls before the shared MCP server joins
// its call goroutines: it stops the client at end of input, and on Close
// (Rust's Drop), which Serve calls before joining.
type historyShutdownReader struct {
	reader io.Reader
	client *historyClient
}

func newHistoryShutdownReader(reader io.Reader, client *historyClient) *historyShutdownReader {
	return &historyShutdownReader{reader: reader, client: client}
}

// Read reads from the wrapped reader and stops the client at end of input.
func (r *historyShutdownReader) Read(bytes []byte) (int, error) {
	n, err := r.reader.Read(bytes)
	if errors.Is(err, io.EOF) {
		r.client.stop()
	}
	return n, err
}

// Close stops the client, as dropping the Rust reader does.
func (r *historyShutdownReader) Close() error {
	r.client.stop()
	return nil
}

// Resumed transcripts can still issue retired tool calls, aggregate reads and legacy paging.
// The singular session spelling is accepted only at the worker boundary.
func decodeMemoryCall(name string, arguments any) (core.HistoryQuery, error) {
	obj, _ := arguments.(jsonvalue.Object)
	legacy := false
	switch name {
	case "read_session":
		for _, k := range []string{"start", "before", "limit", "aggregate"} {
			if _, ok := obj.Get(k); ok {
				legacy = true
			}
		}
	case "search_history":
		_, legacy = obj.Get("session_id")
	case "list_actions", "list_sessions", "summarize_actions":
	default:
		legacy = true
	}
	if legacy {
		encoded, err := jsonvalue.Marshal(jsonvalue.Object{{Key: "tool", Value: name}, {Key: "arguments", Value: arguments}})
		if err != nil {
			return nil, err
		}
		q, err := core.DecodeHistoryQuery(encoded)
		if err != nil {
			return nil, err
		}
		return q, core.ValidateHistoryRequest(q, core.RelayHistoryV4Protocol)
	}
	raw, err := jsonvalue.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	return core.DecodePublicHistoryQuery(name, raw)
}

func historyToolDefinitions() []any {
	type member = jsonvalue.Member
	integer := func(members ...member) jsonvalue.Object {
		return append(jsonvalue.Object{{Key: "type", Value: "integer"}}, members...)
	}
	chars := integer(member{Key: "minimum", Value: 1}, member{Key: "maximum", Value: 64000}, member{Key: "default", Value: 16000})
	id := jsonvalue.Object{{Key: "type", Value: "string"}, {Key: "description", Value: "A session ID, a unique prefix of one, a native session UUID, or \"self\" for the calling session."}}
	index := integer(member{Key: "minimum", Value: 0}, member{Key: "default", Value: 0})
	tool := func(name, description string, properties jsonvalue.Object, required ...string) any {
		requiredValues := make([]any, len(required))
		for i, field := range required {
			requiredValues[i] = field
		}
		return jsonvalue.Object{
			{Key: "name", Value: name},
			{Key: "description", Value: description},
			{Key: "annotations", Value: jsonvalue.Object{
				{Key: "readOnlyHint", Value: true},
				{Key: "destructiveHint", Value: false},
			}},
			{Key: "inputSchema", Value: jsonvalue.Object{
				{Key: "type", Value: "object"},
				{Key: "properties", Value: properties},
				{Key: "required", Value: requiredValues},
				{Key: "additionalProperties", Value: false},
			}},
		}
	}
	str := func(description string) jsonvalue.Object {
		return jsonvalue.Object{{Key: "type", Value: "string"}, {Key: "description", Value: description}}
	}
	enum := func(values ...string) jsonvalue.Object {
		items := make([]any, len(values))
		for i, v := range values {
			items[i] = v
		}
		return jsonvalue.Object{{Key: "type", Value: "string"}, {Key: "enum", Value: items}}
	}
	bounded := func(minimum, maximum int) jsonvalue.Object {
		return integer(member{Key: "minimum", Value: minimum}, member{Key: "maximum", Value: maximum})
	}
	boolType := jsonvalue.Object{{Key: "type", Value: "boolean"}}
	role := enum("user", "assistant", "tool", "event", "dialogue")
	slice := jsonvalue.Object{{Key: "type", Value: []any{"integer", "null"}}}
	cursor := str("Resume with next_cursor and the same filters and budgets.")
	order := enum("newest", "oldest")
	scope := jsonvalue.Object{
		{Key: "session_ids", Value: jsonvalue.Object{{Key: "type", Value: "array"}, {Key: "items", Value: id}, {Key: "minItems", Value: 1}, {Key: "maxItems", Value: 50}}},
		{Key: "project", Value: str("Project path or name.")},
		{Key: "since", Value: str("Inclusive lower bound, RFC3339 or UTC YYYY-MM-DD.")},
		{Key: "until", Value: str("Inclusive upper bound, RFC3339 or UTC YYYY-MM-DD.")},
		{Key: "include_self", Value: append(boolType, member{Key: "description", Value: "Include the calling session in global queries. Explicit IDs always include it."})},
	}
	filters := slices.Concat(scope, jsonvalue.Object{
		{Key: "tool", Value: str("Exact tool name, case insensitive.")},
		{Key: "text", Value: str("Literal substring of tool name, command preview, error or retained parameters.")},
		{Key: "failed_only", Value: boolType}, {Key: "exit_code", Value: integer()}, {Key: "min_duration_ms", Value: index}, {Key: "limit", Value: bounded(1, 100)},
	})
	return []any{
		tool("list_sessions", "Browse retained top-level sessions and inspect message, action, failure and subagent counts. Include usage for tokens and cost in 10^-10 USD. Snapshots can lag live sessions.", slices.Concat(scope, jsonvalue.Object{
			{Key: "harness", Value: str("Harness name.")}, {Key: "archived", Value: boolType}, {Key: "include_usage", Value: boolType}, {Key: "order", Value: order}, {Key: "limit", Value: bounded(1, 100)}, {Key: "cursor", Value: cursor},
		})),
		tool("search_history", "Search indexed transcripts with FTS5 stemming, quoted phrases, OR and prefix*. Global searches return one excerpt per session. Set session_ids for individual hits. Expand snapshot index i with read_session slice_begin=i, slice_end=i+1. Tool hits carry action_id.", slices.Concat(scope, jsonvalue.Object{
			{Key: "query", Value: append(str("Nonblank full-text query, up to 4096 bytes."), member{Key: "minLength", Value: 1})}, {Key: "role", Value: role}, {Key: "order", Value: order}, {Key: "limit", Value: bounded(1, 50)}, {Key: "context_messages", Value: bounded(0, 5)}, {Key: "max_chars", Value: chars}, {Key: "cursor", Value: cursor},
		}), "query"),
		tool("read_session", "Read one indexed snapshot. Signed Python slice bounds count all messages before role filtering. Use slice_begin=-1 for the last message. Follow next or earlier by replacing paging arguments. For truncated text request just [i,i+1) with offset=next_offset. Tool messages carry action_id.", jsonvalue.Object{
			{Key: "session_id", Value: id}, {Key: "slice_begin", Value: slice}, {Key: "slice_end", Value: slice}, {Key: "tail", Value: boolType}, {Key: "offset", Value: index}, {Key: "role", Value: role}, {Key: "max_chars", Value: chars}, {Key: "max_message_chars", Value: bounded(0, 64000)},
		}, "session_id"),
		tool("list_actions", "List calls with canonical snapshot index i. Native refresh can expire action IDs. Request redacted input or output within max_chars. For offset use one action_ids entry and exactly one detail field. Protected payloads are withheld except retained redacted spawn inputs.", slices.Concat(filters, jsonvalue.Object{
			{Key: "action_ids", Value: jsonvalue.Object{{Key: "type", Value: "array"}, {Key: "items", Value: str("Opaque action_id.")}, {Key: "minItems", Value: 1}}},
			{Key: "sort", Value: enum("newest", "oldest", "slowest")}, {Key: "include_input", Value: boolType}, {Key: "include_output", Value: boolType}, {Key: "offset", Value: index}, {Key: "max_chars", Value: bounded(1, 262144)}, {Key: "cursor", Value: cursor},
		})),
		tool("summarize_actions", "Rank groups across matching calls. Group by command for the executable starting the first statement in the saved preview. Ignore arguments and keep wrappers such as sudo. Incomplete statements and unknown names use the tool name. Samples carry action_id, session_id and snapshot index i for list_actions and read_session.", slices.Concat(filters, jsonvalue.Object{
			{Key: "group_by", Value: enum("tool", "command", "session", "error")}, {Key: "sort_by", Value: enum("count", "failed", "duration")}, {Key: "samples", Value: bounded(0, 5)},
		})),
	}
}
