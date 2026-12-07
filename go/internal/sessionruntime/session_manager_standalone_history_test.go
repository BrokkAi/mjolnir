// Port of worker_history_poll_aborts_only_requests_the_worker_no_longer_lists
// from mj-session-runtime/src/session_manager/tests.rs. The other two
// worker_history tests run sessionwiki's HistoryExecute and the sessionwiki
// index fixtures, which have no Go body yet.

//go:build unix

package sessionruntime

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	relayRoot := t.TempDir()
	requestPath := filepath.Join(relayRoot, "history-request.json")
	target := LeasedRelayTarget(relayRoot)
	session, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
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
