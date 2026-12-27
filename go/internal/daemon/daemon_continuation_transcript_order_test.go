package daemon

import (
	"encoding/json"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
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

// orderChunk is one agent message chunk of a turn that starts at 2 and ends
// at 9.
type orderChunk struct {
	id      string
	text    string
	ordinal uint64
	// late is a chunk that arrives after the turn ended.
	late bool
}

// orderTurn feeds the chunks to a real relay snapshot, which records the
// reply that last drew while the turn ran, and folds them into transcript
// items as the projection does: one item per message ID at the position of
// its first chunk, last written at its latest chunk.
func orderTurn(t *testing.T, chunks []orderChunk) *core.ManagedSessionSnapshot {
	t.Helper()
	const start, completed = 2, 9
	relay := core.NewRelaySnapshot("order-session")
	began := false
	items := []*core.TranscriptItem{}
	byID := map[string]*core.TranscriptItem{}
	for _, c := range chunks {
		if !began && c.ordinal > start {
			// The turn's start forgets the previous turn's reply.
			relay.LastReplyItemID, relay.LastReplyItemOrdinal, relay.LastReplyItemKnown = "", 0, true
			began = true
		}
		relay.Execution = core.RelayExecutionStateRunning
		if c.late {
			relay.Execution = core.RelayExecutionStateIdle
		}
		messageID := acpschema.MessageId(c.id)
		event := core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
			Kind: acpschema.SessionUpdateKindAgentMessageChunk,
			AgentMessageChunk: &acpschema.ContentChunk{MessageID: &messageID, Content: acpschema.ContentBlock{
				Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: c.text},
			}},
		}}
		if _, err := relay.ApplySessionUpdate(&event, c.ordinal, 0); err != nil {
			t.Fatal(err)
		}
		chunk, err := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": c.text}})
		if err != nil {
			t.Fatal(err)
		}
		if item := byID[c.id]; item != nil {
			body := item.Body.(core.TranscriptBodyAgent)
			body.Chunks = append(body.Chunks, chunk)
			item.Body = body
			written := c.ordinal
			item.LatestContentEventOrdinal = &written
			continue
		}
		written := c.ordinal
		item := &core.TranscriptItem{StableID: "agent:" + c.id, Position: c.ordinal, LatestContentEventOrdinal: &written,
			Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}}}
		byID[c.id] = item
		items = append(items, item)
	}
	relay.Execution = core.RelayExecutionStateIdle
	snapshot := orderSnapshot(start, completed, items...)
	snapshot.Operational = core.NewSharedSnapshot(relay.OperationalState())
	return snapshot
}

// The reset is read from the reply that last drew in the ended turn, which
// the worker records, not from the reply that began last or the one written
// last: every chunk moves an item's write ordinal, drawing or not, during the
// turn or after it.
func TestQuotaResetIsReadFromTheReplyThatDrewLast(t *testing.T) {
	const observedMs = 1_800_000_000_000
	cases := []struct {
		name   string
		chunks []orderChunk
		// diagnostic is the provider's message, when it sent one.
		diagnostic string
		// older drops what the worker knows, as a worker before it was
		// recorded does.
		older bool
		// pull moves the first item to the end of the transcript, as an
		// item written after it left the trimmed window is.
		pull bool
	}{
		{name: "an earlier reply resumes to report the limit", chunks: []orderChunk{
			{"a", "Working.", 3, false}, {"b", "Checking the tests.", 4, false},
			{"a", "\nUsage limit reached. Resets in 40s", 6, false},
		}},
		{name: "an earlier reply with a stale reset gets a chunk that draws nothing", chunks: []orderChunk{
			{"a", "Usage limit reached. Resets in 10s", 3, false}, {"b", "Usage limit reached. Resets in 40s", 4, false},
			{"a", "\n", 6, false},
		}},
		{name: "the provider states the reset and an earlier reply gets a chunk that draws nothing", chunks: []orderChunk{
			{"a", "Usage limit reached. Resets in 10s", 3, false}, {"b", "Usage limit reached.", 4, false},
			{"a", "\n", 6, false},
		}, diagnostic: "Resets in 40s"},
		{name: "an earlier reply is written after the turn ends", chunks: []orderChunk{
			{"a", "Usage limit reached. Resets in 10s", 3, false}, {"b", "Usage limit reached. Resets in 40s", 4, false},
			{"a", "\nLater output.", 10, true},
		}},
		{name: "the reply that drew last is written after the turn ends", chunks: []orderChunk{
			{"a", "Working.", 3, false}, {"b", "Usage limit reached.", 4, false},
			{"a", "\nStill checking.", 6, false}, {"a", "\nResets in 10s", 10, true},
		}, diagnostic: "Resets in 40s"},
		{name: "the reply that began last draws nothing", chunks: []orderChunk{
			{"a", "Usage limit reached. Resets in 40s", 3, false}, {"b", "\n\x1b[0m", 5, false},
		}},
		{name: "the reply that drew last is written after the turn ends, before a blank reply", chunks: []orderChunk{
			{"a", "Usage limit reached.", 3, false}, {"b", "   ", 5, false},
			{"a", "\nResets in 10s", 10, true},
		}, diagnostic: "Resets in 40s"},
		{name: "an older worker reads the newest reply to begin in the turn, wherever it sits", chunks: []orderChunk{
			{"a", "Working.", 3, false}, {"b", "Usage limit reached. Resets in 40s", 4, false},
			{"a", "\nResets in 10s", 6, false},
		}, older: true, pull: true},
		{name: "a reply begun before the prompt resumes after leaving the window", chunks: []orderChunk{
			{"p", "Usage limit reached. Resets in 10s", 1, false}, {"b", "Usage limit reached. Resets in 40s", 3, false},
			{"p", "\nStill going.", 6, false},
		}, pull: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := orderTurn(t, tc.chunks)
			if tc.diagnostic != "" {
				snapshot.Materialized.LastTurnOutcome.Diagnostic = &core.TurnDiagnostic{Message: tc.diagnostic}
			}
			if tc.older {
				snapshot.Operational.Mut().LastReplyItemKnown = false
			}
			if tc.pull {
				transcript := snapshot.Materialized.Transcript
				snapshot.Materialized.Transcript = append(transcript[1:], transcript[0])
			}
			if reset := messageReset(snapshot, observedMs); reset == nil || !reset.Relative || reset.At != observedMs/1000+40 {
				t.Fatalf("reset = %+v, want 40 seconds after the refusal", reset)
			}
			// The provider's reset is read first, so the reply read beside it
			// must still be the right one: it states no reset of its own.
			if tc.diagnostic != "" {
				if text, ok := endedTurnReply(snapshot, mustEndedTurn(t, snapshot)); ok && accounts.MessageReset(text, observedMs) != nil {
					t.Fatalf("the reply read beside the provider's reset states its own: %q", text)
				}
			}
		})
	}
}

func mustEndedTurn(t *testing.T, snapshot *core.ManagedSessionSnapshot) endedTurn {
	t.Helper()
	turn, found := continuationEndedTurn(snapshot)
	if !found {
		t.Fatal("no ended turn")
	}
	return turn
}
