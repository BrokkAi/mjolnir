// Port of mj-worker/src/relay/db/diff.rs.
//
// The relay snapshot as rows: a diff writes only the state parts and keyed
// rows that changed, and load rebuilds the snapshot from them.

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayDBPartNames are the state parts of the database, in the order the
// diff writes them.
var relayDBPartNames = []string{
	"native_session",
	"turn_controls",
	"prompt_contexts",
	"assessment_attention",
	"delegation_guardian",
	"holds",
	"command_meta",
	"mailbox_pending",
	"execution_activity",
}

// relayDBPartField is one member of a state part: the name it is stored
// under and its value in a snapshot. A part is rewritten when any of its
// values differs, as derived PartialEq compares them.
type relayDBPartField struct {
	name  string
	value func(*core.RelaySnapshot) any
}

type relayDBPart struct {
	name   string
	fields []relayDBPartField
}

// relayDBParts group every RelaySnapshot field that is neither a meta
// column nor a keyed row. Rust destructures the snapshot exhaustively, so a
// new field cannot compile without a place here; TestRelayDBPartsCoverEverySnapshotField
// holds Go to the same rule.
var relayDBParts = []relayDBPart{
	{"native_session", []relayDBPartField{
		{"native_session_id", func(s *core.RelaySnapshot) any { return s.NativeSessionID }},
		{"native_continuity_lost", func(s *core.RelaySnapshot) any { return s.NativeContinuityLost }},
		{"replaced_unused_native_session_id", func(s *core.RelaySnapshot) any { return s.ReplacedUnusedNativeSessionID }},
		{"native_session_used", func(s *core.RelaySnapshot) any { return s.NativeSessionUsed }},
		{"native_use_evidence", func(s *core.RelaySnapshot) any { return s.NativeUseEvidence }},
		{"native_session_opened_ordinal", func(s *core.RelaySnapshot) any { return s.NativeSessionOpenedOrdinal }},
		{"restored_native_session_unused", func(s *core.RelaySnapshot) any { return s.RestoredNativeSessionUnused }},
		{"agent_capabilities", func(s *core.RelaySnapshot) any { return s.AgentCapabilities }},
		{"agent_info", func(s *core.RelaySnapshot) any { return s.AgentInfo }},
		{"runtime", func(s *core.RelaySnapshot) any { return s.Runtime }},
		// Whether a native agent replay is in progress, not its contents,
		// which are keyed rows.
		{"replay_present", func(s *core.RelaySnapshot) any { return s.NativeAgentReplay != nil }},
	}},
	{"turn_controls", []relayDBPartField{
		{"turn_completion", func(s *core.RelaySnapshot) any { return s.TurnCompletion }},
		{"continuation", func(s *core.RelaySnapshot) any { return s.Continuation }},
		{"steering", func(s *core.RelaySnapshot) any { return s.Steering }},
		{"cancel_steer_receivers", func(s *core.RelaySnapshot) any { return s.CancelSteerReceivers }},
		{"operator_interrupt_id", func(s *core.RelaySnapshot) any { return s.OperatorInterruptID }},
		{"cancelling_prompt_id", func(s *core.RelaySnapshot) any { return s.CancellingPromptID }},
		{"capacity_retry", func(s *core.RelaySnapshot) any { return s.CapacityRetry }},
		{"harness_turn", func(s *core.RelaySnapshot) any { return s.HarnessTurn }},
		{"last_harness_turn_started_ordinal", func(s *core.RelaySnapshot) any { return s.LastHarnessTurnStartedOrdinal }},
		{"cancelling_harness_turn", func(s *core.RelaySnapshot) any { return s.CancellingHarnessTurn }},
		{"park_inquiry", func(s *core.RelaySnapshot) any { return s.ParkInquiry }},
	}},
	{"prompt_contexts", []relayDBPartField{
		{"active_prompt", func(s *core.RelaySnapshot) any { return s.ActivePrompt }},
		{"queued_prompts", func(s *core.RelaySnapshot) any { return s.QueuedPrompts }},
		{"pending_prompt_context", func(s *core.RelaySnapshot) any { return s.PendingPromptContext }},
		{"pending_user_shell_contexts", func(s *core.RelaySnapshot) any { return s.PendingUserShellContexts }},
		{"mailbox_prompt_contexts", func(s *core.RelaySnapshot) any { return s.MailboxPromptContexts }},
		{"quota_interrupted_input", func(s *core.RelaySnapshot) any { return s.QuotaInterruptedInput }},
		{"quota_prompt_contexts", func(s *core.RelaySnapshot) any { return s.QuotaPromptContexts }},
		{"steered_prompt_contexts", func(s *core.RelaySnapshot) any { return s.SteeredPromptContexts }},
		{"frozen_prompt_contexts", func(s *core.RelaySnapshot) any { return s.FrozenPromptContexts }},
		{"active_user_shells", func(s *core.RelaySnapshot) any { return s.ActiveUserShells }},
	}},
	{"assessment_attention", []relayDBPartField{
		{"last_reply_item_id", func(s *core.RelaySnapshot) any { return s.LastReplyItemID }},
		{"last_reply_item_ordinal", func(s *core.RelaySnapshot) any { return s.LastReplyItemOrdinal }},
		{"last_reply_item_known", func(s *core.RelaySnapshot) any { return s.LastReplyItemKnown }},
		{"reply_escape_item", func(s *core.RelaySnapshot) any { return s.ReplyEscapeItem }},
		{"reply_escape", func(s *core.RelaySnapshot) any { return s.ReplyEscape }},

		{"message_stream", func(s *core.RelaySnapshot) any { return s.MessageStream }},
		{"completed_reply_message", func(s *core.RelaySnapshot) any { return s.CompletedReplyMessage }},
		{"assessment_questions", func(s *core.RelaySnapshot) any { return s.AssessmentQuestions }},
		{"assessment", func(s *core.RelaySnapshot) any { return s.Assessment }},
		{"request", func(s *core.RelaySnapshot) any { return s.Request }},
		{"notification_stack", func(s *core.RelaySnapshot) any { return s.NotificationStack }},
		{"notifications_read_through", func(s *core.RelaySnapshot) any { return s.NotificationsReadThrough }},
		{"person_input_through", func(s *core.RelaySnapshot) any { return s.PersonInputThrough }},
		{"assessment_context", func(s *core.RelaySnapshot) any { return s.AssessmentContext }},
		{"retry_assessment", func(s *core.RelaySnapshot) any { return s.RetryAssessment }},
	}},
	{"delegation_guardian", []relayDBPartField{
		{"review_open", func(s *core.RelaySnapshot) any { return s.ReviewOpen }},
		{"recorded_handbacks", func(s *core.RelaySnapshot) any { return s.RecordedHandbacks }},
		{"locally_reported_finishes", func(s *core.RelaySnapshot) any { return s.LocallyReportedFinishes }},
		{"managed_subagent", func(s *core.RelaySnapshot) any { return s.ManagedSubagent }},
		{"work_liveness", func(s *core.RelaySnapshot) any { return s.WorkLiveness }},
		{"harness_turn_work", func(s *core.RelaySnapshot) any { return s.HarnessTurnWork }},
		{"handback_checks", func(s *core.RelaySnapshot) any { return s.HandbackChecks }},
		{"trusted_user_inputs", func(s *core.RelaySnapshot) any { return s.TrustedUserInputs }},
		{"delegated_parent_instructions", func(s *core.RelaySnapshot) any { return s.DelegatedParentInstructions }},
		{"delegated_parent_instructions_omitted", func(s *core.RelaySnapshot) any { return s.DelegatedParentInstructionsOmitted }},
		{"prior_guardian_reviews", func(s *core.RelaySnapshot) any { return s.PriorGuardianReviews }},
		{"goal", func(s *core.RelaySnapshot) any { return s.Goal }},
	}},
	{"holds", []relayDBPartField{
		{"checkpoint_barrier", func(s *core.RelaySnapshot) any { return s.CheckpointBarrier }},
		{"checkpoint_ready_through", func(s *core.RelaySnapshot) any { return s.CheckpointReadyThrough }},
		{"checkpoint_ready_digest", func(s *core.RelaySnapshot) any { return s.CheckpointReadyDigest }},
		{"in_place_move_hold", func(s *core.RelaySnapshot) any { return s.InPlaceMoveHold }},
	}},
	{"command_meta", []relayDBPartField{
		{"format_version", func(s *core.RelaySnapshot) any { return s.FormatVersion }},
		{"command_retention", func(s *core.RelaySnapshot) any { return s.CommandRetention }},
		{"initial_command_ids", func(s *core.RelaySnapshot) any { return s.InitialCommandIDs }},
		{"legacy_command_retention", func(s *core.RelaySnapshot) any { return s.LegacyCommandRetention }},
		{"command_ledger_seal", func(s *core.RelaySnapshot) any { return s.CommandLedgerSeal }},
		{"retained_command_receipts", func(s *core.RelaySnapshot) any { return s.RetainedCommandReceipts }},
		{"cancelled_command_admissions", func(s *core.RelaySnapshot) any { return s.CancelledCommandAdmissions }},
		{"mailbox_hook_lease", func(s *core.RelaySnapshot) any { return s.MailboxHookLease }},
	}},
	{"mailbox_pending", []relayDBPartField{
		{"scheduled_wakes", func(s *core.RelaySnapshot) any { return s.ScheduledWakes }},
		{"pending_mailbox_events", func(s *core.RelaySnapshot) any { return s.PendingMailboxEvents }},
		{"released_finished_keys", func(s *core.RelaySnapshot) any { return s.ReleasedFinishedKeys }},
		{"finished_key_pins", func(s *core.RelaySnapshot) any { return s.FinishedKeyPins }},
	}},
	{"execution_activity", []relayDBPartField{
		{"latest_prompt_accepted_ordinal", func(s *core.RelaySnapshot) any { return s.LatestPromptAcceptedOrdinal }},
		{"activity_turn_started_at_ms", func(s *core.RelaySnapshot) any { return s.ActivityTurnStartedAtMs }},
		{"idle_since_ms", func(s *core.RelaySnapshot) any { return s.IdleSinceMs }},
		{"activity_was_idle", func(s *core.RelaySnapshot) any { return s.ActivityWasIdle }},
		{"execution", func(s *core.RelaySnapshot) any { return s.Execution }},
		{"config_options", func(s *core.RelaySnapshot) any { return s.ConfigOptions }},
		{"modes", func(s *core.RelaySnapshot) any { return s.Modes }},
		{"available_commands", func(s *core.RelaySnapshot) any { return s.AvailableCommands }},
		{"config", func(s *core.RelaySnapshot) any { return s.Config }},
		{"accepted_launch", func(s *core.RelaySnapshot) any { return s.AcceptedLaunch }},
	}},
}

