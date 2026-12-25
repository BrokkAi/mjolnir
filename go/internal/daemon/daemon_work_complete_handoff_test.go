package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

type pre128HandoffDaemon struct {
	channels *sessionruntime.SessionManagerChannels
	state    *RuntimeState
	handle   *sessionruntime.ManagedSessionHandle
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	errs     chan error
	stopped  bool
}

func startPre128HandoffDaemon(t *testing.T, relayRoot string, running bool) *pre128HandoffDaemon {
	t.Helper()
	channels, state := serveLiveSession(t, relayRoot, running)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{core.LatchRelaySession: {}})
		return struct{}{}
	})
	activity, err := store.LoadActivityState()
	liveMust(t, err)
	liveMust(t, state.initActivity("", activity))
	handle, err := channels.Control.WaitForSession(t.Context(), core.LatchRelaySession, 10*time.Second)
	liveMust(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	d := &pre128HandoffDaemon{
		channels: channels,
		state:    state,
		handle:   handle,
		cancel:   cancel,
		errs:     make(chan error, 3),
	}
	d.wg.Add(3)
	go func() {
		defer d.wg.Done()
		for {
			update, ok := channels.Updates.Recv(ctx)
			if !ok {
				return
			}
			if err := state.publishSession(ctx, update.SessionID, update.View); err != nil && !errors.Is(err, context.Canceled) {
				d.errs <- err
				return
			}
		}
	}()
	go func() {
		defer d.wg.Done()
		if err := runWorkCompleteTracker(ctx, state, ctx); err != nil && !errors.Is(err, context.Canceled) {
			d.errs <- err
		}
	}()
	go func() {
		defer d.wg.Done()
		if err := runActivityFeedTracker(ctx, state, ctx); err != nil && !errors.Is(err, context.Canceled) {
			d.errs <- err
		}
	}()
	t.Cleanup(func() {
		if !d.stopped {
			d.stop(t)
		}
	})
	return d
}

func (d *pre128HandoffDaemon) stop(t *testing.T) {
	t.Helper()
	if d.stopped {
		return
	}
	d.stopped = true
	d.cancel()
	d.wg.Wait()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.channels.Shutdown.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shut down daemon session manager: %v", err)
	}
	close(d.errs)
	for err := range d.errs {
		if err != nil {
			t.Fatalf("daemon background loop failed: %v", err)
		}
	}
}

