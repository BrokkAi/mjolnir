// Port of mj-store/src/database/session_restart.rs.

// Durable intent for one daemon-owned session restart.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// sessionRestartNow is Utc::now().to_rfc3339().
func sessionRestartNow() string {
	return core.FormatChronoRFC3339(time.Now())
}

// sessionRestartRowsAffected is rusqlite's execute count.
func sessionRestartRowsAffected(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

type SessionRestartPhase int

const (
	SessionRestartPhaseStopping SessionRestartPhase = iota
	SessionRestartPhaseRestoringInPlace
	SessionRestartPhaseRecreatingContainer
	SessionRestartPhaseCancelRequested
	SessionRestartPhaseFallback
)

// String is the Rust Debug name, which error messages show.
func (p SessionRestartPhase) String() string { //l10n:ignore debug form for logs and test failures
	switch p {
	case SessionRestartPhaseStopping:
		return "Stopping"
	case SessionRestartPhaseRestoringInPlace:
		return "RestoringInPlace"
	case SessionRestartPhaseRecreatingContainer:
		return "RecreatingContainer"
	case SessionRestartPhaseCancelRequested:
		return "CancelRequested"
	case SessionRestartPhaseFallback:
		return "Fallback"
	}
	return fmt.Sprintf("SessionRestartPhase(%d)", int(p))
}

// asStr is the phase's stored text.
func (p SessionRestartPhase) asStr() string {
	switch p {
	case SessionRestartPhaseStopping:
		return "stopping"
	case SessionRestartPhaseRestoringInPlace:
		return "restoring_in_place"
	case SessionRestartPhaseRecreatingContainer:
		return "recreating_container"
	case SessionRestartPhaseCancelRequested:
		return "cancel_requested"
	case SessionRestartPhaseFallback:
		return "fallback"
	}
	panic(fmt.Sprintf("unknown session restart phase %d", int(p)))
}

func sessionRestartPhaseParse(value string) (SessionRestartPhase, error) {
	switch value {
	case "stopping":
		return SessionRestartPhaseStopping, nil
	case "restoring_in_place":
		return SessionRestartPhaseRestoringInPlace, nil
	case "recreating_container":
		return SessionRestartPhaseRecreatingContainer, nil
	case "cancel_requested":
		return SessionRestartPhaseCancelRequested, nil
	case "fallback":
		return SessionRestartPhaseFallback, nil
	}
	return 0, fmt.Errorf("unknown session restart phase %q", value)
}

func (p SessionRestartPhase) canFollow(next SessionRestartPhase) bool {
	if p == next || next == SessionRestartPhaseCancelRequested {
		return true
	}
	switch p {
	case SessionRestartPhaseStopping:
		return next == SessionRestartPhaseRestoringInPlace || next == SessionRestartPhaseRecreatingContainer || next == SessionRestartPhaseFallback
	case SessionRestartPhaseRestoringInPlace:
		return next == SessionRestartPhaseFallback
	case SessionRestartPhaseRecreatingContainer:
		return next == SessionRestartPhaseRestoringInPlace
	default:
		return false
	}
}

type SessionRestartIntent struct {
	SessionID                       string
	OperationID                     string
	Phase                           SessionRestartPhase
	CheckpointSHA256                *string
	Handoff                         *core.CheckpointMetadata
	CheckpointStarted               bool
	ContainerRecreationAcknowledged bool
	// Automatic is the historical automatic recreation intent. New daemons
	// never create one; recovery retains this marker to reconcile operations
	// accepted by older builds.
	Automatic        bool
	ContainerUpgrade *targets.RetainedContainer
}

// IsCommittedContainerUpgrade reports whether the intent is a container upgrade
// that has begun to replace the source. From then on only that upgrade can
// finish or repair the session, so it owns the outcome of the worker it starts.
// Before that nothing has changed, and the upgrade can still be cancelled.
func (i *SessionRestartIntent) IsCommittedContainerUpgrade() bool {
	return i != nil && i.ContainerUpgrade != nil && i.Phase == SessionRestartPhaseRecreatingContainer
}

// upgradeTeardownBegun applies only to a recorded upgrade. The session's
// recorded container upgrade is held when a teardown began under it: the
// session failed, or a Destroy that the upgrade's commit made permanent is
// still closing it. BeginSessionDestroy retires the owned environment in the
// same transaction, so an environment that is missing, not owned by the
// session or not active shows the teardown began. The broad test is valid
// only here, inside a session that failed under a recorded upgrade; it is not
// a statement about when any session can resume.
func upgradeTeardownBegun(state core.SessionState, closeKind *core.CloseKind, committed bool, sessionID string, environmentOwner *string, environmentPhase string) bool {
	closing := state == core.SessionStateDestroying && committed &&
		closeKind != nil && *closeKind == core.CloseKindClose
	if state != core.SessionStateError && !closing {
		return false
	}
	return environmentOwner == nil || *environmentOwner != sessionID || environmentPhase != string(EnvironmentPhaseActive)
}

// SessionRecoveryHold reads the same decision as the committed projection,
// without having to decode the retained container plan.
func SessionRecoveryHold(sessionID string) (core.RecoveryHold, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return "", err
	}
	defer connection.Close()
	_, hold, err := recoveryHoldWith(connection, sessionID)
	return hold, err
}

