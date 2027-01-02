// Port of mj-store/src/database/startup.rs.

package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type StartupDelivery struct {
	SessionID       string
	CommandID       string
	StepJSON        string
	Phase           string
	GroupID         *string
	AcceptedOrdinal *uint64
	Error           *string
}

// StartupGroupStatus is what status readers need from a session's latest
// startup group, computed once when the group is loaded, so the daemon keeps
// no per-step strings.
type StartupGroupStatus struct {
	GroupID *string
	// Failure is the first failed step's error (nil inside when
	// that step recorded none); nil when no step failed.
	Failure **string
	// Pending is whether any step is still pending, delivering, rejecting or accepted.
	Pending bool
	// LastDone is set when the last step is done: whether it was an API
	// prompt (or why its payload could not be read) and its acceptance
	// ordinal. Parse failures stay visible at the same decision point as
	// before.
	LastDone *StartupLastDone
}

// StartupLastDone is StartupGroupStatus's last finished step (Rust's
// (Result<bool, String>, Option<u64>)).
type StartupLastDone struct {
	// APIPrompt is whether the step was an API prompt; meaningful when
	// ParseError is empty.
	APIPrompt bool
	// ParseError is why the step's payload could not be read; empty when it
	// was read.
	ParseError      string
	AcceptedOrdinal *uint64
	sequence        int64
}

type startupStatusRow struct {
	sequence        int64
	groupID         *string
	phase           string
	err             *string
	acceptedOrdinal *uint64
}

func startupStatusSummary(rows []startupStatusRow) *StartupGroupStatus {
	if len(rows) == 0 {
		return nil
	}
	last := rows[len(rows)-1]
	status := &StartupGroupStatus{GroupID: last.groupID}
	for _, row := range rows {
		if status.Failure == nil && row.phase == "failed" {
			failure := row.err
			status.Failure = &failure
		}
		if row.phase == "pending" || row.phase == "delivering" || row.phase == "accepted" || row.phase == "rejecting" {
			status.Pending = true
		}
	}
	if last.phase == "done" {
		status.LastDone = &StartupLastDone{sequence: last.sequence, AcceptedOrdinal: last.acceptedOrdinal}
	}
	return status
}

func decodeStartupLastDone(done *StartupLastDone, body string) {
	step, err := UnmarshalStartupStep([]byte(body))
	if err != nil {
		done.ParseError = err.Error()
	} else {
		_, done.APIPrompt = step.(StartupStepApiPrompt)
	}
}

// startupDeliveryColumns is the column list every StartupDelivery read
// selects, in scanStartupDelivery's order.
const startupDeliveryColumns = "session_id,command_id,step_json,phase,group_id,accepted_ordinal,error"

// startupStepIsNoReceipt is true of a step that is not a structured user
// prompt. Those stay as terminal receipts for caller retries. json_type fails
// the whole statement on malformed JSON, so CASE keeps it from reading any.
const startupStepIsNoReceipt = `CASE WHEN json_valid(step_json) THEN json_type(step_json, '$.Prompt.prompt') IS NOT 'array' ELSE 1 END`

// startupStepIsPrompt is true of a user's prompt, under the same caution.
const startupStepIsPrompt = `CASE WHEN json_valid(step_json) THEN json_type(step_json, '$.Prompt')='object' ELSE 0 END`

func scanStartupDelivery(scan func(dest ...any) error) (StartupDelivery, error) {
	var delivery StartupDelivery
	err := scan(&delivery.SessionID, &delivery.CommandID, &delivery.StepJSON, &delivery.Phase,
		&delivery.GroupID, &delivery.AcceptedOrdinal, &delivery.Error)
	return delivery, err
}

func scanStartupDeliveryRows(rows *sql.Rows) (StartupDelivery, error) {
	return scanStartupDelivery(rows.Scan)
}

