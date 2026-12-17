// Port of mj-store/src/database/committed.rs.

// The writer publishes immutable records before acknowledging an operation.
//
// The store's triggers collect affected keys, including cascading deletes and
// writes made through another connection on the writer's goroutine. Keys are
// hints, never commit receipts: before a transaction
// commits we read the changed rows through it, refuse the commit if they do
// not make a valid state, and publish only actual differences once the
// operation returns. A rolled-back transaction therefore cannot publish a
// change, and an invalid change cannot commit.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// writerOperation is one accepted writer job on the store at path: the
// (kind, key) pairs its writes touched, and what the job will publish.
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
	// committing covers one transaction's check, its commit and what they
	// leave here, so two connections cannot record their results out of
	// commit order. The holder already holds the store's write lock.
	committing sync.Mutex
	keys       map[[2]string]struct{}
	// next is what the job's commits so far publish, nil for no change.
	next  *CommittedState
	wakes committedMailboxWakes
}

// pending is the writer job in progress on each store, by path. A writer runs
// one job at a time for its store. A transaction that a connection to the same
// store begins meanwhile belongs to that job.
var pending = struct {
	sync.Mutex
	byPath map[string]*writerOperation
}{byPath: map[string]*writerOperation{}}

// writerOperation is the job a transaction that begins now belongs to.
func (c *Connection) writerOperation() *writerOperation {
	pending.Lock()
	defer pending.Unlock()
	return pending.byPath[c.database.location]
}

// changedRecords is what the transaction has changed so far, which the
// store's triggers collected (captureChanges), and the number the server gave
// it, empty when it has written nothing.
func changedRecords(transaction *Transaction) (changed [][2]string, number string, err error) {
	changed, err = valuesQueryMap(transaction, `SELECT kind, key FROM pg_temp.mj_changed
		UNION ALL SELECT '', coalesce(pg_current_xact_id_if_assigned()::text, '')`, nil,
		func(rows *sql.Rows) (record [2]string, err error) {
			err = rows.Scan(&record[0], &record[1])
			return record, err
		})
	changed = slices.DeleteFunc(changed, func(record [2]string) bool {
		if record[0] == "" {
			number = record[1]
		}
		return record[0] == ""
	})
	return changed, number, err
}

// commitChecked commits transaction once the state it leaves is known to be
// valid, keeps that state for the job's publication, and records in the same
// transaction what changed, for whoever else follows this store.
func (c *Connection) commitChecked(transaction *Transaction) error {
	if transaction.snapshot {
		return transaction.Tx.Commit()
	}
	fail := func(err error) error {
		return errors.Join(err, transaction.Tx.Rollback())
	}
	changed, number, err := changedRecords(transaction)
	if err != nil {
		return fail(fmt.Errorf("read what the transaction changed: %w", err))
	}
	operation := transaction.operation
	if operation != nil {
		operation.committing.Lock()
		defer operation.committing.Unlock()
	}
	// Once a job has changed a published record, every later transaction of
	// it is checked too: part of a record can come from a table that has no
	// trigger of its own.
	var next *CommittedState
	var wakes committedMailboxWakes
	checked := operation != nil && len(operation.keys)+len(changed) > 0
	if checked {
		keys := maps.Clone(operation.keys)
		for _, record := range changed {
			keys[record] = struct{}{}
		}
		next, wakes, err = operation.prepare(transaction, keys)
		if err != nil {
			// Some callers drop the error of a best-effort write.
			slog.Error("a database write was refused and rolled back", "operation", operation.label, "error", err)
			return fail(fmt.Errorf("database refused %s and rolled its change back: %w", operation.label, err))
		}
	}
	if len(changed) > 0 {
		if _, err := transaction.Exec(`INSERT INTO mj_change_outbox(kind, key)
			SELECT kind, key FROM pg_temp.mj_changed ORDER BY kind, key;
			SET LOCAL mj.checked = on`); err != nil {
			return fail(fmt.Errorf("record what the transaction changed: %w", err))
		}
	}
	if err := c.database.commitAnswered(transaction.Tx, number); err != nil {
		return err
	}
	if checked {
		for _, record := range changed {
			operation.keys[record] = struct{}{}
		}
		operation.next, operation.wakes = next, wakes
	}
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
	if connection.open != nil {
		return nil, committedMailboxWakes{}, errors.New("writer job left a transaction open")
	}
	o.committing.Lock()
	defer o.committing.Unlock()
	return o.next, o.wakes, nil
}

