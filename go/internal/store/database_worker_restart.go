// Port of mj-store/src/database/worker_restart.rs.

// A detached worker boot remains recoverable after the daemon releases
// admission.
//
// The functions that require the session's worker permit take the context
// carrying it (see worker_lifecycle.go).

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type WorkerRestartIntent struct {
	OperationID  string
	Target       core.TargetLocator
	DesiredBuild string
}

func BeginWorkerRestart(ctx context.Context, sessionID string, intent *WorkerRestartIntent) error {
	return beginWorkerRestartFor(ctx, sessionID, intent, false, false, nil, nil)
}

// BeginSessionUnpark makes the wake and its boot owner visible together.
// Recovery must never see a still-parked session whose worker has already
// accepted launch. destination is the session as the wake moves it, when
// the wake changes its profile or harness.
// A refresh supplies a non-nil stagedAwsProfile, including one pointing at
// nil to clear the pin. An unchanged staged profile supplies nil.
func BeginSessionUnpark(ctx context.Context, sessionID string, intent *WorkerRestartIntent, destination *core.SessionRecord, stagedAwsProfile **string) error {
	return beginWorkerRestartFor(ctx, sessionID, intent, true, false, destination, stagedAwsProfile)
}

// BeginSubagentUnpark is BeginSessionUnpark restricted to a parked child.
func BeginSubagentUnpark(ctx context.Context, sessionID string, intent *WorkerRestartIntent, destination *core.SessionRecord, stagedAwsProfile **string) error {
	return beginWorkerRestartFor(ctx, sessionID, intent, true, true, destination, stagedAwsProfile)
}

func beginWorkerRestartFor(ctx context.Context, sessionID string, intent *WorkerRestartIntent, unpark, requireSubagent bool, destination *core.SessionRecord, stagedAwsProfile **string) error {
	if _, err := Require(ctx, sessionID); err != nil {
		return err
	}
	if stagedAwsProfile != nil && *stagedAwsProfile != nil && !core.AwsCredentialsValidProfileName(**stagedAwsProfile) {
		return errors.New("invalid staged AWS profile name")
	}
	// NULL means no restaging; an empty name clears a previous selection.
	var staged *string
	if stagedAwsProfile != nil {
		name := ""
		if *stagedAwsProfile != nil {
			name = **stagedAwsProfile
		}
		staged = &name
	}
	_, err := submitDatabaseWrite("begin_worker_restart", func(connection *Connection) (struct{}, error) {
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
		result, err := tx.Exec(`INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase,staged_aws_profile)
             VALUES (?1,?2,?3,?4,'prepared',?5) ON CONFLICT(session_id) DO NOTHING`,
			sessionID, intent.OperationID, string(target), intent.DesiredBuild, staged)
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
                     WHERE session_id=?1 AND state='parked'
                       AND (NOT ?4 OR EXISTS (SELECT 1 FROM subagent_sessions WHERE child_session_id=?1))`,
				sessionID, core.FormatChronoRFC3339(time.Now()), profile, requireSubagent)
			if err != nil {
				return struct{}{}, err
			}
			if woken, err := result.RowsAffected(); err != nil {
				return struct{}{}, err
			} else if woken != 1 {
				if requireSubagent {
					return struct{}{}, errors.New("only a parked sub-agent can accept a wake")
				}
				return struct{}{}, errors.New("only a parked session can accept a wake")
			}
			if err := clearSubagentAutoSuspendAndParkedAt(tx, sessionID); err != nil {
				return struct{}{}, err
			}
		}
		if destination != nil {
			if err := updateUnparkDestination(tx, destination); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func updateUnparkDestination(tx Queryer, record *core.SessionRecord) error {
	subagents, err := optionalJSONColumn(record.Subagents)
	if err != nil {
		return err
	}
	oracleChoice, err := optionalJSONColumn(record.OracleChoice)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE sessions SET last_profile=?2, harness_kind=?3, target_template_id=?4,
         native_session_id=?5, subagents=?6, oracle_choice=?7 WHERE session_id=?1`,
		record.ID, record.LastProfile, record.HarnessKind.ID(), record.TargetTemplateID,
		record.NativeSessionID, subagents, oracleChoice)
	return err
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
		previous, next := phase.Transition()
		result, err := connection.Exec("UPDATE worker_restart_intents SET phase=?3 WHERE session_id=?1 AND operation_id=?2 AND phase=?4",
			sessionID, operationID, next, previous)
		if err != nil {
			return struct{}{}, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("worker restart ownership changed")
		}
		return struct{}{}, nil
	})
	return err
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
	found, err := valuesOptional(conn.QueryRow("SELECT operation_id,target_json,desired_build FROM worker_restart_intents WHERE session_id=?1", sessionID).
		Scan(&intent.OperationID, &target, &intent.DesiredBuild))
	if err != nil || !found {
		return nil, err
	}
	intent.Target, err = core.UnmarshalTargetLocator([]byte(target))
	if err != nil {
		return nil, err
	}
	return &intent, nil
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

