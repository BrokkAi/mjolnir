package core

import (
	"fmt"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// MessageStream follows the transcript across turns. A provider may resume
// the same item after a tool call or interleave chunks of different items.
// Its first event identifies the card, its last event identifies the job.
type MessageStream struct {
	Open     string          `json:"open"`
	Position MessagePosition `json:"position"`
	Last     uint64          `json:"last"`
	AtMs     int64           `json:"at_ms"`

	// Only named, published items can return after closing and have a
	// dismissal to preserve. Reading an alert removes it from the stack.
	Published map[string]MessagePosition `json:"published,omitempty"`
}

type MessagePosition struct {
	Named     bool   `json:"named,omitempty"`
	First     uint64 `json:"first"`
	Published uint64 `json:"published,omitempty"`
	Answer    bool   `json:"answer,omitempty"`
}

// MessageRatingItem selects the item once, when the worker journals the
// update. Replay and projection use the recorded ID, including when an
// unnamed message starts with an image or continues after a form opens.
func (s *RelaySnapshot) MessageRatingItem(u *acpschema.SessionUpdate, ordinal uint64) string {
	if s.AssessmentContext == nil {
		return ""
	}
	open := ""
	if s.MessageStream != nil {
		open = s.MessageStream.Open
	}
	if chunk := u.AgentMessageChunk; chunk != nil {
		if chunk.MessageID != nil {
			return "agent:" + string(*chunk.MessageID)
		}
		if open == "" {
			return fmt.Sprintf("agent:%d", ordinal)
		}
		return open
	}
	if u.ToolCall != nil || u.ToolCallUpdate != nil || u.AgentThoughtChunk != nil || u.Plan != nil {
		return open
	}
	return ""
}

func (s *RelaySnapshot) observeMessage(event *RelayObservationSessionUpdate, ordinal uint64, at int64) {
	chunk := event.Update.AgentMessageChunk
	if chunk == nil {
		s.finishMessage()
		return
	}
	if s.MessageStream == nil {
		s.MessageStream = &MessageStream{}
	}
	stream, id := s.MessageStream, event.RatingItem
	if id != stream.Open {
		s.finishMessage()
		stream.Open = id
		stream.Position = MessagePosition{First: ordinal, Named: chunk.MessageID != nil}
	}
	if chunk.Content.Text != nil {
		stream.Last, stream.AtMs = ordinal, at
	}
}

func (s *RelaySnapshot) finishMessage() {
	if s.MessageStream != nil {
		s.queueMessage()
		s.MessageStream.Open = ""
	}
}

// A form can make an answer worth showing before the provider finishes
// streaming it. Only new text can queue a new revision of the same item.
func (s *RelaySnapshot) queueMessage() {
	stream := s.MessageStream
	if stream == nil || stream.Last == 0 {
		return
	}
	id, revision := stream.Open, stream.Last
	stream.Last = 0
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
	// Resolve identity at queue time. An earlier version might have
	// finished classifying while this one was still streaming.
	pos := stream.Position
	if published, ok := stream.Published[id]; ok {
		pos = published
	}
	if i := slices.IndexFunc(s.PendingRatings, func(a TurnAssessment) bool { return a.TurnID == id }); i >= 0 {
		pos = *s.PendingRatings[i].Message
		s.PendingRatings = slices.Delete(s.PendingRatings, i, i+1)
	}
	a := TurnAssessmentPending(id, pos.First, stream.AtMs, CompletionEvidence{})
	a.Revision = revision
	a.Message = &pos
	a.Evidence = &TurnEvidence{Phase: TurnPhaseMessage, Authorization: &history}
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
	pos := *a.Message
	rating := a.Glide.Relevance()
	if rating == nil || !rating.Answer && rating.Importance < 3 && pos.Published == 0 {
		return
	}
	// Becoming an answer makes an earlier ordinary update eligible for
	// Decisions. Later revisions keep the original dismissal identity.
	if pos.Published == 0 || rating.Answer && !pos.Answer {
		pos.Published = ordinal
	}
	pos.Answer = pos.Answer || rating.Answer
	rating.Answer = pos.Answer
	if s.MessageStream.Open == a.TurnID {
		s.MessageStream.Position = pos
	}
	if pos.Named {
		if s.MessageStream.Published == nil {
			s.MessageStream.Published = make(map[string]MessagePosition)
		}
		s.MessageStream.Published[a.TurnID] = pos
	}
	recordNotification(s, NotificationStackEntry{
		CompletedOrdinal: a.CompletedOrdinal, CompletedAtMs: a.CompletedAtMs, PublishedOrdinal: pos.Published,
		MessageRevision: ordinal, Kind: NotificationKindImportant, Relevance: rating, Message: EntryMessageFound{Value: a.TurnID},
	}, ordinal)
}
