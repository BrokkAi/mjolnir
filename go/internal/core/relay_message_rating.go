package core

import (
	"fmt"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// MessageStream follows the transcript across turns. A provider may resume
// the same item after a tool call or interleave chunks of different items.
// Its first event identifies the card, its last event identifies the job.
type MessageStream struct {
	FormReplies string          `json:"form_replies,omitempty"`
	Open        string          `json:"open"`
	Position    MessagePosition `json:"position"`
	Last        uint64          `json:"last"`
	AtMs        int64           `json:"at_ms"`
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
	if ClosesAssistantMessage(u) {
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

// Keep the person's own words alongside their original question. Form
// labels and permission decisions do not become questions. This context
// belongs only to subsequent ratings, never to authorization or control.
func (s *RelaySnapshot) recordRatingReply(input *TrustedUserInput) {
	if s.ManagedSubagent || input.Decision() != TrustedUserDecisionAnswerAccepted {
		return
	}
	var values []string
	if input.LegacyReply != nil {
		values = append(values, *input.LegacyReply)
	}
	for _, field := range input.Answers {
		if !field.SelectedOption && strings.TrimSpace(field.Value) != "" {
			values = append(values, field.Value)
		}
	}
	if len(values) == 0 {
		return
	}
	if s.MessageStream == nil {
		s.MessageStream = &MessageStream{}
	}
	appendTrimmed(&s.MessageStream.FormReplies, "\n\nUser follow-up\n"+strings.Join(values, "\n"))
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
	appendTrimmed(&user, stream.FormReplies)
	if len(replies) == 0 {
		return
	}
	target := replies[len(replies)-1].ID
	// The transcript appends every fragment of the same provider ID, even
	// across prompts. Only the comparison replies belong to this exchange.
	text := ""
	for _, m := range history.Messages {
		if m.Role == "assistant" && m.ID == target {
			appendTrimmed(&text, m.Text)
		}
	}
	messages := []EvidenceMessage{{Role: "user", Text: user}}
	for _, m := range replies {
		if m.ID != target {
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
	if prior, ok := s.PendingRatings[id]; ok {
		pos = *prior.Get().Message
	} else if published, ok := s.PublishedRatings[id]; ok {
		pos = published
	}
	a := TurnAssessmentPending(id, pos.First, stream.AtMs, CompletionEvidence{})
	a.Revision = revision
	a.Message = &pos
	a.Evidence = &TurnEvidence{Phase: TurnPhaseMessage, Authorization: &history}
	if s.PendingRatings == nil {
		s.PendingRatings = make(map[string]SharedSnapshot[TurnAssessment])
	}
	s.PendingRatings[id] = NewSharedSnapshot(a)
}

func (s *RelaySnapshot) applyMessageRating(a *TurnAssessment, ordinal uint64) {
	if a.Status == StatusFailed {
		s.PendingRatings[a.TurnID] = NewSharedSnapshot(*a)
		return
	}
	delete(s.PendingRatings, a.TurnID)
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
	// Only named items can resume after closing. Preserve their
	// dismissal even after reading the notification clears the stack.
	if pos.Named {
		if s.PublishedRatings == nil {
			s.PublishedRatings = make(map[string]MessagePosition)
		}
		s.PublishedRatings[a.TurnID] = pos
	}
	recordNotification(s, NotificationStackEntry{
		CompletedOrdinal: a.CompletedOrdinal, CompletedAtMs: a.CompletedAtMs, PublishedOrdinal: pos.Published,
		MessageRevision: ordinal, Kind: NotificationKindImportant, Relevance: rating, Message: EntryMessageFound{Value: a.TurnID},
	}, ordinal)
}
