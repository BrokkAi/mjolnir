package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// ParkToolName is the mj-util tool with which an agent declares that its
// session may be parked, or what the session still waits for.
const ParkToolName = "park"

// ParkQuestionText is what Mjolnir tells an agent whose session has been idle
// for the interval after which it is parked. Silence is an answer: only an
// agent that waits for something has to say so. idleMs of zero names no time.
func ParkQuestionText(idleMs uint64) string {
	idle := "a while"
	switch minutes := idleMs / 60_000; {
	case minutes == 1:
		idle = "1 minute"
	case minutes > 1:
		idle = fmt.Sprintf("%d minutes", minutes)
	}
	return "[idle session] This session has been idle for " + idle + ". Mjolnir is about to stop its processes to free memory; the conversation is kept and continues when someone sends a message. If you are waiting for anything that would be lost, such as your own timer or cron job, a background job or a sub-agent, call the mj-util `park` tool with `waiting_for` now. Otherwise no action is needed."
}

// ParkState is where a session stands between its latest turn and parking.
type ParkState string

const (
	// ParkStateWaiting: the session waits out an idle interval, after which
	// the agent is asked.
	ParkStateWaiting ParkState = "waiting"
	// ParkStateAsked: the question was accepted and its turn has not ended.
	ParkStateAsked ParkState = "asked"
	// ParkStateDone: nothing keeps the session. The agent said so, or was
	// asked and named nothing it waits for.
	ParkStateDone ParkState = "done"
)

// ParkInquiry is what the worker knows about whether its session's agent
// expects anything more to happen. The relay writer is its only owner.
//
// A real turn, the agent's own or a prompt's, starts the wait. The question
// ends it in ParkStateDone, unless the agent names what it waits for or never
// got to answer; then a new wait starts. The park tool, called in a real turn,
// moves between the wait and ParkStateDone directly.
type ParkInquiry struct {
	State ParkState `json:"state"`
	// Since is the ordinal of the event that started the present wait. The
	// question that ends the wait is named after it, so it is asked once.
	// Zero when a worker that did not record it ran the latest turn.
	Since uint64 `json:"since"`
	// WaitingFor is what the agent last said it waits for since its latest
	// real turn began.
	WaitingFor string `json:"waiting_for,omitempty"`
	// Worked is whether the running question's turn used any tool besides
	// park. It is an ordinary turn from then on.
	Worked bool `json:"worked,omitempty"`
	// Reserved is whether a reservation to park the session was granted. A
	// worker that opens such a session was started for some purpose, so the
	// wait starts again.
	Reserved bool `json:"reserved,omitempty"`
}

// ParkWork marks the event with which the park question's turn became an
// ordinary turn, and says when that turn began.
type ParkWork struct {
	CommandID       string `json:"command_id"`
	AcceptedOrdinal uint64 `json:"accepted_ordinal"`
	StartedAtMs     int64  `json:"started_at_ms"`
}

// ParkBlocker is why the agent may still expect something, so that the session
// may not be parked, or "".
func (p *ParkInquiry) ParkBlocker() string {
	switch {
	case p.State == ParkStateDone:
		return ""
	case p.State == ParkStateAsked:
		return "the agent has not answered yet whether it waits for anything"
	case p.WaitingFor != "":
		return "the agent waits for: " + p.WaitingFor
	}
	return "the agent has not been asked whether it waits for anything"
}

// UnaskedParkBlocker is why a session may not be parked after limit although
// its agent cannot be asked, because its worker is dead or about to be
// replaced, or "". The verdict is the one for Suspend, as for any park: a new
// worker takes up an armed retry or an open review at once, a parked session
// does not.
func (s *RelayOperationalState) UnaskedParkBlocker(harness HarnessKind, limit time.Duration) string {
	context := NewSuspendIdleContext(harness)
	if reasons := s.IdleFor(&context).Reasons(); len(reasons) != 0 {
		return reasons[0]
	}
	if s.ParkInquiry != nil && s.ParkInquiry.WaitingFor != "" {
		return s.ParkInquiry.ParkBlocker()
	}
	// A background job can end long after the last turn. Without a time the
	// session was already idle when its worker opened.
	if since := s.IdleSinceMs; since != nil && EpochMillis()-*since < limit.Milliseconds() {
		return "the session has not been idle for the limit"
	}
	return ""
}

// QuestionBlocker is why the park question may not be asked, or "". A nil
// inquiry is a session that never had a turn: there is nothing to ask.
func (p *ParkInquiry) QuestionBlocker() string {
	switch {
	case p == nil:
		return "the session never had a turn, so there is nothing to ask"
	case p.State == ParkStateDone:
		return "nothing keeps the session, so there is nothing to ask"
	case p.State == ParkStateAsked:
		return "the agent is being asked already"
	}
	return ""
}

