// Port of mj-core/src/relay/snapshot/mailbox.rs.
//
// Mailbox delivery helpers.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

func (s *RelaySnapshot) pendingWithLeasedEvents() []MailboxEvent {
	var leased []MailboxEvent
	if lease := s.MailboxHookLease; lease != nil {
		leased = slices.Clone(lease.Events)
	}
	return append(leased, s.PendingMailboxEvents...)
}

// MailboxAtCut captures undelivered mail and receipts with any hook lease returned.
func (s *RelaySnapshot) MailboxAtCut() CanonicalMailbox {
	return CanonicalMailbox{
		ScheduledWakes:       DeepClone(s.ScheduledWakes),
		PendingEvents:        s.pendingWithLeasedEvents(),
		DeliveredEventKeys:   maps.Clone(s.DeliveredMailboxEventKeys),
		ReleasedFinishedKeys: slices.Clone(s.ReleasedFinishedKeys),
		FinishedKeyPins:      maps.Clone(s.FinishedKeyPins),
		PromptContexts:       maps.Clone(s.MailboxPromptContexts),
	}
}

// RestoredMailbox projects archived mail onto the selected queue and delivery policy.
func (canonical *CanonicalSessionSnapshot) RestoredMailbox(keepQueue, deferMail bool) *CanonicalMailbox {
	archived := canonical.Mailbox
	if archived == nil {
		return nil
	}
	mailbox := CanonicalMailbox{
		ScheduledWakes:       DeepClone(archived.ScheduledWakes),
		DeliveredEventKeys:   maps.Clone(archived.DeliveredEventKeys),
		ReleasedFinishedKeys: slices.Clone(archived.ReleasedFinishedKeys),
		FinishedKeyPins:      maps.Clone(archived.FinishedKeyPins),
	}
	if !deferMail {
		mailbox.PendingEvents = slices.Clone(archived.PendingEvents)
	}
	input := &mailbox.QuotaInput
	if keepQueue {
		input.Steered = maps.Clone(archived.QuotaInput.Steered)
		input.FrozenPromptContexts = maps.Clone(archived.QuotaInput.FrozenPromptContexts)
		input.Claimed = maps.Clone(archived.QuotaInput.Claimed)
		mailbox.PromptContexts = maps.Clone(archived.PromptContexts)
	} else {
		for _, queued := range canonical.QueuedPrompts {
			input.Pending = append(input.Pending, archived.QuotaInput.Claimed[queued.CommandID]...)
			input.Pending = append(input.Pending, archived.QuotaInput.Steered[queued.CommandID]...)
		}
	}
	input.Pending = append(input.Pending, archived.QuotaInput.Pending...)
	if mailbox.IsEmpty() {
		return nil
	}
	return &mailbox
}

// RestoreMailbox takes ownership of a detached seed's mail in a fresh relay snapshot.
// Claimed context may name a prompt admitted later under the same command ID.
func (s *RelaySnapshot) RestoreMailbox(mailbox *CanonicalMailbox) error {
	if mailbox == nil {
		return nil
	}
	s.ScheduledWakes = mailbox.ScheduledWakes
	s.PendingMailboxEvents = mailbox.PendingEvents
	s.DeliveredMailboxEventKeys = mailbox.DeliveredEventKeys
	s.ReleasedFinishedKeys = mailbox.ReleasedFinishedKeys
	s.FinishedKeyPins = mailbox.FinishedKeyPins
	s.MailboxPromptContexts = mailbox.PromptContexts

	blocks := func(values []json.RawMessage) ([]acpschema.ContentBlock, error) {
		if values == nil {
			return nil, nil
		}
		decoded := make([]acpschema.ContentBlock, len(values))
		for i, value := range values {
			if err := json.Unmarshal(value, &decoded[i]); err != nil {
				return nil, err
			}
		}
		return decoded, nil
	}
	byCommand := func(contexts map[string][]json.RawMessage) (map[string][]acpschema.ContentBlock, error) {
		if contexts == nil {
			return nil, nil
		}
		decoded := make(map[string][]acpschema.ContentBlock, len(contexts))
		for _, id := range slices.Sorted(maps.Keys(contexts)) {
			value, err := blocks(contexts[id])
			if err != nil {
				return nil, err
			}
			decoded[id] = value
		}
		return decoded, nil
	}
	input := mailbox.QuotaInput
	s.FrozenPromptContexts = input.FrozenPromptContexts
	var err error
	if s.QuotaInterruptedInput, err = blocks(input.Pending); err != nil {
		return err
	}
	if s.SteeredPromptContexts, err = byCommand(input.Steered); err != nil {
		return err
	}
	s.QuotaPromptContexts, err = byCommand(input.Claimed)
	return err
}

