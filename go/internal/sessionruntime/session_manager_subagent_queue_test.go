// Port of the `#[cfg(test)]` module of
// mj-session-runtime/src/session_manager/subagent_queue.rs.

package sessionruntime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1580: a queue read waited for the next change wait before it was published
func TestPublishesAQueueReadBeforeTheNextChangeWait(t *testing.T) {
	root := smRelayRoot(t)
	request := smSubagentListRequest("pending")
	encoded, err := core.SerdeJSON(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subagent-request.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "block-change-wait"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	observer := SpawnSubagentQueueObserver(context.Background(), &target)
	t.Cleanup(func() {
		stopped, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		observer.Stop(stopped)
	})

	log := filepath.Join(root, core.RelayRequestLog)
	smEventually(t, core.RelayChangeWaitBound/2, "the relay reached its change wait", func() bool {
		text, _ := os.ReadFile(log)
		return slices.Contains(strings.Split(string(text), "\n"), "wait_for_change")
	})
	// The subprocess has the wait and cannot answer it. The preceding queue
	// exchange must already have woken the actor.
	woken, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	observer.RelayChanged(woken)
	resolved := woken.Err() == nil
	cancel()
	if !resolved {
		t.Fatal("the queue read did not wake the actor before the change wait")
	}
	snapshot := observer.Observe(true)
	requests := *snapshot.Requests.Get()
	if len(requests) != 1 || !core.ValueEqual(requests[0], request) {
		t.Fatalf("requests = %+v, want [%+v]", requests, request)
	}
	if snapshot.Error != nil {
		t.Fatalf("error = %v", *snapshot.Error)
	}

	if err := os.WriteFile(filepath.Join(root, "worker-unreachable"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waiting, stop := context.WithTimeout(context.Background(), core.RelayChangeWaitBound/2)
	defer stop()
	view, err := observer.view.WaitFor(waiting, func(current subagentQueueObservation) bool { return current.Error != nil })
	if err != nil {
		t.Fatalf("the change wait failure was reported: %v", err)
	}
	after := *view.Requests.Get()
	if len(after) != 1 || !core.ValueEqual(after[0], request) {
		t.Fatalf("requests after the failure = %+v, want [%+v]", after, request)
	}
}