// startupRowsAffected is rusqlite's execute count.
func startupRowsAffected(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// startupOptionalOrdinal binds an optional u64 ordinal.
func startupOptionalOrdinal(ordinal *uint64) any {
	if ordinal == nil {
		return nil
	}
	return int64(*ordinal)
}

func loadLatestStartupStatusWith(conn Queryer, sessionID string) (*StartupGroupStatus, error) {
	statement, err := conn.Prepare(startupStatusQuery)
	if err != nil {
		return nil, err
	}
	defer statement.Close()
	return loadStartupStatusWith(conn, statement, sessionID, nil)
}

// LoadLatestStartupStatus reads the latest group summary from one snapshot.
func LoadLatestStartupStatus(sessionID string) (*StartupGroupStatus, error) {
	tx, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return loadLatestStartupStatusWith(tx, sessionID)
}

func loadStartupStatusWith(conn Queryer, statement *sql.Stmt, sessionID string, hint *StartupGroupStatus) (*StartupGroupStatus, error) {
	rows, err := statement.Query(sessionID, nil)
	if err != nil {
		return nil, err
	}
	metadata, err := valuesScanRows(rows, func(rows *sql.Rows) (startupStatusRow, error) {
		var row startupStatusRow
		err := rows.Scan(&row.sequence, &row.groupID, &row.phase, &row.err, &row.acceptedOrdinal)
		return row, err
	})
	if err != nil {
		return nil, err
	}
	status := startupStatusSummary(metadata)
	if status == nil || status.LastDone == nil {
		return status, nil
	}
	done := status.LastDone
	// A step's payload can only change while pending. A matching done sequence
	// therefore identifies the same decoded payload across snapshots.
	if hint != nil && hint.LastDone != nil && hint.LastDone.sequence != 0 && hint.LastDone.sequence == done.sequence {
		done.APIPrompt, done.ParseError = hint.LastDone.APIPrompt, hint.LastDone.ParseError
		return status, nil
	}
	var body string
	if err := conn.QueryRow("SELECT step_json FROM startup_steps WHERE sequence=?1", done.sequence).Scan(&body); err != nil {
		return nil, err
	}
	decodeStartupLastDone(done, body)
	return status, nil
}

func EnqueueStartupDeliveries(deliveries []StartupDelivery) ([]StartupDelivery, error) {
	return submitDatabaseWrite("enqueue startup delivery", func(connection *Connection) ([]StartupDelivery, error) {
		tx, err := connection.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		inserted, err := enqueueStartupDeliveriesWith(tx, deliveries)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return inserted, nil
	})
}

func enqueueStartupDeliveriesWith(conn Queryer, deliveries []StartupDelivery) ([]StartupDelivery, error) {
	if len(deliveries) > 0 && deliveries[0].GroupID != nil {
		groupID := *deliveries[0].GroupID
		for _, delivery := range deliveries {
			if delivery.GroupID == nil || *delivery.GroupID != groupID {
				return nil, errors.New("startup batch has mixed group IDs")
			}
		}
		type identity struct{ sessionID, commandID, stepJSON string }
		existing, err := valuesQueryMap(conn, "SELECT session_id,command_id,step_json FROM startup_steps WHERE group_id=?1 ORDER BY sequence",
			[]any{groupID}, func(rows *sql.Rows) (identity, error) {
				var row identity
				err := rows.Scan(&row.sessionID, &row.commandID, &row.stepJSON)
				return row, err
			})
		if err != nil {
			return nil, err
		}
		if len(existing) > 0 {
			requested := make([]identity, 0, len(deliveries))
			for _, delivery := range deliveries {
				requested = append(requested, identity{delivery.SessionID, delivery.CommandID, delivery.StepJSON})
			}
			if !slices.Equal(existing, requested) {
				return nil, errors.New("startup group ID was reused with a different ordered payload")
			}
			return []StartupDelivery{}, nil
		}
	}
	inserted := []StartupDelivery{}
	for _, delivery := range deliveries {
		changed, err := startupRowsAffected(conn.Exec("INSERT INTO startup_steps(session_id,command_id,step_json,phase,group_id) VALUES(?1,?2,?3,'pending',?4) ON CONFLICT(command_id) DO NOTHING",
			delivery.SessionID, delivery.CommandID, delivery.StepJSON, delivery.GroupID))
		if err != nil {
			return nil, err
		}
		if changed != 0 {
			inserted = append(inserted, delivery)
			continue
		}
		var sessionID, stepJSON string
		var groupID *string
		if err := conn.QueryRow("SELECT session_id,step_json,group_id FROM startup_steps WHERE command_id=?1", delivery.CommandID).
			Scan(&sessionID, &stepJSON, &groupID); err != nil {
			return nil, err
		}
		if err := delivery.CheckIdentity(sessionID, groupID, stepJSON); err != nil {
			return nil, err
		}
	}
	return inserted, nil
}

// CheckIdentity compares the immutable request under a command ID in any phase.
func (d *StartupDelivery) CheckIdentity(sessionID string, groupID *string, stepJSON string) error {
	sameGroup := (groupID == nil) == (d.GroupID == nil) && (groupID == nil || *groupID == *d.GroupID)
	if sessionID != d.SessionID || stepJSON != d.StepJSON || !sameGroup {
		return wiretypes.StartupPromptIdentityConflict{}
	}
	return nil
}

// LoadStartupDelivery reads a step in any phase, including a settled one.
// Callers that only want unfinished work use NextStartupDelivery.
func LoadStartupDelivery(commandID string) (*StartupDelivery, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	delivery, err := scanStartupDelivery(connection.QueryRow(`SELECT `+startupDeliveryColumns+`
             FROM startup_steps WHERE command_id=?1`, commandID).Scan)
	if found, err := valuesOptional(err); err != nil || !found {
		return nil, err
	}
	return &delivery, nil
}

func PrepareStartupDelivery(commandID string, stepJSON string) error {
	_, err := submitDatabaseWrite("prepare startup delivery", func(connection *Connection) (struct{}, error) {
		changed, err := startupRowsAffected(connection.Exec("UPDATE startup_steps SET step_json=?2 WHERE command_id=?1 AND phase='pending'", commandID, stepJSON))
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("startup delivery no longer pending")
		}
		return struct{}{}, nil
	})
	return err
}

func LoadStartupDeliveries() ([]StartupDelivery, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	deliveries, err := valuesQueryMap(connection, "SELECT "+startupDeliveryColumns+" FROM startup_steps WHERE phase IN ('pending','delivering','accepted','cancelling','rejecting') ORDER BY sequence",
		nil, scanStartupDeliveryRows)
	if err != nil {
		return nil, err
	}
	if deliveries == nil {
		deliveries = []StartupDelivery{}
	}
	return deliveries, nil
}

