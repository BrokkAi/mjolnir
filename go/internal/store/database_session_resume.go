// Durable record that an accepted retained-environment Resume repair is
// unfinished.
//
// Resume acknowledges a repair of the session's retained environment before
// the slow work runs, so the acknowledgement alone says nothing a later
// daemon can read. One row per session, written before the acknowledgement
// and removed by the write that publishes Running (or by the lifecycle that
// ends without it), is the single owner of "retained repair unfinished". A
// daemon that stops while the repair runs leaves the row; the next daemon
// finishes the repair from it.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type SessionResumePhase string

const (
	// SessionResumePhaseRepairing: the repair has not published Running.
	SessionResumePhaseRepairing SessionResumePhase = "repairing"
	// SessionResumePhaseCheckoutPublished records successful checkout restoration.
	SessionResumePhaseCheckoutPublished SessionResumePhase = "checkout_published"
	// SessionResumePhasePostRunning: Running is published; only the work
	// after it (recovery receipts and any child resumes) remains.
	SessionResumePhasePostRunning SessionResumePhase = "post_running"
)

type SessionResumeOrigin string

const (
	SessionResumeOriginOrdinary      SessionResumeOrigin = "ordinary"
	SessionResumeOriginParent        SessionResumeOrigin = "parent"
	SessionResumeOriginAutoSuspended SessionResumeOrigin = "auto_suspended"
)

// ErrSessionResumeIntentConflict: another Resume operation already owns the
// session's intent row.
var ErrSessionResumeIntentConflict = errors.New("another Resume repair is already accepted for the session")

// ErrSessionResumeIntentStale: the session is gone, archived, being
// destroyed, or no longer bound to the environment the intent repairs.
var ErrSessionResumeIntentStale = errors.New("the session no longer has the retained environment the Resume repairs")

// SessionResumeIntent is one accepted retained-environment Resume repair.
type SessionResumeIntent struct {
	SessionID   string
	OperationID string
	Phase       SessionResumePhase
	// BindingEnvironmentID is the retained environment the repair owns; a
	// different binding retires the intent instead of repairing another.
	BindingEnvironmentID string
	Origin               SessionResumeOrigin
	// ReopenedKept is whether the accepting write also reopened the
	// session's kept stopped target (Stopped -> Error).
	ReopenedKept bool
	RequestJSON  json.RawMessage
	// CheckoutSwapBootID is the busy parent boot that checkout recovery must
	// still swap for a fresh one; nil when none is owed.
	CheckoutSwapBootID *string
}

// SessionResumeDurable is what the daemon decides about a Resume before the
// controller knows whether it repairs a retained environment: the operation
// that owns the row, who asked, and the request to replay. The controller
// adds the environment binding and whether it reopened a kept target, and
// reads any stored row of the same operation back to replay it.
type SessionResumeDurable struct {
	OperationID string
	Origin      SessionResumeOrigin
	RequestJSON json.RawMessage
}

func validSessionResumeIntentKinds(intent *SessionResumeIntent) error {
	switch intent.Phase {
	case SessionResumePhaseRepairing, SessionResumePhaseCheckoutPublished, SessionResumePhasePostRunning:
	default:
		return fmt.Errorf("unknown Resume intent phase %q", intent.Phase)
	}
	switch intent.Origin {
	case SessionResumeOriginOrdinary, SessionResumeOriginParent, SessionResumeOriginAutoSuspended:
	default:
		return fmt.Errorf("unknown Resume intent origin %q", intent.Origin)
	}
	if intent.SessionID == "" || intent.OperationID == "" || intent.BindingEnvironmentID == "" {
		return errors.New("a Resume intent names its session, operation and environment")
	}
	return nil
}

