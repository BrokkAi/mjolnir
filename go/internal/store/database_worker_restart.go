// Port of mj-store/src/database/worker_restart.rs.

// A detached worker boot remains recoverable after the daemon releases
// admission.
//
// The functions that require the session's worker permit take the context
// carrying it (see worker_lifecycle.go).

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

type WorkerRestartIntent struct {
	OperationID  string
	Target       core.TargetLocator
	DesiredBuild string
	// HasParkedSource: the boot is the wake of a Move, and the intent holds the
	// settings the session parked with. Only a loaded intent sets it.
	HasParkedSource bool
	// ParkedAt is the journal cut before a Move wake. Older intents lack it.
	ParkedAt *core.ParkedMoveCut
	// UnclaimedMoveID records a ready wake with neither receipt. If that
	// still holds after the worker stops, rollback ends this Move.
	UnclaimedMoveID *string
}

// parkedSource is the settings of a session that the wake of a Move changes.
// The wake stores the ones the session parked with in its boot intent, so
// that any daemon can return a failed Move to its source.
type parkedSource struct {
	ParkedAt         *core.ParkedMoveCut  `json:"parked_at,omitempty"`
	LastProfile      string               `json:"last_profile"`
	HarnessKind      core.HarnessKind     `json:"harness_kind"`
	TargetTemplateID string               `json:"target_template_id"`
	NativeSessionID  *string              `json:"native_session_id"`
	Subagents        *core.SubagentPolicy `json:"subagents"`
	OracleChoice     *core.SubagentChoice `json:"oracle_choice"`
}

func parkedSourceOf(record *core.SessionRecord) parkedSource {
	return parkedSource{
		LastProfile:      record.LastProfile,
		HarnessKind:      record.HarnessKind,
		TargetTemplateID: record.TargetTemplateID,
		NativeSessionID:  record.NativeSessionID,
		Subagents:        record.Subagents,
		OracleChoice:     record.OracleChoice,
	}
}

// renameParkedSourceSQL renames a configured ID, ?1 to ?2, in the settings
// that a Move in progress may still restore.
func renameParkedSourceSQL(member string) string {
	return fmt.Sprintf(`UPDATE worker_restart_intents
         SET parked_source_json = json_set(parked_source_json, '$.%[1]s', ?2)
         WHERE json_extract(parked_source_json, '$.%[1]s') = ?1`, member)
}

func migrateParkedSource(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "worker_restart_intents", "parked_source_json")
	if err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE worker_restart_intents ADD COLUMN parked_source_json TEXT"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, parkedSourceRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

func BeginWorkerRestart(ctx context.Context, sessionID string, intent *WorkerRestartIntent) error {
	return beginWorkerRestartFor(ctx, sessionID, intent, false, nil, nil)
}

// BeginSessionUnpark makes the wake and its boot owner visible together.
// Recovery must never see a still-parked session whose worker has already
// accepted launch. destination is the session as the wake moves it, when
// the wake changes its profile or harness. The settings it replaces are kept
// in the intent until the boot settles.
// A refresh supplies a non-nil stagedAwsProfile, including one pointing at
// nil to clear the pin. An unchanged staged profile supplies nil.
func BeginSessionUnpark(ctx context.Context, sessionID string, intent *WorkerRestartIntent, destination *core.SessionRecord, stagedAwsProfile **string) error {
	return beginWorkerRestartFor(ctx, sessionID, intent, true, destination, stagedAwsProfile)
}

