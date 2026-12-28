package core

import (
	"fmt"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// MessageAnswerLatch tracks the per-question answer latch (Open -> Tentative ->
// Closed at >= 0.85, at most two Answer cards) for one user prompt or typed
// form follow-up exchange starting at ExchangeStart. Tentative holds the TurnID
// of this exchange's tentative Answer card so only that card (or a distinct
// confident reply) can close the exchange.
type MessageAnswerLatch struct {
	ExchangeStart uint64 `json:"exchange_start,omitempty"`
	Tentative     string `json:"tentative,omitempty"`
	Closed        bool   `json:"closed,omitempty"`
}

// MessageStream follows the transcript across turns. A provider may resume
// the same item after a tool call or interleave chunks of different items.
// Its first event identifies the card, its last event identifies the job.
//
// AnswerLatches holds the active exchange's latch plus any earlier exchange's
// latch that still has pending ratings, sorted by ascending ExchangeStart.
// Enforcing Tentative and Closed per exchange across all completion orders
// guarantees at most two new Answer cards per question even when concurrent
// verdicts arrive out of order or settle after a newer prompt starts.
type MessageStream struct {
	FormReplies   string               `json:"form_replies,omitempty"`
	AnswerLatches []MessageAnswerLatch `json:"answer_latches,omitempty"`
	Open          string               `json:"open"`
	Position      MessagePosition      `json:"position"`
	Last          uint64               `json:"last"`
	AtMs          int64                `json:"at_ms"`
}

// contextID is the id the assessment history gives the open message: a
// named message keeps its provider id there.
func (m *MessageStream) contextID() string {
	if m.Position.Named {
		return strings.TrimPrefix(m.Open, "agent:")
	}
	return m.Open
}

// MessageRatingPolicyResult records the per-question latch state and cutoffs
// applied when serializing a message rating verdict for decision logging.
type MessageRatingPolicyResult struct {
	QuestionState string
	RawCutoff     float64
	AppliedCutoff float64
	Answer        bool
}

func (l *MessageAnswerLatch) recordAnswer(itemID string, alreadyAnswered bool, answerYes float64) {
	if l.Closed {
		return
	}
	// A named Answer card originally promoted in an earlier exchange only
	// updates its prior card identity and must not close a new prompt or typed
	// form follow-up. If this exchange's own tentative card was dismissed by
	// the user and later firms up (>= 0.85), this still closes the exchange
	// without creating a new card because the worker does not observe
	// dismissals and existing rules keep dismissed cards dismissed.
	if alreadyAnswered && l.Tentative != itemID {
		return
	}
	if answerYes >= fixedAnswerCutoff {
		l.Closed = true
		l.Tentative = ""
		return
	}
	if !alreadyAnswered && l.Tentative == "" {
		l.Tentative = itemID
	}
}

func (m *MessageStream) latchFor(revision uint64) *MessageAnswerLatch {
	for i := len(m.AnswerLatches) - 1; i >= 0; i-- {
		if revision > m.AnswerLatches[i].ExchangeStart {
			return &m.AnswerLatches[i]
		}
	}
	return nil
}

func (m *MessageStream) ensureLatchFor(revision uint64) *MessageAnswerLatch {
	if latch := m.latchFor(revision); latch != nil {
		return latch
	}
	if len(m.AnswerLatches) == 0 && revision > 0 {
		m.AnswerLatches = []MessageAnswerLatch{{ExchangeStart: 0}}
		return &m.AnswerLatches[0]
	}
	return nil
}

func (s *RelaySnapshot) resetMessageExchange(ordinal uint64) {
	if s.MessageStream == nil {
		return
	}
	s.MessageStream.FormReplies = ""
	s.reopenMessageExchange(ordinal)
}

func (s *RelaySnapshot) reopenMessageExchange(ordinal uint64) {
	m := s.MessageStream
	if m == nil {
		return
	}
	if len(m.AnswerLatches) == 0 {
		m.AnswerLatches = []MessageAnswerLatch{{ExchangeStart: 0}}
	}
	last := m.AnswerLatches[len(m.AnswerLatches)-1]
	if ordinal > last.ExchangeStart {
		m.AnswerLatches = append(m.AnswerLatches, MessageAnswerLatch{ExchangeStart: ordinal})
	}
	s.pruneAnswerLatches()
}

func (s *RelaySnapshot) hasPendingRatingIn(lo, hi uint64) bool {
	if s.MessageStream != nil && s.MessageStream.Last > lo && s.MessageStream.Last <= hi {
		return true
	}
	for _, job := range s.PendingRatings {
		if rev := job.Get().Revision; rev > lo && rev <= hi {
			return true
		}
	}
	return false
}

func (s *RelaySnapshot) pruneAnswerLatches() {
	m := s.MessageStream
	if m == nil || len(m.AnswerLatches) <= 1 {
		return
	}
	kept := make([]MessageAnswerLatch, 0, len(m.AnswerLatches))
	for i := 0; i < len(m.AnswerLatches)-1; i++ {
		if s.hasPendingRatingIn(m.AnswerLatches[i].ExchangeStart, m.AnswerLatches[i+1].ExchangeStart) {
			kept = append(kept, m.AnswerLatches[i])
		}
	}
	kept = append(kept, m.AnswerLatches[len(m.AnswerLatches)-1])
	m.AnswerLatches = kept
}

type MessagePosition struct {
	Named     bool   `json:"named,omitempty"`
	First     uint64 `json:"first"`
	Published uint64 `json:"published,omitempty"`
	Answer    bool   `json:"answer,omitempty"`
}

// RecordReplyItem chooses the item of an update once, when the worker
// journals it, in every session, and records whether the worker rates it.
// Replay, the live history, the relay's last reply and the transcript all
// follow the recorded item, including when an unnamed message starts with
// an image or continues after a form opens. Quiet text is no reply and has
// no item.
func (s *RelaySnapshot) RecordReplyItem(event *RelayObservationSessionUpdate, ordinal uint64, rated bool) {
	if event.Quiet {
		return
	}
	event.ReplyItem = s.replyItem(&event.Update, ordinal)
	event.Unrated = event.ReplyItem != "" && !rated
}

func (s *RelaySnapshot) replyItem(u *acpschema.SessionUpdate, ordinal uint64) string {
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
	stream, id := s.MessageStream, event.ReplyItem
	if id != stream.Open {
		s.finishMessage()
		stream.Open = id
		stream.Position = MessagePosition{First: ordinal, Named: chunk.MessageID != nil}
	}
	// Only rated text queues a rating (queueMessage).
	if chunk.Content.Text != nil && !event.Unrated {
		stream.Last, stream.AtMs = ordinal, at
	}
}

// finishMessage ends the open message. A message without a provider id can
// never continue (the next unnamed text is a new item), so its open escape
// and the text it wrote while drawing nothing go with it. A named message
// may resume, even in a later turn, as the transcript joins its fragments.
func (s *RelaySnapshot) finishMessage() {
	if s.MessageStream != nil {
		s.queueMessage()
		if stream := s.MessageStream; stream.Open != "" && !stream.Position.Named {
			if s.ReplyEscapeItem == stream.Open {
				s.ReplyEscapeItem, s.ReplyEscape = "", ""
			}
			id := stream.contextID()
			editAssessmentContext(s, func(context *ContextHistory) { context.EndUnnamedReply(id) })
		}
		s.MessageStream.Open = ""
	}
}

// endTurnMessage rates the turn's last message. Trailing text may still
// continue it, except after a cancellation: the transcript marks where the
// turn stopped, and later text must not join the message above that marker.
func (s *RelaySnapshot) endTurnMessage(stopReason string) {
	if ClassifyPromptCompletion(stopReason) == PromptCompletionCancelled {
		s.finishMessage()
	} else {
		s.queueMessage()
	}
}

// finishFailedPromptMessage closes the message of a running prompt that was
// interrupted or rejected, which the transcript marks like a cancellation.
// The failure of a prompt still in the queue leaves the running reply open.
func (s *RelaySnapshot) finishFailedPromptMessage(commandID string) {
	if s.ActivePrompt != nil && s.ActivePrompt.CommandID == commandID && !s.QuietParkQuestion() {
		s.finishMessage()
	}
}

// Keep the person's own words alongside their original question. Form
// labels and permission decisions do not become questions. This context
// belongs only to subsequent ratings, never to authorization or control.
func (s *RelaySnapshot) recordRatingReply(input *TrustedUserInput, ordinal uint64) {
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
	s.reopenMessageExchange(ordinal)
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
	defer s.pruneAnswerLatches()
	// A relay restored without a history has no evidence to rate with until
	// the daemon seeds one.
	if s.AssessmentContext == nil {
		return
	}
	history := *s.AssessmentContext
	history.SetAsideThrough = nil
	history = history.ReaderView()
	user, replies := history.LatestExchange()
	appendTrimmed(&user, stream.FormReplies)
	// A message that draws nothing has no entry in the exchange, and an
	// earlier reply must not be rated in its place.
	target := stream.contextID()
	if !slices.ContainsFunc(replies, func(m EvidenceMessage) bool { return m.ID == target }) {
		return
	}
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
	if VisibleTextBlank(text) {
		return
	}
	history.Messages = append(messages, EvidenceMessage{ID: id, Role: "assistant", Text: text})
	history.CloseAssistant()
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

// ApplyMessageAnswerPolicy folds the exchange's answer latch into
// glide.AnswerCutoff before the worker journals the assessment, so Relevance()
// and journal replay stay identical without extra replay rules.
func (s *RelaySnapshot) ApplyMessageAnswerPolicy(a *TurnAssessment, glide *Probabilities) *MessageRatingPolicyResult {
	if glide == nil || glide.Answer == nil || glide.Importance == nil {
		return nil
	}
	rawCutoff := fixedAnswerCutoff
	if glide.AnswerCutoff != nil {
		rawCutoff = *glide.AnswerCutoff
	}
	appliedCutoff := rawCutoff
	state := "open"
	alreadyAnsweredItem := a.Message != nil && a.Message.Answer
	var latch *MessageAnswerLatch
	if s.MessageStream != nil {
		latch = s.MessageStream.latchFor(a.Revision)
	}
	switch {
	case alreadyAnsweredItem:
		state = "resumed_answer"
	case latch != nil && latch.Closed:
		state = "closed"
		appliedCutoff = messageAnswerClosedCutoff
		cutoff := appliedCutoff
		glide.AnswerCutoff = &cutoff
	case latch != nil && latch.Tentative != "":
		state = "tentative"
		appliedCutoff = max(rawCutoff, fixedAnswerCutoff)
		cutoff := appliedCutoff
		glide.AnswerCutoff = &cutoff
	}
	rel := glide.Relevance()
	answer := alreadyAnsweredItem || (rel != nil && rel.Answer)
	return &MessageRatingPolicyResult{
		QuestionState: state,
		RawCutoff:     rawCutoff,
		AppliedCutoff: appliedCutoff,
		Answer:        answer,
	}
}

func (s *RelaySnapshot) applyMessageRating(a *TurnAssessment, ordinal uint64) {
	if a.Status == StatusFailed {
		s.PendingRatings[a.TurnID] = NewSharedSnapshot(*a)
		return
	}
	delete(s.PendingRatings, a.TurnID)
	defer s.pruneAnswerLatches()
	if a.Glide == nil {
		return
	}
	pos := *a.Message
	rating := a.Glide.Relevance()
	if rating != nil && rating.Answer && s.MessageStream != nil {
		if latch := s.MessageStream.ensureLatchFor(a.Revision); latch != nil {
			latch.recordAnswer(a.TurnID, pos.Answer, a.Glide.Answer.Probabilities.Yes)
		}
	}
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
