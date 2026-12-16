// Port of the worker_history tests of
// mj-session-runtime/src/session_manager/tests.rs:
// worker_history_poll_aborts_only_requests_the_worker_no_longer_lists,
// worker_history_poll_executes_real_index_queries_without_delegation and
// worker_search_history_excludes_the_controller_bound_caller_session. The last
// two run sessionwiki's HistoryExecute on a real index from the tags test
// fixtures (sessionwiki.TagsTesting*).

//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWorkerHistoryPollAbortsOnlyRequestsTheWorkerNoLongerLists(t *testing.T) {
	const child = "MJ_TEST_HISTORY_ABORT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestWorkerHistoryPollAbortsOnlyRequestsTheWorkerNoLongerLists")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	relayRoot := smRelayRoot(t)
	requestPath := filepath.Join(relayRoot, "history-request.json")
	target := LeasedRelayTarget(relayRoot)
	session, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	session.SetHistoryExecutor(sessionwiki.HistoryExecute)
	// Written after connecting so the connection's own first poll cannot run it.
	encoded, err := core.SerdeJSON(core.HistoryRequest{
		RequestID: "keep",
		Query:     core.HistoryQueryGetSessionBrief{SessionID: "history-session", MaxChars: 16_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(requestPath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	flags := map[string]*atomic.Bool{}
	for _, id := range []string{"keep", "gone"} {
		dropped := &atomic.Bool{}
		// The task never finishes by itself; aborting it ends its context,
		// as dropping the future ends Rust's.
		task := session.historyJobs.Spawn(session.lifetime, func(taskCtx context.Context) core.HistoryResult {
			defer dropped.Store(true)
			<-taskCtx.Done()
			return core.HistoryResult{}
		})
		session.historyActive[id] = task
		flags[id] = dropped
	}
	dropped := func(id string) bool { return flags[id].Load() }
	// Only "keep" is still listed, so only "gone" stops.
	for range 3 {
		if _, err := session.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		runtime.Gosched()
	}
	smEventually(t, 5*time.Second, `the unlisted request "gone" was not stopped`, func() bool { return dropped("gone") })
	if dropped("keep") {
		t.Fatal(`the listed request "keep" was stopped`)
	}
	active := make([]string, 0, len(session.historyActive))
	for id := range session.historyActive {
		active = append(active, id)
	}
	if !slices.Equal(active, []string{"keep"}) {
		t.Fatalf("active history requests %v, want [keep]", active)
	}
	if err := os.Remove(requestPath); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	smEventually(t, 5*time.Second, `the request "keep" was not stopped once unlisted`, func() bool { return dropped("keep") })
	if len(session.historyActive) != 0 {
		t.Fatalf("active history requests %v, want none", session.historyActive)
	}
	if err := session.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

// smSkipUntilSessionwikiIndexExists skips the test, in the process that would
// start its isolated child, while brokksessionwiki (another unit of the port)
// cannot open an index yet; a skip in the child alone would read as a pass.
func smSkipUntilSessionwikiIndexExists(t *testing.T) {
	t.Helper()
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	func() {
		defer sessionwiki.SkipWhileBrokkSessionwikiUnported(t)
		connection, err := brokksessionwiki.Open()
		if err != nil {
			t.Fatalf("open a probe index: %v", err)
		}
		connection.Close()
	}()
}

// smAwaitHistoryResult runs the worker's sync until the relay stand-in has
// written the history result for the request file already in relayRoot.
func smAwaitHistoryResult(t *testing.T, session *StandaloneSession, relayRoot string) core.HistoryResult {
	t.Helper()
	ctx := context.Background()
	resultPath := filepath.Join(relayRoot, "history-result.json")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(resultPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the history result")
		}
		if _, err := session.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		runtime.Gosched()
	}
	encoded, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var result core.HistoryResult
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestWorkerHistoryPollExecutesRealIndexQueriesWithoutDelegation(t *testing.T) {
	const child = "MJ_TEST_HISTORY_POLL_CHILD"
	if !smIsChild(child) {
		smSkipUntilSessionwikiIndexExists(t)
		smRunInIsolatedChild(t, child, "TestWorkerHistoryPollExecutesRealIndexQueriesWithoutDelegation")
		return
	}
	defer sessionwiki.SkipWhileBrokkSessionwikiUnported(t)
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	sessionwiki.TagsTestingLock(t)
	connection := sessionwiki.TagsTestingIsolatedIndex(t)
	sessionwiki.TagsTestingIndexRow(t, connection, "history-session", "mjolnir")
	text := strings.Repeat("é🙂", 30_000)
	if _, err := connection.Exec("INSERT INTO messages(session_id, role, text) VALUES ('history-session', 'user', ?1)", text); err != nil {
		t.Fatal(err)
	}
	relayRoot := smRelayRoot(t)
	encoded, err := core.SerdeJSON(core.HistoryRequest{
		RequestID: "read-history",
		Query: core.HistoryQueryReadSession{
			SessionID: "history-session",
			Start:     0,
			Offset:    0,
			Role:      nil,
			Limit:     20,
			MaxChars:  64000,
			Tail:      false,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relayRoot, "history-request.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(relayRoot)
	session, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	session.SetHistoryExecutor(sessionwiki.HistoryExecute)
	result := smAwaitHistoryResult(t, session, relayRoot)
	if result.IsError {
		t.Fatalf("the history query failed: %s", result.Value)
	}
	var value struct {
		Data struct {
			Messages []struct {
				Text string `json:"text"`
			} `json:"messages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Value, &value); err != nil {
		t.Fatal(err)
	}
	if len(value.Data.Messages) == 0 || value.Data.Messages[0].Text != text {
		t.Fatalf("the first message is not the stored text: %.100s", result.Value)
	}
	if got := session.SubagentRequests.Get(); len(*got) != 0 {
		t.Fatalf("the history poll delegated: %v", *got)
	}
	if err := session.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerSearchHistoryExcludesTheControllerBoundCallerSession(t *testing.T) {
	const child = "MJ_TEST_SEARCH_HISTORY_CALLER_CHILD"
	if !smIsChild(child) {
		smSkipUntilSessionwikiIndexExists(t)
		smRunInIsolatedChild(t, child, "TestWorkerSearchHistoryExcludesTheControllerBoundCallerSession")
		return
	}
	defer sessionwiki.SkipWhileBrokkSessionwikiUnported(t)
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	sessionwiki.TagsTestingLock(t)
	connection := sessionwiki.TagsTestingIsolatedIndex(t)
	for _, session := range []string{core.LeasedRelaySession, "other-session"} {
		sessionwiki.TagsTestingIndexRow(t, connection, session, "mjolnir")
		if _, err := connection.Exec("INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', 'quokka habitat')", session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := connection.Exec("INSERT INTO msgs(msgs) VALUES ('rebuild')"); err != nil {
		t.Fatal(err)
	}
	relayRoot := smRelayRoot(t)
	encoded, err := core.SerdeJSON(core.HistoryRequest{
		RequestID: "search-history",
		Query: core.HistoryQuerySearchHistory{
			Query:           "quokka",
			SessionIDs:      nil,
			SessionID:       nil,
			Role:            nil,
			Order:           nil,
			Limit:           20,
			ContextMessages: 0,
			MaxChars:        16_000,
			Cursor:          nil,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relayRoot, "history-request.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(relayRoot)
	session, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	session.SetHistoryExecutor(sessionwiki.HistoryExecute)
	result := smAwaitHistoryResult(t, session, relayRoot)
	if result.IsError {
		t.Fatalf("the history query failed: %s", result.Value)
	}
	var value struct {
		Data struct {
			Sessions []struct {
				SessionID string `json:"session_id"`
			} `json:"sessions"`
			SelfHitsOmitted int `json:"self_hits_omitted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Value, &value); err != nil {
		t.Fatal(err)
	}
	if len(value.Data.Sessions) != 1 {
		t.Fatalf("%d sessions, want 1: %s", len(value.Data.Sessions), result.Value)
	}
	if value.Data.Sessions[0].SessionID != "other-session" {
		t.Errorf("session %q, want other-session", value.Data.Sessions[0].SessionID)
	}
	if value.Data.SelfHitsOmitted != 1 {
		t.Errorf("self_hits_omitted = %d, want 1", value.Data.SelfHitsOmitted)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(result.Value, &members); err != nil {
		t.Fatal(err)
	}
	if _, has := members["source"]; has {
		t.Errorf("a search_history answer has a source: %s", members["source"])
	}
	if err := session.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}
