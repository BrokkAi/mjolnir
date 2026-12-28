// Port of mj-store/src/database/committed.rs.

// The writer publishes immutable records before acknowledging an operation.
//
// Connection-local triggers collect affected keys, including cascading
// deletes and writes made through another connection on the writer's
// goroutine. Keys are hints, never commit receipts: before a transaction
// commits we read the changed rows through it, refuse the commit if they do
// not make a valid state, and publish only actual differences once the
// operation returns. A rolled-back transaction therefore cannot publish a
// change, and an invalid change cannot commit.

package store

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"

	"modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// writerOperation is one accepted writer job: the (kind, key) pairs its
// writes touched in the store at path, and what the job will publish.
//
// Each transaction of the job computes the next publication from its own
// uncommitted view of the store, so the state that is checked, the state
// that commits and the state that is published are the same. A change the
// check rejects is rolled back and its caller gets the error: nothing
// invalid is stored, and the writer keeps serving.
type writerOperation struct {
	label        string
	path         string
	sessionsRoot string
	previous     *CommittedState
	// keys and unchecked are guarded by pending. unchecked holds the
	// connections whose open transaction changed a published record since it
	// was last checked.
	keys      map[[2]string]struct{}
	unchecked map[int64]struct{}
	// committing covers one transaction's check, its commit and next, so two
	// connections cannot record their results out of commit order. The
	// holder already has SQLite's write lock.
	committing sync.Mutex
	// next is what the job's commits so far publish, nil for no change.
	next  *CommittedState
	wakes committedMailboxWakes
}

// pending is Rust's thread-local PENDING. A writer runs one job at a time for
// its store, so the job in progress is kept per store path.
var pending = struct {
	sync.Mutex
	byPath map[string]*writerOperation
}{byPath: map[string]*writerOperation{}}

// changedRecordFunction is the SQL function the observer triggers call.
//
// Rust registers mj_changed_record(kind, key) on each connection as a
// closure over that connection's store path. modernc.org/sqlite registers
// functions for every connection the driver opens, so the Go function takes
// the connection as a leading argument: each connection's temporary triggers
// pass the number observeConnection gave it. The triggers and the function
// exist only on the connection, never in the durable schema.
const changedRecordFunction = "mj_changed_record"

func init() {
	sqlite.MustRegisterScalarFunction(changedRecordFunction, 3, changedRecord)
}

// observedConnection is what the triggers and hooks of one connection know
// about it.
type observedConnection struct {
	id   int64
	path string
	// outside is set while a lone statement runs that began when no writer
	// job was in progress. It belongs to no job, also when one starts while
	// the statement waits for the write lock. Guarded by pending.
	outside bool
}

// observedConnections finds a connection by the number its triggers pass. An
// entry goes away with its connection.
var observedConnections = struct {
	sync.Mutex
	last int64
	byID map[int64]*observedConnection
}{byID: map[int64]*observedConnection{}}

// operation is the writer job the connection's writes belong to, nil outside
// one. The caller holds pending.
func (o *observedConnection) operation() *writerOperation {
	if o.outside {
		return nil
	}
	return pending.byPath[o.path]
}

// beginOutsideJobs decides, once for a lone statement, whether it belongs to
// a writer job. It reports true when it does not; endOutsideJobs then ends
// the statement.
func (o *observedConnection) beginOutsideJobs() bool {
	pending.Lock()
	defer pending.Unlock()
	o.outside = o.operation() == nil
	return o.outside
}

func (o *observedConnection) endOutsideJobs() {
	pending.Lock()
	defer pending.Unlock()
	o.outside = false
}

// changedRecord records one changed (kind, key) for the job in progress on
// the store its trigger observes; outside a job it does nothing.
func changedRecord(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	id, ok := args[0].(int64)
	if !ok {
		return nil, fmt.Errorf("%s: invalid connection argument %T", changedRecordFunction, args[0])
	}
	kind, err := changedRecordText(args[1])
	if err != nil {
		return nil, err
	}
	key, err := changedRecordText(args[2])
	if err != nil {
		return nil, err
	}
	observedConnections.Lock()
	observed := observedConnections.byID[id]
	observedConnections.Unlock()
	if observed == nil {
		return int64(0), nil
	}
	pending.Lock()
	defer pending.Unlock()
	if operation := observed.operation(); operation != nil {
		operation.keys[[2]string{kind, key}] = struct{}{}
		operation.unchecked[id] = struct{}{}
	}
	return int64(0), nil
}

// changedRecordText is rusqlite's String conversion of a function argument.
func changedRecordText(value driver.Value) (string, error) {
	switch value := value.(type) {
	case string:
		return value, nil
	case []byte:
		return string(value), nil
	case nil:
		return "", errors.New("Invalid column type Null")
	case int64:
		return "", errors.New("Invalid column type Integer")
	case float64:
		return "", errors.New("Invalid column type Real")
	}
	return "", fmt.Errorf("Invalid column type %T", value)
}

