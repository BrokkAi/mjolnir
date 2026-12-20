package core

import (
	"fmt"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

func TestRelayLastReplyTextSelection(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	send := func(text, rating string, ordinal uint64) bool {
		event := RelayObservationSessionUpdate{RatingItem: rating, Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{Content: credentialsTextBlock(text)}}}
		changed, err := s.ApplySessionUpdate(&event, ordinal, 0)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" {
		t.Fatal("reset")
	}
	send("answer", "agent:one", 3)
	send("  ", "agent:other", 4)
	if s.LastReplyItemID != "agent:one" || s.LastReplyItemOrdinal != 3 {
		t.Fatalf("reply: %+v", s)
	}
	// Idle trailing chunks arriving after turn completion must not overwrite the completed turn's reply.
	s.Execution = RelayExecutionStateIdle
	send("trailing", "agent:trailing", 5)
	if s.LastReplyItemID != "agent:one" || s.LastReplyItemOrdinal != 3 {
		t.Fatalf("idle trailing chunk overwrote reply: %+v", s)
	}
	s.Execution = RelayExecutionStateRunning
	send("unnamed", "", 6)
	if s.LastReplyItemKnown || s.LastReplyItemID != "" {
		t.Fatal("unnamed fallback")
	}
}

func TestRelayLastReplyNamedChunks(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	idA := acpschema.MessageId("A")
	idB := acpschema.MessageId("B")
	chunkA := &acpschema.ContentChunk{MessageID: &idA, Content: credentialsTextBlock("one")}
	eventA := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunkA}}
	if _, err := s.ApplySessionUpdate(&eventA, 3, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 3 || !s.LastReplyItemKnown {
		t.Fatal("named reply")
	}
	if _, err := s.ApplySessionUpdate(&eventA, 4, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemOrdinal != 3 {
		t.Fatal("token advanced named ordinal")
	}
	// Interleaved named messages A -> B -> A must select A with its resumed ordinal.
	chunkB := &acpschema.ContentChunk{MessageID: &idB, Content: credentialsTextBlock("two")}
	eventB := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunkB}}
	if _, err := s.ApplySessionUpdate(&eventB, 5, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplySessionUpdate(&eventA, 6, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 6 {
		t.Fatalf("interleaved reply: %+v", s)
	}
	closing := RelayObservationSessionUpdate{RatingItem: "agent:A", Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall}}
	if _, err := s.ApplySessionUpdate(&closing, 7, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 6 {
		t.Fatal("tool replaced reply")
	}
	chunkA.Content = acpschema.ContentBlock{Kind: acpschema.ContentBlockKindImage}
	if _, err := s.ApplySessionUpdate(&eventA, 8, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" {
		t.Fatal("image replaced reply")
	}
	s.applyContextClearedAssessment(9)
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 9 {
		t.Fatalf("clear did not record clear ordinal: %+v", s)
	}
}

func TestRelayLastReplyAutonomousTurnReset(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "agent:old", 4, true
	s.ApplyHarnessTurnStarted(10, 5)
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 0 {
		t.Fatal("autonomous turn did not reset")
	}
	s.LastReplyItemID, s.LastReplyItemOrdinal = "agent:new", 6
	s.ApplyHarnessTurnStarted(11, 7)
	if s.LastReplyItemID != "agent:new" || s.LastReplyItemOrdinal != 6 {
		t.Fatal("running turn lost reply")
	}
}

func TestRelayLastReplyPromptStarts(t *testing.T) {
	commands := []RelayCommand{RelayCommandPrompt{}, RelayCommandHandbackReminder{}, RelayCommandHoldFollowUp{}, RelayCommandMailboxWake{}, RelayCommandContinueAuthorizedWork{}, RelayCommandResumeAfterQuota{}}
	for _, command := range commands {
		t.Run(fmt.Sprintf("%T", command), func(t *testing.T) {
			s := NewRelaySnapshot("s")
			s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "agent:old", 2, true
			s.HandledCommands["cmd"] = HandledRelayCommand{}
			s.Dispatches["cmd"] = RelayDispatchRecord{Command: command, State: RelayDispatchStateQueued}
			s.QueuedPrompts = append(s.QueuedPrompts, QueuedRelayPrompt{CommandID: "cmd"})
			if err := s.ApplyCommandStarted("cmd", 3, 3); err != nil {
				t.Fatal(err)
			}
			if s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 0 || !s.LastReplyItemKnown {
				t.Fatal("prompt did not reset reply")
			}
		})
	}
}
