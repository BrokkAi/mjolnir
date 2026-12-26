package daemon

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// orderReply is an agent item that began at position and was last written
// at written: the transcript joins every fragment of a message ID into the
// item where it began (#3205).
func orderReply(t *testing.T, position, written uint64, texts ...string) *core.TranscriptItem {
	t.Helper()
	chunks := make([]json.RawMessage, 0, len(texts))
	for _, text := range texts {
		encoded, err := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, encoded)
	}
	return &core.TranscriptItem{
		StableID:                  "agent:" + string(rune('a'+position)),
		Position:                  position,
		LatestContentEventOrdinal: &written,
		Body:                      core.TranscriptBodyAgent{Chunks: chunks},
	}
}

func orderSnapshot(start, completed uint64, items ...*core.TranscriptItem) *core.ManagedSessionSnapshot {
	materialized := core.MaterializedSessionEmpty("order-session")
	materialized.Transcript = items
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "prompt", TurnStartPosition: &start, CompletedOrdinal: completed, CompletedAtMs: 1_000}
	relay := core.NewRelaySnapshot("order-session")
	return &core.ManagedSessionSnapshot{Materialized: materialized, Operational: core.NewSharedSnapshot(relay.OperationalState())}
}

// A reply that began before a later one and resumes after it changes the
// evidence, so the ordinal the continuation service compares must move.
func TestContinuationEvidenceOrdinalFollowsAResumedEarlierReply(t *testing.T) {
	user := &core.TranscriptItem{StableID: "user:prompt", Position: 1, Body: core.TranscriptBodyUser{}}
	before := orderSnapshot(1, 9, user, orderReply(t, 2, 4, "First."), orderReply(t, 3, 5, "Second."))
	after := orderSnapshot(1, 9, user, orderReply(t, 2, 6, "First.", " Resumed."), orderReply(t, 3, 5, "Second."))
	was, ok := evidenceOrdinal(&client.ManagedSessionView{Snapshot: before})
	if !ok {
		t.Fatal("no ordinal before the resume")
	}
	now, ok := evidenceOrdinal(&client.ManagedSessionView{Snapshot: after})
	if !ok {
		t.Fatal("no ordinal after the resume")
	}
	if was == now {
		t.Fatalf("ordinal stayed %d when the earlier reply resumed", now)
	}
}

// The reset is read from a reply that may have drawn last in the ended turn,
// not from the reply that began last. An item's write ordinal is when it was
// last written, drawing or not.
func TestQuotaResetIsReadFromAReplyThatMayHaveDrawnLast(t *testing.T) {
	const observedMs = 1_800_000_000_000
	// The turn ends at 9. Every case reads a reset 40 seconds after the
	// refusal unless it says noReset.
	cases := []struct {
		name    string
		items   []*core.TranscriptItem
		noReset bool
	}{
		{"an earlier reply resumes to report the limit", []*core.TranscriptItem{
			orderReply(t, 2, 6, "Working.", "\nUsage limit reached. Resets in 40s"),
			orderReply(t, 3, 4, "Checking the tests."),
		}, false},
		{"an earlier reply resumes with a chunk that draws nothing", []*core.TranscriptItem{
			orderReply(t, 2, 6, "Checking the tests.", "\n"),
			orderReply(t, 3, 4, "Usage limit reached. Resets in 40s"),
		}, false},
		{"the reply that began last draws nothing", []*core.TranscriptItem{
			orderReply(t, 2, 5, "Working.", "\nUsage limit reached. Resets in 40s"),
			orderReply(t, 3, 4, "Let me retry."),
			orderReply(t, 6, 6, "\n\x1b[0m"),
		}, false},
		{"a reply begun before the prompt resumes in the turn", []*core.TranscriptItem{
			orderReply(t, 1, 7, "Usage limit reached. Resets in 10s", "\nStill going."),
			orderReply(t, 3, 4, "Usage limit reached. Resets in 40s"),
		}, false},
		{"a reply begun before the prompt resumes after leaving the window", []*core.TranscriptItem{
			orderReply(t, 3, 4, "Usage limit reached. Resets in 40s"),
			orderReply(t, 1, 7, "Usage limit reached. Resets in 10s", "\nStill going."),
		}, false},
		{"an earlier reply is written after the turn ends", []*core.TranscriptItem{
			orderReply(t, 2, 10, "Usage limit reached. Resets in 10s", "\nLater output."),
			orderReply(t, 3, 4, "Usage limit reached. Resets in 40s"),
		}, false},
		{"only an earlier reply written after the turn ends states a reset", []*core.TranscriptItem{
			orderReply(t, 2, 10, "Usage limit reached. Resets in 10s", "\nLater output."),
			orderReply(t, 3, 4, "Checking the tests."),
		}, true},
		{"the reply that began last is written after the turn ends", []*core.TranscriptItem{
			orderReply(t, 2, 5, "Checking the tests."),
			orderReply(t, 3, 10, "Usage limit reached. Resets in 40s", "\n"),
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := orderSnapshot(2, 9, tc.items...)
			var reset *accounts.StatedReset
			for _, text := range messages(snapshot) {
				if reset = accounts.MessageReset(text, observedMs); reset != nil {
					break
				}
			}
			if tc.noReset {
				if reset != nil {
					t.Fatalf("reset = %+v, want none", reset)
				}
				return
			}
			if reset == nil || !reset.Relative || reset.At != observedMs/1000+40 {
				t.Fatalf("reset = %+v, want 40 seconds after the refusal", reset)
			}
		})
	}
}