// SetStartupDeliveryPhase writes a step's next phase. Dismissing a cancelled
// step commits with it the turn its worker may have taken
// (recordCancelledStartupTurnWith).
func SetStartupDeliveryPhase(commandID, phase string, reason *string) error {
	_, err := submitDatabaseWrite("settle startup delivery", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if phase == "dismissed" {
			if err := recordCancelledStartupTurnWith(tx, commandID); err != nil {
				return struct{}{}, err
			}
		}
		changed, err := startupRowsAffected(tx.Exec(`UPDATE startup_steps SET phase=?2,error=?3,error_words=NULL WHERE command_id=?1 AND (
                    (?2='delivering' AND phase IN ('pending','delivering')) OR
                    (?2='done' AND phase IN ('accepted','done')) OR
                    (?2='failed' AND phase IN ('pending','delivering','rejecting','failed')) OR
                    (?2='dismissed' AND phase IN ('cancelling','dismissed'))
                )`, commandID, phase, reason))
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("startup delivery disappeared")
		}
		// Legacy ungrouped work has no status reader. Structured user prompts
		// retain terminal receipts for caller retries and preview
		// reconciliation.
		if _, err := tx.Exec(`DELETE FROM startup_steps WHERE command_id=?1 AND group_id IS NULL
               AND phase IN ('done','failed','dismissed')
               AND `+startupStepIsNoReceipt, commandID); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// recordCancelledStartupTurnWith records the turn a parent waits for when the
// worker took its child's API prompt before the prompt was cancelled. The
// answer the cancelled drain held is in accepted_ordinal (CancelStartupGroups);
// without one, the worker's receipt decides. A step that is not an API prompt,
// or whose payload cannot be read, records nothing.
func recordCancelledStartupTurnWith(conn Queryer, commandID string) error {
	var sessionID string
	var ordinal *uint64
	found, err := valuesOptional(conn.QueryRow(`SELECT session_id,accepted_ordinal FROM startup_steps
             WHERE command_id=?1 AND phase='cancelling'
               AND CASE WHEN json_valid(step_json) THEN json_type(step_json, '$.ApiPrompt') IS 'object' ELSE 0 END`,
		commandID).Scan(&sessionID, &ordinal))
	if err != nil || !found {
		return err
	}
	if ordinal == nil {
		state, err := loadPromptAcceptanceStateWith(conn, sessionID, commandID)
		if err != nil {
			return err
		}
		// Pending: the worker has not taken the prompt. A legacy record
		// that it was delivered without an ordinal names no turn.
		accepted, ok := state.(CommandSubmissionStateAccepted)
		if !ok {
			return nil
		}
		ordinal = &accepted.Value
	}
	return recordSubagentPromptWith(conn, sessionID, *ordinal)
}

// recordLateStartupTurnWith records the turn a parent waits for when the
// worker's receipt for its child's startup API prompt is projected after the
// prompt's cancelled step was dismissed, so the dismissal could not record it
// (recordCancelledStartupTurnWith). A dismissed step can be pruned before
// that: the prompt is then known by the command IDs its child's startup group
// gives it. A step in any other phase records its own turn, or none.
func recordLateStartupTurnWith(conn Queryer, sessionID string, accepted *core.MaterializedAcceptedCommand) error {
	if accepted.Kind != core.RelayCommandKindPrompt {
		return nil
	}
	var relation core.SubagentRecord
	found, err := valuesOptional(conn.QueryRow(`SELECT coalesce(json_extract(record_json, '$.kind'), ''),
             coalesce(json_extract(record_json, '$.request_key'), '')
             FROM subagent_sessions WHERE child_session_id=?1`, sessionID).Scan(&relation.Kind, &relation.RequestKey))
	if err != nil || !found {
		return err
	}
	var phase string
	var apiPrompt bool
	found, err = valuesOptional(conn.QueryRow(`SELECT phase,
             CASE WHEN json_valid(step_json) THEN json_type(step_json, '$.ApiPrompt') IS 'object' ELSE 0 END
             FROM startup_steps WHERE command_id=?1 AND session_id=?2`, accepted.CommandID, sessionID).Scan(&phase, &apiPrompt))
	switch {
	case err != nil:
		return err
	case found && (phase != "dismissed" || !apiPrompt):
		return nil
	// Daemons predating worker preload grouped the startup under the
	// registration key itself.
	case !found && accepted.CommandID != StartupStepID(relation.StartupGroupID(), "prompt") &&
		accepted.CommandID != StartupStepID(relation.RequestKey, "prompt"):
		return nil
	}
	return recordSubagentPromptWith(conn, sessionID, accepted.AcceptedOrdinal)
}

// FailSessionMessageStep ends a peer message queued during startup that will
// not be delivered, and queues the event that tells its sender. Both commit
// together, so a sender is never told that about a message that can still be
// delivered.
//
// SetStartupDeliveryPhase deletes a failed ungrouped step that is not a user
// prompt. This row has to stay: it is the receipt a retry reads, so the same
// request is not sent again after startup has already failed.
func FailSessionMessageStep(commandID, reason, eventKey, senderID, eventJSON string) (Enqueued, error) {
	return submitMailboxEvent(senderID, func(tx Queryer) (Enqueued, error) {
		enqueued, err := EnqueueTurnMailboxEventWith(tx, eventKey, senderID, eventJSON, true)
		if err != nil {
			return nil, err
		}
		changed, err := startupRowsAffected(tx.Exec(`UPDATE startup_steps SET phase='failed',error=?2,error_words=NULL
                 WHERE command_id=?1 AND phase IN ('pending','delivering','rejecting')`, commandID, reason))
		if err != nil {
			return nil, err
		}
		if changed != 1 {
			return nil, errors.New("startup delivery disappeared")
		}
		return enqueued, nil
	})
}

// ClaimStartupDelivery marks a step as delivering, unless it was withdrawn
// since the drain read it. False means another owner took the step; the
// drain reads the queue again and settles it.
func ClaimStartupDelivery(commandID string) (bool, error) {
	return submitDatabaseWrite("claim startup delivery", func(connection *Connection) (bool, error) {
		changed, err := startupRowsAffected(connection.Exec("UPDATE startup_steps SET phase='delivering',error=NULL,error_words=NULL WHERE command_id=?1 AND phase IN ('pending','delivering','rejecting')", commandID))
		return changed == 1, err
	})
}

// WithdrawStartupPrompt withdraws exactly one caller-owned prompt before
// worker delivery claims it.
func WithdrawStartupPrompt(sessionID, commandID string) (bool, error) {
	return submitDatabaseWrite("withdraw startup prompt", func(connection *Connection) (bool, error) {
		changed, err := startupRowsAffected(connection.Exec(`UPDATE startup_steps SET phase='cancelling',error=NULL,error_words=NULL
             WHERE session_id=?1 AND command_id=?2 AND group_id IS NULL AND phase='pending'
             AND `+startupStepIsPrompt, sessionID, commandID))
		return changed == 1, err
	})
}

// StartupRefusal reports where a refused step's input went.
type StartupRefusal struct {
	// Notice is nil when the step held no input to give back.
	Notice *SessionNotice
}

// RefuseStartupPrompt saves the input, its public notice and the private
// refusal receipt together. It returns nil for an already settled step.
func RefuseStartupPrompt(commandID, reason string, words l10n.Message) (*StartupRefusal, error) {
	return submitDatabaseWrite("refuse startup prompt", func(connection *Connection) (*StartupRefusal, error) {
		tx, err := connection.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		refusal, err := refuseStartupPromptWith(tx, commandID, reason, words)
		if err != nil {
			return nil, err
		}
		return refusal, tx.Commit()
	})
}

// Older stored notices still use these translations.
var _ = l10n.Msg("A queued prompt could not be added to your draft. It was saved as a detached draft. To recover it, open Workspaces in the terminal dashboard, select this workspace, and choose Drafts.")
var _ = l10n.Msg("A queued prompt was refused and returned to your draft.")
var _ = l10n.Msg("A Move did not deliver your queued prompts; they were returned to your draft.")
var _ = l10n.Msg("A queued prompt could not be added to your draft: %s. It was saved as a detached draft. To recover it, open Workspaces in the terminal dashboard, select this workspace, and choose Drafts.", "")

func refuseStartupPromptWith(conn Queryer, commandID, reason string, words l10n.Message) (*StartupRefusal, error) {
	var sessionID, stepJSON string
	found, err := valuesOptional(conn.QueryRow(`SELECT session_id,step_json FROM startup_steps
             WHERE command_id=?1 AND group_id IS NULL AND phase IN ('pending','delivering','rejecting')`, commandID).Scan(&sessionID, &stepJSON))
	if err != nil || !found {
		return nil, err
	}
	var existing string
	found, err = valuesOptional(conn.QueryRow("SELECT draft_input FROM sessions WHERE session_id=?1", sessionID).Scan(&existing))
	if err != nil {
		return nil, err
	}
	if !found {
		// A deleted session takes its steps with it; this one arrived after.
		_, err := conn.Exec("DELETE FROM startup_steps WHERE command_id=?1", commandID)
		return nil, err
	}
	draft, input, damaged := refusedStartupInput(existing, commandID, stepJSON)
	refusal := &StartupRefusal{}
	if draft != existing {
		if _, err := conn.Exec("UPDATE sessions SET draft_input=?2 WHERE session_id=?1", sessionID, draft); err != nil {
			return nil, err
		}
	}
	phase := "failed"
	if input != "" {
		// A delayed first terminal save can clear the inherited session
		// draft. Keep the refused input independently and dismiss its
		// receipt so the terminal does not restore a second copy.
		phase = "dismissed"
		if damaged != nil {
			reason = fmt.Sprintf("%s; it was saved as a detached draft because %s", reason, damaged)
			words = l10n.Msg("%s; it was saved as a detached draft because %s", words, damaged.Error())
		}
		if _, err := insertDetachedDraft(conn, sessionID, "queued prompt", nil, input, nil); err != nil {
			return nil, err
		}
		// Only the terminal that queued the prompt may see the diagnostic.
		notice := l10n.Msg("A queued prompt was refused and saved as a detached draft. To recover it, open Workspaces in the terminal dashboard, select this workspace, and choose Drafts.")
		recorded, err := insertSessionNotice(conn, sessionID, notice.English(), &notice)
		if err != nil {
			return nil, err
		}
		refusal.Notice = &recorded
	}
	encodedWords, err := databaseMarshalJSON(words)
	if err != nil {
		return nil, fmt.Errorf("encode startup refusal words: %w", err)
	}
	if _, err := conn.Exec("UPDATE startup_steps SET phase=?2,error=?3,error_words=?4 WHERE command_id=?1", commandID, phase, reason, string(encodedWords)); err != nil {
		return nil, err
	}
	if _, err := conn.Exec("DELETE FROM startup_steps WHERE command_id=?1 AND "+startupStepIsNoReceipt, commandID); err != nil {
		return nil, err
	}
	if damaged != nil {
		slog.Warn("recovered damaged startup input as a detached draft",
			"session_id", sessionID, "command_id", commandID, "error", damaged)
	}
	return refusal, nil
}

// refusedStartupInput separates the session seed from the refused input.
// Neither may retain the receipt that would requeue this prompt.
func refusedStartupInput(existing, commandID, stepJSON string) (draft, input string, damaged error) {
	if stepJSON == "" {
		return existing, "", nil
	}
	draft, unreadable := core.RemoveStartupReceipt(existing, commandID)
	if unreadable != nil {
		draft = existing
	}
	step, err := UnmarshalStartupStep([]byte(stepJSON))
	if err != nil {
		return draft, stepJSON, fmt.Errorf("its saved form could not be read: %w", err)
	}
	prompt, ok := step.(StartupStepPrompt)
	if !ok {
		return draft, stepJSON, errors.New("it is not a prompt")
	}
	input = prompt.Text
	if prompt.EncodedDraft != nil && *prompt.EncodedDraft != "" {
		input, err = core.RemoveStartupReceipt(*prompt.EncodedDraft, commandID)
		if err != nil {
			// The composer's form is damaged. The words are also saved plainly,
			// so lead with those, and keep the damaged form for what else it holds.
			return draft, prompt.Text + "\n\n" + *prompt.EncodedDraft, err
		}
	}
	if input == "" {
		return draft, "", nil
	}
	if prompt.InheritedDraft != nil && *prompt.InheritedDraft == existing {
		return "", input, nil
	}
	return draft, input, unreadable
}

// startupPromptDraft is a startup prompt's draft: its encoded draft, or its
// text for rows from before drafts were encoded.
func startupPromptDraft(prompt any) (string, bool) {
	fields, ok := prompt.(map[string]any)
	if !ok {
		return "", false
	}
	if draft, ok := fields["encoded_draft"].(string); ok && draft != "" {
		return draft, true
	}
	if text, ok := fields["text"].(string); ok {
		return text, true
	}
	return "", false
}

// refuseFailedMoveStartupPromptsWith returns a failed Move's never-claimed
// prompts as detached drafts in the transaction that records the failure.
func refuseFailedMoveStartupPromptsWith(conn Queryer, sessionID string) error {
	operation, err := loadMoveOperationWith(conn, sessionID)
	if err != nil || operation == nil {
		return err
	}
	if operation.Phase != core.MovePhaseFailed && operation.Phase != core.MovePhaseCancelled {
		return nil
	}
	// The Move's error is stored in English only.
	detail := l10n.Msg("the destination was not ready")
	if operation.Error != nil {
		detail = l10n.Msg("%s", *operation.Error)
	}
	words := l10n.Msg("Move failed: %s", detail)
	if operation.Phase == core.MovePhaseCancelled {
		words = l10n.Msg("Move was cancelled: %s", detail)
	}
	return refusePendingMoveStartupPromptsWith(conn, sessionID, operation.OperationID, words.English(), words)
}

// Each saved prompt gets its own notice, including late arrivals for a
// retried Move that shares the original operation ID.
func refusePendingMoveStartupPromptsWith(conn Queryer, sessionID, moveOperationID, reason string, words l10n.Message) error {
	pending, err := valuesQueryMap(conn, "SELECT "+startupDeliveryColumns+" FROM startup_steps WHERE session_id=?1 AND group_id IS NULL AND phase='pending' ORDER BY sequence",
		[]any{sessionID}, scanStartupDeliveryRows)
	if err != nil {
		return err
	}
	for _, delivery := range pending {
		// A step that cannot be read names no Move; the drain settles it.
		step, err := UnmarshalStartupStep([]byte(delivery.StepJSON))
		if err != nil {
			continue
		}
		prompt, ok := step.(StartupStepPrompt)
		if !ok || prompt.MoveOperationID == nil || *prompt.MoveOperationID != moveOperationID {
			continue
		}
		if _, err := refuseStartupPromptWith(conn, delivery.CommandID, reason, words); err != nil {
			return err
		}
	}
	return nil
}

// RefusePendingMoveStartupPrompts returns a failed or cancelled Move's
// pending prompts as detached drafts in one transaction. Nothing is left to return
// when nothing was queued for the Move or a saved Move failure already
// returned them.
func RefusePendingMoveStartupPrompts(sessionID, moveOperationID, reason string, words l10n.Message) error {
	_, err := submitDatabaseWrite("refuse pending Move startup prompts", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := refusePendingMoveStartupPromptsWith(tx, sessionID, moveOperationID, reason, words); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// StartupPromptOutcomes reads the terminal outcomes of up to 128 caller-owned
// startup prompts, keyed by command id.
func StartupPromptOutcomes(sessionID string, commandIDs []string) (map[string]wiretypes.StartupPromptOutcome, error) {
	if len(commandIDs) > 128 {
		return nil, errors.New("request at most 128 startup prompt outcomes")
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	ids := commandIDs
	if ids == nil {
		ids = []string{}
	}
	encodedIDs, err := databaseMarshalJSON(ids)
	if err != nil {
		return nil, err
	}
	type outcomeRow struct {
		id, phase, step string
		err             *string
		words           sql.NullString
	}
	rows, err := valuesQueryMap(connection, "SELECT command_id,phase,step_json,error,error_words FROM startup_steps WHERE session_id=?1 AND command_id IN (SELECT value FROM json_each(?2)) AND group_id IS NULL AND "+startupStepIsPrompt,
		[]any{sessionID, string(encodedIDs)}, func(rows *sql.Rows) (outcomeRow, error) {
			var row outcomeRow
			err := rows.Scan(&row.id, &row.phase, &row.step, &row.err, &row.words)
			return row, err
		})
	if err != nil {
		return nil, err
	}
	outcomes := map[string]wiretypes.StartupPromptOutcome{}
	for _, row := range rows {
		var outcome wiretypes.StartupPromptOutcome
		switch row.phase {
		case "accepted", "done":
			outcome = wiretypes.StartupPromptOutcomeAccepted{}
		case "cancelling", "dismissed":
			outcome = wiretypes.StartupPromptOutcomeWithdrawn{}
			if row.err != nil {
				// Refused, with its input saved as a detached draft. The empty
				// draft leaves the asking terminal nothing to restore.
				outcome = wiretypes.StartupPromptOutcomeRefused{Reason: *row.err, Words: decodeSessionNoticeWords(row.words)}
			}
		case "failed":
			step, err := containerSizeDecode([]byte(row.step))
			if err != nil {
				return nil, err
			}
			fields, _ := step.(map[string]any)
			prompt, ok := fields["Prompt"]
			if !ok {
				continue
			}
			draft, ok := startupPromptDraft(prompt)
			if !ok {
				return nil, errors.New("refused startup prompt is missing its draft")
			}
			refused := wiretypes.StartupPromptOutcomeRefused{EncodedDraft: draft, Reason: "prompt refused"}
			if row.err != nil {
				refused.Reason, refused.Words = *row.err, decodeSessionNoticeWords(row.words)
			}
			outcome = refused
		default:
			continue
		}
		outcomes[row.id] = outcome
	}
	return outcomes, nil
}

// LoadLatestStartupGroup is a session's latest startup group, the only one
// the API reports on. Historical sessions and offline readers use this store
// read; retained sessions can use the published startup status instead.
func LoadLatestStartupGroup(sessionID string) ([]StartupDelivery, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadLatestStartupGroupWith(connection, sessionID)
}

func LoadStartupGroup(sessionID, groupID string) ([]StartupDelivery, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadStartupGroupWith(connection, sessionID, &groupID)
}

func loadLatestStartupGroupWith(conn Queryer, sessionID string) ([]StartupDelivery, error) {
	return loadStartupGroupWith(conn, sessionID, nil)
}

const startupGroupFrom = ` FROM startup_steps WHERE session_id=?1 AND group_id=coalesce(?2, (
            SELECT group_id FROM startup_steps WHERE session_id=?1 AND group_id IS NOT NULL
            ORDER BY sequence DESC LIMIT 1
         )) ORDER BY sequence`

const startupGroupQuery = `SELECT ` + startupDeliveryColumns + startupGroupFrom
const startupStatusQuery = `SELECT sequence,group_id,phase,error,accepted_ordinal` + startupGroupFrom

func loadStartupGroupWith(conn Queryer, sessionID string, groupID *string) ([]StartupDelivery, error) {
	deliveries, err := valuesQueryMap(conn, startupGroupQuery, []any{sessionID, groupID}, scanStartupDeliveryRows)
	if err != nil {
		return nil, err
	}
	if deliveries == nil {
		deliveries = []StartupDelivery{}
	}
	return deliveries, nil
}

// SetStartupDeliveryAccepted records that the worker has a step, at ordinal
// when it took a turn. What follows from that commits with it: the draft a
// prompt was typed into is cleared, and a child's prompt is the turn its
// parent waits for. An error therefore changed nothing and the caller can ask
// again, while a step that is already accepted is left as it is, so nothing
// is applied to what came after.
func SetStartupDeliveryAccepted(commandID string, ordinal *uint64) error {
	_, err := submitDatabaseWrite("record startup acceptance", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := acceptStartupDeliveryWith(tx, commandID, ordinal); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func acceptStartupDeliveryWith(conn Queryer, commandID string, ordinal *uint64) error {
	var sessionID, stepJSON, phase string
	found, err := valuesOptional(conn.QueryRow(`SELECT session_id,step_json,phase FROM startup_steps
             WHERE command_id=?1 AND phase IN ('delivering','accepted')`, commandID).Scan(&sessionID, &stepJSON, &phase))
	switch {
	case err != nil:
		return err
	case !found:
		return errors.New("startup delivery disappeared")
	case phase == "accepted":
		return nil
	}
	if _, err := conn.Exec("UPDATE startup_steps SET phase='accepted',accepted_ordinal=?2,error=NULL,error_words=NULL WHERE command_id=?1",
		commandID, startupOptionalOrdinal(ordinal)); err != nil {
		return err
	}
	if ordinal == nil {
		return nil
	}
	step, err := UnmarshalStartupStep([]byte(stepJSON))
	if err != nil {
		return fmt.Errorf("read the accepted startup step: %w", err)
	}
	switch step := step.(type) {
	case StartupStepPrompt:
		if step.InheritedDraft != nil {
			return clearSessionDraftInputIfMatchesWith(conn, sessionID, *step.InheritedDraft)
		}
	case StartupStepApiPrompt:
		return recordSubagentPromptWith(conn, sessionID, *ordinal)
	case StartupStepInstallHandoff, StartupStepPreparedHandoff, StartupStepConfigure, StartupStepSessionMessage:
	}
	return nil
}

func FailStartupGroup(sessionID, groupID, err string) error {
	_, failure := submitDatabaseWrite("record startup rejection", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`UPDATE startup_steps SET phase='failed',error=?3,error_words=NULL
             WHERE session_id=?1 AND group_id=?2
               AND phase IN ('pending','delivering','accepted','rejecting')`,
			sessionID, groupID, err)
		return struct{}{}, err
	})
	return failure
}

// StartupAnswer is a worker's answer that it took a step at Ordinal.
type StartupAnswer struct {
	CommandID string
	Ordinal   uint64
}

// CancelStartupGroups cancels the session's API startup groups. held is the
// answer the cancelled drain had not saved yet, or nil. It is kept on its
// step, which is still being delivered, for the dismissal to record
// (recordCancelledStartupTurnWith).
func CancelStartupGroups(sessionID string, held *StartupAnswer) error {
	var heldID, heldOrdinal any
	if held != nil {
		heldID, heldOrdinal = held.CommandID, startupOptionalOrdinal(&held.Ordinal)
	}
	_, err := submitDatabaseWrite("cancel API startup delivery", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`UPDATE startup_steps SET
             accepted_ordinal=CASE WHEN command_id=?2 AND phase='delivering' THEN ?3 ELSE accepted_ordinal END,
             phase=CASE WHEN phase IN ('pending','delivering','accepted','cancelling','rejecting') THEN 'cancelling' ELSE 'dismissed' END,
             error=NULL,error_words=NULL
             WHERE session_id=?1 AND group_id IS NOT NULL`,
			sessionID, heldID, heldOrdinal)
		return struct{}{}, err
	})
	return err
}

func DismissStartupGroup(sessionID, groupID string) error {
	_, err := submitDatabaseWrite("dismiss completed API startup", func(connection *Connection) (struct{}, error) {
		return struct{}{}, dismissStartupGroupWith(connection, sessionID, groupID)
	})
	return err
}

func dismissStartupGroupWith(conn Queryer, sessionID, groupID string) error {
	// A group that is still being rejected settles through the drain; a
	// finished group has been read by its API client and can go.
	if _, err := conn.Exec(`UPDATE startup_steps SET phase='cancelling',error=NULL,error_words=NULL
         WHERE session_id=?1 AND group_id=?2 AND phase='rejecting'`, sessionID, groupID); err != nil {
		return err
	}
	_, err := conn.Exec(`DELETE FROM startup_steps WHERE session_id=?1 AND group_id=?2
           AND phase IN ('done','failed','dismissed')
           AND `+startupStepIsNoReceipt, sessionID, groupID)
	return err
}

// dismissFailedStartupGroupsWith acknowledges settled launch failures on
// retry. A group with even one unfinished step may still need to reconcile
// with its original worker.
func dismissFailedStartupGroupsWith(conn Queryer, sessionID string) error {
	groups, err := valuesQueryMap(conn, `SELECT group_id FROM startup_steps WHERE session_id=?1 AND group_id IS NOT NULL
             GROUP BY group_id HAVING sum(phase='failed') > 0
                AND sum(phase NOT IN ('done','failed','dismissed')) = 0`, []any{sessionID},
		func(rows *sql.Rows) (string, error) {
			var group string
			err := rows.Scan(&group)
			return group, err
		})
	if err != nil {
		return err
	}
	for _, group := range groups {
		if err := dismissStartupGroupWith(conn, sessionID, group); err != nil {
			return err
		}
	}
	return nil
}

// SQLite otherwise scans the full table twice, including large prompt
// payloads. The index contains every filter column except step_json,
// which only the first delete's candidates need.
const pruneLegacyStartupStepsSQL = `DELETE FROM startup_steps INDEXED BY startup_steps_session_sequence
WHERE (phase='dismissed' OR (group_id IS NULL AND phase IN ('done','failed')))
  AND ` + startupStepIsNoReceipt + `
  AND NOT (group_id IS NULL AND phase='failed' AND json_valid(step_json) AND json_type(step_json, '$.SessionMessage') IS 'object')`

const pruneSupersededStartupStepsSQL = `DELETE FROM startup_steps AS old INDEXED BY startup_steps_session_sequence
WHERE old.group_id IS NOT NULL AND old.phase IN ('done','failed')
  AND old.group_id <> (
      SELECT latest.group_id FROM startup_steps AS latest
       WHERE latest.session_id = old.session_id
         AND latest.group_id IS NOT NULL
       ORDER BY latest.sequence DESC LIMIT 1)`

// PruneSettledStartupDeliveries removes rows that nothing will read again:
// dismissed groups, settled legacy steps outside any group, and settled
// groups that a newer group for the same session has superseded (the API
// reads only a session's latest group). Keep structured prompt outcomes and
// failed peer message receipts for retries across daemon restarts.
func PruneSettledStartupDeliveries() (int, error) {
	return submitDatabaseWrite("prune settled startup deliveries", func(connection *Connection) (int, error) {
		removed, err := startupRowsAffected(connection.Exec(pruneLegacyStartupStepsSQL))
		if err != nil {
			return 0, err
		}
		superseded, err := startupRowsAffected(connection.Exec(pruneSupersededStartupStepsSQL))
		if err != nil {
			return 0, err
		}
		return int(removed + superseded), nil
	})
}

// nextStartupStepSessionSQL finds the next session that has steps, and whether
// it still exists, with one index seek however many steps it has.
const nextStartupStepSessionSQL = `SELECT step.session_id,
       EXISTS (SELECT 1 FROM sessions WHERE sessions.session_id = step.session_id)
  FROM startup_steps AS step INDEXED BY startup_steps_session_sequence
 WHERE step.session_id > ?1 ORDER BY step.session_id LIMIT 1`

const pruneOrphanedStartupStepsSQL = `DELETE FROM startup_steps WHERE sequence IN (
    SELECT sequence FROM startup_steps INDEXED BY startup_steps_session_sequence
     WHERE session_id = ?1 AND phase IN ('done','failed','dismissed') LIMIT ?2)`

// PruneOrphanedStartupSteps removes settled steps whose session no longer
// exists, from the first session after the given one. It returns the session
// to continue after, and whether any may be left. Sessions examined and steps
// removed both count against budget, which bounds the work of one write. The
// steps of an existing session are never read. Unfinished steps of a deleted
// session are read, kept and not counted: deleted sessions left at most four
// steps each in a store measured for #2996, and every start retries the
// unfinished ones.
//
// Deleting a session deletes its steps, but older builds left them, and every
// start then read them again. A settled step only answers requests about its
// session.
func PruneOrphanedStartupSteps(after string, budget int) (next string, removed int, more bool, err error) {
	type batch struct {
		next    string
		removed int
		more    bool
	}
	result, err := submitDatabaseWrite("prune startup steps of deleted sessions", func(connection *Connection) (batch, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return batch{}, err
		}
		defer tx.Rollback()
		done := batch{next: after, more: true}
		for left := budget; left > 0; {
			var sessionID string
			var exists bool
			found, err := valuesOptional(tx.QueryRow(nextStartupStepSessionSQL, done.next).Scan(&sessionID, &exists))
			if err != nil {
				return batch{}, err
			}
			if !found {
				done.more = false
				break
			}
			left--
			if !exists {
				steps, err := startupRowsAffected(tx.Exec(pruneOrphanedStartupStepsSQL, sessionID, left))
				if err != nil {
					return batch{}, err
				}
				done.removed += int(steps)
				left -= int(steps)
				if left == 0 {
					// More of this session's steps can remain, so the next
					// batch starts with it again.
					break
				}
			}
			done.next = sessionID
		}
		return done, tx.Commit()
	})
	return result.next, result.removed, result.more, err
}

// FailUnavailableStartupGroups rejects pending API input of a session that
// is not starting or live. A late readiness failure must not fail a newer,
// already resumed session. Only pending API input can be rejected:
// delivering rows may be accepted.
func FailUnavailableStartupGroups(sessionID, err string) error {
	_, failure := submitDatabaseWrite("reject unavailable API startup", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`UPDATE startup_steps SET phase='failed',error=?2,error_words=NULL
             WHERE session_id=?1 AND group_id IS NOT NULL AND phase='pending'
               AND NOT EXISTS (SELECT 1 FROM sessions WHERE session_id=?1
                 AND state IN ('provisioning','startup-cleanup','running','disconnected',
                               'checkpointing','closing','destroying','parked'))`, sessionID, err)
		return struct{}{}, err
	})
	return failure
}

