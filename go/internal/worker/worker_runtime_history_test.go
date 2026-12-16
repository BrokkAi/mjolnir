// Port of the tests in mj-worker/src/worker_runtime/history.rs.

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TestDisconnectedControllerQueriesExpireAndReleaseCapacity: Rust runs this
// on tokio's paused clock and advances it past QUERY_TIMEOUT; here the
// endpoint's timeout is shortened instead.
func TestDisconnectedControllerQueriesExpireAndReleaseCapacity(t *testing.T) {
	endpoint := defaultHistoryEndpoint()
	endpoint.queryTimeout = 2 * time.Second
	query := core.HistoryQueryGetSessionBrief{SessionID: "session", MaxChars: 16_000}
	results := make(chan error, core.MaxPending)
	for range core.MaxPending {
		go func() {
			_, err := endpoint.Query(context.Background(), query)
			results <- err
		}()
	}
	for len(endpoint.Requests()) != core.MaxPending {
		time.Sleep(time.Millisecond)
	}
	_, err := endpoint.Query(context.Background(), query)
	if err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("err = %v", err)
	}
	for range core.MaxPending {
		err := <-results
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("err = %v", err)
		}
	}
	if len(endpoint.Requests()) != 0 {
		t.Fatal("expired queries must leave")
	}
	if len(endpoint.permits) != 0 {
		t.Fatalf("%d permits still held", len(endpoint.permits))
	}
}

func TestHistoryRepliesAreDeliveredAndCancelledRequestsDoNotAccumulate(t *testing.T) {
	endpoint := defaultHistoryEndpoint()
	request := core.HistoryQuerySearchSessions{Query: "needle", Limit: 20}
	type outcome struct {
		result core.HistoryResult
		err    error
	}
	pending := make(chan outcome, 1)
	go func() {
		result, err := endpoint.Query(context.Background(), request)
		pending <- outcome{result, err}
	}()
	var requests []core.HistoryRequest
	for {
		requests = endpoint.Requests()
		if len(requests) != 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	value, err := json.Marshal(map[string]any{"text": strings.Repeat("x", 100_000)})
	if err != nil {
		t.Fatal(err)
	}
	endpoint.Complete(core.HistoryResult{RequestID: requests[0].RequestID, Value: value, IsError: false})
	answered := <-pending
	if answered.err != nil {
		t.Fatal(answered.err)
	}
	var decoded map[string]string
	if err := json.Unmarshal(answered.result.Value, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded["text"]) != 100_000 {
		t.Fatalf("text length = %d", len(decoded["text"]))
	}
	if len(endpoint.Requests()) != 0 {
		t.Fatal("an answered query must leave")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan error, 1)
	go func() {
		_, err := endpoint.Query(ctx, core.HistoryQueryGetSessionBrief{SessionID: "session", MaxChars: 16_000})
		cancelled <- err
	}()
	for len(endpoint.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-cancelled; err == nil {
		t.Fatal("the cancelled query must end")
	}
	if len(endpoint.Requests()) != 0 {
		t.Fatal("a cancelled query must leave")
	}
}

// Requests is Rust's test-only `requests`: the live queries for a
// controller of this build's protocol.
func (e *historyEndpoint) Requests() []core.HistoryRequest {
	return e.RequestsForProtocol(core.RelayProtocolVersion)
}

func TestOlderControllersGetSearchHistoryFailedAndStillPollLegacyRequests(t *testing.T) {
	endpoint := defaultHistoryEndpoint()
	type outcome struct {
		result core.HistoryResult
		err    error
	}
	search := make(chan outcome, 1)
	go func() {
		result, err := endpoint.Query(context.Background(), core.HistoryQuerySearchHistory{
			Query: "needle", Limit: 20, ContextMessages: 0, MaxChars: 16_000,
		})
		search <- outcome{result, err}
	}()
	legacy := make(chan outcome, 1)
	go func() {
		result, err := endpoint.Query(context.Background(), core.HistoryQuerySearchSessions{Query: "needle", Limit: 20})
		legacy <- outcome{result, err}
	}()
	for len(endpoint.Requests()) != 2 {
		time.Sleep(time.Millisecond)
	}
	older := core.RelaySearchHistoryProtocol - 1
	listed := endpoint.RequestsForProtocol(older)
	if len(listed) != 1 {
		t.Fatalf("listed %d", len(listed))
	}
	if _, ok := listed[0].Query.(core.HistoryQuerySearchSessions); !ok {
		t.Fatalf("%T", listed[0].Query)
	}
	// The reply serializes with only variants an older controller knows.
	wire, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "search_history") {
		t.Fatal(string(wire))
	}
	failed := <-search
	if failed.err != nil {
		t.Fatal(failed.err)
	}
	if !failed.result.IsError {
		t.Fatal("the search was not failed")
	}
	var value map[string]any
	if err := json.Unmarshal(failed.result.Value, &value); err != nil {
		t.Fatal(err)
	}
	message, _ := value["error"].(string)
	if !strings.Contains(message, "requires controller relay protocol 92") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "connected controller uses 91") {
		t.Fatal(message)
	}
	select {
	case <-legacy:
		t.Fatal("the legacy query finished before its answer")
	default:
	}
	ok, err := json.Marshal(map[string]bool{"ok": true})
	if err != nil {
		t.Fatal(err)
	}
	endpoint.Complete(core.HistoryResult{RequestID: listed[0].RequestID, Value: ok, IsError: false})
	answered := <-legacy
	if answered.err != nil || answered.result.IsError {
		t.Fatalf("%+v %v", answered.result, answered.err)
	}
	if len(endpoint.Requests()) != 0 {
		t.Fatal("requests remain")
	}
}

