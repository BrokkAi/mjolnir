package core

import (
	"fmt"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

func TestRelayLastReplyTextSelection(t *testing.T) {
	s := NewRelaySnapshot("s")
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
	send("unnamed", "", 5)
	if s.LastReplyItemKnown || s.LastReplyItemID != "" {
		t.Fatal("unnamed fallback")
	}
}

func TestRelayLastReplyNamedChunks(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.resetLastReplyItem()
	id := acpschema.MessageId("name")
	chunk := &acpschema.ContentChunk{MessageID: &id, Content: credentialsTextBlock("one")}
	event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunk}}
	if _, err := s.ApplySessionUpdate(&event, 3, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:name" || s.LastReplyItemOrdinal != 3 || !s.LastReplyItemKnown {
		t.Fatal("named reply")
	}
	if _, err := s.ApplySessionUpdate(&event, 4, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemOrdinal != 3 {
		t.Fatal("token advanced named ordinal")
	}
	closing := RelayObservationSessionUpdate{RatingItem: "agent:name", Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall}}
	if _, err := s.ApplySessionUpdate(&closing, 5, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:name" || s.LastReplyItemOrdinal != 3 {
		t.Fatal("tool replaced reply")
	}
	chunk.Content = acpschema.ContentBlock{Kind: acpschema.ContentBlockKindImage}
	if _, err := s.ApplySessionUpdate(&event, 5, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:name" {
		t.Fatal("image replaced reply")
	}
	s.applyContextClearedAssessment(6)
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 0 {
		t.Fatal("clear did not reset reply")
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
			if err := s.ApplyCommandStarted("cmd", 3); err != nil {
				t.Fatal(err)
			}
			if s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 0 || !s.LastReplyItemKnown {
				t.Fatal("prompt did not reset reply")
			}
		})
	}
}
