package core

import (
	"fmt"
	"slices"
	"strings"
)

// MessageStream tracks transcript items for one run. A provider may resume
// the same item after a tool call or interleave chunks of different items.
// Its first event identifies the card, its last event identifies the job.
type MessageStream struct {
	Open  string                     `json:"open"`
	Items map[string]MessagePosition `json:"items"`
}

// MessagePosition persists the item identity and its last published result.
type MessagePosition struct {
	First     uint64 `json:"first"`
	Last      uint64 `json:"last"`
	AtMs      int64  `json:"at_ms"`
	Published uint64 `json:"published,omitempty"`
	Answer    bool   `json:"answer,omitempty"`
}

// Capture before the event changes the question history. In particular,
// submitting a form cannot remove a delivery from the rating queue.
func (s *RelaySnapshot) observeMessageBoundary(event RelayObservation, ordinal uint64, at int64) {
	if s.ManagedSubagent || s.AssessmentContext == nil {
		return
	}
	switch e := event.(type) {
	case RelayObservationSessionUpdate:
		u := &e.Update
		if u.ToolCall != nil || u.AgentThoughtChunk != nil || u.Plan != nil {
			s.finishMessage()
			return
		}
		chunk := u.AgentMessageChunk
		if chunk == nil || chunk.Content.Text == nil {
			return
		}
		if s.MessageStream == nil {
			s.MessageStream = &MessageStream{Items: make(map[string]MessagePosition)}
		}
		stream := s.MessageStream
		id := stream.Open
		if chunk.MessageID != nil {
			id = "agent:" + string(*chunk.MessageID)
		} else if id == "" {
			id = fmt.Sprintf("agent:%d", ordinal)
			// An unnamed chunk after a tool starts a new transcript item.
			s.closeAssistantContext()
		}
		if id != stream.Open {
			s.finishMessage()
			stream.Open = id
		}
		pos := stream.Items[id]
		if pos.First == 0 {
			pos.First = ordinal
		}
		pos.Last, pos.AtMs = ordinal, at
		stream.Items[id] = pos
	case RelayObservationElicitationRequested, RelayObservationElicitationResolved, RelayObservationHarnessTurnSettled,
		RelayObservationSessionRestarted, RelayObservationClosing, RelayObservationClosed:
		s.finishMessage()
	case RelayObservationCommandCompleted:
		switch e.Outcome.(type) {
		case RelayCommandOutcomePrompt, RelayCommandOutcomeSteered:
			s.finishMessage()
		}
	case RelayObservationCommandInterrupted:
		if e.Command == RelayCommandKindPrompt {
			s.finishMessage()
		}
	}
}

func (s *RelaySnapshot) endMessageTurn() {
	s.finishMessage()
	s.MessageStream = nil
}

func (s *RelaySnapshot) finishMessage() {
	stream := s.MessageStream
	if stream == nil || stream.Open == "" {
		return
	}
	id := stream.Open
	stream.Open = ""
	pos := stream.Items[id]
	history := *s.AssessmentContext
	history.SetAsideThrough = nil
	history = history.ReaderView()
	user, replies := history.LatestExchange()
	if len(replies) == 0 {
		return
	}
	target := replies[len(replies)-1].ID
	// Rating a resumed item requires its earlier text, not a comparison
	// with its own prefix. Keep the existing bounded conversation window.
	messages := []EvidenceMessage{{Role: "user", Text: user}}
	text := ""
	for _, m := range replies {
		if m.ID == target {
			appendTrimmed(&text, m.Text)
		} else {
			messages = append(messages, m)
		}
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	history.Messages = append(messages, EvidenceMessage{ID: id, Role: "assistant", Text: text})
	history.OpenAssistantID = nil
	a := TurnAssessmentPending(id, pos.First, pos.AtMs, CompletionEvidence{})
	a.Revision = pos.Last
	a.Message = &pos
	a.Evidence = &TurnEvidence{Phase: TurnPhaseMessage, Authorization: &history}
	// Supersede outstanding work only for this same transcript item.
	s.PendingRatings = slices.DeleteFunc(s.PendingRatings, func(prev TurnAssessment) bool { return prev.CompletedOrdinal == pos.First })
	s.PendingRatings = append(s.PendingRatings, a)
}

func (s *RelaySnapshot) applyMessageRating(a *TurnAssessment, ordinal uint64) {
	items := s.PendingRatings
	index := slices.IndexFunc(items, func(item TurnAssessment) bool { return item.Revision == a.Revision })
	if a.Status == StatusFailed {
		items[index] = *a
		return
	}
	s.PendingRatings = slices.Delete(items, index, index+1)
	if a.Glide == nil {
		return
	}
	rating := a.Glide.Relevance()
	if rating == nil {
		return
	}
	pos := *a.Message
	if !rating.Answer && rating.Importance < 3 && pos.Published == 0 {
		return
	}
	// Becoming an answer makes an earlier ordinary update eligible for
	// Decisions. Later revisions keep the original dismissal identity.
	if pos.Published == 0 || rating.Answer && !pos.Answer {
		pos.Published = ordinal
	}
	pos.Answer = pos.Answer || rating.Answer
	rating.Answer = pos.Answer
	if stream := s.MessageStream; stream != nil {
		if latest, ok := stream.Items[a.TurnID]; ok && latest.First == pos.First {
			latest.Published, latest.Answer = pos.Published, pos.Answer
			stream.Items[a.TurnID] = latest
		}
	}
	recordNotification(s, NotificationStackEntry{
		CompletedOrdinal: a.CompletedOrdinal, CompletedAtMs: a.CompletedAtMs, PublishedOrdinal: pos.Published,
		MessageRevision: ordinal, Kind: NotificationKindImportant, Relevance: rating, Message: EntryMessageFound{Value: a.TurnID},
	}, ordinal)
}