// RestartWithRecoveryHold rechecks both facts in one snapshot at upgrade admission.
func RestartWithRecoveryHold(sessionID string) (*SessionRestartIntent, core.RecoveryHold, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, "", err
	}
	defer connection.Close()
	snapshot, err := connection.Begin()
	if err != nil {
		return nil, "", err
	}
	defer snapshot.Rollback()
	intent, err := loadSessionRestartWith(snapshot, sessionID)
	if err != nil {
		return nil, "", err
	}
	_, hold, err := recoveryHoldWith(snapshot, sessionID)
	return intent, hold, err
}

// Presence also tracks uncommitted upgrades so changes to their environment
// will refresh the decision. A failed Destroy without an upgrade needs positive
// evidence from BeginSessionDestroy. Retirement and old failure stamps alone
// are ambiguous.
func recoveryHoldWith(q Queryer, sessionID string) (bool, core.RecoveryHold, error) {
	var destroyStarted bool
	var storedState string
	var phase, storedKind, owner, environmentPhase *string
	err := q.QueryRow(`SELECT s.destroy_started,r.phase,s.state,s.close_kind,e.owner_session_id,e.phase
FROM sessions s
LEFT JOIN session_restart_intents r ON s.session_id=r.session_id AND r.container_upgrade_json IS NOT NULL
LEFT JOIN environment_bindings b ON b.session_id=s.session_id
LEFT JOIN environments e ON e.environment_id=b.environment_id
WHERE s.session_id=?1 AND (r.phase IS NOT NULL OR s.destroy_started=1)`, sessionID).Scan(&destroyStarted, &phase, &storedState, &storedKind, &owner, &environmentPhase)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	// BeginSessionDestroy supersedes even an uncommitted upgrade. Keep
	// its intent and image pin until the owner explicitly retries Destroy.
	if destroyStarted {
		if phase != nil {
			return true, core.RecoveryHoldHeldUpgrade, nil
		}
		return true, core.RecoveryHoldFailedDestroy, nil
	}
	// Only an upgrade can match an unmarked row. Older stores have no
	// Destroy marker, so retain their teardown rules.
	state, ok := core.SessionStateFromStored(storedState)
	if !ok {
		return false, "", fmt.Errorf("session %s has an unknown state %q", sessionID, storedState)
	}
	var closeKind *core.CloseKind
	// An unknown close kind counts as none, as LoadState reads it.
	if storedKind != nil {
		if kind, ok := core.CloseKindFromStored(*storedKind); ok {
			closeKind = &kind
		}
	}
	committed := *phase == SessionRestartPhaseRecreatingContainer.asStr()
	var activePhase string
	if environmentPhase != nil {
		activePhase = *environmentPhase
	}
	if upgradeTeardownBegun(state, closeKind, committed, sessionID, owner, activePhase) {
		return true, core.RecoveryHoldHeldUpgrade, nil
	}
	if committed {
		return true, core.RecoveryHoldCommittedUpgrade, nil
	}
	return true, core.RecoveryHoldNone, nil
}