func claimWakeMailboxEvents(snapshot *RelaySnapshot, events []MailboxEvent, ordinal uint64, pins []FinishedKeyPin) error {
	if FirstWakingMailboxEvent(events) == nil {
		return errors.New("mailbox wake must carry at least one waking event")
	}
	uniqueKeys := map[string]bool{}
	for _, event := range events {
		uniqueKeys[event.Key] = true
	}
	if len(uniqueKeys) != len(events) {
		return errors.New("mailbox wake repeats an event key")
	}
	for _, event := range events {
		if !slices.ContainsFunc(snapshot.PendingMailboxEvents, func(pending MailboxEvent) bool {
			return reflect.DeepEqual(pending, event)
		}) {
			return errors.New("mailbox wake carries an event that is not pending")
		}
	}
	snapshot.PendingMailboxEvents = slices.DeleteFunc(slices.Clone(snapshot.PendingMailboxEvents), func(event MailboxEvent) bool {
		return uniqueKeys[event.Key]
	})
	retainDeliveredMailboxEventKeys(snapshot, slices.Sorted(maps.Keys(uniqueKeys)), ordinal, pins)
	return nil
}

func retainDeliveredMailboxEventKeys(snapshot *RelaySnapshot, eventKeys []string, ordinal uint64, pins []FinishedKeyPin) {
	delivered := maps.Clone(snapshot.DeliveredMailboxEventKeys)
	if delivered == nil {
		delivered = map[string]uint64{}
	}
	released := releasedFinishedKeySet(snapshot.ReleasedFinishedKeys)
	for _, key := range eventKeys {
		delivered[key] = ordinal
		// A fresh delivery is pinned again.
		delete(released, key)
	}
	snapshot.DeliveredMailboxEventKeys = delivered
	if len(pins) > 0 {
		offered := make(map[string]string, len(pins))
		for _, pin := range pins {
			if pin.PinID != "" && IsSubagentFinishedKey(pin.EventKey) {
				offered[pin.EventKey] = pin.PinID
			}
		}
		if len(offered) > 0 {
			snapshot.FinishedKeyPins = maps.Clone(snapshot.FinishedKeyPins)
			if snapshot.FinishedKeyPins == nil {
				snapshot.FinishedKeyPins = map[string]string{}
			}
			for _, key := range eventKeys {
				if id := offered[key]; id != "" {
					snapshot.FinishedKeyPins[key] = id
				}
			}
		}
	}
	trimDeliveredMailboxEventKeys(snapshot, released)
}

