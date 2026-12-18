// Port of mj-core/src/relay/snapshot/assessment.rs.
//
// Assessment and frontier helpers.

package core

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

func ValidateRelaySnapshotFrontiers(snapshot *RelaySnapshot) error {
	if snapshot.AcknowledgedThrough > snapshot.LatestOrdinal {
		return errors.New("relay acknowledgement is ahead of the event frontier")
	}
	if snapshot.RecoveryFloorOrdinal > snapshot.LatestOrdinal {
		return errors.New("relay recovery floor is ahead of the event frontier")
	}
	for _, check := range []struct{ digest, name string }{
		{snapshot.LatestDigest, "relay latest digest"},
		{snapshot.AcknowledgedDigest, "relay acknowledgement digest"},
		{snapshot.RecoveryFloorDigest, "relay recovery floor digest"},
	} {
		if err := ValidateRelayDigest(check.digest, check.name); err != nil {
			return err
		}
	}
	if (snapshot.LatestOrdinal == 0) != (snapshot.LatestDigest == RelayEventGenesisDigest) {
		return errors.New("relay latest frontier and genesis digest disagree")
	}
	if (snapshot.AcknowledgedThrough == 0) != (snapshot.AcknowledgedDigest == RelayEventGenesisDigest) {
		return errors.New("relay acknowledgement frontier and genesis digest disagree")
	}
	if (snapshot.RecoveryFloorOrdinal == 0) != (snapshot.RecoveryFloorDigest == RelayEventGenesisDigest) {
		return errors.New("relay recovery floor and genesis digest disagree")
	}
	return nil
}

// AdvanceFrontier moves the event frontier to the event just applied.
func (s *RelaySnapshot) AdvanceFrontier(ordinal uint64, digest string) {
	s.LatestOrdinal = ordinal
	s.LatestDigest = digest
}

// notificationIndex is the position of completedOrdinal in the stack's
// entries, or where it would be inserted (Rust's binary_search_by_key).
func notificationIndex(entries []NotificationStackEntry, completedOrdinal uint64) (int, bool) {
	return slices.BinarySearchFunc(entries, completedOrdinal, func(entry NotificationStackEntry, target uint64) int {
		return cmp.Compare(entry.CompletedOrdinal, target)
	})
}

func clearNotifications(snapshot *RelaySnapshot, ordinal uint64) {
	snapshot.PersonInputThrough = ordinal
	snapshot.supersedePendingInput()
	snapshot.Request = nil
	if len(snapshot.NotificationStack.Entries) > 0 {
		// A delivered update stays available for the daemon to acknowledge,
		// even if another prompt precedes its next observation.
		items := snapshot.NotificationStack.Entries
		kept := slices.DeleteFunc(slices.Clone(items), func(e NotificationStackEntry) bool {
			return e.Kind == NotificationKindNeedsInput || e.PublishedOrdinal == 0
		})
		if len(kept) != len(items) {
			snapshot.NotificationStack.Entries = kept
			snapshot.NotificationStack.Revision = ordinal
		}
	}
}

func recordNotification(snapshot *RelaySnapshot, entry NotificationStackEntry, ordinal uint64) {
	index, found := notificationIndex(snapshot.NotificationStack.Entries, entry.CompletedOrdinal)
	if found {
		current := snapshot.NotificationStack.Entries[index]
		if reflect.DeepEqual(current, entry) || (current.Kind == entry.Kind && entry.Message == EntryMessage(EntryMessageLocating{})) {
			return
		}
	}
	entries := slices.Clone(snapshot.NotificationStack.Entries)
	if found {
		entries[index] = entry
	} else {
		entries = slices.Insert(entries, index, entry)
	}
	snapshot.NotificationStack.Entries = entries
	snapshot.NotificationStack.Revision = ordinal
}

