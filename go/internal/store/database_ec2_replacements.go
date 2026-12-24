package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const ec2ReplacementColumns = `target_name, replacement_id, old_operation, old_instance_id, region, account, aws_profile, completed_new_operation, current_attempt_index, current_attempt_operation, current_attempt_disposition, phase, started_at, updated_at, placements_json, sessions_to_resume_json, resumed_sessions_json, reap_timestamps_json, last_error`

// RecordEc2ReplacementResumeFailureIfUnchanged records a failure only while the
// fenced session still belongs to the replacement attempt.
func RecordEc2ReplacementResumeFailureIfUnchanged(sessionID, expectedUpdatedAt, failureText string, failureWords *l10n.Message) (bool, error) {
	return submitDatabaseWrite("record EC2 replacement resume failure", func(c *Connection) (bool, error) {
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		current, err := loadSessionWith(tx, sessionID, configuredSessionsRoot())
		if err != nil {
			return false, err
		}
		if current == nil || current.State != core.SessionStateError || current.UpdatedAt != expectedUpdatedAt || current.Target != nil {
			return false, nil
		}
		var targetCount int
		if err := tx.QueryRow("SELECT count(*) FROM session_targets WHERE session_id=?", sessionID).Scan(&targetCount); err != nil {
			return false, err
		}
		if targetCount != 0 {
			return false, nil
		}
		previous, err := previousSessionError(tx, sessionID)
		if err != nil {
			return false, err
		}
		if failureWords != nil {
			current.SetLastFailureWords("", *failureWords)
		} else {
			current.SetLastFailure("", failureText)
		}
		if _, err := tx.Exec("UPDATE sessions SET last_error=? WHERE session_id=?", current.LastError, sessionID); err != nil {
			return false, err
		}
		if err := saveFailureFact(tx, current); err != nil {
			return false, err
		}
		if err := recordSessionFaultTransition(tx, current, previous); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	})
}

func scanEc2Replacement(row interface{ Scan(...any) error }) (core.Ec2HostReplacementRecord, error) {
	var r core.Ec2HostReplacementRecord
	var placements, candidates, resumed, reaps string
	err := row.Scan(&r.TargetName, &r.ReplacementID, &r.OldOperation, &r.OldInstanceID, &r.Region, &r.Account, &r.AwsProfile, &r.CompletedNewOperation, &r.CurrentAttemptIndex, &r.CurrentAttemptOperation, &r.CurrentAttemptDisposition, &r.Phase, &r.StartedAt, &r.UpdatedAt, &placements, &candidates, &resumed, &reaps, &r.LastError)
	if err != nil {
		return r, err
	}
	if !r.Phase.IsValid() || (r.CurrentAttemptDisposition != nil && !r.CurrentAttemptDisposition.IsValid()) {
		return r, fmt.Errorf("invalid EC2 replacement phase or attempt disposition for %s", r.TargetName)
	}
	for _, item := range []struct {
		raw  string
		dest any
	}{{placements, &r.Placements}, {candidates, &r.SessionsToResume}, {resumed, &r.ResumedSessions}, {reaps, &r.ReapTimestamps}} {
		if err := json.Unmarshal([]byte(item.raw), item.dest); err != nil {
			return r, fmt.Errorf("decode EC2 replacement %s: %w", r.TargetName, err)
		}
	}
	return r, nil
}

