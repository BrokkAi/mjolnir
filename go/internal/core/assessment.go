// Port of mj-core/src/assessment.rs.

// One semantic assessment and durable action for a completed physical turn.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
)

const Protocol uint32 = 25
const AutomationConfidence float32 = 0.90

// HandbackUnfinishedShare: a handback bounces when unfinished leads finished
// by at least this share of the two, and the stop categories together stay
// at or below HandbackStopProbability. Measured 2026-11-11 on 428 labeled
// handbacks: the recall of P(unfinished) >= .50 with half its false bounces,
// which were mostly permitted stops. Chosen after the holdout was read;
// unconfirmed.
const HandbackUnfinishedShare = 0.30
const HandbackStopProbability = 0.30
const RequiredInputProbability = 0.50
const RequiredInputRatio = 2.5
const FinishedWorkProbability = 0.80

// probabilityEpsilon: provider scores are rounded; tolerate floating point
// representation at a boundary.
const probabilityEpsilon = 1e-12

type AssessmentFailure string

const (
	AssessmentFailureNone              AssessmentFailure = "none"
	AssessmentFailureTransientProvider AssessmentFailure = "transient_provider"
	AssessmentFailureQuota             AssessmentFailure = "quota"
	AssessmentFailureOther             AssessmentFailure = "other"
	AssessmentFailureUnclear           AssessmentFailure = "unclear"
)

type AssessmentInput string

const (
	AssessmentInputNone             AssessmentInput = "none"
	AssessmentInputRedundantRequest AssessmentInput = "redundant_request"
	AssessmentInputRequired         AssessmentInput = "required"
	AssessmentInputUnclear          AssessmentInput = "unclear"
)

type AssessmentWork string

const (
	AssessmentWorkFinished             AssessmentWork = "finished"
	AssessmentWorkAuthorizedUnfinished AssessmentWork = "authorized_unfinished"
	AssessmentWorkWaiting              AssessmentWork = "waiting"
	AssessmentWorkUnclear              AssessmentWork = "unclear"
)

// AssessmentBackground is whether anyone still depends on the background
// commands the session holds. Asked only when leftover processes are the one
// thing keeping a session from being quiet; see QuietOf.
type AssessmentBackground string

const (
	AssessmentBackgroundNeeded   AssessmentBackground = "needed"
	AssessmentBackgroundUnneeded AssessmentBackground = "unneeded"
	AssessmentBackgroundUnclear  AssessmentBackground = "unclear"
)

// AssessmentReply is whether the latest reply appears to be closing the turn
// or continuing it.
type AssessmentReply string

const (
	AssessmentReplyClosing    AssessmentReply = "closing"
	AssessmentReplyContinuing AssessmentReply = "continuing"
	AssessmentReplyUnclear    AssessmentReply = "unclear"
)

