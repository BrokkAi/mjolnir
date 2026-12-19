package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestWorkCompletePre128LiveWorkerHandoff(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "work_complete_pre128_handoff") {
		return
	}
	installIsolatedWriter(t)
	dir := liveTestDirectory(t)
	relayRoot := filepath.Join(dir, "relay")
	liveMust(t, os.MkdirAll(relayRoot, 0777))
	seedLiveSession(t, dir, relayRoot)
	id := core.LatchRelaySession
	record := store.CheckpointTestSession(id)
	liveMust(t, store.SaveSession(&record))

	// Journal a real completed parent turn with a named text reply in the
	// stand-in relay (pre-128 worker: no rating/LastReplyItemKnown).
	seed, err := worker.DurableRelayOpen(relayRoot, id, "1.0.0")
	liveMust(t, err)
	resp := seed.Handle(core.RelayRequestEnvelope{
		RequestID:       "seed-turn-1",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "seed-pre128-turn-1",
			Command: core.RelayCommandPrompt{
				Prompt: []acpschema.ContentBlock{{
					Kind: acpschema.ContentBlockKindText,
					Text: &acpschema.TextContent{Text: "please check"},
				}},
			},
		},
	})
	if _, ok := resp.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("seed prompt rejected: %#v", resp.Body)
	}
	claimed, err := seed.ClaimPendingCommands(true)
	liveMust(t, err)
	if len(claimed) != 1 || claimed[0].CommandID != "seed-pre128-turn-1" {
		t.Fatalf("claimed = %#v", claimed)
	}
	var chunk acpschema.SessionUpdate
	liveMust(t, json.Unmarshal([]byte(`{"sessionUpdate":"agent_message_chunk","messageId":"pre128-reply","content":{"type":"text","text":"finished"}}`), &chunk))
	_, err = seed.RecordSessionUpdate(chunk)
	liveMust(t, err)
	_, err = seed.RecordCommandCompleted("seed-pre128-turn-1", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	liveMust(t, err)
	seed.Shutdown()

	channels, _ := serveLiveSession(t, relayRoot, false)
	handle, err := channels.Control.WaitForSession(t.Context(), id, 10*time.Second)
	liveMust(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	view := handle.CurrentView()
	for !view.Connected || view.Snapshot == nil || view.Snapshot.Operational.Get().RelayProtocolVersion == nil {
		view, err = handle.Changed(ctx)
		liveMust(t, err)
	}
	protocol := view.Snapshot.Operational.Get()
	if *protocol.RelayProtocolVersion != core.RelayLastReplyIDProtocol-1 || protocol.SupportsLastReplyItem() || protocol.LastReplyItemKnown {
		t.Fatalf("unexpected relay protocol: %+v", protocol)
	}
	generation := view.ConnectionGeneration

	// Wait for the real session manager to materialize the pre-128 turn into SQLite.
	var materialized *core.MaterializedSession
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		materialized, err = store.LoadMaterializedSession(id)
		liveMust(t, err)
		if materialized != nil && materialized.LastTurnOutcome != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if materialized == nil || materialized.LastTurnOutcome == nil {
		t.Fatalf("materialized transcript did not catch up from pre-128 relay: %+v", materialized)
	}

	// Replace only daemon state; the pre-128 worker and session manager stay live.
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
	activity, err := store.LoadActivityState()
	liveMust(t, err)
	state.activity.publish(activity)
	after := handle.CurrentView()
	if !after.Connected || after.ConnectionGeneration != generation || after.Snapshot == nil || after.Snapshot.Operational.Get().SupportsLastReplyItem() {
		t.Fatalf("worker changed across handoff: %+v", after)
	}
	// Arm Work Complete while the pre-128 turn is still running (pre-completion
	// baseline 0), before daemon handoff and turn completion.
	_, err = store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{
		Row: store.WorkCompleteRow{
			SessionID: id,
			State:     store.WorkCompleteStateArmed,
			ArmedAtMs: core.EpochMillis(),
		},
	}})
	liveMust(t, err)

	var p wiretypes.RuntimeProjection
	p.Records.Insert(id, record)
	p.Sessions.Insert(id, operationalView(id, *after.Snapshot.Operational.Get()))
	p.Transcripts.Insert(id, wiretypes.SessionTail{Header: *materialized})
	p.Verdicts.Insert(id, wiretypes.SessionVerdict{SubtreeIdle: true})
	p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	apply := func() {
		t.Helper()
		var replies map[string]string
		if candidates := workCompleteFallbackCandidates(&p); len(candidates) > 0 {
			var e error
			replies, e = store.LastMaterializedTextAgentReplyIDs(candidates)
			liveMust(t, e)
		}
		_, e := store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
			changes, _ := workCompleteTransitions(&p, rows, core.EpochMillis(), facts, replies)
			return changes, nil
		})
		liveMust(t, e)
	}
	apply()
	rows, err := store.LoadWorkCompleteStates()
	liveMust(t, err)
	row := rows[id]
	if row.ReplyID != "agent:pre128-reply" {
		t.Fatalf("fallback reply: %+v", row)
	}
	notices, err := store.LoadOpenWorkCompleteNotices()
	liveMust(t, err)
	p.ActivityWork = notices
	stampWorkComplete(&p, notices)
	pub, err := state.updateActivity(&p, nil, 0)
	liveMust(t, err)
	h := runtimeHistory{incarnation: "test"}
	h.projectPriority(&p, pub)
	for _, items := range [][]core.PriorityItem{p.PriorityNotifications.Items, p.PriorityActivity.Items} {
		found := false
		for _, item := range items {
			if item.ID == core.PriorityReplyItemID(id, "agent:pre128-reply") && item.Message != nil && item.Message.MessageID == "agent:pre128-reply" && item.Message.ThroughOrdinal == 0 {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing reply item: %+v", items)
		}
	}
	// Negative control: a child-only second busy->idle cycle pins an empty
	// ReplyID (turn: identity) rather than borrowing the prior parent reply.
	p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	apply()
	p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	apply()
	rows, err = store.LoadWorkCompleteStates()
	liveMust(t, err)
	if row = rows[id]; row.ReplyID != "" || row.EpisodeID == "" {
		t.Fatalf("child-only cycle borrowed reply: %+v", row)
	}
	notices, err = store.LoadOpenWorkCompleteNotices()
	liveMust(t, err)
	p.ActivityWork = notices
	stampWorkComplete(&p, notices)
	pub, err = state.updateActivity(&p, nil, 0)
	liveMust(t, err)
	h.projectPriority(&p, pub)
	want := core.PriorityTurnItemID(id, row.EpisodeID)
	for _, items := range [][]core.PriorityItem{p.PriorityNotifications.Items, p.PriorityActivity.Items} {
		found := false
		for _, item := range items {
			if item.ID == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing child-only turn %s in %+v", want, items)
		}
	}
}