// hasPendingStartupDeliveryWith reads only the first unfinished step using
// the pending-session index.
func hasPendingStartupDeliveryWith(connection Queryer, sessionID string) (bool, error) {
	var pending bool
	err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM startup_steps WHERE session_id=?1 AND phase IN ('pending','delivering','accepted','cancelling','rejecting'))", sessionID).Scan(&pending)
	return pending, err
}

// NextStartupDelivery reads only the first unfinished step using the
// pending-session index.
func NextStartupDelivery(sessionID string) (*StartupDelivery, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	delivery, err := scanStartupDelivery(connection.QueryRow("SELECT "+startupDeliveryColumns+" FROM startup_steps WHERE session_id=?1 AND phase IN ('pending','delivering','accepted','cancelling','rejecting') ORDER BY sequence LIMIT 1", sessionID).Scan)
	if found, err := valuesOptional(err); err != nil || !found {
		return nil, err
	}
	return &delivery, nil
}

// StartupStep is one piece of work that waits for a starting session's
// harness.
//
// Both kinds are ordered against each other on purpose: a restored session's
// hand-off is the hidden context its first prompt reads, so it has to be
// installed before any queued prompt is submitted.
//
// It serializes as serde's externally tagged enum: {"<Variant>": <content>}.
// Decode one with UnmarshalStartupStep.
//
//sumtype:decl
type StartupStep interface {
	isStartupStep()
}