// relayDBOtherFields are the snapshot fields no state part holds: the meta
// columns and the keyed rows.
var relayDBOtherFields = []string{
	"store_id", "session_id", "latest_ordinal", "latest_digest", "acknowledged_through",
	"acknowledged_digest", "recovery_floor_ordinal", "recovery_floor_digest",
	"handled_commands", "dispatches", "native_agents", "native_agent_replay",
	"pending_elicitations", "delivered_mailbox_event_keys", "pending_ratings", "published_ratings",
}

// relayDBEncodeField is serde_json::to_value of one snapshot field on its own,
// which writes a Vec or map as [] or {} however it is empty. SerdeJSON makes a
// nil slice or map empty only inside a struct, array, slice or map, so the
// field is encoded as the one element of a slice and the brackets dropped.
// A nil pointer (an Option) still writes null.
func relayDBEncodeField(value any) ([]byte, error) {
	if value == nil {
		return []byte("null"), nil
	}
	holder := reflect.MakeSlice(reflect.SliceOf(reflect.TypeOf(value)), 1, 1)
	holder.Index(0).Set(reflect.ValueOf(value))
	encoded, err := core.SerdeJSON(holder.Interface())
	if err != nil {
		return nil, err
	}
	return encoded[1 : len(encoded)-1], nil
}

