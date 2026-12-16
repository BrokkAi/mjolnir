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
	encoded, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "tool", Value: name},
		{Key: "arguments", Value: arguments},
	})
	if err != nil {
		return nil, false, err
	}
	query, err := core.DecodeHistoryQuery(encoded)
	if err != nil {
		return nil, false, err
	}
	if err := query.Validate(); err != nil {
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

// historyToolDefinitions is the MCP definitions of the history tools:
// `search_history`, `read_session`, and `query_actions`. `get_session_brief`,
// `search_sessions`, and `search_session` still dispatch through
// historyClient.call for resumed transcripts and older workers; retire
// their variants and handlers once RelayMinProtocolVersion >=
// RelayReadSessionV2Protocol.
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
	searchHistory := tool(
		"search_history",
		"Full-text search of earlier coding sessions, across all of them or within chosen ones. Matching is SQLite FTS5 with the `porter unicode61` tokenizer, case-insensitive, never regular expressions. Supported: Porter word stemming (`inventory` finds `inventories`, `retry` finds `retries`); whitespace-separated terms, all of which must match (AND); \"quoted phrases\" matching adjacent tokens in order (still Porter-stemmed, not literal byte-exact: \"retry inventory\" can match \"retries inventories\"); `OR` or `|` between alternatives, which bind tighter than AND (`1591 OR 1589 mbx` means `(1591 OR 1589) AND mbx`); and an explicit trailing `*` for prefixes (`a25b06ab*`, `5992*`, `diff-scop*`), which is how to find a short SHA, a session ID prefix, or a partial word. Not supported: regular expressions, and leading or mid-word wildcards (`*foo`, `foo*bar`). Scope: omit session_ids to search all indexed top-level sessions newest first, excluding the calling session (reported as self_hits_omitted). A global search returns one excerpt and a match count per session, up to limit. Continue with next_cursor or search within a session for every hit. Pass session_ids (1 to 50 session IDs, unique prefixes, native UUIDs, or \"self\") for an uncapped search inside those sessions only. Sub-agent transcripts are not indexed; they appear in unresolved_sessions with parent_session_id and report_dir. Every hit carries i (message index), excerpt_offset, next_offset (when the excerpt was cut), text_chars, and hits_in_session. Omit query or use an empty query to list recent sessions; since and until filter sessions by interval overlap. Expand a hit with read_session(session_id, slice_begin=i, slice_end=i+1), use slice_begin=-1 for the last message, or aggregate=true for a whole-session summary. With zero hits, term_counts lists the matches per term, and prefix_hits shows how many a trailing `*` would add. Indexed snapshots can lag live sessions and may omit timestamps or older tool output.",
		jsonvalue.Object{
			{Key: "project", Value: str("Filter by project path.")},
			{Key: "since", Value: str("Inclusive interval overlap start: RFC3339 or UTC YYYY-MM-DD.")},
			{Key: "until", Value: str("Inclusive interval overlap end: RFC3339 or UTC YYYY-MM-DD.")},
			{Key: "query", Value: str("Optional; omit or leave empty to list sessions. Terms, \"phrases\", `a OR b` alternatives, and `prefix*` terms. Not a regular expression.")},
			{Key: "session_ids", Value: jsonvalue.Object{
				{Key: "type", Value: "array"},
				{Key: "items", Value: jsonvalue.Object{{Key: "type", Value: "string"}}},
				{Key: "maxItems", Value: 50},
				{Key: "description", Value: "Search only these sessions: session IDs, unique prefixes, native UUIDs, or \"self\" for the calling session. Omit to search all sessions."},
			}},
			{Key: "role", Value: jsonvalue.Object{
				{Key: "type", Value: "string"},
				{Key: "enum", Value: []any{"user", "assistant", "tool", "dialogue"}},
				{Key: "description", Value: "Match only messages from this role. \"dialogue\" matches user and assistant messages, not tool summaries."},
			}},
			{Key: "order", Value: jsonvalue.Object{
				{Key: "type", Value: "string"},
				{Key: "enum", Value: []any{"newest", "oldest"}},
				{Key: "default", Value: "newest"},
				{Key: "description", Value: "Order sessions and messages newest or oldest first. Listings use session start time. Newest-first full-text searches use last activity."},
			}},
			{Key: "limit", Value: integer(member{Key: "minimum", Value: 1}, member{Key: "maximum", Value: 50}, member{Key: "default", Value: 20},
				member{Key: "description", Value: "Hits per page. Context messages do not count."})},
			{Key: "context_messages", Value: integer(member{Key: "minimum", Value: 0}, member{Key: "maximum", Value: 5}, member{Key: "default", Value: 0},
				member{Key: "description", Value: "Adjacent messages to return before and after each hit."})},
			{Key: "max_chars", Value: integer(member{Key: "minimum", Value: 1}, member{Key: "maximum", Value: 64000}, member{Key: "default", Value: 16000},
				member{Key: "description", Value: "Character budget for the page. A page returns fewer hits plus next_cursor rather than exceed it."})},
			{Key: "cursor", Value: str("next_cursor from the previous page of the same query, role, and scope.")},
		},
	)
	return []any{
		searchHistory,
		tool(
			"read_session",
			"Read a session using Python-style signed slice_begin and slice_end over role-filtered messages. Use slice_begin=-1 for the last message. To follow next or earlier, replace prior paging arguments with the returned fields and preserve role and text budgets. If both appear, save earlier while following next to finish a split message. Set aggregate=true for a compact structural summary, action counts, capped failure and slow samples, and full-slice usage. Indexed snapshots can lag live sessions. Cite session IDs and message indices.",
			jsonvalue.Object{
				{Key: "session_id", Value: id},
				{Key: "slice_begin", Value: jsonvalue.Object{{Key: "type", Value: []any{"integer", "null"}}, {Key: "description", Value: "Inclusive Python-style signed slice start."}}},
				{Key: "slice_end", Value: jsonvalue.Object{{Key: "type", Value: []any{"integer", "null"}}, {Key: "description", Value: "Exclusive Python-style signed slice end."}}},
				{Key: "tail", Value: jsonvalue.Object{{Key: "type", Value: "boolean"}, {Key: "description", Value: "Read the last page of the selected slice. The earlier continuation sets this to true."}}},
				{Key: "aggregate", Value: jsonvalue.Object{{Key: "type", Value: "boolean"}}},
				{Key: "offset", Value: index},
				{Key: "role", Value: jsonvalue.Object{
					{Key: "type", Value: "string"},
					{Key: "enum", Value: []any{"user", "assistant", "tool", "dialogue"}},
					{Key: "description", Value: "Only messages from this role; \"dialogue\" is user plus assistant."},
				}},
				{Key: "max_chars", Value: chars},
				{Key: "max_message_chars", Value: integer(member{Key: "minimum", Value: 0}, member{Key: "maximum", Value: 64000},
					member{Key: "description", Value: "Show at most this many characters of each message; 0 means no cap."})},
			},
			"session_id",
		),
		tool("query_actions", "List or summarize tool calls across visible indexed sessions. Drill into one action_id with include_input or include_output. output_limit bounds each redacted preview in bytes. History covers top-level sessions. Full redacted spawn_* inputs survive archival. Other protected MCP payloads are withheld.", jsonvalue.Object{
			{Key: "action_id", Value: str("Action to inspect. List actions again if a native transcript refresh expired the ID.")},
			{Key: "session_id", Value: id},
			{Key: "session_ids", Value: jsonvalue.Object{{Key: "type", Value: "array"}, {Key: "items", Value: jsonvalue.Object{{Key: "type", Value: "string"}}}}},
			{Key: "project", Value: str("Project path.")},
			{Key: "tool", Value: str("Tool name filter.")},
			{Key: "command", Value: str("Case-insensitive literal text anywhere in the retained command or target preview (up to 256 characters, sometimes shorter).")},
			{Key: "search", Value: str("Search action metadata.")},
			{Key: "failed_only", Value: jsonvalue.Object{{Key: "type", Value: "boolean"}}},
			{Key: "exit_code", Value: integer()},
			{Key: "min_duration_ms", Value: integer(member{Key: "minimum", Value: 0})},
			{Key: "since", Value: str("RFC3339 or UTC YYYY-MM-DD.")},
			{Key: "until", Value: str("RFC3339 or UTC YYYY-MM-DD.")},
			{Key: "summary_only", Value: jsonvalue.Object{{Key: "type", Value: "boolean"}}},
			{Key: "include_input", Value: jsonvalue.Object{{Key: "type", Value: "boolean"}}},
			{Key: "include_output", Value: jsonvalue.Object{{Key: "type", Value: "boolean"}}},
			{Key: "output_limit", Value: integer(member{Key: "minimum", Value: 1}, member{Key: "maximum", Value: 262144})},
			{Key: "limit", Value: integer(member{Key: "minimum", Value: 1}, member{Key: "maximum", Value: 100})},
			{Key: "cursor", Value: str("Cursor from the preceding page.")},
		}),
	}
}
