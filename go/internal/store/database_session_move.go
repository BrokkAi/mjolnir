// Port of mj-store/src/database/session_move.rs.

// Move intent uses the same guarded writer as session lifecycle transitions.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func RetainedMoveSources(sessionID string) ([]core.RetainedMoveSource, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := environmentTextRows(connection, 4, "SELECT operation_id, source_json, exclusions_json, created_at FROM retained_move_sources WHERE session_id=?1 ORDER BY created_at", sessionID)
	if err != nil {
		return nil, err
	}
	sources := make([]core.RetainedMoveSource, 0, len(rows))
	for _, row := range rows {
		source := core.RetainedMoveSource{OperationID: row[0], SessionID: sessionID, CreatedAt: row[3]}
		if err := json.Unmarshal([]byte(row[1]), &source.Source); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(row[2]), &source.Exclusions); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func ForgetRetainedMoveSource(operationID string) error {
	_, err := submitDatabaseWrite("forget_retained_move_source", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM retained_move_sources WHERE operation_id=?1", operationID)
		return struct{}{}, err
	})
	return err
}

// RemoveRevokedMoveGrantedKeys atomically removes revoked ephemeral SSH
// credentials from whichever MoveOperation row is currently persisted for
// sessionID, without overwriting any other field (so background cleanup can
// never clobber a newer Move admitted concurrently for the same session).
//
// It returns the persisted grants this call removed, taken from the row read
// inside the transaction and only after the commit succeeds. It returns nil
// when nothing matched (no Move, a replaced Move, or grants an earlier call
// already removed) and on any failure, so a caller can act on exactly the
// grants this call retired.
//
// When finishedOnly is true, the decision is made on the same row in the same
// transaction: a Move whose persisted phase is active keeps its grants, since
// a newer Move may have admitted them after the caller looked. A row whose
// phase is not a current active phase (finished, or a legacy or malformed
// row recovery is cleaning up) is cleaned as before.
func RemoveRevokedMoveGrantedKeys(sessionID string, revoked []core.GrantedMoveKey, updatedAt string, finishedOnly bool) ([]core.GrantedMoveKey, error) {
	if len(revoked) == 0 {
		return nil, nil
	}
	revoked = slices.Clone(revoked)
	return submitDatabaseWrite("remove_revoked_move_granted_keys", func(connection *Connection) ([]core.GrantedMoveKey, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		current, err := loadMoveGrantedKeysWith(tx, sessionID)
		if err != nil || current == nil {
			return nil, err
		}
		if finishedOnly && current.Active {
			return nil, nil
		}
		var removed []core.GrantedMoveKey
		kept := make([]core.GrantedMoveKey, 0, len(current.Keys))
		for _, key := range current.Keys {
			if slices.ContainsFunc(revoked, func(candidate core.GrantedMoveKey) bool {
				return reflect.DeepEqual(candidate, key)
			}) {
				removed = append(removed, key)
			} else {
				kept = append(kept, key)
			}
		}
		if len(removed) == 0 {
			return nil, nil
		}
		encoded, err := databaseMarshalJSON(kept)
		if err != nil {
			return nil, err
		}
		result, err := tx.Exec(`UPDATE session_moves
             SET operation_json=json_set(operation_json, '$.granted_keys', json(?2), '$.updated_at', ?3)
             WHERE session_id=?1 AND operation_id=?4`,
			sessionID, string(encoded), updatedAt, current.OperationID)
		if err != nil {
			return nil, err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if updated != 1 {
			return nil, fmt.Errorf("removing revoked Move grants changed %d rows, want 1", updated)
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return removed, nil
	})
}

// MarkPreparedMoveDestinationReleased records retirement without restoring
// grants revoked by the background sweeper since the caller loaded the Move.
func MarkPreparedMoveDestinationReleased(sessionID, operationID string, destination *core.PreparedMoveDestination, updatedAt string) error {
	encoded, err := databaseMarshalJSON(destination)
	if err != nil {
		return err
	}
	_, err = submitDatabaseWrite("mark_prepared_move_destination_released", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`UPDATE session_moves
                 SET operation_json=json_set(operation_json, '$.prepared_destination', json(?2), '$.updated_at', ?3)
                 WHERE session_id=?1 AND operation_id=?4`,
			sessionID, string(encoded), updatedAt, operationID)
		return struct{}{}, err
	})
	return err
}

func SaveMoveOperation(operation *core.MoveOperation) error {
	_, err := submitDatabaseWrite("save_move_operation", func(connection *Connection) (struct{}, error) {
		return struct{}{}, saveMoveOperationWith(connection, operation)
	})
	return err
}

// ParkedMoveResult holds the boot outcome and session from the same transaction.
type ParkedMoveResult struct {
	Move    *core.MoveOperation
	Session *core.SessionRecord
}

// RecordParkedMoveAttempt returns nil before the wake commits or after rollback,
// when the lifecycle still owns the outcome. After wake, only boot settlement
// can finish the Move. An interruption must not change the session revision
// used to confirm target loss or overwrite a concurrent settlement.
func RecordParkedMoveAttempt(sessionID, operationID string, interruption *string) (*ParkedMoveResult, error) {
	return submitDatabaseWrite("record parked Move attempt", func(connection *Connection) (*ParkedMoveResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		move, err := loadMoveOperationWith(tx, sessionID)
		if err != nil {
			return nil, err
		}
		if move == nil || move.OperationID != operationID {
			return nil, errors.New("parked Move disappeared or was replaced")
		}
		session, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil {
			return nil, err
		}
		if session == nil {
			return nil, errors.New("Move session disappeared")
		}
		// The lifecycle still handles a wake that never committed or that
		// returned to Parked (Error for a child whose directory vanished).
		if move.IsActive() && !move.StartsParkedSession(session.State) {
			return nil, nil
		}
		if move.IsActive() && interruption != nil {
			move.Error = interruption
			move.UpdatedAt = core.FormatChronoRFC3339(time.Now())
			if _, err := tx.Exec(`UPDATE session_moves SET operation_json=json_set(operation_json, '$.error', ?2, '$.updated_at', ?3)
					WHERE session_id=?1`, sessionID, *interruption, move.UpdatedAt); err != nil {
				return nil, err
			}
		}
		return &ParkedMoveResult{Move: move, Session: session}, tx.Commit()
	})
}