type StartupStepInstallHandoff struct {
	Value *core.CanonicalSessionSnapshot
}

type StartupStepPreparedHandoff struct {
	Text string `json:"text"`
}

type StartupStepPrompt struct {
	Text string `json:"text"`
	// Prompt is nil only for text rows persisted before structured startup
	// prompts (Rust's None; serialized as null).
	Prompt              []acpschema.ContentBlock `json:"prompt"`
	EncodedDraft        *string                  `json:"encoded_draft"`
	MoveOperationID     *string                  `json:"move_operation_id"`
	InheritedDraft      *string                  `json:"inherited_draft"`
	DismissPriorityItem *string                  `json:"dismiss_priority_item,omitempty"`
}

type StartupStepConfigure struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Optional bool   `json:"optional"`
}

type StartupStepApiPrompt struct {
	Text string `json:"text"`
}

// StartupStepSessionMessage is a peer message accepted while this session
// was still starting. Delivered after earlier startup steps: through the
// mailbox when the worker can take one, otherwise as the next turn.
// WaitedOnGroup is the startup group this message queued behind, when one was
// still pending. The request id is the command id's SessionMessageTurn
// suffix.
type StartupStepSessionMessage struct {
	SenderID      string  `json:"sender_id"`
	SenderTitle   string  `json:"sender_title"`
	Text          string  `json:"text"`
	CreatedAtMs   uint64  `json:"created_at_ms"`
	WaitedOnGroup *string `json:"waited_on_group"`
}