func loadEc2Replacement(q Queryer, target string) (*core.Ec2HostReplacementRecord, error) {
	r, err := scanEc2Replacement(q.QueryRow("SELECT "+ec2ReplacementColumns+" FROM ec2_host_replacements WHERE target_name=?", target))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func LoadEc2HostReplacement(targetName string) (*core.Ec2HostReplacementRecord, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return loadEc2Replacement(c, targetName)
}
func listEc2Replacements(attention bool) ([]core.Ec2HostReplacementRecord, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	rows, err := c.Query("SELECT " + ec2ReplacementColumns + " FROM ec2_host_replacements ORDER BY target_name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Ec2HostReplacementRecord
	for rows.Next() {
		r, err := scanEc2Replacement(rows)
		if err != nil {
			return nil, err
		}
		if (!attention && r.Phase.IsInFlight()) || (attention && (r.Phase == core.Ec2ReplacementPhaseFailed || r.Phase == core.Ec2ReplacementPhasePaused || (r.Phase == core.Ec2ReplacementPhaseCompleted && r.LastError != nil && *r.LastError != ""))) {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}
func ListInFlightEc2HostReplacements() ([]core.Ec2HostReplacementRecord, error) {
	return listEc2Replacements(false)
}
func ListAttentionEc2HostReplacements() ([]core.Ec2HostReplacementRecord, error) {
	return listEc2Replacements(true)
}

func saveEc2Replacement(q Queryer, r core.Ec2HostReplacementRecord) error {
	if !r.Phase.IsValid() || (r.CurrentAttemptDisposition != nil && !r.CurrentAttemptDisposition.IsValid()) {
		return errors.New("invalid EC2 replacement phase or attempt disposition")
	}
	payloads := make([]string, 0, 4)
	for _, v := range []any{r.Placements, r.SessionsToResume, r.ResumedSessions, r.ReapTimestamps} {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		payloads = append(payloads, string(b))
	}
	_, err := q.Exec(`INSERT OR REPLACE INTO ec2_host_replacements (`+ec2ReplacementColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.TargetName, r.ReplacementID, r.OldOperation, r.OldInstanceID, r.Region, r.Account, r.AwsProfile, r.CompletedNewOperation, r.CurrentAttemptIndex, r.CurrentAttemptOperation, r.CurrentAttemptDisposition, r.Phase, r.StartedAt, r.UpdatedAt, payloads[0], payloads[1], payloads[2], payloads[3], r.LastError)
	return err
}

type ec2ReplacementResult struct {
	record  core.Ec2HostReplacementRecord
	changed bool
}

func ClaimEc2HostReplacement(record core.Ec2HostReplacementRecord) (core.Ec2HostReplacementRecord, bool, error) {
	result, err := submitDatabaseWrite("claim EC2 host replacement", func(c *Connection) (ec2ReplacementResult, error) {
		prev, err := loadEc2Replacement(c, record.TargetName)
		if err != nil {
			return ec2ReplacementResult{}, err
		}
		d := core.Ec2ClaimLineageDecision(prev, record.OldOperation, record.ReplacementID, record.StartedAt)
		if !d.Allowed {
			if prev != nil {
				return ec2ReplacementResult{record: *prev}, nil
			}
			return ec2ReplacementResult{}, nil
		}
		record.ReapTimestamps = d.ReapTimestamps
		if err := saveEc2Replacement(c, record); err != nil {
			return ec2ReplacementResult{}, err
		}
		return ec2ReplacementResult{record, true}, nil
	})
	return result.record, result.changed, err
}
func UpdateEc2HostReplacementCAS(targetName, replacementID string, expectedPhase core.Ec2HostReplacementPhase, mutate func(*core.Ec2HostReplacementRecord) error) (core.Ec2HostReplacementRecord, bool, error) {
	result, err := submitDatabaseWrite("update EC2 host replacement", func(c *Connection) (ec2ReplacementResult, error) {
		prev, err := loadEc2Replacement(c, targetName)
		if err != nil {
			return ec2ReplacementResult{}, err
		}
		if !core.Ec2CASAllowed(prev, targetName, replacementID, expectedPhase) {
			if prev != nil {
				return ec2ReplacementResult{record: *prev}, nil
			}
			return ec2ReplacementResult{}, nil
		}
		if err := mutate(prev); err != nil {
			return ec2ReplacementResult{}, err
		}
		if prev.TargetName != targetName || prev.ReplacementID != replacementID {
			return ec2ReplacementResult{}, errors.New("cannot change EC2 replacement identity")
		}
		if err := saveEc2Replacement(c, *prev); err != nil {
			return ec2ReplacementResult{}, err
		}
		return ec2ReplacementResult{*prev, true}, nil
	})
	return result.record, result.changed, err
}

// PendingEc2AutoResume checks the exact session version fenced for replacement.
func PendingEc2AutoResume(sessionID, version string) (bool, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer c.Close()
	return pendingEc2AutoResume(c, sessionID, version)
}

// PendingEc2AutoResumeSessions returns only pending IDs from one replacement snapshot.
func PendingEc2AutoResumeSessions(versions map[string]string) (map[string]bool, error) {
	pending := map[string]bool{}
	if len(versions) == 0 {
		return pending, nil
	}
	q, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	for id, version := range versions {
		found, err := pendingEc2AutoResume(q, id, version)
		if err != nil {
			return nil, err
		}
		if found {
			pending[id] = true
		}
	}
	return pending, nil
}

func pendingEc2AutoResume(q Queryer, sessionID, version string) (bool, error) {
	var found bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM ec2_host_replacements r, json_each(r.sessions_to_resume_json) c
 WHERE r.phase IN ('preprovisioning','fencing','releasing_old_eip','provisioning','swapping_target','resuming_sessions')
 AND json_extract(c.value,'$.session_id')=?1 AND json_extract(c.value,'$.expected_updated_at')=?2
 AND COALESCE(json_extract(r.resumed_sessions_json, '$.' || json_quote(?1)), '') NOT IN ('failed','skipped'))`, sessionID, version).Scan(&found)
	return found, err
}

func ec2RuntimeMatches(runtime *core.TargetRuntimeSettings, identity string) bool {
	if runtime == nil || identity == "" {
		return false
	}
	ssh, ok := runtime.Connection.(core.TargetConnectionSsh)
	return ok && ssh.SSH.IdentityFile != nil && filepath.Clean(*ssh.SSH.IdentityFile) == filepath.Clean(identity)
}

// HasActionableReferencesToEc2Identity checks durable, unrefreshed placements.
func HasActionableReferencesToEc2Identity(identityPath string) (bool, error) {
	q, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return false, err
	}
	defer done()
	ids, err := environmentTextRows(q, 1, "SELECT environment_id FROM environments WHERE phase != 'reclaimed'")
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		env, err := readEnvironment(q, id[0])
		if err != nil {
			return false, err
		}
		if env != nil && ec2RuntimeMatches(env.Placement.Runtime, identityPath) {
			return true, nil
		}
		workers, err := readEnvironmentWorkers(q, id[0])
		if err != nil {
			return false, err
		}
		for _, w := range workers {
			if ec2RuntimeMatches(w.Runtime, identityPath) {
				return true, nil
			}
		}
	}
	ids, err = environmentTextRows(q, 1, "SELECT DISTINCT session_id FROM session_targets")
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		session, err := loadSessionWith(q, id[0], configuredSessionsRoot())
		if err != nil {
			return false, err
		}
		if session != nil && session.Target != nil && ec2RuntimeMatches(session.TargetRuntime, identityPath) {
			return true, nil
		}
	}
	moves, err := loadMoveOperationsWith(q)
	if err != nil {
		return false, err
	}
	for _, move := range moves {
		if move.IsResolved() {
			continue
		}
		if move.RecoverySession != nil && ec2RuntimeMatches(move.RecoverySession.TargetRuntime, identityPath) {
			return true, nil
		}
		session, err := loadSessionWith(q, move.Selection.SessionID, configuredSessionsRoot())
		if err != nil {
			return false, err
		}
		if session != nil && targetLocatorsEqual(session.Target, move.SourceTarget) && ec2RuntimeMatches(session.TargetRuntime, identityPath) {
			return true, nil
		}
		var envID sql.NullString
		err = q.QueryRow("SELECT source_environment_id FROM session_moves WHERE session_id=?", move.Selection.SessionID).Scan(&envID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if envID.Valid {
			env, err := readEnvironment(q, envID.String)
			if err != nil {
				return false, err
			}
			if env != nil && ec2RuntimeMatches(env.Placement.Runtime, identityPath) {
				return true, nil
			}
			workers, err := readEnvironmentWorkers(q, envID.String)
			if err != nil {
				return false, err
			}
			for _, worker := range workers {
				if ec2RuntimeMatches(worker.Runtime, identityPath) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// Ec2HostFenceGroupCommit holds the exact admission snapshot for one environment.
// Workers must be those returned by EnvironmentWorkers;
// their private lease IDs are retained to detect replacement of a lease.
type Ec2HostFenceGroupCommit struct {
	ExpectedPhase                                          core.Ec2HostReplacementPhase
	TargetName, ReplacementID, IdentityPath, EnvironmentID string
	Workers                                                []EnvironmentWorker
	Members                                                []core.SessionRecord
	FailureWords, MountSkipWords                           l10n.Message
}

type Ec2HostFenceGroupOutcome struct {
	Skipped  bool
	Sessions []core.SessionRecord
}

// IsDetachedTerminalEc2FenceState matches the environment_bindings exclusion
// in CommitEc2HostFenceGroup. Both ignore these sessions only without a target.
func IsDetachedTerminalEc2FenceState(state core.SessionState) bool {
	switch state {
	case core.SessionStateStopped, core.SessionStateLost, core.SessionStateDestroyedWithDataLoss, core.SessionStateError:
		return true
	default:
		return false
	}
}

func CommitEc2HostFenceGroup(input Ec2HostFenceGroupCommit) (Ec2HostFenceGroupOutcome, error) {
	return submitDatabaseWrite("fence EC2 host environment", func(c *Connection) (Ec2HostFenceGroupOutcome, error) {
		skip := Ec2HostFenceGroupOutcome{Skipped: true}
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return skip, err
		}
		defer tx.Rollback()
		replacement, err := loadEc2Replacement(tx, input.TargetName)
		if err != nil {
			return skip, err
		}
		expectedPhase := input.ExpectedPhase
		if expectedPhase == "" {
			expectedPhase = core.Ec2ReplacementPhaseFencing
		}
		if expectedPhase != core.Ec2ReplacementPhasePreprovisioning && expectedPhase != core.Ec2ReplacementPhaseFencing && expectedPhase != core.Ec2ReplacementPhaseSwappingTarget {
			return skip, nil
		}
		if !core.Ec2CASAllowed(replacement, input.TargetName, input.ReplacementID, expectedPhase) {
			return skip, nil
		}
		identity := filepath.Clean(input.IdentityPath)
		if filepath.Base(identity) != "id_ed25519" || filepath.Base(filepath.Dir(identity)) != replacement.OldOperation {
			return skip, nil
		}
		return commitEc2FenceGroup(tx, input, replacement)
	})
}

// ListReleasedEc2ReplacementOldOperations rebuilds the retirement work
// list on startup. The write transaction checks ownership again.
func ListReleasedEc2ReplacementOldOperations() ([]string, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return releasedEc2OperationsWith(c, "")
}

func releasedEc2OperationsWith(q Queryer, op string) ([]string, error) {
	rows, err := q.Query("SELECT "+ec2ReplacementColumns+" FROM ec2_host_replacements WHERE ?1='' OR old_operation=?1 ORDER BY target_name", op)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var operations []string
	for rows.Next() {
		row, err := scanEc2Replacement(rows)
		if err != nil {
			return nil, err
		}
		if row.FenceReleased() {
			operations = append(operations, row.OldOperation)
		}
	}
	return operations, rows.Err()
}

// RetireGroupOnTerminatedEc2Host fences an environment after a foreground
// operation ends. Until swap finishes the replacement owns the resume queue.
func RetireGroupOnTerminatedEc2Host(input Ec2HostFenceGroupCommit) (Ec2HostFenceGroupOutcome, error) {
	return submitDatabaseWrite("retire group on terminated EC2 host", func(c *Connection) (Ec2HostFenceGroupOutcome, error) {
		skip := Ec2HostFenceGroupOutcome{Skipped: true}
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return skip, err
		}
		defer tx.Rollback()
		op, ok := core.Ec2IdentityOperation(input.IdentityPath, core.Ec2RecordsDir())
		if !ok {
			return skip, nil
		}
		_, terminated, err := loadEc2TerminatedOperationWith(tx, op)
		if err != nil || !terminated {
			return skip, err
		}
		// Proof of termination may precede the claim, or come from manual
		// destruction. Only a released replacement authorizes retirement.
		released, err := releasedEc2OperationsWith(tx, op)
		if err != nil || len(released) == 0 {
			return skip, err
		}
		return commitEc2FenceGroup(tx, input, nil)
	})
}

func commitEc2FenceGroup(tx *Transaction, input Ec2HostFenceGroupCommit, replacement *core.Ec2HostReplacementRecord) (Ec2HostFenceGroupOutcome, error) {
	skip := Ec2HostFenceGroupOutcome{Skipped: true}
	if len(input.Members) == 0 || input.FailureWords.IsZero() {
		return skip, errors.New("fencing requires members and failure words")
	}
	var env *EnvironmentRecord
	var err error
	if input.EnvironmentID != "" {
		env, err = readEnvironment(tx, input.EnvironmentID)
		if err != nil {
			return skip, err
		}
		if env == nil || env.Phase == EnvironmentPhaseReclaimed {
			return skip, nil
		}

		workers, err := readEnvironmentWorkers(tx, input.EnvironmentID)
		if err != nil {
			return skip, err
		}
		sortWorkers := func(ws []EnvironmentWorker) {
			slices.SortFunc(ws, func(a, b EnvironmentWorker) int {
				if n := strings.Compare(a.SessionID, b.SessionID); n != 0 {
					return n
				}
				return strings.Compare(a.leaseID, b.leaseID)
			})
		}
		expected := slices.Clone(input.Workers)
		sortWorkers(workers)
		sortWorkers(expected)
		if !reflect.DeepEqual(workers, expected) {
			return skip, nil
		}
		bindings, err := actionableEc2Bindings(tx, input.EnvironmentID)
		if err != nil {
			return skip, err
		}
		memberIDs := make([]string, 0, len(input.Members))
		for _, m := range input.Members {
			memberIDs = append(memberIDs, m.ID)
		}
		slices.Sort(memberIDs)
		if len(bindings) != len(memberIDs) {
			return skip, nil
		}
		for i, id := range memberIDs {
			if bindings[i][0] != id {
				return skip, nil
			}
		}
	} else if len(input.Members) != 1 {
		return skip, nil
	}
	current := make([]*core.SessionRecord, 0, len(input.Members))
	for _, member := range input.Members {
		session, err := loadSessionWith(tx, member.ID, configuredSessionsRoot())
		if err != nil {
			return skip, err
		}
		if session == nil || session.Target == nil || session.UpdatedAt != member.UpdatedAt || !ec2RuntimeMatches(Ec2FenceRuntime(session, env), input.IdentityPath) {
			return skip, nil
		}
		if !ec2FenceAdmissible(session, env) {
			return skip, nil
		}
		if input.EnvironmentID == "" {
			var bound bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM environment_bindings WHERE session_id=?)", member.ID).Scan(&bound); err != nil {
				return skip, err
			}
			if bound {
				return skip, nil
			}
		}
		move, err := loadMoveOperationWith(tx, session.ID)
		if err != nil || (move != nil && !move.IsResolved()) {
			return skip, err
		}
		upgrade, err := containerUpgradeOwnsTargetWith(tx, session.ID)
		if err != nil || upgrade {
			return skip, err
		}
		// A session restart owns the placement. A worker restart for the
		// exact dead target is obsolete and is cleared by the member fence.
		restart, err := loadSessionRestartWith(tx, session.ID)
		if err != nil || restart != nil {
			return skip, err
		}
		current = append(current, session)
	}
	if input.EnvironmentID != "" {
		if err := reclaimEc2Environment(tx, input.EnvironmentID); err != nil {
			return skip, err
		}
	}
	var result Ec2HostFenceGroupOutcome
	for _, session := range current {
		decision, err := retireEc2FenceMember(tx, session, env, input)
		if err != nil {
			return skip, err
		}
		if replacement != nil && decision == core.Ec2FenceRetireToErrorAutoResume {
			found := false
			for _, candidate := range replacement.SessionsToResume {
				if candidate.SessionID == session.ID {
					found = true
					break
				}
			}
			if !found {
				replacement.SessionsToResume = append(replacement.SessionsToResume, core.Ec2ResumeCandidate{SessionID: session.ID, ExpectedUpdatedAt: session.UpdatedAt})
			}
		}
		result.Sessions = append(result.Sessions, *session)
	}
	if replacement != nil {
		if err := saveEc2Replacement(tx, *replacement); err != nil {
			return skip, err
		}
	}
	if err := tx.Commit(); err != nil {
		return skip, err
	}
	return result, nil
}

func actionableEc2Bindings(tx *Transaction, environmentID string) ([][]string, error) {
	return environmentTextRows(tx, 1, `
    SELECT b.session_id
    FROM environment_bindings b
    JOIN sessions s ON s.session_id = b.session_id
    WHERE b.environment_id = ?
      AND (
        EXISTS (SELECT 1 FROM session_targets t WHERE t.session_id = b.session_id)
        OR s.state NOT IN ('stopped', 'lost', 'destroyed-with-data-loss', 'error')
      )
    ORDER BY b.session_id`, environmentID)
}

func reclaimEc2Environment(tx *Transaction, environmentID string) error {
	if _, err := tx.Exec("UPDATE environments SET phase='reclaimed' WHERE environment_id=?", environmentID); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM environment_reports WHERE environment_id=?", environmentID)
	return err
}

func ec2FenceAdmissible(session *core.SessionRecord, env *EnvironmentRecord) bool {
	switch session.State {
	case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateError, core.SessionStateParked, core.SessionStateLost:
		return true
	case core.SessionStateStartupCleanup, core.SessionStateProvisioning:
		return env != nil && env.OwnerSessionID != session.ID
	default:
		return false
	}
}

func retireEc2FenceMember(tx *Transaction, session *core.SessionRecord, env *EnvironmentRecord, input Ec2HostFenceGroupCommit) (core.Ec2FenceDecision, error) {
	oldState := session.State
	backend, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: session.Target, Runtime: Ec2FenceRuntime(session, env), SessionID: session.ID})
	if err != nil {
		return 0, err
	}
	relation, err := loadSubagentWith(tx, session.ID)
	if err != nil {
		return 0, err
	}
	isSubagent := relation != nil
	parkedSubagent := isSubagent && oldState == core.SessionStateParked
	var pendingStartup, pendingMail bool
	if parkedSubagent {
		pendingStartup, err = hasPendingStartupDeliveryWith(tx, session.ID)
		if err != nil {
			return 0, err
		}
		pendingMail, err = sessionHasUndeliveredWakingMailWith(tx, session.ID)
		if err != nil {
			return 0, err
		}
	}
	decision := core.Ec2FenceMemberDecision(core.Ec2FenceMemberInput{
		HasTarget: true, Reviewer: isSubagent && relation.Kind == core.SubagentKindReviewer,
		ParkedSubagent: parkedSubagent, HasPendingWake: pendingStartup || pendingMail,
		Borrowed:        core.IsBorrowed(&backend) || (env != nil && env.OwnerSessionID != session.ID),
		HasRecoveryCopy: session.HasRecoveryCopy(), AutoResumeEligible: core.Ec2AutoResumeEligible(session),
	})
	session.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if decision == core.Ec2FenceRetireToAutoSuspended {
		if err := suspendFencedChild(tx, session); err != nil {
			return 0, err
		}
	} else {
		previous, err := previousSessionError(tx, session.ID)
		if err != nil {
			return 0, err
		}
		if decision == core.Ec2FenceRetireToErrorAutoResume || decision == core.Ec2FenceRetireToErrorManualOnly {
			session.State = core.SessionStateError
		} else {
			session.State = core.SessionStateLost
		}
		words := input.FailureWords
		if len(session.AdditionalMounts) > 0 && session.State == core.SessionStateError {
			if input.MountSkipWords.IsZero() {
				return 0, errors.New("fencing mounted session requires mount skip words")
			}
			words = input.MountSkipWords
			if _, err := insertSessionNotice(tx, session.ID, words.English(), &words); err != nil {
				return 0, err
			}
		}
		session.SetLastFailureWords(core.SessionFailureKind(""), words)

		if _, err := tx.Exec("UPDATE sessions SET state=?, close_kind=NULL, last_error=?, updated_at=? WHERE session_id=?", session.State.AsStr(), session.LastError, session.UpdatedAt, session.ID); err != nil {
			return 0, err
		}
		if decision == core.Ec2FenceRetireToLostParkedSuppressed {
			if _, err := tx.Exec("UPDATE subagent_sessions SET parked_host_loss_suppressed=1 WHERE child_session_id=?", session.ID); err != nil {
				return 0, err
			}
		}
		if err := saveFailureFact(tx, session); err != nil {
			return 0, err
		}
		if err := recordSessionFaultTransition(tx, session, previous); err != nil {
			return 0, err
		}
	}
	if err := settleRecipientKeep(tx, session.ID); err != nil {
		return 0, err
	}
	if oldState == core.SessionStateStartupCleanup || oldState == core.SessionStateProvisioning {
		if _, err := tx.Exec("DELETE FROM session_create_intents WHERE session_id=?", session.ID); err != nil {
			return 0, err
		}
	}
	var restartTarget sql.NullString
	err = tx.QueryRow("SELECT target_json FROM worker_restart_intents WHERE session_id=?", session.ID).Scan(&restartTarget)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if restartTarget.Valid {
		target, err := core.UnmarshalTargetLocator([]byte(restartTarget.String))
		if err != nil {
			return 0, err
		}
		if targetLocatorsEqual(target, session.Target) {
			if _, err := tx.Exec("DELETE FROM worker_restart_intents WHERE session_id=?", session.ID); err != nil {
				return 0, err
			}
		}
	}
	session.Target = nil
	if err := replaceTargets(tx, session); err != nil {
		return 0, err
	}
	return decision, nil
}

// Ec2FenceRuntime also recognizes legacy borrowers that recorded the runtime
// only on their environment. A different placement cannot identify this target.
func Ec2FenceRuntime(session *core.SessionRecord, env *EnvironmentRecord) *core.TargetRuntimeSettings {
	if session.TargetRuntime == nil && env != nil && env.OwnerSessionID != session.ID && env.Placement.Target != nil && env.Placement.Target.SameResource(session.Target) {
		return env.Placement.Runtime
	}
	return session.TargetRuntime
}

// Keep a parked child wakeable from its mirror unless a permanent close won.
func suspendFencedChild(tx *Transaction, session *core.SessionRecord) error {
	kind, err := combineCloseKind(tx, session.ID, core.CloseKindSuspend)
	if err != nil {
		return err
	}
	session.State = core.SessionStateStopped
	session.LastError, session.LastFailure = nil, nil
	if _, err := tx.Exec("UPDATE sessions SET state='stopped', last_error=NULL, updated_at=? WHERE session_id=?", session.UpdatedAt, session.ID); err != nil {
		return err
	}
	if kind == core.CloseKindClose {
		return clearSubagentResumeWithParent(tx, session.ID)
	}
	_, err = tx.Exec(`UPDATE subagent_sessions SET record_json=json_set(
    json_remove(record_json, '$.resume_with_parent'), '$.auto_suspended', json('true'),
    '$.parked_at', COALESCE(json_extract(record_json, '$.parked_at'), ?2))
    WHERE child_session_id=?1`, session.ID, session.UpdatedAt)
	return err
}