// settleQuestionTarget records the located question message, if any (target
// nil when none was found).
func settleQuestionTarget(snapshot *RelaySnapshot, completedOrdinal uint64, target *string, ordinal uint64) {
	if completedOrdinal <= snapshot.PersonInputThrough {
		return
	}
	index, found := notificationIndex(snapshot.NotificationStack.Entries, completedOrdinal)
	if found && snapshot.NotificationStack.Entries[index].Kind == NotificationKindNeedsInput {
		entry := snapshot.NotificationStack.Entries[index]
		if entry.Message != EntryMessage(EntryMessageLocating{}) {
			return
		}
		var message EntryMessage = EntryMessageNone{}
		if target != nil {
			message = EntryMessageFound{Value: *target}
		}
		entry.Message = message
		recordNotification(snapshot, entry, ordinal)
	}
	if snapshot.Request != nil && snapshot.Request.Question.CompletedOrdinal == completedOrdinal {
		request := *snapshot.Request
		request.QuestionMessage = cloneStringPtr(target)
		snapshot.Request = &request
	}
	if snapshot.Assessment != nil && snapshot.Assessment.CompletedOrdinal == completedOrdinal {
		assessment := *snapshot.Assessment
		assessment.QuestionMessage = cloneStringPtr(target)
		snapshot.Assessment = &assessment
	}
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// SeedLegacyDelegatedParentInstructions restores delivered parent
// authorization from the handback window saved by workers that did not yet
// keep a dedicated Guardian projection.
func SeedLegacyDelegatedParentInstructions(snapshot *RelaySnapshot) {
	if len(snapshot.DelegatedParentInstructions) != 0 {
		return
	}
	if snapshot.HandbackChecks.Context == nil {
		if snapshot.ManagedSubagent && snapshot.LatestPromptAcceptedOrdinal != nil {
			snapshot.DelegatedParentInstructionsOmitted = true
		}
		return
	}
	context := DeepClone(*snapshot.HandbackChecks.Context)

	// /clear reset the conversation, but kept lifetime handback assignments.
	// Only a retained receipt can prove that a legacy snapshot had a clear.
	var clearedThrough *uint64
	for _, receipt := range snapshot.HandledCommands {
		if _, cleared := receipt.Outcome.(RelayCommandOutcomeContextCleared); !cleared || receipt.TerminalOrdinal == nil {
			continue
		}
		if clearedThrough == nil || *receipt.TerminalOrdinal > *clearedThrough {
			ordinal := *receipt.TerminalOrdinal
			clearedThrough = &ordinal
		}
	}

	if !context.AuthorizationComplete {
		snapshot.DelegatedParentInstructionsOmitted = true
	}
	for _, message := range context.Messages {
		if message.Role != "user" {
			continue
		}
		rawID, ok := strings.CutPrefix(message.ID, "user:")
		if !ok {
			continue
		}
		var id string
		var kind DelegatedParentInstructionKind
		if key, parent := strings.CutPrefix(rawID, handbackParentMailboxPrefix); parent {
			if clearedThrough != nil {
				ordinal, delivered := snapshot.DeliveredMailboxEventKeys[key]
				if !delivered {
					snapshot.DelegatedParentInstructionsOmitted = true
					continue
				}
				if ordinal <= *clearedThrough {
					continue
				}
			}
			id, kind = "parent-mailbox:"+key, DelegatedParentInstructionKindParentMessage
		} else if producer, generated := GeneratedPromptOf(rawID); clearedThrough == nil && generated && producer == GeneratedPromptSubagentSpawn {
			id, kind = rawID, DelegatedParentInstructionKindSpawnBrief
		} else {
			continue
		}
		// A head/tail trim did not change the legacy completeness flag, and
		// assistant eviction does not say whether a parent entry was lost.
		if strings.Contains(message.Text, trimMiddleMarkerSuffix) {
			snapshot.DelegatedParentInstructionsOmitted = true
		}
		recordDelegatedParentInstruction(snapshot, DelegatedParentInstruction{ID: id, Kind: kind, Text: message.Text})
	}
}

func recordDelegatedParentInstruction(snapshot *RelaySnapshot, instruction DelegatedParentInstruction) {
	if slices.ContainsFunc(snapshot.DelegatedParentInstructions, func(input DelegatedParentInstruction) bool {
		return input.ID == instruction.ID
	}) {
		return
	}
	if len(instruction.ID) > UserBytes {
		snapshot.DelegatedParentInstructionsOmitted = true
		return
	}
	textBudget := UserBytes - len(instruction.ID)
	if len(instruction.Text) > textBudget {
		instruction.Text = instruction.Text[:floorCharBoundary(instruction.Text, textBudget)]
		snapshot.DelegatedParentInstructionsOmitted = true
	}
	// Published snapshots may share the old slice, so append to a copy.
	instructions := append(slices.Clone(snapshot.DelegatedParentInstructions), instruction)
	bytes, retained := 0, 0
	for index := len(instructions) - 1; index >= 0 && retained < MaxMessages; index-- {
		bytes += len(instructions[index].ID) + len(instructions[index].Text)
		if bytes > UserBytes {
			break
		}
		retained++
	}
	if removed := len(instructions) - retained; removed > 0 {
		instructions = slices.Clone(instructions[removed:])
		snapshot.DelegatedParentInstructionsOmitted = true
	}
	snapshot.DelegatedParentInstructions = instructions
}

func (s *RelaySnapshot) ApplyManagedSubagentConfigured(managed bool) {
	s.ManagedSubagent = managed
}

func (s *RelaySnapshot) ApplyWorkLivenessChanged(liveness WorkLiveness) {
	// A late recount for an older turn must not overwrite the current one.
	if s.WorkLiveness != nil && s.WorkLiveness.CompletedOrdinal == liveness.CompletedOrdinal {
		s.WorkLiveness = &liveness
	}
}

func (s *RelaySnapshot) ApplyQuestionTargetUpdated(completedOrdinal uint64, message string, ordinal uint64) {
	settleQuestionTarget(s, completedOrdinal, &message, ordinal)
}

// ApplyQuestionLocatorFinished: message is nil when the locator found none.
func (s *RelaySnapshot) ApplyQuestionLocatorFinished(completedOrdinal uint64, message *string, ordinal uint64) {
	settleQuestionTarget(s, completedOrdinal, message, ordinal)
}

func (s *RelaySnapshot) ApplyHandbackCheckStarted(assignmentID string) {
	s.HandbackChecks.Checked = insertSorted(s.HandbackChecks.Checked, assignmentID)
}

func (s *RelaySnapshot) publishDelivery(a *TurnAssessment, ordinal uint64) {
	entry := NotificationStackEntry{
		CompletedOrdinal: a.CompletedOrdinal, CompletedAtMs: a.CompletedAtMs,
		Kind: NotificationKindImportant, Message: EntryMessageNone{}, Relevance: a.Relevance,
	}
	if a.DeliveryMessage != nil {
		entry.Message = EntryMessageFound{Value: *a.DeliveryMessage}
	} else if a.Evidence == nil && s.CompletedReplyMessage != nil {
		entry.Message = EntryMessageFound{Value: *s.CompletedReplyMessage}
	}
	if a.Relevance != nil || a.Glide != nil {
		entry.PublishedOrdinal = ordinal
		if i, found := notificationIndex(s.NotificationStack.Entries, a.CompletedOrdinal); found {
			entry.PublishedOrdinal = s.NotificationStack.Entries[i].ReadOrdinal()
		}
	}
	recordNotification(s, entry, ordinal)
}

// applyRating completes an archived request. A result for a previous
// turn can never change the current action, retry, or open question.
func (s *RelaySnapshot) applyRating(a *TurnAssessment, ordinal uint64) {
	items := slices.Clone(s.PendingRatings)
	if a.Status == StatusFailed {
		for i := range items {
			if items[i].Revision == a.Revision {
				items[i] = *a
			}
		}
	} else {
		items = slices.DeleteFunc(items, func(item TurnAssessment) bool { return item.Revision == a.Revision })
		if a.Attention != nil && *a.Attention == AssessmentAttentionImportant {
			s.publishDelivery(a, ordinal)
		}
	}
	s.PendingRatings = items
}

func (s *RelaySnapshot) ApplyTurnAssessmentUpdated(assessment *TurnAssessment, ordinal uint64, recordedAtMs int64) error {
	snapshot := s

	if previous := s.PendingRating(assessment.Revision); previous != nil && previous.CompletedOrdinal == assessment.CompletedOrdinal && previous.TurnID == assessment.TurnID {
		s.applyRating(assessment, ordinal)
		return nil
	}
	current := snapshot.Assessment
	if current == nil {
		return errors.New("assessment has no completed turn")
	}
	if current.TurnID != assessment.TurnID || current.CompletedOrdinal != assessment.CompletedOrdinal || !current.Current() {
		return errors.New("assessment completion changed")
	}
	completedAtMs := current.CompletedAtMs
	retryProvider := assessment.Action != nil && *assessment.Action == AssessmentActionRetryProvider
	if retryProvider && assessment.Status == StatusScheduled {
		attempt := uint32(1)
		if retry := snapshot.CapacityRetry; retry != nil && retry.Submitted {
			attempt = saturatingAddU32(retry.Attempt, 1)
		}
		retry := NewCapacityRetry(attempt, assessment.CompletedOrdinal, recordedAtMs)
		snapshot.CapacityRetry = &retry
	} else if assessment.Action != nil && !retryProvider {
		// Only consecutive provider refusals share a retry backoff.
		snapshot.CapacityRetry = nil
	}
	if assessment.CompletedOrdinal > snapshot.PersonInputThrough {
		completed := assessment.CompletedOrdinal
		question := assessment.InferredQuestion()
		waiting := !snapshot.ManagedSubagent && question != nil
		open := snapshot.OpenRequest()
		if waiting {
			if open == nil || open.Question.CompletedOrdinal < completed {
				message := assessment.QuestionMessage
				if message == nil {
					message = snapshot.CompletedReplyMessage
				}
				snapshot.Request = &OpenRequest{Question: *question, QuestionMessage: cloneStringPtr(message)}
			}
		} else if request := snapshot.Request; request != nil &&
			request.Question.CompletedOrdinal == completed && request.Question.TurnID == assessment.TurnID {
			snapshot.Request = nil
		}

		// Alert when a session starts waiting, even for a routine question.
		// Further automatic turns while waiting need news of their own.
		// A background refresh preserves the original publication decision.
		_, published := notificationIndex(snapshot.NotificationStack.Entries, completed)
		requestAlert := waiting && (assessment.Relevance == nil || assessment.Attention == nil && (open == nil || published))
		// A form or queued command can veto automation without invalidating
		// the reply. Keep the delivered information separate from the question.
		report := assessment.Current() || assessment.Relevance != nil && assessment.Reason == "automatic_action_suppressed"
		entry := NotificationStackEntry{CompletedOrdinal: completed, CompletedAtMs: completedAtMs, Relevance: assessment.Relevance}
		switch {
		case requestAlert:
			entry.Kind, entry.Message = NotificationKindNeedsInput, EntryMessageLocating{}
			if assessment.QuestionMessage != nil {
				entry.Message = EntryMessageFound{Value: *assessment.QuestionMessage}
			}
			recordNotification(snapshot, entry, ordinal)
		case report && assessment.Attention != nil && *assessment.Attention == AssessmentAttentionImportant:
			// Only the first graded verdict publishes. Runtime refreshes
			// cannot retract or resurrect a message already read.
			if assessment.Relevance == nil && completed > snapshot.NotificationsReadThrough || assessment.Relevance != nil && current.Relevance == nil {
				snapshot.publishDelivery(assessment, ordinal)
			}
		default:
			if index, found := notificationIndex(snapshot.NotificationStack.Entries, completed); found {
				snapshot.NotificationStack.Entries = slices.Delete(slices.Clone(snapshot.NotificationStack.Entries), index, index+1)
				snapshot.NotificationStack.Revision = ordinal
			}
		}
	}
	snapshot.RetryAssessment = nil
	updated := *assessment
	updated.CompletedAtMs = completedAtMs
	snapshot.Assessment = &updated

	return nil
}

func (s *RelaySnapshot) ApplySteeringUnconfirmed(commandID, message string) error {
	steering := s.Steering
	if steering == nil {
		return errors.New("unknown steering operation")
	}
	if steering.CommandID != commandID {
		return errors.New("steering identity changed")
	}
	s.applySteeringDecision(SteeringEventDeliveryUnconfirmed{CommandID: commandID, Message: message})

	return nil
}

func (s *RelaySnapshot) ApplyGuardianReviewed(review *PriorGuardianReview) {
	known := review.ReviewID != nil && slices.ContainsFunc(s.PriorGuardianReviews, func(entry PriorGuardianReview) bool {
		return entry.ReviewID != nil && *entry.ReviewID == *review.ReviewID
	})
	if !known {
		reviews := append(s.PriorGuardianReviews, DeepClone(*review))
		excess := max(len(reviews)-MaxPriorGuardianReviews, 0)
		s.PriorGuardianReviews = slices.Clone(reviews[excess:])
	}
}

func (s *RelaySnapshot) ApplyRetryAssessmentStarted(commandID string, evidence *TurnEvidence, ordinal uint64) error {
	snapshot := s

	handled, ok := snapshot.HandledCommands[commandID]
	if !ok {
		return fmt.Errorf("retry assessment for unknown command %s", commandID)
	}
	dispatch, live := snapshot.Dispatches[commandID]
	if !(live && RelayCommandKindOf(dispatch.Command) == RelayCommandKindPrompt) &&
		!(handled.TerminalIdentity != nil && handled.TerminalIdentity.Prompt) {
		return errors.New("retry assessment requires a prompt command")
	}
	superseded := false
	for id, other := range snapshot.HandledCommands {
		otherDispatch, otherLive := snapshot.Dispatches[id]
		if other.AcceptedOrdinal > handled.AcceptedOrdinal &&
			((otherLive && cancelsCapacityRetry(otherDispatch.Command)) ||
				(other.TerminalIdentity != nil && other.TerminalIdentity.CancelsCapacityRetry)) {
			superseded = true
		}
	}
	if !superseded {
		snapshot.RetryAssessment = &RetryAssessment{
			CommandID: commandID,
			Ordinal:   ordinal,
			Evidence:  *evidence,
		}
	}

	return nil
}

func (s *RelaySnapshot) ApplyRetryAssessmentResolved(commandID string, assessmentOrdinal uint64, retryable bool, ordinal uint64, recordedAtMs int64) {
	snapshot := s

	if pending := snapshot.RetryAssessment; pending != nil &&
		pending.CommandID == commandID && pending.Ordinal == assessmentOrdinal {
		snapshot.RetryAssessment = nil
		if retryable {
			attempt := uint32(1)
			if retry := snapshot.CapacityRetry; retry != nil && retry.CommandID == commandID {
				attempt = saturatingAddU32(retry.Attempt, 1)
			}
			retry := NewCapacityRetry(attempt, ordinal, recordedAtMs)
			snapshot.CapacityRetry = &retry
		} else {
			snapshot.CapacityRetry = nil
		}
	}
}

func (s *RelaySnapshot) supersedePendingInput() {
	if a := s.Assessment; a != nil && (a.Status == StatusPending || a.Status == StatusFailed) {
		editAssessment(s, func(a *TurnAssessment) {
			a.Status = StatusSuperseded
			a.Reason = "user_or_lifecycle_action"
		})
	}
}

func (s *RelaySnapshot) supersedeAssessmentForLifecycle() {
	editAssessment(s, func(a *TurnAssessment) {
		a.Status = StatusSuperseded
		a.Reason = "turn_or_lifecycle_changed"
	})
	if s.CapacityRetry == nil || !s.CapacityRetry.Submitted {
		s.CapacityRetry = nil
	}
}

func (s *RelaySnapshot) closeAssistantContext() {
	editAssessmentContext(s, func(context *ContextHistory) { context.OpenAssistantID = nil })
}

func (s *RelaySnapshot) applyCommandStartedContext(commandID string) {
	if dispatch, ok := s.Dispatches[commandID]; ok && RelayCommandKindOf(dispatch.Command) == RelayCommandKindPrompt {
		// A withdrawn old permission may resolve after the next turn starts.
		// It must never mark that newer prompt cancelled.
		s.AssessmentQuestions = slices.DeleteFunc(s.AssessmentQuestions, func(id string) bool {
			return strings.HasPrefix(id, ToolPermissionIDPrefix)
		})
	}
	s.applyDeliveredCommandContext(commandID, true)
}

func (s *RelaySnapshot) applyDeliveredCommandContext(id string, commandStarted bool) {
	snapshot := s
	dispatch, known := snapshot.Dispatches[id]
	if wake, ok := dispatch.Command.(RelayCommandMailboxWake); known && ok && !IsRestartContinuation(id) {
		events := slices.Clone(wake.Events)
		recordHandbackMailboxAssignments(snapshot, events)
		recordDelegatedMailboxInstructions(snapshot, events)
	}
	if prompt, ok := relayDispatchPrompt(snapshot, id); ok {
		// The initial assignment can be queued before the worker records
		// that it is managed. Establish its quota frontier on dispatch.
		producer, generated := GeneratedPromptOf(id)
		if snapshot.ManagedSubagent &&
			(GeneratedPromptIsSubagentAssignment(id) || (generated && producer == GeneratedPromptQuotaRetry)) {
			beginDeliveredMessageTurn(&snapshot.Continuation, id)
		}
		if GeneratedPromptIsSubagentAssignment(id) {
			assignmentID := id
			snapshot.HandbackChecks.AssignmentID = &assignmentID
			handbackContext(snapshot)
		}
		if snapshot.HandbackChecks.Context != nil {
			snapshot.HandbackChecks.Context.HandbackUser(id, prompt)
		}
		_, isPrompt := snapshot.Dispatches[id].Command.(RelayCommandPrompt)
		if commandStarted && generated && producer == GeneratedPromptSubagentSpawn && isPrompt {
			var texts []string
			for _, block := range prompt {
				if block.Kind == acpschema.ContentBlockKindText && block.Text != nil {
					texts = append(texts, block.Text.Text)
				}
			}
			recordDelegatedParentInstruction(snapshot, DelegatedParentInstruction{
				ID:   id,
				Kind: DelegatedParentInstructionKindSpawnBrief,
				Text: strings.Join(texts, "\n"),
			})
		}
	}
	switch dispatch.Command.(type) {
	case RelayCommandHandbackReminder, RelayCommandHoldFollowUp:
	default:
		if prompt, ok := relayDispatchPrompt(snapshot, id); ok {
			editAssessmentContext(snapshot, func(context *ContextHistory) { context.User(id, prompt) })
		}
	}
}

func (s *RelaySnapshot) applyCommandQueuedAssessment(commandID string, command RelayCommand) {
	automatic := IsGeneratedPrompt(commandID) || IsQuotaGoalResume(commandID)
	switch command.(type) {
	case RelayCommandHandbackReminder, RelayCommandHoldFollowUp, RelayCommandMailboxWake:
		automatic = true
	default:
	}
	editAssessment(s, func(a *TurnAssessment) {
		_, isPrompt := RelayCommandPromptBlocks(command)
		if recovery, ok := command.(RelayCommandSetQuotaRecovery); ok {
			if a.Current() && a.Action != nil && *a.Action == AssessmentActionRecoverQuota {
				scheduled := recovery.Recovery != nil && recovery.Recovery.RetryAtMs != nil
				a.Status = StatusAssessed
				if scheduled {
					a.Status = StatusScheduled
				}
				switch {
				case scheduled:
					a.Reason = "quota_retry_scheduled"
				case recovery.Recovery != nil:
					a.Reason = "quota_deadline_unavailable"
				default:
					a.Reason = "quota_recovery_cleared"
				}
			}
			return
		}
		if automatic && (isPrompt || IsQuotaGoalResume(commandID)) {
			a.Status = StatusConsumed
			a.Reason = "automatic_action_admitted"
			return
		}
		lifecycle := false
		switch command.(type) {
		case RelayCommandClearContext, RelayCommandCancelTurnFor, RelayCommandApplyQueuedFor:
			lifecycle = true
		default:
		}
		if cancelsCapacityRetry(command) || lifecycle {
			a.Status = StatusSuperseded
			a.Reason = "user_or_lifecycle_action"
		}
	})
}

func (s *RelaySnapshot) applyPromptCompletionAssessment(commandID, stopReason string, diagnostic *TurnDiagnostic, ordinal uint64, recordedAtMs int64) {
	snapshot := s

	snapshot.CompletedReplyMessage = completedReplyMessage(snapshot)
	assessment := TurnAssessmentPending(commandID, ordinal, recordedAtMs, CompletionEvidenceBounded(stopReason, diagnostic))
	completion := ClassifyPromptCompletion(stopReason)
	if completion == PromptCompletionCancelled || completion == PromptCompletionInputRequired {
		assessment.Status = StatusSuperseded
		assessment.Reason = "explicit_handoff_or_cancellation"
	}
	if !snapshot.ManagedSubagent && completion == PromptCompletionInputRequired {
		snapshot.Request = &OpenRequest{
			Question:        InferredQuestion{TurnID: commandID, CompletedOrdinal: ordinal},
			QuestionMessage: cloneStringPtr(snapshot.CompletedReplyMessage),
		}
		var message EntryMessage = EntryMessageNone{}
		if snapshot.CompletedReplyMessage != nil {
			message = EntryMessageFound{Value: *snapshot.CompletedReplyMessage}
		}
		recordNotification(snapshot, NotificationStackEntry{CompletedOrdinal: ordinal, CompletedAtMs: recordedAtMs, Kind: NotificationKindNeedsInput, Message: message}, ordinal)
	}
	snapshot.Assessment = &assessment
	if !snapshot.Goal.Running() {
		editAssessmentContext(snapshot, func(context *ContextHistory) { context.OpenAssistantID = nil })
	}
}

func (s *RelaySnapshot) applyContextClearedAssessment(ordinal uint64) {
	snapshot := s

	context := DefaultContextHistory()
	snapshot.AssessmentContext = &context
	snapshot.TrustedUserInputs = nil
	snapshot.DelegatedParentInstructions = nil
	snapshot.DelegatedParentInstructionsOmitted = false
	snapshot.PriorGuardianReviews = nil
	snapshot.Assessment = nil
	snapshot.PendingRatings = nil
	// The conversation that held any open request is gone, so fence it like
	// person input; a fresh conversation inherits no question.
	clearNotifications(snapshot, ordinal)
	snapshot.CompletedReplyMessage = nil
}

// completedReplyMessage is the transcript id of the open assistant reply, if
// any.
func completedReplyMessage(snapshot *RelaySnapshot) *string {
	if snapshot.AssessmentContext == nil || snapshot.AssessmentContext.OpenAssistantID == nil {
		return nil
	}
	if id, ok := TranscriptStableID(*snapshot.AssessmentContext.OpenAssistantID); ok {
		return &id
	}
	return nil
}

// handbackContext is the handback instructions history, allocated on first
// use (Rust's get_or_insert_default).
func handbackContext(snapshot *RelaySnapshot) *ContextHistory {
	if snapshot.HandbackChecks.Context == nil {
		context := DefaultContextHistory()
		snapshot.HandbackChecks.Context = &context
	}
	return snapshot.HandbackChecks.Context
}

// editAssessmentContext applies edit to a private copy of the assessment
// history, when there is one; published snapshots may share the old one.
func editAssessmentContext(snapshot *RelaySnapshot, edit func(*ContextHistory)) {
	if snapshot.AssessmentContext == nil {
		return
	}
	context := *snapshot.AssessmentContext
	context.Messages = slices.Clone(context.Messages)
	edit(&context)
	snapshot.AssessmentContext = &context
}

// CaptureTurnReplies separates the messages a person received from those
// that can still require their input. Never include an earlier automatic
// turn in the suffix, even when a form hid several turns at once.
func (s *RelaySnapshot) CaptureTurnReplies(e *TurnEvidence) {
	e.Authorization = s.AuthorizationContext()
	n := s.TurnReplyCount
	if e.Authorization != nil {
		_, visible := e.Authorization.LatestExchange()
		if n > len(visible) && s.AssessmentContext.SetAsideThrough != nil {
			h := *s.AssessmentContext
			h.SetAsideThrough = nil
			all := h.ReaderView()
			_, replies := all.LatestExchange()
			e.BeforeInput = slices.Clone(replies[max(0, len(replies)-n) : len(replies)-len(visible)])
		}
		n = min(n, len(visible)+len(e.BeforeInput))
	}
	e.TurnReplyCount = &n
	if n == 0 {
		e.AssistantTextTail = ""
	}
}

// A replacement removes a turn's authority to direct the worker, never
// its outstanding rating. Usually the request is already in flight. If
// input beat even request preparation, freeze the outgoing history now.
func (s *RelaySnapshot) retainRating(a TurnAssessment) {
	if s.ManagedSubagent || a.Relevance != nil || a.Glide != nil || (a.Status != StatusPending && a.Status != StatusFailed) {
		return
	}
	if a.Evidence == nil {
		e := TurnEvidence{Phase: TurnPhaseReplied, Completion: &a.Completion}
		s.CaptureTurnReplies(&e)
		a.Evidence = &e
	}
	if a.Evidence.Authorization != nil && a.Evidence.ReplyCount() > 0 {
		s.PendingRatings = append(slices.Clone(s.PendingRatings), a)
	}
}

func (s *RelaySnapshot) PendingRating(revision uint64) *TurnAssessment {
	for i := range s.PendingRatings {
		if s.PendingRatings[i].Revision == revision {
			return &s.PendingRatings[i]
		}
	}
	return nil
}

// editAssessment applies edit to a private copy of the assessment, when
// there is one.
func editAssessment(snapshot *RelaySnapshot, edit func(*TurnAssessment)) {
	if snapshot.Assessment == nil {
		return
	}
	assessment := *snapshot.Assessment
	edit(&assessment)
	if !assessment.Current() {
		snapshot.retainRating(*snapshot.Assessment)
	}
	snapshot.Assessment = &assessment
}

// relayDispatchPrompt is the prompt the dispatched command sends, if the
// command is still dispatched and sends one.
func relayDispatchPrompt(snapshot *RelaySnapshot, commandID string) ([]acpschema.ContentBlock, bool) {
	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return nil, false
	}
	return RelayCommandPromptBlocks(dispatch.Command)
}

// insertSorted adds value to a sorted, duplicate-free slice (a Rust BTreeSet).
func insertSorted(values []string, value string) []string {
	index, found := slices.BinarySearch(values, value)
	if found {
		return values
	}
	return slices.Insert(values, index, value)
}

// removeSorted removes value from a sorted, duplicate-free slice and reports
// whether it was present.
func removeSorted(values []string, value string) ([]string, bool) {
	index, found := slices.BinarySearch(values, value)
	if !found {
		return values, false
	}
	return slices.Delete(values, index, index+1), true
}

func saturatingAddU32(value, add uint32) uint32 {
	if value > ^uint32(0)-add {
		return ^uint32(0)
	}
	return value + add
}
