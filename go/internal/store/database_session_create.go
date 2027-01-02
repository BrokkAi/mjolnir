// Port of mj-store/src/database/session_create.rs.

// Durable record that a new session's creation is unfinished.
//
// The session record cannot say this by itself: `Disconnected` also
// describes every ordinary session whose worker connection dropped. One row
// per session, written in the transaction that registers the session and
// removed by every write that moves the session out of the creating states,
// is the single owner of "creation unfinished". A daemon that stops while a
// create runs leaves the row; the next daemon finishes the create from it.

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CreateCommand identifies the caller's request before placement.
type CreateCommand struct {
	ID, Digest string
}

// CreateStatus is what became of a keyed creation's session.
type CreateStatus string

const (
	CreateStatusAvailable CreateStatus = "available"
	// CreateStatusDestroyed: the session record is gone and Destroy removed it.
	CreateStatusDestroyed CreateStatus = "destroyed"
	// CreateStatusExported: workspace export moved the session to another instance.
	CreateStatusExported CreateStatus = "exported"
	// CreateStatusCancelled means cancellation reserved the ID before registration.
	CreateStatusCancelled CreateStatus = "cancelled"
)

// ErrCreateCommandTaken means the caller can read the winner's receipt.
var ErrCreateCommandTaken = errors.New("create command ID is already taken")

// A cancelled receipt has no session or digest. An empty session ID marks
// cancellation because every registered session has a nonempty ID.
// Older releases read it as destroyed and still refuse the ID.
type CreateReceipt struct {
	SessionID, Digest string
	Status            CreateStatus
}