func (StartupStepInstallHandoff) isStartupStep()  {}
func (StartupStepPreparedHandoff) isStartupStep() {}
func (StartupStepPrompt) isStartupStep()          {}
func (StartupStepConfigure) isStartupStep()       {}
func (StartupStepApiPrompt) isStartupStep()       {}
func (StartupStepSessionMessage) isStartupStep()  {}

// startupStepJSON writes serde's externally tagged form {"<variant>":content}.
func startupStepJSON(variant string, content any) ([]byte, error) {
	encoded, err := databaseMarshalJSON(content)
	if err != nil {
		return nil, err
	}
	name, err := databaseMarshalJSON(variant)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(name)+len(encoded)+3)
	out = append(out, '{')
	out = append(out, name...)
	out = append(out, ':')
	out = append(out, encoded...)
	return append(out, '}'), nil
}

func (v StartupStepInstallHandoff) MarshalJSON() ([]byte, error) {
	return startupStepJSON("InstallHandoff", v.Value)
}

func (v StartupStepPreparedHandoff) MarshalJSON() ([]byte, error) {
	type plain StartupStepPreparedHandoff
	return startupStepJSON("PreparedHandoff", plain(v))
}

func (v StartupStepPrompt) MarshalJSON() ([]byte, error) {
	// Prompt is Rust's Option<Vec<ContentBlock>>: nil encodes as null while a
	// non-nil empty slice encodes as []. core.SerdeJSON turns plain nil slices
	// into [], so marshal Prompt through a pointer to preserve None vs Some([]).
	var prompt *[]acpschema.ContentBlock
	if v.Prompt != nil {
		blocks := v.Prompt
		prompt = &blocks
	}
	return startupStepJSON("Prompt", struct {
		Text                string                    `json:"text"`
		Prompt              *[]acpschema.ContentBlock `json:"prompt"`
		EncodedDraft        *string                   `json:"encoded_draft"`
		MoveOperationID     *string                   `json:"move_operation_id"`
		InheritedDraft      *string                   `json:"inherited_draft"`
		DismissPriorityItem *string                   `json:"dismiss_priority_item,omitempty"`
	}{
		Text:                v.Text,
		Prompt:              prompt,
		EncodedDraft:        v.EncodedDraft,
		MoveOperationID:     v.MoveOperationID,
		InheritedDraft:      v.InheritedDraft,
		DismissPriorityItem: v.DismissPriorityItem,
	})
}