// BeginSessionRestart creates one intent, or returns the unfinished intent
// the session already owns.
func BeginSessionRestart(sessionID, operationID string, cancelled *atomic.Bool, containerRecreationAcknowledged bool) (SessionRestartIntent, error) {
	return beginSessionRestartWith(sessionID, operationID, cancelled, nil, nil)
}

// BeginContainerUpgrade records the upgrade's intent. With settings it also
// writes them and their directory suggestions, refusing when the record no
// longer matches the baseline they were validated against.
func BeginContainerUpgrade(sessionID, operationID string, cancelled *atomic.Bool, plan targets.RetainedContainer, settings *ValidatedContainerSettings) (SessionRestartIntent, error) {
	return beginSessionRestartWith(sessionID, operationID, cancelled, &plan, settings)
}

func beginSessionRestartWith(sessionID, operationID string, cancelled *atomic.Bool, containerUpgrade *targets.RetainedContainer, settings *ValidatedContainerSettings) (SessionRestartIntent, error) {
	return submitDatabaseWrite("begin_session_restart", func(connection *Connection) (SessionRestartIntent, error) {
		if cancelled.Load() {
			return SessionRestartIntent{}, core.OperationCancelled("Restart was cancelled before its durable intent was recorded")
		}
		tx, err := connection.Begin()
		if err != nil {
			return SessionRestartIntent{}, err
		}
		defer tx.Rollback()
		existing, err := loadSessionRestartWith(tx, sessionID)
		if err != nil {
			return SessionRestartIntent{}, err
		}
		if existing != nil {
			if !reflect.DeepEqual(existing.ContainerUpgrade, containerUpgrade) {
				return SessionRestartIntent{}, errors.New("another Restart or container upgrade already owns this session")
			}
			if err := tx.Commit(); err != nil {
				return SessionRestartIntent{}, err
			}
			return *existing, nil
		}
		record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil {
			return SessionRestartIntent{}, err
		}
		if record == nil {
			return SessionRestartIntent{}, fmt.Errorf("unknown session %s", sessionID)
		}
		if err := record.RequireNoPendingResize(); err != nil {
			return SessionRestartIntent{}, err
		}
		// A Restart never acquires replacement authority from an image or
		// settings mismatch, including an acknowledgment sent by an old
		// client.
		if cancelled.Load() {
			return SessionRestartIntent{}, core.OperationCancelled("Restart was cancelled before its durable intent was recorded")
		}
		if settings != nil {
			if _, err := writeValidatedContainerSettings(tx, record, settings, sessionRestartNow()); err != nil {
				return SessionRestartIntent{}, err
			}
		}
		var upgradeJSON *string
		if containerUpgrade != nil {
			encoded, err := databaseMarshalJSON(containerUpgrade)
			if err != nil {
				return SessionRestartIntent{}, err
			}
			text := string(encoded)
			upgradeJSON = &text
		}
		if _, err := tx.Exec(`INSERT INTO session_restart_intents(session_id, operation_id, phase, updated_at, container_upgrade_json)
             VALUES (?1, ?2, 'stopping', ?3, ?4)`, sessionID, operationID, sessionRestartNow(), upgradeJSON); err != nil {
			return SessionRestartIntent{}, err
		}
		if err := tx.Commit(); err != nil {
			return SessionRestartIntent{}, err
		}
		return SessionRestartIntent{
			SessionID:        sessionID,
			OperationID:      operationID,
			Phase:            SessionRestartPhaseStopping,
			ContainerUpgrade: containerUpgrade,
		}, nil
	})
}

// LoadRestartAndSession reads a session's restart intent and its record from
// one snapshot; ok is false when the session has no intent.
func LoadRestartAndSession(sessionID string) (intent SessionRestartIntent, session core.SessionRecord, ok bool, err error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return SessionRestartIntent{}, core.SessionRecord{}, false, err
	}
	defer connection.Close()
	snapshot, err := connection.Begin()
	if err != nil {
		return SessionRestartIntent{}, core.SessionRecord{}, false, err
	}
	defer snapshot.Rollback()
	loaded, err := loadSessionRestartWith(snapshot, sessionID)
	if err != nil || loaded == nil {
		return SessionRestartIntent{}, core.SessionRecord{}, false, err
	}
	record, err := loadSessionWith(snapshot, sessionID, configuredSessionsRoot())
	if err != nil {
		return SessionRestartIntent{}, core.SessionRecord{}, false, err
	}
	if record == nil {
		return SessionRestartIntent{}, core.SessionRecord{}, false, errors.New("Restart session is missing")
	}
	return *loaded, *record, true, nil
}