func releasedFinishedKeySet(keys []string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

// trimDeliveredMailboxEventKeys evicts the oldest keys of the rolling window
// until it holds RelayRetryIDRetention. A child finish report key stays
// pinned outside the window until the daemon settles it
// (ApplyFinishedKeysRetired), because the daemon can enqueue the same report
// again after any number of newer events; once released, it ages out from
// its original delivery ordinal like any other key.
func trimDeliveredMailboxEventKeys(snapshot *RelaySnapshot, released map[string]struct{}) {
	delivered := snapshot.DeliveredMailboxEventKeys
	type candidate struct {
		key     string
		ordinal uint64
	}
	var rolling []candidate
	for key, ordinal := range delivered {
		if !isRetirableFinishedPin(key, snapshot.FinishedKeyPins, released) {
			rolling = append(rolling, candidate{key, ordinal})
		}
	}
	excess := len(rolling) - RelayRetryIDRetention
	if excess > 0 {
		slices.SortFunc(rolling, func(a, b candidate) int {
			if a.ordinal < b.ordinal {
				return -1
			}
			if a.ordinal > b.ordinal {
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		cloned := false
		for _, item := range rolling[:excess] {
			delete(delivered, item.key)
			if _, ok := snapshot.FinishedKeyPins[item.key]; ok {
				if !cloned {
					snapshot.FinishedKeyPins = maps.Clone(snapshot.FinishedKeyPins)
					cloned = true
				}
				delete(snapshot.FinishedKeyPins, item.key)
			}
			delete(released, item.key)
		}
	}
	var kept []string
	for key := range released {
		if _, present := delivered[key]; present {
			kept = append(kept, key)
		}
	}
	slices.Sort(kept)
	snapshot.ReleasedFinishedKeys = kept
}

// isRetirableFinishedPin is the single rule for keys pinned outside the
// rolling window. ID-less legacy and cleared receipts age out normally.
func isRetirableFinishedPin(key string, pins map[string]string, released map[string]struct{}) bool {
	if !IsSubagentFinishedKey(key) || pins[key] == "" {
		return false
	}
	_, done := released[key]
	return !done
}

// RollingDeliveredMailboxKeyCount counts every delivered key not pinned
// outside the rolling retention window.
func RollingDeliveredMailboxKeyCount(delivered map[string]uint64, pins map[string]string, releasedKeys []string) int {
	released := releasedFinishedKeySet(releasedKeys)
	count := 0
	for key := range delivered {
		if !isRetirableFinishedPin(key, pins, released) {
			count++
		}
	}
	return count
}

func (s *RelaySnapshot) isActiveFinishedPin(key, id string, released map[string]struct{}) bool {
	if s.FinishedKeyPins[key] != id || !isRetirableFinishedPin(key, s.FinishedKeyPins, released) {
		return false
	}
	_, present := s.DeliveredMailboxEventKeys[key]
	return present
}

// HasPinnedFinishedKeys reports whether any identified finish is still pinned.
func (s *RelaySnapshot) HasPinnedFinishedKeys() bool {
	released := releasedFinishedKeySet(s.ReleasedFinishedKeys)
	for key, id := range s.FinishedKeyPins {
		if s.isActiveFinishedPin(key, id, released) {
			return true
		}
	}
	return false
}

// FinishedKeyPage bounds both the response and a retirement of the whole page
// by MaxFrameBytes, including the final cursor and relay envelope.
func (s *RelaySnapshot) FinishedKeyPage(after string) ([]FinishedKeyPin, string, error) {
	pins := s.PinnedFinishedKeys()
	var page []FinishedKeyPin
	size := 0
	for _, pin := range pins {
		if pin.EventKey <= after {
			continue
		}
		encoded, err := json.Marshal(pin)
		if err != nil {
			return nil, "", err
		}
		cursor, err := json.Marshal(pin.EventKey)
		if err != nil {
			return nil, "", err
		}
		if size+len(encoded)+1+len(cursor)+RelayEventEnvelopeReserve > MaxFrameBytes {
			if len(page) == 0 {
				return nil, "", errors.New("finished pin cannot fit a relay frame")
			}
			break
		}
		size += len(encoded) + 1
		page = append(page, pin)
	}
	if len(page) == 0 {
		return nil, "", nil
	}
	return page, page[len(page)-1].EventKey, nil
}

// PinnedFinishedKeys returns identified active pins in key order.
func (s *RelaySnapshot) PinnedFinishedKeys() []FinishedKeyPin {
	released := releasedFinishedKeySet(s.ReleasedFinishedKeys)
	var pins []FinishedKeyPin
	for key, id := range s.FinishedKeyPins {
		if s.isActiveFinishedPin(key, id, released) {
			pins = append(pins, FinishedKeyPin{EventKey: key, PinID: id})
		}
	}
	slices.SortFunc(pins, func(a, b FinishedKeyPin) int { return strings.Compare(a.EventKey, b.EventKey) })
	return pins
}

// MatchingFinishedKeyPins selects the current pins named by a retirement.
func (s *RelaySnapshot) MatchingFinishedKeyPins(pins []FinishedKeyPin) []string {
	released := releasedFinishedKeySet(s.ReleasedFinishedKeys)
	seen := make(map[string]struct{}, len(pins))
	var keys []string
	for _, pin := range pins {
		if s.FinishedKeyPins[pin.EventKey] != pin.PinID || !s.isActiveFinishedPin(pin.EventKey, pin.PinID, released) {
			continue
		}
		if _, duplicate := seen[pin.EventKey]; duplicate {
			continue
		}
		seen[pin.EventKey] = struct{}{}
		keys = append(keys, pin.EventKey)
	}
	return keys
}

// FinishedKeysRetiredBatches splits keys into consecutive batches whose
// FinishedKeysRetired observation each fits RelayEventByteBudget less the
// envelope reserve. Keys are never shortened, so a long retirement becomes
// several events instead of one the journal would refuse.
func FinishedKeysRetiredBatches(keys []string) ([][]string, error) {
	empty, err := json.Marshal(RelayObservationFinishedKeysRetired{EventKeys: []string{}})
	if err != nil {
		return nil, err
	}
	budget := RelayEventByteBudget - RelayEventEnvelopeReserve - len(empty)
	var batches [][]string
	var batch []string
	size := 0
	for _, key := range keys {
		encoded, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		// One separating comma per key over-counts the first by a byte.
		cost := len(encoded) + 1
		if len(batch) > 0 && size+cost > budget {
			batches = append(batches, batch)
			batch, size = nil, 0
		}
		batch = append(batch, key)
		size += cost
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches, nil
}

// ApplyFinishedKeysRetired releases pinned finish report keys the daemon has
// settled into the rolling window. Each keeps its delivery ordinal, so it is
// deduplicated for exactly as long as an ordinary key delivered at the same
// time. Keys that are absent, already released or not finish keys are left
// alone, so a repeated retirement changes nothing.
func (s *RelaySnapshot) ApplyFinishedKeysRetired(eventKeys []string) {
	released := releasedFinishedKeySet(s.ReleasedFinishedKeys)
	changed := false
	for _, key := range eventKeys {
		_, present := s.DeliveredMailboxEventKeys[key]
		if present && isRetirableFinishedPin(key, s.FinishedKeyPins, released) {
			released[key] = struct{}{}
			changed = true
		}
	}
	if !changed {
		return
	}
	s.DeliveredMailboxEventKeys = maps.Clone(s.DeliveredMailboxEventKeys)
	trimDeliveredMailboxEventKeys(s, released)
}

// LocalMailboxLeases borrows only the running worker's reservations.
// A legacy hook lease belongs to the snapshot itself.
type LocalMailboxLeases struct {
	Hook  *MailboxHookLease
	Steer []MailboxEvent
}

// UnleasedPendingMailboxEvents is a read-only view in pending order.
func (s *RelaySnapshot) UnleasedPendingMailboxEvents(local LocalMailboxLeases) []MailboxEvent {
	if local.Steer == nil && local.Hook == nil && s.MailboxHookLease == nil {
		return s.PendingMailboxEvents
	}
	leased := map[string]bool{}
	for _, event := range local.Steer {
		leased[event.Key] = true
	}
	for _, hook := range []*MailboxHookLease{local.Hook, s.MailboxHookLease} {
		if hook != nil {
			for _, event := range hook.Events {
				leased[event.Key] = true
			}
		}
	}
	var events []MailboxEvent
	for _, event := range s.PendingMailboxEvents {
		if !leased[event.Key] {
			events = append(events, event)
		}
	}
	return events
}

// FirstWakingMailboxEvent borrows the first waking event in delivery order.
func FirstWakingMailboxEvent(events []MailboxEvent) *MailboxEvent {
	for i := range events {
		if events[i].Wake {
			return &events[i]
		}
	}
	return nil
}

// PendingMailboxPartition copies parent messages (true), other messages
// (false), or all unleased messages (nil).
func (s *RelaySnapshot) PendingMailboxPartition(local LocalMailboxLeases, parent *bool) []MailboxEvent {
	return s.pendingMailboxEventsWhere(local, func(event *MailboxEvent) bool {
		return parent == nil || event.IsParentMessage() == *parent
	})
}

func (s *RelaySnapshot) pendingMailboxEventsWhere(local LocalMailboxLeases, keep func(*MailboxEvent) bool) []MailboxEvent {
	var events []MailboxEvent
	for _, event := range s.UnleasedPendingMailboxEvents(local) {
		if keep(&event) {
			events = append(events, DeepClone(event))
		}
	}
	return events
}

// MailboxEventKeys preserves delivery order and the non-nil empty key list
// of a steering-only hook acknowledgement.
func MailboxEventKeys(events []MailboxEvent) []string {
	keys := make([]string, len(events))
	for i, event := range events {
		keys[i] = event.Key
	}
	return keys
}

func (o SteeringOperation) hookSteering() MailboxHookSteering {
	return MailboxHookSteering{CommandID: o.CommandID, ActivePromptID: o.ActivePromptID, QueuedPromptID: o.QueuedPromptID}
}

func (target MailboxHookSteering) matchesCommand(command RelayCommand) bool {
	steer, ok := command.(RelayCommandSteer)
	return ok && steer.ActivePromptID == target.ActivePromptID && steer.QueuedPromptID == target.QueuedPromptID
}

// PendingHookSteering uses the same prompt validation as the journal fold.
// Only a new offer must also wait out cancellation.
func (s *RelaySnapshot) PendingHookSteering() (MailboxHookSteering, string, bool) {
	if s.Steering == nil || !s.Steering.IsSettling() || s.TurnCancellationPending() {
		return MailboxHookSteering{}, "", false
	}
	target := s.Steering.hookSteering()
	_, text, err := hookSteeringPrompt(s, &target)
	if err != nil {
		return MailboxHookSteering{}, "", false
	}
	return target, text, true
}

// The blocks are borrowed from the queued prompt.
func hookSteeringPrompt(snapshot *RelaySnapshot, steering *MailboxHookSteering) ([]acpschema.ContentBlock, string, error) {
	operation := snapshot.Steering
	if operation == nil {
		return nil, "", errors.New("hook steer names no active steering operation")
	}
	if operation.hookSteering() != *steering || !operation.IsSettling() ||
		snapshot.ActivePrompt == nil || snapshot.ActivePrompt.CommandID != steering.ActivePromptID {
		return nil, "", errors.New("hook steer no longer matches its active turn")
	}
	dispatch, ok := snapshot.Dispatches[steering.CommandID]
	if !ok {
		return nil, "", errors.New("hook steer names an unknown command")
	}
	if dispatch.State != RelayDispatchStatePending || !steering.matchesCommand(dispatch.Command) {
		return nil, "", errors.New("hook steer command is not waiting at the tool boundary")
	}
	if len(snapshot.QueuedPrompts) == 0 {
		return nil, "", errors.New("hook steer prompt is no longer queued")
	}
	queued := snapshot.QueuedPrompts[0]
	if queued.CommandID != steering.QueuedPromptID {
		return nil, "", errors.New("hook steer prompt is not at the queue head")
	}
	var prompt []acpschema.ContentBlock
	isPrompt := false
	if target, ok := snapshot.Dispatches[queued.CommandID]; ok {
		prompt, isPrompt = RelayCommandPromptBlocks(target.Command)
	}
	if !isPrompt {
		return nil, "", errors.New("hook steer target is not a prompt")
	}
	text, ok := SteeringTextContext(prompt)
	if !ok {
		return nil, "", errors.New("hook steer prompt cannot be represented as text context")
	}
	return prompt, text, nil
}

func completeHookSteering(snapshot *RelaySnapshot, steering *MailboxHookSteering, ordinal uint64) error {
	prompt, _, err := hookSteeringPrompt(snapshot, steering)
	if err != nil {
		return err
	}
	if snapshot.SteeredPromptContexts == nil {
		snapshot.SteeredPromptContexts = map[string][]acpschema.ContentBlock{}
	}
	snapshot.SteeredPromptContexts[steering.ActivePromptID] = append(snapshot.SteeredPromptContexts[steering.ActivePromptID], prompt...)
	if !setDispatchState(snapshot, steering.CommandID, RelayDispatchStateCompleted) {
		panic("validated hook steer command disappeared")
	}
	if !updateHandled(snapshot, steering.CommandID, func(handled *HandledRelayCommand) {
		handled.TerminalOrdinal = &ordinal
		handled.Outcome = RelayCommandOutcomeSteered{QueuedCommandID: steering.QueuedPromptID}
	}) {
		return errors.New("hook steer is not in the command ledger")
	}
	operation := *snapshot.Steering
	operation.Status = SteeringStatusApplied
	operation.Message = nil
	snapshot.Steering = &operation

	queued := snapshot.QueuedPrompts[0]
	snapshot.QueuedPrompts = slices.Clone(snapshot.QueuedPrompts[1:])
	if !setDispatchState(snapshot, queued.CommandID, RelayDispatchStateCompleted) {
		return errors.New("hook steered an unknown queued prompt")
	}
	if !updateHandled(snapshot, queued.CommandID, func(handled *HandledRelayCommand) {
		handled.TerminalOrdinal = &ordinal
	}) {
		return errors.New("hook steered prompt is not in the ledger")
	}
	if snapshot.PendingPromptContext != nil && snapshot.PendingPromptContext.AttachedCommandID != nil &&
		*snapshot.PendingPromptContext.AttachedCommandID == steering.QueuedPromptID {
		snapshot.PendingPromptContext = nil
	}
	snapshot.PendingUserShellContexts = slices.DeleteFunc(slices.Clone(snapshot.PendingUserShellContexts), func(context PendingUserShellContext) bool {
		return context.AttachedCommandID != nil && *context.AttachedCommandID == steering.QueuedPromptID
	})
	return nil
}

func recordHandbackMailboxAssignments(snapshot *RelaySnapshot, events []MailboxEvent) {
	for i := range events {
		id, text, ok := events[i].HandbackAssignment()
		if !ok {
			continue
		}
		assignmentID := id
		snapshot.HandbackChecks.AssignmentID = &assignmentID
		handbackContext(snapshot).HandbackUser(id, []acpschema.ContentBlock{relayTextBlock(text)})
	}
}

func recordDelegatedMailboxInstructions(snapshot *RelaySnapshot, events []MailboxEvent) {
	for i := range events {
		if body, ok := events[i].Body.(MailboxEventBodyParentMessage); ok {
			recordDelegatedParentInstruction(snapshot, DelegatedParentInstruction{
				ID:   "parent-mailbox:" + events[i].Key,
				Kind: DelegatedParentInstructionKindParentMessage,
				Text: body.Text,
			})
		}
	}
}

// mailboxEventsEqual is Rust's Vec<MailboxEvent> equality.
func mailboxEventsEqual(left, right []MailboxEvent) bool {
	return len(left) == len(right) && (len(left) == 0 || reflect.DeepEqual(left, right))
}

func (s *RelaySnapshot) ApplyMailboxHookLeaseCreated(lease *MailboxHookLease) error {
	snapshot := s

	if snapshot.MailboxHookLease != nil {
		return errors.New("a mailbox hook lease is already active")
	}
	if strings.TrimSpace(lease.LeaseID) == "" ||
		(lease.HookEvent != "PostToolUse" && lease.HookEvent != "PostToolBatch") ||
		(len(lease.Events) == 0 && lease.Steering == nil) {
		return errors.New("mailbox hook lease is missing its ID, event, or events")
	}
	if lease.Steering != nil && lease.HookEvent != "PostToolBatch" {
		return errors.New("hook steer requires the PostToolBatch boundary")
	}
	uniqueKeys := map[string]bool{}
	for _, leased := range lease.Events {
		uniqueKeys[leased.Key] = true
	}
	if len(uniqueKeys) != len(lease.Events) {
		return errors.New("mailbox hook lease repeats an event key")
	}
	pending := snapshot.PendingMailboxEvents
	if !mailboxEventsEqual(pending, lease.Events) &&
		!(lease.HookEvent == "PostToolUse" &&
			mailboxEventsEqual(slices.DeleteFunc(slices.Clone(pending), func(event MailboxEvent) bool {
				return event.IsParentMessage()
			}), lease.Events)) {
		return errors.New("mailbox hook lease does not claim its pending partition in order")
	}
	if lease.Steering != nil {
		if _, _, err := hookSteeringPrompt(snapshot, lease.Steering); err != nil {
			return err
		}
	}
	remaining := slices.DeleteFunc(slices.Clone(snapshot.PendingMailboxEvents), func(event MailboxEvent) bool {
		return uniqueKeys[event.Key]
	})
	if len(remaining) == 0 {
		remaining = nil
	}
	snapshot.PendingMailboxEvents = remaining
	held := *lease
	snapshot.MailboxHookLease = &held

	return nil
}

func (s *RelaySnapshot) ApplyMailboxHookLeaseReturned(leaseID string) error {
	snapshot := s

	lease := snapshot.MailboxHookLease
	if lease == nil {
		return errors.New("mailbox hook lease return names no active lease")
	}
	if lease.LeaseID != leaseID {
		return errors.New("mailbox hook lease return names a different lease")
	}
	snapshot.PendingMailboxEvents = snapshot.pendingWithLeasedEvents()
	snapshot.MailboxHookLease = nil

	return nil
}

// ApplyMailboxEventsDelivered folds a recorded mailbox delivery claim.
// promptCommandID, hookEvent and leaseID are Rust's Options: nil for none.
func (s *RelaySnapshot) ApplyMailboxEventsDelivered(eventKeys []string, path MailboxDeliveryPath, promptCommandID, hookEvent *string,
	events []MailboxEvent, leaseID *string, steering *MailboxHookSteering, ordinal uint64, pins []FinishedKeyPin) error {
	snapshot := s

	if len(eventKeys) == 0 && steering == nil {
		return errors.New("mailbox delivery claim has no event keys")
	}
	uniqueKeys := map[string]bool{}
	for _, key := range eventKeys {
		uniqueKeys[key] = true
	}
	if len(uniqueKeys) != len(eventKeys) {
		return errors.New("mailbox delivery claim repeats an event key")
	}
	claimPending := func(missing string) ([]MailboxEvent, error) {
		claimed := make([]MailboxEvent, 0, len(eventKeys))
		for _, key := range eventKeys {
			index := slices.IndexFunc(snapshot.PendingMailboxEvents, func(pending MailboxEvent) bool { return pending.Key == key })
			if index < 0 {
				return nil, errors.New(missing)
			}
			claimed = append(claimed, snapshot.PendingMailboxEvents[index])
		}
		return claimed, nil
	}
	hook := ""
	if hookEvent != nil {
		hook = *hookEvent
	}
	toolBoundary := hookEvent != nil && (hook == "PostToolUse" || hook == "PostToolBatch")
	var claimed []MailboxEvent
	switch path {
	case MailboxDeliveryPathPrompt:
		if promptCommandID == nil || hookEvent != nil || leaseID != nil {
			return errors.New("prompt mailbox claim has no command ID")
		}
		commandID := *promptCommandID
		if steering != nil {
			return errors.New("prompt mailbox claim cannot complete a steer")
		}
		var err error
		if claimed, err = claimPending("prompt mailbox claim names an event that is not pending"); err != nil {
			return err
		}
		dispatch, ok := snapshot.Dispatches[commandID]
		if !ok {
			return errors.New("prompt mailbox claim names an unknown command")
		}
		if dispatch.State != RelayDispatchStatePending {
			return errors.New("prompt mailbox claim names a command that is not pending")
		}
		prompt, ok := RelayCommandPromptBlocks(dispatch.Command)
		if !ok {
			return errors.New("prompt mailbox claim names a non-prompt command")
		}
		if _, _, context := ContextCommandOf(prompt); PromptRequestsCompaction(prompt) || PromptIsSlashCommand(prompt) || context {
			return errors.New("prompt mailbox claim names a context command")
		}
		if _, owned := snapshot.MailboxPromptContexts[commandID]; owned {
			return errors.New("prompt already owns a mailbox delivery claim")
		}
		if snapshot.MailboxPromptContexts == nil {
			snapshot.MailboxPromptContexts = map[string]string{}
		}
		snapshot.MailboxPromptContexts[commandID] = RenderMailboxEvents(claimed)
	case MailboxDeliveryPathToolHook:
		switch {
		case promptCommandID == nil && toolBoundary && leaseID != nil:
			lease := snapshot.MailboxHookLease
			if lease == nil {
				return errors.New("tool-hook acknowledgement names no active lease")
			}
			leasedKeys := MailboxEventKeys(lease.Events)
			if lease.LeaseID != *leaseID || lease.HookEvent != hook ||
				!reflect.DeepEqual(lease.Steering, steering) || !slices.Equal(leasedKeys, eventKeys) {
				return errors.New("tool-hook acknowledgement does not match its active lease")
			}
			if len(eventKeys) == 0 && lease.Steering == nil {
				return errors.New("tool-hook acknowledgement has no leased delivery")
			}
			claimed = slices.Clone(lease.Events)
		// Older revision-16 journal entries claimed hook delivery directly
		// from pending. Keep them readable when upgrading.
		case promptCommandID == nil && toolBoundary:
			var err error
			if claimed, err = claimPending("legacy mailbox delivery claim names an event that is not pending"); err != nil {
				return err
			}
		default:
			return errors.New("tool-hook mailbox claim has invalid hook metadata")
		}
	case MailboxDeliveryPathSteering:
		if promptCommandID == nil || hookEvent != nil || leaseID != nil || steering != nil {
			return errors.New("steered mailbox claim requires an active prompt ID and no hook metadata")
		}
		if snapshot.ActivePrompt == nil || snapshot.ActivePrompt.CommandID != *promptCommandID {
			return errors.New("steered mailbox claim does not match the active prompt")
		}
		var err error
		if claimed, err = claimPending("steered mailbox claim names an event that is not pending"); err != nil {
			return err
		}
		if snapshot.SteeredPromptContexts == nil {
			snapshot.SteeredPromptContexts = map[string][]acpschema.ContentBlock{}
		}
		snapshot.SteeredPromptContexts[*promptCommandID] = append(
			snapshot.SteeredPromptContexts[*promptCommandID],
			relayTextBlock(RenderMailboxEvents(claimed)),
		)
	case MailboxDeliveryPathWake:
		return errors.New("wake mailbox claims are recorded by MailboxWake commands")
	default:
		return fmt.Errorf("unknown mailbox delivery path %q", path)
	}
	if len(events) > 0 && !mailboxEventsEqual(events, claimed) {
		return errors.New("mailbox delivery event details do not match the claimed events")
	}
	if leaseID != nil && !mailboxEventsEqual(events, claimed) {
		return errors.New("leased hook delivery is missing its event details")
	}
	recordHandbackMailboxAssignments(snapshot, claimed)
	// Prompt attachment is claimed only after CommandStarted, when the
	// worker is about to send the owning prompt to the harness.
	recordDelegatedMailboxInstructions(snapshot, claimed)
	if path == MailboxDeliveryPathToolHook && leaseID != nil {
		snapshot.MailboxHookLease = nil
	} else {
		snapshot.PendingMailboxEvents = slices.DeleteFunc(snapshot.PendingMailboxEvents, func(pending MailboxEvent) bool {
			return uniqueKeys[pending.Key]
		})
	}
	retainDeliveredMailboxEventKeys(snapshot, eventKeys, ordinal, pins)
	if steering != nil {
		if err := completeHookSteering(snapshot, steering, ordinal); err != nil {
			return err
		}
	}
	if path == MailboxDeliveryPathSteering {
		snapshot.NativeSessionUsed = true
		snapshot.RecordNativeUse(NativeSessionUseUsed)
	}

	s.FinalizeSteeringAndCancelling()
	if steering != nil {
		s.applyDeliveredCommandContext(steering.QueuedPromptID, false, ordinal)
	}
	if _, err := s.CompactTerminalCommands(); err != nil {
		return err
	}
	return nil
}