// observedTables are the tables whose changes publish a record: table,
// record kind, and the column holding the record key.
var observedTables = [][3]string{
	{"session_restart_intents", "restart_intent", "session_id"},
	{"sessions", "session", "session_id"},
	{"session_contexts", "session", "session_id"},
	{"session_targets", "session", "session_id"},
	{"session_mounts", "session", "session_id"},
	{"session_mount_access", "session", "session_id"},
	{"session_checkpoints", "session", "session_id"},
	{"session_mirrors", "session", "session_id"},
	{"session_mirror_seals", "session", "session_id"},
	{"session_suspend_generations", "session", "session_id"},
	{"environment_bindings", "environment_owner", "session_id"},
	{"environments", "environment", "owner_session_id"},
	{"subagent_sessions", "relation", "child_session_id"},
	{"subagent_preference", "preference", "profile_id"},
	{"workspaces", "workspace", "workspace_id"},
	{"operator_away", "operator_away", "singleton"},
	{"mount_history", "mount_history", "host"},
	{"project_locations", "mount_history", "host"},
	{"host_container_sizes", "container_size", "host"},
	{"session_moves", "move", "session_id"},
	{"native_agents", "native_agent", "owner"},
	{"startup_steps", "startup", "session_id"},
	{"subagent_handbacks", "report", "child_session_id"},
	{"materialized_sessions", "turn", "session_id"},
	{"materialized_queued_prompts", "turn", "session_id"},
	{"api_events", "turn", "session_id"},
}

// observeConnection gives every writable connection the same observer. The
// collector is active only inside an accepted writer job and only for that
// job's database path.
func observeConnection(connection *Connection, path string) error {
	observedConnections.Lock()
	observedConnections.last++
	observed := &observedConnection{id: observedConnections.last, path: path}
	observedConnections.byID[observed.id] = observed
	observedConnections.Unlock()
	runtime.AddCleanup(connection, func(id int64) {
		observedConnections.Lock()
		delete(observedConnections.byID, id)
		observedConnections.Unlock()
	}, observed.id)
	for _, entry := range observedTables {
		table, kind, column := entry[0], entry[1], entry[2]
		// Observe tables that exist; opening a connection must not depend
		// on an unrelated optional table. Its own read/write still reports
		// damage.
		var exists bool
		if err := connection.QueryRow(
			"SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name=?1)",
			table,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		for _, trigger := range []struct {
			event      string
			references []string
		}{
			{"INSERT", []string{"NEW"}},
			{"DELETE", []string{"OLD"}},
			{"UPDATE", []string{"OLD", "NEW"}},
		} {
			// A projection page can resolve a form and raise an identical
			// form before committing, leaving the pending JSON unchanged.
			if table == "api_events" && trigger.event != "INSERT" {
				continue
			}
			var calls strings.Builder
			for _, reference := range trigger.references {
				var key string
				switch {
				case table == "project_locations":
					key = fmt.Sprintf("'project:' || CAST(%s.host AS TEXT)", reference)
				case kind == "native_agent":
					key = fmt.Sprintf("json_array(%s.owner, %s.child)", reference, reference)
				default:
					key = fmt.Sprintf("CAST(%s.%s AS TEXT)", reference, column)
				}
				fmt.Fprintf(&calls, "SELECT %s(%d, '%s', %s);", changedRecordFunction, observed.id, kind, key)
			}
			condition := ""
			switch {
			case table == "api_events":
				condition = " WHEN json_extract(NEW.body, '$.type') IN ('input_required', 'input_resolved')"
			case table == "materialized_sessions" && trigger.event == "UPDATE":
				condition = ` WHEN OLD.session_id IS NOT NEW.session_id
                   OR OLD.execution_state IS NOT NEW.execution_state
                   OR OLD.running_started_at_ms IS NOT NEW.running_started_at_ms
                   OR OLD.active_turn_json IS NOT NEW.active_turn_json
                   OR OLD.last_turn_outcome_json IS NOT NEW.last_turn_outcome_json
                   OR OLD.last_command_result_json IS NOT NEW.last_command_result_json
                   OR OLD.pending_elicitations_json IS NOT NEW.pending_elicitations_json`
			}
			if _, err := connection.Exec(fmt.Sprintf(
				"CREATE TEMP TRIGGER mj_observe_%s_%s AFTER %s ON main.%s%s\n                 BEGIN %s END;",
				table, trigger.event, trigger.event, table, condition, calls.String(),
			)); err != nil {
				return err
			}
		}
	}
	if err := connection.Raw(observed.hook); err != nil {
		return err
	}
	connection.observed = observed
	return nil
}

// hook makes SQLite itself refuse a commit that skipped the check, such as a
// write run through Query outside a transaction. The hooks cannot check the
// change themselves: SQLite forbids a commit hook to use its connection.
func (o *observedConnection) hook(driverConn any) error {
	hooks, ok := driverConn.(sqlite.HookRegisterer)
	if !ok {
		return fmt.Errorf("the SQLite driver connection %T has no commit hook", driverConn)
	}
	hooks.RegisterCommitHook(func() int32 {
		pending.Lock()
		operation := o.operation()
		refused := false
		if operation != nil {
			_, refused = operation.unchecked[o.id]
		}
		pending.Unlock()
		if !refused {
			return 0
		}
		slog.Error("a database write tried to commit without its state check; it was rolled back", "operation", operation.label)
		return 1
	})
	hooks.RegisterRollbackHook(func() {
		pending.Lock()
		defer pending.Unlock()
		if operation := o.operation(); operation != nil {
			delete(operation.unchecked, o.id)
		}
	})
	return nil
}

// operationToCheck is the writer job transaction belongs to, nil when the
// commit has nothing to check. Once a job has changed a published record,
// every later transaction that holds the write lock is checked too: part of a
// record can come from a table that has no trigger of its own.
func (c *Connection) operationToCheck(transaction *Transaction) *writerOperation {
	if c.observed == nil {
		return nil
	}
	pending.Lock()
	defer pending.Unlock()
	operation := c.observed.operation()
	if operation == nil || len(operation.keys) == 0 {
		return nil
	}
	if _, unchecked := operation.unchecked[c.observed.id]; !unchecked && !transaction.immediate {
		return nil
	}
	return operation
}

// commitChecked commits transaction once the state it leaves is known to be
// valid, and keeps that state for the job's publication.
func (c *Connection) commitChecked(transaction *Transaction) error {
	operation := c.operationToCheck(transaction)
	if operation == nil {
		return transaction.Tx.Commit()
	}
	operation.committing.Lock()
	defer operation.committing.Unlock()
	next, wakes, err := operation.prepare(transaction)
	if err != nil {
		// Some callers drop the error of a best-effort write.
		slog.Error("a database write was refused and rolled back", "operation", operation.label, "error", err)
		return errors.Join(
			fmt.Errorf("database refused %s and rolled its change back: %w", operation.label, err),
			transaction.Tx.Rollback(),
		)
	}
	pending.Lock()
	delete(operation.unchecked, c.observed.id)
	pending.Unlock()
	if err := transaction.Tx.Commit(); err != nil {
		return err
	}
	operation.next, operation.wakes = next, wakes
	return nil
}

func beginOperation(label, path string, previous *CommittedState) *writerOperation {
	pending.Lock()
	defer pending.Unlock()
	if _, nested := pending.byPath[path]; nested {
		panic("nested database writer operation")
	}
	operation := &writerOperation{
		label:        label,
		path:         path,
		sessionsRoot: sessionsRootFor(path),
		previous:     previous,
		keys:         map[[2]string]struct{}{},
		unchecked:    map[int64]struct{}{},
	}
	pending.byPath[path] = operation
	return operation
}

// finish ends the job and returns what it publishes, nil when nothing
// published changed.
func (o *writerOperation) finish(connection *Connection) (*CommittedState, committedMailboxWakes, error) {
	pending.Lock()
	delete(pending.byPath, o.path)
	pending.Unlock()
	if !connection.isAutocommit() {
		return nil, committedMailboxWakes{}, errors.New("writer job left a transaction open")
	}
	o.committing.Lock()
	defer o.committing.Unlock()
	return o.next, o.wakes, nil
}

type CommittedState struct {
	// Generation orders writers across daemon handoffs. Sequence orders
	// publications within a generation.
	Generation                  uint64
	RecoveryHolds               core.SnapshotMap[string, core.RecoveryHold]
	NativeArrivalSeq            int64
	Sequence                    uint64
	State                       core.StateState
	RetiredContainerAllocations RetiredContainerAllocations
	Moves                       core.SnapshotMap[string, core.MoveOperation]
	NativeAgents                core.SnapshotMap[string, core.SnapshotMap[string, core.NativeAgentSummary]]
	// StartupGroups, SubagentReports and Turns cache records only for retained
	// (active, non-parked) sessions so historical stopped and parked records
	// are read from SQLite on demand instead of remaining pinned in daemon
	// memory. A retained session with no record has no entry.
	StartupGroups   core.SnapshotMap[string, StartupGroupStatus]
	SubagentReports core.SnapshotMap[string, core.SubagentReport]
	Turns           core.SnapshotMap[string, CommittedTurn]
	// WaitRevisions: only this session's committed wait inputs advance this
	// token.
	WaitRevisions core.SnapshotMap[string, uint64]
	// Workspaces includes active session counts. The published slice is read-only.
	Workspaces WorkspaceListing
}

// StartupStatus returns the published status when it is authoritative.
// Offline readers and historical sessions must read SQLite instead.
func (c *CommittedState) StartupStatus(sessionID string) (*StartupGroupStatus, bool) {
	if c == nil {
		return nil, false
	}
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return nil, true
	}
	if !SessionRuntimeStateRetained(record) {
		return nil, false
	}
	return c.StartupGroups.GetShared(sessionID), true
}