type Judgment[T any] struct {
	Choice     T       `json:"choice"`
	Confidence float32 `json:"confidence"`
	// Probabilities is the full provider distribution, separate from
	// confidence. Empty only in old durable judgments; their previously
	// stored action remains authoritative.
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

type Verdict struct {
	Failure Judgment[AssessmentFailure] `json:"failure"`
	Input   Judgment[AssessmentInput]   `json:"input"`
	Work    Judgment[AssessmentWork]    `json:"work"`
	// Background is absent from answers older proxies return, and ignored
	// unless the request listed background commands.
	Background *Judgment[AssessmentBackground] `json:"background,omitempty"`
	// Reply is absent from frozen v6 and older answers.
	Reply *Judgment[AssessmentReply] `json:"reply,omitempty"`
}

// HandbackProbabilities is the GLiDE handback distribution; all six
// categories are required at the boundary.
type HandbackProbabilities struct {
	Unfinished       float64 `json:"unfinished"`
	NeedsParentInput float64 `json:"needs_parent_input"`
	Blocked          float64 `json:"blocked"`
	PermittedStop    float64 `json:"permitted_stop"`
	Finished         float64 `json:"finished"`
	Unclear          float64 `json:"unclear"`
}

func (v *HandbackProbabilities) UnmarshalJSON(data []byte) error {
	type plain HandbackProbabilities
	return agentDecodeStrict(data, (*plain)(v))
}

// HandbackProbabilitiesParse decodes and validates a handback distribution
// (a decoded JSON value).
func HandbackProbabilitiesParse(value any) (HandbackProbabilities, error) {
	data, err := jsonvalue.Marshal(value)
	if err != nil {
		return HandbackProbabilities{}, err
	}
	if err := agentRequireFields(data, "unfinished", "needs_parent_input", "blocked", "permitted_stop", "finished", "unclear"); err != nil {
		return HandbackProbabilities{}, err
	}
	var probabilities HandbackProbabilities
	if err := json.Unmarshal(data, &probabilities); err != nil {
		return HandbackProbabilities{}, err
	}
	values := []float64{
		probabilities.Unfinished,
		probabilities.NeedsParentInput,
		probabilities.Blocked,
		probabilities.PermittedStop,
		probabilities.Finished,
		probabilities.Unclear,
	}
	var sum float64
	for _, p := range values {
		if !assessmentProbability(p) {
			return HandbackProbabilities{}, errors.New("invalid handback probability")
		}
	}
	for _, p := range values {
		sum += p
	}
	// GLiDE rounds individual scores; the working client allows 0.03 total drift.
	if math.Abs(sum-1.0) > 0.03 {
		return HandbackProbabilities{}, errors.New("invalid handback distribution")
	}
	return probabilities, nil
}

// assessmentProbability reports a finite value in [0, 1].
func assessmentProbability(p float64) bool {
	return !math.IsNaN(p) && !math.IsInf(p, 0) && p >= 0 && p <= 1
}

func HandbackNeedsMoreWork(p *HandbackProbabilities) bool {
	decided := p.Unfinished + p.Finished
	stops := p.NeedsParentInput + p.Blocked + p.PermittedStop
	return decided > 0 &&
		p.Unfinished+probabilityEpsilon >= HandbackUnfinishedShare*decided &&
		stops <= HandbackStopProbability+probabilityEpsilon
}

// VerdictParse validates and decodes a classifier response (a decoded JSON
// value).
func VerdictParse(response any) (Verdict, error) {
	answers, ok := agentJSONGet(response, "answers")
	if !ok {
		return Verdict{}, errors.New("missing assessment answers")
	}
	failure, err := verdictChoice[AssessmentFailure](answers, "failure", []string{"none", "transient_provider", "quota", "other", "unclear"})
	if err != nil {
		return Verdict{}, err
	}
	input, err := verdictChoice[AssessmentInput](answers, "input", []string{"none", "redundant_request", "required", "unclear"})
	if err != nil {
		return Verdict{}, err
	}
	work, err := verdictChoice[AssessmentWork](answers, "work", []string{"finished", "authorized_unfinished", "waiting", "unclear"})
	if err != nil {
		return Verdict{}, err
	}
	verdict := Verdict{Failure: failure, Input: input, Work: work}
	if answer, present := agentJSONGet(answers, "background"); present && answer != nil {
		background, err := verdictChoice[AssessmentBackground](answers, "background", []string{"needed", "unneeded", "unclear"})
		if err != nil {
			return Verdict{}, err
		}
		verdict.Background = &background
	}
	if answer, present := agentJSONGet(answers, "reply"); present && answer != nil {
		reply, err := verdictChoice[AssessmentReply](answers, "reply", []string{"closing", "continuing", "unclear"})
		if err != nil {
			return Verdict{}, err
		}
		verdict.Reply = &reply
	}
	return verdict, nil
}

// verdictChoice validates one choice answer against its allowed categories.
func verdictChoice[T any](answers any, key string, allowed []string) (Judgment[T], error) {
	answer, _ := agentJSONGet(answers, key)
	if kind, _ := agentJSONString(answer, "type"); kind != "choice" {
		return Judgment[T]{}, fmt.Errorf("invalid %s answer type", key)
	}
	confidenceValue, _ := agentJSONGet(answer, "confidence")
	confidence, isNumber := agentJSONFloat(confidenceValue)
	if !isNumber {
		return Judgment[T]{}, errors.New("missing confidence")
	}
	if !assessmentProbability(confidence) {
		return Judgment[T]{}, errors.New("invalid confidence")
	}
	rawProbabilities, present := agentJSONGet(answer, "probabilities")
	if !present {
		return Judgment[T]{}, fmt.Errorf("missing %s probabilities", key)
	}
	members, isObject := agentJSONMembers(rawProbabilities)
	if !isObject {
		return Judgment[T]{}, fmt.Errorf("invalid %s probabilities", key)
	}
	probabilities := make(map[string]float64, len(members))
	for _, member := range members {
		p, isNumber := agentJSONFloat(member.Value)
		if !isNumber {
			return Judgment[T]{}, fmt.Errorf("invalid %s probabilities", key)
		}
		probabilities[member.Key] = p
	}
	complete := len(probabilities) == len(allowed)
	for _, name := range allowed {
		if _, ok := probabilities[name]; !ok {
			complete = false
		}
	}
	if !complete {
		return Judgment[T]{}, fmt.Errorf("incomplete %s probabilities", key)
	}
	// Sum in key order, as the Rust BTreeMap iterates.
	names := slices.Sorted(maps.Keys(probabilities))
	valid := true
	var sum float64
	for _, name := range names {
		p := probabilities[name]
		valid = valid && assessmentProbability(p)
		sum += p
	}
	if !valid || math.Abs(sum-1.0) > float64(0.005*float64(len(allowed)))+probabilityEpsilon {
		return Judgment[T]{}, fmt.Errorf("invalid %s probability distribution", key)
	}
	selected, isString := agentJSONString(answer, "choice")
	if !isString {
		return Judgment[T]{}, errors.New("missing choice")
	}
	winner, known := probabilities[selected]
	for _, p := range probabilities {
		if !known {
			break
		}
		known = winner+probabilityEpsilon >= p
	}
	if !known {
		return Judgment[T]{}, fmt.Errorf("%s choice is not a probability winner", key)
	}
	encoded, err := json.Marshal(selected)
	if err != nil {
		return Judgment[T]{}, err
	}
	var choice T
	if err := json.Unmarshal(encoded, &choice); err != nil {
		return Judgment[T]{}, err
	}
	return Judgment[T]{Choice: choice, Confidence: float32(confidence), Probabilities: probabilities}, nil
}

func (v *Verdict) RequiresInput() bool {
	if v.Input.Choice != AssessmentInputRequired {
		return false
	}
	winner, ok := v.Input.Probabilities["required"]
	if !ok {
		return false
	}
	runnerUp := 0.0
	for name, probability := range v.Input.Probabilities {
		if name != "required" {
			runnerUp = math.Max(runnerUp, probability)
		}
	}
	return winner+probabilityEpsilon >= RequiredInputProbability &&
		winner+probabilityEpsilon >= RequiredInputRatio*runnerUp
}

type AssessmentAction string

const (
	AssessmentActionRetryProvider AssessmentAction = "retry_provider"
	AssessmentActionRecoverQuota  AssessmentAction = "recover_quota"
	// AssessmentActionContinue is legacy: decoded from stored assessments;
	// no longer produced by the GLiDE rule, and nothing acts on it.
	AssessmentActionContinue   AssessmentAction = "continue"
	AssessmentActionAwaitInput AssessmentAction = "await_input"
	AssessmentActionFinished   AssessmentAction = "finished"
	AssessmentActionWait       AssessmentAction = "wait"
	AssessmentActionUncertain  AssessmentAction = "uncertain"
)

type Status string

const (
	StatusPending    Status = "pending"
	StatusAssessed   Status = "assessed"
	StatusDeferred   Status = "deferred"
	StatusScheduled  Status = "scheduled"
	StatusConsumed   Status = "consumed"
	StatusSuperseded Status = "superseded"
	StatusFailed     Status = "failed"
)

// InferredQuestion is the identity of the completed turn whose inferred
// question a person can dismiss.
type InferredQuestion struct {
	TurnID           string `json:"turn_id"`
	CompletedOrdinal uint64 `json:"completed_ordinal"`
}

// OpenRequest: a request remains open across agent-only turns until the
// person responds.
type OpenRequest struct {
	Question        InferredQuestion `json:"question"`
	QuestionMessage *string          `json:"question_message"`
}

type TurnAssessment struct {
	Message          *MessagePosition     `json:"message,omitempty"`
	Attention        *AssessmentAttention `json:"attention,omitempty"`
	TurnID           string               `json:"turn_id"`
	CompletedOrdinal uint64               `json:"completed_ordinal"`
	Revision         uint64               `json:"revision"`
	CompletedAtMs    int64                `json:"completed_at_ms"`
	Completion       CompletionEvidence   `json:"completion"`
	Evidence         *TurnEvidence        `json:"evidence"`
	Verdict          *Verdict             `json:"verdict"`
	// Glide holds the validated completed-turn GLiDE distributions; action
	// remains authoritative on replay.
	Glide     *Probabilities    `json:"glide,omitempty"`
	Action    *AssessmentAction `json:"action"`
	Status    Status            `json:"status"`
	Reason    string            `json:"reason"`
	Failures  uint32            `json:"failures"`
	RetryAtMs *int64            `json:"retry_at_ms"`
	// QuestionMessage is the transcript stable id of the assistant reply that
	// holds the open request, located after an AwaitInput assessment.
	// Clients scroll to it when the user opens the session. Unset when no
	// reply was located.
	QuestionMessage *string `json:"question_message,omitempty"`
}

func TurnAssessmentPending(turnID string, ordinal uint64, at int64, completion CompletionEvidence) TurnAssessment {
	return TurnAssessment{
		TurnID:           turnID,
		CompletedOrdinal: ordinal,
		Revision:         ordinal,
		CompletedAtMs:    at,
		Completion:       completion,
		Status:           StatusPending,
		Reason:           "awaiting_classification",
	}
}

// ClassifyAgain classifies this turn again at revision: everything derived
// from the previous verdict goes, including which reply held its question,
// so the next verdict and its question locator start from nothing.
func (a *TurnAssessment) ClassifyAgain(revision uint64) {
	a.Revision = revision
	a.Status = StatusPending
	a.Evidence = nil
	a.Verdict = nil
	a.Glide = nil
	a.Attention = nil
	a.Action = nil
	a.QuestionMessage = nil
}

func (a *TurnAssessment) Current() bool {
	return a.Status != StatusConsumed && a.Status != StatusSuperseded
}

// TurnAssessmentFinalFailure is TurnAssessment::final_failure: a final
// refusal finishes the assessment; its stored reason prevents another request
// after a worker restart.
func TurnAssessmentFinalFailure(reason string) bool {
	return reason == "classifier_rejected"
}

func (a *TurnAssessment) InferredQuestion() *InferredQuestion {
	if !a.Current() || a.Action == nil || *a.Action != AssessmentActionAwaitInput {
		return nil
	}
	return &InferredQuestion{TurnID: a.TurnID, CompletedOrdinal: a.CompletedOrdinal}
}

// ReasonDecisionCardOpen supersedes a turn's prose question when the same
// turn opened an ordinary Decision Card that is still open: the card
// carries the question, so the prose gets no request or alert of its own.
const ReasonDecisionCardOpen = "decision_card_open"

// DecisionCardOpen reports a question superseded by its turn's open card.
// The turn still ended waiting for the person.
func (a *TurnAssessment) DecisionCardOpen() bool {
	return a.Status == StatusSuperseded && a.Reason == ReasonDecisionCardOpen
}

// AsksForInput reports whether the verdict reads the reply as a request for
// the person, as opposed to a failure that also awaits input.
func (a *TurnAssessment) AsksForInput() bool {
	return (a.Glide != nil && a.Glide.Input.Probabilities.Required >= RequiredInput) ||
		(a.Verdict != nil && a.Verdict.RequiresInput())
}

func (a *TurnAssessment) QuestionDismissed() bool {
	return a.Status == StatusSuperseded && a.Reason == "question_dismissed"
}

func (a *TurnAssessment) MatchesCompletion(outcome *MaterializedTurnOutcome) bool {
	return a.TurnID == outcome.CommandID && a.CompletedOrdinal == outcome.CompletedOrdinal
}

// AppliesTo: only the assessment of this exact completion may interpret its
// reply.
func (a *TurnAssessment) AppliesTo(outcome *MaterializedTurnOutcome) bool {
	return a.MatchesCompletion(outcome) && a.Current()
}

func (a *TurnAssessment) NeedsClassification(now int64) bool {
	return (a.Status == StatusPending || a.Status == StatusFailed) &&
		(a.RetryAtMs == nil || *a.RetryAtMs <= now)
}

// Summary is the public status without transcript evidence or provider
// diagnostics.
type Summary struct {
	TurnID    string            `json:"turn_id"`
	Revision  uint64            `json:"revision"`
	Status    Status            `json:"status"`
	Action    *AssessmentAction `json:"action"`
	Reason    string            `json:"reason"`
	RetryAtMs *int64            `json:"retry_at_ms"`
}

// SummaryFrom is Rust's `From<&TurnAssessment> for Summary`.
func SummaryFrom(a *TurnAssessment) Summary {
	return Summary{
		TurnID:    a.TurnID,
		Revision:  a.Revision,
		Status:    a.Status,
		Action:    a.Action,
		Reason:    a.Reason,
		RetryAtMs: a.RetryAtMs,
	}
}

// ContextHistory is whole authorization messages, retained independently of
// the rendering summary. Use DefaultContextHistory for the Rust default
// (AuthorizationComplete is true there).
type ContextHistory struct {
	Messages                []EvidenceMessage `json:"messages"`
	AuthorizationComplete   bool              `json:"authorization_complete"`
	AssistantHistoryOmitted bool              `json:"assistant_history_omitted"`
	// OpenAssistantID names the reply that last drew text in the open
	// replies, the turn's completed reply. Its entry is the last one.
	OpenAssistantID *string `json:"open_assistant_id"`
	// LastReplyID is the reply that wrote the last text since the open
	// replies began, drawing or not: text that names no reply continues it.
	LastReplyID string `json:"last_reply_id,omitempty"`
	// OpenReplies is every reply written since the last user message, close
	// or set-aside, in the order each last drew text. The transcript joins
	// every fragment of one id into one item, so text of a reply listed here
	// continues its entry. The entries of the replies listed with one are
	// the last entries of Messages, in this order: a reply that draws moves
	// to the end with its entry, so the last entry is the reply that last
	// drew, the turn's reply. The daemon's evidence places each item where
	// it began, and is refused when a reply of the latest exchange was
	// written after a later one began (transcript.EvidenceFromItems).
	// A reply that draws nothing so far takes no entry, as in the evidence
	// the daemon rebuilds; its text waits here, trimmed as an entry's is,
	// and its entry goes at the end once it draws.
	// Each reply's open escape sequence lives here with it, so it lasts as
	// long as the reply is listed. A reply leaves the list when its entry
	// gives way to the budget, or, drawing nothing, when its stream ends
	// without a name or the list holds more than the entries may
	// (boundPendingReplies).
	OpenReplies []OpenReply `json:"open_replies,omitempty"`
	// PendingAssistantID and PendingAssistantText are a reply that drew
	// nothing as builds before #3072 stored it, the only one, before any
	// other open reply. The next write adopts them into OpenReplies.
	// PendingAssistantEscape is that reply's open escape sequence.
	PendingAssistantID     string `json:"pending_assistant_id,omitempty"`
	PendingAssistantText   string `json:"pending_assistant_text,omitempty"`
	PendingAssistantEscape string `json:"pending_assistant_escape,omitempty"`
	FinalReplyOmitted      bool   `json:"final_reply_omitted"`
	// SetAsideThrough is how many leading stored entries the person set
	// aside without a message of their own (a dismissed `?` or an answered
	// elicitation): an exclusive end position in Messages. Every method that
	// removes stored entries moves it with them. It is never cleared at write
	// time: a genuine person message after it ends its effect, and whether a
	// delivered prompt is genuine is decided at read time by today's rules
	// (see ReaderView).
	SetAsideThrough *int `json:"set_aside_through,omitempty"`
}

// MarshalJSON writes a nil Messages as an empty list, as serde writes a Vec.
// An open reply with an entry is written without its ID, which its entry
// holds, so each ID counts once against the checkpoint budget.
func (h ContextHistory) MarshalJSON() ([]byte, error) {
	type plain ContextHistory
	if h.Messages == nil {
		h.Messages = []EvidenceMessage{}
	}
	if len(h.OpenReplies) > 0 {
		h.OpenReplies = slices.Clone(h.OpenReplies)
		for j := range h.OpenReplies {
			if h.OpenReplies[j].State == OpenReplyEntry {
				h.OpenReplies[j].ID = ""
			}
		}
	}
	return agentMarshalJSON(plain(h))
}

// UnmarshalJSON requires the fields serde requires.
func (h *ContextHistory) UnmarshalJSON(data []byte) error {
	if err := agentRequireFields(data, "messages", "authorization_complete", "assistant_history_omitted"); err != nil {
		return err
	}
	type plain ContextHistory
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	// The open replies' entries end Messages, in the replies' order; each
	// takes its ID from its entry.
	entries := 0
	for _, r := range decoded.OpenReplies {
		switch r.State {
		case OpenReplyEntry:
			entries++
		case OpenReplyPending:
		default:
			return fmt.Errorf("unknown open reply state %q", r.State)
		}
	}
	if entries > len(decoded.Messages) {
		return errors.New("open replies name more entries than the history holds")
	}
	position := len(decoded.Messages) - entries
	for j := range decoded.OpenReplies {
		r := &decoded.OpenReplies[j]
		if r.State != OpenReplyEntry {
			continue
		}
		entry := decoded.Messages[position]
		position++
		if entry.Role != "assistant" || r.ID != "" && r.ID != entry.ID {
			return errors.New("an open reply does not match its entry")
		}
		r.ID = entry.ID
	}
	*h = ContextHistory(decoded)
	return nil
}

// OpenReply is one reply of ContextHistory.OpenReplies.
type OpenReply struct {
	// ID names the reply. A reply with an entry is stored without it: its
	// entry in Messages holds it (ContextHistory.MarshalJSON).
	ID string `json:"id,omitempty"`
	// Text is what the reply wrote while it drew nothing; empty once it has
	// an entry.
	Text  string         `json:"text,omitempty"`
	State OpenReplyState `json:"state,omitempty"`
	// Escape is the escape sequence the reply's text leaves open
	// (trailingOpenEscape), which continues into its next chunk; empty when
	// none is open.
	Escape string `json:"escape,omitempty"`
	// Completed: the reply began before a turn that completed while a goal
	// kept the replies open (CompleteTurn). A dismissal of that turn's
	// request sets it aside, wherever it drew last.
	Completed bool `json:"completed,omitempty"`
}

// OpenReplyState is where an open reply's text is.
type OpenReplyState string

const (
	// OpenReplyPending: the reply drew nothing so far; its text is in Text.
	OpenReplyPending OpenReplyState = ""
	// OpenReplyEntry: the reply has an entry in Messages.
	OpenReplyEntry OpenReplyState = "entry"
)

func DefaultContextHistory() ContextHistory {
	return ContextHistory{Messages: []EvidenceMessage{}, AuthorizationComplete: true}
}

// MessageHeadBytes and MessageTailBytes: most messages fit whole; a pasted
// document is kept by its head and tail with an explicit marker, so one
// paste cannot use up the whole budget.
const MessageHeadBytes = 4 * 1024
const MessageTailBytes = 2 * 1024

// MaxMessages is the total entries the wire contract allows
// (ContinuationEvidence.Validate and the proxy validator). Assistant entries
// give way first; only a history with this many user messages on its own is
// refused.
const MaxMessages = 256

const trimMiddleMarkerSuffix = " bytes omitted from the middle of this message ...]\n"

// TrimMiddle keeps the first MessageHeadBytes and last MessageTailBytes of a
// long message, with the omitted byte count in between: the bytes of text
// the result does not show.
func TrimMiddle(text string) string {
	if len(text) <= MessageHeadBytes+MessageTailBytes {
		return text
	}
	headEnd := agentFloorCharBoundary(text, MessageHeadBytes)
	tail := trimmedTail(text)
	return fmt.Sprintf("%s\n[... %d%s%s",
		text[:headEnd], len(text)-headEnd-len(tail), trimMiddleMarkerSuffix, tail)
}

// trimmedTail is the tail a trim keeps of text, which starts outside any
// escape sequence. The marker's line break ends a sequence the head leaves
// open, so a tail cut inside one would draw the rest of its payload. The tail
// therefore starts with the introducer of the sequence open at the cut
// (trailingOpenEscape), and what follows reads as it did in text. It is the
// longest such tail of at most MessageTailBytes; the introducer is at most
// two bytes, so one always fits.
func trimmedTail(text string) string {
	start := agentCeilCharBoundary(text, max(len(text)-MessageTailBytes, 0))
	open := trailingOpenEscape(text[:start])
	for len(open)+len(text)-start > MessageTailBytes {
		next := agentCeilCharBoundary(text, start+1)
		open = trailingOpenEscape(open + text[start:next])
		start = next
	}
	return open + text[start:]
}

func appendTrimmed(existing *string, delta string) {
	if delta == "" {
		return
	}
	const markerStart = "\n[... "
	// trim_middle freezes the head at its last character boundary before
	// MessageHeadBytes and only produces strings longer than
	// MessageHeadBytes + MessageTailBytes with a tail of at most
	// MessageTailBytes. In the resulting string byte 4096 may be inside the
	// ASCII marker, so inspect the (at most three) earlier boundaries.
	headEnd := -1
	if len(*existing) > MessageHeadBytes+MessageTailBytes {
		for offset := MessageHeadBytes; offset >= MessageHeadBytes-3; offset-- {
			if transcriptIsCharBoundary(*existing, offset) && strings.HasPrefix((*existing)[offset:], markerStart) {
				headEnd = offset
				break
			}
		}
	}
	if headEnd >= 0 {
		countStart := headEnd + len(markerStart)
		suffixOffset := strings.Index((*existing)[countStart:], trimMiddleMarkerSuffix)
		if suffixOffset < 0 {
			appendUnmarked(existing, delta)
			return
		}
		countEnd := countStart + suffixOffset
		countText := (*existing)[countStart:countEnd]
		tailStart := countEnd + len(trimMiddleMarkerSuffix)
		if countText != "" && assessmentAllASCIIDigits(countText) && len(*existing)-tailStart <= MessageTailBytes {
			if previousOmitted, err := strconv.ParseUint(countText, 10, 64); err == nil {
				// The kept tail reads from the start as the text did at that
				// point, so the tail of tail and delta is the tail of the
				// whole text, and the bytes it no longer shows add to the
				// count.
				tailBuffer := (*existing)[tailStart:] + delta
				tail := trimmedTail(tailBuffer)
				newOmitted := SaturatingAddUint64(previousOmitted, uint64(len(tailBuffer)-len(tail)))
				*existing = fmt.Sprintf("%s\n[... %d%s%s",
					(*existing)[:headEnd], newOmitted, trimMiddleMarkerSuffix, tail)
				return
			}
		}
	}
	appendUnmarked(existing, delta)
}

func appendUnmarked(existing *string, delta string) {
	*existing += delta
	if len(*existing) > MessageHeadBytes+MessageTailBytes {
		*existing = TrimMiddle(*existing)
	}
}

// assessmentAllASCIIDigits is `bytes().all(is_ascii_digit)`.
func assessmentAllASCIIDigits(text string) bool {
	for index := 0; index < len(text); index++ {
		if text[index] < '0' || text[index] > '9' {
			return false
		}
	}
	return true
}

func (h *ContextHistory) userBytes() int {
	total := 0
	for _, m := range h.Messages {
		if m.Role == "user" {
			total += len(m.Text)
		}
	}
	return total
}

func (h *ContextHistory) userCount() int {
	count := 0
	for _, m := range h.Messages {
		if m.Role == "user" {
			count++
		}
	}
	return count
}

func (h *ContextHistory) assistantBytes() int {
	total := 0
	for _, m := range h.Messages {
		if m.Role == "assistant" {
			total += len(m.Text)
		}
	}
	return total
}

// evictOldestAssistant evicts the oldest assistant entry, but not the last
// entry when keepLast is set. Returns false when none remains.
func (h *ContextHistory) evictOldestAssistant(keepLast bool) bool {
	index := slices.IndexFunc(h.Messages, func(m EvidenceMessage) bool { return m.Role == "assistant" })
	if index < 0 || keepLast && index == len(h.Messages)-1 {
		return false
	}
	if index+1 == len(h.Messages) {
		h.FinalReplyOmitted = true
	}
	h.removeEntry(index)
	h.AssistantHistoryOmitted = true
	return true
}

// removeEntry removes one stored entry. All removals go through here or
// drainFront so SetAsideThrough and OpenReplies keep naming the same entries.
func (h *ContextHistory) removeEntry(i int) {
	h.dropOpenEntries(i, i+1)
	h.Messages = append(h.Messages[:i], h.Messages[i+1:]...)
	if h.SetAsideThrough != nil && i < *h.SetAsideThrough {
		fence := *h.SetAsideThrough - 1
		h.SetAsideThrough = &fence
	}
	h.checkFence()
}

func (h *ContextHistory) drainFront(end int) {
	h.dropOpenEntries(0, end)
	h.Messages = append(h.Messages[:0], h.Messages[end:]...)
	if h.SetAsideThrough != nil {
		fence := max(*h.SetAsideThrough-end, 0)
		h.SetAsideThrough = &fence
	}
	h.checkFence()
}

// dropOpenEntries forgets the open replies whose entries are
// Messages[from:to], about to be removed. Text that one of them writes later
// starts a new entry at the end.
func (h *ContextHistory) dropOpenEntries(from, to int) {
	// The open replies' entries end Messages.
	position := len(h.Messages) - h.openEntriesAfter(-1)
	replies := []OpenReply{}
	for _, r := range h.OpenReplies {
		if r.State == OpenReplyEntry {
			position++
			if position-1 >= from && position-1 < to {
				continue
			}
		}
		replies = append(replies, r)
	}
	if len(replies) != len(h.OpenReplies) {
		h.setOpenReplies(replies)
	}
}

// EndUnnamedReply forgets reply id, which has no name and will write no
// more: the relay ended its stream (MessageStream.finishMessage). Its text
// that drew nothing and its open escape go; an entry it has stays where it
// is.
func (h *ContextHistory) EndUnnamedReply(id string) {
	h.adoptLegacyReplies()
	j := slices.IndexFunc(h.OpenReplies, func(r OpenReply) bool { return r.ID == id })
	if j < 0 {
		return
	}
	replies := slices.Clone(h.OpenReplies)
	if replies[j].State == OpenReplyPending {
		replies = slices.Delete(replies, j, j+1)
	} else {
		replies[j].Escape = ""
	}
	h.setOpenReplies(replies)
}

// boundPendingReplies drops the oldest replies that drew nothing, other than
// keep, while they hold more than the entries may: MaxMessages replies and
// AssistantBytes of ids, text and escapes. They take no place in the
// evidence, but they are stored with it, and CheckpointDecode refuses an
// assessment state over 256 KiB. A reply dropped here that writes again is
// read without the escape it left open.
func (h *ContextHistory) boundPendingReplies(keep string) {
	for {
		count, bytes, oldest := 0, 0, -1
		for j, r := range h.OpenReplies {
			if r.State != OpenReplyPending {
				continue
			}
			count++
			bytes += len(r.ID) + len(r.Text) + len(r.Escape)
			if oldest < 0 && r.ID != keep {
				oldest = j
			}
		}
		if count <= MaxMessages && bytes <= AssistantBytes || oldest < 0 {
			return
		}
		h.OpenReplies = slices.Delete(h.OpenReplies, oldest, oldest+1)
	}
}

// openEntriesAfter counts the open replies after OpenReplies[j] that have
// an entry.
func (h *ContextHistory) openEntriesAfter(j int) int {
	count := 0
	for _, r := range h.OpenReplies[j+1:] {
		if r.State == OpenReplyEntry {
			count++
		}
	}
	return count
}

// checkFence is a debug assertion in Rust; it panics here.
func (h *ContextHistory) checkFence() {
	if h.SetAsideThrough != nil && *h.SetAsideThrough > len(h.Messages) {
		panic("set_aside_through points past the stored entries")
	}
}

// evictOldestExchange drops the oldest user message together with any
// assistant entries before the next user message, which answered it or an
// earlier one. The history stays complete: every user message still in it is
// whole, and the window is the newest part of the conversation, so a later
// instruction is never dropped before an earlier one. Returns false when no
// user entry remains.
func (h *ContextHistory) evictOldestExchange() bool {
	first := slices.IndexFunc(h.Messages, func(m EvidenceMessage) bool { return m.Role == "user" })
	if first < 0 {
		return false
	}
	// Without a later user message, keep the replies that follow it.
	end := first + 1
	if next := slices.IndexFunc(h.Messages[first+1:], func(m EvidenceMessage) bool { return m.Role == "user" }); next >= 0 {
		end = first + 1 + next
	}
	if slices.ContainsFunc(h.Messages[:end], func(m EvidenceMessage) bool { return m.Role == "assistant" }) {
		h.AssistantHistoryOmitted = true
	}
	h.drainFront(end)
	return true
}

// User reports whether a new human message began an exchange.
func (h *ContextHistory) User(id string, prompt []schema.ContentBlock) bool {
	return h.userWithSource(id, prompt, false)
}

// WithoutUser is a copy of the history without the entry the start of
// command id recorded, for a prompt that goes back to the queue unsent. Its
// next start records it again.
func (h *ContextHistory) WithoutUser(id string) *ContextHistory {
	copied := *h
	copied.Messages = slices.Clone(h.Messages)
	copied.OpenReplies = slices.Clone(h.OpenReplies)
	if index := slices.IndexFunc(copied.Messages, func(m EvidenceMessage) bool { return m.ID == "user:"+id }); index >= 0 {
		copied.removeEntry(index)
	}
	return &copied
}

// HandbackUser includes the parent's assignments only in handback-check
// evidence.
func (h *ContextHistory) HandbackUser(id string, prompt []schema.ContentBlock) {
	h.userWithSource(id, prompt, true)
}

func (h *ContextHistory) userWithSource(id string, prompt []schema.ContentBlock, handback bool) bool {
	h.CloseAssistant()
	var text strings.Builder
	nonText := false
	for _, block := range prompt {
		if block.Text != nil {
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(block.Text.Text)
		} else {
			nonText = true
		}
	}
	joined := text.String()
	// A prompt Mjolnir submitted is not the person's, whatever it carries.
	if !(IsUserAuthoredMessage(&id, joined) || handback && GeneratedPromptIsSubagentAssignment(id)) {
		return false
	}
	if nonText {
		h.AuthorizationComplete = false
	}
	// A prompt that draws nothing is no message from the user: it takes no
	// budget and no place in the window, as in the evidence the daemon
	// rebuilds (transcript.EvidenceFromItems).
	if VisibleTextBlank(joined) {
		return nonText
	}
	trimmed := TrimMiddle(joined)
	// The byte budget is for user text alone. When it is full, the oldest
	// exchanges give way so the current request is always present. Only a
	// message that cannot be carried whole makes the history incomplete.
	// At most MaxMessages - 1 user entries stay, so the turn's reply always
	// fits under the proxy's entry cap (#1845).
	for (h.userBytes()+len(trimmed) > UserBytes || h.userCount() >= MaxMessages-1) && h.evictOldestExchange() {
	}
	// Assistant entries make room; the wire cap counts both roles. Fewer than
	// MaxMessages - 1 user entries remain, so this always succeeds.
	for len(h.Messages) >= MaxMessages && h.evictOldestAssistant(false) {
	}
	h.Messages = append(h.Messages, EvidenceMessage{ID: "user:" + id, Role: "user", Text: trimmed})
	return true
}

// SetAsideReplies: the person set aside every stored entry. A dismissal
// belongs to a completed turn, so the open replies (throughOpen false) that
// began after it are a later turn's text and stay visible, wherever the
// latest one is among them; replies of a turn that completed while a goal
// kept them open (Completed) are set aside whole. The fence never moves
// back. An answered elicitation arrives mid-turn
// and ends the current reply (throughOpen true): the open replies are set
// aside too, and the next chunk starts a new entry. OpenAssistantID is
// unchanged, so the reply keeps one identity for the question message.
// Replies that drew nothing keep their place after the fence.
func (h *ContextHistory) SetAsideReplies(throughOpen bool) {
	h.adoptLegacyReplies()
	n := len(h.Messages)
	if throughOpen {
		fence := n
		h.SetAsideThrough = &fence
		replies := []OpenReply{}
		for _, r := range h.OpenReplies {
			if r.State == OpenReplyPending {
				// The pending reply keeps its id, as the open one does, and
				// the escape it left open, which its next text continues.
				replies = append(replies, OpenReply{ID: r.ID, Escape: r.Escape})
			}
		}
		h.setOpenReplies(replies)
		return
	}
	// The open replies' entries end Messages, in the replies' order. A
	// completed reply that drew again since comes after later ones, so the
	// completed replies' entries move ahead of the others, keeping each
	// group's order, and the fence goes between them.
	start := n - h.openEntriesAfter(-1)
	var completed, kept []EvidenceMessage
	replies := []OpenReply{}
	for _, r := range h.OpenReplies {
		switch {
		case r.State == OpenReplyPending:
			r.Completed = false
			replies = append(replies, r)
		case r.Completed:
			completed = append(completed, h.Messages[start+len(completed)+len(kept)])
		default:
			kept = append(kept, h.Messages[start+len(completed)+len(kept)])
			replies = append(replies, r)
		}
	}
	copy(h.Messages[start:], completed)
	copy(h.Messages[start+len(completed):], kept)
	fence := start + len(completed)
	if h.SetAsideThrough != nil {
		fence = max(fence, *h.SetAsideThrough)
	}
	h.SetAsideThrough = &fence
	h.setOpenReplies(replies)
	// The reply that last drew is the last entry still visible; a set-aside
	// reply is no longer the turn's reply. A reply that drew nothing stays
	// the last to write.
	setAside := func(id string) bool {
		return slices.ContainsFunc(completed, func(m EvidenceMessage) bool { return m.ID == id })
	}
	var last *string
	if len(kept) > 0 {
		last = &kept[len(kept)-1].ID
	}
	if last != nil || h.OpenAssistantID != nil && setAside(*h.OpenAssistantID) {
		h.OpenAssistantID = last
	}
	if h.LastReplyID != "" && setAside(h.LastReplyID) {
		h.LastReplyID = ""
		if last != nil {
			h.LastReplyID = *last
		}
	}
}

// CompleteTurn marks the open replies as a completed turn's while a goal
// keeps them open: text may still join them, and a dismissal of the turn's
// request sets them aside (SetAsideReplies).
func (h *ContextHistory) CompleteTurn() {
	h.adoptLegacyReplies()
	replies := slices.Clone(h.OpenReplies)
	for j := range replies {
		replies[j].Completed = true
	}
	h.setOpenReplies(replies)
}

// CloseAssistant ends the open replies: the next text starts a new entry,
// and a reply that drew nothing goes with them.
func (h *ContextHistory) CloseAssistant() {
	h.OpenAssistantID = nil
	h.LastReplyID = ""
	h.OpenReplies = nil
	h.clearLegacyPending()
}

// setOpenReplies stores a new list rather than editing the old one, which
// published copies of the history may share; empty is nil.
func (h *ContextHistory) setOpenReplies(replies []OpenReply) {
	if len(replies) == 0 {
		replies = nil
	}
	h.OpenReplies = replies
}

func (h *ContextHistory) clearLegacyPending() {
	h.PendingAssistantID, h.PendingAssistantText, h.PendingAssistantEscape = "", "", ""
}

// adoptLegacyReplies reads the open reply a build before #3072 stored: the
// open reply's entry, when it ends Messages outside the fence, and the one
// reply that drew nothing, which began after it.
func (h *ContextHistory) adoptLegacyReplies() {
	if len(h.OpenReplies) > 0 {
		return
	}
	fence := 0
	if h.SetAsideThrough != nil {
		fence = *h.SetAsideThrough
	}
	var replies []OpenReply
	if n := len(h.Messages); h.OpenAssistantID != nil && n > fence &&
		h.Messages[n-1].Role == "assistant" && h.Messages[n-1].ID == *h.OpenAssistantID {
		replies = append(replies, OpenReply{ID: *h.OpenAssistantID, State: OpenReplyEntry})
	}
	if h.PendingAssistantID != "" {
		replies = append(replies, OpenReply{ID: h.PendingAssistantID, Text: h.PendingAssistantText, Escape: h.PendingAssistantEscape})
	}
	h.clearLegacyPending()
	h.setOpenReplies(replies)
}

// WithoutWriterState is the history without the state only its writer reads:
// the open replies, the reply that wrote last (and their legacy form). The
// classifier proxy refuses
// any other member.
func (h *ContextHistory) WithoutWriterState() ContextHistory {
	view := *h
	view.OpenReplies = nil
	view.LastReplyID = ""
	view.clearLegacyPending()
	return view
}

// ReaderView is the history as readers must see it. It is stored as written
// (journal digests cover it), so this is the one place that interprets it:
//   - user messages that today's rules attribute to Mjolnir are dropped;
//   - assistant entries inside the set-aside fence and after the latest
//     genuine person message are dropped; a fence older than that message
//     drops nothing.
//
// Both positions are stored indices. The result carries no fence.
func (h *ContextHistory) ReaderView() ContextHistory {
	genuine := func(m *EvidenceMessage) bool {
		return m.Role != "user" || IsUserAuthoredMessage(&m.ID, m.Text)
	}
	fence := 0
	if h.SetAsideThrough != nil {
		fence = *h.SetAsideThrough
	}
	afterUser := 0
	for index := len(h.Messages) - 1; index >= 0; index-- {
		if m := &h.Messages[index]; m.Role == "user" && genuine(m) {
			afterUser = index + 1
			break
		}
	}
	messages := []EvidenceMessage{}
	for index := range h.Messages {
		m := &h.Messages[index]
		if genuine(m) && !(m.Role == "assistant" && index >= afterUser && index < fence) {
			messages = append(messages, *m)
		}
	}
	view := h.WithoutWriterState()
	view.Messages = messages
	view.SetAsideThrough = nil
	if h.OpenAssistantID != nil {
		open := *h.OpenAssistantID
		view.OpenAssistantID = &open
	}
	return view
}

// Assistant adds a text chunk of reply id (nil when the chunk names none)
// and reports whether it draws anything (VisibleTextBlank) once the escape
// sequence the reply's text left open continues into it (replyChunkDraws),
// and the escape the reply leaves open after it. carried is the escape the
// relay kept for the last reply to write (RelaySnapshot.ReplyEscape) when
// that is this reply; the reply's own escape, while it is listed, comes
// first.
func (h *ContextHistory) Assistant(id *string, ordinal uint64, text, carried string) (bool, string) {
	h.adoptLegacyReplies()
	// Text that names no reply continues the reply that wrote last; a
	// history stored before #3072 names only the one that drew nothing, else
	// the open one. Else it begins a new reply.
	pending := -1
	for j, r := range h.OpenReplies {
		if r.State == OpenReplyPending {
			pending = j
		}
	}
	var resolved string
	switch {
	case id != nil:
		resolved = *id
	case h.LastReplyID != "":
		resolved = h.LastReplyID
	case pending >= 0:
		resolved = h.OpenReplies[pending].ID
	case h.OpenAssistantID != nil:
		resolved = *h.OpenAssistantID
	default:
		resolved = fmt.Sprintf("agent:%d", ordinal)
	}
	h.LastReplyID = resolved
	j := slices.IndexFunc(h.OpenReplies, func(r OpenReply) bool { return r.ID == resolved })
	if j < 0 {
		h.setOpenReplies(append(slices.Clone(h.OpenReplies), OpenReply{ID: resolved}))
		j = len(h.OpenReplies) - 1
	} else {
		h.OpenReplies = slices.Clone(h.OpenReplies)
	}
	reply := &h.OpenReplies[j]
	open := reply.Escape
	if open == "" {
		open = carried
	}
	var draws bool
	draws, reply.Escape = replyChunkDraws(open, text)
	switch reply.State {
	case OpenReplyEntry:
		at := len(h.Messages) - 1 - h.openEntriesAfter(j)
		appendTrimmed(&h.Messages[at].Text, text)
		if draws {
			moveLast(h.Messages, at)
		}
	case OpenReplyPending:
		// A reply that draws nothing so far is no message yet: it takes no
		// entry, no budget and no place under MaxMessages. Text that
		// continues an escape whose start is not stored here keeps its
		// introducer, so it reads as it does in the transcript.
		if reply.Text == "" {
			text = open + text
		}
		appendTrimmed(&reply.Text, text)
		if !draws {
			open := reply.Escape
			h.boundPendingReplies(resolved)
			return false, open
		}
		h.Messages = append(h.Messages, EvidenceMessage{ID: resolved, Role: "assistant", Text: reply.Text})
		reply.Text, reply.State = "", OpenReplyEntry
	}
	open = reply.Escape
	if draws {
		// The reply that drew goes last, with its entry (moved above or
		// just added): the last entry is the turn's reply.
		moveLast(h.OpenReplies, j)
		h.FinalReplyOmitted = false
		h.OpenAssistantID = &resolved
	}
	// Oldest assistant entries give way to the byte budget and the wire cap,
	// as in the daemon's evidence: the last entry is never evicted, and user
	// entries are never evicted here. A history an earlier build stored over
	// the cap stays over it until its next user message (#1845).
	for (h.assistantBytes() > AssistantBytes || len(h.Messages) > MaxMessages) && h.evictOldestAssistant(true) {
	}
	return draws, open
}

// moveLast moves items[i] to the end, keeping the others' order.
func moveLast[T any](items []T, i int) {
	item := items[i]
	copy(items[i:], items[i+1:])
	items[len(items)-1] = item
}

// ShrinkUntil evicts the oldest assistant entries, never the final reply,
// until fits accepts the history. Returns false when nothing more can go.
func (h *ContextHistory) ShrinkUntil(fits func(*ContextHistory) bool) bool {
	for !fits(h) {
		var protected *string
		if n := len(h.Messages); n > 0 && h.Messages[n-1].Role == "assistant" {
			protected = &h.Messages[n-1].ID
		}
		index := slices.IndexFunc(h.Messages, func(m EvidenceMessage) bool {
			return m.Role == "assistant" && (protected == nil || m.ID != *protected)
		})
		if index < 0 {
			return false
		}
		h.removeEntry(index)
		h.AssistantHistoryOmitted = true
	}
	return true
}

// HasGeneratedPrompts reports whether a user message in this history is one
// that today's rules attribute to Mjolnir. Histories are stored as written
// (journal event digests cover them), so one kept by an earlier worker can
// hold a prompt a newer rule recognizes, such as another session's message.
func (h *ContextHistory) HasGeneratedPrompts() bool {
	for _, m := range h.Messages {
		if m.Role == "user" && !IsUserAuthoredMessage(&m.ID, m.Text) {
			return true
		}
	}
	return false
}

func (h *ContextHistory) Evidence() ContinuationEvidence {
	return ContinuationEvidence{
		Messages:                append([]EvidenceMessage(nil), h.Messages...),
		AssistantHistoryOmitted: h.AssistantHistoryOmitted,
	}
}

// CheckpointOpenRequest is the exact request publication and person-input
// frontier at a checkpoint cut.
type CheckpointOpenRequest struct {
	Request            *OpenRequest `json:"request"`
	PersonInputThrough uint64       `json:"person_input_through"`
}

// Checkpoint is kept at the archive boundary as JSON so canonical equality
// remains exact.
type Checkpoint struct {
	LastReplyItemID      string `json:"last_reply_item_id,omitempty"`
	LastReplyItemOrdinal uint64 `json:"last_reply_item_ordinal,omitempty"`
	LastReplyItemKnown   bool   `json:"last_reply_item_known,omitempty"`
	ReplyEscapeItem      string `json:"reply_escape_item,omitempty"`
	ReplyEscape          string `json:"reply_escape,omitempty"`

	PendingRatings   map[string]SharedSnapshot[TurnAssessment] `json:"pending_ratings,omitempty"`
	PublishedRatings map[string]MessagePosition                `json:"published_ratings,omitempty"`
	MessageStream    *MessageStream                            `json:"message_stream,omitempty"`
	OpenRequest      *CheckpointOpenRequest                    `json:"open_request,omitempty"`
	Version          uint32                                    `json:"version"`
	Context          *ContextHistory                           `json:"context"`
	Assessment       *TurnAssessment                           `json:"assessment"`
	Continuation     ContinuationState                         `json:"continuation"`
	CapacityRetry    *CapacityRetry                            `json:"capacity_retry"`
	TurnCompletion   *TurnCompletion                           `json:"turn_completion"`
}

// UnmarshalJSON refuses unknown members (serde deny_unknown_fields).
func (c *Checkpoint) UnmarshalJSON(data []byte) error {
	type plain Checkpoint
	return agentDecodeStrict(data, (*plain)(c))
}

// CheckpointDecode decodes and validates an assessment checkpoint (a decoded
// JSON value).
func CheckpointDecode(value any) (Checkpoint, error) {
	data, err := jsonvalue.Marshal(value)
	if err != nil {
		return Checkpoint{}, err
	}
	if err := agentRequireFields(data, "version", "continuation"); err != nil {
		return Checkpoint{}, err
	}
	var state Checkpoint
	if err := json.Unmarshal(data, &state); err != nil {
		return Checkpoint{}, err
	}
	if state.Version != 1 {
		return Checkpoint{}, errors.New("unsupported assessment checkpoint version")
	}
	// Each pending message has its own evidence window and budget.
	if len(data) > 256*1024 {
		active := state
		active.PendingRatings = nil
		active.PublishedRatings = nil
		active.MessageStream = nil
		if err := EnsureSerializedBudget(active, 256*1024, "assessment checkpoint"); err != nil {
			return Checkpoint{}, err
		}
		for _, rating := range state.PendingRatings {
			if err := EnsureSerializedBudget(rating, 256*1024, "pending rating"); err != nil {
				return Checkpoint{}, err
			}
		}
	}
	return state, nil
}