// ParkQuestionCommandID is the command ID of the question that ends the wait
// that began at since (ParkInquiry.Since). The ID is deterministic, so a retry
// is the same question.
func ParkQuestionCommandID(since uint64) string {
	return GeneratedPromptParkQuestion.CommandID(since)
}

// IsParkQuestion reports whether a command ID names the park question. Every
// reader that treats the question's turn differently asks this.
func IsParkQuestion(commandID string) bool {
	_, ok := GeneratedPromptParkQuestion.Suffix(CarriedCommand(commandID))
	return ok
}

// CurrentParkInquiry is the session's inquiry, or nil when it never had a
// turn. A snapshot written before the member existed is told apart by the
// traces a turn leaves; anything that is not clearly a fresh session counts as
// one that had a turn, so the agent is asked.
func (s *RelaySnapshot) CurrentParkInquiry() *ParkInquiry {
	if s.ParkInquiry != nil {
		return s.ParkInquiry
	}
	if s.LatestPromptAcceptedOrdinal != nil || s.LastHarnessTurnStartedOrdinal != nil || s.TurnCompletion != nil ||
		s.NativeSessionUsed || s.NativeContinuityLost || s.PendingPromptContext != nil ||
		(s.AssessmentContext != nil && len(s.AssessmentContext.Messages) > 0) {
		return &ParkInquiry{State: ParkStateWaiting}
	}
	return nil
}

// QuietParkQuestion reports whether the park question is running and has done
// nothing but answer.
func (s *RelaySnapshot) QuietParkQuestion() bool {
	return s.ActivePrompt != nil && quietParkQuestion(s.ActivePrompt.CommandID, s.ParkInquiry)
}

// ParkQuestionTurn is the park question whose turn runs, or whose turn the
// harness has not settled yet, or "".
func (s *RelaySnapshot) ParkQuestionTurn() string {
	switch {
	case s.ActivePrompt != nil && IsParkQuestion(s.ActivePrompt.CommandID):
		return s.ActivePrompt.CommandID
	case s.ActivePrompt == nil && s.HarnessTurn != nil:
		return s.HarnessTurn.ParkQuestion
	}
	return ""
}

func quietParkQuestion(commandID string, inquiry *ParkInquiry) bool {
	return IsParkQuestion(commandID) && (inquiry == nil || !inquiry.Worked)
}

// beginParkWait starts a wait at ordinal: a real turn began, which forgets
// whatever was asked and declared before it.
func (s *RelaySnapshot) beginParkWait(ordinal uint64) {
	s.ParkInquiry = &ParkInquiry{State: ParkStateWaiting, Since: ordinal}
}

// parkQuestionAsked records the question as asked, when it is accepted and
// again when its turn starts: a turn of the agent's own can come between.
func (s *RelaySnapshot) parkQuestionAsked() {
	inquiry := ParkInquiry{State: ParkStateAsked}
	if current := s.CurrentParkInquiry(); current != nil {
		inquiry.Since = current.Since
	}
	s.ParkInquiry = &inquiry
}

// parkQuestionEnded records what the question's turn showed. A turn that ended
// well without naming anything means that nothing is pending. One that failed,
// was cancelled or never ran is no answer, and the agent is asked again after
// another wait.
func (s *RelaySnapshot) parkQuestionEnded(answered bool, ordinal uint64) {
	next := ParkInquiry{State: ParkStateWaiting, Since: ordinal}
	if current := s.ParkInquiry; answered && current != nil {
		next.WaitingFor = current.WaitingFor
	}
	if answered && next.WaitingFor == "" {
		next.State = ParkStateDone
	}
	s.ParkInquiry = &next
}

// parkQuestionAnswered reports whether a question's turn ended as a turn in
// which the agent had its say does.
func parkQuestionAnswered(outcome RelayCommandOutcomePrompt) bool {
	return outcome.Diagnostic == nil && ClassifyPromptCompletion(outcome.StopReason) == PromptCompletionFinished
}

// parkQuestionWorked makes the question's turn an ordinary one: it takes the
// effects an ordinary turn has when it starts, which the question's left out.
func (s *RelaySnapshot) parkQuestionWorked(work *ParkWork) {
	inquiry := ParkInquiry{State: ParkStateAsked}
	if s.ParkInquiry != nil {
		inquiry = *s.ParkInquiry
	}
	inquiry.Worked = true
	s.ParkInquiry = &inquiry
	if s.HarnessTurn != nil {
		turn := *s.HarnessTurn
		turn.ParkQuestion = ""
		s.HarnessTurn = &turn
	}
	s.beginTurnEffects(work.StartedAtMs)
}

