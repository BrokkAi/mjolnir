// Port of mj-core/src/relay/snapshot/session.rs.
//
// Session observation helpers.

package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// ClosesAssistantMessage marks a new tool call, thought or plan. Progress
// on an existing tool can arrive in the middle of a sentence.
func ClosesAssistantMessage(update *acpschema.SessionUpdate) bool {
	return update.ToolCall != nil || update.AgentThoughtChunk != nil || update.Plan != nil
}

func SessionUpdateChangesState(update *acpschema.SessionUpdate) bool {
	switch update.Kind {
	case acpschema.SessionUpdateKindAvailableCommandsUpdate, acpschema.SessionUpdateKindConfigOptionUpdate,
		acpschema.SessionUpdateKindCurrentModeUpdate, acpschema.SessionUpdateKindSessionInfoUpdate,
		acpschema.SessionUpdateKindAgentMessageChunk:
		return true
	default:
		return false
	}
}

// quietText is whether the update is text with which the agent only answers the
// park question.
func (o *RelayObservationSessionUpdate) quietText() bool {
	return o.Quiet && o.Update.Kind == acpschema.SessionUpdateKindAgentMessageChunk
}

// recordCatalogueMode: a catalogue and a legacy CurrentModeUpdate are both
// ordered relay facts. Keep one effective value so a later recovery cut need
// not guess precedence.
func recordCatalogueMode(snapshot *RelaySnapshot) {
	if mode := ConfigCurrentValue(snapshot.ConfigOptions, "mode"); mode != nil {
		snapshot.Config["mode"] = *mode
	}
}

// ApplyNativeAgentEvent folds one native agent event and reports whether it
// changed state (everything but an Update).
func (s *RelaySnapshot) ApplyNativeAgentEvent(event NativeAgentEvent) bool {
	snapshot := s

	target := func() map[string]NativeAgent {
		if snapshot.NativeAgentReplay != nil {
			return *snapshot.NativeAgentReplay
		}
		if snapshot.NativeAgents == nil {
			snapshot.NativeAgents = map[string]NativeAgent{}
		}
		return snapshot.NativeAgents
	}
	switch event := event.(type) {
	case NativeAgentEventAvailability:
		for id, agent := range snapshot.NativeAgents {
			agent.ApplyAvailability(event.Reports, event.Complete)
			snapshot.NativeAgents[id] = agent
		}
	case NativeAgentEventSpawned:
		target()[event.SessionID] = NativeAgent{
			OwnerSessionID:  snapshot.SessionID,
			SessionID:       event.SessionID,
			ParentSessionID: cloneStringPtr(event.ParentSessionID),
			Name:            event.Name,
			Task:            event.Task,
			Capabilities:    event.Capabilities,
			State:           NativeAgentStateRunning,
		}
	case NativeAgentEventState:
		agents := target()
		if agent, ok := agents[event.SessionID]; ok {
			agent.State = event.State
			agents[event.SessionID] = agent
		}
	case NativeAgentEventReplayBegin, NativeAgentEventDisconnected:
		snapshot.NativeAgentReplay = nil
		if _, begin := event.(NativeAgentEventReplayBegin); begin {
			snapshot.NativeAgentReplay = &map[string]NativeAgent{}
		}
		for id, agent := range snapshot.NativeAgents {
			agent.InvalidateAvailability()
			if agent.State == NativeAgentStateRunning {
				agent.State = NativeAgentStateDisconnected
			}
			snapshot.NativeAgents[id] = agent
		}
	case NativeAgentEventReplayCommit:
		if replayed := snapshot.NativeAgentReplay; replayed != nil {
			snapshot.NativeAgentReplay = nil
			if snapshot.NativeAgents == nil {
				snapshot.NativeAgents = map[string]NativeAgent{}
			}
			for id, agent := range *replayed {
				agent.FinishReplay()
				snapshot.NativeAgents[id] = agent
			}
		}
	case NativeAgentEventUpdate:
	}

	_, update := event.(NativeAgentEventUpdate)
	return !update
}