func beginWorkerRestartFor(ctx context.Context, sessionID string, intent *WorkerRestartIntent, unpark bool, destination *core.SessionRecord, stagedAwsProfile **string) error {
	if _, err := Require(ctx, sessionID); err != nil {
		return err
	}
	staged, err := restartProfileValue(stagedAwsProfile)
	if err != nil {
		return err
	}
	_, err = submitDatabaseWrite("begin_worker_restart", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil {
			return struct{}{}, err
		}
		if record == nil || record.Target == nil || !workerLifecycleSameTarget(record.Target, intent.Target) {
			return struct{}{}, errors.New("worker restart target changed before admission")
		}
		if unpark {
			if err := ensureContainerParentAvailable(tx, sessionID); err != nil {
				return struct{}{}, err
			}
		} else if err := ensureNoPeerContainerUpgrade(tx, sessionID); err != nil {
			return struct{}{}, err
		}
		target, err := databaseMarshalJSON(intent.Target)
		if err != nil {
			return struct{}{}, err
		}
		var source any
		if destination != nil {
			settings := parkedSourceOf(record)
			settings.ParkedAt = intent.ParkedAt
			encoded, err := databaseMarshalJSON(settings)
			if err != nil {
				return struct{}{}, err
			}
			source = string(encoded)
		}
		result, err := tx.Exec(`INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase,staged_aws_profile,parked_source_json)
             VALUES (?1,?2,?3,?4,'prepared',?5,?6) ON CONFLICT(session_id) DO NOTHING`,
			sessionID, intent.OperationID, string(target), intent.DesiredBuild, staged, source)
		if err != nil {
			return struct{}{}, err
		}
		if claimed, err := result.RowsAffected(); err != nil {
			return struct{}{}, err
		} else if claimed != 1 {
			return struct{}{}, fmt.Errorf("another worker replacement already owns session %s", sessionID)
		}
		if unpark {
			var profile *string
			if destination != nil {
				profile = &destination.LastProfile
			}
			result, err := tx.Exec(`UPDATE sessions SET state='running', close_kind=NULL, last_error=NULL, updated_at=?2,
                         last_profile=COALESCE(?3, last_profile)
                     WHERE session_id=?1 AND state='parked'`,
				sessionID, core.FormatChronoRFC3339(time.Now()), profile)
			if err != nil {
				return struct{}{}, err
			}
			if woken, err := result.RowsAffected(); err != nil {
				return struct{}{}, err
			} else if woken != 1 {
				return struct{}{}, errors.New("only a parked session can accept a wake")
			}
			if err := clearSubagentAutoSuspendAndParkedAt(tx, sessionID); err != nil {
				return struct{}{}, err
			}
			if err := releaseWokenMoveSource(tx, sessionID); err != nil {
				return struct{}{}, err
			}
		}
		if destination != nil {
			if err := updateMovedSettings(tx, sessionID, parkedSourceOf(destination)); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// releaseWokenMoveSource ends a finished Move's hold on the source this wake
// puts back into service. A running Move is not finished with its capture; an
// in-place Move, whose destination this wake may be starting, holds none; and
// a destination still admitting its queue reads it from the generation.
func releaseWokenMoveSource(tx Queryer, sessionID string) error {
	operation, err := loadMoveOperationWith(tx, sessionID)
	if err != nil || operation == nil || operation.IsActive() || !operation.HoldsSourceEnvironment() {
		return err
	}
	return releaseMoveSource(tx, operation)
}

// releaseMoveSource drops what a Move captured from a source that goes back
// into service in this transaction. The capture is older than anything the
// source does from here on, so no retry may restore it.
func releaseMoveSource(tx Queryer, operation *core.MoveOperation) error {
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindSourceReleased})
	if err := saveMoveOperationWith(tx, operation); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", operation.Selection.SessionID)
	return err
}

func updateMovedSettings(tx Queryer, sessionID string, settings parkedSource) error {
	subagents, err := optionalJSONColumn(settings.Subagents)
	if err != nil {
		return err
	}
	oracleChoice, err := optionalJSONColumn(settings.OracleChoice)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE sessions SET last_profile=?2, harness_kind=?3, target_template_id=?4,
         native_session_id=?5, subagents=?6, oracle_choice=?7 WHERE session_id=?1`,
		sessionID, settings.LastProfile, settings.HarnessKind.ID(), settings.TargetTemplateID,
		settings.NativeSessionID, subagents, oracleChoice)
	return err
}

// restoreParkedSource returns the session to the settings its boot intent
// kept. A wake that moved nothing kept none.
func restoreParkedSource(tx Queryer, sessionID, operationID string) error {
	var encoded *string
	if err := tx.QueryRow("SELECT parked_source_json FROM worker_restart_intents WHERE session_id=?1 AND operation_id=?2",
		sessionID, operationID).Scan(&encoded); err != nil || encoded == nil {
		return err
	}
	var source parkedSource
	if err := json.Unmarshal([]byte(*encoded), &source); err != nil {
		return fmt.Errorf("decode the settings session %s parked with: %w", sessionID, err)
	}
	return updateMovedSettings(tx, sessionID, source)
}

// WorkerRestartPhase is the worker replacement machine's phase: Rust
// re-exports mj_core::state::worker_restart_machine::Phase.
type WorkerRestartPhase = core.WorkerRestartMachinePhase

const (
	WorkerRestartPhasePrepared          = core.WorkerRestartMachinePhasePrepared
	WorkerRestartPhaseSwapping          = core.WorkerRestartMachinePhaseSwapping
	WorkerRestartPhaseAwaitingReadiness = core.WorkerRestartMachinePhaseAwaitingReadiness
)

// WorkerRestartPhaseOf is the session's worker replacement phase; nil when
// it has none (Rust's worker_restart_phase, named apart from the type).
func WorkerRestartPhaseOf(sessionID string) (*WorkerRestartPhase, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var stored string
	found, err := valuesOptional(connection.QueryRow("SELECT phase FROM worker_restart_intents WHERE session_id=?1", sessionID).Scan(&stored))
	if err != nil || !found {
		return nil, err
	}
	var phase WorkerRestartPhase
	switch stored {
	case "prepared":
		phase = WorkerRestartPhasePrepared
	case "swapping":
		phase = WorkerRestartPhaseSwapping
	case "awaiting_readiness":
		phase = WorkerRestartPhaseAwaitingReadiness
	default:
		return nil, fmt.Errorf("unknown worker replacement phase %s", stored)
	}
	return &phase, nil
}

func AdvanceWorkerRestart(ctx context.Context, sessionID, operationID string, phase WorkerRestartPhase) error {
	if _, err := Require(ctx, sessionID); err != nil {
		return err
	}
	_, err := submitDatabaseWrite("advance_worker_restart", func(connection *Connection) (struct{}, error) {
		return struct{}{}, advanceWorkerRestartWith(connection, sessionID, operationID, phase)
	})
	return err
}

// SwapMoveSourceForCheckpoint records the Move's recovery mode in the same
// transaction that authorizes the stop. A refused swap must leave the live
// agent eligible for the normal Move stop after a daemon handoff.
func SwapMoveSourceForCheckpoint(ctx context.Context, sessionID, bootID string, move *core.MoveOperation) error {
	if _, err := Require(ctx, sessionID); err != nil {
		return err
	}
	if move.Selection.SessionID != sessionID {
		return errors.New("checkpoint source belongs to a different session")
	}
	source := *move
	source.SourceCheckpointOnly = true
	_, err := submitDatabaseWrite("swap Move source for checkpoint", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := advanceWorkerRestartWith(tx, sessionID, bootID, WorkerRestartPhaseSwapping); err != nil {
			return struct{}{}, err
		}
		if err := saveMoveOperationWith(tx, &source); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	if err == nil {
		move.SourceCheckpointOnly = true
	}
	return err
}

func advanceWorkerRestartWith(connection Queryer, sessionID, operationID string, phase WorkerRestartPhase) error {
	previous, next := phase.Transition()
	result, err := connection.Exec("UPDATE worker_restart_intents SET phase=?3 WHERE session_id=?1 AND operation_id=?2 AND phase=?4",
		sessionID, operationID, next, previous)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return errors.New("worker restart ownership changed")
	}
	return nil
}

// WorkerReadinessPending is the actor's cheap admission check. Include
// interrupted Moves even between intent retirement and failure publication.
// The observer rechecks ownership under the permit before acting.
func WorkerReadinessPending(sessionID string) (bool, error) {
	intent, err := LoadWorkerRestart(sessionID)
	if err != nil || intent != nil {
		return intent != nil, err
	}
	moveID, err := StartingParkedMoveID(sessionID)
	return moveID != "", err
}

// StartingParkedMoveID selects the receipt to read from the live worker.
// Activation validates it against the Move and boot in the writer.
func StartingParkedMoveID(sessionID string) (string, error) {
	committed, err := WriterCommittedState()
	if err != nil {
		return "", err
	}
	if committed != nil {
		operation := committed.Moves.GetShared(sessionID)
		session := committed.State.Sessions.GetShared(sessionID)
		if operation != nil && session != nil && operation.StartsParkedSession(session.State) {
			return operation.OperationID, nil
		}
		return "", nil
	}
	conn, err := openReader(DatabasePath())
	if err != nil {
		return "", err
	}
	defer conn.Close()
	operation, err := startingParkedMoveWith(conn, sessionID)
	if err != nil || operation == nil {
		return "", err
	}
	return operation.OperationID, nil
}

func LoadWorkerRestart(sessionID string) (*WorkerRestartIntent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadWorkerRestartWith(connection, sessionID)
}

func loadWorkerRestartWith(conn Queryer, sessionID string) (*WorkerRestartIntent, error) {
	var intent WorkerRestartIntent
	var target string
	var cut, sourceNativeID *string
	found, err := valuesOptional(conn.QueryRow(`SELECT operation_id, target_json, desired_build,
         parked_source_json IS NOT NULL, json_extract(parked_source_json, '$.unclaimed_move_id'),
         json_extract(parked_source_json, '$.parked_at'), json_extract(parked_source_json, '$.native_session_id')
         FROM worker_restart_intents WHERE session_id=?1`, sessionID).
		Scan(&intent.OperationID, &target, &intent.DesiredBuild, &intent.HasParkedSource, &intent.UnclaimedMoveID, &cut, &sourceNativeID))
	if err != nil || !found {
		return nil, err
	}
	if cut != nil {
		var parkedAt core.ParkedMoveCut
		if err := json.Unmarshal([]byte(*cut), &parkedAt); err != nil {
			return nil, fmt.Errorf("decode the parked Move journal cut: %w", err)
		}
		parkedAt.SourceNativeSessionID = sourceNativeID
		intent.ParkedAt = &parkedAt
	}
	intent.Target, err = core.UnmarshalTargetLocator([]byte(target))
	if err != nil {
		return nil, err
	}
	return &intent, nil
}

// ParkedMoveOwnsBoot reports whether Move recovery owns the session's pending
// boot: the active Move woke a parked session, and the boot intent holds the
// settings to return to. While that environment exists, only Move recovery
// may retire or replace the intent, start the worker or fail the session
// without losing those settings (#2280). An intent whose Move is over
// has no such owner. Hold the session's worker permit, or read inside the
// transaction that acts on the answer.
func ParkedMoveOwnsBoot(sessionID string) (bool, error) {
	_, owned, err := parkedMoveStart(sessionID)
	return owned, err
}

func parkedMoveStart(sessionID string) (starting, ownsBoot bool, err error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, false, err
	}
	defer connection.Close()
	return parkedMoveStartWith(connection, sessionID)
}

// RequireNoParkedMoveBoot is the admission check for operations that would
// displace a parked Move's start. Recheck under the session permit after waiting.
func RequireNoParkedMoveBoot(sessionID string) error {
	owned, err := ParkedMoveOwnsBoot(sessionID)
	if owned {
		return core.ParkedMoveBootRefusal(sessionID)
	}
	return err
}

// RequireNoStartingParkedMove guards operations that would prevent receipt
// settlement, even after the destination has taken over and released the source.
func RequireNoStartingParkedMove(sessionID string) error {
	starting, owned, err := parkedMoveStart(sessionID)
	if err != nil || !starting {
		return err
	}
	if owned {
		return core.ParkedMoveBootRefusal(sessionID)
	}
	return core.ParkedMoveDestinationStartingRefusal()
}

func parkedMoveStartWith(conn Queryer, sessionID string) (starting, ownsBoot bool, err error) {
	move, err := startingParkedMoveWith(conn, sessionID)
	if err != nil || move == nil {
		return false, false, err
	}
	intent, err := loadWorkerRestartWith(conn, sessionID)
	return true, intent != nil && intent.HasParkedSource, err
}

func startingParkedMoveWith(conn Queryer, sessionID string) (*core.MoveOperation, error) {
	operation, err := loadMoveOperationWith(conn, sessionID)
	if err != nil || operation == nil {
		return nil, err
	}
	var state string
	found, err := valuesOptional(conn.QueryRow("SELECT state FROM sessions WHERE session_id=?1", sessionID).Scan(&state))
	if err != nil || !found || !operation.StartsParkedSession(storedSessionState(state)) {
		return nil, err
	}
	return operation, nil
}

// ParkedMoveReceipt ties the live worker's journal observation to the Move
// and the boot that were pending at the read. BootID is empty after retirement.
type ParkedMoveReceipt struct {
	MoveID string
	BootID string
	State  ParkedMoveReceiptState
}

type ParkedMoveReceiptState int

const (
	ParkedMoveMissing ParkedMoveReceiptState = iota + 1
	ParkedMoveStarted
	ParkedMoveApplied
)

// ErrParkedMoveUnclaimed: the destination worker is ready but never claimed
// the parked Move. Only proof that the worker left the destination's
// history untouched permits returning to the source.
var ErrParkedMoveUnclaimed = errors.New("destination worker has not claimed the parked Move")

// A native session can open without the Move payload after a previous
// daemon lost it. Check the worker's proof before retiring the boot or
// publishing success, including on reconnect with no pending boot.
func activateParkedMoveWith(tx *Transaction, sessionID, bootID string, operational *core.RelayOperationalState, receipt *ParkedMoveReceipt) error {
	move, err := startingParkedMoveWith(tx, sessionID)
	if err != nil {
		return err
	}
	if move == nil {
		if receipt != nil {
			return errors.New("parked Move changed during readiness observation")
		}
		return nil
	}
	intent, err := loadWorkerRestartWith(tx, sessionID)
	if err != nil {
		return err
	}
	if (intent == nil && bootID != "") || (intent != nil && intent.OperationID != bootID) {
		return errors.New("parked Move boot changed during readiness observation")
	}
	if intent != nil && intent.UnclaimedMoveID != nil && *intent.UnclaimedMoveID != move.OperationID {
		return errors.New("parked Move changed after its worker started without the handoff")
	}
	ownsSource := intent != nil && intent.HasParkedSource
	if !core.WorkerRestartNativeReady(operational) {
		if ownsSource {
			return errors.New("parked Move destination has no ready native session")
		}
		return nil
	}
	if receipt == nil || receipt.MoveID != move.OperationID || receipt.BootID != bootID {
		return errors.New("no matching parked Move receipt observation")
	}
	switch receipt.State {
	case ParkedMoveApplied:
		return settleParkedMoveWith(tx, move, nil, core.InPlaceMoveFinished)
	case ParkedMoveMissing:
		if ownsSource && intent.ParkedAt.MayBeUnused(operational) {
			// The park agreement itself can end the worker. Record the
			// observation before asking, while this boot still owns the source.
			if intent.UnclaimedMoveID == nil {
				n, err := changedRows(tx.Exec(`UPDATE worker_restart_intents
                     SET parked_source_json=json_set(parked_source_json, '$.unclaimed_move_id', ?3)
                     WHERE session_id=?1 AND operation_id=?2 AND parked_source_json IS NOT NULL`,
					sessionID, bootID, move.OperationID))
				if err != nil {
					return err
				}
				if n != 1 {
					return errors.New("could not record the unclaimed parked Move")
				}
			}
			return ErrParkedMoveUnclaimed
		}
	case ParkedMoveStarted:
	default:
		return errors.New("unknown parked Move receipt state")
	}
	return missingMoveHandoffWith(tx, move, intent, operational.NativeSessionID)
}

// The destination keeps its own history. Replaying a partial queue decision
// could discard new work, so report the failure once.
func missingMoveHandoffWith(tx *Transaction, move *core.MoveOperation, intent *WorkerRestartIntent, nativeID *string) error {
	// The journal can still name the source thread. Wake already kept that
	// ID when compatible and cleared it otherwise. Only adopt a new thread.
	sourceID := move.SourceNativeSessionID
	if intent != nil && intent.ParkedAt != nil {
		sourceID = intent.ParkedAt.SourceNativeSessionID
		if parkedID := intent.ParkedAt.NativeSessionID; parkedID != nil && nativeID != nil && *nativeID == *parkedID {
			nativeID = nil
		}
	}
	if nativeID != nil && (sourceID == nil || *nativeID != *sourceID) {
		if _, err := tx.Exec("UPDATE sessions SET native_session_id=?2 WHERE session_id=?1", move.Selection.SessionID, *nativeID); err != nil {
			return err
		}
	}
	message := move.SwitchedInPlaceNotice(core.InPlaceMoveHandoffMissing).English()
	return settleParkedMoveWith(tx, move, &message, core.InPlaceMoveHandoffMissing)
}

func failParkedMoveWith(tx *Transaction, sessionID, failure string) error {
	move, err := startingParkedMoveWith(tx, sessionID)
	if err != nil || move == nil {
		return err
	}
	// A missing target can end recovery before the actor retires its boot.
	if _, err := tx.Exec("DELETE FROM worker_restart_intents WHERE session_id=?1", sessionID); err != nil {
		return err
	}
	return settleParkedMoveWith(tx, move, &failure, core.InPlaceMoveFailedAfterSwitch)
}

func settleParkedMoveWith(tx *Transaction, move *core.MoveOperation, failure *string, notice core.InPlaceMoveNotice) error {
	move.UpdatedAt = core.FormatChronoRFC3339(time.Now())
	move.Error = failure
	if failure != nil {
		core.MoveMachineStep(move, core.MoveMachineEventFailed(false))
	} else {
		core.MoveMachineStep(move, core.MoveMachineEvent{Kind: core.MoveMachineEventKindHandoffInstalled})
		core.MoveMachineStep(move, core.MoveMachineEvent{Kind: core.MoveMachineEventKindParkedMoveCompleted})
	}
	return saveMoveAndNoticeWith(tx, move, notice)
}

// A failure on the destination belongs to the actor only once the Move
// no longer owns a possible rollback. Decide before changing session state.
func allowWorkerFailureWith(tx *Transaction, sessionID, cause string) (bool, error) {
	if _, owned, err := parkedMoveStartWith(tx, sessionID); err != nil || owned {
		return false, err
	}
	return true, failParkedMoveWith(tx, sessionID, cause)
}

// RecordWorkerRestartBuild binds the installed image to the current intent.
func RecordWorkerRestartBuild(ctx context.Context, sessionID, operationID, buildID string) error {
	owner, err := Require(ctx, sessionID)
	if err != nil {
		return err
	}
	if !owner.OwnsBoot(operationID) {
		return errors.New("worker boot ownership changed")
	}
	if buildID == "" {
		return errors.New("worker build ID is required")
	}
	_, err = submitDatabaseWrite("record_worker_restart_build", func(connection *Connection) (struct{}, error) {
		result, err := connection.Exec(`UPDATE worker_restart_intents SET desired_build=?3
             WHERE session_id=?1 AND operation_id=?2 AND (desired_build='' OR desired_build=?3)`,
			sessionID, operationID, buildID)
		if err != nil {
			return struct{}{}, err
		}
		if changed, err := result.RowsAffected(); err != nil {
			return struct{}{}, err
		} else if changed != 1 {
			return struct{}{}, errors.New("worker boot intent or build changed")
		}
		return struct{}{}, nil
	})
	return err
}

// NULL leaves staging unchanged. An empty name clears a previous selection.
func restartProfileValue(profile **string) (*string, error) {
	if profile == nil {
		return nil, nil
	}
	if *profile == nil {
		return new(string), nil
	}
	name := **profile
	if !core.AwsCredentialsValidProfileName(name) {
		return nil, errors.New("invalid staged AWS profile name")
	}
	return &name, nil
}

// RecordWorkerRestartAWS binds the launch provider and any restaged files
// to the current boot before sending the start command.
func RecordWorkerRestartAWS(ctx context.Context, sessionID, operationID string, stagedAwsProfile **string, launchedAwsProvider string) error {
	owner, err := Require(ctx, sessionID)
	if err != nil {
		return err
	}
	if !owner.OwnsBoot(operationID) {
		return errors.New("worker boot ownership changed")
	}
	staged, err := restartProfileValue(stagedAwsProfile)
	if err != nil {
		return err
	}
	if !core.ValidLaunchedAwsProvider(&launchedAwsProvider) {
		return errors.New("invalid launched AWS provider")
	}
	_, err = submitDatabaseWrite("record_worker_restart_aws", func(connection *Connection) (struct{}, error) {
		result, err := connection.Exec(`UPDATE worker_restart_intents
             SET staged_aws_profile=coalesce(?3, staged_aws_profile), launched_aws_provider=?4
             WHERE session_id=?1 AND operation_id=?2 AND phase='swapping'`,
			sessionID, operationID, staged, launchedAwsProvider)
		if err != nil {
			return struct{}{}, err
		}
		if changed, err := result.RowsAffected(); err != nil {
			return struct{}{}, err
		} else if changed != 1 {
			return struct{}{}, errors.New("worker boot no longer owns staged AWS profile")
		}
		return struct{}{}, nil
	})
	return err
}

// ActivateWorkerRestart publishes the ready worker's AWS settings and
// retires its intent in the same transaction.
func ActivateWorkerRestart(ctx context.Context, sessionID, operationID string, operational *core.RelayOperationalState, receipt *ParkedMoveReceipt) (core.WorkerAWS, error) {
	activation, err := activateWorkerRestart(ctx, sessionID, operationID, operational, receipt, nil)
	return activation.WorkerAWS, err
}

// WorkerActivation holds the worker identity and selection read back together
// when the restart intent was retired.
type WorkerActivation struct {
	core.WorkerAWS
	NativeSessionID *string
}

// WorkerActivationOf captures only the worker fields that can change while
// Move prepares its source, leaving the pre-close lifecycle state intact.
func WorkerActivationOf(record *core.SessionRecord) WorkerActivation {
	return WorkerActivation{WorkerAWS: record.WorkerAWS(), NativeSessionID: record.NativeSessionID}
}

func (a WorkerActivation) Apply(record *core.SessionRecord) {
	a.WorkerAWS.Apply(record)
	record.NativeSessionID = a.NativeSessionID
}

// Only the observer delegates native session adoption to activation. Direct
// callers handle it separately, including parked Move receipt reconciliation.
func activateWorkerRestart(ctx context.Context, sessionID, operationID string, operational *core.RelayOperationalState, receipt *ParkedMoveReceipt, opened *string) (WorkerActivation, error) {
	if _, err := Require(ctx, sessionID); err != nil {
		return WorkerActivation{}, err
	}
	return submitDatabaseWrite("activate_worker_restart", func(connection *Connection) (WorkerActivation, error) {
		tx, err := connection.Begin()
		if err != nil {
			return WorkerActivation{}, err
		}
		defer tx.Rollback()
		if err := activateParkedMoveWith(tx, sessionID, operationID, operational, receipt); err != nil {
			if errors.Is(err, ErrParkedMoveUnclaimed) {
				// Only a committed observation authorizes a stop. Keep the
				// intent and the old AWS settings until the journal is final.
				if commitErr := tx.Commit(); commitErr != nil {
					return WorkerActivation{}, commitErr
				}
			}
			return WorkerActivation{}, err
		}
		activation, err := publishWorkerActivation(tx, sessionID, &operationID, opened)
		if err != nil {
			return WorkerActivation{}, err
		}
		if err := finishWorkerRestartWith(tx, sessionID, operationID); err != nil {
			return WorkerActivation{}, err
		}
		return activation, tx.Commit()
	})
}

func publishWorkerRestartAWS(tx Queryer, sessionID string, operationID *string) (core.WorkerAWS, error) {
	activation, err := publishWorkerActivation(tx, sessionID, operationID, nil)
	return activation.WorkerAWS, err
}

func publishWorkerActivation(tx Queryer, sessionID string, operationID, opened *string) (WorkerActivation, error) {
	var activation WorkerActivation
	if operationID != nil {
		_, err := tx.Exec(`UPDATE sessions
             SET native_session_id=coalesce(?3, sessions.native_session_id),
                 staged_aws_profile=NULLIF(coalesce(i.staged_aws_profile, sessions.staged_aws_profile), ''),
                 launched_aws_provider=coalesce(i.launched_aws_provider, sessions.launched_aws_provider)
             FROM worker_restart_intents AS i
             WHERE sessions.session_id=?1 AND i.session_id=?1 AND i.operation_id=?2`,
			sessionID, *operationID, opened)
		if err != nil {
			return activation, err
		}
	}
	err := tx.QueryRow("SELECT staged_aws_profile, launched_aws_provider, native_session_id FROM sessions WHERE session_id=?1", sessionID).Scan(&activation.StagedAwsProfile, &activation.LaunchedAwsProvider, &activation.NativeSessionID)
	if err == nil && !core.ValidLaunchedAwsProvider(activation.LaunchedAwsProvider) {
		return WorkerActivation{}, errors.New("invalid launched AWS provider")
	}
	return activation, err
}

func FinishWorkerRestart(ctx context.Context, sessionID, operationID string) error {
	if _, err := Require(ctx, sessionID); err != nil {
		return err
	}
	_, err := submitDatabaseWrite("finish_worker_restart", func(connection *Connection) (struct{}, error) {
		return struct{}{}, finishWorkerRestartWith(connection, sessionID, operationID)
	})
	return err
}

func finishWorkerRestartWith(conn Queryer, sessionID, operationID string) error {
	_, err := conn.Exec("DELETE FROM worker_restart_intents WHERE session_id=?1 AND operation_id=?2", sessionID, operationID)
	return err
}

// SessionUnparkFailure is why the wake of a parked session failed.
//
//sumtype:decl
type SessionUnparkFailure interface {
	isSessionUnparkFailure()
}

type SessionUnparkFailureRetryable struct {
	Detail   string
	Evidence *core.WakeFailure
}

type SessionUnparkFailureWorkingDirectoryUnavailable struct{ Value string }

// SessionUnparkFailureUnclaimedMove: the destination worker started without
// the handoff of the parked Move MoveID. The Move fails and the session goes
// back to Parked on its previous settings.
type SessionUnparkFailureUnclaimedMove struct{ MoveID string }

// SessionUnparkFailureKeepDestination: the handoff is missing, but rolling
// back could orphan native work. Leave the session to its actor.
type SessionUnparkFailureKeepDestination struct {
	MoveID          string
	NativeSessionID *string
}

func (SessionUnparkFailureKeepDestination) isSessionUnparkFailure() {}

func (SessionUnparkFailureRetryable) isSessionUnparkFailure()                   {}
func (SessionUnparkFailureWorkingDirectoryUnavailable) isSessionUnparkFailure() {}
func (SessionUnparkFailureUnclaimedMove) isSessionUnparkFailure()               {}

// FailSessionUnpark settles a failed wake and its boot intent in one
// transaction. operationID names the intent, which an earlier daemon may have
// written. Only a sub-agent ends in Error, for its parent to replace, when its
// working directory is gone. A top-level session goes back to Parked, so its
// queued input stays. A session that goes back to Parked gets back the
// settings that the wake of a Move replaced.
func FailSessionUnpark(ctx context.Context, sessionID, operationID string, failure SessionUnparkFailure) error {
	_, err := Require(ctx, sessionID)
	if err != nil {
		return err
	}
	failsSubagent := false
	var detail string
	var unclaimedMoveID *string
	var keep *SessionUnparkFailureKeepDestination
	var published core.SessionRecord
	switch failure := failure.(type) {
	case SessionUnparkFailureRetryable:
		if failure.Evidence != nil {
			detail, err = failure.Evidence.Encode(failure.Detail)
			if err != nil {
				return err
			}
		} else {
			detail = failure.Detail
		}
	case SessionUnparkFailureWorkingDirectoryUnavailable:
		failsSubagent, detail = true, failure.Value
	case SessionUnparkFailureKeepDestination:
		unclaimedMoveID, keep = &failure.MoveID, &failure
	case SessionUnparkFailureUnclaimedMove:
		unclaimedMoveID = &failure.MoveID
		published.ID = sessionID
		published.SetLastFailureWords(core.SessionFailureMove, l10n.Msg("The destination worker started without the Move handoff. The session is still parked on its previous profile. Try Move again."))
		detail = *published.LastError
	}
	_, err = submitDatabaseWrite("fail_session_unpark", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		state, archive := core.SessionStateParked, false
		var move *core.MoveOperation
		if unclaimedMoveID != nil {
			move, err = startingParkedMoveWith(tx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			if move == nil || move.OperationID != *unclaimedMoveID {
				return struct{}{}, errors.New("parked Move changed before its failed wake")
			}
		}
		if keep != nil {
			intent, err := loadWorkerRestartWith(tx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			if intent == nil || !intent.HasParkedSource || intent.OperationID != operationID ||
				(intent.UnclaimedMoveID != nil && *intent.UnclaimedMoveID != keep.MoveID) {
				return struct{}{}, errors.New("parked Move boot changed before settling the missing handoff")
			}
			if err := missingMoveHandoffWith(tx, move, intent, keep.NativeSessionID); err != nil {
				return struct{}{}, err
			}
			if _, err := publishWorkerRestartAWS(tx, sessionID, &operationID); err != nil {
				return struct{}{}, err
			}
			if err := finishWorkerRestartWith(tx, sessionID, operationID); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, tx.Commit()
		}
		if failsSubagent {
			isSubagent, err := isSubagentWith(tx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			if isSubagent {
				state = core.SessionStateError
			}
		}
		if state == core.SessionStateError {
			hasCheckpoint, err := hasCheckpointWith(tx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			archive = !hasCheckpoint
		}
		result, err := tx.Exec(`UPDATE sessions SET state=?5, last_error=?3, updated_at=?4, archived=CASE WHEN ?6 THEN 1 ELSE archived END
             WHERE session_id=?1 AND state='running'
             AND EXISTS (SELECT 1 FROM worker_restart_intents WHERE session_id=?1 AND operation_id=?2
                         AND json_extract(parked_source_json, '$.unclaimed_move_id') IS ?7)`,
			sessionID, operationID, detail, core.FormatChronoRFC3339(time.Now()), state.AsStr(), archive, unclaimedMoveID)
		if err != nil {
			return struct{}{}, err
		}
		if settled, err := result.RowsAffected(); err != nil {
			return struct{}{}, err
		} else if settled != 1 {
			return struct{}{}, errors.New("failed wake no longer owns the running session")
		}
		if archive {
			if _, err := settleRecipientMailboxWith(tx, sessionID, detail+". "+core.FailedChildCloseGuidance, core.UnattemptedDispositionFail); err != nil {
				return struct{}{}, err
			}
		}
		if state == core.SessionStateParked {
			if err := restoreParkedSource(tx, sessionID, operationID); err != nil {
				return struct{}{}, err
			}
		}
		if move != nil {
			if err := settleParkedMoveWith(tx, move, &detail, core.NoInPlaceMoveNotice); err != nil {
				return struct{}{}, err
			}
			if err := saveFailureFact(tx, &published); err != nil {
				return struct{}{}, err
			}
		}
		if err := finishWorkerRestartWith(tx, sessionID, operationID); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}