// relaySnapshotDiff is what a snapshot diff wrote.
type relaySnapshotDiff struct {
	// frontierOnly: only latest_ordinal/latest_digest/acknowledged_through/
	// acknowledged_digest and pure deletions of deletedCommands in commands
	// changed. Otherwise at least one other snapshot field, state part, or
	// collection entry changed.
	frontierOnly    bool
	deletedCommands []string
}

// relayPairSyncResult is what syncing a keyed table of pairs wrote.
type relayPairSyncResult struct {
	upserted bool
	deleted  []string
}

func relayDBWritePart(tx relayDBExecer, part *relayDBPart, snapshot *core.RelaySnapshot, onlyFrontier *bool) error {
	*onlyFrontier = false
	var payload strings.Builder
	payload.WriteByte('{')
	for index, field := range part.fields {
		if index > 0 {
			payload.WriteByte(',')
		}
		encoded, err := relayDBEncodeField(field.value(snapshot))
		if err != nil {
			return err
		}
		fmt.Fprintf(&payload, "%q:%s", field.name, encoded)
	}
	payload.WriteByte('}')
	_, err := tx.Exec("INSERT OR REPLACE INTO state_parts(part,payload_json) VALUES(?1,?2)", part.name, payload.String())
	return err
}

// relayDBPersistSnapshotDiff writes what differs between prev (nil for an
// empty database) and next.
func relayDBPersistSnapshotDiff(tx relayDBExecer, prev *core.RelaySnapshot, next *core.RelaySnapshot) (relaySnapshotDiff, error) {
	onlyFrontier := prev != nil
	if prev != nil && (!core.ValueEqual(prev.StoreID, next.StoreID) ||
		prev.SessionID != next.SessionID ||
		prev.RecoveryFloorOrdinal != next.RecoveryFloorOrdinal ||
		prev.RecoveryFloorDigest != next.RecoveryFloorDigest) {
		onlyFrontier = false
	}
	if prev == nil || !core.ValueEqual(prev.StoreID, next.StoreID) ||
		prev.SessionID != next.SessionID ||
		prev.LatestOrdinal != next.LatestOrdinal ||
		prev.LatestDigest != next.LatestDigest ||
		prev.AcknowledgedThrough != next.AcknowledgedThrough ||
		prev.AcknowledgedDigest != next.AcknowledgedDigest ||
		prev.RecoveryFloorOrdinal != next.RecoveryFloorOrdinal ||
		prev.RecoveryFloorDigest != next.RecoveryFloorDigest {
		if _, err := tx.Exec("UPDATE meta SET store_id=?1, session_id=?2, latest_ordinal=?3, latest_digest=?4, acknowledged_through=?5, acknowledged_digest=?6, recovery_floor_ordinal=?7, recovery_floor_digest=?8 WHERE id=1",
			next.StoreID, next.SessionID, next.LatestOrdinal, next.LatestDigest, next.AcknowledgedThrough,
			next.AcknowledgedDigest, next.RecoveryFloorOrdinal, next.RecoveryFloorDigest); err != nil {
			return relaySnapshotDiff{}, err
		}
	}
	for index := range relayDBParts {
		part := &relayDBParts[index]
		changed := prev == nil
		for _, field := range part.fields {
			if changed {
				break
			}
			changed = !core.ValueEqual(field.value(prev), field.value(next))
		}
		if changed {
			if err := relayDBWritePart(tx, part, next, &onlyFrontier); err != nil {
				return relaySnapshotDiff{}, err
			}
		}
	}
	var oldPending map[string]core.SharedSnapshot[core.TurnAssessment]
	var oldPublished map[string]core.MessagePosition
	var oldCommands map[string]core.HandledRelayCommand
	var oldDispatches map[string]core.RelayDispatchRecord
	var oldAgents map[string]core.NativeAgent
	var oldReplay *map[string]core.NativeAgent
	var oldElicitations map[string]*core.ElicitationRequest
	var oldDelivered map[string]uint64
	if prev != nil {
		oldPending, oldPublished = prev.PendingRatings, prev.PublishedRatings
		oldCommands, oldDispatches = prev.HandledCommands, prev.Dispatches
		oldAgents, oldReplay = prev.NativeAgents, prev.NativeAgentReplay
		oldElicitations, oldDelivered = prev.PendingElicitations, prev.DeliveredMailboxEventKeys
	}
	ratings, err := relayDBSyncPairs(tx, relayDBKeyedTable{"message_ratings", "message_id", "pending_json", "published_json"},
		oldPending, next.PendingRatings, oldPublished, next.PublishedRatings)
	if err != nil {
		return relaySnapshotDiff{}, err
	}
	if ratings.upserted || len(ratings.deleted) != 0 {
		onlyFrontier = false
	}
	commands, err := relayDBSyncPairs(tx, relayDBKeyedTable{"commands", "command_id", "handled_json", "dispatch_json"},
		oldCommands, next.HandledCommands, oldDispatches, next.Dispatches)
	if err != nil {
		return relaySnapshotDiff{}, err
	}
	if commands.upserted {
		onlyFrontier = false
	}
	var replay map[string]core.NativeAgent
	if next.NativeAgentReplay != nil {
		replay = *next.NativeAgentReplay
	}
	var oldReplayMap map[string]core.NativeAgent
	if oldReplay != nil {
		oldReplayMap = *oldReplay
	}
	agents, err := relayDBSyncPairs(tx, relayDBKeyedTable{"native_agents", "agent_id", "agent_json", "replay_json"},
		oldAgents, next.NativeAgents, oldReplayMap, replay)
	if err != nil {
		return relaySnapshotDiff{}, err
	}
	if agents.upserted || len(agents.deleted) != 0 {
		onlyFrontier = false
	}
	elicitationsChanged, err := relayDBSyncElicitations(tx, oldElicitations, next.PendingElicitations)
	if err != nil {
		return relaySnapshotDiff{}, err
	}
	if elicitationsChanged {
		onlyFrontier = false
	}
	deliveredChanged, err := relayDBSyncDelivered(tx, oldDelivered, next.DeliveredMailboxEventKeys)
	if err != nil {
		return relaySnapshotDiff{}, err
	}
	if deliveredChanged {
		onlyFrontier = false
	}
	if onlyFrontier {
		return relaySnapshotDiff{frontierOnly: true, deletedCommands: commands.deleted}, nil
	}
	return relaySnapshotDiff{}, nil
}