func (v StartupStepConfigure) MarshalJSON() ([]byte, error) {
	type plain StartupStepConfigure
	return startupStepJSON("Configure", plain(v))
}

func (v StartupStepApiPrompt) MarshalJSON() ([]byte, error) {
	type plain StartupStepApiPrompt
	return startupStepJSON("ApiPrompt", plain(v))
}

func (v StartupStepSessionMessage) MarshalJSON() ([]byte, error) {
	type plain StartupStepSessionMessage
	return startupStepJSON("SessionMessage", plain(v))
}

// startupStepFields decodes a struct variant's content as an object and
// checks that every required field is present, as serde does.
func startupStepFields(content json.RawMessage, variant string, required ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(content, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, fmt.Errorf("invalid type: null, expected struct variant StartupStep::%s", variant)
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return nil, fmt.Errorf("missing field `%s`", name)
		}
	}
	return fields, nil
}

// UnmarshalStartupStep decodes serde's externally tagged StartupStep.
// Unknown fields inside a variant are ignored, as serde does without
// deny_unknown_fields.
func UnmarshalStartupStep(data []byte) (StartupStep, error) {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(data, &outer); err != nil {
		return nil, err
	}
	if len(outer) != 1 {
		return nil, errors.New("invalid type: map, expected map with a single key")
	}
	var variant string
	var content json.RawMessage
	for name, value := range outer {
		variant, content = name, value
	}
	switch variant {
	case "InstallHandoff":
		if bytes.Equal(bytes.TrimSpace(content), []byte("null")) {
			return nil, errors.New("invalid type: null, expected struct CanonicalSessionSnapshot")
		}
		snapshot := new(core.CanonicalSessionSnapshot)
		if err := json.Unmarshal(content, snapshot); err != nil {
			return nil, err
		}
		return StartupStepInstallHandoff{Value: snapshot}, nil
	case "PreparedHandoff":
		if _, err := startupStepFields(content, variant, "text"); err != nil {
			return nil, err
		}
		var step StartupStepPreparedHandoff
		type plain StartupStepPreparedHandoff
		if err := json.Unmarshal(content, (*plain)(&step)); err != nil {
			return nil, err
		}
		return step, nil
	case "Prompt":
		if _, err := startupStepFields(content, variant, "text"); err != nil {
			return nil, err
		}
		var step StartupStepPrompt
		type plain StartupStepPrompt
		if err := json.Unmarshal(content, (*plain)(&step)); err != nil {
			return nil, err
		}
		return step, nil
	case "Configure":
		if _, err := startupStepFields(content, variant, "key", "value", "optional"); err != nil {
			return nil, err
		}
		var step StartupStepConfigure
		type plain StartupStepConfigure
		if err := json.Unmarshal(content, (*plain)(&step)); err != nil {
			return nil, err
		}
		return step, nil
	case "ApiPrompt":
		if _, err := startupStepFields(content, variant, "text"); err != nil {
			return nil, err
		}
		var step StartupStepApiPrompt
		type plain StartupStepApiPrompt
		if err := json.Unmarshal(content, (*plain)(&step)); err != nil {
			return nil, err
		}
		return step, nil
	case "SessionMessage":
		if _, err := startupStepFields(content, variant, "sender_id", "sender_title", "text", "created_at_ms"); err != nil {
			return nil, err
		}
		var step StartupStepSessionMessage
		type plain StartupStepSessionMessage
		if err := json.Unmarshal(content, (*plain)(&step)); err != nil {
			return nil, err
		}
		return step, nil
	default:
		return nil, fmt.Errorf("unknown variant `%s`, expected one of `InstallHandoff`, `PreparedHandoff`, `Prompt`, `Configure`, `ApiPrompt`, `SessionMessage`", variant)
	}
}

