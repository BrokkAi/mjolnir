package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// writeParkToolRequests makes requests the queue that the stand-in worker of
// root serves.
func writeParkToolRequests(t *testing.T, root string, requests ...core.SubagentToolRequest) {
	t.Helper()
	queued := map[string]core.SubagentToolRequest{}
	for _, request := range requests {
		queued[request.RequestID] = request
	}
	data, err := json.Marshal(map[string]any{"requests": queued, "results": map[string]any{}})
	requireNoError(t, err)
	path := filepath.Join(filepath.Dir(root), core.LatchRelaySession, "subagents.json")
	requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	requireNoError(t, core.AtomicWrite(path, data))
}

func parkDecisionRequest() core.SubagentToolRequest {
	return core.SubagentToolRequest{RequestID: "decision", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionProposeDecision{}}
}

// A question that the agent asks while the daemon stores the session's view
// keeps the session running, for a park that asked the agent and for one that
// stands in for an upgrade.
func TestAToolRequestThatArrivesDuringAParkKeepsTheWorker(t *testing.T) {
	if subagentParkInChild(t) {
		parkDuringToolRequests(t, core.RelayProtocolVersion)
	}
}

// An older worker cannot decide about its park. It is never sent the request it
// does not know, its queue is read once more, and it is still stopped directly.
func TestAnOlderWorkerIsParkedWithoutBeingAskedToAgree(t *testing.T) {
	if subagentParkInChild(t) {
		parkDuringToolRequests(t, core.RelayParkCommitProtocol-1)
	}
}

func parkDuringToolRequests(t *testing.T, protocol uint32) {
	t.Helper()
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(protocol))
	ctx := context.Background()
	root, controller, channels, handle := idleParkFixture(ctx, t, "0")
	requireNoError(t, os.WriteFile(filepath.Join(root, "upgrade-goal-peer"), []byte("record requests"), 0o600))
	asked := func(method string) int {
		data, err := os.ReadFile(filepath.Join(root, "upgrade-requests.log"))
		if err != nil {
			return 0
		}
		return len(slices.DeleteFunc(rustLines(string(data)), func(line string) bool { return line != method }))
	}
	admission := store.SessionAdmission(core.LatchRelaySession)
	for _, mode := range []IdleParkMode{IdleParkAfterInquiry, IdleParkInsteadOfUpgrade} {
		writeParkToolRequests(t, root)
		waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
		executor := newIdleParkTarget(t, nil)
		outcome, refused, err := controller.ParkIdleSession(ctx, &admission, core.LatchRelaySession, IdlePark{
			Mode: mode, Recheck: func() (string, error) { return "", nil },
			Settle: func(context.Context, string, uint64) error {
				writeParkToolRequests(t, root, parkDecisionRequest())
				return nil
			},
		}, executor, &channels.Control)
		if err != nil || outcome != ParkOutcomeBusy || !strings.Contains(refused, "1 tool request(s)") {
			t.Fatalf("mode %v: outcome %v (%s), %v", mode, outcome, refused, err)
		}
		if purposes := executor.recordedPurposes(); slices.Contains(purposes, "stop Mjolnir worker daemon") {
			t.Fatalf("mode %v: the worker was stopped: %v", mode, purposes)
		}
		record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if record.State != core.SessionStateRunning {
			t.Fatalf("mode %v: state %v", mode, record.State)
		}
	}

	writeParkToolRequests(t, root)
	waitUntilTheActorIsSafeToReplace(ctx, t, handle, core.HarnessKindCodex)
	defer startTargetRefresher(t, channels, core.SessionStateParked)()
	before, beforeStop := asked("request_quiesce"), 0
	executor := newIdleParkTarget(t, func() error {
		beforeStop = asked("request_quiesce")
		return nil
	})
	outcome, refused, err := controller.ParkIdleSession(ctx, &admission, core.LatchRelaySession, IdlePark{
		Settle: func(context.Context, string, uint64) error {
			if asked("request_quiesce") != before {
				t.Error("the worker was asked before its view was stored")
			}
			// A worker that nobody reads takes the daemon for gone
			// after 45 s and withdraws its agent's question.
			polled := asked("wait_for_change")
			for deadline := time.Now().Add(20 * time.Second); asked("wait_for_change") == polled; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Error("nobody reads the worker's queue while its view is stored")
					break
				}
			}
			return nil
		},
	}, executor, &channels.Control)
	if err != nil || outcome != ParkOutcomeParked || !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatalf("outcome %v (%s), %v, commands %v", outcome, refused, err, executor.recordedPurposes())
	}
	want := before + 1
	if protocol < core.RelayParkCommitProtocol {
		want = 0
	}
	if beforeStop != want {
		t.Fatalf("the worker was asked %d times before its stop, want %d", beforeStop, want)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// The plain reservation of a sub-agent's park says nothing about its tool
// requests, because a worker upgrade takes the same one.
func TestAChildWithAnUnfinishedToolRequestIsNotParked(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	ctx := context.Background()
	root := t.TempDir()
	registerParkChild(t, root)
	writeParkToolRequests(t, root, parkDecisionRequest())
	channels := spawnLatchSessionManager(ctx, t)
	sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
	waitForLatchSession(ctx, t, channels)
	executor := newRacingStop(t)
	controller := loadedParkController(t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	park := func() ParkOutcome {
		outcome, err := controller.ParkSubagentWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, nil, nil)
		requireNoError(t, err)
		return outcome
	}
	if outcome := park(); outcome != ParkOutcomeBusy || slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
		t.Fatalf("outcome %v, commands %v", outcome, executor.recordedPurposes())
	}
	writeParkToolRequests(t, root)
	defer startTargetRefresher(t, channels, core.SessionStateParked)()
	if outcome := park(); outcome != ParkOutcomeParked {
		t.Fatalf("a child without a tool request: outcome %v", outcome)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}
