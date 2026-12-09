package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func childSnapshotTestBackend() *ApiBackend {
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "no-actor"}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateParked, nil, false))
	return &backend
}
func TestChildSnapshotsReadsTurnAndReportFromOneStoreSnapshot(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 3
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 3)
	old := finishedTurnOutcome("old-turn")
	conversation.LastTurnOutcome = &old
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	committed, err := store.WriterCommittedState()
	if err != nil || committed == nil {
		t.Fatalf("committed = %#v, %v", committed, err)
	}
	turn := committed.Turns.GetShared("child-1")
	if turn == nil || turn.State.LastTurnOutcome == nil || turn.State.LastTurnOutcome.CommandID != "old-turn" {
		t.Fatalf("committed turn = %#v", turn)
	}
	newer := finishedTurnOutcome("new-turn")
	four := uint64(4)
	newer.AcceptedOrdinal = &four
	newer.TurnStartPosition = &four
	newer.CompletedOrdinal = 5
	wake := finishedTurnOutcome("mailbox-wake-12345678")
	six := uint64(6)
	wake.AcceptedOrdinal = &six
	wake.TurnStartPosition = &six
	wake.CompletedOrdinal = 7
	wake.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
	newerJSON, err := json.Marshal(map[string]any{"raw_outcome": newer})
	if err != nil {
		t.Fatal(err)
	}
	wakeJSON, err := json.Marshal(map[string]any{"raw_outcome": wake})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE materialized_sessions SET last_turn_outcome_json=?1 WHERE session_id='child-1'`, string(newerJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO session_turn_usage VALUES ('child-1',?1,?2,?3,?4)`, wake.CommandID, wake.CompletedOrdinal, wake.TurnStartPosition, string(wakeJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms) VALUES ('child-1','new-mail',1,'wake','mailbox-wake-12345678',1)`); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	observed, _, err := childSnapshotTestBackend().childSnapshots(t.Context(), []string{"child-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(observed) != 1 {
		t.Fatalf("observed = %#v", observed)
	}
	summary, progress := observed[0].V1, observed[0].V2
	if progress.Answer == nil || progress.Answer.CommandID != "new-turn" || progress.FinishedSpan == nil || progress.FinishedSpan.V0 != 4 || progress.FinishedSpan.V1 != 5 {
		t.Fatalf("progress = %#v", progress)
	}
	selected, ok := progress.reportView.(childReportSelectionSelected)
	if !ok || selected.value == nil || selected.value.CommandID != "new-turn" || !reflect.DeepEqual(progress.unansweredEventKeys, []string{"new-mail"}) {
		t.Fatalf("report = %#v", progress)
	}
	if summary == nil {
		t.Fatal("no summary")
	}
	if _, ok := summary.Execution.(core.MaterializedExecutionStateIdle); !ok {
		t.Fatalf("execution = %#v", summary.Execution)
	}
}
func TestAFailedTurnReadsItsReasonFromTheProjectedReportView(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: "refusal"}
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"the provider refused this request"}}`)}})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,item_kind,body_json) VALUES ('child-1','answer',5,5,5,5,'agent',?1)`, string(body)); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	observed, _, err := childSnapshotTestBackend().childSnapshots(t.Context(), []string{"child-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(observed) != 1 {
		t.Fatalf("observed = %#v", observed)
	}
	progress := observed[0].V2
	if progress.failureMessage != nil {
		t.Fatalf("duplicated failure = %q", *progress.failureMessage)
	}
	selected, ok := progress.reportView.(childReportSelectionSelected)
	if !ok || selected.value == nil || selected.value.FinalMessage == nil || *selected.value.FinalMessage != "the provider refused this request" {
		t.Fatalf("report = %#v", progress.reportView)
	}
	state, ok := progress.state.(childStateFailed)
	if !ok || state.state != "failed" || state.reason != "the provider refused this request" || state.providerFailure {
		t.Fatalf("state = %#v", progress.state)
	}
}