// relayDBKeyedTable names a table of rows keyed by an ID, with two JSON
// columns that change independently.
type relayDBKeyedTable struct {
	table, keyColumn, aColumn, bColumn string
}

func relayDBSortedKeys[A, B any](maps ...any) []string {
	keys := map[string]struct{}{}
	for _, candidate := range maps {
		switch typed := candidate.(type) {
		case map[string]A:
			for key := range typed {
				keys[key] = struct{}{}
			}
		case map[string]B:
			for key := range typed {
				keys[key] = struct{}{}
			}
		}
	}
	sorted := make([]string, 0, len(keys))
	for key := range keys {
		sorted = append(sorted, key)
	}
	slices.Sort(sorted)
	return sorted
}

// relayDBEncodeOptional is serde_json::to_string of a value that may be
// absent: NULL for an absent one.
func relayDBEncodeOptional[T any](values map[string]T, key string) (*string, error) {
	value, ok := values[key]
	if !ok {
		return nil, nil
	}
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	return &text, nil
}

// relayDBChanged is `old.get(key) != new.get(key)` over Options.
func relayDBChanged[T any](old, next map[string]T, key string) bool {
	oldValue, hadOld := old[key]
	newValue, hasNew := next[key]
	if !hadOld || !hasNew {
		return hadOld != hasNew
	}
	// Snapshot clones share immutable values. Avoid comparing all of a
	// pending message's evidence on every unrelated journal append.
	if shared, ok := any(oldValue).(interface{ PtrEq(T) bool }); ok && shared.PtrEq(newValue) {
		return false
	}
	return !core.ValueEqual(oldValue, newValue)
}