type CommittedState struct {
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
		maps.Equal(t.PendingFormTimes, other.PendingFormTimes)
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
		`SELECT request.value->>'id'
             FROM materialized_sessions AS session, mj_elements(mj_json(session.pending_elicitations_json)) AS request(value)
             WHERE session.session_id = $1`, id)
	if err != nil {
		return nil, err
	}
	pendingFormTimes := map[string]int64{}
	for _, request := range requests {
		// An ID may be reused after a response. Within the current
		// request, later body updates preserve when it was raised.
		var raised int64
		err := connection.QueryRow(`SELECT recorded_at_ms FROM api_events
                     WHERE session_id = $1
                       AND (mj_json(body)->>'type') = 'input_required'
                       AND (mj_json(body)#>>'{data,request,id}') = $2
                       AND seq > COALESCE((
                           SELECT MAX(seq) FROM api_events
                           WHERE session_id = $1
                             AND (mj_json(body)->>'type') = 'input_resolved'
                             AND (mj_json(body)#>>'{data,elicitation_id}') = $2
                       ), 0)
                     ORDER BY seq LIMIT 1`, id, request).Scan(&raised)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		pendingFormTimes[request] = raised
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
	transaction, err := connection.BeginSnapshot()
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
	retired, err := loadRetiredContainerAllocationsWith(transaction)
	if err != nil {
		return nil, err
	}
	return &CommittedState{
		RetiredContainerAllocations: retired,
		Sequence:                    0,
		State:                       state,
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
func (o *writerOperation) prepare(transaction *Transaction, changed map[[2]string]struct{}) (*CommittedState, committedMailboxWakes, error) {
	keys := slices.SortedFunc(maps.Keys(changed), func(a, b [2]string) int {
		if order := strings.Compare(a[0], b[0]); order != 0 {
			return order
		}
		return strings.Compare(a[1], b[1])
	})
	var wakes committedMailboxWakes
	next, err := changedCommittedState(transaction, o.previous, keys, o.sessionsRoot, &wakes)
	return next, wakes, err
}

// changedCommittedState is previous with the records named by keys read again
// from transaction. Nil when none of them differ.
func changedCommittedState(transaction *Transaction, previous *CommittedState, keys [][2]string, sessionsRoot string, wakes *committedMailboxWakes) (*CommittedState, error) {
	var interns *sessionInterns
	state := previous.State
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
			"SELECT child_session_id FROM subagent_sessions WHERE parent_session_id=$1", parent)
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
	environmentOwners := map[string]struct{}{}
	for _, change := range keys {
		if change[0] == "session" || change[0] == "environment" {
			environmentOwners[change[1]] = struct{}{}
		}
	}
	for _, change := range keys {
		kind, key := change[0], change[1]
		switch kind {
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
				"SELECT body FROM native_agents WHERE owner=$1 AND child=$2 AND staging=0",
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
			if _, err := valuesOptional(transaction.QueryRow("SELECT close_kind FROM sessions WHERE session_id=$1", key).Scan(&storedKind)); err != nil {
				return nil, err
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
                         WHERE parent_session_id=$1 OR child_session_id=$1`, key)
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
			err := transaction.QueryRow("SELECT policy FROM subagent_preference WHERE profile_id=$1", key).Scan(&text)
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
			err := transaction.QueryRow("SELECT cpus, memory_bytes FROM host_container_sizes WHERE host=$1", key).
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
             FROM subagent_sessions c WHERE c.child_session_id=$1`, key).Scan(&text, &category)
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
	if !changed {
		return nil, nil
	}
	return &CommittedState{
		Sequence:                    next,
		RetiredContainerAllocations: retiredAllocations,
		State:                       state,
		Moves:                       moves,
		NativeAgents:                nativeAgents,
		NativeArrivalSeq:            nativeSeq,
		StartupGroups:               startupGroups,
		SubagentReports:             subagentReports,
		Turns:                       turns,
		WaitRevisions:               waitRevisions,
	}, nil
}
