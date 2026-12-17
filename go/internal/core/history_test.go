// Port of the tests in mj-core/src/history.rs.

package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func historySearch(query string, sessionIDs []string, sessionID *string) HistoryQuerySearchHistory {
	var ids *[]string
	if sessionIDs != nil {
		ids = &sessionIDs
	}
	return HistoryQuerySearchHistory{
		Query: query, SessionIDs: ids, SessionID: sessionID,
		Limit: 20, ContextMessages: 0, MaxChars: 16_000,
	}
}

func historyPtr(value string) *string { return &value }

func TestSearchHistoryWireFormAcceptsSingularAliasAndUnionsIt(t *testing.T) {
	wire := []byte(`{"tool":"search_history","arguments":{"query":"x","session_ids":["a","b"],"session_id":"b"}}`)
	query, err := DecodeHistoryQuery(wire)
	if err != nil {
		t.Fatal(err)
	}
	search, ok := query.(HistoryQuerySearchHistory)
	if !ok {
		t.Fatalf("expected SearchHistory, got %T", query)
	}
	if search.Limit != 20 || search.MaxChars != 16_000 || search.ContextMessages != 0 {
		t.Fatalf("%+v", search)
	}
	if got := MergedSearchHistorySessionIDs(*search.SessionIDs, search.SessionID); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("%q", got)
	}
	if err := query.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := MergedSearchHistorySessionIDs(nil, historyPtr("only")); !slices.Equal(got, []string{"only"}) {
		t.Fatalf("%q", got)
	}
}