// CompleteInPlaceMove records that an in-place Move finished and queues the
// conversation's line that says so, atomically. The caller has released the
// destination's queue, or seen a parked session's destination start.
func CompleteInPlaceMove(operation *core.MoveOperation) error {
	if !operation.InPlace || operation.Phase != core.MovePhaseCompleted || !operation.QueueAdmissionFinished {
		return errors.New("in-place Move is not finished")
	}
	return SaveMoveOperationWithNotice(operation, core.InPlaceMoveFinished)
}

// SaveMoveOperationWithNotice queues the settlement's line in the same
// transaction as the Move. Later saves of the same Move must not repeat it.
func SaveMoveOperationWithNotice(operation *core.MoveOperation, notice core.InPlaceMoveNotice) error {
	_, err := submitDatabaseWrite("save Move with notice", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := saveMoveAndNoticeWith(tx, operation, notice); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func saveMoveAndNoticeWith(tx *Transaction, operation *core.MoveOperation, notice core.InPlaceMoveNotice) error {
	if err := saveMoveOperationWith(tx, operation); err != nil {
		return err
	}
	words := operation.SwitchedInPlaceNotice(notice)
	if words == nil {
		return nil
	}
	_, err := insertSessionNoticeAs(tx, operation.NoticeCommandID(), operation.Selection.SessionID, words.English(), words)
	return err
}

// FinishMoveQueueAdmission completes queue admission and releases the source
// generation atomically. An in-place Move from an earlier release finishes
// here, so its line for the conversation is queued too.
func FinishMoveQueueAdmission(operation *core.MoveOperation) error {
	if !operation.QueueAdmissionFinished {
		return errors.New("Move queue admission is not finished")
	}
	operationCopy := *operation
	_, err := submitDatabaseWrite("finish Move queue admission", func(connection *Connection) (struct{}, error) {
		return struct{}{}, finishMoveQueueAdmissionWith(connection, &operationCopy)
	})
	return err
}

// CommitMoveSourceRetired commits source retirement and seals the final
// generation together.
func CommitMoveSourceRetired(operation *core.MoveOperation) error {
	if operation.Phase != core.MovePhaseSourceRetired {
		return errors.New("Move source is not retired")
	}
	operationCopy := *operation
	_, err := submitDatabaseWrite("commit Move source retirement", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		var generation int64
		err = tx.QueryRow("SELECT generation FROM session_suspend_generations WHERE session_id=?1", operationCopy.Selection.SessionID).Scan(&generation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, err
		}
		if err == nil {
			sealed, err := SealPublishedGeneration(tx, operationCopy.Selection.SessionID, generation)
			if err != nil {
				return struct{}{}, err
			}
			if !sealed {
				return struct{}{}, errors.New("Move generation is no longer published")
			}
		}
		if err := saveMoveOperationWith(tx, &operationCopy); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// discardMoveQueue clears the queue the person chose to discard. The started
// work the Move carried is at the destination, so its rows stay.
func discardMoveQueue(tx *Transaction, operation *core.MoveOperation) error {
	sessionID := operation.Selection.SessionID
	var kept []core.MaterializedQueuedPrompt
	if preparation := operation.AcceptedPreparation; preparation != nil && len(preparation.CarriedCommands) != 0 {
		carried := make(map[string]struct{}, len(preparation.CarriedCommands))
		for i := range preparation.CarriedCommands {
			carried[preparation.CarriedCommands[i].CommandID] = struct{}{}
		}
		queued, err := readMaterializedQueuedPrompts(tx, sessionID)
		if err != nil {
			return err
		}
		for i := range queued {
			if _, ok := carried[queued[i].CommandID]; ok {
				kept = append(kept, queued[i])
			}
		}
	}
	return replaceMaterializedQueue(tx, sessionID, kept)
}

func finishMoveQueueAdmissionWith(connection *Connection, operation *core.MoveOperation) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveMoveAndNoticeWith(tx, operation, core.InPlaceMoveFinished); err != nil {
		return err
	}
	if operation.Queue == core.ResumeQueueDispositionDiscard {
		if err := discardMoveQueue(tx, operation); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", operation.Selection.SessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// AcceptMoveOperation records the person's requests atomically with
// acceptance of the Move intent. dropped is as for updateMoveRequests, but a
// Move to a new environment keeps those settings until
// CommitMoveDestinationOwns.
func AcceptMoveOperation(operation *core.MoveOperation, newMove bool, dropped *l10n.Message) error {
	_, err := submitDatabaseWrite("accept Move", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := ensureNoPeerContainerUpgrade(tx, operation.Selection.SessionID); err != nil {
			return struct{}{}, err
		}
		if operation.InPlace || dropped == nil {
			if err := updateMoveRequests(tx, operation.OperationID, &operation.Selection, dropped); err != nil {
				return struct{}{}, err
			}
		}
		if newMove && !operation.InPlace {
			report, err := loadSubagentReportWith(tx, operation.Selection.SessionID)
			if err != nil {
				return struct{}{}, err
			}
			operation.SourceReport = &core.MoveSourceReport{}
			if report != nil {
				operation.SourceReport.Directory = report.ReportDir
			}
		}
		// The persisted grants are the only record of credentials still owed
		// revocation. Read them here, in the transaction that replaces the
		// row, so neither a new Move nor a retry can resurrect grants that
		// background cleanup retired after the caller loaded its copy.
		current, err := loadMoveGrantedKeysWith(tx, operation.Selection.SessionID)
		if err != nil {
			return struct{}{}, err
		}
		operation.GrantedKeys = []core.GrantedMoveKey{}
		if current != nil {
			operation.GrantedKeys = current.Keys
		}
		if err := saveMoveOperationWith(tx, operation); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// AcceptUnchangedMove: an unchanged Move still accepts the person's explicit
// next-creation choices. dropped is as for updateMoveRequests.
func AcceptUnchangedMove(operationID string, selection *core.MoveSelection, dropped *l10n.Message) error {
	_, err := submitDatabaseWrite("accept unchanged Move", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := updateMoveRequests(tx, operationID, selection, dropped); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// updateMoveRequests saves the container settings a Move asks for. When that
// removes settings the session had saved, dropped says so, and the line for the
// conversation is queued in the same transaction: afterwards nothing records
// what the settings were, so a recovered Move could not word it. The daemon
// delivers it under the Move's own command ID, so it is recorded once.
func updateMoveRequests(tx *Transaction, operationID string, selection *core.MoveSelection, dropped *l10n.Message) error {
	if dropped != nil {
		if _, err := insertSessionNoticeAs(tx, core.MoveSettingsNoticeCommandID(operationID), selection.SessionID, dropped.English(), dropped); err != nil {
			return err
		}
	}
	var allocation *core.SessionResourceAllocation
	switch {
	case selection.ClearResourceAllocation:
		var cleared core.SessionResourceAllocation
		allocation = &cleared
	case selection.ResourceAllocation != nil:
		requested := selection.ResourceAllocation
		allocation = &requested
	}
	return updateContainerRequests(tx, selection.SessionID, allocation, selection.AdditionalMounts)
}

// AdoptMoveDestination publishes the resumed session and the in-place Move's
// commitment together, including any change of native session ID.
func AdoptMoveDestination(operation *core.MoveOperation, session *core.SessionRecord) error {
	sessionCopy, moveCopy := *session, *operation
	_, err := submitDatabaseWrite("adopt_move_destination", func(*Connection) (unitResult, error) {
		return unitResult{}, saveResumedSessionInEnvironmentTo(DatabasePath(), &sessionCopy, nil, nil, nil, nil, nil, &moveCopy)
	})
	return err
}

// SaveMoveOutcome publishes a Move result and its session message as one
// committed outcome. A failed rollback can settle its own Closing record as
// retryable Error. Other session fields retain the values written by their
// own owners. fact is the kind and words recorded with lastError, when it
// has them.
func SaveMoveOutcome(operation *core.MoveOperation, lastError *string, fact *core.KindedSessionFailure, failClosingSource bool, notice core.InPlaceMoveNotice) (bool, error) {
	return submitDatabaseWrite("save_move_outcome", func(connection *Connection) (bool, error) {
		return saveMoveOutcomeWith(connection, operation, lastError, fact, failClosingSource, notice)
	})
}

func saveMoveOutcomeWith(connection *Connection, operation *core.MoveOperation, lastError *string, fact *core.KindedSessionFailure, failClosingSource bool, notice core.InPlaceMoveNotice) (bool, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := saveMoveAndNoticeWith(tx, operation, notice); err != nil {
		return false, err
	}
	result, err := tx.Exec("UPDATE sessions SET last_error=?2, updated_at=?3 WHERE session_id=?1",
		operation.Selection.SessionID, lastError, operation.UpdatedAt)
	if err != nil {
		return false, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if updated != 1 {
		return false, errors.New("Move outcome session is missing")
	}
	if lastError != nil {
		published := core.SessionRecord{ID: operation.Selection.SessionID, LastError: lastError, LastFailure: fact}
		if err := saveFailureFact(tx, &published); err != nil {
			return false, err
		}
	}
	failedClosingSource := false
	if failClosingSource {
		result, err := tx.Exec("UPDATE sessions SET state='error', close_kind=NULL, closing_consent=NULL WHERE session_id=?1 AND state='closing' AND (?2=0 OR EXISTS (SELECT 1 FROM session_moves WHERE session_id=?1 AND operation_id=?3 AND close_requested_operation_id IS NOT operation_id))",
			operation.Selection.SessionID, operation.InPlace, operation.OperationID)
		if err != nil {
			return false, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		failedClosingSource = changed != 0
		// A missing source failed before the Move sealed a copy. Release
		// its rollback pin in the same transaction that ends Closing.
		if failedClosingSource && !operation.InPlace && operation.RecoverySession == nil && !operation.CheckpointRetained() {
			if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", operation.Selection.SessionID); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return failedClosingSource, nil
}

// saveMoveOperationWith writes the intent in the caller's transaction, or in
// its own when connection is a *Connection outside one (Rust checks
// is_autocommit).
func saveMoveOperationWith(connection Queryer, operation *core.MoveOperation) error {
	if outer, ok := connection.(*Connection); ok && outer.isAutocommit() {
		tx, err := outer.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := saveMoveOperationWith(tx, operation); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := recordPreparedMoveEnvironment(connection, operation); err != nil {
		return err
	}
	encoded, err := databaseMarshalJSON(operation)
	if err != nil {
		return err
	}
	if _, err := connection.Exec(`INSERT INTO session_moves(session_id, operation_id, operation_json,source_environment_id)
         VALUES (?1, ?2, ?3,(SELECT environment_id FROM environment_bindings WHERE session_id=?1))
         ON CONFLICT(session_id) DO UPDATE SET source_environment_id=CASE WHEN session_moves.operation_id=excluded.operation_id THEN session_moves.source_environment_id ELSE excluded.source_environment_id END,
             operation_id=excluded.operation_id,
             operation_json=CASE WHEN session_moves.operation_id=excluded.operation_id
                 AND json_extract(session_moves.operation_json, '$.cancellation_requested')=1
                 THEN json_set(excluded.operation_json, '$.cancellation_requested', json('true'))
                 ELSE excluded.operation_json END`,
		operation.Selection.SessionID, operation.OperationID, string(encoded)); err != nil {
		return err
	}
	return refuseFailedMoveStartupPromptsWith(connection, operation.Selection.SessionID)
}

func LoadMoveOperation(sessionID string) (*core.MoveOperation, error) {
	committed, err := WriterCommittedState()
	if err != nil {
		return nil, err
	}
	if committed != nil {
		// Every reader shares a published record, so it never changes. The
		// caller gets its own, pointers and all, to edit and save.
		return core.DeepClone(committed.Moves.GetShared(sessionID)), nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadMoveOperationWith(connection, sessionID)
}

// MoveGrantedKeys is a Move's operation id and the credentials it granted
// (Rust returns these as an (operation id, keys) pair).
type MoveGrantedKeys struct {
	OperationID string
	Keys        []core.GrantedMoveKey
	// Active is whether the persisted phase is a current active MovePhase.
	// A legacy or malformed phase is not active here.
	Active bool
}

// LoadMoveGrantedKeys reads credential ownership even when a Move's recovery
// snapshot names an unsupported harness. Legacy rows without grants have no
// credentials here. Nil when the session has no Move.
func LoadMoveGrantedKeys(sessionID string) (*MoveGrantedKeys, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadMoveGrantedKeysWith(connection, sessionID)
}

func loadMoveGrantedKeysWith(connection Queryer, sessionID string) (*MoveGrantedKeys, error) {
	var operationID string
	var grants, phase *string
	err := connection.QueryRow(`SELECT operation_id, json_extract(operation_json, '$.granted_keys'),
                    json_extract(operation_json, '$.phase')
             FROM session_moves WHERE session_id=?1`, sessionID).Scan(&operationID, &grants, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	keys := []core.GrantedMoveKey{}
	if grants != nil {
		if err := json.Unmarshal([]byte(*grants), &keys); err != nil {
			return nil, err
		}
	}
	active := phase != nil && core.MovePhase(*phase).IsActive()
	return &MoveGrantedKeys{OperationID: operationID, Keys: keys, Active: active}, nil
}

// HasActiveInPlaceMove reports whether a durable in-place Move currently owns
// sub-agent admission closed. A worker actor uses this before repairing a
// closed gate on reconnect: an in-flight Move persists its phase before
// closing admission, so the durable row keeps reconnect repair from
// reopening it prematurely.
func HasActiveInPlaceMove(sessionID string) (bool, error) {
	operation, err := LoadMoveOperation(sessionID)
	if err != nil {
		return false, err
	}
	return operation != nil && moveHoldsSubagentGate(operation), nil
}

func moveHoldsSubagentGate(operation *core.MoveOperation) bool {
	return operation.InPlace && operation.IsActive()
}

func loadMoveOperationWith(connection Queryer, sessionID string) (*core.MoveOperation, error) {
	var text string
	err := connection.QueryRow("SELECT operation_json FROM session_moves WHERE session_id=?1", sessionID).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeMoveOperation(connection, sessionID, text), nil
}

// resolveCancelledMoveForCloseWith releases only the cancelled Move's restore
// authority. Placement ownership has already been settled; do not adopt or
// recreate it while resolving.
func resolveCancelledMoveForCloseWith(connection Queryer, sessionID, operationID, updatedAt string) error {
	operation, err := loadMoveOperationWith(connection, sessionID)
	if err != nil {
		return err
	}
	if operation == nil {
		return errors.New("superseded Move disappeared before close publication")
	}
	if operation.OperationID != operationID || operation.Phase != core.MovePhaseCancelled || operation.QueueAdmissionStarted {
		return errors.New("superseded Move no longer permits close settlement")
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindQueueAdmissionFinished})
	operation.UpdatedAt = updatedAt
	encoded, err := databaseMarshalJSON(operation)
	if err != nil {
		return err
	}
	_, err = connection.Exec("UPDATE session_moves SET operation_json=?2, close_requested_operation_id=NULL WHERE session_id=?1",
		sessionID, string(encoded))
	return err
}

// decodeMoveOperation decodes one stored move intent, or nil when it no
// longer decodes.
//
// A move intent recorded before a harness was removed keeps that harness in
// its recovery snapshot, so it fails to decode under a binary that no longer
// knows the harness. Nothing deletes a completed intent, so such rows linger
// indefinitely (BrokkAi/mjolnir#1026). Every reader asks the same question,
// "is there a move to act on for this session?", and a move whose snapshot
// names a removed harness cannot be acted on, so all readers treat the row as
// absent with a warning rather than failing the operation that asked, whether
// that is daemon startup, a stop, a checkpoint, or a new move.
func decodeMoveOperation(connection Queryer, sessionID, text string) *core.MoveOperation {
	normalized, err := normalizeStoredMove(connection, sessionID, text)
	if err == nil {
		var operation core.MoveOperation
		if err = json.Unmarshal([]byte(normalized), &operation); err == nil {
			return &operation
		}
	}
	slog.Log(context.Background(), moveDecodeLogLevel(err), "durable move intent no longer decodes; treating it as absent (its harness may have been removed)",
		"session_id", sessionID, "error", err)
	return nil
}

func moveDecodeLogLevel(err error) slog.Level {
	var unknown *core.UnknownHarnessKindError
	if errors.As(err, &unknown) {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

// normalizeStoredMove: older Move intents can hold the opt-in in the sealed
// selection, its preparation receipt, and the rollback snapshot. Translate
// those stored fields at the reader boundary so strict public requests keep
// one policy.
func normalizeStoredMove(connection Queryer, sessionID, text string) (string, error) {
	if !strings.Contains(text, `"supervisors"`) {
		return text, nil
	}
	intent, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		return "", err
	}
	object, ok := intent.(jsonvalue.Object)
	if !ok {
		return text, nil
	}
	if snapshot, ok := object.Get("recovery_session"); ok {
		if err := foldOrchestrators(&snapshot, nil); err != nil {
			return "", err
		}
		object.Set("recovery_session", snapshot)
	}
	var sourcePolicy any
	recovery, _ := object.Get("recovery_session")
	if policy, ok := jsonValueGet(recovery, "subagents"); ok && policy != nil {
		sourcePolicy = policy
	} else {
		stored, err := environmentOptionalString(connection, "SELECT subagents FROM sessions WHERE session_id=?1", sessionID)
		if err != nil {
			return "", err
		}
		if stored != nil {
			if sourcePolicy, err = jsonvalue.Parse([]byte(*stored)); err != nil {
				return "", err
			}
		}
	}
	if selection, ok := object.Get("selection"); ok {
		if err := foldOrchestrators(&selection, sourcePolicy); err != nil {
			return "", err
		}
		object.Set("selection", selection)
	}
	if preparation, ok := object.Get("accepted_preparation"); ok {
		if prepared, ok := preparation.(jsonvalue.Object); ok {
			if selection, ok := prepared.Get("selection"); ok {
				if err := foldOrchestrators(&selection, sourcePolicy); err != nil {
					return "", err
				}
				prepared.Set("selection", selection)
				object.Set("accepted_preparation", prepared)
			}
		}
	}
	normalized, err := jsonvalue.Marshal(object)
	if err != nil {
		return "", err
	}
	return string(normalized), nil
}

// foldOrchestrators is normalize_stored_move's inner fold_orchestrators:
// record and sourcePolicy are jsonvalue-form values, and record is changed
// in place.
func foldOrchestrators(record *any, sourcePolicy any) error {
	object, ok := (*record).(jsonvalue.Object)
	if !ok {
		return nil
	}
	enabledValue, present := object.Get("supervisors")
	object.Delete("supervisors")
	*record = object
	if !present || enabledValue == nil {
		return nil
	}
	enabled, ok := enabledValue.(bool)
	if !ok {
		return fmt.Errorf("invalid type: %s, expected a boolean", jsonValueKind(enabledValue))
	}
	policy, ok := object.Get("subagents")
	if !ok || policy == nil {
		policy = sourcePolicy
	}
	if policy == nil {
		return nil
	}
	encoded, err := jsonvalue.Marshal(policy)
	if err != nil {
		return err
	}
	parsed, err := core.ParseStoredPolicy(string(encoded))
	if err != nil {
		return err
	}
	if parsed.Mode == core.SubagentPolicyMjolnir {
		parsed.Orchestrators = enabled
		encoded, err := json.Marshal(parsed)
		if err != nil {
			return err
		}
		value, err := jsonvalue.Parse(encoded)
		if err != nil {
			return err
		}
		object.Set("subagents", value)
		*record = object
	}
	return nil
}

func LoadMoveOperations() ([]core.MoveOperation, error) {
	committed, err := WriterCommittedState()
	if err != nil {
		return nil, err
	}
	if committed != nil {
		// The caller's own copies, as LoadMoveOperation gives.
		return core.DeepClone(slices.Collect(committed.Moves.IntoValues())), nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadMoveOperationsWith(connection)
}

// LegacyMoveOperationRow is one pre-148 session_moves row: the session it
// belongs to and its legacy intent.
type LegacyMoveOperationRow struct {
	SessionID string
	Operation core.LegacyMoveOperation
}

// LoadLegacyMoveOperations loads any pre-148 LegacyMoveOperation rows still
// present in session_moves so startup recovery can roll back source-owned
// moves or finish forward destination-owned moves.
func LoadLegacyMoveOperations() ([]LegacyMoveOperationRow, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := environmentTextRows(connection, 2, "SELECT session_id, operation_json FROM session_moves ORDER BY session_id")
	if err != nil {
		return nil, err
	}
	legacy := []LegacyMoveOperationRow{}
	for _, row := range rows {
		sessionID, text := row[0], row[1]
		normalized, err := normalizeStoredMove(connection, sessionID, text)
		if err != nil {
			continue
		}
		stored, err := core.DecodeStoredMoveOperationJSON(normalized)
		if err == nil && stored.Legacy != nil {
			legacy = append(legacy, LegacyMoveOperationRow{SessionID: sessionID, Operation: *stored.Legacy})
		}
	}
	return legacy, nil
}

// DeleteMoveOperation deletes a settled legacy MoveOperation row after
// startup recovery.
func DeleteMoveOperation(sessionID string) error {
	_, err := submitDatabaseWrite("delete_move_operation", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM session_moves WHERE session_id = ?1", sessionID)
		return struct{}{}, err
	})
	return err
}

// CommitMoveDestinationOwns is the single-transaction commit point for a
// cross-target Move: moves the operation to DestinationOwns and updates the
// session's placement to the destination. dropped is as for
// updateMoveRequests: a Move that fails before this point returns the session
// to its source, which keeps its settings.
func CommitMoveDestinationOwns(operation *core.MoveOperation, destinationSession *core.SessionRecord, dropped *l10n.Message) error {
	if operation.Phase != core.MovePhaseDestinationOwns {
		return errors.New("commit_move_destination_owns requires MovePhase::DestinationOwns")
	}
	_, err := submitDatabaseWrite("commit_move_destination_owns", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := updateLifecycleFields(tx, destinationSession); err != nil {
			return struct{}{}, err
		}
		if err := replaceTargets(tx, destinationSession); err != nil {
			return struct{}{}, err
		}
		if dropped != nil {
			if err := updateMoveRequests(tx, operation.OperationID, &operation.Selection, dropped); err != nil {
				return struct{}{}, err
			}
		}
		if err := saveMoveOperationWith(tx, operation); err != nil {
			return struct{}{}, err
		}
		var purged []string
		if !operation.InPlace {
			var destinationEnvironment string
			if err := tx.QueryRow("SELECT environment_id FROM environment_bindings WHERE session_id=?1",
				destinationSession.ID).Scan(&destinationEnvironment); err != nil {
				return struct{}{}, err
			}
			if purged, err = purgeBorrowedDescendantsInTx(tx, destinationSession.ID, &destinationEnvironment); err != nil {
				return struct{}{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return struct{}{}, err
		}
		unlinkDeletedSessions(DatabasePath(), purged)
		return struct{}{}, nil
	})
	return err
}

// CommitInPlaceDispatchReleased is the single-transaction durable transition
// for an in-place same-target Move recording DispatchReleased before telling
// the worker to release its hold.
func CommitInPlaceDispatchReleased(operation *core.MoveOperation) error {
	if operation.Phase != core.MovePhaseDispatchReleased {
		return errors.New("commit_in_place_dispatch_released requires MovePhase::DispatchReleased")
	}
	_, err := submitDatabaseWrite("commit_in_place_dispatch_released", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := saveMoveOperationWith(tx, operation); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// exactMoveCloseIntent is the Move machine's reading of Move and close
// intent together; an unmatched/stale close ID is inert.
var exactMoveCloseIntent = core.ExactMoveCloseIntent

// MoveRecoveryOwner is the durable owner of an interrupted Move, shared by
// startup and intent GC (the Move machine's).
type MoveRecoveryOwner = core.MoveRecoveryOwner

const (
	MoveRecoveryOwnerMove  = core.MoveRecoveryOwnerMove
	MoveRecoveryOwnerClose = core.MoveRecoveryOwnerClose
)

// MoveRecoveryOwnerFor is Rust's move_recovery_owner, renamed because the
// type takes the name. False means no owner.
func MoveRecoveryOwnerFor(state *core.SessionState, exactCloseIntent bool) (MoveRecoveryOwner, bool) {
	return core.MoveRecoveryOwnerOf(state, exactCloseIntent)
}

// LoadMoveRecovery is every decodable intent and the operation IDs whose
// close intent exactly matches them.
func LoadMoveRecovery() ([]core.MoveOperation, map[string]struct{}, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, nil, err
	}
	defer connection.Close()
	type moveRow struct {
		sessionID, operationID, text string
		closeID                      *string
	}
	var rows []moveRow
	err = func() error {
		result, err := connection.Query("SELECT session_id, operation_id, operation_json, close_requested_operation_id FROM session_moves ORDER BY session_id")
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			var row moveRow
			if err := result.Scan(&row.sessionID, &row.operationID, &row.text, &row.closeID); err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return result.Err()
	}()
	if err != nil {
		return nil, nil, err
	}
	operations := []core.MoveOperation{}
	closes := map[string]struct{}{}
	for _, row := range rows {
		if operation := decodeMoveOperation(connection, row.sessionID, row.text); operation != nil {
			if exactMoveCloseIntent(operation.OperationID, row.operationID, row.closeID) {
				closes[row.operationID] = struct{}{}
			}
			operations = append(operations, *operation)
		}
	}
	return operations, closes, nil
}

func loadMoveOperationsWith(connection Queryer) ([]core.MoveOperation, error) {
	// The daemon loads every intent at startup, so one undecodable row
	// would otherwise stop the daemon from starting; decodeMoveOperation
	// says why such a row is skipped rather than fatal.
	rows, err := environmentTextRows(connection, 2, "SELECT session_id, operation_json FROM session_moves ORDER BY session_id")
	if err != nil {
		return nil, err
	}
	operations := []core.MoveOperation{}
	for _, row := range rows {
		if operation := decodeMoveOperation(connection, row[0], row[1]); operation != nil {
			operations = append(operations, *operation)
		}
	}
	return operations, nil
}

// movePathEqual is PathBuf equality: by components, so a repeated or
// trailing separator and an interior "." do not make two paths differ.
func movePathEqual(a, b string) bool {
	components := func(path string) []string {
		separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
		var parts []string
		if path != "" && separator(rune(path[0])) {
			parts = append(parts, "/")
		}
		for index, part := range strings.FieldsFunc(path, separator) {
			if part == "." && !(index == 0 && parts == nil && strings.HasPrefix(path, ".")) {
				continue
			}
			parts = append(parts, part)
		}
		return parts
	}
	return slices.Equal(components(a), components(b))
}

func MoveCheckpointIsRetained(path string) (bool, error) {
	operations, err := LoadMoveOperations()
	if err != nil {
		return false, err
	}
	for i := range operations {
		for _, checkpoint := range operations[i].RetainedArchives() {
			if movePathEqual(checkpoint.ArchivePath, path) {
				return true, nil
			}
		}
	}
	return false, nil
}

// ReapFinishedMoveIntents deletes the rows of finished moves that can no
// longer act, and reports how many went away.
//
// A finished move keeps its row only for what still reads it: the resume
// dialog's "move needs recovery" offer and the viewer's retry projection,
// both of which restore a destination from the move's own checkpoint
// archive. Once that archive is gone the offer cannot do anything, so the row
// is litter every reader has to skip, and a lingering row is what wedged
// daemon startup once its harness was removed (BrokkAi/mjolnir#1026).
//
// MoveOperation.RetainsCheckpoint already draws the line: it is false only
// for a completed or cancelled move that is not mid queue admission. A move
// that is preparing, closing, resuming, starting a queue, failed, or holding
// a partly admitted queue keeps its row however its archive looks. Deleting
// rows needs no migration.
func ReapFinishedMoveIntents() (int, error) {
	return submitDatabaseWrite("reap_finished_move_intents", func(connection *Connection) (int, error) {
		return reapFinishedMoveIntentsWith(connection)
	})
}

func reapFinishedMoveIntentsWith(connection Queryer) (int, error) {
	operations, err := loadMoveOperationsWith(connection)
	if err != nil {
		return 0, err
	}
	reaped := 0
	for i := range operations {
		operation := &operations[i]
		var state, closeID *string
		if err := connection.QueryRow("SELECT s.state, m.close_requested_operation_id FROM session_moves m LEFT JOIN sessions s ON s.session_id=m.session_id WHERE m.session_id=?1 AND m.operation_id=?2",
			operation.Selection.SessionID, operation.OperationID).Scan(&state, &closeID); err != nil {
			return 0, err
		}
		var stored *core.SessionState
		if state != nil {
			value := storedSessionState(*state)
			stored = &value
		}
		if _, owned := MoveRecoveryOwnerFor(stored, exactMoveCloseIntent(operation.OperationID, operation.OperationID, closeID)); owned {
			continue
		}
		ownsPrepared := operation.Phase != core.MovePhaseCompleted &&
			operation.PreparedDestination != nil && operation.PreparedDestination.OwnsResource()
		archivePresent := false
		if artifact := operation.RestoreArtifact(); artifact != nil {
			_, err := os.Stat(artifact.ArchivePath)
			archivePresent = err == nil
		}
		if ownsPrepared || operation.RetainsCheckpoint() || len(operation.GrantedKeys) > 0 || archivePresent {
			continue
		}
		result, err := connection.Exec("DELETE FROM session_moves WHERE session_id=?1 AND operation_id=?2",
			operation.Selection.SessionID, operation.OperationID)
		if err != nil {
			return 0, err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if removed > 0 {
			slog.Debug("reaped the durable row of a finished move whose checkpoint is gone",
				"session_id", operation.Selection.SessionID,
				"operation_id", operation.OperationID,
				"phase", operation.Phase)
			reaped += int(removed)
		}
	}
	return reaped, nil
}

// RequestMoveCancellation marks the Move of sessionID for cancellation.
// With an operation id (RequestMoveCancellationForOperation), only that
// exact row is marked, so a stale caller can never flip the flag on a newer
// Move.
func RequestMoveCancellation(sessionID string) error {
	return requestMoveCancellationFor(sessionID, nil)
}

// RequestMoveCancellationForOperation marks one exact Move operation for
// cancellation. A newer row for the same session is left untouched.
func RequestMoveCancellationForOperation(sessionID, operationID string) error {
	return requestMoveCancellationFor(sessionID, &operationID)
}

func requestMoveCancellationFor(sessionID string, operationID *string) error {
	_, err := submitDatabaseWrite("request_move_cancellation", func(connection *Connection) (struct{}, error) {
		// The read, decision, and update share one write transaction so the
		// selected operation cannot be replaced between them.
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		var selectedID string
		var phase *string
		var inPlace, fenced bool
		err = tx.QueryRow(`SELECT operation_id,
                    CASE WHEN typeof(json_extract(operation_json, '$.phase')) = 'text'
                         THEN json_extract(operation_json, '$.phase') END,
                    COALESCE(json_extract(operation_json, '$.in_place') = 1, 0),
                    json_extract(operation_json, '$.in_place_expected_store_id') IS NOT NULL
             FROM session_moves
             WHERE session_id=?1 AND (?2 IS NULL OR operation_id=?2)`, sessionID, operationID).
			Scan(&selectedID, &phase, &inPlace, &fenced)
		found := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, err
		}
		if found && phase != nil && core.CancellationIsRecordable(*phase, inPlace, fenced) {
			if _, err := tx.Exec(`UPDATE session_moves SET operation_json=json_set(operation_json, '$.cancellation_requested', json('true'))
                 WHERE session_id=?1 AND operation_id=?2`, sessionID, selectedID); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// PendingMoveClose reads the operation and its exact close intent together,
// including when the destination has no target.
func PendingMoveClose(sessionID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var id, raw string
	var closeID *string
	err = connection.QueryRow("SELECT operation_id, operation_json, close_requested_operation_id FROM session_moves WHERE session_id=?1", sessionID).Scan(&id, &raw, &closeID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	operation := decodeMoveOperation(connection, sessionID, raw)
	return operation != nil && !operation.IsResolved() && exactMoveCloseIntent(operation.OperationID, id, closeID), nil
}

// MoveHasCloseRequest is whether this exact Move names the session's close
// intent. One primary-key lookup, so a fenced-recovery check never scans or
// decodes the Move table.
func MoveHasCloseRequest(sessionID, operationID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var requested int64
	err = connection.QueryRow(`SELECT COALESCE(close_requested_operation_id = ?2, 0)
             FROM session_moves WHERE session_id = ?1 AND operation_id = ?2`, sessionID, operationID).Scan(&requested)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return requested != 0, nil
}

func ClearMoveCancellationForRetry(sessionID string) error {
	_, err := submitDatabaseWrite("clear_move_cancellation_for_retry", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("UPDATE session_moves SET operation_json=json_set(operation_json, '$.cancellation_requested', json('false')) WHERE session_id=?1", sessionID)
		return struct{}{}, err
	})
	return err
}

// MovePendingWork reads the confirmation data without loading the
// conversation history: whether a turn is running, and the queued prompts.
func MovePendingWork(sessionID string) (bool, []core.MaterializedQueuedPrompt, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, nil, err
	}
	defer connection.Close()
	running, err := environmentOptionalString(connection, "SELECT execution_state FROM materialized_sessions WHERE session_id=?1", sessionID)
	if err != nil {
		return false, nil, err
	}
	prompts, err := readMaterializedQueuedPrompts(connection, sessionID)
	if err != nil {
		return false, nil, err
	}
	return running != nil && *running == "running", prompts, nil
}

// MoveSourceEnvironment: cleanup uses the accepted source owner, independent
// of the current binding.
func MoveSourceEnvironment(operationID string) (*EnvironmentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	id, err := environmentOptionalString(connection, "SELECT source_environment_id FROM session_moves WHERE operation_id=?1", operationID)
	if err != nil {
		return nil, err
	}
	return environmentByID(connection, id)
}

func RetainedMoveEnvironment(operationID string) (*EnvironmentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	id, err := environmentOptionalString(connection, "SELECT environment_id FROM retained_move_sources WHERE operation_id=?1", operationID)
	if err != nil {
		return nil, err
	}
	return environmentByID(connection, id)
}

// MoveHeldEnvironment is a placement that a Move owns, which may not be the one
// its session's record names.
type MoveHeldEnvironment struct {
	SessionID string
	// Placement always names a target.
	Placement EnvironmentPlacement
	// Retained is a source that a Move of an earlier release kept after it
	// completed; `mj move-sources` deletes it.
	Retained bool
}

// MoveHeldEnvironments is every placement a Move owns. A Move that runs, or
// that keeps its source for a retry, owns the source it accepted and the
// placement its session is bound to now, which is the destination once one is
// reserved. A Move that failed after its destination took over does not need
// its source any more.
func MoveHeldEnvironments() ([]MoveHeldEnvironment, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	var held []MoveHeldEnvironment
	hold := func(sessionID string, retained bool, query, key string) error {
		id, err := environmentOptionalString(connection, query, key)
		if err != nil {
			return err
		}
		environment, err := environmentByID(connection, id)
		if err != nil || environment == nil || environment.Phase == EnvironmentPhaseReclaimed || environment.Placement.Target == nil {
			return err
		}
		held = append(held, MoveHeldEnvironment{SessionID: sessionID, Placement: environment.Placement, Retained: retained})
		return nil
	}
	operations, err := loadMoveOperationsWith(connection)
	if err != nil {
		return nil, err
	}
	for index := range operations {
		operation := &operations[index]
		if !operation.IsActive() && !operation.HoldsSourceEnvironment() {
			continue
		}
		sessionID := operation.Selection.SessionID
		if err := hold(sessionID, false, "SELECT source_environment_id FROM session_moves WHERE operation_id=?1", operation.OperationID); err != nil {
			return nil, err
		}
		if err := hold(sessionID, false, "SELECT environment_id FROM environment_bindings WHERE session_id=?1", sessionID); err != nil {
			return nil, err
		}
	}
	retained, err := environmentTextRows(connection, 2, "SELECT operation_id, session_id FROM retained_move_sources")
	if err != nil {
		return nil, err
	}
	for _, row := range retained {
		if err := hold(row[1], true, "SELECT environment_id FROM retained_move_sources WHERE operation_id=?1", row[0]); err != nil {
			return nil, err
		}
	}
	return held, nil
}

// RecordPendingRetiredLogin records immutable source ownership before
// asking a worker to retire it.
func RecordPendingRetiredLogin(sessionID string, authorization *core.PendingRetiredLogin) error {
	auth := *authorization
	_, err := submitDatabaseWrite("record_pending_retired_login", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`INSERT OR IGNORE INTO pending_retired_logins
             (session_id, operation_id, source_profile_id, harness_kind, store_id)
             VALUES (?1, ?2, ?3, ?4, ?5)`,
			sessionID, auth.OperationID, auth.SourceProfileID, auth.HarnessKind.ID(), auth.StoreID)
		return struct{}{}, err
	})
	return err
}

// PendingRetiredLogins is the session's recorded retirement authority, in
// operation order.
func PendingRetiredLogins(sessionID string) ([]core.PendingRetiredLogin, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	type row struct{ operationID, sourceProfileID, harness, storeID string }
	rows, err := valuesQueryMap(connection, `SELECT operation_id, source_profile_id, harness_kind, store_id
         FROM pending_retired_logins WHERE session_id=?1 ORDER BY operation_id`, []any{sessionID},
		func(rows *sql.Rows) (row, error) {
			var value row
			err := rows.Scan(&value.operationID, &value.sourceProfileID, &value.harness, &value.storeID)
			return value, err
		})
	if err != nil {
		return nil, err
	}
	logins := make([]core.PendingRetiredLogin, 0, len(rows))
	for _, value := range rows {
		harness, err := core.ParseHarnessKind(value.harness)
		if err != nil {
			return nil, err
		}
		logins = append(logins, core.PendingRetiredLogin{
			OperationID:     value.operationID,
			SourceProfileID: value.sourceProfileID,
			HarnessKind:     harness,
			StoreID:         value.storeID,
		})
	}
	return logins, nil
}

func ClearPendingRetiredLogin(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("clear_pending_retired_login", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM pending_retired_logins WHERE session_id=?1 AND operation_id=?2", sessionID, operationID)
		return struct{}{}, err
	})
	return err
}

func RetiredLoginMoveActive(sessionID, operationID string) (bool, error) {
	operation, err := LoadMoveOperation(sessionID)
	if err != nil {
		return false, err
	}
	return operation != nil && operation.OperationID == operationID && operation.IsActive(), nil
}

// loadStoredMoveWith decodes the durable Move without masking invalid rows.
func loadStoredMoveWith(q Queryer, sessionID string) (*core.StoredMoveOperation, bool, error) {
	var raw string
	err := q.QueryRow("SELECT operation_json FROM session_moves WHERE session_id=?", sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	raw, err = normalizeStoredMove(q, sessionID, raw)
	if err != nil {
		return nil, true, err
	}
	op, err := core.DecodeStoredMoveOperationJSON(raw)
	if err != nil {
		return nil, true, err
	}
	return &op, true, nil
}
func moveRetainsStoppedSessionWith(q Queryer, sessionID string, pinned bool) (bool, error) {
	op, found, err := loadStoredMoveWith(q, sessionID)
	if err != nil {
		if !found {
			return false, err
		}
		slog.Warn("preserving stopped session with unreadable Move", "session_id", sessionID, "error", err)
		return true, nil
	}
	if !found {
		return false, nil
	}
	if op.Legacy != nil {
		return op.Legacy.RetainsStoppedSession(), nil
	}
	return op.Current.RetainsStoppedSession(pinned), nil
}
func moveActiveForProposalWith(q Queryer, sessionID string) (bool, error) {
	op, found, err := loadStoredMoveWith(q, sessionID)
	if err != nil {
		if found {
			return false, nil
		}
		return false, err
	}
	if !found {
		return false, nil
	}
	if op.Legacy != nil {
		return op.Legacy.NeedsRecovery(), nil
	}
	return op.Current.AcceptsStoppedDecisionProposal(), nil
}

// SaveMoveSourceCut persists the sealed Move source and its Work Complete baseline together.
func SaveMoveSourceCut(operation *core.MoveOperation) error {
	copy := *operation
	_, err := submitDatabaseWrite("save Move source cut", func(c *Connection) (struct{}, error) {
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err = saveMoveOperationWith(tx, &copy); err != nil {
			return struct{}{}, err
		}
		if err = PreserveOpenWorkCompleteOnTemporaryStopInTx(tx, copy.Selection.SessionID, core.EpochMillis()); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// RecordMoveRollback pairs the first veto with outstanding source restoration.
// A pre-stop refusal can owe a harness even before normal Closing admission.
func RecordMoveRollback(expected *core.SessionRecord, operationID, reason string) (string, bool, error) {
	result, err := submitDatabaseWrite("record Move rollback", func(c *Connection) (rollbackResult, error) {
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return rollbackResult{}, err
		}
		defer tx.Rollback()
		op, err := loadMoveOperationWith(tx, expected.ID)
		if err != nil || op == nil || op.OperationID != operationID || core.RecoveryEntryOf(op) != core.RecoveryEntrySourceOwned || op.Phase != core.MovePhaseCapturing || op.RecoverySession != nil || op.CheckpointRetained() {
			return rollbackResult{}, err
		}
		current, err := loadSessionWith(tx, expected.ID, configuredSessionsRoot())
		if err != nil || current == nil || current.State != expected.State || !sameRollbackSource(current, expected) {
			return rollbackResult{}, err
		}
		op.UpdatedAt = core.FormatChronoRFC3339(time.Now())
		switch current.State {
		case core.SessionStateClosing:
		case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing, core.SessionStateParked:
			if op.Error != nil {
				return rollbackResult{}, nil
			}
			current.State = core.SessionStateClosing
			current.UpdatedAt = op.UpdatedAt
			current.LastCheckpointError = nil
			if err := updateLifecycleFields(tx, current); err != nil {
				return rollbackResult{}, err
			}
		default:
			return rollbackResult{}, nil
		}
		if op.Error != nil && *op.Error != "" {
			return rollbackResult{*op.Error, true}, nil
		}
		op.Error = &reason
		if err := saveMoveOperationWith(tx, op); err != nil {
			return rollbackResult{}, err
		}
		return rollbackResult{*op.Error, true}, tx.Commit()
	})
	return result.reason, result.owned, err
}