type CommittedTurn struct {
	State             MaterializedTurnState
	QueuedCommandIDs  []string
	LastCommandResult *core.CommandResult
	// FailedMessage is read once when a failed turn changes, never on each
	// observation.
	FailedMessage    *string
	PendingFormTimes map[string]int64
	PendingFormSeqs  map[string]uint64
}

// Equal is the derived PartialEq.
func (t *CommittedTurn) Equal(other *CommittedTurn) bool {
	if t == nil || other == nil {
		return t == other
	}
	return reflect.DeepEqual(t.State, other.State) &&
		slices.Equal(t.QueuedCommandIDs, other.QueuedCommandIDs) &&
		committedRecordEqual(t.LastCommandResult, other.LastCommandResult) &&
		committedOptionalEqual(t.FailedMessage, other.FailedMessage) &&
		maps.Equal(t.PendingFormTimes, other.PendingFormTimes) &&
		maps.Equal(t.PendingFormSeqs, other.PendingFormSeqs)
}

// committedOptionalEqual is Option<T> equality on pointers.
func committedOptionalEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// committedRecordEqual is Option<&T> equality on records, by value.
func committedRecordEqual[T any](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a == b || reflect.DeepEqual(*a, *b)
}

// committedStrings collects one text column, as Rust collects a query_map
// before reading anything else on the connection.
func committedStrings(connection Queryer, query string, args ...any) ([]string, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// committedTurnRead is CommittedTurn::read: the session's turn record, nil
// when it has no projection row. previous is the published record, whose
// failed message is reused while the failed turn is unchanged.
func committedTurnRead(connection Queryer, id string, previous *CommittedTurn) (*CommittedTurn, error) {
	state, lastCommandResult, err := readMaterializedTurnAndCommandResult(connection, id)
	if err != nil || state == nil {
		return nil, err
	}
	var failedMessage *string
	if turn := state.LastTurnOutcome; turn != nil {
		if _, _, failed := core.FailedTurn(turn, nil); failed {
			switch {
			case previous != nil && reflect.DeepEqual(previous.State.LastTurnOutcome, state.LastTurnOutcome):
				failedMessage = previous.FailedMessage
			case turn.TurnStartPosition != nil:
				failedMessage, err = lastMaterializedAgentMessageWithin(connection, id, *turn.TurnStartPosition, turn.CompletedOrdinal)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	requests, err := committedStrings(connection,
		`SELECT json_extract(request.value, '$.id')
             FROM materialized_sessions AS session, json_each(session.pending_elicitations_json) AS request
             WHERE session.session_id = ?1`, id)
	if err != nil {
		return nil, err
	}
	pendingFormTimes := map[string]int64{}
	pendingFormSeqs := map[string]uint64{}
	for _, request := range requests {
		// An ID may be reused after a response. Within the current
		// request, later body updates preserve when it was raised.
		var raised int64
		var seq uint64
		err := connection.QueryRow(`SELECT seq, recorded_at_ms FROM api_events
                     WHERE session_id = ?1
                       AND json_extract(body, '$.type') = 'input_required'
                       AND json_extract(body, '$.data.request.id') = ?2
                       AND seq > COALESCE((
                           SELECT MAX(seq) FROM api_events
                           WHERE session_id = ?1
                             AND json_extract(body, '$.type') = 'input_resolved'
                             AND json_extract(body, '$.data.elicitation_id') = ?2
                       ), 0)
                     ORDER BY seq LIMIT 1`, id, request).Scan(&seq, &raised)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		pendingFormTimes[request] = raised
		pendingFormSeqs[request] = seq
	}
	queuedCommandIDs, err := readMaterializedQueuedCommandIDs(connection, id)
	if err != nil {
		return nil, err
	}
	return &CommittedTurn{
		State:             *state,
		QueuedCommandIDs:  queuedCommandIDs,
		LastCommandResult: lastCommandResult,
		FailedMessage:     failedMessage,
		PendingFormTimes:  pendingFormTimes,
		PendingFormSeqs:   pendingFormSeqs,
	}, nil
}

// SessionRuntimeStateRetained reports whether a session's runtime records are
// cached in CommittedState.
func SessionRuntimeStateRetained(record *core.SessionRecord) bool {
	return record != nil && record.State.IsActive() && record.State != core.SessionStateParked
}

// refreshRuntimeRecords returns IDs whose cached record changed or whose
// durable inputs changed directly while their session was uncached.
func refreshRuntimeRecords[T any](
	sessions core.SnapshotMap[string, core.SessionRecord],
	records *core.SnapshotMap[string, T],
	retentionKeys, directKeys map[string]struct{},
	load func(id string, previous *T) (*T, error),
	equal func(a, b *T) bool,
) ([]string, error) {
	keys := directKeys
	if len(retentionKeys) != 0 {
		keys = maps.Clone(directKeys)
		maps.Copy(keys, retentionKeys)
	}
	var changedIDs []string
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		record := sessions.GetShared(key)
		retained := SessionRuntimeStateRetained(record)
		previous := records.GetShared(key)
		var next *T
		if retained {
			var err error
			next, err = load(key, previous)
			if err != nil {
				return nil, err
			}
		}
		recordChanged := !equal(previous, next)
		if recordChanged {
			if next != nil {
				records.InsertShared(key, *next)
			} else {
				records.RemoveShared(key)
			}
		} else if record != nil && !retained {
			_, recordChanged = directKeys[key]
		}
		if recordChanged {
			changedIDs = append(changedIDs, key)
		}
	}
	return changedIDs, nil
}

// committedStateBootstrap is CommittedState::bootstrap: every published
// record, read from one snapshot when the writer starts.
func committedStateBootstrap(connection *Connection, sessionsRoot string) (*CommittedState, error) {
	transaction, err := connection.BeginWith(TransactionDeferred)
	if err != nil {
		return nil, err
	}
	defer transaction.Rollback()
	var retainedIDs []string
	state, err := loadStateWith(transaction, sessionsRoot, &retainedIDs)
	if err != nil {
		return nil, err
	}
	turns := core.NewSnapshotMap[string, CommittedTurn]()
	startupGroups := core.NewSnapshotMap[string, StartupGroupStatus]()
	startupGroupStatement, err := transaction.Prepare(startupStatusQuery)
	if err != nil {
		return nil, err
	}
	defer startupGroupStatement.Close()
	subagentReports := core.NewSnapshotMap[string, core.SubagentReport]()
	for _, sessionID := range retainedIDs {
		turn, err := committedTurnRead(transaction, sessionID, nil)
		if err != nil {
			return nil, err
		}
		if turn != nil {
			turns.InsertShared(sessionID, *turn)
		}
		group, err := loadStartupStatusWith(transaction, startupGroupStatement, sessionID, nil)
		if err != nil {
			return nil, err
		}
		if group != nil {
			startupGroups.Insert(sessionID, *group)
		}
		report, err := loadSubagentReportWith(transaction, sessionID)
		if err != nil {
			return nil, err
		}
		if report != nil {
			subagentReports.Insert(sessionID, *report)
		}
	}
	operations, err := loadMoveOperationsWith(transaction)
	if err != nil {
		return nil, err
	}
	moves := core.NewSnapshotMap[string, core.MoveOperation]()
	for _, operation := range operations {
		moves.Insert(operation.Selection.SessionID, operation)
	}
	var nativeSeq int64
	if err := transaction.QueryRow("SELECT coalesce(max(seq),0) FROM activity_native_arrivals").Scan(&nativeSeq); err != nil {
		return nil, err
	}
	nativeAgents, err := committedNativeAgents(transaction)
	if err != nil {
		return nil, err
	}
	workspaces, err := workspaceListingWith(transaction)
	if err != nil {
		return nil, err
	}
	retired, err := loadRetiredContainerAllocationsWith(transaction)
	if err != nil {
		return nil, err
	}
	holdIDs, err := committedStrings(transaction, "SELECT session_id FROM session_restart_intents WHERE container_upgrade_json IS NOT NULL UNION SELECT session_id FROM sessions WHERE destroy_started=1")
	if err != nil {
		return nil, err
	}
	var holds core.SnapshotMap[string, core.RecoveryHold]
	for _, id := range holdIDs {
		present, d, err := recoveryHoldWith(transaction, id)
		if err != nil {
			return nil, err
		}
		if present {
			holds.Insert(id, d)
		}
	}
	return &CommittedState{
		RecoveryHolds:               holds,
		RetiredContainerAllocations: retired,
		Sequence:                    0,
		State:                       state,
		Workspaces:                  workspaces,
		Moves:                       moves,
		NativeAgents:                nativeAgents,
		NativeArrivalSeq:            nativeSeq,
		StartupGroups:               startupGroups,
		SubagentReports:             subagentReports,
		Turns:                       turns,
		WaitRevisions:               core.NewSnapshotMap[string, uint64](),
	}, nil
}

// committedNativeAgents is every published native agent summary, by owner
// and child.
func committedNativeAgents(transaction *Transaction) (core.SnapshotMap[string, core.SnapshotMap[string, core.NativeAgentSummary]], error) {
	nativeAgents := core.NewSnapshotMap[string, core.SnapshotMap[string, core.NativeAgentSummary]]()
	rows, err := transaction.Query("SELECT owner, child, body FROM native_agents WHERE staging=0")
	if err != nil {
		return nativeAgents, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, child, body string
		if err := rows.Scan(&owner, &child, &body); err != nil {
			return nativeAgents, err
		}
		var view core.NativeAgentView
		if err := json.Unmarshal([]byte(body), &view); err != nil {
			return nativeAgents, err
		}
		children, _ := nativeAgents.Get(owner)
		children.Insert(child, core.NativeAgentSummaryOf(&view))
		nativeAgents.Insert(owner, children)
	}
	return nativeAgents, rows.Err()
}

type committedMailboxWakes struct {
	mailboxTargets []string
	reportTargets  []string
	questions      bool
}

func (w *committedMailboxWakes) emit() {
	for _, id := range w.mailboxTargets {
		NotifyMailboxTargetChanged(id)
	}
	for _, id := range w.reportTargets {
		NotifyReportTargetChanged(id)
	}
	if w.questions {
		NotifySubagentQuestionsChanged()
	}
}

// prepare reads every record the job has changed, as transaction would commit
// it, and returns the state to publish: nil when nothing published changed.
// The writer owns the sole write lane, so no later job can overtake it.
func (o *writerOperation) prepare(transaction *Transaction) (*CommittedState, committedMailboxWakes, error) {
	pending.Lock()
	keys := slices.SortedFunc(maps.Keys(o.keys), func(a, b [2]string) int {
		if order := strings.Compare(a[0], b[0]); order != 0 {
			return order
		}
		return strings.Compare(a[1], b[1])
	})
	pending.Unlock()
	var wakes committedMailboxWakes
	next, err := changedCommittedState(transaction, o.previous, keys, o.sessionsRoot, &wakes)
	return next, wakes, err
}

// changedCommittedState is previous with the records named by keys read again
// from transaction. Nil when none of them differ.
func changedCommittedState(transaction *Transaction, previous *CommittedState, keys [][2]string, sessionsRoot string, wakes *committedMailboxWakes) (*CommittedState, error) {
	var interns *sessionInterns
	state := previous.State
	refreshWorkspaces := false
	// The plain maps of the published state are shared; each is copied
	// before its first edit.
	policiesOwned := false
	moves := previous.Moves
	nativeSeq := previous.NativeArrivalSeq
	nativeAgents := previous.NativeAgents
	startupGroups := previous.StartupGroups
	subagentReports := previous.SubagentReports
	turns := previous.Turns
	changedHistory := core.NewStateState()
	var mountHistory map[string][]string
	changed := false
	relations := map[string]struct{}{}
	addChildren := func(parent string) error {
		children, err := committedStrings(transaction,
			"SELECT child_session_id FROM subagent_sessions WHERE parent_session_id=?1", parent)
		for _, child := range children {
			relations[child] = struct{}{}
		}
		return err
	}
	retentionKeys := map[string]struct{}{}
	directStartupKeys := map[string]struct{}{}
	directReportKeys := map[string]struct{}{}
	directTurnKeys := map[string]struct{}{}
	retiredAllocations := previous.RetiredContainerAllocations
	holds := previous.RecoveryHolds
	holdKeys := map[string]struct{}{}
	environmentOwners := map[string]struct{}{}
	for _, change := range keys {
		if change[0] == "session" || change[0] == "environment" {
			environmentOwners[change[1]] = struct{}{}
		}
	}
	for _, change := range keys {
		kind, key := change[0], change[1]
		// Borrowers already have a non-owner binding, so only their own binding
		// changes, not the owner's phase, can change their answer.
		if (kind == "session" || kind == "environment" || kind == "environment_owner") && holds.GetShared(key) != nil {
			holdKeys[key] = struct{}{}
		}
		switch kind {
		case "restart_intent":
			holdKeys[key] = struct{}{}
		case "turn":
			directTurnKeys[key] = struct{}{}
		case "move":
			operation, err := loadMoveOperationWith(transaction, key)
			if err != nil {
				return nil, err
			}
			if !committedRecordEqual(moves.GetShared(key), operation) {
				if operation != nil {
					moves.Insert(key, *operation)
				} else {
					moves.Remove(key)
				}
				changed = true
			}
		case "native_agent":
			var pair []string
			if err := json.Unmarshal([]byte(key), &pair); err != nil {
				return nil, err
			}
			if len(pair) != 2 {
				return nil, fmt.Errorf("invalid length %d, expected a tuple of size 2", len(pair))
			}
			owner, child := pair[0], pair[1]
			var body *string
			err := transaction.QueryRow(
				"SELECT body FROM native_agents WHERE owner=?1 AND child=?2 AND staging=0",
				owner, child,
			).Scan(&body)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			var summary *core.NativeAgentSummary
			if body != nil {
				var view core.NativeAgentView
				if err := json.Unmarshal([]byte(*body), &view); err != nil {
					return nil, err
				}
				value := core.NativeAgentSummaryOf(&view)
				summary = &value
			}
			var old *core.NativeAgentSummary
			if children := nativeAgents.GetShared(owner); children != nil {
				old = children.GetShared(child)
			}

			if !committedRecordEqual(old, summary) {
				nativeSeq, err = recordNativeArrivals(transaction, old, summary, nativeSeq)
				if err != nil {
					return nil, err
				}
				if summary != nil {
					children, _ := nativeAgents.Get(owner)
					children.Insert(child, *summary)
					nativeAgents.Insert(owner, children)
				} else if children := nativeAgents.GetShared(owner); children != nil {
					updated := *children
					updated.Remove(child)
					if updated.IsEmpty() {
						nativeAgents.Remove(owner)
					} else {
						nativeAgents.Insert(owner, updated)
					}
				}
				changed = true
			}
		case "session":
			var storedKind *string
			var destroyStarted bool
			if _, err := valuesOptional(transaction.QueryRow("SELECT close_kind,destroy_started FROM sessions WHERE session_id=?1", key).Scan(&storedKind, &destroyStarted)); err != nil {
				return nil, err
			}
			if destroyStarted {
				holdKeys[key] = struct{}{}
			}
			var closeKind *core.CloseKind
			if storedKind != nil {
				if kind, ok := core.CloseKindFromStored(*storedKind); ok {
					closeKind = &kind
				}
			}
			oldKind, hadKind := state.CloseKinds.Get(key)
			if hadKind != (closeKind != nil) || (closeKind != nil && oldKind != *closeKind) {
				if closeKind != nil {
					state.CloseKinds.Insert(key, *closeKind)
				} else {
					state.CloseKinds.Remove(key)
				}
				if wakes != nil {
					wakes.mailboxTargets = append(wakes.mailboxTargets, key)
				}
				changed = true
			}
			// Most writes (drafts, titles, lifecycle fields) leave the
			// project and runtime unchanged: reuse this record's values.
			// Only a changed value consults the pool over all sessions.
			previousRecord := state.Sessions.GetShared(key)
			local, err := sessionInternsFromRecord(previousRecord)
			if err != nil {
				return nil, err
			}
			record, err := loadSessionInternedWith(transaction, key, local, sessionsRoot)
			if err != nil {
				return nil, err
			}
			newSharedValue := false
			if record != nil {
				var oldProject *core.ProjectBundleSnapshot
				var oldRuntime *core.TargetRuntimeSettings
				if previousRecord != nil {
					oldProject, oldRuntime = previousRecord.Project, previousRecord.TargetRuntime
				}
				newSharedValue = (record.Project != nil && (previousRecord == nil || oldProject != record.Project)) ||
					(record.TargetRuntime != nil && (previousRecord == nil || oldRuntime != record.TargetRuntime))
			}
			if newSharedValue {
				if interns == nil {
					if interns, err = sessionInternsFromState(&state); err != nil {
						return nil, err
					}
				}
				if err := interns.share(record); err != nil {
					return nil, err
				}
			}
			// Even a retired session with no typed record can keep the
			// default workspace visible until its last stored row is gone.
			if previousRecord == nil || record == nil || previousRecord.WorkspaceID != record.WorkspaceID ||
				previousRecord.State.IsActive() != record.State.IsActive() {
				refreshWorkspaces = true
			}
			membershipChanged := (previousRecord != nil) != (record != nil)
			retentionChanged := SessionRuntimeStateRetained(previousRecord) != SessionRuntimeStateRetained(record)
			if !committedRecordEqual(previousRecord, record) {
				if record != nil {
					state.Sessions.Insert(key, *record)
				} else {
					state.Sessions.Remove(key)
				}
				changed = true
			}
			if retentionChanged {
				retentionKeys[key] = struct{}{}
			}
			// A formerly unsupported parent/child may now be readable.
			// Re-evaluate only its indexed relationships, not all history.
			if membershipChanged {
				children, err := committedStrings(transaction, `SELECT child_session_id FROM subagent_sessions
                         WHERE parent_session_id=?1 OR child_session_id=?1`, key)
				if err != nil {
					return nil, err
				}
				for _, child := range children {
					relations[child] = struct{}{}
				}
			}
		case "environment":
		case "environment_owner":
			owner, err := sessionEnvironmentOwnerWith(transaction, key)
			if err != nil {
				return nil, err
			}
			if !committedOptionalEqual(state.EnvironmentOwners.GetShared(key), owner) {
				if owner != nil {
					state.EnvironmentOwners.Insert(key, *owner)
				} else {
					state.EnvironmentOwners.Remove(key)
				}
				changed = true
				// What a session may spawn depends on whether it owns its
				// environment.
				if err := addChildren(key); err != nil {
					return nil, err
				}
			}
		case "relation":
			relations[key] = struct{}{}
			if err := addChildren(key); err != nil {
				return nil, err
			}
		case "workspace":
			refreshWorkspaces = true
		case "operator_away":
			var presence core.OperatorPresence
			if err := transaction.QueryRow("SELECT away,revision FROM operator_away WHERE singleton=1").
				Scan(&presence.Away, &presence.Revision); err != nil {
				return nil, err
			}
			if state.OperatorPresence != presence {
				state.OperatorPresence = presence
				changed = true
			}
		case "preference":
			var text *string
			err := transaction.QueryRow("SELECT policy FROM subagent_preference WHERE profile_id=?1", key).Scan(&text)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			var policy *core.SubagentPolicy
			if text != nil {
				parsed, err := core.ParseStoredPolicy(*text)
				if err != nil {
					return nil, err
				}
				policy = &parsed
			}
			var prior *core.SubagentPolicy
			if value, ok := state.LastSubagentPolicies[key]; ok {
				prior = &value
			}
			if !committedRecordEqual(prior, policy) {
				if !policiesOwned {
					state.LastSubagentPolicies = maps.Clone(state.LastSubagentPolicies)
					if state.LastSubagentPolicies == nil {
						state.LastSubagentPolicies = map[string]core.SubagentPolicy{}
					}
					policiesOwned = true
				}
				if policy != nil {
					state.LastSubagentPolicies[key] = *policy
				} else {
					delete(state.LastSubagentPolicies, key)
				}
				changed = true
			}
		case "mount_history":
			if mountHistory == nil {
				var err error
				mountHistory, err = readMountHistory(transaction)
				if err != nil {
					return nil, err
				}
			}
			var paths *[]string
			if found := mountHistory[key]; len(found) > 0 {
				paths = &found
			}
			current := state.MountHistory.GetShared(key)
			if !committedRecordEqual(current, paths) {
				if paths != nil {
					changedHistory.MountHistory.Insert(key, slices.Clone(*paths))
					state.MountHistory.Insert(key, *paths)
				} else {
					state.MountHistory.Remove(key)
				}
				changed = true
			}
		case "container_size":
			var cpus, memoryBytes int64
			var size *core.HostContainerSize
			err := transaction.QueryRow("SELECT cpus, memory_bytes FROM host_container_sizes WHERE host=?1", key).
				Scan(&cpus, &memoryBytes)
			switch {
			case err == nil:
				size = &core.HostContainerSize{Cpus: uint64(cpus), MemoryBytes: uint64(memoryBytes)}
			case !errors.Is(err, sql.ErrNoRows):
				return nil, err
			}
			if !committedOptionalEqual(state.ContainerSizes.GetShared(key), size) {
				if size != nil {
					changedHistory.ContainerSizes.Insert(key, *size)
					state.ContainerSizes.Insert(key, *size)
				} else {
					state.ContainerSizes.Remove(key)
				}
				changed = true
			}
		case "startup":
			directStartupKeys[key] = struct{}{}
		case "report":
			directReportKeys[key] = struct{}{}
		default:
			return nil, fmt.Errorf("unknown committed record kind %s", kind)
		}
	}
	workspaces := previous.Workspaces
	if refreshWorkspaces {
		listing, err := workspaceListingWith(transaction)
		if err != nil {
			return nil, err
		}
		if !committedRecordEqual(&workspaces, &listing) {
			workspaces = listing
			changed = true
		}
	}
	startupChanges, err := refreshRuntimeRecords(state.Sessions, &startupGroups, retentionKeys, directStartupKeys,
		func(key string, _ *StartupGroupStatus) (*StartupGroupStatus, error) {
			return loadLatestStartupStatusWith(transaction, key)
		}, committedRecordEqual[StartupGroupStatus])
	if err != nil {
		return nil, err
	}
	reportChanges, err := refreshRuntimeRecords(state.Sessions, &subagentReports, retentionKeys, directReportKeys,
		func(key string, _ *core.SubagentReport) (*core.SubagentReport, error) {
			return loadSubagentReportWith(transaction, key)
		}, committedRecordEqual[core.SubagentReport])
	if err != nil {
		return nil, err
	}
	turnChanges, err := refreshRuntimeRecords(state.Sessions, &turns, retentionKeys, directTurnKeys,
		func(key string, previous *CommittedTurn) (*CommittedTurn, error) {
			return committedTurnRead(transaction, key, previous)
		}, (*CommittedTurn).Equal)
	if err != nil {
		return nil, err
	}
	changed = changed || len(startupChanges) > 0 || len(reportChanges) > 0 || len(turnChanges) > 0
	for _, key := range slices.Sorted(maps.Keys(relations)) {
		var text, category *string
		err := transaction.QueryRow(`SELECT c.record_json, `+storedSubagentCategorySQL+`
             FROM subagent_sessions c WHERE c.child_session_id=?1`, key).Scan(&text, &category)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var relation *core.SubagentMetadata
		if text != nil {
			var record core.SubagentRecord
			if err := json.Unmarshal([]byte(*text), &record); err != nil {
				return nil, err
			}
			if state.Sessions.ContainsKey(key) && state.Sessions.ContainsKey(record.ParentSessionID) {
				metadata := subagentMetadataWithCategory(&record, category)
				relation = &metadata
			}
		}
		if !committedRecordEqual(state.Subagents.GetShared(key), relation) {
			if relation != nil {
				state.Subagents.Insert(key, *relation)
			} else {
				state.Subagents.Remove(key)
			}
			changed = true
			// What a session may spawn depends on its own relation too.
			if err := addChildren(key); err != nil {
				return nil, err
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(relations)) {
		if err := state.ValidateSubagent(key); err != nil {
			return nil, err
		}
	}
	if err := changedHistory.Validate(); err != nil {
		return nil, err
	}
	waitRevisions := previous.WaitRevisions
	next := previous.Sequence + 1
	for id, record := range previous.State.Sessions.Changes(state.Sessions, committedRecordEqual[core.SessionRecord]) {
		waitRevisions.InsertShared(id, next)
		if wakes == nil {
			continue
		}
		old := previous.State.Sessions.GetShared(id)
		stateChanged := (old == nil) != (record == nil) || (old != nil && old.State != record.State)
		if stateChanged || (old != nil && (old.Archived != record.Archived || old.LastProfile != record.LastProfile || !committedRecordEqual(old.LastError, record.LastError))) {
			wakes.mailboxTargets = append(wakes.mailboxTargets, id)
		}
		// A child state transition can atomically settle a pooled oracle
		// and enqueue the combined answer to its parent.
		if stateChanged {
			relation := state.Subagents.GetShared(id)
			if relation == nil {
				relation = previous.State.Subagents.GetShared(id)
			}
			if relation != nil {
				wakes.mailboxTargets = append(wakes.mailboxTargets, relation.ParentSessionID)
			}
		}
		if stateChanged && ((record != nil && (record.State == core.SessionStateRunning || record.State == core.SessionStateDisconnected || record.State == core.SessionStateProvisioning || record.State == core.SessionStateCheckpointing || record.State == core.SessionStateParked)) ||
			state.Subagents.GetShared(id) != nil || previous.State.Subagents.GetShared(id) != nil) {
			wakes.questions = true
		}
	}
	for id, relation := range previous.State.Subagents.Changes(state.Subagents, committedRecordEqual[core.SubagentMetadata]) {
		waitRevisions.InsertShared(id, next)
		if wakes == nil {
			continue
		}
		wakes.mailboxTargets = append(wakes.mailboxTargets, id)
		if old := previous.State.Subagents.GetShared(id); old != nil {
			wakes.mailboxTargets = append(wakes.mailboxTargets, old.ParentSessionID)
		}
		if relation != nil {
			wakes.mailboxTargets = append(wakes.mailboxTargets, relation.ParentSessionID)
		}
	}
	for _, id := range startupChanges {
		waitRevisions.InsertShared(id, next)
		if wakes != nil {
			wakes.mailboxTargets = append(wakes.mailboxTargets, id)
		}
	}
	for _, id := range reportChanges {
		waitRevisions.InsertShared(id, next)
		if wakes != nil {
			wakes.reportTargets = append(wakes.reportTargets, id)
		}
	}
	for _, id := range turnChanges {
		waitRevisions.InsertShared(id, next)
	}
	for _, id := range slices.Sorted(maps.Keys(environmentOwners)) {
		var allocations *retiredContainerAllocations
		if !state.Sessions.ContainsKey(id) {
			var err error
			if allocations, err = retiredContainerAllocationsWith(transaction, id); err != nil {
				return nil, err
			}
		}
		if !committedRecordEqual(retiredAllocations.GetShared(id), allocations) {
			if allocations != nil {
				retiredAllocations.Insert(id, *allocations)
			} else {
				retiredAllocations.Remove(id)
			}
			changed = true
		}
	}
	for id := range holdKeys {
		present, d, err := recoveryHoldWith(transaction, id)
		if err != nil {
			return nil, err
		}
		if old, ok := holds.Get(id); ok != present || old != d {
			changed = true
			if present {
				holds.Insert(id, d)
			} else {
				holds.Remove(id)
			}
		}
	}
	if !changed {
		return nil, nil
	}
	return &CommittedState{
		RecoveryHolds:               holds,
		Generation:                  previous.Generation,
		Sequence:                    next,
		RetiredContainerAllocations: retiredAllocations,
		State:                       state,
		Workspaces:                  workspaces,
		Moves:                       moves,
		NativeAgents:                nativeAgents,
		NativeArrivalSeq:            nativeSeq,
		StartupGroups:               startupGroups,
		SubagentReports:             subagentReports,
		Turns:                       turns,
		WaitRevisions:               waitRevisions,
	}, nil
}