func TestProtocol92ControllersGetPlainReadsButFailProtocol94ReadsWithARetryHint(t *testing.T) {
	endpoint := defaultHistoryEndpoint()
	type outcome struct {
		result core.HistoryResult
		err    error
	}
	read := func(tail bool) chan outcome {
		done := make(chan outcome, 1)
		go func() {
			result, err := endpoint.Query(context.Background(), core.HistoryQueryReadSession{
				SessionID: "session", Start: 0, Offset: 0, Role: nil, Limit: 20, MaxChars: 16_000,
				Tail: tail, Before: nil, MaxMessageChars: nil,
			})
			done <- outcome{result, err}
		}()
		return done
	}
	plain := read(false)
	tailed := read(true)
	for len(endpoint.Requests()) != 2 {
		time.Sleep(time.Millisecond)
	}
	listed := endpoint.RequestsForProtocol(core.RelaySearchHistoryProtocol)
	if len(listed) != 1 {
		t.Fatalf("listed %d", len(listed))
	}
	// Plain reads serialize without the protocol-94 keys an older
	// controller rejects.
	wire, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "tail") || strings.Contains(string(wire), "max_message_chars") {
		t.Fatal(string(wire))
	}
	failed := <-tailed
	if failed.err != nil {
		t.Fatal(failed.err)
	}
	if !failed.result.IsError {
		t.Fatal("the tail read was not failed")
	}
	var value map[string]any
	if err := json.Unmarshal(failed.result.Value, &value); err != nil {
		t.Fatal(err)
	}
	message, _ := value["error"].(string)
	for _, want := range []string{
		"requires controller relay protocol 94",
		"connected controller uses 92",
		"retry without tail, before, max_message_chars",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("%q lacks %q", message, want)
		}
	}
	select {
	case <-plain:
		t.Fatal("the plain read finished before its answer")
	default:
	}
	ok, err := json.Marshal(map[string]bool{"ok": true})
	if err != nil {
		t.Fatal(err)
	}
	endpoint.Complete(core.HistoryResult{RequestID: listed[0].RequestID, Value: ok, IsError: false})
	answered := <-plain
	if answered.err != nil || answered.result.IsError {
		t.Fatalf("%+v %v", answered.result, answered.err)
	}
}

// Once the daemon has been silent for the whole grace, mj-memory answers in
// 0 ms with a typed refusal and records the return notice.
func TestDaemonPresenceRefusesAnUnavailableHistoryQueryImmediately(t *testing.T) {
	directory := t.TempDir()
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint := defaultHistoryEndpoint()
	endpoint.setPresence(presence)
	clock.advance(45 * time.Second)

	started := clock.now()
	_, err := endpoint.Query(context.Background(), core.HistoryQuerySearchHistory{
		Query:           "needle",
		Limit:           20,
		ContextMessages: 0,
		MaxChars:        16_000,
	})
	if err == nil {
		t.Fatal("an unavailable daemon refuses the query")
	}
	if elapsed := clock.now().Sub(started); elapsed != 0 {
		t.Fatalf("elapsed %v", elapsed)
	}
	var unavailable *core.HistoryDaemonUnavailable
	if !errors.As(err, &unavailable) {
		t.Fatalf("a daemon outage is a typed history refusal: %v", err)
	}
	if unavailable.Tool != "search_history" {
		t.Fatal(unavailable.Tool)
	}
	if unavailable.DaemonDisconnectedSeconds < 45 {
		t.Fatal(unavailable.DaemonDisconnectedSeconds)
	}
	var value map[string]any
	if err := json.Unmarshal(unavailable.Value(), &value); err != nil {
		t.Fatal(err)
	}
	if value["status"] != "daemon_unavailable" || value["accepted"] != false || value["will_notify_on_return"] != true {
		t.Fatalf("%v", value)
	}
	if requests := endpoint.Requests(); len(requests) != 0 {
		t.Fatalf("%v", requests)
	}
	if len(endpoint.permits) != 0 {
		t.Fatalf("%d permits are held", len(endpoint.permits))
	}
	if _, err := os.Stat(filepath.Join(directory, DaemonReturnNoticeFile)); err != nil {
		t.Fatal(err)
	}
}