// RecordWorkerRestartAwsProfile binds staged files to the existing boot
// owner before sending the start command. profile nil records that the boot
// clears the pin.
func RecordWorkerRestartAwsProfile(ctx context.Context, sessionID, operationID string, profile *string) error {
	owner, err := Require(ctx, sessionID)
	if err != nil {
		return err
	}
	if !owner.OwnsBoot(operationID) {
		return errors.New("worker boot ownership changed")
	}
	if profile != nil && !core.AwsCredentialsValidProfileName(*profile) {
		return errors.New("invalid staged AWS profile name")
	}
	name := ""
	if profile != nil {
		name = *profile
	}
	_, err = submitDatabaseWrite("record_worker_restart_aws_profile", func(connection *Connection) (struct{}, error) {
		result, err := connection.Exec(`UPDATE worker_restart_intents SET staged_aws_profile=?3
             WHERE session_id=?1 AND operation_id=?2 AND phase='swapping'`,
			sessionID, operationID, name)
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

// ActivateWorkerRestart: the worker has reached readiness. Publish the
// staged AWS profile and retire its intent in the same transaction. NULL
// means no restaging, while an empty name means the activation clears a
// previous selection.
func ActivateWorkerRestart(ctx context.Context, sessionID, operationID string) error {
	if _, err := Require(ctx, sessionID); err != nil {
		return err
	}
	_, err := submitDatabaseWrite("activate_worker_restart", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := publishWorkerRestartAwsProfile(tx, sessionID, operationID); err != nil {
			return struct{}{}, err
		}
		if err := finishWorkerRestartWith(tx, sessionID, operationID); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func publishWorkerRestartAwsProfile(tx Queryer, sessionID, operationID string) error {
	_, err := tx.Exec(`UPDATE sessions
         SET staged_aws_profile=(SELECT NULLIF(staged_aws_profile, '') FROM worker_restart_intents
                                 WHERE session_id=?1 AND operation_id=?2)
         WHERE session_id=?1 AND EXISTS (
             SELECT 1 FROM worker_restart_intents
             WHERE session_id=?1 AND operation_id=?2 AND staged_aws_profile IS NOT NULL)`,
		sessionID, operationID)
	return err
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

// SubagentUnparkFailure is why a sub-agent wake failed.
//
//sumtype:decl
type SubagentUnparkFailure interface {
	isSubagentUnparkFailure()
}

type SubagentUnparkFailureRetryable struct {
	Detail   string
	Evidence *core.WakeFailure
}

type SubagentUnparkFailureWorkingDirectoryUnavailable struct{ Value string }

func (SubagentUnparkFailureRetryable) isSubagentUnparkFailure()                   {}
func (SubagentUnparkFailureWorkingDirectoryUnavailable) isSubagentUnparkFailure() {}

// FailSessionUnpark settles a failed wake and its boot intent in one
// transaction.
func FailSessionUnpark(ctx context.Context, sessionID, operationID string, failure SubagentUnparkFailure) error {
	return FailSessionUnparkWithRollback(ctx, sessionID, operationID, failure, nil)
}

// FailSubagentUnpark is FailSessionUnpark restricted to a child.
func FailSubagentUnpark(ctx context.Context, sessionID, operationID string, failure SubagentUnparkFailure) error {
	return FailSubagentUnparkWithRollback(ctx, sessionID, operationID, failure, nil)
}

// FailSessionUnparkWithRollback also restores the session's settings from
// rollback when the failed wake leaves the session parked.
func FailSessionUnparkWithRollback(ctx context.Context, sessionID, operationID string, failure SubagentUnparkFailure, rollback *core.SessionRecord) error {
	return failSessionUnparkWithRollback(ctx, sessionID, operationID, failure, rollback, false)
}

// FailSubagentUnparkWithRollback is FailSessionUnparkWithRollback restricted
// to a child.
func FailSubagentUnparkWithRollback(ctx context.Context, sessionID, operationID string, failure SubagentUnparkFailure, rollback *core.SessionRecord) error {
	return failSessionUnparkWithRollback(ctx, sessionID, operationID, failure, rollback, true)
}

func failSessionUnparkWithRollback(ctx context.Context, sessionID, operationID string, failure SubagentUnparkFailure, rollback *core.SessionRecord, requireSubagent bool) error {
	owner, err := Require(ctx, sessionID)
	if err != nil {
		return err
	}
	if !owner.OwnsBoot(operationID) {
		return errors.New("unpark ownership changed")
	}
	var state core.SessionState
	var detail string
	switch failure := failure.(type) {
	case SubagentUnparkFailureRetryable:
		state = core.SessionStateParked
		if failure.Evidence != nil {
			detail, err = failure.Evidence.Encode(failure.Detail)
			if err != nil {
				return err
			}
		} else {
			detail = failure.Detail
		}
	case SubagentUnparkFailureWorkingDirectoryUnavailable:
		state, detail = core.SessionStateError, failure.Value
	}
	_, err = submitDatabaseWrite("fail_subagent_unpark", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		var isSubagent bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1)", sessionID).Scan(&isSubagent); err != nil {
			return struct{}{}, err
		}
		archive := false
		if isSubagent && state == core.SessionStateError {
			hasCheckpoint, err := hasCheckpointWith(tx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			archive = !hasCheckpoint
		}
		result, err := tx.Exec(`UPDATE sessions SET state=?5, last_error=?3, updated_at=?4, archived=CASE WHEN ?6 THEN 1 ELSE archived END
             WHERE session_id=?1 AND state='running'
             AND EXISTS (SELECT 1 FROM worker_restart_intents WHERE session_id=?1 AND operation_id=?2)
             AND (NOT ?7 OR EXISTS (SELECT 1 FROM subagent_sessions WHERE child_session_id=?1))`,
			sessionID, operationID, detail, core.FormatChronoRFC3339(time.Now()), state.AsStr(), archive, requireSubagent)
		if err != nil {
			return struct{}{}, err
		}
		if settled, err := result.RowsAffected(); err != nil {
			return struct{}{}, err
		} else if settled != 1 {
			if requireSubagent {
				return struct{}{}, errors.New("failed wake no longer owns the running child")
			}
			return struct{}{}, errors.New("failed wake no longer owns the running session")
		}
		if archive {
			if _, err := settleRecipientMailboxWith(tx, sessionID, detail+". "+core.FailedChildCloseGuidance, core.UnattemptedDispositionFail); err != nil {
				return struct{}{}, err
			}
		}
		if state == core.SessionStateParked && rollback != nil {
			if err := updateUnparkDestination(tx, rollback); err != nil {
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