// agentCapabilitiesAsRead is capabilities as a reader of their serialized form
// has them. Rust holds each capability group of AgentCapabilities by value, so
// a group the agent left out is the default group. acp-go holds them by
// pointer, writes a nil one as the default group and reads it back as a
// non-nil one. The snapshot keeps the read-back form, so that a snapshot
// reloaded from the database equals the one that was committed.
func agentCapabilitiesAsRead(capabilities acpschema.AgentCapabilities) (acpschema.AgentCapabilities, error) {
	encoded, err := json.Marshal(capabilities)
	if err != nil {
		return acpschema.AgentCapabilities{}, err
	}
	var read acpschema.AgentCapabilities
	if err := json.Unmarshal(encoded, &read); err != nil {
		return acpschema.AgentCapabilities{}, err
	}
	return read, nil
}

func (s *RelaySnapshot) ApplyAgentInitialized(capabilities acpschema.AgentCapabilities, agentInfo *acpschema.Implementation,
	runtime *RuntimeIdentity, ordinal uint64, recordedAtMs int64) error {
	snapshot := s

	read, err := agentCapabilitiesAsRead(capabilities)
	if err != nil {
		return fmt.Errorf("agent capabilities: %w", err)
	}
	snapshot.AgentCapabilities = &read
	snapshot.AgentInfo = agentInfo
	snapshot.Runtime = nil
	if runtime != nil {
		snapshot.Runtime = &RuntimeReceipt{
			Identity:     *runtime,
			EventOrdinal: ordinal,
			ObservedAtMs: recordedAtMs,
		}
	}
	return nil
}

// ApplySessionOpened: replacedUnusedNativeSessionID is Rust's Option: nil for
// none.
func (s *RelaySnapshot) ApplySessionOpened(nativeSessionID string, nativeContinuityLost, resumed bool,
	replacedUnusedNativeSessionID *string, ordinal uint64) {
	snapshot := s

	// This bridge may have opened live forms before session/open completed.
	// Bridge exit/restart retires old responders, not open.
	snapshot.Continuation.Suppressed = true
	if nativeContinuityLost {
		snapshot.Continuation.QuotaRecovery = nil
		snapshot.Continuation.QuotaSuppressed = true
		snapshot.Continuation.WithdrawnOrdinal = &ordinal
	}
	// Read this before the id is overwritten. A same-id reopen with no
	// version-1 evidence still uses the legacy sticky flag.
	sameID := snapshot.NativeSessionID != nil && *snapshot.NativeSessionID == nativeSessionID
	id := nativeSessionID
	snapshot.NativeSessionID = &id
	snapshot.NativeSessionOpenedOrdinal = &ordinal
	snapshot.RestoredNativeSessionUnused = false
	// A normal open clears the flag; only the fallback sets it.
	snapshot.NativeContinuityLost = nativeContinuityLost
	snapshot.ReplacedUnusedNativeSessionID = cloneStringPtr(replacedUnusedNativeSessionID)
	// A resumed thread was not created here, so this journal cannot show
	// everything the thread contains. Replacing it would discard native
	// history. NativeSessionUsed resets on ContextCleared and on a
	// non-resumed open of a new native session id.
	var usage NativeSessionUse
	switch evidence := snapshot.NativeUseEvidence; {
	case resumed:
		snapshot.NativeSessionUsed = true
		usage = NativeSessionUseUsed
	case evidence != nil && evidence.Version == 1 && evidence.NativeSessionID == nativeSessionID:
		usage = evidence.Usage
	case sameID && snapshot.NativeSessionUsed:
		// Legacy journals proved this same id was used before evidence
		// existed. Keep that protection.
		usage = NativeSessionUseUnknown
	default:
		// session/new created an empty identity (cross-harness Move, or the
		// native_continuity_lost replacement).
		snapshot.NativeSessionUsed = false
		usage = NativeSessionUseUnused
	}
	snapshot.RecordNativeUse(usage)
}