// sessionRestartScan reads one session_restart_intents row whose columns
// follow the session ID: operation_id, phase, checkpoint_sha256,
// checkpoint_started, container_recreation_acknowledged, automatic,
// container_upgrade_json, handoff_json.
func sessionRestartScan(scan func(dest ...any) error, sessionID *string) (SessionRestartIntent, error) {
	var intent SessionRestartIntent
	var phase string
	var upgradeJSON, handoffJSON *string
	destinations := []any{&intent.OperationID, &phase, &intent.CheckpointSHA256, &intent.CheckpointStarted,
		&intent.ContainerRecreationAcknowledged, &intent.Automatic, &upgradeJSON, &handoffJSON}
	if sessionID == nil {
		destinations = append([]any{&intent.SessionID}, destinations...)
	} else {
		intent.SessionID = *sessionID
	}
	if err := scan(destinations...); err != nil {
		return SessionRestartIntent{}, err
	}
	var err error
	if intent.Phase, err = sessionRestartPhaseParse(phase); err != nil {
		return SessionRestartIntent{}, err
	}
	if handoffJSON != nil {
		var handoff core.CheckpointMetadata
		if err := json.Unmarshal([]byte(*handoffJSON), &handoff); err != nil {
			return SessionRestartIntent{}, err
		}
		intent.Handoff = &handoff
	}
	if upgradeJSON != nil {
		var upgrade targets.RetainedContainer
		if err := json.Unmarshal([]byte(*upgradeJSON), &upgrade); err != nil {
			return SessionRestartIntent{}, err
		}
		intent.ContainerUpgrade = &upgrade
	}
	return intent, nil
}

func LoadSessionRestarts() ([]SessionRestartIntent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	type stored struct {
		intent SessionRestartIntent
		err    error
	}
	rows, err := valuesQueryMap(connection, `SELECT session_id, operation_id, phase, checkpoint_sha256, checkpoint_started, container_recreation_acknowledged, automatic, container_upgrade_json, handoff_json
         FROM session_restart_intents ORDER BY session_id`, nil, func(rows *sql.Rows) (stored, error) {
		// A row that does not decode fails the load after the rows are read,
		// as Rust's map over the rows does.
		intent, err := sessionRestartScan(rows.Scan, nil)
		return stored{intent: intent, err: err}, nil
	})
	if err != nil {
		return nil, err
	}
	intents := make([]SessionRestartIntent, 0, len(rows))
	for _, row := range rows {
		if row.err != nil {
			return nil, row.err
		}
		intents = append(intents, row.intent)
	}
	return intents, nil
}

func RecordSessionRestartCheckpoint(sessionID, operationID, checkpointSHA256 string) error {
	_, err := submitDatabaseWrite("record_session_restart_checkpoint", func(connection *Connection) (struct{}, error) {
		changed, err := sessionRestartRowsAffected(connection.Exec(`UPDATE session_restart_intents SET checkpoint_sha256=?3, updated_at=?4
             WHERE session_id=?1 AND operation_id=?2`, sessionID, operationID, checkpointSHA256, sessionRestartNow()))
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("session restart ownership changed before checkpoint was recorded")
		}
		return struct{}{}, nil
	})
	return err
}

func MarkSessionRestartCheckpointStarted(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("mark_session_restart_checkpoint_started", func(connection *Connection) (struct{}, error) {
		changed, err := sessionRestartRowsAffected(connection.Exec(`UPDATE session_restart_intents SET checkpoint_started=1, updated_at=?3
             WHERE session_id=?1 AND operation_id=?2`, sessionID, operationID, sessionRestartNow()))
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("session restart ownership changed before checkpointing")
		}
		return struct{}{}, nil
	})
	return err
}