// claimCreateCommand is the single decision point for registration and
// cancellation. The losing transaction cannot overwrite the winner's receipt.
func claimCreateCommand(tx *Transaction, command CreateCommand, sessionID string) (bool, error) {
	result, err := tx.Exec(`INSERT INTO session_create_commands(command_id, request_digest, session_id) VALUES (?, ?, ?)
		ON CONFLICT(command_id) DO NOTHING`, command.ID, command.Digest, sessionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

// CancelCreateCommand permanently reserves an unseen ID or returns the
// registration that won. Both outcomes survive a lost reply.
func CancelCreateCommand(id string) (*CreateReceipt, error) {
	return submitDatabaseWrite("cancel_create_command", func(connection *Connection) (*CreateReceipt, error) {
		return cancelCreateCommandWith(connection, id)
	})
}

func cancelCreateCommandWith(connection *Connection, id string) (*CreateReceipt, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := claimCreateCommand(tx, CreateCommand{ID: id}, ""); err != nil {
		return nil, err
	}
	receipt, err := lookupCreateCommandWith(tx, id)
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		return nil, fmt.Errorf("create command %s has no receipt after its reservation", id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return receipt, nil
}

// LookupCreateCommand reads the receipt and session in one snapshot.
// A registration rollback leaves neither row. Later launch failures keep both.
func LookupCreateCommand(id string) (*CreateReceipt, error) {
	conn, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return lookupCreateCommandWith(conn, id)
}

func lookupCreateCommandWith(q Queryer, id string) (*CreateReceipt, error) {
	var result CreateReceipt
	err := q.QueryRow(`SELECT c.session_id,c.request_digest,CASE
		WHEN c.session_id='' THEN 'cancelled'
		WHEN s.session_id IS NOT NULL THEN 'available'
		WHEN c.exported THEN 'exported'
		ELSE 'destroyed' END
	FROM session_create_commands c LEFT JOIN sessions s ON s.session_id=c.session_id
	WHERE c.command_id=?`, id).Scan(&result.SessionID, &result.Digest, &result.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

type SessionCreateIntent struct {
	SessionID   string
	OperationID string
	// RememberLaunchChoices is whether the person launched interactively;
	// the post-success step that remembers the project directory needs it
	// after a restart.
	RememberLaunchChoices bool
}

// HoldsCreateIntent is the states a session's create intent can exist in:
// the storage rule that registration and every session write keep. It says
// nothing about whether a given session's creation is unfinished; the intent
// row is the owner of that.
func HoldsCreateIntent(state core.SessionState) bool {
	return state == core.SessionStateProvisioning || state == core.SessionStateDisconnected
}

// CreateIntentIsStale is whether a create intent outlived its creation: its
// session was archived, or finished or failed by something that did not
// settle the intent (an older daemon).
func CreateIntentIsStale(session *core.SessionRecord) bool {
	return session.Archived || !HoldsCreateIntent(session.State)
}

// CreateEnd is how a session's creation stands, read from durable state
// alone: the intent row says whether it is unfinished, the record says how it
// ended. Both reads share one SQLite snapshot so a lagging CommittedState
// cache cannot pair a settled intent with a stale Provisioning record.
//
//sumtype:decl
type CreateEnd interface {
	isCreateEnd()
}

type CreateEndUnfinished struct{}

type CreateEndFinished struct{}

// CreateEndFailed is a settled create whose session is gone or shows a
// failure, with that failure's text. The record says how the session stands
// now, not how its create ended: a session can launch and then be lost or
// fail. FailedLaunch is the record of a create that failed before it
// launched (failedFirstLaunchRecord), the row that offers to retry or remove
// it; Final is a launch refused finally (core.SessionFailureFinalLaunch), so
// the same launch cannot succeed. Both are read from the same snapshot.
type CreateEndFailed struct {
	Message      string
	Missing      bool // The session record is gone.
	Final        bool
	FailedLaunch bool
}

func (e CreateEndFailed) Error() string { return e.Message }

func (CreateEndUnfinished) isCreateEnd() {}
func (CreateEndFinished) isCreateEnd()   {}
func (CreateEndFailed) isCreateEnd()     {}

func SessionCreateEnd(sessionID string) (CreateEnd, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	snapshot, err := connection.Begin()
	if err != nil {
		return nil, err
	}
	defer snapshot.Rollback()
	unfinished, err := hasCreateIntentWith(snapshot, sessionID)
	if err != nil {
		return nil, err
	}
	if unfinished {
		return CreateEndUnfinished{}, nil
	}
	record, err := loadSessionWith(snapshot, sessionID, configuredSessionsRoot())
	if err != nil {
		return nil, err
	}
	if record == nil {
		return CreateEndFailed{Message: fmt.Sprintf("session %s no longer exists", sessionID), Missing: true}, nil
	}
	// A failed create passes through StartupCleanup (intent settled) on its
	// way to Error, or to Lost when its host is removed; that is already its
	// failure.
	switch record.State {
	case core.SessionStateError, core.SessionStateStartupCleanup, core.SessionStateLost:
		message := "session creation failed"
		if record.LastError != nil {
			message = *record.LastError
		}
		isSubagent, movement, err := launchFactsWith(snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		return CreateEndFailed{
			Message:      message,
			Final:        record.FailureKind() == core.SessionFailureFinalLaunch,
			FailedLaunch: failedFirstLaunchRecord(record, isSubagent, movement),
		}, nil
	default:
		return CreateEndFinished{}, nil
	}
}

func HasSessionCreateIntent(sessionID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	return hasCreateIntentWith(connection, sessionID)
}

func hasCreateIntentWith(connection Queryer, sessionID string) (bool, error) {
	var exists bool
	err := connection.QueryRow(
		"SELECT EXISTS(SELECT 1 FROM session_create_intents WHERE session_id = ?1)",
		sessionID,
	).Scan(&exists)
	return exists, err
}

// insertCreateIntent writes session's create intent and returns its
// operation ID; nil when the session is past creation or already has one.
func insertCreateIntent(tx *Transaction, session *core.SessionRecord, rememberLaunchChoices bool, fallbackEc2Op string) (*string, error) {
	// Sessions registered already past creation (fixtures, imports) own none.
	if !HoldsCreateIntent(session.State) {
		return nil, nil
	}
	operationID, err := core.NewCommandID("create")
	if err != nil {
		return nil, err
	}
	var inserted string
	err = tx.QueryRow(`INSERT INTO session_create_intents(session_id, operation_id, remember_launch_choices, created_at)
         VALUES (?1, ?2, ?3, ?4)
         ON CONFLICT(session_id) DO NOTHING RETURNING operation_id`,
		session.ID, operationID, rememberLaunchChoices, core.FormatChronoRFC3339(time.Now()),
	).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Only a new intent competes with a replacement or destroy claim on the serialized writer.
	op := core.Ec2RuntimeOperation(session.TargetRuntime)
	if op == "" {
		op = fallbackEc2Op
	}
	if err := ec2LaunchBlockedRefusalWith(tx, op, session.TargetTemplateID); err != nil {
		return nil, err
	}
	return &inserted, nil
}

// settleCreateIntent: every session write calls this with the state it
// writes: a state outside the creating ones means the create committed or
// failed for good.
func settleCreateIntent(tx *Transaction, session *core.SessionRecord) error {
	return settleCreateIntentForState(tx, session.ID, session.State)
}

func settleCreateIntentForState(tx *Transaction, sessionID string, state core.SessionState) error {
	if !HoldsCreateIntent(state) {
		if _, err := tx.Exec("DELETE FROM session_create_intents WHERE session_id = ?1", sessionID); err != nil {
			return err
		}
	}
	return nil
}

func LoadSessionCreateIntents() ([]SessionCreateIntent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query(`SELECT session_id, operation_id, remember_launch_choices
         FROM session_create_intents ORDER BY created_at, session_id`)
	if err != nil {
		return nil, err
	}
	intents := []SessionCreateIntent{}
	for rows.Next() {
		var intent SessionCreateIntent
		if err := rows.Scan(&intent.SessionID, &intent.OperationID, &intent.RememberLaunchChoices); err != nil {
			rows.Close()
			return nil, err
		}
		intents = append(intents, intent)
	}
	return intents, errors.Join(rows.Err(), rows.Close())
}

// DiscardSessionCreateIntent drops an intent whose session already finished
// or failed elsewhere.
func DiscardSessionCreateIntent(sessionID string, operationID string) error {
	_, err := submitDatabaseWrite("discard_session_create_intent", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(
			"DELETE FROM session_create_intents WHERE session_id = ?1 AND operation_id = ?2",
			sessionID, operationID,
		)
		return struct{}{}, err
	})
	return err
}

// deleteWorkerRestartIntentWith removes a session's worker restart intent.
// ResetSessionForCreateRetry uses it only after its caller retired the
// environment or stopped the borrowed worker, so no worker the intent
// describes exists.
func deleteWorkerRestartIntentWith(tx Queryer, sessionID string) error {
	_, err := tx.Exec("DELETE FROM worker_restart_intents WHERE session_id = ?1", sessionID)
	return err
}

// FailedFirstLaunch is the only classification of a failed create that
// Resume may launch again. A launch that failed with a final refusal is not
// one: the same request would be refused again.
func FailedFirstLaunch(session *core.SessionRecord, isSubagent bool, movement *core.MoveOperation) bool {
	return session.FailureKind() != core.SessionFailureFinalLaunch &&
		failedFirstLaunchRecord(session, isSubagent, movement)
}

// failedFirstLaunchRecord is whether the record is a top-level create that
// failed before it launched, whether or not it was refused finally.
func failedFirstLaunchRecord(session *core.SessionRecord, isSubagent bool, movement *core.MoveOperation) bool {
	return !isSubagent &&
		!core.IsViewID(session.ID) &&
		!session.Archived &&
		session.Checkpoint == nil &&
		session.NativeSessionID == nil &&
		(session.State == core.SessionStateStartupCleanup ||
			(session.State == core.SessionStateError && session.Target == nil)) &&
		!(movement != nil && (movement.IsActive() ||
			movement.HoldsSourceEnvironment() ||
			movement.QueueAdmissionIncomplete()))
}

func failedLaunchRecordWith(connection Queryer, id string) (*core.SessionRecord, error) {
	record, err := loadSessionWith(connection, id, configuredSessionsRoot())
	if err != nil || record == nil {
		return nil, err
	}
	isSubagent, movement, err := launchFactsWith(connection, id)
	if err != nil {
		return nil, err
	}
	if !FailedFirstLaunch(record, isSubagent, movement) {
		return nil, nil
	}
	return record, nil
}

// launchFactsWith reads what FailedFirstLaunch needs besides the record:
// whether the session is a sub-agent, and its move.
func launchFactsWith(connection Queryer, id string) (bool, *core.MoveOperation, error) {
	var isSubagent bool
	if err := connection.QueryRow(
		"SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id = ?1)", id,
	).Scan(&isSubagent); err != nil {
		return false, nil, err
	}
	movement, err := loadMoveOperationWith(connection, id)
	if err != nil {
		return false, nil, err
	}
	return isSubagent, movement, nil
}

func ReadFailedLaunchRecord(id string) (*core.SessionRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	snapshot, err := connection.Begin()
	if err != nil {
		return nil, err
	}
	defer snapshot.Rollback()
	return failedLaunchRecordWith(snapshot, id)
}

// SameFailedLaunchRequest compares the stored choices checked before retiring
// a failed attempt and again when accepting its replacement.
func SameFailedLaunchRequest(record, expected *core.SessionRecord) bool {
	return record != nil && record.WorkspaceID == expected.WorkspaceID &&
		record.LastProfile == expected.LastProfile &&
		record.TargetTemplateID == expected.TargetTemplateID &&
		record.ResourceAllocation == expected.ResourceAllocation &&
		slices.Equal(record.AdditionalMounts, expected.AdditionalMounts)
}

// BeginFailedLaunchRetry accepts the retry and publishes a recoverable
// create in the same transaction. It returns the create's operation ID, or
// nil when the session is no longer the failed launch expected describes.
func BeginFailedLaunchRetry(expected core.SessionRecord, fallbackEc2Op, machineFingerprint string) (*string, error) {
	return submitDatabaseWrite("begin failed launch retry", func(connection *Connection) (*string, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		record, err := failedLaunchRecordWith(tx, expected.ID)
		if err != nil || record == nil {
			return nil, err
		}
		// StartupCleanup may own an environment even before its locator
		// is published. Keep its placement until retirement has settled.
		if record.State != core.SessionStateError || record.Target != nil || !SameFailedLaunchRequest(record, &expected) {
			return nil, nil
		}
		// A legacy launch may have no stored runtime. In that case use
		// the template validated for this retry.
		runtime := record.TargetRuntime
		if runtime == nil {
			runtime = expected.TargetRuntime
		}
		if runtime != nil {
			placed := *runtime
			placed.MachineFingerprint = machineFingerprint
			record.TargetRuntime = &placed
		}
		record.State = core.SessionStateProvisioning
		record.LastError = nil
		record.UpdatedAt = core.FormatChronoRFC3339(time.Now())
		if err := updateLifecycleFields(tx, record); err != nil {
			return nil, err
		}
		operationID, err := insertCreateIntent(tx, record, false, fallbackEc2Op)
		if err != nil {
			return nil, err
		}
		if operationID == nil {
			return nil, errors.New("failed session still has a create intent")
		}
		if err := dismissFailedStartupGroupsWith(tx, record.ID); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return operationID, nil
	})
}

// ResetSessionForCreateRetry resets a session to its registered form so its
// create can run again: the failed attempt's environment is retired, or its
// borrowed worker stopped, by the caller first, so nothing the worker restart
// intent describes exists any more.
func ResetSessionForCreateRetry(session *core.SessionRecord) error {
	_, err := submitDatabaseWrite("reset_session_for_create_retry", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		current, err := loadSessionWith(tx, session.ID, configuredSessionsRoot())
		if err != nil {
			return struct{}{}, err
		}
		if current == nil {
			return struct{}{}, errors.New("cannot reset Create for a missing session")
		}
		unfinished := false
		if !CreateIntentIsStale(current) {
			if unfinished, err = hasCreateIntentWith(tx, session.ID); err != nil {
				return struct{}{}, err
			}
		}
		if !unfinished {
			return struct{}{}, fmt.Errorf("session %s no longer has an unfinished Create", session.ID)
		}
		generation, _, err := generationIfPresentWith(tx, session.ID)
		if err != nil {
			return struct{}{}, err
		}
		if err := deleteWorkerRestartIntentWith(tx, session.ID); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec("DELETE FROM materialized_sessions WHERE session_id = ?1", session.ID); err != nil {
			return struct{}{}, err
		}
		replaceHistory(tx, session.ID, nil)
		if _, err := tx.Exec("INSERT INTO materialized_sessions(session_id, projection_generation) VALUES (?1, ?2)", session.ID, generation+1); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec("UPDATE sessions SET acp_session_title = NULL, native_session_id = NULL WHERE session_id = ?1", session.ID); err != nil {
			return struct{}{}, err
		}
		if err := updateLifecycleFields(tx, session); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}