func TestSearchHistoryValidationBoundsQueryRoleOrderAndScope(t *testing.T) {
	if err := historySearch("  ", nil, nil).Validate(); err != nil {
		t.Fatalf("listing query: %v", err)
	}
	if historySearch(strings.Repeat("q", 4097), nil, nil).Validate() == nil {
		t.Fatal("a long query passed")
	}
	badRole := historySearch("q", nil, nil)
	badRole.Role = historyPtr("system")
	badRole.Order = nil
	if badRole.Validate() == nil {
		t.Fatal("a bad role passed")
	}
	badOrder := historySearch("q", nil, nil)
	badOrder.Order = historyPtr("random")
	if badOrder.Validate() == nil {
		t.Fatal("a bad order passed")
	}
	many := make([]string, 0, 50)
	for i := range 50 {
		many = append(many, fmt.Sprintf("s%d", i))
	}
	atLimit := historySearch("q", nil, nil)
	atLimit.SessionIDs = &many
	if err := atLimit.Validate(); err != nil {
		t.Fatal(err)
	}
	// The singular alias counts toward the 50-session limit after the union.
	atLimit.SessionID = historyPtr("extra")
	if atLimit.Validate() == nil {
		t.Fatal("51 sessions passed")
	}
	if historySearch("q", []string{" "}, nil).Validate() == nil {
		t.Fatal("a blank session id passed")
	}
	if historySearch("q", nil, historyPtr(strings.Repeat("x", 257))).Validate() == nil {
		t.Fatal("a long session id passed")
	}
	// Oversized context is clamped at execution, never rejected here.
	context := historySearch("q", nil, nil)
	context.ContextMessages = 200
	if err := context.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchHistoryNeedsTheSearchHistoryRelayProtocol(t *testing.T) {
	request := RelayRequestHistoryQuery{Query: historySearch("q", nil, nil)}
	if got := RelayRequestMinimumProtocol(request); got != RelaySearchHistoryProtocol {
		t.Fatalf("%d", got)
	}
	if RelayRequestSupportedAt(request, RelaySearchHistoryProtocol-1) {
		t.Fatal("search_history reaches a protocol 91 worker")
	}
	legacy := RelayRequestHistoryQuery{Query: HistoryQuerySearchSessions{Query: "q", Limit: 20}}
	if got := RelayRequestMinimumProtocol(legacy); got != 16 {
		t.Fatalf("%d", got)
	}
}

func TestWorkersWithContextClearButWithoutHistoryDoNotReceiveHistoryQueries(t *testing.T) {
	negotiated, ok := RelayVersionRangeCurrent.Negotiate(RelayVersionRange{Min: 1, Max: 15})
	if !ok {
		t.Fatal("no common relay protocol")
	}
	if !RelayRequestSupportedAt(RelayRequestSubmit{CommandID: "clear", Command: RelayCommandClearContext{}}, negotiated) {
		t.Fatal("context clear is not supported")
	}
	if RelayRequestSupportedAt(RelayRequestHistoryRequests{}, negotiated) {
		t.Fatal("history requests reach an old worker")
	}
	if !RelayRequestSupportedAt(RelayRequestHistoryRequests{}, RelayProtocolVersion) {
		t.Fatal("history requests are not supported")
	}
}

func TestReadSessionWireOmitsNewFieldsUnlessUsedAndLegacyShapesParse(t *testing.T) {
	plain, err := DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":{"session_id":"s","start":3}}`))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tail", "before", "max_message_chars"} {
		if _, leaked := decoded.Arguments[key]; leaked {
			t.Fatalf("%s leaked: %s", key, wire)
		}
	}
	if protocol, _ := HistoryQueryProtocolRequirement(plain); protocol != 16 {
		t.Fatalf("plain read needs protocol %d", protocol)
	}
	tail, err := DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":{"session_id":"s","tail":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := tail.Validate(); err != nil {
		t.Fatal(err)
	}
	request := RelayRequestHistoryQuery{Query: tail}
	if got := RelayRequestMinimumProtocol(request); got != RelayReadSessionV2Protocol {
		t.Fatalf("tail read needs protocol %d", got)
	}
	if RelayRequestSupportedAt(request, RelayReadSessionV2Protocol-1) {
		t.Fatal("a tail read is supported before protocol 94")
	}
	// Older workers send the brief request unchanged.
	brief, err := DecodeHistoryQuery([]byte(`{"tool":"get_session_brief","arguments":{"session_id":"s"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if protocol, _ := HistoryQueryProtocolRequirement(brief); protocol != 16 {
		t.Fatalf("brief needs protocol %d", protocol)
	}
}

func TestReadSessionExplicitTailKeepsModernWireAndDefaultSlice(t *testing.T) {
	for _, tail := range []bool{false, true} {
		t.Run(fmt.Sprintf("tail=%t", tail), func(t *testing.T) {
			wire := []byte(fmt.Sprintf(`{"tool":"read_session","arguments":{"session_id":"s","tail":%t}}`, tail))
			query, err := DecodeHistoryQuery(wire)
			if err != nil {
				t.Fatal(err)
			}
			read := query.(HistoryQueryReadSession)
			if !read.modernRead || read.Tail != tail {
				t.Fatalf("decoded query %#v", read)
			}
			marshaled, err := json.Marshal(query)
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				Arguments map[string]json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(marshaled, &envelope); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"start", "limit"} {
				if _, present := envelope.Arguments[key]; present {
					t.Fatalf("modern tail added legacy %s: %s", key, marshaled)
				}
			}
			query, err = DecodeHistoryQuery(marshaled)
			if err != nil {
				t.Fatal(err)
			}
			defaulted := query.(HistoryQueryReadSession)
			if !defaulted.DefaultReadSlice() || defaulted.Tail != tail {
				t.Fatalf("defaulted query %#v", defaulted)
			}
		})
	}
}

func TestFreshReadArgumentsUseModernDefaultSlice(t *testing.T) {
	role := "assistant"
	begin, end := int64(2), int64(8)
	for _, test := range []struct {
		name  string
		query HistoryQueryReadSession
	}{
		{name: "plain", query: HistoryQueryReadSession{SessionID: "s"}},
		{name: "open-ended", query: HistoryQueryReadSession{SessionID: "s", SliceBegin: &begin}},
		{name: "whole summary", query: HistoryQueryReadSession{SessionID: "s", Aggregate: true}},
		{name: "role and tail", query: HistoryQueryReadSession{SessionID: "s", Role: &role, Tail: true}},
		{name: "explicit slice", query: HistoryQueryReadSession{SessionID: "s", SliceBegin: &begin, SliceEnd: &end}},
	} {
		t.Run(test.name, func(t *testing.T) {
			arguments, err := test.query.MarshalArgumentsJSON()
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(arguments, &fields); err != nil {
				t.Fatal(err)
			}
			if _, present := fields["start"]; present {
				t.Fatalf("fresh read added legacy start: %s", arguments)
			}
			if _, present := fields["limit"]; present {
				t.Fatalf("fresh read added legacy limit: %s", arguments)
			}
			wire, err := json.Marshal(struct {
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			}{Tool: "read_session", Arguments: arguments})
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := DecodeHistoryQuery(wire)
			if err != nil {
				t.Fatal(err)
			}
			read := decoded.(HistoryQueryReadSession)
			if !reflect.DeepEqual(read.SliceBegin, test.query.SliceBegin) || !reflect.DeepEqual(read.SliceEnd, test.query.SliceEnd) {
				t.Fatalf("wire changed bounds: %#v", read)
			}
			if test.name == "role and tail" && (read.Role == nil || *read.Role != role || !read.Tail) {
				t.Fatalf("role/tail lost: %#v", read)
			}
			if test.name == "explicit slice" {
				request := RelayRequestHistoryQuery{Query: read}
				if got := RelayRequestMinimumProtocol(request); got != RelayHistoryV3Protocol {
					t.Fatalf("slice needs protocol %d, want %d", got, RelayHistoryV3Protocol)
				}
			}
		})
	}
}

func TestReadSessionValidationRejectsForwardCursorsWithBackwardPagingAndAcceptsZeroCap(t *testing.T) {
	read := func(arguments string) error {
		t.Helper()
		query, err := DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":` + arguments + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return query.Validate()
	}
	if read(`{"session_id":"s","tail":true,"start":1}`) == nil {
		t.Fatal("tail with start was accepted")
	}
	if read(`{"session_id":"s","before":5,"offset":1}`) == nil {
		t.Fatal("before with offset was accepted")
	}
	if err := read(`{"session_id":"s","before":5,"start":0,"offset":0}`); err != nil {
		t.Fatal(err)
	}
	if err := read(`{"session_id":"s","role":"dialogue","max_message_chars":0}`); err != nil {
		t.Fatal(err)
	}
	dialogue := historySearch("q", nil, nil)
	role := "dialogue"
	dialogue.Role = &role
	if err := dialogue.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryRequestAcceptsOlderWorkerBlameNullField(t *testing.T) {
	var request HistoryRequest
	if err := json.Unmarshal([]byte(`{
		"request_id": "older-worker",
		"query": {"tool": "get_session_brief", "arguments": {"session_id": "session"}},
		"blame": null
	}`), &request); err != nil {
		t.Fatal(err)
	}
	if request.RequestID != "older-worker" {
		t.Fatal(request.RequestID)
	}
	if _, ok := request.Query.(HistoryQueryGetSessionBrief); !ok {
		t.Fatalf("%T", request.Query)
	}
}

// No Rust counterpart: these are the inputs serde refuses for the unsigned
// `usize` fields, `Option<Vec<String>>` elements and derived-struct members,
// and what Rust's own decode of a worker's reply would refuse, so a Go
// worker must not queue them either.
func TestHistoryQueryDecodingRefusesWhatSerdeRefuses(t *testing.T) {
	cases := []struct{ name, wire, want string }{
		{"negative limit", `{"tool":"search_history","arguments":{"query":"x","limit":-1}}`, "limit"},
		{"negative context", `{"tool":"search_history","arguments":{"query":"x","context_messages":-1}}`, "context_messages"},
		{"fractional max_chars", `{"tool":"search_history","arguments":{"query":"x","max_chars":1.5}}`, "max_chars"},
		{"null limit", `{"tool":"search_history","arguments":{"query":"x","limit":null}}`, "null for field `limit`"},
		{"null max_chars", `{"tool":"search_history","arguments":{"query":"x","max_chars":null}}`, "null for field `max_chars`"},
		{"null query", `{"tool":"search_history","arguments":{"query":null}}`, "null for field `query`"},
		{"null session id", `{"tool":"search_history","arguments":{"query":"x","session_ids":["a",null]}}`, "null"},
		{"duplicate query", `{"tool":"search_history","arguments":{"query":"x","query":"y"}}`, "duplicate field `query`"},
		{"duplicate tool", `{"tool":"search_history","tool":"search_history","arguments":{"query":"x"}}`, "duplicate field `tool`"},
		{"negative sessions limit", `{"tool":"search_sessions","arguments":{"query":"x","limit":-1}}`, "limit"},
		{"negative brief max_chars", `{"tool":"get_session_brief","arguments":{"session_id":"s","max_chars":-5}}`, "max_chars"},
		{"negative search_session start", `{"tool":"search_session","arguments":{"session_id":"s","query":"x","start":-1}}`, "start"},
		{"negative read_session offset", `{"tool":"read_session","arguments":{"session_id":"s","offset":-1}}`, "offset"},
		{"null read_session limit", `{"tool":"read_session","arguments":{"session_id":"s","limit":null}}`, "null for field `limit`"},
	}
	for _, c := range cases {
		_, err := DecodeHistoryQuery([]byte(c.wire))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one naming %q", c.name, err, c.want)
		}
	}
	var request HistoryRequest
	err := json.Unmarshal([]byte(`{"request_id":"a","request_id":"b","query":{"tool":"get_session_brief","arguments":{"session_id":"s"}}}`), &request)
	if err == nil || !strings.Contains(err.Error(), "duplicate field `request_id`") {
		t.Errorf("duplicate request_id: error = %v", err)
	}
	// serde's usize holds what Go's int does not.
	query, err := DecodeHistoryQuery([]byte(`{"tool":"search_history","arguments":{"query":"x","limit":18446744073709551615}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := query.(HistoryQuerySearchHistory).Limit; got != 18446744073709551615 {
		t.Fatalf("limit = %d", got)
	}
}

// Go: encoding/json matches a member to a field without regard to case,
// where serde matches the exact name and ignores any other member.
func TestSerdeDecodeStructMatchesMemberNamesExactly(t *testing.T) {
	type row struct {
		Name  string  `json:"name"`
		Limit *uint64 `json:"limit"`
	}
	var got row
	if err := SerdeDecodeStruct([]byte(`{"name":"a","LIMIT":7,"Limit":8}`), &got, false); err != nil {
		t.Fatal(err)
	}
	if got.Name != "a" || got.Limit != nil {
		t.Fatalf("an upper-cased member is ignored: %+v", got)
	}
	got = row{}
	if err := SerdeDecodeStruct([]byte(`{"name":"a","limit":3,"LIMIT":7}`), &got, false); err != nil {
		t.Fatal(err)
	}
	if got.Limit == nil || *got.Limit != 3 {
		t.Fatalf("the exact member wins over one of another case: %+v", got)
	}
	err := SerdeDecodeStruct([]byte(`{"NAME":"a"}`), &got, false)
	if err == nil || !strings.Contains(err.Error(), "missing field `name`") {
		t.Fatalf("a required member of another case is missing: %v", err)
	}
	if err := SerdeDecodeStruct([]byte(`{"name":"a","LIMIT":7}`), &got, true); err == nil || !strings.Contains(err.Error(), "unknown field `LIMIT`") {
		t.Fatalf("denying unknown members refuses it: %v", err)
	}
}

func TestHistoryV3Wire(t *testing.T) {
	cases := []struct {
		input    string
		valid    bool
		protocol uint32
	}{
		{`{"tool":"list_sessions","arguments":{"include_usage":true}}`, true, RelayHistoryV4Protocol},
		{`{"tool":"list_actions","arguments":{"action_ids":["key"],"include_input":true,"offset":3}}`, true, RelayHistoryV4Protocol},
		{`{"tool":"summarize_actions","arguments":{"group_by":"error","samples":3}}`, true, RelayHistoryV4Protocol},
		{`{"tool":"search_history","arguments":{"query":"git","role":"tool"}}`, true, RelayHistoryV4Protocol},
		{`{"tool":"search_history","arguments":{"query":"git","include_self":true}}`, true, RelayHistoryV4Protocol},
		{`{"tool":"search_history","arguments":{}}`, true, RelayHistoryV3Protocol},
		{`{"tool":"search_history","arguments":{"query":null}}`, false, 0},
		{`{"tool":"search_history","arguments":{"role":"dialogue"}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"self","slice_begin":-2}}`, true, RelayHistoryV3Protocol},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":null}}`, true, 16},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":null,"aggregate":null}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":1,"limit":21}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":2,"slice_end":8,"tail":true,"role":"assistant","max_chars":100}}`, true, RelayHistoryV4Protocol},
		{`{"tool":"read_session","arguments":{"session_id":"x","tail":true}}`, true, RelayReadSessionV2Protocol},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":1,"tail":true,"offset":1}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":1,"tail":true,"before":3}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":1,"tail":true,"start":3}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":1,"tail":true,"limit":21}}`, false, 0},
		{`{"tool":"read_session","arguments":{"session_id":"x","slice_begin":1,"tail":true,"aggregate":true}}`, false, 0},
		{`{"tool":"query_actions","arguments":{"action_id":"a","include_output":true}}`, true, RelayHistoryV3Protocol},
		{`{"tool":"query_actions","arguments":{"session_ids":[]}}`, false, 0},
		{`{"tool":"query_actions","arguments":{"session_ids":[null]}}`, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			q, err := DecodeHistoryQuery([]byte(tc.input))
			if err == nil {
				err = q.Validate()
			}
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
			if err == nil {
				if got, _ := HistoryQueryProtocolRequirement(q); got != tc.protocol {
					t.Fatalf("protocol=%d, want %d", got, tc.protocol)
				}
			}
		})
	}
}

func TestHistoryLegacyArchiveNames(t *testing.T) {
	for _, name := range []string{"read_session", "search_history", "query_actions", "get_session_brief", "search_sessions", "search_session"} {
		if !IsLegacyPrivateTool(name) {
			t.Errorf("legacy memory call %s would leak", name)
		}
	}
	for _, name := range []string{"list_sessions", "list_actions", "summarize_actions"} {
		if IsLegacyPrivateTool(name) || !IsProtectedMjolnirMCPToolName("mcp__mj-memory__"+name) {
			t.Errorf("unexpected protection for %s", name)
		}
	}
}