func waitPre128Condition(t *testing.T, timeout time.Duration, desc string, check func() bool, diag func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if diag != nil {
		t.Fatalf("timed out waiting for %s: %s", desc, diag())
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func assertPre128ConnectedInFlight(t *testing.T, handle *sessionruntime.ManagedSessionHandle) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	view := handle.CurrentView()
	for !view.Connected || view.Snapshot == nil || view.Snapshot.Operational.Get().RelayProtocolVersion == nil {
		var err error
		view, err = handle.Changed(ctx)
		liveMust(t, err)
	}
	protocol := view.Snapshot.Operational.Get()
	if *protocol.RelayProtocolVersion != core.RelayLastReplyIDProtocol-1 || protocol.SupportsLastReplyItem() || protocol.LastReplyItemKnown {
		t.Fatalf("unexpected relay protocol: %+v", protocol)
	}
	if protocol.ActivePrompt == nil {
		t.Fatalf("expected active in-flight prompt on pre-128 worker: %+v", protocol)
	}
}

func hasPriorityItem(items []core.PriorityItem, match func(core.PriorityItem) bool) bool {
	for _, item := range items {
		if match(item) {
			return true
		}
	}
	return false
}

func TestWorkCompletePre128LiveWorkerHandoff(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "work_complete_pre128_handoff") {
		return
	}
	installIsolatedWriter(t)
	dir := liveTestDirectory(t)
	id := core.LatchRelaySession
	relayRoot := filepath.Join(dir, "relay", id)
	liveMust(t, os.MkdirAll(relayRoot, 0o777))
	seedLiveSession(t, dir, relayRoot)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		config.Bundles["project"] = store.LocalBundle(dir)
		return struct{}{}, nil
	})
	liveMust(t, err)
	record := store.CheckpointTestSession(id)
	record.TargetTemplateID = "local"
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: relayRoot}
	record.ProjectDirectory = &dir
	liveMust(t, store.SaveSession(&record))

	// Phase 1: Daemon #1 attaches to the pre-128 worker with a turn in flight
	// and arms session_work_complete through the real tracker while the turn
	// remains open.
	daemon1 := startPre128HandoffDaemon(t, relayRoot, true)
	assertPre128ConnectedInFlight(t, daemon1.handle)
	waitPre128Condition(t, 10*time.Second, "daemon #1 to arm work complete for in-flight turn", func() bool {
		rows, err := store.LoadWorkCompleteStates()
		liveMust(t, err)
		row, ok := rows[id]
		return ok && row.State == store.WorkCompleteStateArmed && row.CompletedOrdinal == 0 && row.ReplyID == ""
	}, nil)
	pub1, err := daemon1.state.runtimePublication()
	liveMust(t, err)
	for _, items := range [][]core.PriorityItem{pub1.PriorityNotifications.Items, pub1.PriorityActivity.Items} {
		if hasPriorityItem(items, func(item core.PriorityItem) bool { return item.SessionID == id }) {
			t.Fatalf("in-flight turn should not publish Priority item yet: %+v", items)
		}
	}

	// Phase 2: Replace the daemon completely while the pre-128 turn stays in
	// flight and armed in SQLite.
	daemon1.stop(t)
	snap, err := worker.ReadRelaySnapshot(relayRoot)
	liveMust(t, err)
	if snap.ActivePrompt == nil {
		t.Fatalf("relay dropped active prompt across daemon #1 shutdown: %+v", snap)
	}

	daemon2 := startPre128HandoffDaemon(t, relayRoot, false)
	assertPre128ConnectedInFlight(t, daemon2.handle)
	waitPre128Condition(t, 10*time.Second, "daemon #2 to observe in-flight pre-128 turn as busy", func() bool {
		pub, err := daemon2.state.runtimePublication()
		liveMust(t, err)
		dash := pub.DashboardIdle.GetShared(id)
		return dash != nil && dash.SubtreeState == core.DashboardIdleBusy && dash.SubtreeAgentBusy
	}, nil)

	// Phase 3: Release the armed pre-128 turn after daemon #2 has reattached.
	// Daemon #2's own trackers and feed must resolve the reply ID via the
	// pre-128 materialized fallback and publish it in both Priority projections.
	liveMust(t, os.WriteFile(filepath.Join(relayRoot, "complete-active-prompt-reply"), []byte("1"), 0o666))
	syncCtx, cancelSync := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelSync()
	liveMust(t, daemon2.handle.SyncNow(syncCtx))

	wantReplyID := core.PriorityReplyItemID(id, "agent:pre128-reply")
	var firstRow store.WorkCompleteRow
	waitPre128Condition(t, 10*time.Second, "daemon #2 to publish pre-128 reply through Priority projections", func() bool {
		rows, err := store.LoadWorkCompleteStates()
		liveMust(t, err)
		row := rows[id]
		if row.State != store.WorkCompleteStateOpen || row.ReplyID != "agent:pre128-reply" || row.CompletedOrdinal == 0 || row.EpisodeID == "" {
			return false
		}
		pub, err := daemon2.state.runtimePublication()
		liveMust(t, err)
		match := func(item core.PriorityItem) bool {
			return item.ID == wantReplyID && item.Message != nil && item.Message.MessageID == "agent:pre128-reply" && item.Message.ThroughOrdinal == 0
		}
		if !hasPriorityItem(pub.PriorityNotifications.Items, match) || !hasPriorityItem(pub.PriorityActivity.Items, match) {
			return false
		}
		firstRow = row
		return true
	}, func() string {
		rows, _ := store.LoadWorkCompleteStates()
		pub, _ := daemon2.state.runtimePublication()
		mat, _ := store.LoadMaterializedSession(id)
		_, markerErr := os.Stat(filepath.Join(relayRoot, "complete-active-prompt-reply"))
		return fmt.Sprintf("markerExists=%v row=%+v dash=%+v attn=%+v mat=%+v notif=%+v act=%+v",
			markerErr == nil, rows[id], pub.DashboardIdle.GetShared(id), pub.Metadata.SessionAttention.GetShared(id),
			mat, pub.PriorityNotifications.Items, pub.PriorityActivity.Items)
	})
	after := daemon2.handle.CurrentView()
	if !after.Connected || after.Snapshot == nil {
		t.Fatalf("daemon #2 lost pre-128 worker view: %+v", after)
	}
	afterOp := after.Snapshot.Operational.Get()
	if afterOp.RelayProtocolVersion == nil || *afterOp.RelayProtocolVersion != core.RelayLastReplyIDProtocol-1 ||
		afterOp.SupportsLastReplyItem() || afterOp.LastReplyItemKnown || afterOp.ActivePrompt != nil {
		t.Fatalf("unexpected post-completion pre-128 operational state: %+v", afterOp)
	}

	// Phase 4 (negative control): A child-only second busy->idle cycle through
	// daemon #2's real trackers pins an empty ReplyID (turn: identity) rather
	// than borrowing the prior parent reply.
	child := store.CheckpointTestSession(workingChild)
	child.TargetTemplateID = "local"
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "relay", workingChild)}
	relation := runtimeTestSubagent(workingChild, id)
	liveMust(t, store.SaveSubagentSession(&child, &relation))
	liveMust(t, daemon2.state.ReloadController(t.Context()))
	withOwner(daemon2.state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{core.LatchRelaySession: {}, workingChild: {}})
		return struct{}{}
	})
	childSnap := core.NewRelaySnapshot(workingChild)
	childOp := childSnap.OperationalState()
	childOp.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "child-turn", CreatedAtMs: core.EpochMillis(), StartedAtMs: core.EpochMillis()}
	childView := client.ManagedSessionView{
		Connected: true,
		Snapshot: &core.ManagedSessionSnapshot{
			Operational: core.NewSharedSnapshot(childOp),
		},
	}
	liveMust(t, daemon2.state.publishSession(t.Context(), workingChild, childView))
	waitPre128Condition(t, 10*time.Second, "daemon #2 to re-arm work complete for working child", func() bool {
		rows, err := store.LoadWorkCompleteStates()
		liveMust(t, err)
		row := rows[id]
		return row.State == store.WorkCompleteStateArmed && row.CompletedOrdinal == firstRow.CompletedOrdinal
	}, nil)

	child.State = core.SessionStateParked
	liveMust(t, store.SaveSession(&child))
	liveMust(t, daemon2.state.ReloadController(t.Context()))
	waitPre128Condition(t, 10*time.Second, "daemon #2 to publish child-only turn item without borrowing prior reply", func() bool {
		rows, err := store.LoadWorkCompleteStates()
		liveMust(t, err)
		row := rows[id]
		if row.State != store.WorkCompleteStateOpen || row.EpisodeID == "" || row.EpisodeID == firstRow.EpisodeID {
			return false
		}
		if row.ReplyID != "" {
			t.Fatalf("child-only cycle borrowed reply: %+v", row)
		}
		wantTurnID := core.PriorityTurnItemID(id, row.EpisodeID)
		pub, err := daemon2.state.runtimePublication()
		liveMust(t, err)
		match := func(item core.PriorityItem) bool { return item.ID == wantTurnID }
		return hasPriorityItem(pub.PriorityNotifications.Items, match) && hasPriorityItem(pub.PriorityActivity.Items, match)
	}, nil)
}