// relayDBSyncPairs brings the table's rows to the new maps, writing only the
// column whose value changed so the other is never serialized.
func relayDBSyncPairs[A, B any](tx relayDBExecer, table relayDBKeyedTable, oldA, newA map[string]A, oldB, newB map[string]B) (relayPairSyncResult, error) {
	var result relayPairSyncResult
	for _, key := range relayDBSortedKeys[A, B](oldA, oldB, newA, newB) {
		_, hasA := newA[key]
		_, hasB := newB[key]
		changedA := relayDBChanged(oldA, newA, key)
		changedB := relayDBChanged(oldB, newB, key)
		if !changedA && !changedB {
			continue
		}
		_, hadA := oldA[key]
		_, hadB := oldB[key]
		switch {
		case !hasA && !hasB:
			if _, err := tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE %s=?1", table.table, table.keyColumn), key); err != nil {
				return relayPairSyncResult{}, err
			}
			result.deleted = append(result.deleted, key)
		case !hadA && !hadB:
			result.upserted = true
			a, err := relayDBEncodeOptional(newA, key)
			if err != nil {
				return relayPairSyncResult{}, err
			}
			b, err := relayDBEncodeOptional(newB, key)
			if err != nil {
				return relayPairSyncResult{}, err
			}
			if _, err := tx.Exec(fmt.Sprintf("INSERT INTO %s(%s,%s,%s) VALUES(?1,?2,?3)", table.table, table.keyColumn, table.aColumn, table.bColumn), key, a, b); err != nil {
				return relayPairSyncResult{}, err
			}
		case !changedA:
			result.upserted = true
			b, err := relayDBEncodeOptional(newB, key)
			if err != nil {
				return relayPairSyncResult{}, err
			}
			if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s=?2 WHERE %s=?1", table.table, table.bColumn, table.keyColumn), key, b); err != nil {
				return relayPairSyncResult{}, err
			}
		case !changedB:
			result.upserted = true
			a, err := relayDBEncodeOptional(newA, key)
			if err != nil {
				return relayPairSyncResult{}, err
			}
			if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s=?2 WHERE %s=?1", table.table, table.aColumn, table.keyColumn), key, a); err != nil {
				return relayPairSyncResult{}, err
			}
		default:
			result.upserted = true
			a, err := relayDBEncodeOptional(newA, key)
			if err != nil {
				return relayPairSyncResult{}, err
			}
			b, err := relayDBEncodeOptional(newB, key)
			if err != nil {
				return relayPairSyncResult{}, err
			}
			if _, err := tx.Exec(fmt.Sprintf("INSERT OR REPLACE INTO %s(%s,%s,%s) VALUES(?1,?2,?3)", table.table, table.keyColumn, table.aColumn, table.bColumn), key, a, b); err != nil {
				return relayPairSyncResult{}, err
			}
		}
	}
	return result, nil
}