// A query inserted before the outage waits through a routine 30-second
// restart and is dropped, without a side effect, once the grace passes.
func TestDaemonPresenceDropsAPendingHistoryQueryAtTheGrace(t *testing.T) {
	directory := t.TempDir()
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint := defaultHistoryEndpoint()
	endpoint.setPresence(presence)
	pending := make(chan error, 1)
	go func() {
		_, err := endpoint.Query(context.Background(), core.HistoryQueryGetSessionBrief{SessionID: "session", MaxChars: 16_000})
		pending <- err
	}()
	for len(endpoint.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	clock.advance(30 * time.Second)
	clock.settle()
	select {
	case err := <-pending:
		t.Fatalf("a routine restart must not drop the query: %v", err)
	default:
	}
	clock.advance(15 * time.Second)
	clock.settle()
	var err error
	select {
	case err = <-pending:
	case <-time.After(ioTimeout):
		t.Fatal("the outage did not end the query")
	}
	var unavailable *core.HistoryDaemonUnavailable
	if !errors.As(err, &unavailable) {
		t.Fatalf("the outage ends the query with a typed refusal: %v", err)
	}
	if unavailable.Tool != "get_session_brief" {
		t.Fatal(unavailable.Tool)
	}
	if unavailable.DaemonDisconnectedSeconds < 45 {
		t.Fatal(unavailable.DaemonDisconnectedSeconds)
	}
	if requests := endpoint.Requests(); len(requests) != 0 {
		t.Fatalf("%v", requests)
	}
	if len(endpoint.permits) != 0 {
		t.Fatalf("%d permits are held", len(endpoint.permits))
	}
	if _, err := os.Stat(filepath.Join(directory, DaemonReturnNoticeFile)); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryV3ProtocolGate(t *testing.T) {
	begin := int64(-1)
	filter := "2026-01-01"
	project := "/project"
	before := uint64(10)
	queries := []struct {
		name  string
		query core.HistoryQuery
		v3    bool
	}{
		{"actions", core.HistoryQueryQueryActions{}, true},
		{"slice", core.HistoryQueryReadSession{SessionID: "s", SliceBegin: &begin}, true},
		{"aggregate", core.HistoryQueryReadSession{SessionID: "s", Aggregate: true}, true},
		{"listing", core.HistoryQuerySearchHistory{}, true},
		{"project", core.HistoryQuerySearchHistory{Query: "x", Project: &project}, true},
		{"since", core.HistoryQuerySearchHistory{Query: "x", Since: &filter}, true},
		{"until", core.HistoryQuerySearchHistory{Query: "x", Until: &filter}, true},
		{"start", core.HistoryQueryReadSession{SessionID: "s", Start: 1, Limit: 10}, false},
		{"tail", core.HistoryQueryReadSession{SessionID: "s", Tail: true}, false},
		{"before", core.HistoryQueryReadSession{SessionID: "s", Before: &before}, false},
		{"search", core.HistoryQuerySearchHistory{Query: "x"}, false},
	}
	for _, tc := range queries {
		for _, version := range []uint32{94, 119, 120, 121, 122, 123, core.RelayHistoryV3Protocol} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, version), func(t *testing.T) {
				e := defaultHistoryEndpoint()
				reply := make(chan core.HistoryResult, 1)
				e.pending["id"] = &historyPending{request: core.HistoryRequest{RequestID: "id", Query: tc.query}, expires: time.Now().Add(time.Minute), reply: reply}
				listed := e.RequestsForProtocol(version)
				if tc.v3 && version < core.RelayHistoryV3Protocol {
					if len(listed) != 0 {
						t.Fatal("v3 query listed")
					}
					result := <-reply
					if !result.IsError || !strings.Contains(string(result.Value), fmt.Sprintf("requires controller relay protocol %d", core.RelayHistoryV3Protocol)) || !strings.Contains(string(result.Value), "newer daemon") {
						t.Fatalf("%s", result.Value)
					}
				} else if len(listed) != 1 {
					t.Fatalf("listed %d", len(listed))
				}
			})
		}
	}
}