// RecordParkAnswer records a call of the park tool: what the agent waits for,
// or "" when nothing is pending. In the question's turn it counts when the
// turn ends.
func (s *RelaySnapshot) RecordParkAnswer(waitingFor string) {
	inquiry := ParkInquiry{}
	if current := s.CurrentParkInquiry(); current != nil {
		inquiry = *current
	}
	inquiry.WaitingFor = waitingFor
	if inquiry.State != ParkStateAsked {
		inquiry.State = ParkStateDone
		if waitingFor != "" {
			inquiry.State = ParkStateWaiting
		}
	}
	s.ParkInquiry = &inquiry
}

// ReserveParking records that a reservation to park the session is granted.
func (s *RelaySnapshot) ReserveParking() {
	if s.ParkInquiry == nil || s.ParkInquiry.Reserved {
		return
	}
	inquiry := *s.ParkInquiry
	inquiry.Reserved = true
	s.ParkInquiry = &inquiry
}

// ReopenParked starts a new wait when the session was parked before this
// worker opened it.
func (s *RelaySnapshot) ReopenParked() {
	if s.ParkInquiry != nil && s.ParkInquiry.Reserved {
		s.beginParkWait(s.LatestOrdinal)
	}
}

// ParkToolCalls remembers calls that only answer one park question.
// Later updates to a call need not repeat the name of the tool.
type ParkToolCalls struct {
	question string
	calls    map[string]struct{}
}

// observe reports the next set of answer calls and whether the update
// shows the agent using a different tool.
func (known ParkToolCalls) observe(question string, update *acpschema.SessionUpdate) (ParkToolCalls, bool) {
	if known.question != question {
		known = ParkToolCalls{question: question}
	}
	var id, title string
	var rawInput json.RawMessage
	switch {
	case update.ToolCall != nil:
		id, title = string(update.ToolCall.ToolCallID), update.ToolCall.Title
		rawInput, _ = json.Marshal(update.ToolCall.RawInput)
	case update.ToolCallUpdate != nil:
		id = string(update.ToolCallUpdate.ToolCallID)
		if update.ToolCallUpdate.Title != nil {
			title = *update.ToolCallUpdate.Title
		}
		rawInput, _ = json.Marshal(update.ToolCallUpdate.RawInput)
		// An update that names no tool continues a call that was judged when
		// it began, or one from before the question.
		if title == "" {
			return known, false
		}
	default:
		return known, false
	}
	if _, recognized := known.calls[id]; recognized {
		return known, false
	}
	if IsParkAnswerCall(title, rawInput) {
		// A new answer call must not change another preparation's input.
		if known.calls == nil {
			known.calls = make(map[string]struct{})
		} else {
			known.calls = maps.Clone(known.calls)
		}
		known.calls[id] = struct{}{}
		return known, false
	}
	return known, true
}

// IsParkAnswerCall reports whether a tool call only answers the park question.
func IsParkAnswerCall(title string, rawInput json.RawMessage) bool {
	// Claude Code loads a deferred tool's definition with this tool first.
	if strings.TrimSpace(title) == "ToolSearch" {
		return true
	}
	if tool, _, ok := ParseMjolnirMCPToolTitle(title); ok {
		return tool.Server == UtilMCPServer && tool.Tool == ParkToolName
	}
	var input map[string]any
	if json.Unmarshal(rawInput, &input) != nil {
		return false
	}
	tool, ok := ProtectedMjolnirMCPInput(input)
	return ok && tool.Server == UtilMCPServer && tool.Tool == ParkToolName
}

// WithoutParkQuestion is the state as the person sees it: a park question that
// only answers is not work. It is s itself when no question runs. Whatever
// decides if the worker may be stopped, copied or given a command must read s.
func (s *RelayOperationalState) WithoutParkQuestion() *RelayOperationalState {
	if s == nil {
		return nil
	}
	active := s.ActivePrompt != nil && quietParkQuestion(s.ActivePrompt.CommandID, s.ParkInquiry) ||
		s.ActivePrompt == nil && s.HarnessTurn != nil && s.HarnessTurn.ParkQuestion
	question := func(queued QueuedRelayPrompt) bool { return IsParkQuestion(queued.CommandID) }
	if !active && !slices.ContainsFunc(s.QueuedPrompts, question) {
		return s
	}
	view := *s
	view.QueuedPrompts = slices.DeleteFunc(slices.Clone(s.QueuedPrompts), question)
	// The worker classified the truth. Without a kind the view is classified
	// from its own facts.
	view.Activity = ActivityState{}
	if active {
		view.ActivePrompt = nil
		view.HarnessTurn = nil
		view.CancellingPromptID = nil
		view.ToolsInFlight = nil
		view.ForegroundToolStartedAtMs = nil
		view.CurrentStepStartedAtMs = nil
		// Codex reports every turn of its own as native execution. The
		// question is not asked while a goal is active, so this is it.
		if view.Goal.Running() {
			execution := *view.Goal.Execution
			execution.Status = "idle"
			view.Goal.Execution = &execution
		}
		if view.Execution == RelayExecutionStateRunning {
			view.Execution = RelayExecutionStateIdle
		}
	}
	return &view
}
