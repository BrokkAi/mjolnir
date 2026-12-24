package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// stoppingReadExports stops the daemon in the middle of a read.
type stoppingReadExports struct {
	*parkingTestExports
	stop context.CancelFunc
}

func (e *stoppingReadExports) ListGithubSubscriptions(ctx context.Context, _ string) (any, error) {
	if e.stop != nil {
		e.stop()
	}
	return map[string]any{"subscriptions": []any{}}, ctx.Err()
}

// The worker may withdraw a read while the daemon that claimed it is gone, and
// no later daemon then hears of it. So a daemon that stops during a read must
// leave no delegation row, and must not answer with its own cancellation.
func TestAReadInterruptedByShutdownLeavesNoDelegationRow(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	base := newParkingTestExports(core.SessionStateRunning, nil, true)
	backend, _ := parkedScriptedBackend(base, parent.ID)
	noRow := func(id string) {
		t.Helper()
		if prepared, result, err := store.LoadDelegation(parent.ID, id); err != nil || prepared != nil || result != nil {
			t.Fatalf("%s left a row: %v, %v, %v", id, prepared, result, err)
		}
	}
	read := core.SubagentToolRequest{RequestID: "read", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionListGithubSubscriptions{}}
	ctx, stop := context.WithCancel(t.Context())
	backend.exports = &stoppingReadExports{base, stop}
	if answered, err := backend.executeSubagentToolDurableWithPeer(ctx, parent.ID, read, core.PeerEvidenceFromMailbox(false), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("an interrupted read answered %+v, %v", answered, err)
	}
	noRow("read")

	backend.exports = &stoppingReadExports{parkingTestExports: base}
	answered, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, read, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || answered.persisted || answered.result.IsError {
		t.Fatalf("the next daemon answered %+v, %v", answered, err)
	}
	noRow("read")

	// A legacy wait only answers a fixed text. One whose result an older
	// daemon recorded still settles that row.
	for _, recorded := range []bool{false, true} {
		wait := core.SubagentToolRequest{RequestID: "wait", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionLegacyWaitAgents{}}
		if recorded {
			if _, err := store.PrepareDelegation(parent.ID, store.PreparedDelegation{Request: wait}); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordDelegationResult(parent.ID, core.SubagentToolResult{RequestID: "wait", CompletedAtMs: 1, Message: "old wait answer"}); err != nil {
				t.Fatal(err)
			}
		}
		answered, err := backend.executeSubagentToolDurableWithPeer(t.Context(), parent.ID, wait, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil || answered.persisted != recorded || !strings.Contains(answered.result.Message, "reports_arrive_as_messages") {
			t.Fatalf("recorded %v: %+v, %v", recorded, answered, err)
		}
		if !recorded {
			noRow("wait")
		}
	}
}
