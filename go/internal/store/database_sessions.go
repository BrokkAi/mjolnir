// Port of mj-store/src/database/sessions.rs.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// unitResult is the result of a write that returns nothing (Rust's `()`).
type unitResult = struct{}

// targetLocatorsEqual is Option<Box<TargetLocator>> equality.
func targetLocatorsEqual(a, b core.TargetLocator) bool {
	return reflect.DeepEqual(a, b)
}

// changedRows is rusqlite's execute result: the number of changed rows.
func changedRows(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// SaveImportedSession persists one operational session without rewriting
// unrelated controller state. Dashboard lifecycle jobs use this path so
// independent jobs can commit concurrently without restoring stale copies of
// other sessions.
func SaveImportedSession(session *core.SessionRecord, materialized *core.MaterializedSession) error {
	sessionCopy := *session
	materializedCopy := *materialized
	_, err := submitDatabaseWrite("save_imported_session", func(connection *Connection) (unitResult, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return unitResult{}, err
		}
		if err := materializedCopy.Validate(); err != nil {
			return unitResult{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		exists, err := sessionExists(tx, sessionCopy.ID)
		if err != nil {
			return unitResult{}, err
		}
		if exists {
			return unitResult{}, errors.New("imported session already exists")
		}
		if err := insertSession(tx, &sessionCopy, configuredSessionsRoot()); err != nil {
			return unitResult{}, err
		}
		if err := writeMaterializedSession(tx, &materializedCopy, false, false); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

func SaveSession(session *core.SessionRecord) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save_session", func(*Connection) (unitResult, error) {
		return unitResult{}, SaveSessionTo(DatabasePath(), &sessionCopy)
	})
	return err
}

// HostContainerSizeChoice is a host and the container size most recently
// launched on it: Rust's `(String, HostContainerSize)` in the optional
// container size a session save remembers.
type HostContainerSizeChoice struct {
	Host string
	Size core.HostContainerSize
}

// SaveNewSession saves a new session record. A non-nil preferenceKey (a
// provider key, or a profile ID for a legacy caller) is the key the launch's
// delegation and Oracle choices are remembered under.
func SaveNewSession(session *core.SessionRecord, containerSize *HostContainerSizeChoice, preferenceKey *string, rememberContainerSize bool) error {
	var key *string
	if preferenceKey != nil {
		copied := *preferenceKey
		key = &copied
	}
	_, err := SaveNewSessionWithPreferences(session, containerSize, NewSessionPreferences{
		RememberLaunchChoices: preferenceKey != nil,
		RememberContainerSize: rememberContainerSize,
		SubagentPolicy:        SubagentPreferenceWriteReplace,
		PreferenceKey:         key,
	})
	return err
}

// SubagentPreferenceWrite is how a launch may update the provider's
// delegation default.
type SubagentPreferenceWrite int

const (
	// SubagentPreferenceWriteSkip leaves the saved default alone.
	SubagentPreferenceWriteSkip SubagentPreferenceWrite = iota
	// SubagentPreferenceWriteIfAbsent writes the default only when none is
	// saved.
	SubagentPreferenceWriteIfAbsent
	// SubagentPreferenceWriteReplace overwrites the saved default.
	SubagentPreferenceWriteReplace
)

// RegisterProject records the launch project and sets the session's canonical
// BundleID inside the session transaction. It must use the supplied transaction.
type RegisterProject func(*Transaction, *core.SessionRecord) error

type NewSessionPreferences struct {
	CreateCommand         *CreateCommand
	Startup               []StartupDelivery
	RegisterProject       RegisterProject
	RememberLaunchChoices bool
	RememberContainerSize bool
	SubagentPolicy        SubagentPreferenceWrite
	PreferenceKey         *string
}

// SavedLaunchPreferences is which of the launch's preferences the writer
// stored: an implicit choice was read before validation, so the writer tests
// at commit time whether an explicit choice already owns the key.
type SavedLaunchPreferences struct {
	SubagentPolicy bool
}

func SaveNewSessionWithPreferences(session *core.SessionRecord, containerSize *HostContainerSizeChoice, preferences NewSessionPreferences) (SavedLaunchPreferences, error) {
	sessionCopy := *session
	saved, err := submitDatabaseWrite("save_new_session", func(*Connection) (SavedLaunchPreferences, error) {
		return saveNewSessionWithPreferencesTo(DatabasePath(), &sessionCopy, containerSize, preferences)
	})
	if err == nil && preferences.RegisterProject != nil {
		session.BundleID = sessionCopy.BundleID
	}
	return saved, err
}

// saveNewSessionTo is test-only in Rust.
func saveNewSessionTo(path string, session *core.SessionRecord, containerSize *HostContainerSizeChoice, rememberLaunchChoices bool, rememberContainerSize bool) error {
	var preferenceKey *string
	if rememberLaunchChoices {
		key := session.LastProfile
		preferenceKey = &key
	}
	_, err := saveNewSessionWithPreferencesTo(path, session, containerSize, NewSessionPreferences{
		RememberLaunchChoices: rememberLaunchChoices,
		RememberContainerSize: rememberContainerSize,
		SubagentPolicy:        SubagentPreferenceWriteReplace,
		PreferenceKey:         preferenceKey,
	})
	return err
}

func saveNewSessionWithPreferencesTo(path string, session *core.SessionRecord, containerSize *HostContainerSizeChoice, preferences NewSessionPreferences) (SavedLaunchPreferences, error) {
	var saved SavedLaunchPreferences
	connection, err := open(path)
	if err != nil {
		return saved, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return saved, err
	}
	defer tx.Rollback()
	// The primary key decides ownership before any registration side effects.
	if cmd := preferences.CreateCommand; cmd != nil {
		claimed, err := claimCreateCommand(tx, *cmd, session.ID)
		if err != nil {
			return saved, err
		}
		if !claimed {
			return saved, core.RefusalPreconditionf("This launch ID is already reserved.").Wrap(ErrCreateCommandTaken)
		}
	}
	if preferences.RegisterProject != nil {
		if err := preferences.RegisterProject(tx, session); err != nil {
			return saved, err
		}
	}
	if err := validateSessionRecord(session); err != nil {
		return saved, err
	}
	if session.LastProfile == "" {
		return saved, errors.New("a session profile id cannot use the reserved legacy preference key")
	}
	if err := insertSession(tx, session, sessionsRootFor(path)); err != nil {
		return saved, err
	}
	if _, err := insertCreateIntent(tx, session, preferences.RememberLaunchChoices, ""); err != nil {
		return saved, err
	}
	// Publish initial work with the session so no later prompt can precede it.
	if _, err := enqueueStartupDeliveriesWith(tx, preferences.Startup); err != nil {
		return saved, err
	}
	// Seed a dismissed ordinal-0 baseline in the top-level registration
	// transaction so a fast coalesced first turn advances past 0, while
	// pre-upgrade, imported, adopted, and child sessions stay unseeded.
	if _, err := tx.Exec(`INSERT INTO session_work_complete(
             session_id, state, episode_id, completed_ordinal, completed_at_ms, idle_since_ms, armed_at_ms, updated_at_ms
         ) VALUES (?1, 'dismissed', '', 0, 0, 0, 0, ?2)
         ON CONFLICT(session_id) DO NOTHING`,
		session.ID, core.EpochMillis()); err != nil {
		return saved, err
	}
	if containerSize != nil && preferences.RememberContainerSize {
		if err := writeHostContainerSize(tx, containerSize.Host, containerSize.Size); err != nil {
			return saved, err
		}
	}
	var policy core.SubagentPolicy
	if session.Subagents != nil {
		policy = *session.Subagents
	}
	if key := preferences.PreferenceKey; key != nil {
		if preferences.SubagentPolicy != SubagentPreferenceWriteSkip && policy.UpdatesRememberedChoice(session.HarnessKind) {
			encoded, err := databaseMarshalJSON(policy)
			if err != nil {
				return saved, err
			}
			// An implicit choice was read before validation. The writer tests
			// whether any explicit choice already owns this key at commit
			// time.
			result, err := tx.Exec(`INSERT INTO subagent_preference(profile_id, policy) VALUES(?1, ?2)
                 ON CONFLICT(profile_id) DO UPDATE SET policy = excluded.policy WHERE ?3`,
				*key, string(encoded), preferences.SubagentPolicy == SubagentPreferenceWriteReplace)
			if err != nil {
				return saved, err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return saved, err
			}
			saved.SubagentPolicy = changed != 0
		}

	}
	if err := tx.Commit(); err != nil {
		return SavedLaunchPreferences{}, err
	}
	return saved, nil
}

// SetPublicationAssessmentIfCurrent fences a background assessment against
// resume, source repair, checkpoint replacement, mirror publication and sealing.
func SetPublicationAssessmentIfCurrent(sessionID string, assessment *core.PublicationAssessment) (bool, error) {
	encoded, err := databaseMarshalJSON(assessment)
	if err != nil {
		return false, err
	}
	return submitDatabaseWrite("set_publication_assessment_if_current", func(connection *Connection) (bool, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		current, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil || current == nil {
			return false, err
		}
		if current.State != core.SessionStateStopped || !assessment.IsCurrentFor(current) {
			return false, nil
		}
		if _, err := tx.Exec("UPDATE sessions SET publication_json=?2 WHERE session_id=?1", sessionID, string(encoded)); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	})
}

// OracleAlreadyLive: a primary may have one live oracle; registration
// refused another.
type OracleAlreadyLive struct{}

func (OracleAlreadyLive) Error() string { return "this session already has a live oracle" }

// LiveSubagent is one child that holds processes on its parent's target, as a
// cap refusal names it.
type LiveSubagent struct {
	ChildSessionID string
	Title          string
	State          string
}

// SlotsFullRefusal: the registration write found the parent's live-worker cap
// full. Live is what that write counted.
type SlotsFullRefusal struct {
	Live    []LiveSubagent
	Maximum int
}

func (r SlotsFullRefusal) Error() string {
	return fmt.Sprintf("this session already has %d live sub-agents and the maximum is %d", len(r.Live), r.Maximum)
}

// LiveSubagentState is the word a cap refusal uses for a live child's state.
// An idle child is told apart from a working one, because only an idle child
// can be closed without losing work.
func LiveSubagentState(session *core.SessionRecord) string {
	switch session.State {
	case core.SessionStateProvisioning:
		return "starting"
	case core.SessionStateCheckpointing:
		return "checkpointing"
	case core.SessionStateClosing, core.SessionStateDestroying, core.SessionStateStartupCleanup:
		return "stopping"
	case core.SessionStateDisconnected:
		return "disconnected"
	default:
		summary, err := LoadMaterializedSessionSummary(session.ID)
		if err == nil && summary != nil {
			if _, idle := summary.Execution.(core.MaterializedExecutionStateIdle); idle {
				return "idle"
			}
		}
		return "running"
	}
}

// SaveSubagentSession persists a borrowed-target child and its parent
// relationship atomically.
func SaveSubagentSession(session *core.SessionRecord, subagent *core.SubagentRecord) error {
	return RegisterSubagentWithStartup(session, subagent, nil, nil, nil, false)
}

// RegisterSubagentWithStartup publishes the child and its complete initial
// input in the same transaction. Recovery must never find a newly registered
// worker without its first brief.
func RegisterSubagentWithStartup(session *core.SessionRecord, subagent *core.SubagentRecord, startup []StartupDelivery, reportDir *string, category *string, ownEnvironment bool) error {
	_, _, err := RegisterSubagentWithStartupAdmitted(session, subagent, startup, reportDir, category, ownEnvironment,
		nil, "")
	return err
}

// RegisterSubagentWithStartupAdmitted registers the child under
// core.AdmitRegistration, decided in the same serialized write that consumes
// the slot, from the latest committed state and this transaction's rows.
// liveWorkerCap is the most live workers the parent's workspace may have; nil
// means no cap. A replay returns the original relation with created=false.
func RegisterSubagentWithStartupAdmitted(session *core.SessionRecord, subagent *core.SubagentRecord, startup []StartupDelivery, reportDir *string, category *string, ownEnvironment bool, liveWorkerCap *int, replacesOracle string) (core.SubagentRecord, bool, error) {
	return RegisterSubagentWithProject(session, subagent, startup, reportDir, category, ownEnvironment, liveWorkerCap, replacesOracle, nil)
}

func RegisterSubagentWithProject(session *core.SessionRecord, subagent *core.SubagentRecord, startup []StartupDelivery, reportDir *string, category *string, ownEnvironment bool, liveWorkerCap *int, replacesOracle string, registerProject RegisterProject) (core.SubagentRecord, bool, error) {
	var existing *core.SubagentRecord
	sessionCopy := *session
	subagentCopy := *subagent
	_, err := submitDatabaseWrite("save_subagent_session", func(*Connection) (unitResult, error) {
		connection, err := open(DatabasePath())
		if err != nil {
			return unitResult{}, err
		}
		defer connection.Close()
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		key := subagentCopy.Kind.RequestKey(subagentCopy.RequestKey)
		existing, err = lookupSubagentRequest(tx, subagentCopy.ParentSessionID, key)
		if err != nil || existing != nil {
			return unitResult{}, err
		}
		committed, err := WriterCommittedState()
		if err != nil {
			return unitResult{}, err
		}
		if committed == nil {
			return unitResult{}, errors.New("sub-agent admission requires the database writer")
		}
		var parentState string
		if err := tx.QueryRow("SELECT state FROM sessions WHERE session_id=?1", subagentCopy.ParentSessionID).Scan(&parentState); err != nil {
			return unitResult{}, err
		}
		capacity := math.MaxInt
		if liveWorkerCap != nil {
			capacity = *liveWorkerCap
		}
		keys, err := queryTextColumn(tx, "SELECT dispatch_key FROM oracle_pool_members WHERE owner_session_id=?1", subagentCopy.ParentSessionID)
		if err != nil {
			return unitResult{}, err
		}
		poolKeys := make(map[string]struct{}, len(keys))
		for _, key := range keys {
			poolKeys[key] = struct{}{}
		}
		_, isPool := poolKeys[subagentCopy.RequestKey]
		durable := core.WorkspaceDurableOf(&committed.State, subagentCopy.ParentSessionID, capacity, poolKeys)
		durable.ParentState = storedSessionState(parentState)
		if !ownEnvironment {
			upgrading, err := containerReplacementCommittedWith(tx, subagentCopy.ParentSessionID)
			if err != nil {
				return unitResult{}, err
			}
			durable.EnvironmentUpgrading = upgrading
		}
		if subagentCopy.Kind == core.SubagentKindOracle {
			live, err := liveOracleIDs(tx, subagentCopy.ParentSessionID)
			if err != nil {
				return unitResult{}, err
			}
			durable.LiveOracles = live
		} else {
			durable.LiveOracles = nil
		}
		// The daemon holds the registration gate's read side, so no repair is
		// running; it refused earlier if one was.
		if refusal := core.AdmitRegistration(&durable, core.RegistrationGateOpen, core.Registrant{
			Kind:           subagentCopy.Kind,
			OraclePool:     isPool,
			ReplacesOracle: replacesOracle,
			Borrows:        !ownEnvironment,
		}); refusal != nil {
			switch refusal := refusal.(type) {
			case core.BorrowRefusalOracleAlreadyLive:
				return unitResult{}, OracleAlreadyLive{}
			case core.BorrowRefusalSlotsFull:
				// Name the children this write counted, from the state it
				// counted them in.
				live := []LiveSubagent{}
				for _, id := range refusal.Live {
					if member := committed.State.Sessions.GetShared(id); member != nil {
						live = append(live, LiveSubagent{ChildSessionID: member.ID, Title: member.MessageName(), State: LiveSubagentState(member)})
					}
				}
				return unitResult{}, SlotsFullRefusal{Live: live, Maximum: refusal.Maximum}
			default:
				return unitResult{}, refusal
			}
		}
		var parent *string
		if !ownEnvironment {
			parentID := subagentCopy.ParentSessionID
			parent = &parentID
		}
		if registerProject != nil {
			if err := registerProject(tx, &sessionCopy); err != nil {
				return unitResult{}, err
			}
		}
		if err := insertSessionWithParent(tx, &sessionCopy, parent, configuredSessionsRoot()); err != nil {
			return unitResult{}, err
		}
		var fallbackEc2Op string
		if parent != nil && core.Ec2RuntimeOperation(sessionCopy.TargetRuntime) == "" {
			var raw *string
			if err := tx.QueryRow("SELECT target_runtime_json FROM sessions WHERE session_id=?1", *parent).Scan(&raw); err != nil {
				return unitResult{}, err
			}
			if raw != nil {
				var runtime core.TargetRuntimeSettings
				if err := json.Unmarshal([]byte(*raw), &runtime); err != nil {
					return unitResult{}, err
				}
				fallbackEc2Op = core.Ec2RuntimeOperation(&runtime)
			}
		}
		if _, err := insertCreateIntent(tx, &sessionCopy, false, fallbackEc2Op); err != nil {
			return unitResult{}, err
		}
		if err := recordChildAccounting(tx, &subagentCopy, category); err != nil {
			return unitResult{}, err
		}
		record, err := databaseMarshalJSON(&subagentCopy)
		if err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec(`INSERT INTO subagent_sessions(
                 child_session_id, parent_session_id, request_key, record_json
             ) VALUES (?1, ?2, ?3, ?4)`,
			subagentCopy.ChildSessionID, subagentCopy.ParentSessionID,
			key, string(record)); err != nil {
			return unitResult{}, err
		}
		if _, err := enqueueStartupDeliveriesWith(tx, startup); err != nil {
			return unitResult{}, err
		}
		// The report directory commits with the registration, so no later
		// step can leave a registered child without it.
		if reportDir != nil {
			if err := recordSubagentReportDirWith(tx, subagentCopy.ChildSessionID, *reportDir); err != nil {
				return unitResult{}, err
			}
		}
		return unitResult{}, tx.Commit()
	})
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	if existing != nil {
		return *existing, false, nil
	}
	if registerProject != nil {
		session.BundleID = sessionCopy.BundleID
	}
	return subagentCopy, true, nil
}

// liveOracleIDs are parentSessionID's live single-mode oracles, read inside
// the registration's transaction.
func liveOracleIDs(tx Queryer, parentSessionID string) ([]string, error) {
	rows, err := tx.Query(`SELECT s.child_session_id, child.state FROM subagent_sessions s
 JOIN sessions child ON child.session_id = s.child_session_id
 WHERE s.parent_session_id = ?1 AND `+balanceOraclePredicate, parentSessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, stored string
		if err := rows.Scan(&id, &stored); err != nil {
			return nil, err
		}
		if state, ok := core.SessionStateFromStored(stored); ok && state.CanReceiveChildWork() {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// MarkSubagentTurnNoticed records the child turn whose completion notice the
// parent already has.
func MarkSubagentTurnNoticed(childSessionID string, turn uint64) error {
	_, err := submitDatabaseWrite("mark_subagent_turn_noticed", func(*Connection) (unitResult, error) {
		relation, err := LoadSubagent(childSessionID)
		if err != nil {
			return unitResult{}, err
		}
		if relation == nil {
			return unitResult{}, fmt.Errorf("unknown sub-agent session %s", childSessionID)
		}
		relation.NoticedTurn = &turn
		encoded, err := databaseMarshalJSON(relation)
		if err != nil {
			return unitResult{}, err
		}
		connection, err := open(DatabasePath())
		if err != nil {
			return unitResult{}, err
		}
		defer connection.Close()
		_, err = connection.Exec("UPDATE subagent_sessions SET record_json = ?2 WHERE child_session_id = ?1",
			childSessionID, string(encoded))
		return unitResult{}, err
	})
	return err
}

// decodeSubagentRecord decodes a stored sub-agent record.
func decodeSubagentRecord(text string) (core.SubagentRecord, error) {
	var record core.SubagentRecord
	if err := json.Unmarshal([]byte(text), &record); err != nil {
		return core.SubagentRecord{}, fmt.Errorf("decode sub-agent record: %w", err)
	}
	return record, nil
}

func LoadSubagent(childSessionID string) (*core.SubagentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadSubagentWith(connection, childSessionID)
}

func loadSubagentWith(connection Queryer, childSessionID string) (*core.SubagentRecord, error) {
	record, _, err := loadSubagentWithSuppression(connection, childSessionID)
	return record, err
}
func loadSubagentWithSuppression(connection Queryer, childSessionID string) (*core.SubagentRecord, bool, error) {
	var suppressed bool
	var stored string
	err := connection.QueryRow("SELECT record_json,parked_host_loss_suppressed FROM subagent_sessions WHERE child_session_id = ?1", childSessionID).Scan(&stored, &suppressed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	record, err := decodeSubagentRecord(stored)
	if err != nil {
		return nil, false, err
	}
	return &record, suppressed, nil
}

func SetSubagentResumeWithParent(childSessionID string, resumeWithParent bool) error {
	_, err := submitDatabaseWrite("set_subagent_resume_with_parent", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := setSubagentResumeWithParentWith(tx, childSessionID, resumeWithParent); err != nil {
			return unitResult{}, err
		}
		if !resumeWithParent {
			if err := settleRecipientKeep(tx, childSessionID); err != nil {
				return unitResult{}, err
			}
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// settleRecipientKeep settles a closed-for-good recipient's attempted
// mailbox rows and keeps the rows that never had an attempt.
func settleRecipientKeep(conn Queryer, sessionID string) error {
	_, err := settleRecipientMailboxWith(conn, sessionID, "recipient closed before delivery was confirmed", core.UnattemptedDispositionKeep)
	return err
}

func setSubagentResumeWithParentWith(connection Queryer, childSessionID string, resumeWithParent bool) error {
	changed, err := changedRows(connection.Exec(`UPDATE subagent_sessions
         SET record_json = CASE WHEN ?2
             THEN json_set(record_json, '$.resume_with_parent', json('true'))
             ELSE json_remove(record_json, '$.resume_with_parent')
         END WHERE child_session_id = ?1`,
		childSessionID, resumeWithParent))
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("unknown sub-agent session %s", childSessionID)
	}
	return nil
}

// SubagentHasHandedBack is whether a sub-agent child has handed back its
// report for its parent's newest task, from what the store holds; see
// core.HasHandedBack. A session that is not a child, or that has never
// finished a turn, has not.
func SubagentHasHandedBack(childSessionID string, liveness *core.Liveness) (bool, error) {
	relation, err := LoadSubagent(childSessionID)
	if err != nil || relation == nil {
		return false, err
	}
	// A child is parked only once its turn ended and its parent was told, so
	// whatever the parent was going to get from it, it has.
	state, ok, err := LoadSessionState(childSessionID)
	if err != nil {
		return false, err
	}
	if ok && state == core.SessionStateParked {
		return true, nil
	}
	turn, err := LoadMaterializedTurnOutcome(childSessionID)
	if err != nil || turn == nil {
		return false, err
	}
	report, err := LoadSubagentReport(childSessionID)
	if err != nil {
		return false, err
	}
	_, idle := turn.Execution.(core.MaterializedExecutionStateIdle)
	working := turn.ActiveTurn != nil || !idle
	return core.HasHandedBack(relation.HandbackTool, &report, working, turn.LastTurnOutcome, liveness, core.EpochMillis()), nil
}

func ListSubagents(parentSessionID string) ([]core.SubagentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	stored, err := queryTextColumn(connection, `SELECT record_json FROM subagent_sessions
         WHERE parent_session_id = ?1 ORDER BY rowid`, parentSessionID)
	if err != nil {
		return nil, err
	}
	return decodeSubagentRecords(stored)
}

func decodeSubagentRecords(stored []string) ([]core.SubagentRecord, error) {
	records := make([]core.SubagentRecord, 0, len(stored))
	for _, text := range stored {
		record, err := decodeSubagentRecord(text)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

// SubagentListingDetails is a child's durable role and latest turn selection
// for the parent's listing. SelectionProfile is the profile that ran the
// selected turn, or nil for a selection recorded before profiles were
// stored with turns.
type SubagentListingDetails struct {
	Relation         core.SubagentRecord
	Category         *string
	Selection        core.UsageSelection
	SelectionProfile *string
}

// ListSubagentDetailsAmong returns the parent's listing details for the given
// children, in registration order. Callers filter relations before loading
// selections so omitted children pay for neither the category nor the
// selection subqueries.
func ListSubagentDetailsAmong(parent string, childSessionIDs []string) ([]SubagentListingDetails, error) {
	if len(childSessionIDs) == 0 {
		return []SubagentListingDetails{}, nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	ids, err := databaseMarshalJSON(nonNilSlice(childSessionIDs))
	if err != nil {
		return nil, err
	}
	rows, err := connection.Query(`SELECT c.record_json, `+storedSubagentCategorySQL+`, t.model, t.effort, t.profile
         FROM subagent_sessions c
         LEFT JOIN session_turn_selections t ON t.rowid = (
             SELECT rowid FROM session_turn_selections
             WHERE session_id = c.child_session_id ORDER BY rowid DESC LIMIT 1
         )
         WHERE c.parent_session_id = ?1
           AND c.child_session_id IN (SELECT value FROM json_each(?2))
         ORDER BY c.rowid`, parent, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	details := []SubagentListingDetails{}
	for rows.Next() {
		var record string
		var detail SubagentListingDetails
		if err := rows.Scan(&record, &detail.Category, &detail.Selection.Model, &detail.Selection.Effort, &detail.SelectionProfile); err != nil {
			return nil, err
		}
		if detail.Relation, err = decodeSubagentRecord(record); err != nil {
			return nil, err
		}
		details = append(details, detail)
	}
	return details, rows.Err()
}

// ListSubagentIDs is a parent's child session ids in registration order,
// read from the index without decoding any record.
func ListSubagentIDs(parentSessionID string) ([]string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	ids, err := queryTextColumn(connection, `SELECT child_session_id FROM subagent_sessions
         WHERE parent_session_id = ?1 ORDER BY rowid`, parentSessionID)
	return nonNilSlice(ids), err
}

// ListSubagentsAmong is the parent's records for the given children, in
// registration order. A parent can hold thousands of children; a caller that
// needs a few decodes only those.
func ListSubagentsAmong(parentSessionID string, childSessionIDs []string) ([]core.SubagentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	ids, err := databaseMarshalJSON(nonNilSlice(childSessionIDs))
	if err != nil {
		return nil, err
	}
	stored, err := queryTextColumn(connection, `SELECT record_json FROM subagent_sessions
         WHERE parent_session_id = ?1
           AND child_session_id IN (SELECT value FROM json_each(?2))
         ORDER BY rowid`, parentSessionID, string(ids))
	if err != nil {
		return nil, err
	}
	return decodeSubagentRecords(stored)
}

// BoundSubagents is every subagent bound to the member's environment, in
// child id order, including the member itself when it borrows the
// environment. OwnerID is that environment's owner. A child or parent
// whose harness this build no longer supports is flagged Retired or
// ParentRetired. A missing or rebound parent cannot hide a bound child.
func BoundSubagents(member string) ([]core.BoundSubagent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return valuesQueryMap(connection, `SELECT c.child_session_id, c.parent_session_id, s.state, s.harness_kind,
                json_extract(c.record_json, '$.kind'), s.title, s.acp_session_title, s.session_title_override,
                e.owner_session_id, ps.harness_kind
         FROM environment_bindings b
         JOIN environments e ON e.environment_id = b.environment_id
         JOIN environment_bindings p ON p.environment_id = b.environment_id
         JOIN subagent_sessions c ON c.child_session_id = p.session_id
         JOIN sessions s ON s.session_id = p.session_id
         LEFT JOIN sessions ps ON ps.session_id = c.parent_session_id
         WHERE b.session_id = ?1
         ORDER BY c.child_session_id`, []any{member}, func(rows *sql.Rows) (core.BoundSubagent, error) {
		var bound core.BoundSubagent
		var state, harnessKind, title string
		var kind, acpTitle, titleOverride, parentHarness *string
		if err := rows.Scan(&bound.ID, &bound.ParentID, &state, &harnessKind, &kind, &title, &acpTitle, &titleOverride, &bound.OwnerID, &parentHarness); err != nil {
			return core.BoundSubagent{}, err
		}
		bound.State = storedSessionState(state)
		if _, err := core.ParseHarnessKind(harnessKind); err != nil {
			bound.Retired = true
		}
		if parentHarness != nil {
			if _, err := core.ParseHarnessKind(*parentHarness); err != nil {
				bound.ParentRetired = true
			}
		}
		if kind != nil {
			bound.Kind = core.SubagentKind(*kind)
		}
		record := core.SessionRecord{ID: bound.ID, Title: title, ACPSessionTitle: acpTitle, SessionTitleOverride: titleOverride}
		bound.Title = record.MessageName()
		return bound, nil
	})
}

// RecordStoppedSubagents records, on the parent's session, the sub-agents its
// suspend is about to stop. A child already listed keeps its place and takes
// the newer details, so a suspend that runs again after a restart lists each
// child once.
func RecordStoppedSubagents(parentSessionID string, stopped []core.StoppedSubagent) error {
	stoppedCopy := append([]core.StoppedSubagent(nil), stopped...)
	_, err := submitDatabaseWrite("record_stopped_subagents", func(*Connection) (unitResult, error) {
		return unitResult{}, recordStoppedSubagentsTo(DatabasePath(), parentSessionID, stoppedCopy)
	})
	return err
}

func recordStoppedSubagentsTo(path string, parentSessionID string, stopped []core.StoppedSubagent) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i := range stopped {
		child := &stopped[i]
		encoded, err := databaseMarshalJSON(child)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO stopped_subagents(parent_session_id, child_session_id, record_json)
             VALUES (?1, ?2, ?3)
             ON CONFLICT(parent_session_id, child_session_id) DO UPDATE SET
                 record_json = excluded.record_json`,
			parentSessionID, child.ChildSessionID, string(encoded)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadStoppedSubagents is the sub-agents a suspend of this session stopped
// and its model has not been told about yet, in the order they were
// recorded.
func LoadStoppedSubagents(parentSessionID string) ([]core.StoppedSubagent, error) {
	return loadStoppedSubagentsFrom(DatabasePath(), parentSessionID)
}

func loadStoppedSubagentsFrom(path string, parentSessionID string) ([]core.StoppedSubagent, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	stored, err := queryTextColumn(connection, `SELECT record_json FROM stopped_subagents
         WHERE parent_session_id = ?1 ORDER BY rowid`, parentSessionID)
	if err != nil {
		return nil, err
	}
	stopped := make([]core.StoppedSubagent, 0, len(stored))
	for _, text := range stored {
		var child core.StoppedSubagent
		if err := json.Unmarshal([]byte(text), &child); err != nil {
			return nil, fmt.Errorf("decode stopped sub-agent record: %w", err)
		}
		stopped = append(stopped, child)
	}
	return stopped, nil
}

// ClearStoppedSubagents forgets the stopped sub-agents whose note the
// parent's relay has taken. Only the named children go, so a child listed
// after the note was built waits for the next one.
func ClearStoppedSubagents(parentSessionID string, childSessionIDs []string) error {
	ids := append([]string(nil), childSessionIDs...)
	_, err := submitDatabaseWrite("clear_stopped_subagents", func(*Connection) (unitResult, error) {
		return unitResult{}, clearStoppedSubagentsFrom(DatabasePath(), parentSessionID, ids)
	})
	return err
}

func clearStoppedSubagentsFrom(path string, parentSessionID string, childSessionIDs []string) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, childSessionID := range childSessionIDs {
		if _, err := tx.Exec(`DELETE FROM stopped_subagents
             WHERE parent_session_id = ?1 AND child_session_id = ?2`,
			parentSessionID, childSessionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadSessionState is one session's stored lifecycle state; false when the
// store holds no such session.
func LoadSessionState(sessionID string) (core.SessionState, bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return "", false, err
	}
	defer connection.Close()
	var stored string
	err = connection.QueryRow("SELECT state FROM sessions WHERE session_id = ?1", sessionID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return storedSessionState(stored), true, nil
}

// LoadSubagentReport is everything recorded about one child's report. A
// child with nothing recorded yet reads as the empty report.
// LoadSubagentWithReport reads a child's sub-agent record and recorded report
// from a single SQLite read transaction so a concurrent session deletion cannot
// pair a pre-delete sub-agent row with a post-delete empty report.
func LoadSubagentWithReport(childSessionID string) (*core.SubagentRecord, core.SubagentReport, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, core.SubagentReport{}, err
	}
	defer connection.Close()
	transaction, err := connection.BeginWith(TransactionDeferred)
	if err != nil {
		return nil, core.SubagentReport{}, err
	}
	defer transaction.Rollback()
	record, err := loadSubagentWith(transaction, childSessionID)
	if err != nil || record == nil {
		return nil, core.SubagentReport{}, err
	}
	report, err := loadSubagentReportWith(transaction, childSessionID)
	if err != nil {
		return nil, core.SubagentReport{}, err
	}
	if report == nil {
		return record, core.SubagentReport{}, nil
	}
	return record, *report, nil
}

func LoadSubagentReport(childSessionID string) (core.SubagentReport, error) {
	return loadSubagentReportFrom(DatabasePath(), childSessionID)
}

func loadSubagentReportFrom(path string, childSessionID string) (core.SubagentReport, error) {
	connection, err := openReader(path)
	if err != nil {
		return core.SubagentReport{}, err
	}
	defer connection.Close()
	report, err := loadSubagentReportWith(connection, childSessionID)
	if err != nil || report == nil {
		return core.SubagentReport{}, err
	}
	return *report, nil
}

// loadSubagentReportWith is a child's recorded report, or nil when nothing
// is recorded for it.
func loadSubagentReportWith(connection Queryer, childSessionID string) (*core.SubagentReport, error) {
	var handbackCommand, handbackMessage, reminderCommand, reminderFor, reminderFailedFor, reportDir *string
	var handbackAt, reminderAt, awaitedOrdinal *int64
	err := connection.QueryRow(`SELECT handback_command_id, handback_message, handback_recorded_at_ms,
                    reminder_command_id, reminder_for_command_id, reminder_sent_at_ms,
                    reminder_failed_for_command_id, awaited_ordinal, report_dir
             FROM subagent_handbacks WHERE child_session_id = ?1`, childSessionID).
		Scan(&handbackCommand, &handbackMessage, &handbackAt, &reminderCommand, &reminderFor, &reminderAt,
			&reminderFailedFor, &awaitedOrdinal, &reportDir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	report := &core.SubagentReport{ReminderFailedFor: reminderFailedFor, ReportDir: reportDir}
	if handbackCommand != nil && handbackMessage != nil && handbackAt != nil {
		report.Handback = &core.SubagentHandback{CommandID: *handbackCommand, Message: *handbackMessage, RecordedAtMs: *handbackAt}
	}
	if reminderCommand != nil && reminderFor != nil && reminderAt != nil {
		report.Reminder = &core.HandbackReminder{CommandID: *reminderCommand, ForCommandID: *reminderFor, SentAtMs: *reminderAt}
	}
	if awaitedOrdinal != nil && *awaitedOrdinal >= 0 {
		ordinal := uint64(*awaitedOrdinal)
		report.AwaitedOrdinal = &ordinal
	}
	return report, nil
}

// RecordSubagentReportDir records the directory Mjolnir created for a
// child's report files. It is recorded only for a sub-agent child.
func RecordSubagentReportDir(childSessionID string, reportDir string) error {
	_, err := submitDatabaseWrite("record_subagent_report_dir", func(*Connection) (unitResult, error) {
		return unitResult{}, recordSubagentReportDirTo(DatabasePath(), childSessionID, reportDir)
	})
	return err
}

func recordSubagentReportDirTo(path string, childSessionID string, reportDir string) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	return recordSubagentReportDirWith(connection, childSessionID, reportDir)
}

// recordSubagentReportDirWith: one writer owns both facts: the child's
// report directory and the environment's obligation to capture and remove
// that directory. Recording the same directory again is the same fact, so
// the environment row is present already and is left alone; the check and
// both writes share one transaction (the caller's, or its own when
// connection is a *Connection outside one, as Rust checks is_autocommit).
func recordSubagentReportDirWith(connection Queryer, childSessionID string, reportDir string) error {
	if outer, ok := connection.(*Connection); ok && outer.isAutocommit() {
		tx, err := outer.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := recordSubagentReportDirRows(tx, childSessionID, reportDir); err != nil {
			return err
		}
		return tx.Commit()
	}
	return recordSubagentReportDirRows(connection, childSessionID, reportDir)
}

func recordSubagentReportDirRows(connection Queryer, childSessionID string, reportDir string) error {
	if _, err := connection.Exec(`INSERT INTO subagent_handbacks(child_session_id, report_dir)
         SELECT ?1, ?2 WHERE EXISTS (
             SELECT 1 FROM subagent_sessions WHERE child_session_id = ?1
         )
         ON CONFLICT(child_session_id) DO UPDATE SET report_dir = excluded.report_dir`,
		childSessionID, reportDir); err != nil {
		return err
	}
	// The environment ledger is keyed by exactly this fact. A report
	// directory recorded again under the same environment is the row that is
	// already there, so it is not inserted twice, and no conflict resolution
	// is left for a trigger to raise.
	_, err := connection.Exec(`INSERT INTO environment_reports(environment_id, child_session_id, report_dir)
         SELECT b.environment_id, ?1, ?2
           FROM environment_bindings b
          WHERE b.session_id = ?1
            AND EXISTS (SELECT 1 FROM subagent_sessions WHERE child_session_id = ?1)
            AND NOT EXISTS (
                SELECT 1 FROM environment_reports r
                 WHERE r.environment_id = b.environment_id
                   AND r.child_session_id = ?1
                   AND r.report_dir = ?2
            )`,
		childSessionID, reportDir)
	return err
}

// Legacy moves lack a saved pointer; recover only an unambiguous report.
func reconcileSubagentReportDir(connection Queryer, childSessionID, environmentID string) error {
	_, err := connection.Exec(`UPDATE subagent_handbacks AS h SET report_dir = (
		SELECT min(r.report_dir) FROM environment_reports r
		WHERE r.environment_id=?2 AND r.child_session_id=?1
	) WHERE h.child_session_id=?1
	AND NOT EXISTS (
		SELECT 1 FROM environment_reports r
		WHERE r.environment_id=?2 AND r.child_session_id=?1 AND r.report_dir=h.report_dir
	)
	AND (SELECT count(DISTINCT r.report_dir) FROM environment_reports r
		WHERE r.environment_id=?2 AND r.child_session_id=?1) = 1`, childSessionID, environmentID)
	return err
}

// RecordSubagentPrompt records that the parent gave a child a prompt,
// accepted at ordinal. It is recorded only for a sub-agent child, and never
// moves backwards.
func RecordSubagentPrompt(childSessionID string, ordinal uint64) error {
	_, err := submitDatabaseWrite("record_subagent_prompt", func(connection *Connection) (unitResult, error) {
		return unitResult{}, recordSubagentPromptWith(connection, childSessionID, ordinal)
	})
	return err
}

func recordSubagentPromptWith(conn Queryer, childSessionID string, ordinal uint64) error {
	if ordinal > math.MaxInt64 {
		return errors.New("prompt ordinal exceeds the store's range")
	}
	_, err := conn.Exec(`INSERT INTO subagent_handbacks(child_session_id, awaited_ordinal)
         SELECT ?1, ?2 WHERE EXISTS (
             SELECT 1 FROM subagent_sessions WHERE child_session_id = ?1
         )
         ON CONFLICT(child_session_id) DO UPDATE SET
             awaited_ordinal = max(coalesce(awaited_ordinal, 0), excluded.awaited_ordinal)`,
		childSessionID, int64(ordinal))
	return err
}

// RecordSubagentHandback records a child's report for the turn it names,
// unless a report for that turn is already recorded. Returns whether this
// one was recorded: a child delivers one report per turn, and the check and
// the write are one transaction so two racing calls cannot both be accepted.
func RecordSubagentHandback(childSessionID string, handback *core.SubagentHandback) (bool, error) {
	handbackCopy := *handback
	recorded, err := submitDatabaseWrite("record_subagent_handback", func(*Connection) (bool, error) {
		return recordSubagentHandbackTo(DatabasePath(), childSessionID, &handbackCopy)
	})
	// Non-latest per-turn handbacks write only subagent_turn_handbacks, which
	// CommittedState.SubagentReports does not mirror.
	if err == nil && recorded {
		NotifyReportTargetChanged(childSessionID)
	}
	return recorded, err
}

func recordSubagentHandbackTo(path string, childSessionID string, handback *core.SubagentHandback) (bool, error) {
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	inserted, err := insertSubagentHandbackIn(tx, childSessionID, handback)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return inserted, nil
}

// MirrorSubagentHandback makes the worker journal's settled report authoritative.
func MirrorSubagentHandback(childSessionID string, handback *core.SubagentHandback) error {
	return MirrorSubagentHandbacks(childSessionID, []core.SubagentHandback{*handback})
}

// MirrorSubagentHandbacks mirrors a journal batch atomically and wakes the
// report owner once after the complete batch commits.
func MirrorSubagentHandbacks(childSessionID string, handbacks []core.SubagentHandback) error {
	if len(handbacks) == 0 {
		return nil
	}
	copies := slices.Clone(handbacks)
	_, err := submitDatabaseWrite("mirror_subagent_handbacks", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := mirrorSubagentHandbacksIn(tx, childSessionID, copies); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	if err == nil {
		NotifyReportTargetChanged(childSessionID)
	}
	return err
}

func mirrorSubagentHandbacksIn(tx *Transaction, childSessionID string, handbacks []core.SubagentHandback) error {
	for i := range handbacks {
		if err := mirrorSubagentHandbackIn(tx, childSessionID, &handbacks[i]); err != nil {
			return err
		}
	}
	return nil
}

func mirrorSubagentHandbackIn(tx *Transaction, childSessionID string, handback *core.SubagentHandback) error {
	inserted, err := insertSubagentHandbackIn(tx, childSessionID, handback)
	if err != nil || inserted {
		return err
	}
	root := core.CarriedCommand(handback.CommandID)
	if _, err := tx.Exec(`INSERT INTO subagent_turn_handbacks(session_id,root_command_id,message,recorded_at_ms) VALUES (?1,?2,?3,?4)
		ON CONFLICT(session_id,root_command_id) DO UPDATE SET message=excluded.message, recorded_at_ms=excluded.recorded_at_ms`, childSessionID, root, handback.Message, handback.RecordedAtMs); err != nil {
		return err
	}
	var latest *string
	err = tx.QueryRow("SELECT handback_command_id FROM subagent_handbacks WHERE child_session_id=?1", childSessionID).Scan(&latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if latest != nil && core.CarriedCommand(*latest) == root {
		_, err = tx.Exec("UPDATE subagent_handbacks SET handback_command_id=?2, handback_message=?3, handback_recorded_at_ms=?4 WHERE child_session_id=?1", childSessionID, handback.CommandID, handback.Message, handback.RecordedAtMs)
	}
	return err
}

// LoadSubagentTurnHandback is the report SQLite holds for the carried turn
// commandID names, or nil when none is recorded. It reads the turn's own row
// by its key and falls back to the legacy latest-report row, as turnHandbacks
// does for a whole session.
func LoadSubagentTurnHandback(childSessionID string, commandID string) (*core.SubagentHandback, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	root := core.CarriedCommand(commandID)
	report := core.SubagentHandback{}
	err = connection.QueryRow("SELECT root_command_id,message,recorded_at_ms FROM subagent_turn_handbacks WHERE session_id=?1 AND root_command_id=?2",
		childSessionID, root).Scan(&report.CommandID, &report.Message, &report.RecordedAtMs)
	switch {
	case err == nil:
		return &report, nil
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	err = connection.QueryRow("SELECT handback_command_id,handback_message,handback_recorded_at_ms FROM subagent_handbacks WHERE child_session_id=?1 AND handback_command_id IS NOT NULL AND handback_message IS NOT NULL AND handback_recorded_at_ms IS NOT NULL",
		childSessionID).Scan(&report.CommandID, &report.Message, &report.RecordedAtMs)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if core.CarriedCommand(report.CommandID) != root {
		return nil, nil
	}
	return &report, nil
}

// LoadSubagentTurnHandbacks reads only reports for the supplied carried turns.
func LoadSubagentTurnHandbacks(childSessionID string, handbacks []core.SubagentHandback) (map[string]core.SubagentHandback, error) {
	if len(handbacks) == 0 {
		return map[string]core.SubagentHandback{}, nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return loadSubagentTurnHandbacks(connection, childSessionID, handbacks)
}

func loadSubagentTurnHandbacks(connection Queryer, childSessionID string, handbacks []core.SubagentHandback) (map[string]core.SubagentHandback, error) {
	roots := make([]string, 0, len(handbacks))
	wanted := make(map[string]bool, len(handbacks))
	for _, handback := range handbacks {
		root := core.CarriedCommand(handback.CommandID)
		if !wanted[root] {
			wanted[root] = true
			roots = append(roots, root)
		}
	}
	reports := make(map[string]core.SubagentHandback, len(roots))
	if len(roots) == 0 {
		return reports, nil
	}
	encoded, err := databaseMarshalJSON(roots)
	if err != nil {
		return nil, err
	}
	// The old latest row can name a restart continuation. Select suffix
	// candidates here, then use CarriedCommand for the exact match in Go.
	rows, err := connection.Query(`SELECT command_id,message,recorded_at_ms FROM (
		SELECT root_command_id AS command_id,message,recorded_at_ms,0 AS priority FROM subagent_turn_handbacks
		WHERE session_id=?1 AND root_command_id IN (SELECT value FROM json_each(?2))
		UNION ALL
		SELECT handback_command_id,handback_message,handback_recorded_at_ms,1 FROM subagent_handbacks
		WHERE child_session_id=?1 AND handback_command_id IS NOT NULL AND handback_message IS NOT NULL AND handback_recorded_at_ms IS NOT NULL
		AND EXISTS (SELECT 1 FROM json_each(?2) WHERE handback_command_id=value OR
			(substr(handback_command_id,1,22)='auto-continue-restart-' AND substr(handback_command_id,-length(value)-1)='-' || value))
	) ORDER BY priority`, childSessionID, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var report core.SubagentHandback
		if err := rows.Scan(&report.CommandID, &report.Message, &report.RecordedAtMs); err != nil {
			return nil, err
		}
		root := core.CarriedCommand(report.CommandID)
		if _, exists := reports[root]; wanted[root] && !exists {
			reports[root] = report
		}
	}
	return reports, rows.Err()
}

// SyncSubagentHandbacks records every handback whose carried turn is not
// stored yet, in one write.
//
// A steady-state sweep usually has nothing new to record, so the existing
// turns are read first and an empty difference costs no write transaction.
func SyncSubagentHandbacks(childSessionID string, handbacks []core.SubagentHandback) (int, error) {
	if len(handbacks) == 0 {
		return 0, nil
	}
	missing, err := func() ([]core.SubagentHandback, error) {
		reader, err := openReader(DatabasePath())
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return missingSubagentHandbacks(reader, childSessionID, handbacks)
	}()
	if err != nil {
		return 0, err
	}
	if len(missing) == 0 {
		return 0, nil
	}
	return submitDatabaseWrite("sync_subagent_handbacks", func(*Connection) (int, error) {
		return writeMissingSubagentHandbacks(DatabasePath(), childSessionID, missing)
	})
}

// missingSubagentHandbacks is the handbacks whose carried turn is absent
// from the store, deduplicated by carried root within the slice.
func missingSubagentHandbacks(connection Queryer, childSessionID string, handbacks []core.SubagentHandback) ([]core.SubagentHandback, error) {
	existing := map[string]struct{}{}
	roots, err := valuesQueryMap(connection, "SELECT root_command_id FROM subagent_turn_handbacks WHERE session_id=?1",
		[]any{childSessionID}, func(rows *sql.Rows) (string, error) {
			var root string
			err := rows.Scan(&root)
			return root, err
		})
	if err != nil {
		return nil, err
	}
	for _, root := range roots {
		existing[core.CarriedCommand(root)] = struct{}{}
	}
	var latest string
	err = connection.QueryRow(`SELECT handback_command_id FROM subagent_handbacks
              WHERE child_session_id=?1 AND handback_command_id IS NOT NULL`, childSessionID).Scan(&latest)
	switch {
	case err == nil:
		existing[core.CarriedCommand(latest)] = struct{}{}
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	missing := []core.SubagentHandback{}
	for _, handback := range handbacks {
		root := core.CarriedCommand(handback.CommandID)
		if _, known := existing[root]; known {
			continue
		}
		existing[root] = struct{}{}
		missing = append(missing, handback)
	}
	return missing, nil
}

func writeMissingSubagentHandbacks(path string, childSessionID string, handbacks []core.SubagentHandback) (int, error) {
	connection, err := open(path)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	inserted := 0
	for index := range handbacks {
		recorded, err := insertSubagentHandbackIn(tx, childSessionID, &handbacks[index])
		if err != nil {
			return 0, err
		}
		if recorded {
			inserted++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return inserted, nil
}

// insertSubagentHandbackIn inserts one handback inside an open immediate
// transaction, with the same per-turn idempotency and turn-order guard every
// caller uses. Returns whether this call recorded the turn.
func insertSubagentHandbackIn(tx *Transaction, childSessionID string, handback *core.SubagentHandback) (bool, error) {
	root := core.CarriedCommand(handback.CommandID)
	var recordedFor *string
	err := tx.QueryRow("SELECT handback_command_id FROM subagent_handbacks WHERE child_session_id = ?1", childSessionID).Scan(&recordedFor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM subagent_turn_handbacks WHERE session_id=?1 AND root_command_id=?2)",
		childSessionID, root).Scan(&exists); err != nil {
		return false, err
	}
	if exists || (recordedFor != nil && core.CarriedCommand(*recordedFor) == root) {
		return false, nil
	}
	if _, err := tx.Exec("INSERT INTO subagent_turn_handbacks(session_id,root_command_id,message,recorded_at_ms) VALUES (?1,?2,?3,?4)",
		childSessionID, root, handback.Message, handback.RecordedAtMs); err != nil {
		return false, err
	}
	// The active turn is newer than all completed turns. Otherwise compare
	// completed turn order, never the arrival time of a handback.
	var active *string
	err = tx.QueryRow("SELECT active_turn_json FROM materialized_sessions WHERE session_id=?1", childSessionID).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var activeRoot *string
	if active != nil {
		var turn core.MaterializedTurn
		if err := json.Unmarshal([]byte(*active), &turn); err != nil {
			return false, err
		}
		carried := core.CarriedCommand(turn.CommandID)
		activeRoot = &carried
	}
	type completedTurn struct {
		commandID string
		ordinal   uint64
	}
	ordered, err := valuesQueryMap(tx,
		"SELECT command_id, completed_ordinal FROM session_turn_usage WHERE session_id=?1 ORDER BY completed_ordinal DESC",
		[]any{childSessionID}, func(rows *sql.Rows) (completedTurn, error) {
			var turn completedTurn
			err := rows.Scan(&turn.commandID, &turn.ordinal)
			return turn, err
		})
	if err != nil {
		return false, err
	}
	rank := func(id string) (uint64, bool) {
		for _, turn := range ordered {
			if core.CarriedCommand(turn.commandID) == id {
				return turn.ordinal, true
			}
		}
		return 0, false
	}
	updateLatest := true
	if recordedFor != nil {
		old := core.CarriedCommand(*recordedFor)
		switch {
		case activeRoot != nil && *activeRoot == root:
			updateLatest = true
		case activeRoot != nil && *activeRoot == old:
			updateLatest = false
		default:
			newRank, newRanked := rank(root)
			oldRank, oldRanked := rank(old)
			switch {
			case newRanked && oldRanked:
				updateLatest = newRank >= oldRank
			case !newRanked && oldRanked:
				updateLatest = true
			case newRanked && !oldRanked:
				updateLatest = false
			default:
				updateLatest = true
			}
		}
	}
	if updateLatest {
		// Preserve a pre-168 latest report before its only copy is replaced.
		if recordedFor != nil {
			if _, err := tx.Exec("INSERT OR IGNORE INTO subagent_turn_handbacks(session_id,root_command_id,message,recorded_at_ms) SELECT child_session_id,?2,handback_message,handback_recorded_at_ms FROM subagent_handbacks WHERE child_session_id=?1 AND handback_message IS NOT NULL AND handback_recorded_at_ms IS NOT NULL",
				childSessionID, core.CarriedCommand(*recordedFor)); err != nil {
				return false, err
			}
		}
		if _, err := tx.Exec(`INSERT INTO subagent_handbacks(child_session_id, handback_command_id, handback_message, handback_recorded_at_ms)
             VALUES (?1, ?2, ?3, ?4) ON CONFLICT(child_session_id) DO UPDATE SET
             handback_command_id=excluded.handback_command_id, handback_message=excluded.handback_message,
             handback_recorded_at_ms=excluded.handback_recorded_at_ms`,
			childSessionID, handback.CommandID, handback.Message, handback.RecordedAtMs); err != nil {
			return false, err
		}
	}
	return true, nil
}

// RecordHandbackReminder records the reminder sent after a child's turn
// ended without a report.
func RecordHandbackReminder(childSessionID string, reminder *core.HandbackReminder) error {
	reminderCopy := *reminder
	_, err := submitDatabaseWrite("record_handback_reminder", func(*Connection) (unitResult, error) {
		connection, err := open(DatabasePath())
		if err != nil {
			return unitResult{}, err
		}
		defer connection.Close()
		_, err = connection.Exec(`INSERT INTO subagent_handbacks(
                 child_session_id, reminder_command_id, reminder_for_command_id, reminder_sent_at_ms
             ) VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT(child_session_id) DO UPDATE SET
                 reminder_command_id = excluded.reminder_command_id,
                 reminder_for_command_id = excluded.reminder_for_command_id,
                 reminder_sent_at_ms = excluded.reminder_sent_at_ms`,
			childSessionID, reminderCopy.CommandID, reminderCopy.ForCommandID, reminderCopy.SentAtMs)
		return unitResult{}, err
	})
	return err
}

// RecordHandbackReminderFailed records that the reminder for a turn could
// not be sent, so the child's last message stands as its report.
func RecordHandbackReminderFailed(childSessionID string, forCommandID string) error {
	_, err := submitDatabaseWrite("record_handback_reminder_failed", func(*Connection) (unitResult, error) {
		connection, err := open(DatabasePath())
		if err != nil {
			return unitResult{}, err
		}
		defer connection.Close()
		_, err = connection.Exec(`INSERT INTO subagent_handbacks(child_session_id, reminder_failed_for_command_id)
             VALUES (?1, ?2)
             ON CONFLICT(child_session_id) DO UPDATE SET
                 reminder_failed_for_command_id = excluded.reminder_failed_for_command_id`,
			childSessionID, forCommandID)
		return unitResult{}, err
	})
	return err
}

func LookupSubagentRequest(parentSessionID string, requestKey string) (*core.SubagentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return lookupSubagentRequest(connection, parentSessionID, requestKey)
}

func lookupSubagentRequest(connection Queryer, parentSessionID, requestKey string) (*core.SubagentRecord, error) {
	var stored string
	err := connection.QueryRow(`SELECT record_json FROM subagent_sessions
             WHERE parent_session_id = ?1 AND request_key = ?2`, parentSessionID, requestKey).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := decodeSubagentRecord(stored)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// SaveSessionWithContainerSize persists a session and the container size it
// most recently launched on its host in one transaction.
func SaveSessionWithContainerSize(session *core.SessionRecord, host string, size core.HostContainerSize) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save_session_with_container_size", func(*Connection) (unitResult, error) {
		return unitResult{}, saveSessionWithContainerSizeTo(DatabasePath(), &sessionCopy, &HostContainerSizeChoice{Host: host, Size: size})
	})
	return err
}

// SaveResumedSession: resume publication owns the target and checkout.
// Requested size and mounts, client titles, drafts, archive visibility and
// worker titles keep their owners.
func SaveResumedSession(session *core.SessionRecord, containerSize *HostContainerSizeChoice) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save_resumed_session", func(*Connection) (unitResult, error) {
		return unitResult{}, saveResumedSessionTo(DatabasePath(), &sessionCopy, containerSize)
	})
	return err
}

// AcceptResumedSession commits explicit dialog choices together with the
// first provisioning publication.
func AcceptResumedSession(session *core.SessionRecord, requests *SessionResumeOptions) error {
	sessionCopy := *session
	requestsCopy := *requests
	_, err := submitDatabaseWrite("accept resumed session", func(*Connection) (unitResult, error) {
		return unitResult{}, saveResumedSessionInEnvironmentTo(DatabasePath(), &sessionCopy, nil, nil, &requestsCopy, nil, nil, nil)
	})
	return err
}

func saveResumedSessionTo(path string, session *core.SessionRecord, containerSize *HostContainerSizeChoice) error {
	return saveResumedSessionInEnvironmentTo(path, session, containerSize, nil, nil, nil, nil, nil)
}

func RestoreResumedSession(session *core.SessionRecord, environmentID string) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("restore resumed environment", func(*Connection) (unitResult, error) {
		return unitResult{}, saveResumedSessionInEnvironmentTo(DatabasePath(), &sessionCopy, nil, &environmentID, nil, nil, nil, nil)
	})
	return err
}

// SettleSupersededMoveSource restores the source and releases Move's restore
// authority in one commit. Read the latest intent here: destination
// retirement may have updated it.
func SettleSupersededMoveSource(session *core.SessionRecord, environmentID *string, operationID string, suspended bool) error {
	return settleSupersededMoveSourceInner(session, environmentID, operationID, suspended, nil)
}

// SettleSupersededMoveSourceWithCloseKind is SettleSupersededMoveSource that
// also records the close intent.
func SettleSupersededMoveSourceWithCloseKind(session *core.SessionRecord, environmentID *string, operationID string, suspended bool, closeKind core.CloseKind) error {
	return settleSupersededMoveSourceInner(session, environmentID, operationID, suspended, &closeKind)
}

func settleSupersededMoveSourceInner(session *core.SessionRecord, environmentID *string, operationID string, suspended bool, closeKind *core.CloseKind) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("settle superseded Move source", func(*Connection) (unitResult, error) {
		return unitResult{}, saveResumedSessionInEnvironmentTo(DatabasePath(), &sessionCopy, nil, environmentID, nil,
			&closedMove{operationID: operationID, suspended: suspended}, closeKind, nil)
	})
	return err
}

// closedMove is the cancelled Move a resume publication closes, and whether
// the session was suspended (Rust's `(&str, bool)`).
type closedMove struct {
	operationID string
	suspended   bool
}

func saveResumedSessionInEnvironmentTo(path string, session *core.SessionRecord, containerSize *HostContainerSizeChoice, environmentID *string, requests *SessionResumeOptions, closeMove *closedMove, closeKind *core.CloseKind, adoptMove *core.MoveOperation) error {
	if err := validateSessionRecord(session); err != nil {
		return err
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if requests != nil {
		if err := ec2PlacementRefusalWith(tx, core.Ec2RuntimeOperation(session.TargetRuntime), session.TargetTemplateID); err != nil {
			return err
		}
		// A full restore takes over the session: Provisioning, not an
		// intent's retained repair, is what a later daemon finishes.
		if err := deleteSessionResumeIntentWith(tx, session.ID, nil); err != nil {
			return err
		}
	}
	var bundle, workspace string
	if err := tx.QueryRow("SELECT bundle_id, workspace_id FROM session_contexts WHERE session_id = ?1", session.ID).
		Scan(&bundle, &workspace); err != nil {
		return err
	}
	if bundle != session.BundleID || workspace != session.WorkspaceID {
		return fmt.Errorf("session %s context changed before resume publication", session.ID)
	}
	if requests != nil && requests.RebindWorkspaceID != nil {
		if err := reassignResumableSessionWorkspaceTx(tx, session.ID, *requests.RebindWorkspaceID, true); err != nil {
			return err
		}
	}
	if environmentID != nil {
		var owner string
		if err := tx.QueryRow("SELECT owner_session_id FROM environments WHERE environment_id=?1", *environmentID).Scan(&owner); err != nil {
			return err
		}
		if owner != session.ID {
			return errors.New("resume rollback does not own the selected environment")
		}
		if _, err := tx.Exec("UPDATE environment_bindings SET environment_id=?2 WHERE session_id=?1", session.ID, *environmentID); err != nil {
			return err
		}
		// The durable Move owns its source pointer. Read it under the same
		// transaction as the binding so every rollback and settlement agrees.
		operation, err := loadMoveOperationWith(tx, session.ID)
		if err != nil {
			return err
		}
		if operation != nil && !operation.IsResolved() && !operation.InPlace {
			sourceID, err := environmentOptionalString(tx, "SELECT source_environment_id FROM session_moves WHERE session_id=?1", session.ID)
			if err != nil {
				return err
			}
			if sourceID != nil && *sourceID == *environmentID {
				if operation.SourceReport != nil {
					if _, err := tx.Exec("UPDATE subagent_handbacks SET report_dir=?2 WHERE child_session_id=?1", session.ID, operation.SourceReport.Directory); err != nil {
						return err
					}
				} else if err := reconcileSubagentReportDir(tx, session.ID, *environmentID); err != nil {
					return err
				}
			}
		}
	}
	if session.State == core.SessionStateRunning {
		if err := clearSubagentAutoSuspendAndParkedAt(tx, session.ID); err != nil {
			return err
		}
	}
	if session.State == core.SessionStateStopped {
		if err := settleCloseKindWith(tx, session.ID, closeKind); err != nil {
			return err
		}
	}
	if err := updateLifecycleFields(tx, session); err != nil {
		return err
	}
	if err := settleRecipientKeep(tx, session.ID); err != nil {
		return err
	}
	if requests != nil {
		var allocation *core.SessionResourceAllocation
		if requests.ResourceAllocation != nil {
			allocation = &requests.ResourceAllocation
		}
		if err := updateContainerRequests(tx, session.ID, allocation, requests.AdditionalMounts); err != nil {
			return err
		}
	}
	checkout, err := optionalJSONColumn(session.Checkout)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE sessions SET native_session_id = ?2, container_workspace = ?3,
             create_managed_worktree = ?4, launch_base = ?5, launch_branch = ?6,
             checkout_json = ?7
         WHERE session_id = ?1`,
		session.ID, session.NativeSessionID, session.ContainerWorkspace, session.CreateManagedWorktree,
		session.LaunchBase, session.LaunchBranch, checkout); err != nil {
		return err
	}
	if err := replaceCheckpoint(tx, session, sessionsRootFor(path)); err != nil {
		return err
	}
	if containerSize != nil {
		if err := writeHostContainerSize(tx, containerSize.Host, containerSize.Size); err != nil {
			return err
		}
	}
	if closeMove != nil {
		if err := resolveCancelledMoveForCloseWith(tx, session.ID, closeMove.operationID, session.UpdatedAt); err != nil {
			return err
		}
	}
	if adoptMove != nil {
		if err := saveMoveOperationWith(tx, adoptMove); err != nil {
			return err
		}
	}
	if session.State == core.SessionStateStopped && !(closeMove != nil && closeMove.suspended) {
		if err := PreserveOpenWorkCompleteOnTemporaryStopInTx(tx, session.ID, core.EpochMillis()); err != nil {
			return err
		}
	}
	var purged []string
	if closeMove != nil && closeMove.suspended && session.State == core.SessionStateStopped {
		if _, _, err := DiscardSessionDecisionsInTx(tx, session.ID, core.EpochMillis()); err != nil {
			return err
		}
		if err := retireSessionKeepS3InTx(tx, session.ID); err != nil {
			return err
		}
		if purged, err = purgeBorrowedDescendantsInTx(tx, session.ID, nil); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	unlinkDeletedSessions(path, purged)
	return nil
}

// SaveLifecycleSession updates only the fields a lifecycle transition owns on
// a session that already exists. Everything else — display titles,
// checkpoints, container settings, and attached directories — stays with its
// own writer.
func SaveLifecycleSession(session *core.SessionRecord) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save_lifecycle_session", func(*Connection) (unitResult, error) {
		return unitResult{}, saveLifecycleSessionTo(DatabasePath(), &sessionCopy)
	})
	return err
}

// SaveLifecycleSessionWithCloseKind persists a close transition and its
// durable intent in one transaction.
func SaveLifecycleSessionWithCloseKind(session *core.SessionRecord, closeKind core.CloseKind) error {
	if closeKind == core.CloseKindRestart {
		return errors.New("restart is not a durable close kind")
	}
	if !persistsCloseKind(session.State) {
		return errors.New("cannot persist close kind outside destroying or stopped state")
	}
	sessionCopy := *session
	_, err := submitDatabaseWrite("save lifecycle session with close kind", func(connection *Connection) (unitResult, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return unitResult{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		combined, err := combineCloseKind(tx, sessionCopy.ID, closeKind)
		if err != nil {
			return unitResult{}, err
		}
		if combined == core.CloseKindClose {
			if err := clearSubagentResumeWithParent(tx, sessionCopy.ID); err != nil {
				return unitResult{}, err
			}
		}
		if err := updateLifecycleFields(tx, &sessionCopy); err != nil {
			return unitResult{}, err
		}
		if err := settleRecipientKeep(tx, sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

func persistsCloseKind(state core.SessionState) bool {
	return state == core.SessionStateDestroying || state == core.SessionStateStopped
}

// SaveCheckpointRollback publishes a source rollback and releases its final
// generation, and a Move's hold on that source, atomically.
func SaveCheckpointRollback(session *core.SessionRecord) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save checkpoint rollback", func(connection *Connection) (unitResult, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return unitResult{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := updateLifecycleFields(tx, &sessionCopy); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE sessions SET close_kind=NULL WHERE session_id=?1", sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.auto_suspended') WHERE child_session_id=?1", sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		if err := settleRecipientKeep(tx, sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		operation, err := loadMoveOperationWith(tx, sessionCopy.ID)
		if err != nil {
			return unitResult{}, err
		}
		if operation != nil && operation.HoldsSourceEnvironment() {
			if err := releaseMoveSource(tx, operation); err != nil {
				return unitResult{}, err
			}
		}
		if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// AdoptionCut is the optional current-state cut an adoption installs: Rust's
// `(MaterializedSession, LiveSessionBaseline)`.
type AdoptionCut struct {
	Projection core.MaterializedSession
	Baseline   core.LiveSessionBaseline
}

// EnqueueAdoptedSession claims the worker and installs its optional cut as
// Disconnected in one writer transaction. Ordinary attachment later owns all
// post-cut replay.
func EnqueueAdoptedSession[G any](ctx context.Context, expected core.SessionRecord, cut *AdoptionCut, expectedGeneration *uint64, updatedAt string, guard G) (*AcceptedDatabaseWrite[core.SessionRecord, G], error) {
	return enqueueDatabaseWrite(ctx, "install adopted session", guard, func(connection *Connection) (core.SessionRecord, error) {
		return installAdoptedSessionWith(connection, expected, cut, expectedGeneration, updatedAt)
	})
}

func installAdoptedSessionWith(connection *Connection, expected core.SessionRecord, cut *AdoptionCut, expectedGeneration *uint64, updatedAt string) (core.SessionRecord, error) {
	if err := core.ReachTestHook("adoption_install_write_accepted"); err != nil {
		return core.SessionRecord{}, err
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return core.SessionRecord{}, err
	}
	defer tx.Rollback()
	committed := false
	defer trackTxMailboxTargets(tx)(&committed)
	if cut != nil {
		durable, present, err := generationIfPresentWith(tx, expected.ID)
		if err != nil {
			return core.SessionRecord{}, err
		}
		if expectedGeneration != nil && present && *expectedGeneration != durable {
			return core.SessionRecord{}, &ProjectionSupersededError{
				SessionID:          expected.ID,
				ExpectedGeneration: *expectedGeneration,
				DurableGeneration:  durable,
			}
		}
		if present != (expectedGeneration != nil) || (present && durable != *expectedGeneration) {
			return core.SessionRecord{}, fmt.Errorf("session %s changed before adoption cut installation", expected.ID)
		}
	}
	var workspaceExists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM workspaces WHERE workspace_id = ?1)", expected.WorkspaceID).Scan(&workspaceExists); err != nil {
		return core.SessionRecord{}, err
	}
	if !workspaceExists {
		workspace, err := createOrGetWorkspaceWith(tx, "Recovered")
		if err != nil {
			return core.SessionRecord{}, err
		}
		expected.WorkspaceID = workspace.ID
	}
	locator := expected.Target
	if locator == nil {
		return core.SessionRecord{}, errors.New("adoption has no locator")
	}
	targets, err := readTargets(tx, nil)
	if err != nil {
		return core.SessionRecord{}, err
	}
	for _, id := range sortedTargetIDs(targets) {
		if id != expected.ID && targets[id].SameResource(locator) {
			return core.SessionRecord{}, fmt.Errorf("worker is already named by session %s", id)
		}
	}
	current, err := loadSessionWith(tx, expected.ID, configuredSessionsRoot())
	if err != nil {
		return core.SessionRecord{}, err
	}
	if current != nil {
		if !(current.State == core.SessionStateDisconnected && current.NativeSessionID == nil &&
			targetLocatorsEqual(current.Target, expected.Target)) {
			return core.SessionRecord{}, fmt.Errorf("session %s changed before adoption install", expected.ID)
		}
	} else {
		if err := validateSessionRecord(&expected); err != nil {
			return core.SessionRecord{}, err
		}
		if err := ec2PlacementRefusalWith(tx, core.Ec2RuntimeOperation(expected.TargetRuntime), expected.TargetTemplateID); err != nil {
			return core.SessionRecord{}, err
		}
		if err := insertSession(tx, &expected, configuredSessionsRoot()); err != nil {
			return core.SessionRecord{}, err
		}
		if expected.AdoptedWorkspaceGuess != "" {
			if _, err := tx.Exec("UPDATE sessions SET adopted_workspace_guess=?2 WHERE session_id=?1",
				expected.ID, expected.AdoptedWorkspaceGuess); err != nil {
				return core.SessionRecord{}, err
			}
		}
	}
	if cut != nil {
		if cut.Projection.SessionID != expected.ID {
			return core.SessionRecord{}, errors.New("adoption cut belongs to another session")
		}
		generation := uint64(0)
		if expectedGeneration != nil {
			generation = *expectedGeneration
		}
		if _, err := installLiveSessionBaselineWith(tx, &cut.Projection, &cut.Baseline, generation); err != nil {
			return core.SessionRecord{}, err
		}
	}
	if _, err := tx.Exec("UPDATE sessions SET state='disconnected', close_kind=NULL, native_session_id=NULL, updated_at=?2, last_error=NULL WHERE session_id=?1",
		expected.ID, updatedAt); err != nil {
		return core.SessionRecord{}, err
	}
	current, err = loadSessionWith(tx, expected.ID, configuredSessionsRoot())
	if err != nil {
		return core.SessionRecord{}, err
	}
	if current == nil {
		return core.SessionRecord{}, errors.New("adopted session disappeared")
	}
	if err := tx.Commit(); err != nil {
		return core.SessionRecord{}, err
	}
	committed = true
	return *current, nil
}

// EnqueueAdoptionConnected publishes only the worker that the atomic adoption
// install claimed. Ordinary catch-up runs without an install holder and may
// race a destroy or another attach.
func EnqueueAdoptionConnected[G any](ctx context.Context, expected core.SessionRecord, nativeSessionID *string, updatedAt string, guard G) (*AcceptedDatabaseWrite[core.SessionRecord, G], error) {
	return enqueueDatabaseWrite(ctx, "publish adopted connection", guard, func(connection *Connection) (core.SessionRecord, error) {
		return publishAdoptionConnectedWith(connection, &expected, nativeSessionID, updatedAt)
	})
}

func publishAdoptionConnectedWith(connection *Connection, expected *core.SessionRecord, nativeSessionID *string, updatedAt string) (core.SessionRecord, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return core.SessionRecord{}, err
	}
	defer tx.Rollback()
	current, err := loadSessionWith(tx, expected.ID, configuredSessionsRoot())
	if err != nil {
		return core.SessionRecord{}, err
	}
	if current == nil {
		return core.SessionRecord{}, errors.New("adopted session disappeared before attachment publication")
	}
	if !targetLocatorsEqual(current.Target, expected.Target) ||
		(current.State != core.SessionStateDisconnected && current.State != core.SessionStateRunning) {
		return core.SessionRecord{}, errors.New("adopted worker changed during attachment")
	}
	if current.State == core.SessionStateDisconnected {
		if current.NativeSessionID != nil {
			return core.SessionRecord{}, errors.New("adoption attachment ownership changed")
		}
		if err := markSessionWorkerConnectedWith(tx, expected.ID, nativeSessionID, updatedAt, nil); err != nil {
			return core.SessionRecord{}, err
		}
	}
	current, err = loadSessionWith(tx, expected.ID, configuredSessionsRoot())
	if err != nil {
		return core.SessionRecord{}, err
	}
	if current == nil {
		return core.SessionRecord{}, errors.New("adopted session disappeared")
	}
	if err := tx.Commit(); err != nil {
		return core.SessionRecord{}, err
	}
	return *current, nil
}

// RefuseAdoptionIfCurrent refuses a legacy provisional adoption without
// restoring stale session edits.
func RefuseAdoptionIfCurrent(expected *core.SessionRecord, detail string, updatedAt string) (core.SessionRecord, error) {
	expectedCopy := *expected
	return submitDatabaseWrite("refuse legacy adoption", func(connection *Connection) (core.SessionRecord, error) {
		return refuseAdoptionWith(connection, &expectedCopy, detail, updatedAt)
	})
}

func refuseAdoptionWith(connection *Connection, expected *core.SessionRecord, detail string, updatedAt string) (core.SessionRecord, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return core.SessionRecord{}, err
	}
	defer tx.Rollback()
	current, err := loadSessionWith(tx, expected.ID, configuredSessionsRoot())
	if err != nil {
		return core.SessionRecord{}, err
	}
	if current == nil {
		return core.SessionRecord{}, errors.New("provisional adoption record disappeared")
	}
	if !(current.State == core.SessionStateDisconnected && current.NativeSessionID == nil &&
		targetLocatorsEqual(current.Target, expected.Target) &&
		current.TargetTemplateID == expected.TargetTemplateID &&
		current.LastProfile == expected.LastProfile) {
		return core.SessionRecord{}, errors.New("adoption refusal ownership changed")
	}
	previousError, err := previousSessionError(tx, current.ID)
	if err != nil {
		return core.SessionRecord{}, err
	}
	current.Target = nil
	if current.HasRecoveryCopy() {
		current.State = core.SessionStateError
	} else {
		current.State = core.SessionStateLost
	}
	// The detail joins the recorded failure, which stays the kind it was.
	kind := current.FailureKind()
	lastError := detail
	if current.LastError != nil {
		lastError = *current.LastError + "\n" + detail
	}
	current.SetLastFailure(kind, lastError)
	current.UpdatedAt = updatedAt
	if _, err := tx.Exec("UPDATE sessions SET state=?2, close_kind=NULL, last_error=?3, updated_at=?4 WHERE session_id=?1",
		current.ID, current.State.AsStr(), current.LastError, current.UpdatedAt); err != nil {
		return core.SessionRecord{}, err
	}
	if err := settleRecipientKeep(tx, current.ID); err != nil {
		return core.SessionRecord{}, err
	}
	if err := saveFailureFact(tx, current); err != nil {
		return core.SessionRecord{}, err
	}
	if err := recordSessionFaultTransition(tx, current, previousError); err != nil {
		return core.SessionRecord{}, err
	}
	if err := settleCreateIntent(tx, current); err != nil {
		return core.SessionRecord{}, err
	}
	if err := replaceTargets(tx, current); err != nil {
		return core.SessionRecord{}, err
	}
	refused, err := loadSessionWith(tx, expected.ID, configuredSessionsRoot())
	if err != nil {
		return core.SessionRecord{}, err
	}
	if refused == nil {
		return core.SessionRecord{}, errors.New("refused adoption record disappeared")
	}
	if err := tx.Commit(); err != nil {
		return core.SessionRecord{}, err
	}
	return *refused, nil
}

// RecordAdoptionFailureIfCurrent records a failed adoption only while its
// disconnected resource owner is still current. A successful concurrent
// adoption must never be demoted by a loser.
func RecordAdoptionFailureIfCurrent(expected *core.SessionRecord, detail string, updatedAt string) (*core.SessionRecord, error) {
	expectedCopy := *expected
	return submitDatabaseWrite("record adoption failure", func(*Connection) (*core.SessionRecord, error) {
		return recordAdoptionFailureIfCurrentTo(DatabasePath(), &expectedCopy, detail, updatedAt)
	})
}

func recordAdoptionFailureIfCurrentTo(path string, expected *core.SessionRecord, detail string, updatedAt string) (*core.SessionRecord, error) {
	connection, err := open(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := loadSessionWith(tx, expected.ID, sessionsRootFor(path))
	if err != nil || current == nil {
		return nil, err
	}
	if current.State == core.SessionStateDisconnected && current.NativeSessionID == nil &&
		targetLocatorsEqual(current.Target, expected.Target) &&
		current.TargetTemplateID == expected.TargetTemplateID &&
		current.LastProfile == expected.LastProfile &&
		current.BundleID == expected.BundleID {
		lastError := detail
		current.LastError = &lastError
		current.UpdatedAt = updatedAt
		if err := updateLifecycleFields(tx, current); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return current, nil
}

// FailUnreadySession handles a live readiness report. It returns the
// unchanged record when a seeded child must keep observing its worker.
func FailUnreadySession(sessionID, cause string, observedState core.SessionState, observedUpdatedAt string) (*core.SessionRecord, error) {
	return failUnreadySession(sessionID, cause, observedState, observedUpdatedAt, false)
}

// FailDeadWorkerStartup records a startup failure after recovery proved
// the worker dead and fenced its launch.
func FailDeadWorkerStartup(sessionID, cause string, observedState core.SessionState, observedUpdatedAt string) (*core.SessionRecord, error) {
	return failUnreadySession(sessionID, cause, observedState, observedUpdatedAt, true)
}

// A lifecycle owner or a changed revision rejects either observation (nil).
func failUnreadySession(sessionID, cause string, observedState core.SessionState, observedUpdatedAt string, dead bool) (*core.SessionRecord, error) {
	return submitDatabaseWrite("fail_unready_session", func(connection *Connection) (*core.SessionRecord, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil || record == nil {
			return nil, err
		}
		if (observedState != core.SessionStateRunning && observedState != core.SessionStateDisconnected) ||
			record.State != observedState || record.UpdatedAt != observedUpdatedAt {
			return nil, nil
		}
		// An unfinished create owns its record, and settles its own failure.
		if HoldsCreateIntent(record.State) {
			if creating, err := hasCreateIntentWith(tx, sessionID); err != nil || creating {
				return nil, err
			}
		}
		// So does the session's own committed container upgrade, even after it
		// failed. A pending one has not replaced this worker yet, and an upgrade
		// of a session that shares the environment never starts this worker.
		if intent, err := loadSessionRestartWith(tx, sessionID); err != nil || intent.IsCommittedContainerUpgrade() {
			return nil, err
		}
		// So does the Move that is starting a parked session: a failed start
		// returns the session to its source.
		if allowed, err := allowWorkerFailureWith(tx, sessionID, cause); err != nil || !allowed {
			return nil, err
		}
		// A legacy worker can still run its queued brief after a readiness
		// timeout. Leave the session pollable until its own outcome is known.
		if !dead {
			child, err := loadSubagentWith(tx, sessionID)
			if err != nil {
				return nil, err
			}
			if child != nil {
				var unfinished bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM startup_steps WHERE session_id=?1 AND group_id=?2 AND phase NOT IN ('done','failed','dismissed'))", sessionID, child.StartupGroupID()).Scan(&unfinished); err != nil {
					return nil, err
				}
				if unfinished {
					return record, nil
				}
			}
		}
		return commitSessionError(tx, record, cause)
	})
}

// commitSessionError writes record as Error with cause and commits. The
// lifecycle write settles a create intent, since Error does not hold one.
func commitSessionError(tx *Transaction, record *core.SessionRecord, cause string) (*core.SessionRecord, error) {
	record.State = core.SessionStateError
	record.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	record.LastError = &cause
	if err := updateLifecycleFields(tx, record); err != nil {
		return nil, err
	}
	if err := settleRecipientKeep(tx, record.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return record, nil
}

// FailUnadmittedCreate records the failure of a create whose lifecycle was
// never admitted, and settles its create intent with the same write. It
// applies only to a record that is still Provisioning and holds a create
// intent, so a Destroy or another owner that moved the record first wins. It
// returns nil when it did not apply.
func FailUnadmittedCreate(sessionID, cause string) (*core.SessionRecord, error) {
	return submitDatabaseWrite("fail_unadmitted_create", func(connection *Connection) (*core.SessionRecord, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil || record == nil || record.State != core.SessionStateProvisioning {
			return nil, err
		}
		if creating, err := hasCreateIntentWith(tx, sessionID); err != nil || !creating {
			return nil, err
		}
		return commitSessionError(tx, record, cause)
	})
}

// closingConsentRecord keeps the consent, accepted origins and cancellation
// decision for one Closing intent. A consent-less close can still be cancelled.
type closingConsentRecord struct {
	RollbackReason  string                         `json:"rollback_reason,omitempty"`
	CancelRequested bool                           `json:"cancel_requested,omitempty"`
	Consent         *core.SuspendConsent           `json:"consent"`
	AcceptedOrigins map[string]core.AcceptedOrigin `json:"accepted_origins,omitempty"`
	// SourceState is the state the session had when this close was accepted,
	// recorded only for a Parked, Error or Lost source. Absent in older
	// records, and for any other source.
	SourceState core.SessionState `json:"source_state,omitempty"`
}

// validCloseSource is whether state is one the store records as the source
// of a close: the states whose recovery must not turn into Running.
func validCloseSource(state core.SessionState) bool {
	return state == core.SessionStateParked || state == core.SessionStateError || state == core.SessionStateLost
}

// withCloseSource records source in stored (creating the record when the close
// has no consent) when it is a state worth restoring. A source that is not one
// leaves stored as it is.
func withCloseSource(stored *closingConsentRecord, source core.SessionState) *closingConsentRecord {
	if !validCloseSource(source) {
		return stored
	}
	if stored == nil {
		stored = &closingConsentRecord{}
	}
	stored.SourceState = source
	return stored
}

// decodeClosingConsent reads a stored value: the current record, or the bare
// consent older builds wrote (serde's untagged `Stored`).
func decodeClosingConsent(text string) (closingConsentRecord, error) {
	var syntax map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &syntax); err != nil {
		return closingConsentRecord{}, err
	}
	var current closingConsentRecord
	if syntax["consent"] != nil {
		if err := core.SerdeDecodeStruct([]byte(text), &current, false); err != nil {
			return current, err
		}
		if current.SourceState != "" && !validCloseSource(current.SourceState) {
			return closingConsentRecord{}, fmt.Errorf("invalid close source state %q", current.SourceState)
		}
		return current, nil
	}
	var legacy core.SuspendConsent
	if err := json.Unmarshal([]byte(text), &legacy); err == nil {
		return closingConsentRecord{Consent: &legacy}, nil
	}
	return closingConsentRecord{}, errors.New("data did not match any variant of untagged enum Stored")
}

// SaveSuspensionIntent: acceptance of Suspend owns its intent, readiness and
// Closing publication.
func SaveSuspensionIntent(session *core.SessionRecord, readyMove *core.MoveOperation, consent *core.SuspendConsent) error {
	return SaveSuspensionIntentWithOrigins(session, readyMove, consent, nil, false, nil, core.CloseKindSuspend)
}

// SaveSuspensionIntentWithOrigins is SaveSuspensionIntent that also records
// the origins the capture accepted. requireIdleQueues refuses the suspend
// while the session has queued startup prompts or undelivered mailbox events;
// a non-nil resumeWithParent sets the sub-agent's resume flag in the same
// transaction.
func SaveSuspensionIntentWithOrigins(session *core.SessionRecord, readyMove *core.MoveOperation, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, requireIdleQueues bool, resumeWithParent *bool, closeKind core.CloseKind) error {
	_, err := SaveSuspensionIntentWithOriginsWithCommit(session, readyMove, consent, acceptedOrigins, requireIdleQueues, resumeWithParent, closeKind,
		func() error { return nil })
	return err
}

// SuspensionIntent is what saving a Suspend's intent did.
type SuspensionIntent struct {
	// Previous is the session as it was before the intent.
	Previous core.SessionRecord
	// EnteredClosing reports whether this intent moved the session to Closing.
	// Only then can the daemon record target acceptance before the close,
	// because rollback requires a Closing row.
	EnteredClosing bool
}

// SaveSuspensionIntentWithOriginsWithCommit is SaveSuspensionIntentWithOrigins
// that runs commit inside the admission transaction when a parked session
// without its own environment is destroyed, and returns what the intent did.
func SaveSuspensionIntentWithOriginsWithCommit(session *core.SessionRecord, readyMove *core.MoveOperation, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, requireIdleQueues bool, resumeWithParent *bool, closeKind core.CloseKind, commit func() error) (SuspensionIntent, error) {
	return saveSuspensionIntent(session, readyMove, consent, acceptedOrigins, requireIdleQueues, resumeWithParent, closeKind, commit, nil, nil)
}

// SaveSuspensionIntentWithOriginsWithCommitPromoted reports whether the prior
// durable state was already permanently closed, under the same writer lock.
func SaveSuspensionIntentWithOriginsWithCommitPromoted(session *core.SessionRecord, readyMove *core.MoveOperation, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, requireIdleQueues bool, resumeWithParent *bool, closeKind core.CloseKind, commit func() error) (SuspensionIntent, bool, error) {
	var already bool
	intent, err := saveSuspensionIntent(session, readyMove, consent, acceptedOrigins, requireIdleQueues, resumeWithParent, closeKind, commit, nil, &already)
	return intent, already, err
}

var ErrIdleParkedNotEligible = errors.New("parked sub-agent is not eligible for idle auto-suspend")

func SaveIdleParkedSuspensionIntentWithCommit(session *core.SessionRecord, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, expectedEpisode string, commit func() error) (SuspensionIntent, error) {
	return saveSuspensionIntent(session, nil, consent, acceptedOrigins, false, nil, core.CloseKindSuspend, commit, &expectedEpisode, nil)
}
func verifyIdleParkedEpisodeWith(tx Queryer, sessionID, episode string, expectedParent *string) (bool, error) {
	record, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
	if err != nil {
		return false, err
	}
	if record == nil || record.State != core.SessionStateParked || record.Target == nil {
		return false, nil
	}
	var raw string
	err = tx.QueryRow("SELECT record_json FROM subagent_sessions WHERE child_session_id=?1", sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var child core.SubagentRecord
	if err := json.Unmarshal([]byte(raw), &child); err != nil {
		return false, err
	}
	if expectedParent != nil && child.ParentSessionID != *expectedParent {
		return false, nil
	}
	_, current, ok := core.ParkedSince(record, child.ParkedAt)
	if !ok || current != episode {
		return false, nil
	}
	var eligible bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM environments e JOIN environment_bindings b ON b.environment_id=e.environment_id WHERE e.owner_session_id=?1 AND e.phase='active' AND b.session_id=?1)`, sessionID).Scan(&eligible)
	return eligible, err
}

func saveSuspensionIntent(session *core.SessionRecord, readyMove *core.MoveOperation, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, requireIdleQueues bool, resumeWithParent *bool, closeKind core.CloseKind, commit func() error, episode *string, alreadyClosed *bool) (SuspensionIntent, error) {
	if closeKind == core.CloseKindRestart {
		return SuspensionIntent{}, errors.New("restart is not a durable close kind")
	}
	sessionID := session.ID
	var readyCopy *core.MoveOperation
	if readyMove != nil {
		copied := *readyMove
		readyCopy = &copied
	}
	allowOwnerClosing := closeKind == core.CloseKindClose
	if consent != nil {
		allowOwnerClosing = !consent.WithoutCheckpoint
	}
	if consent != nil {
		if err := consent.Validate(); err != nil {
			return SuspensionIntent{}, err
		}
	}
	return submitDatabaseWrite("save suspension intent", func(connection *Connection) (SuspensionIntent, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return SuspensionIntent{}, err
		}
		defer tx.Rollback()
		if requireIdleQueues {
			pending, err := hasPendingStartupDeliveryWith(tx, sessionID)
			if err != nil {
				return SuspensionIntent{}, err
			}
			if pending {
				return SuspensionIntent{}, core.InterruptSuspendRefusalf("cannot suspend: session has queued startup prompts; retry later or pass --interrupt")
			}
			undelivered, err := sessionHasUndeliveredMailboxEventsWith(tx, sessionID)
			if err != nil {
				return SuspensionIntent{}, err
			}
			if undelivered {
				return SuspensionIntent{}, core.InterruptSuspendRefusalf("cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt")
			}
		}
		loaded, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil {
			return SuspensionIntent{}, err
		}
		if loaded == nil {
			if episode != nil {
				return SuspensionIntent{}, ErrIdleParkedNotEligible
			}
			return SuspensionIntent{}, fmt.Errorf("unknown session %s", sessionID)
		}
		record := *loaded
		previous := record
		if alreadyClosed != nil {
			var kind *string
			if err := tx.QueryRow("SELECT close_kind FROM sessions WHERE session_id=?1", sessionID).Scan(&kind); err != nil {
				return SuspensionIntent{}, err
			}
			var parsedKind *core.CloseKind
			if kind != nil {
				if value, ok := core.CloseKindFromStored(*kind); ok {
					parsedKind = &value
				}
			}
			var autoFlag bool
			if err := tx.QueryRow(`SELECT COALESCE((SELECT json_extract(record_json,'$.auto_suspended') FROM subagent_sessions WHERE child_session_id=?1),0)`, sessionID).Scan(&autoFlag); err != nil {
				return SuspensionIntent{}, err
			}
			*alreadyClosed = record.State == core.SessionStateStopped && !core.IsAutoSuspendedChild(&record, parsedKind, autoFlag)
		}
		if episode != nil {
			eligible, err := verifyIdleParkedEpisodeWith(tx, sessionID, *episode, nil)
			if err != nil {
				return SuspensionIntent{}, err
			}
			if !eligible {
				return SuspensionIntent{}, ErrIdleParkedNotEligible
			}
			activeMove, err := loadMoveOperationWith(tx, sessionID)
			if err != nil {
				return SuspensionIntent{}, err
			}
			if activeMove != nil && !activeMove.IsResolved() {
				return SuspensionIntent{}, ErrIdleParkedNotEligible
			}
			rows, err := tx.Query(`SELECT s.session_id, s.state FROM environment_bindings owner JOIN environments e ON e.environment_id=owner.environment_id JOIN environment_bindings b ON b.environment_id=e.environment_id JOIN sessions s ON s.session_id=b.session_id WHERE owner.session_id=?1 AND e.owner_session_id=?1 AND e.phase='active' AND b.session_id<>?1`, sessionID)
			if err != nil {
				return SuspensionIntent{}, err
			}
			var borrowers []string
			for rows.Next() {
				var id, state string
				if err := rows.Scan(&id, &state); err != nil {
					rows.Close()
					return SuspensionIntent{}, err
				}
				parsed, ok := core.SessionStateFromStored(state)
				if !ok || parsed.IsActive() {
					rows.Close()
					return SuspensionIntent{}, ErrIdleParkedNotEligible
				}
				borrowers = append(borrowers, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return SuspensionIntent{}, err
			}
			for _, id := range append(borrowers, sessionID) {
				pending, err := hasPendingStartupDeliveryWith(tx, id)
				if err != nil {
					return SuspensionIntent{}, err
				}
				mail, err := sessionHasUndeliveredMailboxEventsWith(tx, id)
				if err != nil {
					return SuspensionIntent{}, err
				}
				if pending || mail {
					return SuspensionIntent{}, ErrIdleParkedNotEligible
				}
			}
			if commit != nil {
				if err := commit(); err != nil {
					return SuspensionIntent{}, err
				}
			}
			if _, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_set(json_remove(record_json, '$.resume_with_parent'), '$.auto_suspended', json('true'), '$.parked_at', ?2) WHERE child_session_id=?1", sessionID, *episode); err != nil {
				return SuspensionIntent{}, err
			}
			allowOwnerClosing = true
		}
		switch record.State {
		case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing:
			record.State = core.SessionStateClosing
			record.LastError = nil
			record.UpdatedAt = core.FormatChronoRFC3339(time.Now())
		case core.SessionStateParked:
			if err := transitionParkedForCloseWith(tx, &record, allowOwnerClosing, commit); err != nil {
				return SuspensionIntent{}, err
			}
		case core.SessionStateProvisioning, core.SessionStateStartupCleanup, core.SessionStateClosing,
			core.SessionStateDestroying, core.SessionStateStopped, core.SessionStateLost,
			core.SessionStateError, core.SessionStateDestroyedWithDataLoss:
			// An Error or Lost source keeps its failure: the close can still
			// roll back to it, and a Destruction failure marks an interrupted
			// destroy that Suspend must not hide.
			if source := record.StateBeforeClose(); source != core.SessionStateError && source != core.SessionStateLost {
				if _, public := record.PublicError(); public {
					record.LastError = nil
				}
			}
		}
		operation, err := loadMoveOperationWith(tx, record.ID)
		if err != nil {
			return SuspensionIntent{}, err
		}
		closedByMove := false
		if operation != nil {
			if operation.IsResolved() {
				if _, err := tx.Exec("UPDATE session_moves SET close_requested_operation_id=NULL WHERE session_id=?1", record.ID); err != nil {
					return SuspensionIntent{}, err
				}
			} else {
				if readyCopy != nil && readyCopy.OperationID == operation.OperationID {
					operation.DestinationTarget = readyCopy.DestinationTarget
					operation.DestinationNativeSessionID = readyCopy.DestinationNativeSessionID
					operation.UpdatedAt = record.UpdatedAt
					if err := saveMoveOperationWith(tx, operation); err != nil {
						return SuspensionIntent{}, err
					}
				}
				// Only this accepted request grants close authority. A Move's
				// cancellation/phase alone never does, even for historical
				// rows.
				if record.State != core.SessionStateDestroying {
					record.State = core.SessionStateClosing
					closedByMove = true
				}
				if _, err := tx.Exec("UPDATE session_moves SET close_requested_operation_id=?2 WHERE session_id=?1 AND operation_id=?2",
					record.ID, operation.OperationID); err != nil {
					return SuspensionIntent{}, err
				}
			}
		}
		if err := validateSessionRecord(&record); err != nil {
			return SuspensionIntent{}, err
		}
		effective := closeKind
		if persistsCloseKind(record.State) {
			if effective, err = combineCloseKind(tx, record.ID, closeKind); err != nil {
				return SuspensionIntent{}, err
			}
		}
		if effective == core.CloseKindClose {
			if err := clearSubagentAutoSuspendAndParkedAt(tx, sessionID); err != nil {
				return SuspensionIntent{}, err
			}
		}
		if resumeWithParent != nil {
			if err := setSubagentResumeWithParentWith(tx, record.ID, *resumeWithParent && effective != core.CloseKindClose); err != nil {
				return SuspensionIntent{}, err
			}
		} else if effective == core.CloseKindClose {
			if err := clearSubagentResumeWithParent(tx, sessionID); err != nil {
				return SuspensionIntent{}, err
			}
		}
		if err := updateLifecycleFields(tx, &record); err != nil {
			return SuspensionIntent{}, err
		}
		if record.State == core.SessionStateClosing || persistsCloseKind(record.State) {
			if err := deleteSessionResumeIntentWith(tx, record.ID, nil); err != nil {
				return SuspensionIntent{}, err
			}
		}
		if persistsCloseKind(record.State) {
			if err := settleRecipientKeep(tx, record.ID); err != nil {
				return SuspensionIntent{}, err
			}
		}
		// A repeated Suspend cannot grant or revoke discard for a stopped
		// target. The lifecycle write already preserved its original decision.
		if record.State != core.SessionStateStopped {
			var stored *closingConsentRecord
			if previous.State == core.SessionStateClosing && record.State == core.SessionStateClosing {
				// The first acceptance owns the origins and cancellation decision.
				stored, err = loadClosingConsentRecordWith(tx, record.ID)
				if err != nil {
					return SuspensionIntent{}, err
				}
			} else if consent != nil {
				stored = &closingConsentRecord{AcceptedOrigins: acceptedOrigins}
			}
			if consent != nil {
				if stored == nil {
					stored = &closingConsentRecord{}
				}
				stored.Consent = consent
			}
			// The first acceptance records where the close came from. A
			// repeat on a Closing row keeps the stored source, and a Move's
			// close has no source to restore.
			if !closedByMove && (previous.State != core.SessionStateParked || record.State == core.SessionStateClosing) {
				stored = withCloseSource(stored, previous.State)
			}
			if err := saveClosingConsentRecord(tx, record.ID, stored); err != nil {
				return SuspensionIntent{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return SuspensionIntent{}, err
		}
		return SuspensionIntent{
			Previous:       previous,
			EnteredClosing: record.State == core.SessionStateClosing && previous.State != core.SessionStateClosing,
		}, nil
	})
}

// transitionParkedForCloseWith moves a parked session to the state a close
// of it starts from. A parked sub-agent without its own environment is
// destroyed, and commit runs first; one that owns its environment is
// closed when allowOwnerClosing and it has a target.
func transitionParkedForCloseWith(tx *Transaction, record *core.SessionRecord, allowOwnerClosing bool, commit func() error) error {
	if record.State != core.SessionStateParked {
		return nil
	}
	var owns bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM environment_bindings b JOIN environments e USING (environment_id) WHERE b.session_id=?1 AND e.owner_session_id=?1)", record.ID).Scan(&owns); err != nil {
		return err
	}
	isSubagent, err := isSubagentWith(tx, record.ID)
	if err != nil {
		return err
	}
	var next *core.SessionState
	switch {
	case !owns && isSubagent:
		if err := commit(); err != nil {
			return err
		}
		destroying := core.SessionStateDestroying
		next = &destroying
	case owns && allowOwnerClosing && record.Target != nil:
		closing := core.SessionStateClosing
		next = &closing
	}
	if next != nil {
		record.State = *next
		record.LastError = nil
		record.UpdatedAt = core.FormatChronoRFC3339(time.Now())
	}
	return nil
}

// RecordPermanentChildCloseIntent records a child's permanent close without
// changing its live lifecycle state.
func RecordPermanentChildCloseIntent(sessionID string) error {
	_, err := RecordPermanentChildCloseIntentWithCommit(sessionID, func() error { return nil })
	return err
}

// RecordPermanentChildCloseIntentWithCommit is RecordPermanentChildCloseIntent
// that runs commit when a parked child is destroyed, and returns the session
// as it was before.
func RecordPermanentChildCloseIntentWithCommit(sessionID string, commit func() error) (core.SessionRecord, error) {
	return submitDatabaseWrite("record permanent child close intent", func(connection *Connection) (core.SessionRecord, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return core.SessionRecord{}, err
		}
		defer tx.Rollback()
		loaded, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil {
			return core.SessionRecord{}, err
		}
		if loaded == nil {
			return core.SessionRecord{}, fmt.Errorf("unknown session %s", sessionID)
		}
		record := *loaded
		previous := record
		wasParked := record.State == core.SessionStateParked
		if err := transitionParkedForCloseWith(tx, &record, true, commit); err != nil {
			return core.SessionRecord{}, err
		}
		if persistsCloseKind(record.State) {
			if _, err := combineCloseKind(tx, sessionID, core.CloseKindClose); err != nil {
				return core.SessionRecord{}, err
			}
		}
		var isChild bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1)", sessionID).Scan(&isChild); err != nil {
			return core.SessionRecord{}, err
		}
		if isChild {
			if err := clearSubagentAutoSuspendAndParkedAt(tx, sessionID); err != nil {
				return core.SessionRecord{}, err
			}
			if err := setSubagentResumeWithParentWith(tx, sessionID, false); err != nil {
				return core.SessionRecord{}, err
			}
		}
		if wasParked {
			if err := updateLifecycleFields(tx, &record); err != nil {
				return core.SessionRecord{}, err
			}
			if record.State == core.SessionStateClosing {
				stored, err := loadClosingConsentRecordWith(tx, sessionID)
				if err != nil {
					return core.SessionRecord{}, err
				}
				if err := saveClosingConsentRecord(tx, sessionID, withCloseSource(stored, core.SessionStateParked)); err != nil {
					return core.SessionRecord{}, err
				}
			}
		} else {
			if err := pruneChildMailboxAfterStateWith(tx, &record); err != nil {
				return core.SessionRecord{}, err
			}
		}
		if err := settleRecipientKeep(tx, sessionID); err != nil {
			return core.SessionRecord{}, err
		}
		if err := tx.Commit(); err != nil {
			return core.SessionRecord{}, err
		}
		return previous, nil
	})
}

func saveClosingConsentRecord(q Queryer, id string, stored *closingConsentRecord) error {
	var value any
	if stored != nil {
		encoded, err := databaseMarshalJSON(stored)
		if err != nil {
			return err
		}
		value = string(encoded)
	}
	_, err := q.Exec("UPDATE sessions SET closing_consent = ?2 WHERE session_id = ?1", id, value)
	return err
}

// RecordClosingCancelRequested persists a rollback request while the caller
// still owns this close. Ownership excludes a later close on the same target
// and checkpoint, which the session row alone cannot distinguish.
func RecordClosingCancelRequested(accepted *core.SessionRecord) error {
	_, _, err := RecordClosingRollback(accepted, "")
	return err
}

type rollbackResult struct {
	reason string
	owned  bool
}

// Compare archive paths as stored. Loading expands a bare name under the
// sessions root while the admitted controller may still hold the bare name.
func sameRollbackSource(current, expected *core.SessionRecord) bool {
	if !reflect.DeepEqual(current.Target, expected.Target) {
		return false
	}
	if current.Checkpoint == nil || expected.Checkpoint == nil {
		return current.Checkpoint == expected.Checkpoint
	}
	a, b := *current.Checkpoint, *expected.Checkpoint
	root := configuredSessionsRoot()
	a.ArchivePath = encodeCheckpointArchivePath(a.ArchivePath, root)
	b.ArchivePath = encodeCheckpointArchivePath(b.ArchivePath, root)
	return a == b
}

func RecordClosingRollback(accepted *core.SessionRecord, reason string) (string, bool, error) {
	result, err := submitDatabaseWrite("record closing cancellation", func(connection *Connection) (rollbackResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return rollbackResult{}, err
		}
		defer tx.Rollback()
		current, err := loadSessionWith(tx, accepted.ID, configuredSessionsRoot())
		if err != nil || current == nil || current.State != core.SessionStateClosing {
			return rollbackResult{}, err
		}
		if !sameRollbackSource(current, accepted) {
			return rollbackResult{}, nil
		}
		stored, err := loadClosingConsentRecordWith(tx, accepted.ID)
		if err != nil {
			return rollbackResult{}, err
		}
		if stored == nil {
			stored = &closingConsentRecord{}
		}
		if stored.CancelRequested && stored.RollbackReason != "" {
			return rollbackResult{stored.RollbackReason, true}, nil
		}
		stored.CancelRequested = true
		if stored.RollbackReason == "" {
			stored.RollbackReason = reason
		}
		if err := saveClosingConsentRecord(tx, accepted.ID, stored); err != nil {
			return rollbackResult{}, err
		}
		return rollbackResult{stored.RollbackReason, true}, tx.Commit()
	})
	return result.reason, result.owned, err
}

// LoadClosingCancelRequested reports whether recovery must roll back the close.
func LoadClosingCancelRequested(sessionID string) (bool, error) {
	cancel, _, err := LoadClosingRollback(sessionID)
	return cancel, err
}

func LoadClosingRollback(sessionID string) (bool, string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, "", err
	}
	defer connection.Close()
	record, err := loadClosingConsentRecordWith(connection, sessionID)
	if record == nil {
		return false, "", err
	}
	return record.CancelRequested, record.RollbackReason, err
}

// loadClosingConsentRecordWith reads sessions.closing_consent; nil when the
// session or its consent is absent.
func loadClosingConsentRecordWith(q Queryer, sessionID string) (*closingConsentRecord, error) {
	var raw *string
	err := q.QueryRow("SELECT closing_consent FROM sessions WHERE session_id=?1", sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := decodeClosingConsent(*raw)
	if err != nil {
		return nil, fmt.Errorf("decode sessions.closing_consent: %w", err)
	}
	return &record, nil
}

// LoadClosingConsent reads the accepted suspend consent, including explicit
// discard retained until deferred cleanup releases a stopped target.
func LoadClosingConsent(sessionID string) (*core.SuspendConsent, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	record, err := loadClosingConsentRecordWith(connection, sessionID)
	if err != nil || record == nil {
		return nil, err
	}
	return record.Consent, nil
}

// LoadClosingAcceptedOrigins reads the origins the capture accepted for a
// session currently in Closing.
func LoadClosingAcceptedOrigins(sessionID string) (map[string]core.AcceptedOrigin, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	record, err := loadClosingConsentRecordWith(connection, sessionID)
	if err != nil {
		return nil, err
	}
	if record == nil || record.AcceptedOrigins == nil {
		return map[string]core.AcceptedOrigin{}, nil
	}
	return record.AcceptedOrigins, nil
}

// RecordClosingAcceptedOriginsIfUnset records observed as the origins of a
// Closing session's accepted Suspend when that acceptance recorded none, and
// returns the origins the session now has. The first origins recorded stay.
// A session with no stored consent, or not Closing, records nothing and
// returns none.
func RecordClosingAcceptedOriginsIfUnset(sessionID string, observed map[string]core.AcceptedOrigin) (map[string]core.AcceptedOrigin, error) {
	return submitDatabaseWrite("record closing accepted origins", func(connection *Connection) (map[string]core.AcceptedOrigin, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var state string
		err = tx.QueryRow("SELECT state FROM sessions WHERE session_id=?1", sessionID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return map[string]core.AcceptedOrigin{}, nil
		}
		if err != nil {
			return nil, err
		}
		stored, err := loadClosingConsentRecordWith(tx, sessionID)
		if err != nil {
			return nil, err
		}
		if stored == nil || stored.Consent == nil || state != core.SessionStateClosing.AsStr() {
			return map[string]core.AcceptedOrigin{}, nil
		}
		if len(stored.AcceptedOrigins) != 0 {
			return stored.AcceptedOrigins, nil
		}
		stored.AcceptedOrigins = observed
		if err := saveClosingConsentRecord(tx, sessionID, stored); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return observed, nil
	})
}

// RollbackSuspensionAcceptance undoes acceptance that failed before the
// target stop was accepted.
func RollbackSuspensionAcceptance(previous *core.SessionRecord, parent bool) error {
	previousCopy := *previous
	_, err := submitDatabaseWrite("rollback suspension acceptance", func(connection *Connection) (unitResult, error) {
		if err := validateSessionRecord(&previousCopy); err != nil {
			return unitResult{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		var state string
		if err := tx.QueryRow("SELECT state FROM sessions WHERE session_id=?1", previousCopy.ID).Scan(&state); err != nil {
			return unitResult{}, err
		}
		if state != "closing" {
			return unitResult{}, errors.New("suspension no longer owns the session")
		}
		if err := updateLifecycleFields(tx, &previousCopy); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE sessions SET close_kind=NULL WHERE session_id=?1", previousCopy.ID); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE session_moves SET close_requested_operation_id=NULL WHERE session_id=?1", previousCopy.ID); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.auto_suspended') WHERE child_session_id=?1", previousCopy.ID); err != nil {
			return unitResult{}, err
		}
		if parent {
			changed, err := changedRows(tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.resume_with_parent') WHERE child_session_id=?1", previousCopy.ID))
			if err != nil {
				return unitResult{}, err
			}
			if changed != 1 {
				return unitResult{}, fmt.Errorf("unknown sub-agent session %s", previousCopy.ID)
			}
		}
		if err := settleRecipientKeep(tx, previousCopy.ID); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

func SaveFailedClose(session *core.SessionRecord, preserveCloseIntent bool) (core.SessionRecord, error) {
	sessionCopy := *session
	return submitDatabaseWrite("save failed close", func(connection *Connection) (core.SessionRecord, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return core.SessionRecord{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return core.SessionRecord{}, err
		}
		defer tx.Rollback()
		var current string
		if err := tx.QueryRow("SELECT state FROM sessions WHERE session_id=?1", sessionCopy.ID).Scan(&current); err != nil {
			return core.SessionRecord{}, err
		}
		sessionCopy.State = storedSessionState(current)
		if !preserveCloseIntent {
			operation, err := loadMoveOperationWith(tx, sessionCopy.ID)
			if err != nil {
				return core.SessionRecord{}, err
			}
			var rowID string
			var closeID *string
			err = tx.QueryRow("SELECT operation_id, close_requested_operation_id FROM session_moves WHERE session_id=?1", sessionCopy.ID).Scan(&rowID, &closeID)
			closeIntent := true
			if errors.Is(err, sql.ErrNoRows) {
				closeIntent = false
			} else if err != nil {
				return core.SessionRecord{}, err
			}
			acceptedMoveClose := operation != nil && !operation.IsResolved() && closeIntent &&
				exactMoveCloseIntent(operation.OperationID, rowID, closeID)
			unresolvedMove := operation != nil && !operation.IsResolved()
			if (sessionCopy.State == core.SessionStateClosing && (!unresolvedMove || acceptedMoveClose)) ||
				(sessionCopy.State == core.SessionStateProvisioning && acceptedMoveClose) {
				sessionCopy.State = core.SessionStateError
			}
		}
		if err := updateLifecycleFields(tx, &sessionCopy); err != nil {
			return core.SessionRecord{}, err
		}
		if sessionCopy.State == core.SessionStateError {
			if _, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.auto_suspended') WHERE child_session_id=?1", sessionCopy.ID); err != nil {
				return core.SessionRecord{}, err
			}
		}
		// Verified teardown and an accepted worker stop both remain owned
		// until cleanup or stop observation settles them.
		if !preserveCloseIntent && sessionCopy.State != core.SessionStateDestroying {
			if _, err := tx.Exec("UPDATE session_moves SET close_requested_operation_id=NULL WHERE session_id=?1", sessionCopy.ID); err != nil {
				return core.SessionRecord{}, err
			}
		}
		if err := settleRecipientKeep(tx, sessionCopy.ID); err != nil {
			return core.SessionRecord{}, err
		}
		if err := tx.Commit(); err != nil {
			return core.SessionRecord{}, err
		}
		return sessionCopy, nil
	})
}

// PromoteDurableCloseKindIfClosing permanently closes a session if it is
// already stopped or destroying. It is whether the session was promoted.
func PromoteDurableCloseKindIfClosing(sessionID string) (bool, error) {
	return submitDatabaseWrite("mark permanent close", func(connection *Connection) (bool, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		changed, err := changedRows(tx.Exec("UPDATE sessions SET close_kind='close' WHERE session_id=?1 AND state IN ('destroying','stopped')", sessionID))
		if err != nil {
			return false, err
		}
		if changed == 1 {
			if err := settleRecipientKeep(tx, sessionID); err != nil {
				return false, err
			}
			if _, err := tx.Exec(`UPDATE subagent_sessions
                     SET record_json = json_remove(record_json, '$.resume_with_parent', '$.auto_suspended', '$.parked_at')
                     WHERE child_session_id = ?1`, sessionID); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return changed == 1, nil
	})
}

// PromoteDurableCloseKind permanently closes a session whose lifecycle
// admission has succeeded.
func PromoteDurableCloseKind(sessionID string) error {
	promoted, err := PromoteDurableCloseKindIfClosing(sessionID)
	if err != nil {
		return err
	}
	if !promoted {
		return fmt.Errorf("session %s is not destroying or stopped", sessionID)
	}
	return nil
}

func combineCloseKind(tx Queryer, sessionID string, requested core.CloseKind) (core.CloseKind, error) {
	var stored *string
	if err := tx.QueryRow("SELECT close_kind FROM sessions WHERE session_id=?1", sessionID).Scan(&stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("unknown session %s", sessionID)
		}
		return "", err
	}
	var existing *core.CloseKind
	if stored != nil {
		value, ok := core.CloseKindFromStored(*stored)
		if !ok {
			return "", errors.New("invalid stored close kind")
		}
		existing = &value
	}
	kind := core.RequestCloseKind(existing, requested)
	if _, err := tx.Exec("UPDATE sessions SET close_kind=?2 WHERE session_id=?1", sessionID, kind.AsStr()); err != nil {
		return "", err
	}
	return kind, nil
}

func clearSubagentResumeWithParent(tx Queryer, sessionID string) error {
	_, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.resume_with_parent', '$.auto_suspended', '$.parked_at') WHERE child_session_id=?1", sessionID)
	return err
}

func settleCloseKind(tx Queryer, sessionID string) error {
	var stored *string
	if err := tx.QueryRow("SELECT close_kind FROM sessions WHERE session_id=?1", sessionID).Scan(&stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unknown session %s", sessionID)
		}
		return err
	}
	if stored != nil {
		kind, ok := core.CloseKindFromStored(*stored)
		if !ok {
			return errors.New("invalid stored close kind")
		}
		if kind == core.CloseKindClose {
			return clearSubagentResumeWithParent(tx, sessionID)
		}
		return nil
	}
	var child, resume, auto bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1), COALESCE((SELECT json_extract(record_json,'$.resume_with_parent') FROM subagent_sessions WHERE child_session_id=?1),0), COALESCE((SELECT json_extract(record_json,'$.auto_suspended') FROM subagent_sessions WHERE child_session_id=?1),0)`, sessionID).Scan(&child, &resume, &auto); err != nil {
		return err
	}
	kind, permanent := core.RecoverySubagentCloseKind(nil, child, resume, auto)
	if permanent {
		if err := clearSubagentResumeWithParent(tx, sessionID); err != nil {
			return err
		}
	}
	_, err := combineCloseKind(tx, sessionID, kind)
	return err
}

func settleCloseKindWith(tx Queryer, sessionID string, kind *core.CloseKind) error {
	if kind == nil {
		return settleCloseKind(tx, sessionID)
	}
	if *kind == core.CloseKindRestart {
		return errors.New("restart is not a durable close kind")
	}
	combined, err := combineCloseKind(tx, sessionID, *kind)
	if err != nil {
		return err
	}
	if combined == core.CloseKindClose {
		return clearSubagentResumeWithParent(tx, sessionID)
	}
	return nil
}

// SaveClosedSession: a verified close of a restored destination also ends
// its cancelled Move. Check the old placement before publishing the terminal
// lifecycle state.
func SaveClosedSession(session *core.SessionRecord) error {
	return RecoveryRetirement{}.saveClosedSessionWith(session, true, nil)
}

// SaveClosedSessionWithCloseKind is SaveClosedSession that also records the
// close intent.
func SaveClosedSessionWithCloseKind(session *core.SessionRecord, kind core.CloseKind) error {
	return RecoveryRetirement{}.saveClosedSessionWith(session, true, &kind)
}

func SaveTemporaryClose(session *core.SessionRecord) error {
	suspend := core.CloseKindSuspend
	return RecoveryRetirement{}.saveClosedSessionWith(session, false, &suspend)
}

// SaveSelectedClose commits a verified close. A positive pin may retire
// only the explicitly supplied archive, never the mirror being sealed.
func (r RecoveryRetirement) SaveSelectedClose(session *core.SessionRecord, suspended bool, kind core.CloseKind) error {
	return r.saveClosedSessionWith(session, suspended, &kind)
}

func (r RecoveryRetirement) saveClosedSessionWith(session *core.SessionRecord, suspended bool, closeKind *core.CloseKind) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save closed session", func(connection *Connection) (unitResult, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return unitResult{}, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		var readyMove *core.MoveOperation
		if sessionCopy.State == core.SessionStateStopped {
			operation, err := loadMoveOperationWith(tx, sessionCopy.ID)
			if err != nil {
				return unitResult{}, err
			}
			if operation != nil && operation.Phase == core.MovePhaseCancelled && !operation.QueueAdmissionStarted &&
				operation.DestinationTarget != nil {
				readyMove = operation
			}
		}
		if readyMove != nil {
			id := sessionCopy.ID
			targets, err := readTargets(tx, &id)
			if err != nil {
				return unitResult{}, err
			}
			matched := false
			for _, target := range targets {
				if targetLocatorsEqual(target, readyMove.DestinationTarget) {
					matched = true
					break
				}
			}
			if matched {
				if err := resolveCancelledMoveForCloseWith(tx, sessionCopy.ID, readyMove.OperationID, sessionCopy.UpdatedAt); err != nil {
					return unitResult{}, err
				}
			}
		}
		if sessionCopy.State == core.SessionStateStopped {
			var generation int64
			err := tx.QueryRow("SELECT generation FROM session_suspend_generations WHERE session_id=?1", sessionCopy.ID).Scan(&generation)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return unitResult{}, err
			}
			// Older daemons could persist zero before publishing. It is not a
			// generation to seal; recovery verifies a new capture or archive.
			if err == nil && generation > 0 {
				sealed, err := SealPublishedGeneration(tx, sessionCopy.ID, generation)
				if err != nil {
					return unitResult{}, err
				}
				if !sealed {
					return unitResult{}, errors.New("suspend generation is no longer published")
				}
				if r.Archive != nil {
					var published string
					if err := tx.QueryRow("SELECT published_at FROM session_mirrors WHERE session_id=?1", sessionCopy.ID).Scan(&published); err != nil {
						return unitResult{}, err
					}
					r.retiredArchive, err = retireArchive(tx, sessionCopy.ID, r.Archive, published)
					if err != nil {
						return unitResult{}, err
					}
				}
			}
			if suspended {
				if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", sessionCopy.ID); err != nil {
					return unitResult{}, err
				}
			}
		}
		if persistsCloseKind(sessionCopy.State) {
			if err := settleCloseKindWith(tx, sessionCopy.ID, closeKind); err != nil {
				return unitResult{}, err
			}
		}
		if err := updateLifecycleFields(tx, &sessionCopy); err != nil {
			return unitResult{}, err
		}
		if err := settleRecipientKeep(tx, sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		if sessionCopy.State == core.SessionStateStopped {
			if _, err := tx.Exec("UPDATE session_moves SET close_requested_operation_id=NULL WHERE session_id=?1", sessionCopy.ID); err != nil {
				return unitResult{}, err
			}
		}
		if !suspended && sessionCopy.State == core.SessionStateStopped {
			if err := PreserveOpenWorkCompleteOnTemporaryStopInTx(tx, sessionCopy.ID, core.EpochMillis()); err != nil {
				return unitResult{}, err
			}
		}
		var purged []string
		if suspended && sessionCopy.State == core.SessionStateStopped {
			if _, _, err := DiscardSessionDecisionsInTx(tx, sessionCopy.ID, core.EpochMillis()); err != nil {
				return unitResult{}, err
			}
			if err := retireSessionKeepS3InTx(tx, sessionCopy.ID); err != nil {
				return unitResult{}, err
			}
			if purged, err = purgeBorrowedDescendantsInTx(tx, sessionCopy.ID, nil); err != nil {
				return unitResult{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return unitResult{}, err
		}
		unlinkDeletedSessions(DatabasePath(), purged)
		return unitResult{}, nil
	})
	return r.finish(sessionCopy.ID, err)
}

// SaveSuspendedSession settles an explicit suspend without a fresh
// checkpoint.
func SaveSuspendedSession(session *core.SessionRecord) error {
	return saveSuspendedSessionWith(session, nil)
}

// SaveSuspendedSessionWithCloseKind is SaveSuspendedSession that also records
// the close intent.
func SaveSuspendedSessionWithCloseKind(session *core.SessionRecord, kind core.CloseKind) error {
	return saveSuspendedSessionWith(session, &kind)
}

func saveSuspendedSessionWith(session *core.SessionRecord, closeKind *core.CloseKind) error {
	if err := validateSessionRecord(session); err != nil {
		return err
	}
	if session.State != core.SessionStateStopped {
		return errors.New("suspend has not settled")
	}
	sessionCopy := *session
	_, err := submitDatabaseWrite("settle suspend", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := settleCloseKindWith(tx, sessionCopy.ID, closeKind); err != nil {
			return unitResult{}, err
		}
		// Only the accepted Suspend can authorize deferred discard. A forced
		// stop can skip verification without the person confirming discard.
		confirmedDiscard := false
		if (closeKind == nil || *closeKind == core.CloseKindSuspend) && sessionCopy.Target != nil {
			stored, err := loadClosingConsentRecordWith(tx, sessionCopy.ID)
			if err != nil {
				return unitResult{}, err
			}
			confirmedDiscard = stored != nil && !stored.CancelRequested && stored.Consent.ConfirmsWorkspaceDiscard()
		}
		if err := updateLifecycleFieldsWithDiscard(tx, &sessionCopy, confirmedDiscard); err != nil {
			return unitResult{}, err
		}
		if err := settleRecipientKeep(tx, sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		if _, _, err := DiscardSessionDecisionsInTx(tx, sessionCopy.ID, core.EpochMillis()); err != nil {
			return unitResult{}, err
		}
		if err := retireSessionKeepS3InTx(tx, sessionCopy.ID); err != nil {
			return unitResult{}, err
		}
		purged, err := purgeBorrowedDescendantsInTx(tx, sessionCopy.ID, nil)
		if err != nil {
			return unitResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return unitResult{}, err
		}
		unlinkDeletedSessions(DatabasePath(), purged)
		return unitResult{}, nil
	})
	return err
}

// SettleStoppedSuspend: an already-stopped parent needs no record rewrite.
// In particular, deferred cleanup can update its locator independently.
func SettleStoppedSuspend(sessionID string) error {
	_, err := submitDatabaseWrite("settle already-stopped suspend", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		var stopped bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1 AND state='stopped')", sessionID).Scan(&stopped); err != nil {
			return unitResult{}, err
		}
		if !stopped {
			return unitResult{}, errors.New("suspend no longer names a stopped session")
		}
		if _, _, err := DiscardSessionDecisionsInTx(tx, sessionID, core.EpochMillis()); err != nil {
			return unitResult{}, err
		}
		if err := retireSessionKeepS3InTx(tx, sessionID); err != nil {
			return unitResult{}, err
		}
		purged, err := purgeBorrowedDescendantsInTx(tx, sessionID, nil)
		if err != nil {
			return unitResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return unitResult{}, err
		}
		unlinkDeletedSessions(DatabasePath(), purged)
		return unitResult{}, nil
	})
	return err
}

// ClearRecordedLifecycleFailure clears exactly the failure observed at turn
// start. The writer owns the comparison and update together so a concurrent
// lifecycle result survives.
func ClearRecordedLifecycleFailure(previous *core.SessionRecord, updatedAt string) (bool, error) {
	if _, ok := previous.PublicError(); !ok {
		return false, nil
	}
	sessionID, lastError := previous.ID, previous.LastError
	return submitDatabaseWrite("clear_recorded_lifecycle_failure", func(connection *Connection) (bool, error) {
		changed, err := changedRows(connection.Exec(`UPDATE sessions SET last_error = NULL, updated_at = ?3
             WHERE session_id = ?1 AND last_error = ?2`, sessionID, lastError, updatedAt))
		return changed == 1, err
	})
}

// ReplaceCheckpointArchiveIfCurrent points one checkpoint row at a
// replacement archive when it still names expectedArchivePath and
// expectedSha256.
//
// The update changes only archive_path and sha256, in one immediate
// transaction. created_at and event_frontier stay as they are. A missing row
// or a row that no longer matches returns false so a concurrent checkpoint
// write is left alone. An illegal digest is an error from the table's check
// constraint.
func ReplaceCheckpointArchiveIfCurrent(sessionID string, expectedArchivePath string, expectedSha256 string, replacement *core.CheckpointMetadata) (bool, error) {
	replacementCopy := *replacement
	return submitDatabaseWrite("replace_checkpoint_archive_if_current", func(connection *Connection) (bool, error) {
		return replaceCheckpointArchiveIfCurrentOn(connection, sessionID, expectedArchivePath, expectedSha256, &replacementCopy, configuredSessionsRoot())
	})
}

func replaceCheckpointArchiveIfCurrentOn(connection *Connection, sessionID string, expectedArchivePath string, expectedSha256 string, replacement *core.CheckpointMetadata, sessionsRoot string) (bool, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Every managed row is stored relative, and callers hold decoded paths.
	expectedArchive := checkpointArchiveBlob(expectedArchivePath, sessionsRoot)
	archivePath := checkpointArchiveBlob(replacement.ArchivePath, sessionsRoot)
	changed, err := changedRows(tx.Exec(`UPDATE session_checkpoints
             SET archive_path = ?3, sha256 = ?4
             WHERE session_id = ?1 AND archive_path = ?2 AND sha256 = ?5`,
		sessionID, expectedArchive, archivePath, replacement.Sha256, expectedSha256))
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed == 1, nil
}

func SaveCheckpointedSession(session *core.SessionRecord) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save_checkpointed_session", func(*Connection) (unitResult, error) {
		return unitResult{}, saveCheckpointedSessionTo(DatabasePath(), &sessionCopy)
	})
	return err
}

// RecoverInterruptedCheckpointingSessions recovers lifecycle rows stranded
// by a process exit during checkpoint creation. This must be called once by
// the top-level controller process while it owns the controller-store guard,
// not by per-operation reloads.
func RecoverInterruptedCheckpointingSessions(updatedAt string) (int, error) {
	return submitDatabaseWrite("recover_interrupted_checkpointing_sessions", func(*Connection) (int, error) {
		return recoverInterruptedCheckpointingSessionsTo(DatabasePath(), updatedAt)
	})
}

// SetSessionTitleOverride changes only the user-owned display name. This
// avoids writing a stale SessionRecord over independently committed
// checkpoint or relay metadata.
func SetSessionTitleOverride(sessionID string, title string, updatedAt string) error {
	_, err := submitDatabaseWrite("set_session_title_override", func(*Connection) (unitResult, error) {
		return unitResult{}, setSessionTitleOverrideTo(DatabasePath(), sessionID, title, updatedAt)
	})
	return err
}

// RenameProfileReferences rewrites a configured profile id in every
// persisted session and recorded turn in one SQLite transaction.
// Configuration is stored separately, so the controller owns coordinating
// this update with the matching config-map rename.
func RenameProfileReferences(oldID string, newID string) (int, error) {
	return submitDatabaseWrite("rename_profile_references", func(*Connection) (int, error) {
		return renameProfileReferencesAt(DatabasePath(), oldID, newID)
	})
}

func renameProfileReferencesAt(path string, oldID string, newID string) (int, error) {
	if oldID == "" || newID == "" {
		return 0, errors.New("profile ids cannot use the reserved legacy preference key")
	}
	if oldID == newID {
		return 0, nil
	}
	connection, err := open(path)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	changed, err := changedRows(tx.Exec("UPDATE sessions SET last_profile = ?2 WHERE last_profile = ?1", oldID, newID))
	if err != nil {
		return 0, err
	}
	for _, statement := range []string{
		"UPDATE session_contexts SET profile_id = ?2 WHERE profile_id = ?1",
		"UPDATE session_turn_selections SET profile = ?2 WHERE profile = ?1",
		"UPDATE session_mirror_captures SET profile_id = ?2 WHERE profile_id = ?1",
		renameParkedSourceSQL("last_profile"),
		// The source wins on a rename. A retry after commit finds no source
		// row.
		`INSERT INTO subagent_preference(profile_id, policy)
         SELECT ?2, policy FROM subagent_preference WHERE profile_id = ?1
         ON CONFLICT(profile_id) DO UPDATE SET policy = excluded.policy`,
	} {
		if _, err := tx.Exec(statement, oldID, newID); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec("DELETE FROM subagent_preference WHERE profile_id = ?1", oldID); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(`INSERT OR IGNORE INTO quota_preferred_profiles(profile_id)
         SELECT ?2 FROM quota_preferred_profiles WHERE profile_id = ?1`, oldID, newID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec("DELETE FROM quota_preferred_profiles WHERE profile_id = ?1", oldID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(changed), nil
}

// RenameTargetReferences rewrites a configured target id in every persisted
// session in one SQLite transaction.
func RenameTargetReferences(oldID string, newID string) (int, error) {
	return renameSessionReference("target_template_id", oldID, newID)
}

func renameSessionReference(column string, oldID string, newID string) (int, error) {
	if column != "target_template_id" {
		return 0, errors.New("unsupported session reference column")
	}
	return submitDatabaseWrite("rename_session_reference", func(*Connection) (int, error) {
		return renameSessionReferenceAt(DatabasePath(), column, oldID, newID)
	})
}

func renameSessionReferenceAt(path string, column string, oldID string, newID string) (int, error) {
	connection, err := open(path)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	changed, err := changedRows(tx.Exec(fmt.Sprintf("UPDATE sessions SET %s = ?2 WHERE %s = ?1", column, column), oldID, newID))
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(renameParkedSourceSQL(column), oldID, newID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(changed), nil
}

// SetSessionArchived changes only whether the resume dialog hides this
// session. Archiving is a display choice, so it has its own writer and never
// rewrites lifecycle, checkpoint, or title columns another task owns.
func SetSessionArchived(sessionID string, archived bool) error {
	_, err := submitDatabaseWrite("set_session_archived", func(*Connection) (unitResult, error) {
		return unitResult{}, setSessionArchivedTo(DatabasePath(), sessionID, archived)
	})
	return err
}

// MarkSessionTargetMissing records that the managed target of an otherwise
// live session is definitively gone. A verified checkpoint keeps the session
// recoverable as an error on the dashboard; without one, the session is
// lost. The state predicate keeps a late poll result from overwriting a
// concurrent lifecycle transition. The bool is false when nothing changed.
func MarkSessionTargetMissing(sessionID string, detail string, updatedAt string) (core.SessionState, bool, error) {
	return submitTargetMissing("mark_session_target_missing", sessionID, detail, updatedAt, nil, "", core.SessionFailureTargetMissing)
}

// MarkSessionTargetMissingIfCurrent records a definitive worker failure only
// while the observed session record is still current. A delayed background
// write must not invalidate a resume.
func MarkSessionTargetMissingIfCurrent(sessionID string, detail string, updatedAt string, observedUpdatedAt string) (core.SessionState, bool, error) {
	return submitTargetMissing("mark_session_target_missing_if_current", sessionID, detail, updatedAt, &observedUpdatedAt, "", core.SessionFailureTargetMissing)
}

// WorkspaceRecovery is what can bring back a missing working directory.
type WorkspaceRecovery int

const (
	WorkspaceUnrecoverable WorkspaceRecovery = iota
	WorkspaceFromCopy
	WorkspaceAttached
	WorkspaceBorrowed
)

// MarkSessionWorkspaceMissingIfCurrent chooses Error or Lost and words the
// notice in one transaction, even if a mirror appeared after observation.
func MarkSessionWorkspaceMissingIfCurrent(sessionID string, detailFor func(WorkspaceRecovery) string, updatedAt, observedUpdatedAt string) (core.SessionState, string, bool, error) {
	type marked struct {
		state  core.SessionState
		detail string
		ok     bool
	}
	result, err := submitDatabaseWrite("mark_session_workspace_missing_if_current", func(connection *Connection) (marked, error) {
		state, detail, ok, err := markSessionWorkspaceMissingWith(connection, sessionID, detailFor, updatedAt, &observedUpdatedAt)
		return marked{state, detail, ok}, err
	})
	return result.state, result.detail, result.ok, err
}

// MarkParkedTargetMissingIfCurrent is MarkSessionTargetMissingIfCurrent for a
// parked session. Only its wake, which looked for the target, calls this.
func MarkParkedTargetMissingIfCurrent(sessionID, detail, updatedAt, observedUpdatedAt string) (core.SessionState, bool, error) {
	return submitTargetMissing("mark_parked_target_missing", sessionID, detail, updatedAt, &observedUpdatedAt, core.SessionStateParked, core.SessionFailureTargetMissing)
}

// MarkRemovedHostSessionMissingIfCurrent retires a session whose host left the
// configuration, as core.RemovedHostOutcome decides. Only the removed-host
// watcher calls this, under the configuration lock.
func MarkRemovedHostSessionMissingIfCurrent(sessionID, detail, updatedAt, observedUpdatedAt string) (core.SessionState, bool, error) {
	return submitMarkedTarget("mark_removed_host_session_missing", func(connection *Connection) (core.SessionState, bool, error) {
		return markSessionMissingWith(connection, sessionID, detail, updatedAt, &observedUpdatedAt, core.SessionFailureHostRemoved, core.RemovedHostOutcome, false)
	})
}

// MarkResumeTargetMissingIfCurrent also permits reconfirming an Error
// placement during explicit Resume under the configuration lock.
func MarkResumeTargetMissingIfCurrent(session *core.SessionRecord, detail, updatedAt string, kind core.SessionFailureKind) (core.SessionState, bool, error) {
	var extraState core.SessionState
	if session.State == core.SessionStateError {
		extraState = core.SessionStateError
	}
	return submitTargetMissing("mark_resume_target_missing_if_current", session.ID, detail, updatedAt, &session.UpdatedAt, extraState, kind)
}

// MarkErrorTargetMissingIfCurrent records that the managed target of a
// session that had already failed was looked for and not found, while the
// observed record is still current. It records only the placement loss, once:
// the session keeps its state, its failure, its target and every recovery
// copy, so Resume can still repair what survives. The bool is false when
// nothing changed.
func MarkErrorTargetMissingIfCurrent(sessionID, updatedAt, observedUpdatedAt string) (bool, error) {
	_, changed, err := submitMarkedTarget("mark_error_target_missing", func(connection *Connection) (core.SessionState, bool, error) {
		return markErrorTargetMissingWith(connection, sessionID, updatedAt, observedUpdatedAt)
	})
	return changed, err
}

func markErrorTargetMissingWith(connection *Connection, sessionID, updatedAt, observedUpdatedAt string) (core.SessionState, bool, error) {
	return markSessionMissingWith(connection, sessionID, "", updatedAt, &observedUpdatedAt, core.SessionFailureTargetMissing,
		func(state core.SessionState, _, _ bool) (core.SessionState, bool) {
			return state, state == core.SessionStateError
		}, true)
}

func submitTargetMissing(label, sessionID, detail, updatedAt string, observedUpdatedAt *string, extraState core.SessionState, kind core.SessionFailureKind) (core.SessionState, bool, error) {
	return submitMarkedTarget(label, func(connection *Connection) (core.SessionState, bool, error) {
		return markSessionTargetMissingWith(connection, sessionID, detail, updatedAt, observedUpdatedAt, extraState, kind)
	})
}

func submitMarkedTarget(label string, mark func(*Connection) (core.SessionState, bool, error)) (core.SessionState, bool, error) {
	type marked struct {
		state core.SessionState
		ok    bool
	}
	result, err := submitDatabaseWrite(label, func(connection *Connection) (marked, error) {
		state, ok, err := mark(connection)
		return marked{state, ok}, err
	})
	return result.state, result.ok, err
}

// markSessionTargetMissingWith records a target that was looked for and not
// found. Only explicit resume and a wake admit an extra state.
func markSessionTargetMissingWith(connection *Connection, sessionID, detail, updatedAt string, observedUpdatedAt *string, extraState core.SessionState, kind core.SessionFailureKind) (core.SessionState, bool, error) {
	return markSessionMissingWith(connection, sessionID, detail, updatedAt, observedUpdatedAt, kind, targetMissingOutcome(extraState), false)
}

// targetMissingOutcome keeps a recoverable session as Error. A parked
// sub-agent already reported its finish, so it is Lost either way.
func targetMissingOutcome(extraState core.SessionState) func(state core.SessionState, isSubagent, canRecover bool) (core.SessionState, bool) {
	return func(state core.SessionState, isSubagent, canRecover bool) (core.SessionState, bool) {
		switch {
		case state != core.SessionStateRunning && state != core.SessionStateDisconnected && state != extraState:
			return "", false
		case canRecover && (state != core.SessionStateParked || !isSubagent):
			return core.SessionStateError, true
		}
		return core.SessionStateLost, true
	}
}

// An attached directory belongs to the user and a borrowed one to its
// parent. Either can return independently of this session's recovery copy.
func workspaceRecovery(sessionID string, owner *string, attached, hasCopy bool) WorkspaceRecovery {
	switch {
	case !core.RestoresFromRecoveryCopy(sessionID, owner):
		return WorkspaceBorrowed
	case attached:
		return WorkspaceAttached
	case hasCopy:
		return WorkspaceFromCopy
	default:
		return WorkspaceUnrecoverable
	}
}

// FailParkedMoveForMissingContainer keeps the destination settings in Error
// when the container that held both sides of an in-place Move is gone.
func FailParkedMoveForMissingContainer(ctx context.Context, sessionID string, target core.TargetLocator, observedUpdatedAt string) (bool, error) {
	if _, err := Require(ctx, sessionID); err != nil {
		return false, err
	}
	if target == nil || !target.OwnsContainer() {
		return false, nil
	}
	_, changed, err := submitMarkedTarget("fail_parked_move_for_missing_container", func(connection *Connection) (core.SessionState, bool, error) {
		state, _, ok, err := markSessionMissingWordedWith(connection, sessionID, core.ParkedMoveContainerMissingRefusal().Error(), nil, core.FormatChronoRFC3339(time.Now()), &observedUpdatedAt, core.SessionFailureTargetMissing,
			func(state core.SessionState, _, _ bool) (core.SessionState, bool) {
				return core.SessionStateError, state == core.SessionStateRunning
			}, false, target)
		return state, ok, err
	})
	return changed, err
}

func markSessionWorkspaceMissingWith(connection *Connection, sessionID string, detailFor func(WorkspaceRecovery) string, updatedAt string, observedUpdatedAt *string) (core.SessionState, string, bool, error) {
	return markSessionMissingWordedWith(connection, sessionID, "", detailFor, updatedAt, observedUpdatedAt, core.SessionFailureTargetMissing, targetMissingOutcome(""), false, nil)
}

// markSessionMissingWith records a placement found gone, as outcome decides.
// onlyPlacement records just the loss of a session that already failed:
// rewriting its failure would announce it again (#1444) and lose why it
// failed, so its state, failure, fault history and the parent's report stay
// as they are, and a loss already recorded is not recorded again.
func markSessionMissingWith(connection *Connection, sessionID, detail, updatedAt string, observedUpdatedAt *string, kind core.SessionFailureKind, outcome func(state core.SessionState, isSubagent, canRecover bool) (core.SessionState, bool), onlyPlacement bool) (core.SessionState, bool, error) {
	state, _, ok, err := markSessionMissingWordedWith(connection, sessionID, detail, nil, updatedAt, observedUpdatedAt, kind, outcome, onlyPlacement, nil)
	return state, ok, err
}

func markSessionMissingWordedWith(connection *Connection, sessionID, detail string, detailFor func(WorkspaceRecovery) string, updatedAt string, observedUpdatedAt *string, kind core.SessionFailureKind, outcome func(state core.SessionState, isSubagent, canRecover bool) (core.SessionState, bool), onlyPlacement bool, parkedMoveTarget core.TargetLocator) (core.SessionState, string, bool, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return "", "", false, err
	}
	defer tx.Rollback()
	// A committed container upgrade may have removed or renamed the container
	// already. One that has not committed has not touched it.
	owned, err := containerReplacementCommittedWith(tx, sessionID)
	if err != nil {
		return "", "", false, err
	}
	if owned {
		return "", "", false, nil
	}
	// BEGIN IMMEDIATE holds the writer through the eligibility check and
	// transition.
	var stored string
	var previousError *string
	var placementLost, hasTarget, hasDirectory, hasWorktree bool
	found, err := valuesOptional(tx.QueryRow(`SELECT state, last_error, placement_loss IS NOT NULL,
		project_directory IS NOT NULL, managed_worktree IS NOT NULL,
		EXISTS (SELECT 1 FROM session_targets t WHERE t.session_id=sessions.session_id) FROM sessions
		WHERE session_id=?1 AND (?2 IS NULL OR updated_at=?2)`, sessionID, observedUpdatedAt).Scan(&stored, &previousError, &placementLost, &hasDirectory, &hasWorktree, &hasTarget))
	if err != nil || !found {
		return "", "", false, err
	}
	if onlyPlacement && (placementLost || !hasTarget) {
		return "", "", false, nil
	}
	if parkedMoveTarget != nil {
		move, err := startingParkedMoveWith(tx, sessionID)
		if err != nil || move == nil {
			return "", "", false, err
		}
		owner, err := sessionEnvironmentOwnerWith(tx, sessionID)
		if err != nil || !core.RestoresFromRecoveryCopy(sessionID, owner) {
			return "", "", false, err
		}
		targets, err := readTargets(tx, &sessionID)
		if err != nil || !targetLocatorsEqual(targets[sessionID], parkedMoveTarget) {
			return "", "", false, err
		}
	}
	previous := storedSessionState(stored)
	relation, err := loadSubagentWith(tx, sessionID)
	if err != nil {
		return "", "", false, err
	}
	hasCheckpoint, err := hasCheckpointWith(tx, sessionID)
	if err != nil {
		return "", "", false, err
	}
	canRecover := hasCheckpoint
	if detailFor != nil {
		owner, err := sessionEnvironmentOwnerWith(tx, sessionID)
		if err != nil {
			return "", "", false, err
		}
		recovery := workspaceRecovery(sessionID, owner, core.RecordHasAttachedCheckout(hasDirectory, hasWorktree), hasCheckpoint)
		canRecover = recovery != WorkspaceUnrecoverable
		detail = detailFor(recovery)
	}
	state, admitted := outcome(previous, relation != nil, canRecover)
	if !admitted {
		return "", "", false, nil
	}
	if previous == core.SessionStateParked || previous == core.SessionStateError {
		move, err := loadMoveOperationWith(tx, sessionID)
		if err != nil || (move != nil && !move.IsResolved()) {
			return "", "", false, err
		}
	}
	if onlyPlacement {
		if err := updateOneSession(tx, sessionID, "UPDATE sessions SET placement_loss=?2, updated_at=?3 WHERE session_id=?1",
			sessionID, string(kind), updatedAt); err != nil {
			return "", "", false, err
		}
		if err := tx.Commit(); err != nil {
			return "", "", false, err
		}
		return state, detail, true, nil
	}
	// A parked child already reported its finish. An Error child did when its
	// report names this failure.
	parentWasTold := relation != nil && (previous == core.SessionStateParked ||
		(previous == core.SessionStateError && toldOfError(relation.ReportedFinish, previousError)))
	recorded := detail
	if kind == core.SessionFailureHostRemoved && previousError != nil && *previousError != detail &&
		(previous == core.SessionStateError || previous == core.SessionStateStartupCleanup) {
		// The removal explains why nothing more will be tried. It is not why
		// the session failed.
		recorded = *previousError + "\n" + detail
	}
	// A parked Move starts in place. Once this target or workspace is
	// confirmed gone, the source settings cannot restore it either.
	if err := failParkedMoveWith(tx, sessionID, recorded); err != nil {
		return "", "", false, err
	}
	// Only a confirmed missing target is stored as a placement loss. A
	// removed host is decided from configuration, and a reconfirmation of
	// one must not erase a missing target recorded earlier.
	var placementLoss *string
	if validPlacementLoss(kind) {
		loss := string(kind)
		placementLoss = &loss
	}
	if err := updateOneSession(tx, sessionID, "UPDATE sessions SET state=?2, last_error=?3, updated_at=?4, placement_loss=COALESCE(?5, placement_loss) WHERE session_id=?1",
		sessionID, state.AsStr(), recorded, updatedAt, placementLoss); err != nil {
		return "", "", false, err
	}
	if state == core.SessionStateLost {
		record := core.SessionRecord{ID: sessionID}
		record.SetLastFailure(kind, recorded)
		if err := saveFailureFact(tx, &record); err != nil {
			return "", "", false, err
		}
	}
	if err := settleCreateIntentForState(tx, sessionID, state); err != nil {
		return "", "", false, err
	}
	if err := settleRecipientKeep(tx, sessionID); err != nil {
		return "", "", false, err
	}
	if parentWasTold && state == core.SessionStateLost {
		if err := suppressToldHostLossWith(tx, sessionID, recorded); err != nil {
			return "", "", false, err
		}
	}
	if previousError == nil || *previousError != recorded {
		if err := insertAPIEvent(tx, sessionID, time.Now().UnixMilli(), core.ApiEventDataSessionFault{
			Reason:  core.OutcomeReasonRuntimeUnavailable,
			Message: recorded,
		}); err != nil {
			return "", "", false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", "", false, err
	}
	return state, recorded, true, nil
}

// validPlacementLoss is whether kind is a loss the store keeps in
// sessions.placement_loss: only a confirmed missing target.
func validPlacementLoss(kind core.SessionFailureKind) bool {
	return kind == core.SessionFailureTargetMissing
}

// toldOfError reports whether a child's stored report is the one for the
// failure its Error record shows.
func toldOfError(reported *core.SubagentFinishIdentity, failure *string) bool {
	return reported != nil && reported.Kind == core.SubagentFinishIdentityTerminal && reported.State == "error" &&
		committedOptionalEqual(reported.Detail, failure)
}

// The parent was already told that this child ended. Dismiss the loss using the
// generation assigned by the state-change trigger, before publication.
func suppressToldHostLossWith(tx *Transaction, id, detail string) error {
	if err := updateOneSession(tx, id, "UPDATE subagent_sessions SET parked_host_loss_suppressed=1 WHERE child_session_id=?1", id); err != nil {
		return err
	}
	failure := core.FailureIdentity{State: core.SessionStateLost, LastError: &detail}
	if err := tx.QueryRow("SELECT failure_generation FROM sessions WHERE session_id=?1", id).Scan(&failure.Generation); err != nil {
		return err
	}
	if err := dismissRecordedFailureWith(tx, id, failure); err != nil {
		return err
	}
	return pruneChildMailboxAfterStateWith(tx, &core.SessionRecord{ID: id, State: core.SessionStateLost})
}

// LostSessionBlocksDiscard retains interrupted Destroys, sessions with recovery
// copies, parents with children and suppressed parked children with a target.
// Spot fencing clears the target, so suppression alone only gates delivery.
func LostSessionBlocksDiscard(id string) (bool, error) {
	tx, closeSnapshot, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return false, err
	}
	defer closeSnapshot()
	var keep bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1 AND destroy_started=1)
		OR EXISTS(SELECT 1 FROM sessions s WHERE s.session_id=?1 AND s.state='lost'
			AND (EXISTS(SELECT 1 FROM session_mirrors m WHERE m.session_id=s.session_id)
				OR EXISTS(SELECT 1 FROM session_checkpoints c WHERE c.session_id=s.session_id)))
		OR EXISTS(SELECT 1 FROM subagent_sessions WHERE parent_session_id=?1)
		OR EXISTS(SELECT 1 FROM subagent_sessions a JOIN session_targets t ON t.session_id=a.child_session_id
			WHERE a.child_session_id=?1 AND a.parked_host_loss_suppressed=1)`, id).Scan(&keep)
	return keep, err
}

// updateOneSession runs an UPDATE that must change exactly one session.
func updateOneSession(connection Queryer, sessionID string, query string, args ...any) error {
	changed, err := changedRows(connection.Exec(query, args...))
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	return nil
}

func setSessionArchivedTo(path string, sessionID string, archived bool) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := updateOneSession(tx, sessionID, "UPDATE sessions SET archived = ?2 WHERE session_id = ?1", sessionID, archived); err != nil {
		return err
	}
	if archived {
		if _, _, err := DiscardSessionDecisionsInTx(tx, sessionID, core.EpochMillis()); err != nil {
			return err
		}
		if _, err := prunePendingGithubNoticesForArchivedPrimariesWith(tx, &sessionID); err != nil {
			return err
		}
		if err := settleRecipientKeep(tx, sessionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetSessionNotificationsIgnored changes only whether this session raises
// notifications. Ignoring is a display choice, so it has its own writer and
// never rewrites lifecycle, checkpoint, or title columns another task owns.
func SetSessionNotificationsIgnored(sessionID string, change core.NotificationIgnoreChange) error {
	_, err := submitDatabaseWrite("set_session_notifications_ignored", func(*Connection) (unitResult, error) {
		return unitResult{}, setSessionNotificationsIgnoredTo(DatabasePath(), sessionID, change)
	})
	return err
}

func setSessionNotificationsIgnoredTo(path string, sessionID string, change core.NotificationIgnoreChange) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	query := "UPDATE sessions SET notifications_ignored = ?2 WHERE session_id = ?1"
	if change.WorkCompleteOnly {
		query = "UPDATE sessions SET work_complete_ignored = ?2 WHERE session_id = ?1"
	}
	return updateOneSession(connection, sessionID, query, sessionID, change.Ignored)
}

// NativeConversationKey is a native conversation: Rust's `(HarnessKind,
// String)`.
type NativeConversationKey struct {
	Harness         core.HarnessKind
	NativeSessionID string
}

// NativeConversations is every native conversation a session's row has been
// overwritten from, by session id, each with the sequence the store released
// it at: a larger sequence means the session stopped holding that
// conversation later. A row's `native_session_id` names only the identity as
// of its last lifecycle handoff, so a session that ran `/clear` since owns
// two conversations; this log keeps both.
type NativeConversations map[string]map[NativeConversationKey]int64

// warnedUnsupportedNativeHarnesses are the harnesses already reported.
var warnedUnsupportedNativeHarnesses sync.Map

func warnUnsupportedNativeHarnessOnce(harness string) {
	if _, reported := warnedUnsupportedNativeHarnesses.LoadOrStore(harness, struct{}{}); !reported {
		slog.Info("ignoring stored native state for a harness that is no longer supported", "harness", harness)
	}
}

// SessionNativeConversations is the conversation log, read from the store. A
// reader that pairs it with session records must read the records first: an
// overwrite committing in between has then already logged the identity it
// replaced.
func SessionNativeConversations() (NativeConversations, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return sessionNativeConversationsWith(connection)
}

func sessionNativeConversationsWith(connection Queryer) (NativeConversations, error) {
	rows, err := connection.Query(`SELECT session_id, harness_kind, native_session_id, released_seq
         FROM session_native_conversations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	conversations := NativeConversations{}
	for rows.Next() {
		var sessionID, harnessText, nativeSessionID string
		var releasedSeq int64
		if err := rows.Scan(&sessionID, &harnessText, &nativeSessionID, &releasedSeq); err != nil {
			return nil, err
		}
		// A harness this release no longer supports can still own rows an
		// earlier release logged; they own nothing now.
		harness, err := core.ParseHarnessKind(harnessText)
		if err != nil {
			warnUnsupportedNativeHarnessOnce(harnessText)
			continue
		}
		if conversations[sessionID] == nil {
			conversations[sessionID] = map[NativeConversationKey]int64{}
		}
		conversations[sessionID][NativeConversationKey{Harness: harness, NativeSessionID: nativeSessionID}] = releasedSeq
	}
	return conversations, rows.Err()
}

// AdoptedNativeSessions is every native conversation Mjolnir's sessions have
// adopted: the identity each session's row names now, and every identity a
// row has been overwritten from. One statement, so SQLite answers from one
// snapshot. A reader that took the rows and the log in two statements could
// miss an identity a park or Move replaced between them, because the
// replaced value is in neither the rows as it read them nor the log as it
// read it.
func AdoptedNativeSessions() (map[NativeConversationKey]struct{}, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query(`SELECT harness_kind, native_session_id FROM sessions WHERE native_session_id IS NOT NULL
         UNION
         SELECT harness_kind, native_session_id FROM session_native_conversations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	adopted := map[NativeConversationKey]struct{}{}
	for rows.Next() {
		var harnessText, nativeSessionID string
		if err := rows.Scan(&harnessText, &nativeSessionID); err != nil {
			return nil, err
		}
		// A harness this release no longer supports can still own rows an
		// earlier release wrote; they own nothing now.
		harness, err := core.ParseHarnessKind(harnessText)
		if err != nil {
			warnUnsupportedNativeHarnessOnce(harnessText)
			continue
		}
		adopted[NativeConversationKey{Harness: harness, NativeSessionID: nativeSessionID}] = struct{}{}
	}
	return adopted, rows.Err()
}

// HiddenNativeSession is one entry of the hidden native session set: Rust's
// `(HarnessKind, String)`.
type HiddenNativeSession struct {
	Harness         core.HarnessKind
	NativeSessionID string
}

// HiddenNativeSessions is the native sessions the resume dialog hides. Hel
// never writes into a harness home, so the hidden set lives here instead of
// in the harness's own store.
func HiddenNativeSessions() (map[HiddenNativeSession]struct{}, error) {
	return hiddenNativeSessionsFrom(DatabasePath())
}

func hiddenNativeSessionsFrom(path string) (map[HiddenNativeSession]struct{}, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query("SELECT harness_kind, native_session_id FROM hidden_native_sessions")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hidden := map[HiddenNativeSession]struct{}{}
	for rows.Next() {
		var harnessText, nativeSessionID string
		if err := rows.Scan(&harnessText, &nativeSessionID); err != nil {
			return nil, err
		}
		// Rows for a harness this release no longer supports are ignored, not
		// fatal; they simply hide nothing.
		harness, err := core.ParseHarnessKind(harnessText)
		if err != nil {
			warnUnsupportedNativeHarnessOnce(harnessText)
			continue
		}
		hidden[HiddenNativeSession{Harness: harness, NativeSessionID: nativeSessionID}] = struct{}{}
	}
	return hidden, rows.Err()
}

// SetNativeSessionHidden hides or reveals one native session in the resume
// dialog.
func SetNativeSessionHidden(harness core.HarnessKind, nativeSessionID string, hidden bool) error {
	_, err := submitDatabaseWrite("set_native_session_hidden", func(*Connection) (unitResult, error) {
		return unitResult{}, setNativeSessionHiddenTo(DatabasePath(), harness, nativeSessionID, hidden)
	})
	return err
}

func setNativeSessionHiddenTo(path string, harness core.HarnessKind, nativeSessionID string, hidden bool) error {
	if isRustBlank(nativeSessionID) {
		return errors.New("native session id is empty")
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	if hidden {
		_, err = connection.Exec(`INSERT INTO hidden_native_sessions(harness_kind, native_session_id, hidden_at)
             VALUES (?1, ?2, ?3)
             ON CONFLICT(harness_kind, native_session_id) DO NOTHING`,
			harness.ID(), nativeSessionID, core.FormatChronoRFC3339(time.Now()))
	} else {
		_, err = connection.Exec(`DELETE FROM hidden_native_sessions
             WHERE harness_kind = ?1 AND native_session_id = ?2`,
			harness.ID(), nativeSessionID)
	}
	return err
}

// ContainerSettingsBaseline is the part of a session record that Container
// Settings validation reads: the session's target and its saved size and
// directories. Validation checks host paths, so it runs before the write
// transaction; the write then proceeds only while the record still holds
// what validation read. Otherwise two overlapping saves could each pass
// against the same record, and the later one would write back a directory
// the earlier one removed, past the checks a newly added directory gets
// (#3097).
type ContainerSettingsBaseline struct {
	TargetTemplateID   string
	ResourceAllocation core.SessionResourceAllocation
	Mounts             []core.AdditionalMount
}

// ContainerSettingsBaselineOf is the baseline validation reads from record.
func ContainerSettingsBaselineOf(record *core.SessionRecord) ContainerSettingsBaseline {
	return ContainerSettingsBaseline{
		TargetTemplateID:   record.TargetTemplateID,
		ResourceAllocation: record.ResourceAllocation,
		Mounts:             slices.Clone(record.AdditionalMounts),
	}
}

// ValidatedContainerSettings is a settings change and the baseline it was
// validated against. MountHistoryHost names the host whose directory
// suggestions the change updates, or is nil for a target without them; the
// suggestions are written in the transaction that accepts the settings, so a
// refused save leaves them as they were.
type ValidatedContainerSettings struct {
	// AppliedSize is set only after a live resize. Clearing the override
	// can still apply a concrete target default.
	AppliedSize           core.SessionResourceAllocation
	CompletingContainerID string
	UnconfirmedResize     *core.SessionResourceAllocationContainer
	Change                core.ContainerSettingsChange
	Baseline              ContainerSettingsBaseline
	MountHistoryHost      *string
}

// clone copies what the writer goroutine reads, so the caller's slices can
// change once the write is submitted.
func (s ValidatedContainerSettings) clone() ValidatedContainerSettings {
	if s.UnconfirmedResize != nil {
		size := *s.UnconfirmedResize
		s.UnconfirmedResize = &size
	}
	s.Change = cloneSettingsChange(s.Change)
	s.Baseline.Mounts = slices.Clone(s.Baseline.Mounts)
	return s
}

func cloneSettingsChange(change core.ContainerSettingsChange) core.ContainerSettingsChange {
	change.Mounts = slices.Clone(change.Mounts)
	change.ForgottenMountSources = slices.Clone(change.ForgottenMountSources)
	return change
}

// writeValidatedContainerSettings writes settings and their directory
// suggestions within tx when record still matches the baseline they were
// validated against. It is the one write of validated settings, for a save
// and for an upgrade that applies them.
func writeValidatedContainerSettings(tx *Transaction, record *core.SessionRecord, settings *ValidatedContainerSettings, updatedAt string) ([]string, error) {
	if record.PendingContainerResize() != nil {
		return nil, containerSettingsChanged()
	}
	if err := RequireContainerSettingsBaseline(record, settings.Baseline); err != nil {
		return nil, err
	}
	if err := writeContainerSettings(tx, record.ID, settings.Change.ResourceAllocation, settings.Change.Mounts, updatedAt); err != nil {
		return nil, err
	}
	if settings.MountHistoryHost == nil || (len(settings.Change.Mounts) == 0 && len(settings.Change.ForgottenMountSources) == 0) {
		return nil, nil
	}
	host := *settings.MountHistoryHost
	sources := make([]string, 0, len(settings.Change.Mounts))
	for _, mount := range settings.Change.Mounts {
		sources = append(sources, mount.Source)
	}
	return rememberSourcesIn(tx, host, sources, settings.Change.ForgottenMountSources)
}

func containerSettingsChanged() error {
	return core.RefusalPreconditionf("container settings changed while saving; review them and save again")
}

// RequireContainerSettingsBaseline refuses a write whose validation read a
// record that has changed since. An absent directory list equals an empty
// one; the order of directories counts, because the write stores it.
func RequireContainerSettingsBaseline(record *core.SessionRecord, baseline ContainerSettingsBaseline) error {
	if record.TargetTemplateID != baseline.TargetTemplateID ||
		!reflect.DeepEqual(record.ResourceAllocation, baseline.ResourceAllocation) ||
		!slices.Equal(record.AdditionalMounts, baseline.Mounts) {
		return containerSettingsChanged()
	}
	return nil
}

// RequireNoContainerSettingsRestart checks for a pending Restart before a
// live resize. The settings transaction repeats the check before saving.
func RequireNoContainerSettingsRestart(sessionID string) error {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return err
	}
	defer connection.Close()
	return requireNoContainerSettingsRestart(connection, sessionID)
}

func requireNoContainerSettingsRestart(connection Queryer, sessionID string) error {
	var restarting bool
	if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_restart_intents WHERE session_id = ?1)", sessionID).Scan(&restarting); err != nil {
		return err
	}
	if restarting {
		return core.RefusalPreconditionf("finish Restart or suspend the session before changing container settings")
	}
	return nil
}

// SetSessionContainerSettings saves the provisioning inputs and directory
// suggestions against the validated baseline. A live resize also updates the
// applied size in the same transaction.
// It returns the written mount history, or nil when history was untouched.
func SetSessionContainerSettings(sessionID string, settings ValidatedContainerSettings, updatedAt string) ([]string, error) {
	settings = settings.clone()
	return submitDatabaseWrite("set_session_container_settings", func(*Connection) ([]string, error) {
		return setSessionContainerSettingsTo(DatabasePath(), sessionID, &settings, updatedAt)
	})
}

// BeginContainerResize reserves capacity and records the edit before dispatch.
func BeginContainerResize(sessionID string, baseline ContainerSettingsBaseline, size core.SessionResourceAllocationContainer, pending core.PendingContainerResize) error {
	baseline.Mounts = slices.Clone(baseline.Mounts)
	pending.Change = cloneSettingsChange(pending.Change)
	_, err := submitDatabaseWrite("begin_container_resize", func(*Connection) ([]string, error) {
		return nil, beginContainerResizeTo(DatabasePath(), sessionID, baseline, size, pending)
	})
	return err
}

func beginContainerResizeTo(path, sessionID string, baseline ContainerSettingsBaseline, size core.SessionResourceAllocationContainer, pending core.PendingContainerResize) error {
	_, err := updateSessionContainerSettingsTo(path, sessionID, func(tx *Transaction, record *core.SessionRecord) ([]string, error) {
		if err := requireNoContainerSettingsRestart(tx, sessionID); err != nil {
			return nil, err
		}

		if err := RequireContainerSettingsBaseline(record, baseline); err != nil {
			return nil, err
		}
		applied, err := resizeSnapshot(record, nil)
		if err != nil {
			return nil, err
		}
		if applied.UnconfirmedResize != nil {
			return nil, containerSettingsChanged()
		}
		applied.PendingResize = &pending
		applied.UnconfirmedResize = &size
		return nil, nil
	}, true)
	return err
}

// ContainerResizeFailure keeps the charge only when an engine update
// could still affect this container.
type ContainerResizeFailure struct {
	Notice      core.Refusal
	Unconfirmed bool
}

// EndContainerResize stops retries and records a failure notice together.
func EndContainerResize(sessionID string, pending core.PendingContainerResize, failure ContainerResizeFailure) error {
	pending.Change = cloneSettingsChange(pending.Change)
	_, err := submitDatabaseWrite("end_container_resize", func(*Connection) ([]string, error) {
		return nil, endContainerResizeTo(DatabasePath(), sessionID, pending, failure)
	})
	return err
}

func endContainerResizeTo(path, sessionID string, pending core.PendingContainerResize, failure ContainerResizeFailure) error {
	_, err := updateSessionContainerSettingsTo(path, sessionID, func(tx *Transaction, record *core.SessionRecord) ([]string, error) {
		applied, err := resizeSnapshot(record, &pending)
		if err != nil {
			return nil, err
		}
		applied.PendingResize = nil
		if !failure.Unconfirmed {
			applied.UnconfirmedResize = nil
		}
		words := failure.Notice.Words()
		_, err = insertSessionNotice(tx, sessionID, words.English(), &words)
		return nil, err
	}, true)
	return err
}

func resizeSnapshot(record *core.SessionRecord, expected *core.PendingContainerResize) (*core.ContainerSettings, error) {
	if record.TargetRuntime == nil || record.TargetRuntime.ContainerSettings == nil {
		return nil, errors.New("the container no longer has recorded settings")
	}
	applied := record.TargetRuntime.ContainerSettings
	actual := applied.PendingResize
	if actual == nil && expected == nil {
		return applied, nil
	}
	if actual != nil && expected != nil && applied.UnconfirmedResize != nil &&
		actual.ContainerID == expected.ContainerID && actual.Change.Equal(expected.Change) {
		return applied, nil
	}
	return nil, containerSettingsChanged()
}

func setSessionContainerSettingsTo(path string, sessionID string, settings *ValidatedContainerSettings, updatedAt string) ([]string, error) {
	if isRustBlank(updatedAt) {
		return nil, errors.New("session update timestamp is empty")
	}
	var pending *core.PendingContainerResize
	if settings.CompletingContainerID != "" {
		pending = &core.PendingContainerResize{ContainerID: settings.CompletingContainerID, Change: settings.Change}
	}
	// A pending edit whose container disappeared becomes a deferred save.
	// Clear its charge and commit the desired settings in one transaction.
	writeRuntime := settings.AppliedSize != nil || pending != nil
	return updateSessionContainerSettingsTo(path, sessionID, func(tx *Transaction, record *core.SessionRecord) ([]string, error) {
		if err := requireNoContainerSettingsRestart(tx, sessionID); err != nil {
			return nil, err
		}

		if writeRuntime {
			applied, err := resizeSnapshot(record, pending)
			if err != nil {
				return nil, err
			}
			if settings.AppliedSize != nil {
				if pending != nil && settings.AppliedSize != *applied.UnconfirmedResize {
					return nil, containerSettingsChanged()
				}
				applied.ResourceAllocation = settings.AppliedSize
			}
			applied.PendingResize = nil
			applied.UnconfirmedResize = settings.UnconfirmedResize
		}
		return writeValidatedContainerSettings(tx, record, settings, updatedAt)
	}, writeRuntime)
}

func updateSessionContainerSettingsTo(path, sessionID string, edit func(*Transaction, *core.SessionRecord) ([]string, error), writeRuntime bool) ([]string, error) {
	connection, err := open(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	record, err := loadSessionWith(tx, sessionID, sessionsRootFor(path))
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	history, err := edit(tx, record)
	if err != nil {
		return nil, err
	}
	if writeRuntime {
		encoded, err := optionalJSONColumn(record.TargetRuntime)
		if err != nil {
			return nil, err
		}
		if err := updateOneSession(tx, sessionID, "UPDATE sessions SET target_runtime_json=?2 WHERE session_id=?1", sessionID, encoded); err != nil {
			return nil, err
		}
		if err := captureSessionEnvironment(tx, record, nil); err != nil {
			return nil, err
		}
	}
	return history, tx.Commit()
}

func writeContainerSettings(tx *Transaction, sessionID string, allocation core.SessionResourceAllocation, mounts []core.AdditionalMount, updatedAt string) error {
	var encoded any
	if allocation != nil {
		value, err := databaseMarshalJSON(allocation)
		if err != nil {
			return err
		}
		encoded = string(value)
	}
	if err := updateOneSession(tx, sessionID, `UPDATE sessions
         SET resource_allocation = ?2, updated_at = ?3
         WHERE session_id = ?1`, sessionID, encoded, updatedAt); err != nil {
		return err
	}
	return replaceMounts(tx, sessionID, mounts)
}

func setSessionTitleOverrideTo(path string, sessionID string, title string, updatedAt string) error {
	if isRustBlank(title) {
		return errors.New("session title is empty")
	}
	if isRustBlank(updatedAt) {
		return errors.New("session update timestamp is empty")
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	return updateOneSession(connection, sessionID, `UPDATE sessions
         SET session_title_override = ?2, updated_at = ?3
         WHERE session_id = ?1`, sessionID, title, updatedAt)
}

// SetSessionACPTitleAtProjection persists a title resolved from a
// materialized relay view. The writer checks the projection frontier in the
// same statement as the update, so a delayed observation cannot overwrite a
// title from a newer view.
func SetSessionACPTitleAtProjection(sessionID string, expectedGeneration uint64, appliedOrdinal uint64, appliedDigest string, title *string) error {
	_, err := submitDatabaseWrite("set_session_acp_title_at_projection", func(connection *Connection) (unitResult, error) {
		return unitResult{}, setSessionACPTitleAtProjectionWith(connection, sessionID, expectedGeneration, appliedOrdinal, appliedDigest, title)
	})
	return err
}

// normalizedSessionTitle is Option::and_then(normalize_session_title).
func normalizedSessionTitle(title *string) *string {
	if title == nil {
		return nil
	}
	normalized, ok := core.NormalizeSessionTitle(*title)
	if !ok {
		return nil
	}
	return &normalized
}

func setSessionACPTitleAtProjectionWith(connection Queryer, sessionID string, expectedGeneration uint64, appliedOrdinal uint64, appliedDigest string, title *string) error {
	_, err := connection.Exec(`UPDATE sessions SET acp_session_title = ?2
         WHERE session_id = ?1 AND acp_session_title IS NOT ?2 AND EXISTS (
             SELECT 1 FROM materialized_sessions
             WHERE session_id = ?1 AND applied_event_ordinal = ?3 AND applied_event_digest = ?4 AND projection_generation = ?5
         )`, sessionID, normalizedSessionTitle(title), appliedOrdinal, appliedDigest, expectedGeneration)
	return err
}

// setSessionACPTitleTo is test-only in Rust.
func setSessionACPTitleTo(path string, sessionID string, title *string) error {
	if title != nil && isRustBlank(*title) {
		return errors.New("ACP session title is empty")
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	return updateOneSession(connection, sessionID, "UPDATE sessions SET acp_session_title = ?2 WHERE session_id = ?1",
		sessionID, normalizedSessionTitle(title))
}

// MarkSessionWorkerConnected commits the successful handshake for a newly
// provisioned worker without replacing checkpoint or display metadata owned
// by other controller tasks, and returns the session's worker AWS settings.
// When ctx carries the session's worker permit, the boot's pending
// AWS settings are published in the same write.
func MarkSessionWorkerConnected(ctx context.Context, sessionID string, nativeSessionID *string, updatedAt string) (core.WorkerAWS, error) {
	return MarkSessionWorkerConnectedInWorkspace(ctx, sessionID, nativeSessionID, updatedAt, nil, nil)
}

// MarkSessionWorkerConnectedInWorkspace marks the worker connected and, when
// workspaceID is set, moves the session and its detached drafts to that
// workspace in the same transaction. A non-nil resumeOperationID settles that
// Resume operation by advancing its intent to post_running.
func MarkSessionWorkerConnectedInWorkspace(ctx context.Context, sessionID string, nativeSessionID *string, updatedAt string, workspaceID *string, resumeOperationID *string) (core.WorkerAWS, error) {
	ownsWorker := Current(ctx, sessionID) != nil
	return submitDatabaseWrite("mark_session_worker_connected", func(*Connection) (core.WorkerAWS, error) {
		return markSessionWorkerConnectedInWorkspaceTo(DatabasePath(), sessionID, nativeSessionID, updatedAt, ownsWorker, workspaceID, resumeOperationID)
	})
}

// AdoptNativeSessionID points a session at a native session its worker
// opened on its own. Only that column moves: the session's lifecycle state
// belongs to whatever operation is running.
func AdoptNativeSessionID(sessionID string, nativeSessionID string) error {
	_, err := submitDatabaseWrite("adopt_native_session_id", func(*Connection) (unitResult, error) {
		return unitResult{}, adoptNativeSessionIDTo(DatabasePath(), sessionID, nativeSessionID)
	})
	return err
}

func adoptNativeSessionIDTo(path string, sessionID string, nativeSessionID string) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	return updateOneSession(connection, sessionID, "UPDATE sessions SET native_session_id = ?2 WHERE session_id = ?1", sessionID, nativeSessionID)
}

func markSessionWorkerConnectedTo(path string, sessionID string, nativeSessionID *string, updatedAt string, ownsWorker bool) (core.WorkerAWS, error) {
	return markSessionWorkerConnectedInWorkspaceTo(path, sessionID, nativeSessionID, updatedAt, ownsWorker, nil, nil)
}

func markSessionWorkerConnectedInWorkspaceTo(path string, sessionID string, nativeSessionID *string, updatedAt string, ownsWorker bool, workspaceID *string, resumeOperationID *string) (core.WorkerAWS, error) {
	if isRustBlank(updatedAt) {
		return core.WorkerAWS{}, errors.New("worker connection timestamp is empty")
	}
	connection, err := open(path)
	if err != nil {
		return core.WorkerAWS{}, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return core.WorkerAWS{}, err
	}
	defer tx.Rollback()
	if workspaceID != nil {
		if err := reassignResumableSessionWorkspaceTx(tx, sessionID, *workspaceID, false); err != nil {
			return core.WorkerAWS{}, err
		}
	}
	if err := markSessionWorkerConnectedWith(tx, sessionID, nativeSessionID, updatedAt, resumeOperationID); err != nil {
		return core.WorkerAWS{}, err
	}
	var boot *string
	if ownsWorker {
		var id string
		found, err := valuesOptional(tx.QueryRow("SELECT operation_id FROM worker_restart_intents WHERE session_id=?1 AND phase != 'prepared'", sessionID).Scan(&id))
		if err != nil {
			return core.WorkerAWS{}, err
		}
		if found {
			boot = &id
		}
	}
	aws, err := publishWorkerRestartAWS(tx, sessionID, boot)
	if err != nil {
		return core.WorkerAWS{}, err
	}
	return aws, tx.Commit()
}

func markSessionWorkerConnectedWith(tx *Transaction, sessionID string, nativeSessionID *string, updatedAt string, resumeOperationID *string) error {
	if err := updateOneSession(tx, sessionID, `UPDATE sessions
         SET state = 'running', close_kind = NULL,
             native_session_id = coalesce(?2, native_session_id),
             updated_at = ?3,
             last_error = NULL
         WHERE session_id = ?1`, sessionID, nativeSessionID, updatedAt); err != nil {
		return err
	}
	if err := clearSubagentAutoSuspendAndParkedAt(tx, sessionID); err != nil {
		return err
	}
	if resumeOperationID != nil {
		if err := AdvanceSessionResumeIntentPostRunning(tx, sessionID, *resumeOperationID); err != nil {
			return err
		}
	}
	// The create commits in this write: nothing is left for a later daemon.
	return settleCreateIntentForState(tx, sessionID, core.SessionStateRunning)
}

func recoverInterruptedCheckpointingSessionsTo(path string, updatedAt string) (int, error) {
	if isRustBlank(updatedAt) {
		return 0, errors.New("checkpoint recovery timestamp is empty")
	}
	connection, err := open(path)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := queryTextColumn(tx, "SELECT session_id FROM checkpoint_operations")
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		reason := core.OutcomeReasonControllerRestarted
		message := "Checkpoint operation interrupted by controller restart"
		if err := finishCheckpointOperation(tx, id, core.CommandResultKindFailed, &reason, &message); err != nil {
			return 0, err
		}
	}
	changed, err := changedRows(tx.Exec("UPDATE sessions SET state = 'running', close_kind = NULL, updated_at = ?1, last_checkpoint_error = ?2 WHERE state = 'checkpointing'",
		updatedAt, "checkpointing was interrupted by a controller restart; the target was left running"))
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(changed), nil
}

func SaveSessionTo(path string, session *core.SessionRecord) error {
	return saveSessionWithContainerSizeTo(path, session, nil)
}

func saveSessionWithContainerSizeTo(path string, session *core.SessionRecord, containerSize *HostContainerSizeChoice) error {
	if err := validateSessionRecord(session); err != nil {
		return err
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existingBundle string
	err = tx.QueryRow("SELECT bundle_id FROM session_contexts WHERE session_id = ?1", session.ID).Scan(&existingBundle)
	switch {
	case err == nil:
		canonical, err := sessionProjectID(tx, session.ID, session.BundleID)
		if err != nil {
			return err
		}
		if existingBundle != canonical {
			return fmt.Errorf("session %s was already associated with bundle %s, not %s", session.ID, existingBundle, session.BundleID)
		}
	case errors.Is(err, sql.ErrNoRows):
	default:
		return err
	}
	merged := *session
	var moving bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM session_moves WHERE session_id=?1
         AND json_extract(operation_json, '$.phase') IN (
             'capturing','transferring','restoring','destination_starting',
             'destination_owns','source_retired','queue_admitted','dispatch_released',
             'preparing','closing_source','resuming_destination','starting_queue'
         ))`, merged.ID).Scan(&moving); err != nil {
		return err
	}
	if moving {
		// A Move may provision for minutes while clients keep editing drafts
		// and titles. Merge these independently owned fields in this same
		// transaction rather than restoring the lifecycle's earlier copy.
		if err := tx.QueryRow(`SELECT draft_input, session_title_override, acp_session_title, viewed_through_event_ordinal, archived
             FROM sessions WHERE session_id=?1`, merged.ID).
			Scan(&merged.DraftInput, &merged.SessionTitleOverride, &merged.ACPSessionTitle,
				&merged.ViewedThroughEventOrdinal, &merged.Archived); err != nil {
			return err
		}
	}
	existing, err := sessionExists(tx, session.ID)
	if err != nil {
		return err
	}
	if err := insertSession(tx, &merged, sessionsRootFor(path)); err != nil {
		return err
	}
	if err := pruneChildMailboxAfterStateWith(tx, &merged); err != nil {
		return err
	}
	if merged.Archived {
		if _, err := prunePendingGithubNoticesForArchivedPrimariesWith(tx, &session.ID); err != nil {
			return err
		}
	}
	if existing {
		if err := settleRecipientKeep(tx, session.ID); err != nil {
			return err
		}
	}
	if containerSize != nil {
		if err := writeHostContainerSize(tx, containerSize.Host, containerSize.Size); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func saveLifecycleSessionTo(path string, session *core.SessionRecord) error {
	if err := validateSessionRecord(session); err != nil {
		return err
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := updateLifecycleFields(tx, session); err != nil {
		return err
	}
	if session.State == core.SessionStateStopped {
		if err := PreserveOpenWorkCompleteOnTemporaryStopInTx(tx, session.ID, core.EpochMillis()); err != nil {
			return err
		}
	}
	if session.State == core.SessionStateRunning {
		if err := clearSubagentAutoSuspendAndParkedAt(tx, session.ID); err != nil {
			return err
		}
	}
	// The session_rows_destroyed trigger already purges outbox rows.
	switch session.State {
	case core.SessionStateLost, core.SessionStateError, core.SessionStateStartupCleanup,
		core.SessionStateStopped, core.SessionStateClosing, core.SessionStateDestroying:
		if _, err := settleRecipientMailboxWith(tx, session.ID, "recipient lost before delivery was confirmed", core.UnattemptedDispositionKeep); err != nil {
			return err
		}
	case core.SessionStateProvisioning, core.SessionStateRunning, core.SessionStateDisconnected,
		core.SessionStateCheckpointing, core.SessionStateParked, core.SessionStateDestroyedWithDataLoss:
	}
	return tx.Commit()
}

// SaveLostIfNoCheckpoint marks an absent session lost only if neither
// checkpoint form exists at commit.
func SaveLostIfNoCheckpoint(session *core.SessionRecord) (bool, error) {
	sessionCopy := *session
	return submitDatabaseWrite("mark absent session lost", func(connection *Connection) (bool, error) {
		return saveLostIfNoCheckpointWith(connection, &sessionCopy)
	})
}

func saveLostIfNoCheckpointWith(connection *Connection, session *core.SessionRecord) (bool, error) {
	if err := validateSessionRecord(session); err != nil {
		return false, err
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	hasCheckpoint, err := hasCheckpointWith(tx, session.ID)
	if err != nil {
		return false, err
	}
	if hasCheckpoint {
		return false, nil
	}
	if err := updateLifecycleFields(tx, session); err != nil {
		return false, err
	}
	if err := deleteSessionResumeIntentWith(tx, session.ID, nil); err != nil {
		return false, err
	}
	if _, err := settleRecipientMailboxWith(tx, session.ID, "recipient lost before delivery was confirmed", core.UnattemptedDispositionKeep); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// SaveStartupCleanupOutcome settles teardown and archives failed children in
// the same owner transaction.
func SaveStartupCleanupOutcome(session *core.SessionRecord, archive bool, notice *l10n.Message) error {
	sessionCopy := *session
	_, err := submitDatabaseWrite("save_startup_cleanup_outcome", func(*Connection) (unitResult, error) {
		if err := validateSessionRecord(&sessionCopy); err != nil {
			return unitResult{}, err
		}
		connection, err := open(DatabasePath())
		if err != nil {
			return unitResult{}, err
		}
		defer connection.Close()
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := updateLifecycleFields(tx, &sessionCopy); err != nil {
			return unitResult{}, err
		}
		if notice != nil {
			if _, err := insertSessionNotice(tx, sessionCopy.ID, notice.English(), notice); err != nil {
				return unitResult{}, err
			}
		}
		if archive {
			if _, _, err := DiscardSessionDecisionsInTx(tx, sessionCopy.ID, core.EpochMillis()); err != nil {
				return unitResult{}, err
			}
			if _, err := tx.Exec("UPDATE sessions SET archived=1 WHERE session_id=?1", sessionCopy.ID); err != nil {
				return unitResult{}, err
			}
			if _, err := prunePendingGithubNoticesForArchivedPrimariesWith(tx, &sessionCopy.ID); err != nil {
				return unitResult{}, err
			}
			reason := "child startup failed and was archived; queued message was not delivered"
			if failure := terminalParentMessageFailure(sessionCopy.State, sessionCopy.LastError, true); failure != nil {
				reason = *failure
			}
			if _, err := settleRecipientMailboxWith(tx, sessionCopy.ID, reason, core.UnattemptedDispositionFail); err != nil {
				return unitResult{}, err
			}
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

func saveCheckpointedSessionTo(path string, session *core.SessionRecord) error {
	if err := validateSessionRecord(session); err != nil {
		return err
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := updateLifecycleFields(tx, session); err != nil {
		return err
	}
	if err := settleRecipientKeep(tx, session.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE sessions SET native_session_id = ?2 WHERE session_id = ?1", session.ID, session.NativeSessionID); err != nil {
		return err
	}
	if err := replaceCheckpoint(tx, session, sessionsRootFor(path)); err != nil {
		return err
	}
	return tx.Commit()
}

func validateSessionRecord(session *core.SessionRecord) error {
	if !core.ValidLaunchedAwsProvider(session.LaunchedAwsProvider) {
		return errors.New("invalid launched AWS provider")
	}
	if session.StagedAwsProfile != nil && !core.AwsCredentialsValidProfileName(*session.StagedAwsProfile) {
		return errors.New("invalid staged AWS profile name")
	}
	validation := core.NewStateState()
	validation.Sessions.Insert(session.ID, *session)
	return validation.Validate()
}

// DeleteSession removes one operational session while retaining its
// relational history context. A database trigger removes its prompt history
// with it.
func DeleteSession(sessionID string) error {
	_, err := submitDatabaseWrite("delete_session", func(*Connection) (unitResult, error) {
		return unitResult{}, deleteSessionFrom(DatabasePath(), sessionID)
	})
	return err
}

func deleteSessionFrom(path string, sessionID string) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteSessionInTx(tx, sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	removeDeletedSessionToolDetails(path, sessionID)
	return nil
}

func removeDeletedSessionToolDetails(path string, sessionID string) {
	unlinkDeletedSessions(path, []string{sessionID})
}

func deleteSessionInTx(tx *Transaction, sessionID string) error {
	if err := core.ValidateID("session", sessionID); err != nil {
		return err
	}
	return deleteSessionRowsInTx(tx, sessionID)
}

func deleteSessionRowsInTx(tx *Transaction, sessionID string) error {
	archiveHistory(tx, sessionID)
	if _, err := oraclePoolLossWith(tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE session_id = ?1", sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM startup_steps WHERE session_id = ?1", sessionID); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM subagent_handbacks WHERE child_session_id = ?1", sessionID)
	return err
}

// purgeBorrowedDescendantsInTx deletes the closed (stopped or error)
// descendants that borrow rootSessionID's environment, leaf first, and
// returns their IDs. A descendant bound to excludeEnvironmentID is kept.
func purgeBorrowedDescendantsInTx(tx *Transaction, rootSessionID string, excludeEnvironmentID *string) ([]string, error) {
	// Walk borrowed ancestry only. A candidate with a retained descendant
	// must also survive, since subagent_sessions retains a parent reference.
	ids, err := committedStrings(tx, `WITH RECURSIVE
         borrowed(id, depth, path, owner, state, environment_id) AS (
             SELECT ?1, 0, '/' || hex(?1) || '/', NULL, NULL, NULL
             UNION ALL
             SELECT a.child_session_id, b.depth + 1,
                    b.path || hex(a.child_session_id) || '/', e.owner_session_id, s.state, e.environment_id
             FROM borrowed b
             JOIN subagent_sessions a ON a.parent_session_id=b.id
             JOIN sessions s ON s.session_id=a.child_session_id
             JOIN environment_bindings eb ON eb.session_id=s.session_id
             JOIN environments e ON e.environment_id=eb.environment_id
             WHERE e.owner_session_id <> s.session_id
               AND instr(b.path, '/' || hex(a.child_session_id) || '/')=0
         ),
         candidates AS (
             SELECT id, depth FROM borrowed
             WHERE owner=?1 AND state IN ('stopped', 'error')
               AND (?2 IS NULL OR environment_id <> ?2)
         ),
         retained(id) AS (
             SELECT c.id FROM candidates c
             JOIN subagent_sessions a ON a.parent_session_id=c.id
             WHERE NOT EXISTS (SELECT 1 FROM candidates WHERE id=a.child_session_id)
             UNION
             SELECT c.id FROM retained r
             JOIN subagent_sessions a ON a.child_session_id=r.id
             JOIN candidates c ON c.id=a.parent_session_id
         )
         SELECT id FROM candidates
         WHERE id NOT IN (SELECT id FROM retained)
         ORDER BY depth DESC, id`, rootSessionID, excludeEnvironmentID)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := deleteSessionInTx(tx, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// ClearSessionDraftInputIfMatches retires a submitted shared draft without
// erasing a newer client's edit.
func ClearSessionDraftInputIfMatches(sessionID string, expected string) error {
	_, err := submitDatabaseWrite("clear_session_draft_input_if_matches", func(connection *Connection) (unitResult, error) {
		return unitResult{}, clearSessionDraftInputIfMatchesWith(connection, sessionID, expected)
	})
	return err
}

func clearSessionDraftInputIfMatchesWith(conn Queryer, sessionID, expected string) error {
	_, err := conn.Exec("UPDATE sessions SET draft_input = '' WHERE session_id = ?1 AND draft_input = ?2", sessionID, expected)
	return err
}

// RebindSessionBundle re-associates a session with another project bundle.
//
// A session's bundle is otherwise fixed, because prompt history is grouped
// by it. Resume calls this when it converts a session between its raw and
// bundle representations: the project is the same, so its history follows
// it, and only the name Hel files it under changes. Files the session under
// bundleID's project and returns the bundle id the session context now
// holds: the canonical project when the catalog knows bundleID as an alias of
// another bundle. A caller keeping the session record must adopt the
// returned id, because resume publication checks the record's bundle against
// the context.
func RebindSessionBundle(sessionID string, bundleID string) (string, error) {
	return submitDatabaseWrite("rebind_session_bundle", func(*Connection) (string, error) {
		return rebindSessionBundleTo(DatabasePath(), sessionID, bundleID)
	})
}

func rebindSessionBundleTo(path string, sessionID string, bundleID string) (string, error) {
	connection, err := open(path)
	if err != nil {
		return "", err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	canonicalBundle, err := canonicalProjectID(tx, bundleID)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO project_session_aliases(session_id,bundle_id) SELECT session_id,bundle_id FROM session_contexts WHERE session_id=?1", sessionID); err != nil {
		return "", err
	}
	changed, err := changedRows(tx.Exec("UPDATE session_contexts SET bundle_id = ?2 WHERE session_id = ?1", sessionID, canonicalBundle))
	if err != nil {
		return "", err
	}
	if changed == 0 {
		if _, err := tx.Exec(`INSERT INTO session_contexts(session_id, bundle_id, created_at, profile_id)
             VALUES (?1, ?2, ?3, (SELECT last_profile FROM sessions WHERE session_id = ?1))`,
			sessionID, canonicalBundle, core.FormatChronoRFC3339(time.Now())); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return canonicalBundle, nil
}

// DismissRecordedFailure compares and dismisses under the database writer,
// so a concurrent new failure cannot inherit the receipt for the failure the
// person saw.
func DismissRecordedFailure(sessionID string, failure core.FailureIdentity) error {
	_, err := submitDatabaseWrite("dismiss recorded failure", func(connection *Connection) (unitResult, error) {
		return unitResult{}, dismissRecordedFailureWith(connection, sessionID, failure)
	})
	return err
}

func dismissRecordedFailureWith(connection Queryer, sessionID string, failure core.FailureIdentity) error {
	encoded, err := databaseMarshalJSON(failure)
	if err != nil {
		return err
	}
	changed, err := changedRows(connection.Exec("UPDATE sessions SET dismissed_failure_json=?2 WHERE session_id=?1 AND state=?3 AND last_error IS ?4 AND failure_generation=?5",
		sessionID, string(encoded), failure.State.AsStr(), failure.LastError, failure.Generation))
	if err != nil {
		return err
	}
	if changed != 1 {
		return errors.New("notification is no longer current")
	}
	return nil
}

// SessionResumeOptions is what a resume may change about the session it
// restarts. A nil AdditionalMounts or ResourceAllocation is no request.
type SessionResumeOptions struct {
	ProjectDirectory        *string
	RestoreUncommittedEdits bool
	MachineFingerprint      string // Capacity admission for a fresh placement only.
	RequireVerifiedMirror   bool
	FromHostReplacement     bool
	AdditionalMounts        *[]core.AdditionalMount
	ResourceAllocation      core.SessionResourceAllocation
	DiscardQueue            bool
	// RebindWorkspaceID moves the session and its detached drafts to this
	// workspace in the transaction that accepts the resume.
	RebindWorkspaceID *string
	// CommitGrant decides, inside the transaction that reopens a stopped
	// session's kept target and immediately before it commits, whether the
	// resume still goes ahead (false: a cancel won). Nil grants.
	CommitGrant func() bool
	// Durable asks the Resume to record its accepted retained-environment
	// repair in session_resume_intents before it acknowledges. Nil records
	// nothing (restart recovery, container upgrade, Move).
	Durable *SessionResumeDurable
}

func clearSubagentAutoSuspendAndParkedAt(tx Queryer, sessionID string) error {
	_, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.auto_suspended', '$.parked_at') WHERE child_session_id=?1", sessionID)
	return err
}
func ClearSubagentParkedAt(id string) error {
	_, err := submitDatabaseWrite("clear parked timestamp", func(c *Connection) (unitResult, error) {
		_, err := c.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.parked_at') WHERE child_session_id=?1", id)
		return unitResult{}, err
	})
	return err
}

// SaveParkedTopLevelSession records a top-level session as parked together
// with the native session its stopped worker was using, which the row does not
// carry after a /clear. A failed write leaves the record Running, and ordinary
// recovery starts its worker again.
func SaveParkedTopLevelSession(session *core.SessionRecord) error {
	copy := *session
	_, err := submitDatabaseWrite("save parked session", func(c *Connection) (unitResult, error) {
		if copy.State != core.SessionStateParked {
			return unitResult{}, fmt.Errorf("session %s is %s, not parked", copy.ID, copy.State.AsStr())
		}
		if err := validateSessionRecord(&copy); err != nil {
			return unitResult{}, err
		}
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		isSubagent, err := isSubagentWith(tx, copy.ID)
		if err != nil {
			return unitResult{}, err
		}
		if isSubagent {
			return unitResult{}, fmt.Errorf("session %s is a sub-agent", copy.ID)
		}
		if err := updateLifecycleFields(tx, &copy); err != nil {
			return unitResult{}, err
		}
		if copy.NativeSessionID != nil {
			if err := updateOneSession(tx, copy.ID, "UPDATE sessions SET native_session_id=?2 WHERE session_id=?1", copy.ID, *copy.NativeSessionID); err != nil {
				return unitResult{}, err
			}
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

func SaveParkedSubagentSession(session *core.SessionRecord, parkedAt string) error {
	copy := *session
	_, err := submitDatabaseWrite("save parked subagent", func(c *Connection) (unitResult, error) {
		if err := validateSessionRecord(&copy); err != nil {
			return unitResult{}, err
		}
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := updateLifecycleFields(tx, &copy); err != nil {
			return unitResult{}, err
		}
		n, err := changedRows(tx.Exec("UPDATE subagent_sessions SET record_json=json_set(json_remove(record_json, '$.auto_suspended'), '$.parked_at', ?2) WHERE child_session_id=?1", copy.ID, parkedAt))
		if err != nil {
			return unitResult{}, err
		}
		if n != 1 {
			return unitResult{}, fmt.Errorf("unknown sub-agent session %s", copy.ID)
		}
		return unitResult{}, tx.Commit()
	})
	return err
}
func RollbackAutoSuspendedClosing(previous *core.SessionRecord) error {
	copy := *previous
	_, err := submitDatabaseWrite("rollback auto suspend", func(c *Connection) (unitResult, error) {
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		current, err := loadSessionWith(tx, copy.ID, configuredSessionsRoot())
		if err != nil {
			return unitResult{}, err
		}
		if current == nil || current.State != core.SessionStateClosing || !sameRollbackSource(current, &copy) {
			return unitResult{}, errors.New("auto-suspend no longer owns the session")
		}
		var generation bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM session_suspend_generations WHERE session_id=?1)", copy.ID).Scan(&generation); err != nil {
			return unitResult{}, err
		}
		if generation {
			return unitResult{}, errors.New("auto-suspend generation still exists")
		}
		if err := updateLifecycleFields(tx, &copy); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE sessions SET close_kind=NULL, closing_consent=NULL WHERE session_id=?1", copy.ID); err != nil {
			return unitResult{}, err
		}
		if _, err := tx.Exec("UPDATE subagent_sessions SET record_json=json_remove(record_json, '$.auto_suspended') WHERE child_session_id=?1", copy.ID); err != nil {
			return unitResult{}, err
		}
		if err := settleRecipientKeep(tx, copy.ID); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}