func (s *RelaySnapshot) ApplySessionConfigured(configOptions []acpschema.SessionConfigOption) {
	s.ConfigOptions = relayNonNil(slices.Clone(configOptions))
	recordCatalogueMode(s)
}

// ApplySessionModesConfigured: modes is Rust's Option: nil for none.
func (s *RelaySnapshot) ApplySessionModesConfigured(modes *acpschema.SessionModeState) {
	snapshot := s

	snapshot.Modes = modes
	mode := ConfigCurrentValue(snapshot.ConfigOptions, "mode")
	if mode == nil && modes != nil {
		current := string(modes.CurrentModeID)
		mode = &current
	}
	if mode != nil {
		// Initial negotiation prefers the ACP option over legacy modes, as
		// the live runtime does. Later CurrentModeUpdate is ordered.
		snapshot.Config["mode"] = *mode
	}
}

func (s *RelaySnapshot) ApplyConfigurationUpdated(key, value string) {
	snapshot := s

	snapshot.Config[key] = value
	// Keep the accepted model/effort pair coherent however the change
	// arrived. A selector Hel applied for itself has no SetConfig command to
	// fold in afterwards, and a model change can retire the effort the
	// session had stored.
	AcceptedSessionConfigRecordCompleted(snapshot.Config, key, value, snapshot.ConfigOptions)
}

// ApplySessionUpdate folds one session update and reports whether it changed
// state.
func (s *RelaySnapshot) ApplySessionUpdate(event *RelayObservationSessionUpdate, ordinal uint64, at int64) (bool, error) {
	update := &event.Update
	if event.ParkWork != nil {
		s.parkQuestionWorked(event.ParkWork)
	}
	oldID, oldOrdinal, oldKnown := s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown
	oldEscapeItem, oldEscape, oldEscapes := s.ReplyEscapeItem, s.ReplyEscape, maps.Clone(s.ReplyEscapes)
	// Every edit of the history replaces it, so a new history is a change.
	oldContext := s.AssessmentContext
	if ClosesAssistantMessage(update) {
		s.closeReplyStreams()
	}
	if event.RatingItem != "" {
		s.observeMessage(event, ordinal, at)
	}
	snapshot := s
	switch update.Kind {
	case acpschema.SessionUpdateKindSessionInfoUpdate:
		if _, err := snapshot.Goal.Apply(update); err != nil {
			return false, err
		}
	case acpschema.SessionUpdateKindAvailableCommandsUpdate:
		snapshot.AvailableCommands = relayNonNil(slices.Clone(update.AvailableCommandsUpdate.AvailableCommands))
	case acpschema.SessionUpdateKindConfigOptionUpdate:
		snapshot.ConfigOptions = relayNonNil(slices.Clone(update.ConfigOptionUpdate.ConfigOptions))
		recordCatalogueMode(snapshot)
	case acpschema.SessionUpdateKindCurrentModeUpdate:
		if snapshot.Modes != nil {
			modes := *snapshot.Modes
			modes.CurrentModeID = update.CurrentModeUpdate.CurrentModeID
			snapshot.Modes = &modes
		}
		snapshot.Config["mode"] = string(update.CurrentModeUpdate.CurrentModeID)
	default:
	}

	if update.Kind == acpschema.SessionUpdateKindAgentMessageChunk && update.AgentMessageChunk != nil && !event.Quiet {
		chunk := update.AgentMessageChunk
		if chunk.Content.Kind == acpschema.ContentBlockKindText && chunk.Content.Text != nil {
			// The reply the chunk continues, named once for the relay (item, ""
			// for a reply without a name) and the history (messageID). A rated
			// chunk has its item from the journal; keep the raw provider ID
			// for question lookup, and for an unnamed continuation the
			// original item's identity. Unrated text naming no reply
			// continues the reply the history continues; its escape is the
			// unnamed reply's unless that reply has a name.
			item := event.RatingItem
			var messageID *string
			switch {
			case event.RatingItem != "":
				id := s.MessageStream.contextID()
				messageID = &id
			case chunk.MessageID != nil:
				id := string(*chunk.MessageID)
				item, messageID = "agent:"+id, &id
			case s.AssessmentContext != nil:
				id := s.AssessmentContext.UnnamedChunkReply(ordinal)
				messageID = &id
				if !strings.HasPrefix(id, "agent:") {
					item = "agent:" + id
				}
			default:
			}
			draws := s.continueReplyText(item, chunk.Content.Text.Text)
			if draws && s.Execution != RelayExecutionStateIdle {
				if event.RatingItem != "" {
					s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = event.RatingItem, ordinal, true
				} else if chunk.MessageID != nil {
					if s.LastReplyItemID != item || !s.LastReplyItemKnown {
						s.LastReplyItemOrdinal = ordinal
					}
					s.LastReplyItemID, s.LastReplyItemKnown = item, true
				} else {
					s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "", 0, false
				}
			}
			text := chunk.Content.Text.Text
			editAssessmentContext(snapshot, func(context *ContextHistory) {
				context.Assistant(messageID, ordinal, text, draws)
			})
		}
	}

	if event.RatingItem != "" && s.Execution == RelayExecutionStateIdle {
		// Trailing chunks have no later turn-completion event.
		s.queueMessage()
	}
	return oldID != s.LastReplyItemID || oldOrdinal != s.LastReplyItemOrdinal || oldKnown != s.LastReplyItemKnown ||
		oldEscapeItem != s.ReplyEscapeItem || oldEscape != s.ReplyEscape || !maps.Equal(oldEscapes, s.ReplyEscapes) || oldContext != s.AssessmentContext || event.RatingItem != "" || event.ParkWork != nil || (SessionUpdateChangesState(update) && !event.quietText()), nil
}

