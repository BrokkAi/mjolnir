// Port of mj-core/src/relay/snapshot/session.rs.
//
// Session observation helpers.

package core

import (
	"encoding/json"
	"fmt"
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

// PlanRecoveryID identifies the worker's recovery form and its durable
// intent. It is separate from the selectors reporting the actual mode.
const PlanRecoveryID = "mj-plan-recovery"

// PlanRequirement is what the next bridge must do before dispatch.
// Empty leaves the choice with the harness.
type PlanRequirement string

const (
	RestorePlan PlanRequirement = "restore"
	AskPlan     PlanRequirement = "pending"
	// Plan was unavailable before this switch could reach the bridge.
	// The same native session can continue without an exit RPC.
	AskPlanUnavailable PlanRequirement = "pending-unavailable"
)

func (p PlanRequirement) DecisionPending() bool {
	return p == AskPlan || p == AskPlanUnavailable
}

// PlanDecisionAccepted is shared by the relay and archive folds. The
// worker only publishes this answer after a confirmed retry or a waiver.
func PlanDecisionAccepted(id, action string) bool {
	return action == "accept" && strings.HasPrefix(id, PlanRecoveryID+"-")
}

func (s *RelaySnapshot) PlanDecisionPending() bool {
	return PlanRequirement(s.Config[PlanRecoveryID]).DecisionPending()
}

// SessionModeKeys are the configuration keys that hold the session's mode:
// the Mode selector and Codex's collaboration mode.
var SessionModeKeys = [...]string{"mode", "collaboration_mode"}

// ConfigurationRetirement collects the keys held by either the snapshot or
// the transcript. The transcript also holds catalogue values by option ID.
func (s *RelaySnapshot) ConfigurationRetirement(selectors ...string) RelayObservationConfigurationRetired {
	var keys []string
	add := func(key string) {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	for _, key := range selectors {
		if _, ok := s.Config[key]; ok {
			add(key)
		}
		// Every matching option, even one an exact ID match would shadow.
		for i := range s.ConfigOptions {
			if option := FindSessionConfigOption(s.ConfigOptions[i:i+1], key); option != nil {
				add(key)
				add(string(option.ID))
			}
		}
	}
	return RelayObservationConfigurationRetired{Keys: keys}
}

// RetireConfiguration deletes the retired values and the selectors that
// reported them. ConfigurationRetirement names each such selector by ID. A
// kept selector would still report its current value to the live baseline
// (transcript.MaterializedSessionFromLiveBaseline), and the next catalogue
// could inherit it.
func (s *RelaySnapshot) RetireConfiguration(keys []string) {
	for _, key := range keys {
		delete(s.Config, key)
	}
	s.ConfigOptions = slices.DeleteFunc(s.ConfigOptions, func(option acpschema.SessionConfigOption) bool {
		return slices.Contains(keys, string(option.ID))
	})
}

// IsSessionModeKey is whether key is one of SessionModeKeys.
func IsSessionModeKey(key string) bool {
	return slices.Contains(SessionModeKeys[:], key)
}

// UpdateSessionModeOption mirrors an acknowledged set_mode into the Mode
// selector. Its choices may omit the accepted mode. Other snapshots and
// journal events can still share both the slice and the previous select.
func UpdateSessionModeOption(options *[]acpschema.SessionConfigOption, modeID string) {
	option := FindSessionConfigOption(*options, "mode")
	if option == nil || option.Select == nil || string(option.Select.CurrentValue) == modeID {
		return
	}
	selected := *option.Select
	selected.CurrentValue = acpschema.SessionConfigValueId(modeID)
	*options = slices.Clone(*options)
	FindSessionConfigOption(*options, "mode").Select = &selected
}

// sessionMode is the fold's precedence rule. A confirmed selector wins even
// over a later legacy report (Claude can send a stale one after /plan).
// Older workers also left collaboration_mode in Config when the catalogue
// moved on. Only a restore seed can supply it without a catalogue.
func sessionMode(key string, options []acpschema.SessionConfigOption, outside *string) *string {
	if selected := ConfigCurrentValue(options, key); selected != nil {
		return selected
	}
	if key == "collaboration_mode" && len(options) != 0 {
		return nil
	}
	return outside
}

// OperationalSessionMode also handles snapshots folded by older workers.
// Their legacy mode list can outlive a retired selector (#3201).
func OperationalSessionMode(config map[string]string, options []acpschema.SessionConfigOption, key string) *string {
	outside := configuredMode(config, key)
	mode := sessionMode(key, options, outside)
	// A legacy set_mode could enter Plan without updating an incomplete
	// selector. Old snapshots retain no ordering evidence. Preserve Plan
	// in that ambiguity only when the selector could not toggle it.
	if key == "mode" && outside != nil && *outside == "plan" && mode != nil && *mode != "plan" &&
		!exactConfigHasPlanPair(options, key) {
		return outside
	}
	return mode
}

func configuredMode(config map[string]string, key string) *string {
	if value, ok := config[key]; ok {
		return &value
	}
	return nil
}

// A dropped selector takes its value with it. Legacy modes are no fallback: on
// the first catalogue after a fresh open they still belong to the previous
// session, and the worker reports the new session's modes next. A mode the
// catalogue never carried (Grok's unadvertised set_mode) stays.
func recordCatalogueMode(snapshot *RelaySnapshot, previous []acpschema.SessionConfigOption) {
	for _, key := range SessionModeKeys {
		if value := ConfigCurrentValue(snapshot.ConfigOptions, key); value != nil {
			snapshot.Config[key] = *value
		} else if FindSessionConfigOption(snapshot.ConfigOptions, key) == nil &&
			(key == "collaboration_mode" || FindSessionConfigOption(previous, key) != nil) {
			// collaboration_mode has no channel outside the catalogue.
			delete(snapshot.Config, key)
		}
	}
}

// ConfigInUse is the value the session uses for key, as every surface reads
// it; offered is false when the catalogue no longer offers the selector. A
// mode key reads the fold's effective mode, model and effort the
// effective pair, and any other selector the value the catalogue reports, or
// the applied value when it reports none.
func (s *RelaySnapshot) ConfigInUse(key string) (value string, offered bool) {
	if IsSessionModeKey(key) {
		mode := OperationalSessionMode(s.Config, s.ConfigOptions, key)
		if mode == nil {
			return "", false
		}
		return *mode, true
	}
	option := FindSessionConfigOption(s.ConfigOptions, key)
	if option == nil {
		return "", false
	}
	selects := func(canonical string) bool {
		found := FindSessionConfigOption(s.ConfigOptions, canonical)
		return found != nil && found.ID == option.ID
	}
	var inUse *string
	switch effective := EffectiveSessionConfigFromOperational(s.Config, s.ConfigOptions); {
	case selects("model"):
		inUse = effective.Model
	case selects("effort"):
		inUse = effective.Effort
	default:
		if current := ConfigCurrentValue(s.ConfigOptions, key); current != nil && strings.TrimSpace(*current) != "" {
			inUse = current
		} else if applied, ok := s.Config[key]; ok {
			inUse = &applied
		}
	}
	if inUse == nil {
		return "", false
	}
	return *inUse, true
}

// ModeRestatements is what a journal reader that keeps only configuration
// values needs to hold the mode this snapshot's fold resolved. The transcript
// projection replaces its values with each catalogue and ignores mode lists
// and set_mode completions, so a mode reported outside the catalogue (legacy
// session modes, Grok's unadvertised set_mode) would be lost there. before and
// after are the snapshots around observation. The result restates each mode
// key the projection would otherwise lose or miss. A mode the fold dropped
// needs no restatement: the catalogue replacement that dropped it replaced
// the projection's values too.
//
// Callers journal the result right after observation, in the same commit.
// Readers that apply the journal in pieces rely on two facts to find where
// such a group ends (RelayRestatementBoundary): an event has at most
// len(SessionModeKeys) restatements, one per key, right after it; and a mode
// ConfigurationUpdated, stated or restated, has none of its own.
func ModeRestatements(before, after *RelaySnapshot, observation RelayObservation) []RelayObservation {
	var replaced []acpschema.SessionConfigOption
	catalogue := false
	var current *string
	switch observed := observation.(type) {
	case RelayObservationSessionConfigured:
		replaced, catalogue = observed.ConfigOptions, true
	case RelayObservationSessionUpdate:
		switch {
		case observed.Update.ConfigOptionUpdate != nil:
			replaced, catalogue = observed.Update.ConfigOptionUpdate.ConfigOptions, true
		case observed.Update.CurrentModeUpdate != nil:
			mode := string(observed.Update.CurrentModeUpdate.CurrentModeID)
			current = &mode
		}
	case RelayObservationConfigurationUpdated:
		if IsSessionModeKey(observed.Key) {
			// The fold sets the stated key to the stated value and leaves
			// the other mode key alone.
			return nil
		}
	default:
	}
	var restated []RelayObservation
	for _, key := range SessionModeKeys {
		value, ok := after.Config[key]
		if !ok {
			continue
		}
		var needed bool
		if catalogue {
			// Older projections key values by option ID, not by category.
			index := slices.IndexFunc(replaced, func(option acpschema.SessionConfigOption) bool {
				return string(option.ID) == key
			})
			needed = index < 0 || replaced[index].Select == nil || string(replaced[index].Select.CurrentValue) != value
		} else if current != nil && key == "mode" {
			// Projections saved before ModeSelectorID apply the raw
			// notification until they see another catalogue.
			needed = *current != value
		} else {
			previous, had := before.Config[key]
			needed = !had || previous != value
		}
		if needed {
			restated = append(restated, RelayObservationConfigurationUpdated{Key: key, Value: value})
		}
	}
	return restated
}

// RelayEventFollowsItsPredecessor reports whether event can be a mode
// restatement (ModeRestatements): a mode ConfigurationUpdated. An event does
// not say whether the worker stated it or restated it for the event before.
func RelayEventFollowsItsPredecessor(event *RelayEvent) bool {
	updated, ok := event.Observation.(RelayObservationConfigurationUpdated)
	return ok && IsSessionModeKey(updated.Key)
}

// RelayRestatementBoundary reports whether a reader that applies events in
// pieces may end a piece just before events[index], or, when index is
// len(events), after the last event without knowing the next one. A
// projection that holds an event without the restatements the worker
// committed with it misstates the mode (#3195). By the two facts
// ModeRestatements documents, a restatement belongs to the last event before
// it that is not a mode ConfigurationUpdated, within len(SessionModeKeys)
// events. So a cut is safe before an event that cannot be a restatement, or
// after len(SessionModeKeys) mode ConfigurationUpdated events in a row,
// which end any group. A reader moving a cut to the nearest safe one moves
// it at most len(SessionModeKeys) events.
func RelayRestatementBoundary(events []RelayEvent, index int) bool {
	if index < len(events) && !RelayEventFollowsItsPredecessor(&events[index]) {
		return true
	}
	if index < len(SessionModeKeys) {
		return false
	}
	for back := 1; back <= len(SessionModeKeys); back++ {
		if !RelayEventFollowsItsPredecessor(&events[index-back]) {
			return false
		}
	}
	return true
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
	previous := s.ConfigOptions
	s.ConfigOptions = relayNonNil(slices.Clone(configOptions))
	recordCatalogueMode(s, previous)
}

// ApplySessionModesConfigured: modes is Rust's Option: nil for none.
func (s *RelaySnapshot) ApplySessionModesConfigured(modes *acpschema.SessionModeState) {
	s.Modes = modes
	var reported *string
	if modes != nil {
		current := string(modes.CurrentModeID)
		reported = &current
	}
	s.applyReportedMode(reported)
}

// A legacy report can change the mode only without a selector. Resolve
// an existing selector against the previous fold before writing anything
// so a recovered Plan survives the first report after reopening.
func (s *RelaySnapshot) applyReportedMode(reported *string) {
	if ConfigCurrentValue(s.ConfigOptions, "mode") != nil {
		reported = OperationalSessionMode(s.Config, s.ConfigOptions, "mode")
	}
	if reported != nil {
		s.ApplyConfigurationUpdated("mode", *reported)
	}
}

func (s *RelaySnapshot) ApplyConfigurationUpdated(key, value string) {
	snapshot := s

	snapshot.Config[key] = value
	if key == "mode" {
		// Keep the selector in sync even when an older worker stated
		// the accepted mode separately from the catalogue.
		UpdateSessionModeOption(&snapshot.ConfigOptions, value)
		return
	}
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
	oldEscapeItem, oldEscape := s.ReplyEscapeItem, s.ReplyEscape
	if ClosesAssistantMessage(update) {
		s.closeUnnamedReplyEscape()
	}
	if event.ReplyItem != "" {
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
		previous := snapshot.ConfigOptions
		snapshot.ConfigOptions = relayNonNil(slices.Clone(update.ConfigOptionUpdate.ConfigOptions))
		recordCatalogueMode(snapshot, previous)
	case acpschema.SessionUpdateKindCurrentModeUpdate:
		if snapshot.Modes != nil {
			modes := *snapshot.Modes
			modes.CurrentModeID = update.CurrentModeUpdate.CurrentModeID
			snapshot.Modes = &modes
		}
		reported := string(update.CurrentModeUpdate.CurrentModeID)
		snapshot.applyReportedMode(&reported)
	default:
	}

	if update.Kind == acpschema.SessionUpdateKindAgentMessageChunk && update.AgentMessageChunk != nil && !event.Quiet {
		chunk := update.AgentMessageChunk
		if chunk.Content.Kind == acpschema.ContentBlockKindText && chunk.Content.Text != nil {
			item := event.ReplyItem
			if item == "" && chunk.MessageID != nil {
				item = "agent:" + string(*chunk.MessageID)
			}
			var messageID *string
			if event.ReplyItem != "" {
				// Keep the raw provider ID for question lookup. For an
				// unnamed continuation use the original item's identity.
				id := s.MessageStream.contextID()
				messageID = &id
			} else if chunk.MessageID != nil {
				id := string(*chunk.MessageID)
				messageID = &id
			}
			text := chunk.Content.Text.Text
			// The history keeps each listed reply's open escape and decides
			// whether the chunk draws. The relay keeps the last reply's,
			// which outlives the history's open replies, as the transcript
			// joins a named reply's fragments across turns. A chunk without
			// an item and without a name is one a worker without a
			// classifier journaled before #3147: the relay decides for
			// itself, as that worker did.
			carried := ""
			if s.ReplyEscapeItem == item {
				carried = s.ReplyEscape
			}
			draws, open := replyChunkDraws(carried, text)
			if s.AssessmentContext != nil {
				editAssessmentContext(snapshot, func(context *ContextHistory) {
					historyDraws, historyOpen := context.Assistant(messageID, ordinal, text, carried)
					if item != "" {
						draws, open = historyDraws, historyOpen
					}
				})
			}
			s.ReplyEscapeItem, s.ReplyEscape = item, open
			if open == "" {
				s.ReplyEscapeItem = ""
			}
			if draws && s.Execution != RelayExecutionStateIdle {
				if event.ReplyItem != "" {
					s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = event.ReplyItem, ordinal, true
				} else if chunk.MessageID != nil {
					if s.LastReplyItemID != item || !s.LastReplyItemKnown {
						s.LastReplyItemOrdinal = ordinal
					}
					s.LastReplyItemID, s.LastReplyItemKnown = item, true
				} else {
					s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "", 0, false
				}
			}
		}
	}

	if event.ReplyItem != "" && s.Execution == RelayExecutionStateIdle {
		// Trailing chunks have no later turn-completion event.
		s.queueMessage()
	}
	return oldID != s.LastReplyItemID || oldOrdinal != s.LastReplyItemOrdinal || oldKnown != s.LastReplyItemKnown ||
		oldEscapeItem != s.ReplyEscapeItem || oldEscape != s.ReplyEscape || event.ReplyItem != "" || event.ParkWork != nil || (SessionUpdateChangesState(update) && !event.quietText()), nil
}

// replyChunkDraws says whether a text chunk of a reply draws anything
// (VisibleTextBlank) when the reply's text so far leaves escape sequence open
// open ("" when none), and which sequence the reply leaves open after it.
// The open sequence continues into the chunk, so a reply is judged the same
// however it was split into chunks.
func replyChunkDraws(open, text string) (bool, string) {
	text = open + text
	return !VisibleTextBlank(text), trailingOpenEscape(text)
}

// closeUnnamedReplyEscape ends a reply without a name: the transcript starts
// a new message for the next unnamed text, so an escape the reply left open
// does not continue into it. A named reply keeps its escape, because the
// transcript joins every fragment of one provider id.
func (s *RelaySnapshot) closeUnnamedReplyEscape() {
	if s.ReplyEscapeItem == "" {
		s.ReplyEscape = ""
	}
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
	if pending && PlanDecisionAccepted(elicitationID, action) {
		delete(snapshot.Config, PlanRecoveryID)
	}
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