func AdvanceSessionRestart(sessionID, operationID string, phase SessionRestartPhase) error {
	_, err := submitDatabaseWrite("advance_session_restart", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		current, err := loadSessionRestartWith(tx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if current == nil {
			return struct{}{}, errors.New("session restart intent disappeared")
		}
		if current.OperationID != operationID {
			return struct{}{}, errors.New("session restart ownership changed")
		}
		if !current.Phase.canFollow(phase) {
			return struct{}{}, fmt.Errorf("invalid session restart phase transition from %s to %s", current.Phase, phase)
		}
		if phase == SessionRestartPhaseRecreatingContainer {
			if current.ContainerUpgrade != nil {
				return struct{}{}, errors.New("explicit replacement requires atomic idle and child admission")
			}
			record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
			if err != nil {
				return struct{}{}, err
			}
			if record == nil {
				return struct{}{}, errors.New("session disappeared before Restart recreation")
			}
			sealed := current.ContainerRecreationAcknowledged && current.CheckpointStarted &&
				current.CheckpointSHA256 != nil && record.Checkpoint != nil &&
				record.Checkpoint.Sha256 == *current.CheckpointSHA256
			if !sealed {
				return struct{}{}, errors.New("Restart recreation requires its own sealed checkpoint")
			}
			switch record.State {
			case core.SessionStateClosing, core.SessionStateDestroying, core.SessionStateError,
				core.SessionStateStopped, core.SessionStateProvisioning:
			default:
				return struct{}{}, errors.New("Restart recreation cannot remove an unsealed live session")
			}
		}
		if _, err := tx.Exec(`UPDATE session_restart_intents SET phase=?3, updated_at=?4
             WHERE session_id=?1 AND operation_id=?2`, sessionID, operationID, phase.asStr(), sessionRestartNow()); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// RequestSessionRestartCancel retains the settings lock while cancellation
// unwinds, but never recovers accepted cancellation as another Restart after
// a daemon crash.
func RequestSessionRestartCancel(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("request_session_restart_cancel", func(connection *Connection) (struct{}, error) {
		current, err := loadSessionRestartWith(connection, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if current.IsCommittedContainerUpgrade() && current.OperationID == operationID {
			return struct{}{}, errors.New("container replacement already started and cannot be cancelled")
		}
		_, err = connection.Exec("UPDATE session_restart_intents SET phase='cancel_requested', updated_at=?3 WHERE session_id=?1 AND operation_id=?2",
			sessionID, operationID, sessionRestartNow())
		return struct{}{}, err
	})
	return err
}

// RecoverCancelledSessionRestart keeps a cancelled Restart from becoming an
// ordinary pending suspension on startup: it retains its environment and
// settles the recovery row atomically.
func RecoverCancelledSessionRestart(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("recover_cancelled_session_restart", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		current, err := loadSessionRestartWith(tx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if current != nil && current.OperationID == operationID && current.Phase == SessionRestartPhaseCancelRequested {
			record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
			if err != nil {
				return struct{}{}, err
			}
			if record != nil && record.State == core.SessionStateClosing {
				record.State = core.SessionStateError
				message := "Restart was cancelled; the environment was retained. Resume or suspend to continue."
				record.LastError = &message
				record.UpdatedAt = sessionRestartNow()
				if err := updateLifecycleFields(tx, record); err != nil {
					return struct{}{}, err
				}
			}
			if _, err := tx.Exec("DELETE FROM session_restart_intents WHERE session_id=?1 AND operation_id=?2", sessionID, operationID); err != nil {
				return struct{}{}, err
			}
			if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", sessionID); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func FinishSessionRestart(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("finish_session_restart", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		removed, err := changedRows(tx.Exec("DELETE FROM session_restart_intents WHERE session_id=?1 AND operation_id=?2", sessionID, operationID))
		if err != nil {
			return struct{}{}, err
		}
		if removed == 1 {
			if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", sessionID); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// CompleteSessionRestart finishes the in-place restore and releases its
// final generation together.
func CompleteSessionRestart(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("complete session restart", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		removed, err := changedRows(tx.Exec("DELETE FROM session_restart_intents WHERE session_id=?1 AND operation_id=?2", sessionID, operationID))
		if err != nil {
			return struct{}{}, err
		}
		if removed != 1 {
			return struct{}{}, errors.New("Restart intent changed before completion")
		}
		if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", sessionID); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func CancelSessionRestart(sessionID string) error {
	_, err := submitDatabaseWrite("cancel_session_restart", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM session_restart_intents WHERE session_id=?1", sessionID)
		return struct{}{}, err
	})
	return err
}

func loadSessionRestartWith(conn Queryer, sessionID string) (*SessionRestartIntent, error) {
	row := conn.QueryRow(`SELECT operation_id, phase, checkpoint_sha256, checkpoint_started, container_recreation_acknowledged, automatic, container_upgrade_json, handoff_json
         FROM session_restart_intents WHERE session_id=?1`, sessionID)
	intent, err := sessionRestartScan(row.Scan, &sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &intent, nil
}

// PrepareContainerUpgrade persists the immutable prepared image before
// stopping the source.
func PrepareContainerUpgrade(sessionID, operationID string, plan targets.RetainedContainer) error {
	_, err := submitDatabaseWrite("prepare_container_upgrade", func(connection *Connection) (struct{}, error) {
		encoded, err := databaseMarshalJSON(plan)
		if err != nil {
			return struct{}{}, err
		}
		changed, err := sessionRestartRowsAffected(connection.Exec("UPDATE session_restart_intents SET container_upgrade_json=?3 WHERE session_id=?1 AND operation_id=?2 AND phase IN ('stopping','recreating_container') AND container_upgrade_json IS NOT NULL",
			sessionID, operationID, string(encoded)))
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("container upgrade ownership changed during preparation")
		}
		return struct{}{}, nil
	})
	return err
}

// containerReplacementCommittedWith is whether a member of the environment has
// committed a container upgrade, which owns the environment's container from
// then on. Before it commits an upgrade has not touched the container, and the
// commit waits for every member that is using it. Child startup and
// replacement share the database writer's decision: a parked child's stale
// target cannot be woken after replacement commits.
func containerReplacementCommittedWith(conn Queryer, member string) (bool, error) {
	peers, err := environmentPeers(conn, member)
	if err != nil {
		return false, err
	}
	for _, peer := range peers {
		if peer.replacesContainer() {
			return true, nil
		}
	}
	return false, nil
}

// ContainerReplacementCommitted is containerReplacementCommittedWith for a
// caller about to start, probe or report the loss of the session's target.
func ContainerReplacementCommitted(sessionID string) (bool, error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer reader.Close()
	return containerReplacementCommittedWith(reader, sessionID)
}

// ensureContainerParentAvailable refuses while member's environment is being
// replaced.
func ensureContainerParentAvailable(conn Queryer, member string) error {
	upgrading, err := containerReplacementCommittedWith(conn, member)
	if err != nil {
		return err
	}
	if upgrading {
		return core.BorrowRefusalContainerUpgrading{}
	}
	return nil
}

// EnsureContainerParentAvailable refuses while the session's environment is
// being replaced, for a caller about to use its running container.
func EnsureContainerParentAvailable(sessionID string) error {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return err
	}
	defer reader.Close()
	return ensureContainerParentAvailable(reader, sessionID)
}

// ensureNoPeerContainerUpgrade refuses while another member's committed
// replacement owns the environment. An environment replacement may boot its
// own worker before releasing its intent. Other members of the environment
// must wait for that release. An upgrade that has not committed waits for
// them instead (TryCommitContainerUpgrade).
func ensureNoPeerContainerUpgrade(conn Queryer, sessionID string) error {
	peers, err := environmentPeers(conn, sessionID)
	if err != nil {
		return err
	}
	for _, peer := range peers {
		if peer.id != sessionID && peer.replacesContainer() {
			return core.RefusalPreconditionf("The container this session shares with session %s is being upgraded. Retry when that upgrade finishes. If it failed, retry it from session %s, or destroy that session.", peer.id, peer.id).Final()
		}
	}
	return nil
}

type environmentPeer struct {
	id               string
	state            core.SessionState
	hasTarget        bool
	restartingWorker bool
	kind             *string
	upgradePhase     *string
}

// replacesContainer is whether the member's container upgrade has committed,
// as SessionRestartIntent.IsCommittedContainerUpgrade decides for an intent.
func (peer environmentPeer) replacesContainer() bool {
	return peer.upgradePhase != nil && *peer.upgradePhase == SessionRestartPhaseRecreatingContainer.asStr()
}

func (peer environmentPeer) upgradeBlocker() l10n.Message {
	var format l10n.Text = "child session %s (%s)"
	if peer.kind != nil {
		switch core.SubagentKind(*peer.kind) {
		case core.SubagentKindWorker:
			format = "worker session %s (%s)"
		case core.SubagentKindReviewer:
			format = "reviewer session %s (%s)"
		case core.SubagentKindOracle:
			format = "oracle session %s (%s)"
		}
	}
	return l10n.Msg(format, peer.id, peer.state.LabelMessage())
}

// BoundEnvironmentMemberIDs is the operational sessions currently bound to
// the same environment as the member.
func BoundEnvironmentMemberIDs(member string) ([]string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	peers, err := environmentPeers(connection, member)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(peers))
	for _, peer := range peers {
		ids = append(ids, peer.id)
	}
	return ids, nil
}

func environmentPeers(conn Queryer, member string) ([]environmentPeer, error) {
	return valuesQueryMap(conn, `SELECT s.session_id, s.state, t.session_id IS NOT NULL,
                json_extract(c.record_json, '$.kind'), r.phase, w.session_id IS NOT NULL
         FROM environment_bindings b
         JOIN environment_bindings p ON p.environment_id = b.environment_id
         JOIN sessions s ON s.session_id = p.session_id
         LEFT JOIN session_targets t ON t.session_id = p.session_id
         LEFT JOIN subagent_sessions c ON c.child_session_id = p.session_id
         LEFT JOIN session_restart_intents r
             ON r.session_id = p.session_id AND r.container_upgrade_json IS NOT NULL
         LEFT JOIN worker_restart_intents w ON w.session_id = p.session_id
         WHERE b.session_id = ?1
         ORDER BY p.session_id`, []any{member}, func(rows *sql.Rows) (environmentPeer, error) {
		var peer environmentPeer
		var state string
		if err := rows.Scan(&peer.id, &state, &peer.hasTarget, &peer.kind, &peer.upgradePhase, &peer.restartingWorker); err != nil {
			return environmentPeer{}, err
		}
		peer.state = storedSessionState(state)
		return peer, nil
	})
}

//sumtype:decl
type ContainerUpgradeCommit interface {
	isContainerUpgradeCommit()
	IsCommitted() bool
}

type ContainerUpgradeCommitCommitted struct{}

// ContainerUpgradeCommitWaiting is the descriptions captured by the same
// transaction that refused replacement.
type ContainerUpgradeCommitWaiting struct{ Value []l10n.Message }

func (ContainerUpgradeCommitCommitted) isContainerUpgradeCommit() {}
func (ContainerUpgradeCommitWaiting) isContainerUpgradeCommit()   {}

func (ContainerUpgradeCommitCommitted) IsCommitted() bool { return true }
func (ContainerUpgradeCommitWaiting) IsCommitted() bool   { return false }

// ContainerUpgradeSourceMissing refuses an upgrade that has not committed
// once its confirmed source container or the session's workspace is gone:
// nothing could replace the container without it. Cancel is the one step
// that works whatever was lost; the loss itself says how to recover.
func ContainerUpgradeSourceMissing() core.Refusal {
	return core.RefusalPreconditionf("The original container or its workspace is unavailable, so Mjolnir could not upgrade it. Cancel this upgrade.").Final()
}

// TryCommitContainerUpgrade commits the replacement unless a session bound to
// the same environment is using it. waking names the sessions the caller knows
// are being started: a wake may start the container before it saves anything
// here.
func TryCommitContainerUpgrade(sessionID, operationID string, waking []string) (ContainerUpgradeCommit, error) {
	return submitDatabaseWrite("commit container upgrade", func(connection *Connection) (ContainerUpgradeCommit, error) {
		tx, err := connection.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		intent, err := loadSessionRestartWith(tx, sessionID)
		if err != nil {
			return nil, err
		}
		if intent == nil {
			return nil, errors.New("container upgrade intent disappeared")
		}
		if intent.OperationID != operationID || intent.ContainerUpgrade == nil ||
			(intent.Phase != SessionRestartPhaseStopping && intent.Phase != SessionRestartPhaseRecreatingContainer) {
			return nil, errors.New("container upgrade ownership changed or cancellation was accepted")
		}
		// The replacement needs its source until it commits, so a loss recorded
		// before then ends the upgrade while it can still be cancelled. A
		// committed upgrade owns the outcome either way.
		if intent.Phase == SessionRestartPhaseStopping {
			var lost bool
			if err := tx.QueryRow("SELECT placement_loss IS NOT NULL FROM sessions WHERE session_id=?1", sessionID).Scan(&lost); err != nil {
				return nil, err
			}
			if lost {
				return nil, ContainerUpgradeSourceMissing()
			}
		}
		peers, err := environmentPeers(tx, sessionID)
		if err != nil {
			return nil, err
		}
		var blockers []l10n.Message
		pendingDelegation := false
		for _, peer := range peers {
			moving, err := loadMoveOperationWith(tx, peer.id)
			if err != nil {
				return nil, err
			}
			if moving != nil && moving.IsActive() {
				blockers = append(blockers, l10n.Msg("moving session %s", peer.id))
			}
			if peer.id != sessionID && (peer.restartingWorker || slices.Contains(waking, peer.id) ||
				(peer.state != core.SessionStateParked && (peer.state.HasLiveWorker() || peer.hasTarget))) {
				blockers = append(blockers, peer.upgradeBlocker())
			}
			pending, err := hasPendingMutatingDelegationsWith(tx, peer.id)
			if err != nil {
				return nil, err
			}
			pendingDelegation = pendingDelegation || pending
		}
		if pendingDelegation {
			blockers = append(blockers, l10n.Msg("accepted delegation requests"))
		}
		if len(blockers) > 0 {
			return ContainerUpgradeCommitWaiting{Value: blockers}, nil
		}
		if _, err := tx.Exec("UPDATE session_restart_intents SET phase='recreating_container', updated_at=?3 WHERE session_id=?1 AND operation_id=?2",
			sessionID, operationID, sessionRestartNow()); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return ContainerUpgradeCommitCommitted{}, nil
	})
}

// ContainerUpgradeRecorded is whether a member of the session's environment
// has a container upgrade, pending or committed. Optional worker maintenance
// waits for it, because the upgrade replaces the worker, and so does the wake
// of a stopped shared container. Only a committed upgrade owns the container
// (ContainerReplacementCommitted).
func ContainerUpgradeRecorded(sessionID string) (bool, error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer reader.Close()
	return containerUpgradeRecordedWith(reader, sessionID)
}

func containerUpgradeRecordedWith(conn Queryer, sessionID string) (bool, error) {
	peers, err := environmentPeers(conn, sessionID)
	if err != nil {
		return false, err
	}
	for _, peer := range peers {
		if peer.upgradePhase != nil {
			return true, nil
		}
	}
	return false, nil
}

// RecordSessionRestartHandoff records the handoff the Restart owns before the
// relay can be sealed. Its digest and archive reference change in one
// database-writer decision.
func RecordSessionRestartHandoff(sessionID, operationID string, handoff *core.CheckpointMetadata) error {
	_, err := submitDatabaseWrite("record_session_restart_handoff", func(connection *Connection) (struct{}, error) {
		encoded, err := databaseMarshalJSON(handoff)
		if err != nil {
			return struct{}{}, err
		}
		changed, err := sessionRestartRowsAffected(connection.Exec("UPDATE session_restart_intents SET handoff_json=?3, checkpoint_sha256=?4, updated_at=?5 WHERE session_id=?1 AND operation_id=?2",
			sessionID, operationID, string(encoded), handoff.Sha256, sessionRestartNow()))
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("Restart ownership changed before its handoff was recorded")
		}
		return struct{}{}, nil
	})
	return err
}

func LoadSessionRestart(sessionID string) (*SessionRestartIntent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadSessionRestartWith(connection, sessionID)
}