func relayDBSyncElicitations(tx relayDBExecer, old, next map[string]*core.ElicitationRequest) (bool, error) {
	changed := false
	for _, key := range relayDBSortedKeys[*core.ElicitationRequest, *core.ElicitationRequest](old, next) {
		if !relayDBChanged(old, next, key) {
			continue
		}
		changed = true
		value, present := next[key]
		if !present {
			if _, err := tx.Exec("DELETE FROM elicitations WHERE elicitation_id=?1", key); err != nil {
				return false, err
			}
			continue
		}
		var request *string
		if value != nil {
			encoded, err := core.SerdeJSON(value)
			if err != nil {
				return false, err
			}
			text := string(encoded)
			request = &text
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO elicitations(elicitation_id,request_json) VALUES(?1,?2)", key, request); err != nil {
			return false, err
		}
	}
	return changed, nil
}

func relayDBSyncDelivered(tx relayDBExecer, old, next map[string]uint64) (bool, error) {
	changed := false
	for _, key := range relayDBSortedKeys[uint64, uint64](old, next) {
		oldValue, hadOld := old[key]
		value, present := next[key]
		if hadOld == present && oldValue == value {
			continue
		}
		changed = true
		if !present {
			if _, err := tx.Exec("DELETE FROM mailbox_delivered WHERE event_key=?1", key); err != nil {
				return false, err
			}
			continue
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO mailbox_delivered(event_key,delivered_ordinal) VALUES(?1,?2)", key, value); err != nil {
			return false, err
		}
	}
	return changed, nil
}