func TestHistoryReadNegotiatedDefaultSlice(t *testing.T) {
	for _, tc := range []struct {
		name, arguments        string
		version                uint32
		wantSlice, wantFailure bool
		wantTail               bool
	}{
		{"modern old", `{"session_id":"s"}`, 119, false, false, false},
		{"modern S3-only", `{"session_id":"s","role":"assistant"}`, 120, false, true, false},
		{"modern v3", `{"session_id":"s","role":"assistant"}`, core.RelayHistoryV3Protocol, false, true, false},
		{"modern current", `{"session_id":"s","role":"assistant"}`, core.RelayHistoryV4Protocol, true, false, false},
		{"tail true old", `{"session_id":"s","tail":true}`, 119, false, false, true},
		{"tail true current", `{"session_id":"s","tail":true}`, core.RelayHistoryV3Protocol, true, false, true},
		{"tail false old", `{"session_id":"s","tail":false}`, 119, false, false, false},
		{"tail false current", `{"session_id":"s","tail":false}`, core.RelayHistoryV3Protocol, true, false, false},
		{"legacy current", `{"session_id":"s","start":0}`, core.RelayHistoryV3Protocol, false, false, false},
		{"legacy limit current", `{"session_id":"s","limit":20}`, core.RelayHistoryV3Protocol, false, false, false},
		{"explicit slice old", `{"session_id":"s","slice_begin":0}`, 119, false, true, false},
		{"explicit slice S3-only", `{"session_id":"s","slice_begin":0}`, 120, false, true, false},
		{"explicit slice current", `{"session_id":"s","slice_begin":4}`, core.RelayHistoryV3Protocol, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, err := core.DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":` + tc.arguments + `}`))
			if err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(query)
			if err != nil {
				t.Fatal(err)
			}
			query, err = core.DecodeHistoryQuery(wire)
			if err != nil {
				t.Fatal(err)
			}
			e := defaultHistoryEndpoint()
			reply := make(chan core.HistoryResult, 1)
			e.pending["id"] = &historyPending{request: core.HistoryRequest{RequestID: "id", Query: query}, expires: time.Now().Add(time.Minute), reply: reply}
			listed := e.RequestsForProtocol(tc.version)
			if tc.wantFailure {
				if len(listed) != 0 || !(<-reply).IsError {
					t.Fatal("explicit slice was not refused")
				}
				return
			}
			if len(listed) != 1 {
				t.Fatalf("listed %d", len(listed))
			}
			read := listed[0].Query.(core.HistoryQueryReadSession)
			if (read.SliceBegin != nil || tc.version >= core.RelayHistoryV3Protocol && read.DefaultReadSlice()) != tc.wantSlice {
				t.Fatalf("query %#v", read)
			}
			if read.Tail != tc.wantTail {
				t.Fatalf("tail = %t, want %t: %#v", read.Tail, tc.wantTail, read)
			}
			if tc.name == "modern current" && (read.Role == nil || *read.Role != "assistant" || !read.DefaultReadSlice()) {
				t.Fatalf("query %#v", read)
			}
		})
	}
}

func TestHistoryV4MixedProtocolQueue(t *testing.T) {
	tool, event, dialogue := "tool", "event", "dialogue"
	for _, version := range []uint32{124, 125} {
		e := defaultHistoryEndpoint()
		queries := []core.HistoryQuery{
			core.HistoryQuerySearchHistory{Query: "retry"},
			core.HistoryQueryListSessions{}, core.HistoryQueryListActions{}, core.HistoryQuerySummarizeActions{},
			core.HistoryQueryReadSession{SessionID: "s", Role: &dialogue},
			core.HistoryQueryReadSession{SessionID: "s", Role: &event},
			core.HistoryQuerySearchHistory{Query: "retry", Role: &tool},
			core.HistoryQuerySearchHistory{Query: "retry", Role: &event},
			core.HistoryQuerySearchHistory{Query: "retry", IncludeSelf: true},
		}
		replies := make(chan core.HistoryResult, len(queries))
		for i, query := range queries {
			id := fmt.Sprint(i)
			e.pending[id] = &historyPending{request: core.HistoryRequest{RequestID: id, Query: query}, expires: time.Now().Add(time.Minute), reply: replies}
		}
		listed := e.RequestsForProtocol(version)
		if len(listed) != 1 || listed[0].RequestID != "0" || len(replies) != len(queries)-1 {
			t.Fatalf("protocol %d listed %v and delivered %d errors", version, listed, len(replies))
		}
		for range len(replies) {
			if result := <-replies; !result.IsError || !strings.Contains(string(result.Value), "requires controller relay protocol 126") {
				t.Fatalf("protocol %d reply %s", version, result.Value)
			}
		}
	}
}