// StartFollowup is configuration and a first prompt to apply once a newly
// created session's harness is ready. Served in M2.
type StartFollowup struct {
	Model    *string
	Effort   *string
	Prompt   *string
	FastMode bool
}

// StartupStepID is one startup step's durable command id. The worker relay
// accepts only ASCII alphanumerics, '-' and '_' in a command id, so the step
// key is joined with '-', never ':': a rejected id leaves mj new --model and
// every spawned child waiting forever for a step the worker will never admit.
func StartupStepID(groupID, key string) string {
	return groupID + "-" + key
}

// StartupStepEntry is one of APIFollowupSteps's steps with its command id
// (Rust's (String, StartupStep)).
type StartupStepEntry struct {
	CommandID string
	Step      StartupStep
}

// APIFollowupSteps is the startup steps that apply followup, in order.
func APIFollowupSteps(groupID string, followup StartFollowup) []StartupStepEntry {
	var steps []StartupStepEntry
	for _, setting := range []struct {
		key   string
		value *string
	}{{"model", followup.Model}, {"effort", followup.Effort}} {
		if setting.value != nil {
			steps = append(steps, StartupStepEntry{StartupStepID(groupID, setting.key), StartupStepConfigure{Key: setting.key, Value: *setting.value}})
		}
	}
	if followup.FastMode {
		steps = append(steps, StartupStepEntry{StartupStepID(groupID, "fast-mode"), StartupStepConfigure{Key: "fast-mode", Value: "on", Optional: true}})
	}
	if followup.Prompt != nil {
		steps = append(steps, StartupStepEntry{StartupStepID(groupID, "prompt"), StartupStepApiPrompt{Text: *followup.Prompt}})
	}
	return steps
}

// EncodeStartupDeliveries prepares the initial queue for registration.
func EncodeStartupDeliveries(sessionID string, groupID *string, steps []StartupStepEntry) ([]StartupDelivery, error) {
	deliveries := make([]StartupDelivery, 0, len(steps))
	for _, step := range steps {
		stepJSON, err := core.SerdeJSON(step.Step)
		if err != nil {
			return nil, err
		}
		deliveries = append(deliveries, StartupDelivery{
			SessionID:       sessionID,
			CommandID:       step.CommandID,
			StepJSON:        string(stepJSON),
			Phase:           "pending",
			GroupID:         groupID,
			AcceptedOrdinal: nil,
			Error:           nil,
		})
	}
	return deliveries, nil
}