// relayDBLoadSnapshot rebuilds the snapshot a database holds.
func relayDBLoadSnapshot(conn relayDBExecer) (core.RelaySnapshot, error) {
	image := map[string]json.RawMessage{}
	put := func(name string, value any) error {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		image[name] = encoded
		return nil
	}
	var (
		store                                     *string
		session, latestDigest, acknowledgedDigest string
		latestOrdinal, acknowledgedThrough        uint64
		recoveryFloorOrdinal                      uint64
		recoveryFloorDigest                       string
	)
	if err := conn.QueryRow("SELECT store_id,session_id,latest_ordinal,latest_digest,acknowledged_through,acknowledged_digest,recovery_floor_ordinal,recovery_floor_digest FROM meta WHERE id=1").Scan(
		&store, &session, &latestOrdinal, &latestDigest, &acknowledgedThrough, &acknowledgedDigest, &recoveryFloorOrdinal, &recoveryFloorDigest); err != nil {
		return core.RelaySnapshot{}, err
	}
	for name, value := range map[string]any{
		"store_id": store, "session_id": session, "latest_ordinal": latestOrdinal, "latest_digest": latestDigest,
		"acknowledged_through": acknowledgedThrough, "acknowledged_digest": acknowledgedDigest,
		"recovery_floor_ordinal": recoveryFloorOrdinal, "recovery_floor_digest": recoveryFloorDigest,
	} {
		if err := put(name, value); err != nil {
			return core.RelaySnapshot{}, err
		}
	}
	rows, err := conn.Query("SELECT part,payload_json FROM state_parts")
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	replayPresent := false
	seen := map[string]struct{}{}
	for rows.Next() {
		var part, payload string
		if err := rows.Scan(&part, &payload); err != nil {
			rows.Close()
			return core.RelaySnapshot{}, err
		}
		if !slices.Contains(relayDBPartNames, part) {
			rows.Close()
			return core.RelaySnapshot{}, fmt.Errorf("unknown relay state part %s", part)
		}
		seen[part] = struct{}{}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payload), &fields); err != nil {
			rows.Close()
			return core.RelaySnapshot{}, err
		}
		if part == "native_session" {
			// serde's `Value::as_bool` takes only `true` and `false`;
			// json.Unmarshal into a bool also takes `null`, as false.
			var flag any
			present, ok := fields["replay_present"]
			if ok {
				ok = json.Unmarshal(present, &flag) == nil
			}
			replayPresentFlag, isBool := flag.(bool)
			if !ok || !isBool {
				rows.Close()
				return core.RelaySnapshot{}, errors.New("missing replay presence")
			}
			replayPresent = replayPresentFlag
			delete(fields, "replay_present")
		}
		for key, value := range fields {
			if _, duplicate := image[key]; duplicate {
				rows.Close()
				return core.RelaySnapshot{}, fmt.Errorf("duplicate snapshot field in %s", part)
			}
			image[key] = value
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return core.RelaySnapshot{}, err
	}
	if len(seen) != len(relayDBPartNames) {
		return core.RelaySnapshot{}, errors.New("missing relay state part")
	}
	var hasRatings bool
	if err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='message_ratings')").Scan(&hasRatings); err != nil {
		return core.RelaySnapshot{}, err
	}
	if hasRatings {
		if err := relayDBReadPairs(conn, image, "SELECT message_id,pending_json,published_json FROM message_ratings",
			"pending_ratings", "published_ratings", true); err != nil {
			return core.RelaySnapshot{}, err
		}
	}
	if err := relayDBReadPairs(conn, image, "SELECT command_id,handled_json,dispatch_json FROM commands",
		"handled_commands", "dispatches", true); err != nil {
		return core.RelaySnapshot{}, err
	}
	if err := relayDBReadPairs(conn, image, "SELECT agent_id,agent_json,replay_json FROM native_agents",
		"native_agents", "native_agent_replay", replayPresent); err != nil {
		return core.RelaySnapshot{}, err
	}
	elicitations := map[string]json.RawMessage{}
	rows, err = conn.Query("SELECT elicitation_id,request_json FROM elicitations")
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	for rows.Next() {
		var key string
		var value *string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			return core.RelaySnapshot{}, err
		}
		elicitations[key] = json.RawMessage("null")
		if value != nil {
			if !json.Valid([]byte(*value)) {
				rows.Close()
				return core.RelaySnapshot{}, fmt.Errorf("invalid JSON in elicitation %s", key)
			}
			elicitations[key] = json.RawMessage(*value)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return core.RelaySnapshot{}, err
	}
	if err := put("pending_elicitations", elicitations); err != nil {
		return core.RelaySnapshot{}, err
	}
	delivered := map[string]uint64{}
	rows, err = conn.Query("SELECT event_key,delivered_ordinal FROM mailbox_delivered")
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	for rows.Next() {
		var key string
		var ordinal uint64
		if err := rows.Scan(&key, &ordinal); err != nil {
			rows.Close()
			return core.RelaySnapshot{}, err
		}
		delivered[key] = ordinal
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return core.RelaySnapshot{}, err
	}
	if err := put("delivered_mailbox_event_keys", delivered); err != nil {
		return core.RelaySnapshot{}, err
	}
	encoded, err := json.Marshal(image)
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	var snapshot core.RelaySnapshot
	if err := json.Unmarshal(encoded, &snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	return snapshot, nil
}

// relayDBReadPairs reads a keyed table's two JSON columns into the image's
// two members; the right one is null when it is absent altogether.
func relayDBReadPairs(conn relayDBExecer, image map[string]json.RawMessage, query, left, right string, rightPresent bool) error {
	a, b := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	rows, err := conn.Query(query)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key string
		var va, vb *string
		if err := rows.Scan(&key, &va, &vb); err != nil {
			rows.Close()
			return err
		}
		for _, column := range []struct {
			value  *string
			target map[string]json.RawMessage
		}{{va, a}, {vb, b}} {
			if column.value == nil {
				continue
			}
			if !json.Valid([]byte(*column.value)) {
				rows.Close()
				return fmt.Errorf("invalid JSON in %s row %s", left, key)
			}
			column.target[key] = json.RawMessage(*column.value)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	encodedA, err := json.Marshal(a)
	if err != nil {
		return err
	}
	image[left] = encodedA
	if rightPresent {
		encodedB, err := json.Marshal(b)
		if err != nil {
			return err
		}
		image[right] = encodedB
	} else {
		image[right] = json.RawMessage("null")
	}
	return nil
}