// continueReplyText adds a text chunk of reply item ("" when it has no name)
// and reports whether the chunk draws anything (ReplyChunkDraws). This is
// the one decision of whether a chunk draws: the assessment history takes
// it from here.
func (s *RelaySnapshot) continueReplyText(item, text string) bool {
	s.adoptLegacyReplyEscape()
	draws, open := ReplyChunkDraws(s.ReplyEscapes[item], text)
	if open == s.ReplyEscapes[item] {
		return draws
	}
	escapes := maps.Clone(s.ReplyEscapes)
	if open == "" {
		delete(escapes, item)
	} else {
		if escapes == nil {
			escapes = map[string]string{}
		}
		escapes[item] = open
	}
	s.setReplyEscapes(escapes)
	return draws
}

// ReplyChunkDraws says whether a text chunk of a reply draws anything
// (VisibleTextBlank) when the reply's text so far leaves escape sequence open
// open ("" when none), and which sequence the reply leaves open after it.
// The open sequence continues into the chunk, so a reply is judged the same
// however it was split into chunks.
func ReplyChunkDraws(open, text string) (bool, string) {
	text = open + text
	return !VisibleTextBlank(text), trailingOpenEscape(text)
}

// closeUnnamedReplyEscape ends a reply without a name: the transcript starts
// a new message for the next unnamed text, so an escape the reply left open
// does not continue into it. A named reply keeps its escape, because the
// transcript joins every fragment of one provider id.
func (s *RelaySnapshot) closeUnnamedReplyEscape() {
	s.forgetReplyEscape("")
}

// closeReplyStreams ends the transcript's reply streams, as a tool call,
// thought, plan or turn start does: the unnamed reply's escape ends, and
// text naming no reply starts a new one.
func (s *RelaySnapshot) closeReplyStreams() {
	s.closeUnnamedReplyEscape()
	if context := s.AssessmentContext; context != nil && context.HasOpenStreams() {
		editAssessmentContext(s, (*ContextHistory).CloseStreams)
	}
}

