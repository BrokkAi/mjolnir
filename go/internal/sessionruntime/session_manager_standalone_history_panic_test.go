package sessionruntime

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestStandaloneHistoryPanicStopsRetryAndKeepsOtherRequests(t *testing.T) {
	lifetime, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	starts := make(chan string, 8)
	var panics atomic.Int32
	var otherAborted atomic.Bool
	session := &StandaloneSession{
		Client:         &RelayClient{protocolVersion: core.RelayProtocolVersion},
		Materialized:   core.MaterializedSessionEmpty("session-1"),
		historyJobs:    async.NewJoinSet[core.HistoryResult](),
		historyActive:  map[string]async.AbortHandle{},
		historyFailed:  map[string]struct{}{},
		lifetime:       lifetime,
		cancelLifetime: cancel,
		historyExecute: func(taskCtx context.Context, request core.HistoryRequest, _ *string, _ uint32) core.HistoryResult {
			starts <- request.RequestID
			if request.RequestID == "panicking" {
				panics.Add(1)
				panic("history panic")
			}
			<-taskCtx.Done()
			otherAborted.Store(true)
			return core.HistoryResult{}
		},
	}
	request := func(id string) core.HistoryRequest {
		return core.HistoryRequest{
			RequestID: id,
			Query:     core.HistoryQueryGetSessionBrief{SessionID: "session-1"},
		}
	}
	pending := []core.HistoryRequest{request("panicking"), request("other")}
	session.applyHistory(lifetime, pending)
	started := map[string]bool{}
	smEventually(t, 5*time.Second, "both history tasks started", func() bool {
		for {
			select {
			case id := <-starts:
				started[id] = true
			default:
				return len(started) == 2
			}
		}
	})
	smEventually(t, 5*time.Second, "the panicking request settled as failed", func() bool {
		if err := session.flushHistory(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, failed := session.historyFailed["panicking"]
		return failed
	})
	if _, active := session.historyActive["panicking"]; active {
		t.Fatal("the panicked request remained active")
	}
	if _, active := session.historyActive["other"]; !active || otherAborted.Load() {
		t.Fatal("the panic aborted the other history request")
	}

	// The same pending list does not resume the panicked request.
	session.applyHistory(lifetime, pending)
	if len(session.historyActive) != 1 {
		t.Fatalf("active requests = %v, want only other", session.historyActive)
	}
	if panics.Load() != 1 {
		t.Fatalf("panicking task ran %d times, want 1", panics.Load())
	}

	// Once the worker drops the request, a later request with the same ID may
	// run again; a fresh panic is held once more.
	session.applyHistory(lifetime, []core.HistoryRequest{request("other")})
	if _, failed := session.historyFailed["panicking"]; failed {
		t.Fatal("failed marker remained after the request left the queue")
	}
	session.applyHistory(lifetime, pending)
	smEventually(t, 5*time.Second, "the relisted request ran again", func() bool {
		return panics.Load() == 2
	})
	smEventually(t, 5*time.Second, "the relisted request settled as failed", func() bool {
		if err := session.flushHistory(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, failed := session.historyFailed["panicking"]
		return failed
	})
	if _, active := session.historyActive["other"]; !active || otherAborted.Load() {
		t.Fatal("retrying the failed ID disturbed the other history request")
	}

	cancel()
	for !session.historyJobs.IsEmpty() {
		if _, ok := session.historyJobs.JoinNext(context.Background()); !ok {
			break
		}
	}
}