// AcceptSessionResumeIntent records intent before the Resume is acknowledged.
//
// grant runs inside the transaction, immediately before it commits, and only
// when this call would insert the row: false rolls back and returns a
// cancellation, so a cancel that wins the race leaves no row. A nil grant
// always grants. Accepting the same operation again succeeds without
// touching the stored phase, reopened flag or boot; another operation's row
// is ErrSessionResumeIntentConflict.
func AcceptSessionResumeIntent(intent SessionResumeIntent, grant func() bool) error {
	_, err := submitDatabaseWrite("accept session resume intent", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if _, err := acceptSessionResumeIntentWith(tx, &intent, grant); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// acceptSessionResumeIntentWith is AcceptSessionResumeIntent inside tx. The
// session must still own the environment the intent names. It reports
// whether it inserted the row.
func acceptSessionResumeIntentWith(tx *Transaction, intent *SessionResumeIntent, grant func() bool) (bool, error) {
	if err := validSessionResumeIntentKinds(intent); err != nil {
		return false, err
	}
	session, err := loadSessionWith(tx, intent.SessionID, configuredSessionsRoot())
	if err != nil {
		return false, err
	}
	if session == nil || session.Archived || session.State == core.SessionStateDestroying {
		return false, fmt.Errorf("session %s: %w", intent.SessionID, ErrSessionResumeIntentStale)
	}
	bound, err := environmentOptionalString(tx, "SELECT environment_id FROM environment_bindings WHERE session_id=?1", intent.SessionID)
	if err != nil {
		return false, err
	}
	if bound == nil || *bound != intent.BindingEnvironmentID {
		return false, fmt.Errorf("session %s: %w", intent.SessionID, ErrSessionResumeIntentStale)
	}
	var operationID, environmentID string
	err = tx.QueryRow("SELECT operation_id, binding_environment_id FROM session_resume_intents WHERE session_id=?1", intent.SessionID).
		Scan(&operationID, &environmentID)
	switch {
	case err == nil:
		if operationID != intent.OperationID || environmentID != intent.BindingEnvironmentID {
			return false, fmt.Errorf("session %s: %w", intent.SessionID, ErrSessionResumeIntentConflict)
		}
		return false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if grant != nil && !grant() {
		return false, core.OperationCancelled("Resume cancelled before it was accepted")
	}
	now := core.FormatChronoRFC3339(time.Now())
	_, err = tx.Exec(`INSERT INTO session_resume_intents(session_id, operation_id, phase, binding_environment_id, origin,
             reopened_kept, request_json, checkout_swap_boot_id, created_at, updated_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?9)`,
		intent.SessionID, intent.OperationID, string(intent.Phase), intent.BindingEnvironmentID, string(intent.Origin),
		intent.ReopenedKept, string(intent.RequestJSON), intent.CheckoutSwapBootID, now)
	return err == nil, err
}

const sessionResumeIntentColumns = `session_id, operation_id, phase, binding_environment_id, origin,
         reopened_kept, request_json, checkout_swap_boot_id`

type sessionResumeIntentScanner interface{ Scan(dest ...any) error }

func scanSessionResumeIntent(row sessionResumeIntentScanner) (SessionResumeIntent, error) {
	var intent SessionResumeIntent
	var phase, origin, request string
	if err := row.Scan(&intent.SessionID, &intent.OperationID, &phase, &intent.BindingEnvironmentID, &origin,
		&intent.ReopenedKept, &request, &intent.CheckoutSwapBootID); err != nil {
		return SessionResumeIntent{}, err
	}
	intent.Phase, intent.Origin = SessionResumePhase(phase), SessionResumeOrigin(origin)
	intent.RequestJSON = json.RawMessage(request)
	return intent, nil
}

// LoadSessionResumeIntents is every unfinished Resume repair, oldest first.
func LoadSessionResumeIntents() ([]SessionResumeIntent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query("SELECT " + sessionResumeIntentColumns + " FROM session_resume_intents ORDER BY created_at, session_id")
	if err != nil {
		return nil, err
	}
	intents := []SessionResumeIntent{}
	for rows.Next() {
		intent, err := scanSessionResumeIntent(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		intents = append(intents, intent)
	}
	return intents, errors.Join(rows.Err(), rows.Close())
}

// LoadSessionResumeIntent is the session's unfinished Resume repair, or nil.
func LoadSessionResumeIntent(sessionID string) (*SessionResumeIntent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	intent, err := scanSessionResumeIntent(connection.QueryRow(
		"SELECT "+sessionResumeIntentColumns+" FROM session_resume_intents WHERE session_id=?1", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &intent, nil
}

// PublishSessionResumeCheckout records successful publication and its pre-restore boot once.
func PublishSessionResumeCheckout(sessionID, operationID string, bootID *string) error {
	_, err := submitDatabaseWrite("publish session resume checkout", func(connection *Connection) (unitResult, error) {
		return unitResult{}, publishSessionResumeCheckoutWith(connection, sessionID, operationID, bootID)
	})
	return err
}

// PublishSessionResumeRebind publishes the new attached directory, placement
// and transcript handoff together. The old boot has already stopped.
func PublishSessionResumeRebind(session *core.SessionRecord, operationID, originalDirectory string) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("publish session resume rebind", func(connection *Connection) (unitResult, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return unitResult{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		// The accepted repair only owns the checkout. Leave concurrent edits
		// to the session's title and other independently owned fields alone.
		project, err := optionalJSONColumn(sessionCopy.Project)
		if err != nil {
			return unitResult{}, err
		}
		changed, err := sessionRestartRowsAffected(tx.Exec(`UPDATE sessions
             SET project_directory=?2, project_json=coalesce(?3, project_json), native_session_id=NULL
             WHERE session_id=?1 AND project_directory=?4 AND EXISTS (
                 SELECT 1 FROM session_resume_intents i JOIN environment_bindings b USING(session_id)
                 WHERE i.session_id=?1 AND i.binding_environment_id=b.environment_id)`,
			sessionCopy.ID, optionalPathBlob(sessionCopy.ProjectDirectory), project, pathToBlob(originalDirectory)))
		if err != nil {
			return unitResult{}, err
		}
		if changed != 1 {
			return unitResult{}, fmt.Errorf("session %s: %w", sessionCopy.ID, ErrSessionResumeIntentStale)
		}
		if err := captureSessionEnvironment(tx, &sessionCopy, nil); err != nil {
			return unitResult{}, err
		}
		if err := publishSessionResumeCheckoutWith(tx, sessionCopy.ID, operationID, nil); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

func publishSessionResumeCheckoutWith(q Queryer, sessionID, operationID string, bootID *string) error {
	changed, err := sessionRestartRowsAffected(q.Exec(`UPDATE session_resume_intents
         SET phase='checkout_published', checkout_swap_boot_id=?3, updated_at=?4
         WHERE session_id=?1 AND operation_id=?2 AND phase='repairing'`,
		sessionID, operationID, bootID, core.FormatChronoRFC3339(time.Now())))
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("session %s: %w", sessionID, ErrSessionResumeIntentStale)
	}
	return nil
}

// AdvanceSessionResumeIntentPostRunning moves the operation's row to
// post_running inside tx. A row another operation owns, or none, is left as
// it is: the publication that calls this must not fail on a retired intent.
func AdvanceSessionResumeIntentPostRunning(tx *Transaction, sessionID, operationID string) error {
	_, err := tx.Exec(`UPDATE session_resume_intents SET phase='post_running', checkout_swap_boot_id=NULL, updated_at=?3
         WHERE session_id=?1 AND operation_id=?2`,
		sessionID, operationID, core.FormatChronoRFC3339(time.Now()))
	return err
}

// DeleteSessionResumeIntent retires the operation's row. A row another
// operation owns stays, so a stale pass never retires a newer Resume.
func DeleteSessionResumeIntent(sessionID, operationID string) error {
	_, err := submitDatabaseWrite("delete session resume intent", func(connection *Connection) (unitResult, error) {
		return unitResult{}, deleteSessionResumeIntentWith(connection, sessionID, &operationID)
	})
	return err
}

// deleteSessionResumeIntentWith deletes the operation's row, or with a nil
// operationID the session's row whichever operation owns it: the superseding
// transitions (Destroy, a full restore) own the session from then on.
func deleteSessionResumeIntentWith(tx Queryer, sessionID string, operationID *string) error {
	_, err := tx.Exec("DELETE FROM session_resume_intents WHERE session_id=?1 AND (?2 IS NULL OR operation_id=?2)", sessionID, operationID)
	return err
}
