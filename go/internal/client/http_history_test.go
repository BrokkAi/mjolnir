package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestHistoryClientSendsRawArgumentsAndDetailQuery(t *testing.T) {
	type call struct {
		method, uri, body string
	}
	var calls []call
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		calls = append(calls, call{method: r.Method, uri: r.RequestURI, body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"session_id":"s","ok":true}`)
	}))
	t.Cleanup(server.Close)
	api, err := NewHttpDaemonClient(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	begin := int64(-1)
	role := "dialogue"
	search, err := api.HistorySearch(ctx, core.HistoryQuerySearchHistory{Query: "needle", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.HistoryRead(ctx, core.HistoryQueryReadSession{SessionID: "s", SliceBegin: &begin, Role: &role}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.HistoryActions(ctx, core.HistoryQueryQueryActions{FailedOnly: true, Limit: 4}); err != nil {
		t.Fatal(err)
	}
	limit := uint64(128)
	if _, err := api.HistoryAction(ctx, "action/one ?", true, true, &limit); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(search, &decoded); err != nil || decoded["ok"] != true {
		t.Fatalf("raw result %s: %v", search, err)
	}
	if len(calls) != 4 {
		t.Fatalf("calls %#v", calls)
	}
	for i, path := range []string{"/api/v1/history/search", "/api/v1/history/read", "/api/v1/history/actions"} {
		if calls[i].method != http.MethodPost || calls[i].uri != path {
			t.Errorf("call %d: %#v", i, calls[i])
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(calls[i].body), &body); err != nil {
			t.Fatal(err)
		}
		if _, envelope := body["tool"]; envelope {
			t.Errorf("call %d sent relay envelope: %s", i, calls[i].body)
		}
		if _, envelope := body["arguments"]; envelope {
			t.Errorf("call %d sent relay envelope: %s", i, calls[i].body)
		}
	}
	if !strings.Contains(calls[0].body, `"query":"needle"`) || !strings.Contains(calls[1].body, `"slice_begin":-1`) || !strings.Contains(calls[2].body, `"failed_only":true`) {
		t.Fatalf("argument bodies %#v", calls)
	}
	if calls[3].method != http.MethodGet || !strings.HasPrefix(calls[3].uri, "/api/v1/history/actions/action%2Fone%20%3F?") || !strings.Contains(calls[3].uri, "include_input=true") || !strings.Contains(calls[3].uri, "include_output=true") || !strings.Contains(calls[3].uri, "output_limit=128") {
		t.Fatalf("detail call %#v", calls[3])
	}
}

func TestHistoryReadPostsBodiesThatSelectTheExpectedSlice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	api, err := NewHttpDaemonClient(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}

	decode := func(arguments string) core.HistoryQueryReadSession {
		t.Helper()
		query, err := core.DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":` + arguments + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return query.(core.HistoryQueryReadSession)
	}
	u64 := func(value uint64) *uint64 { return &value }
	i64 := func(value int64) *int64 { return &value }
	role := "assistant"
	begin, end := int64(2), int64(8)
	for _, test := range []struct {
		name         string
		query        core.HistoryQueryReadSession
		begin, end   *int64
		start, limit *uint64
		before       *uint64
		role         *string
		tail         bool
	}{
		{name: "plain", query: core.HistoryQueryReadSession{SessionID: "s"}, begin: i64(0)},
		{name: "role and tail", query: core.HistoryQueryReadSession{SessionID: "s", Role: &role, Tail: true}, begin: i64(0), role: &role, tail: true},
		{name: "decoded legacy paging", query: decode(`{"session_id":"s","start":0,"limit":20}`), start: u64(0), limit: u64(20)},
		{name: "explicit legacy limit zero", query: decode(`{"session_id":"s","limit":0}`), start: u64(0), limit: u64(0)},
		{name: "start defaults legacy limit", query: core.HistoryQueryReadSession{SessionID: "s", Start: 3}, start: u64(3), limit: u64(core.PageDefault())},
		{name: "before defaults legacy limit", query: core.HistoryQueryReadSession{SessionID: "s", Before: u64(9)}, start: u64(0), limit: u64(core.PageDefault()), before: u64(9)},
		{name: "explicit slice", query: core.HistoryQueryReadSession{SessionID: "s", SliceBegin: &begin, SliceEnd: &end}, begin: &begin, end: &end},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := api.HistoryRead(context.Background(), test.query)
			if err != nil {
				t.Fatal(err)
			}
			var args map[string]json.RawMessage
			if err := json.Unmarshal(body, &args); err != nil {
				t.Fatal(err)
			}
			checkUint := func(key string, want *uint64) {
				t.Helper()
				value, present := args[key]
				if present != (want != nil) {
					t.Fatalf("%s present=%t, want %t: %s", key, present, want != nil, body)
				}
				if want != nil {
					var got uint64
					if err := json.Unmarshal(value, &got); err != nil || got != *want {
						t.Fatalf("%s=%s, want %d: %v", key, value, *want, err)
					}
				}
			}
			checkUint("start", test.start)
			checkUint("limit", test.limit)
			wire, err := json.Marshal(struct {
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			}{Tool: "read_session", Arguments: body})
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := core.DecodeHistoryQuery(wire)
			if err != nil {
				t.Fatal(err)
			}
			read := decoded.(core.HistoryQueryReadSession)
			read = core.DefaultHistoryReadSlice(read).(core.HistoryQueryReadSession)
			if (read.Before == nil) != (test.before == nil) || (read.Before != nil && *read.Before != *test.before) {
				t.Fatalf("before %#v, want %#v", read.Before, test.before)
			}
			if (read.SliceBegin == nil) != (test.begin == nil) || (read.SliceBegin != nil && *read.SliceBegin != *test.begin) {
				t.Fatalf("slice begin %#v, want %#v", read.SliceBegin, test.begin)
			}
			if (read.SliceEnd == nil) != (test.end == nil) || (read.SliceEnd != nil && *read.SliceEnd != *test.end) {
				t.Fatalf("slice end %#v, want %#v", read.SliceEnd, test.end)
			}
			if (read.Role == nil) != (test.role == nil) || (read.Role != nil && *read.Role != *test.role) || read.Tail != test.tail {
				t.Fatalf("role/tail %#v/%t", read.Role, read.Tail)
			}
		})
	}
}
