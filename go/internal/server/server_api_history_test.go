package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestHistoryRoutesRequireAuthentication(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	for _, route := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/v1/history/search", `{}`},
		{http.MethodPost, "/api/v1/history/read", `{"session_id":"s"}`},
		{http.MethodPost, "/api/v1/history/actions", `{}`},
		{http.MethodGet, "/api/v1/history/actions/a", ``},
	} {
		response := request(app, route.method, route.path, map[string]string{"Content-Type": "application/json"}, route.body)
		if response.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: status %d, want 401", route.method, route.path, response.Code)
		}
	}
}

func TestHistoryPostRoutesDecodeArgumentsStrictly(t *testing.T) {
	backend := &FakeBackend{historyResult: map[string]any{"answer": "ok"}}
	app, _ := apiApp(t, backend, nil)
	for _, test := range []struct {
		name, path, body string
		valid            bool
	}{
		{"search empty body", "/api/v1/history/search", ``, true},
		{"search object", "/api/v1/history/search", `{"query":"hello","limit":2}`, true},
		{"read", "/api/v1/history/read", `{"session_id":"self","slice_begin":-1}`, true},
		{"actions", "/api/v1/history/actions", `{"failed_only":true,"exit_code":-1}`, true},
		{"unknown field", "/api/v1/history/search", `{"unknown":true}`, false},
		{"null scalar", "/api/v1/history/search", `{"query":null}`, false},
		{"null collection", "/api/v1/history/search", `{"session_ids":[null]}`, false},
		{"listing role conflict", "/api/v1/history/search", `{"role":"user"}`, false},
		{"listing context conflict", "/api/v1/history/search", `{"context_messages":1}`, false},
		{"detail on collection", "/api/v1/history/actions", `{"action_id":"a"}`, false},
		{"caller override", "/api/v1/history/read", `{"session_id":"self","caller_session_id":"other"}`, false},
		{"detail output limit without output", "/api/v1/history/actions", `{"output_limit":10}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := backend.historyQueries.Len()
			response := postJSON(app, test.path, jsonAPIHeaders, test.body)
			want := http.StatusBadRequest
			if test.valid {
				want = http.StatusOK
			}
			if response.Code != want {
				t.Fatalf("status %d, want %d: %s", response.Code, want, response.Body.String())
			}
			if backend.historyQueries.Len() != before+map[bool]int{true: 1, false: 0}[test.valid] {
				t.Fatalf("backend calls %d, before %d", backend.historyQueries.Len(), before)
			}
			if test.valid && response.Body.String() != "{\"answer\":\"ok\"}" {
				t.Fatalf("response %s", response.Body.String())
			}
		})
	}
	queries := backend.historyQueries.All()
	search, ok := queries[0].(core.HistoryQuerySearchHistory)
	if !ok || search.Limit != core.PageDefault() || search.MaxChars != core.TextDefault() {
		t.Fatalf("empty search defaults %#v", queries[0])
	}
	read, ok := queries[2].(core.HistoryQueryReadSession)
	if !ok || read.SliceBegin == nil || *read.SliceBegin != -1 || read.SessionID != core.SelfSessionAlias {
		t.Fatalf("read query %#v", queries[2])
	}
}

func TestHistoryActionRouteParsesStrictDetailQuery(t *testing.T) {
	backend := &FakeBackend{}
	app, _ := apiApp(t, backend, nil)
	response := getWith(app, "/api/v1/history/actions/action%2Fone?include_input=true&include_output=true&output_limit=512", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status %d: %s", response.Code, response.Body.String())
	}
	queries := backend.historyQueries.All()
	if len(queries) != 1 {
		t.Fatalf("queries %d", len(queries))
	}
	query, ok := queries[0].(core.HistoryQueryQueryActions)
	if !ok || query.ActionID == nil || *query.ActionID != "action/one" || !query.IncludeInput || !query.IncludeOutput || query.OutputLimit == nil || *query.OutputLimit != 512 {
		t.Fatalf("query %#v", queries[0])
	}
	for _, path := range []string{
		"/api/v1/history/actions/a?unknown=true",
		"/api/v1/history/actions/a?include_input=true&include_input=false",
		"/api/v1/history/actions/a?include_input=yes",
		"/api/v1/history/actions/a?include_input=",
		"/api/v1/history/actions/a?output_limit=-1&include_output=true",
		"/api/v1/history/actions/a?output_limit=0&include_output=true",
		"/api/v1/history/actions/a?output_limit=1",
	} {
		before := backend.historyQueries.Len()
		response := getWith(app, path, apiBearer)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", path, response.Code)
		}
		if backend.historyQueries.Len() != before {
			t.Errorf("%s reached backend", path)
		}
	}
}

func TestHistorySearchBodyLimit(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	for _, chunked := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/history/search", strings.NewReader(strings.Repeat("x", defaultBodyLimit+1)))
		for k, v := range jsonAPIHeaders {
			req.Header.Set(k, v)
		}
		if chunked {
			req.ContentLength = -1
		}
		response := httptest.NewRecorder()
		app.ServeHTTP(response, req)
		if response.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("chunked=%v: status %d", chunked, response.Code)
		}
	}
}

func TestHistoryReadModernAndLegacyPaging(t *testing.T) {
	backend := &FakeBackend{}
	app, _ := apiApp(t, backend, nil)
	for _, test := range []struct {
		body      string
		wantSlice bool
		wantTail  bool
	}{
		{`{"session_id":"s"}`, true, false},
		{`{"session_id":"s","offset":3}`, true, false},
		{`{"session_id":"s","tail":true}`, true, true},
		{`{"session_id":"s","tail":false}`, true, false},
		{`{"session_id":"s","start":0}`, false, false},
		{`{"session_id":"s","before":4}`, false, false},
		{`{"session_id":"s","limit":5}`, false, false},
	} {
		response := postJSON(app, "/api/v1/history/read", jsonAPIHeaders, test.body)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", test.body, response.Code, response.Body.String())
		}
		queries := backend.historyQueries.All()
		read := queries[len(queries)-1].(core.HistoryQueryReadSession)
		if (read.SliceBegin != nil) != test.wantSlice || (read.SliceBegin != nil && *read.SliceBegin != 0) || read.Tail != test.wantTail {
			t.Fatalf("%s: %#v", test.body, read)
		}
	}
}