// forgetReplyEscape ends the escape sequence reply item left open, if any.
func (s *RelaySnapshot) forgetReplyEscape(item string) {
	s.adoptLegacyReplyEscape()
	if _, ok := s.ReplyEscapes[item]; ok {
		escapes := maps.Clone(s.ReplyEscapes)
		delete(escapes, item)
		s.setReplyEscapes(escapes)
	}
}

// adoptLegacyReplyEscape moves the single escape a build before #3072
// stored into ReplyEscapes.
func (s *RelaySnapshot) adoptLegacyReplyEscape() {
	if s.ReplyEscapeItem == "" && s.ReplyEscape == "" {
		return
	}
	escapes := maps.Clone(s.ReplyEscapes)
	if escapes == nil {
		escapes = map[string]string{}
	}
	if s.ReplyEscape != "" {
		escapes[s.ReplyEscapeItem] = s.ReplyEscape
	}
	s.ReplyEscapeItem, s.ReplyEscape = "", ""
	s.setReplyEscapes(escapes)
}

// setReplyEscapes stores a new map rather than editing the old one, which a
// checkpoint being written may share; empty is nil.
func (s *RelaySnapshot) setReplyEscapes(escapes map[string]string) {
	if len(escapes) == 0 {
		escapes = nil
	}
	s.ReplyEscapes = escapes
}

func (s *RelaySnapshot) ApplyElicitationRequested(request *ElicitationRequest) {
	s.FinalizeSteeringAndCancelling()
	snapshot := s

	snapshot.AssessmentQuestions = insertSorted(snapshot.AssessmentQuestions, request.ID)
	if snapshot.PendingElicitations == nil {
		snapshot.PendingElicitations = map[string]*ElicitationRequest{}
	}
	pending := *request
	snapshot.PendingElicitations[request.ID] = &pending
}

func (s *RelaySnapshot) ApplyElicitationResolved(elicitationID, action string, reply *string, answers *[]TrustedUserAnswerField,
	permissionDecision *ManualPermissionDecision, ordinal uint64) {
	s.FinalizeSteeringAndCancelling()
	snapshot := s

	var pending bool
	snapshot.AssessmentQuestions, pending = removeSorted(snapshot.AssessmentQuestions, elicitationID)
	if pending && action == "cancel" && strings.HasPrefix(elicitationID, ToolPermissionIDPrefix) {
		// Permission Cancel and relay Cancel stop the same accepted prompt.
		// Restart recovery reads this single durable fact.
		snapshot.CancellingPromptID = nil
		if snapshot.ActivePrompt != nil {
			id := snapshot.ActivePrompt.CommandID
			snapshot.CancellingPromptID = &id
		}
	}
	pendingRequest := snapshot.PendingElicitations[elicitationID]
	delete(snapshot.PendingElicitations, elicitationID)
	if input, ok := TrustedUserInputFromElicitation(
		// Legacy bridges could reuse IDs. The ordinal distinguishes their
		// answers.
		fmt.Sprintf("elicitation:%d:%s", ordinal, elicitationID),
		elicitationID,
		pendingRequest,
		action,
		permissionDecision,
		reply,
		answers,
	); ok {
		snapshot.recordRatingReply(&input, ordinal)
		inputs := append(snapshot.TrustedUserInputs, input)
		retained := TrustedUserInputsRetainedCount(inputs)
		snapshot.TrustedUserInputs = slices.Clone(inputs[len(inputs)-retained:])
	}
	if reply != nil {
		clearNotifications(snapshot, ordinal)
		editAssessmentContext(snapshot, func(context *ContextHistory) { context.SetAsideReplies(true) })
	}
}

func (s *RelaySnapshot) ApplyElicitationsCleared() {
	s.FinalizeSteeringAndCancelling()
	snapshot := s

	snapshot.AssessmentQuestions = []string{}
	snapshot.PendingElicitations = nil
}
