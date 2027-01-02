package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func VerifyWritableSchemaAt(path string) (err error) {
	c, err := openWritableCheckingFence(path, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	s, err := readSchemaState(c)
	if err != nil {
		return err
	}
	if s.revision != StoreSchemaVersion {
		return fmt.Errorf("expected schema %d, got %d", StoreSchemaVersion, s.revision)
	}
	return nil
}

func InitializeEmptyStoreAt(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return VerifyWritableSchemaAt(path)
}

func ReadSchemaStateAt(path string) (int64, error) {
	c, err := OpenConnectionReadOnly(path)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	s, err := readSchemaState(c)
	if err != nil {
		return 0, err
	}
	if s.revision > StoreSchemaVersion {
		return s.revision, fmt.Errorf("store schema %d is newer than supported", s.revision)
	}
	// A controller holding both store locks can migrate an older revision.
	if s.revision < StoreSchemaVersion {
		return s.revision, nil
	}
	return s.revision, s.ensureSupported()
}

func ResolveWorkspaceExportTarget(path string, selector *string) (core.WorkspaceRecord, error) {
	var zero core.WorkspaceRecord
	if _, err := ReadSchemaStateAt(path); err != nil {
		return zero, err
	}
	c, err := OpenConnectionReadOnly(path)
	if err != nil {
		return zero, err
	}
	defer c.Close()
	fence, err := ReadStoreFence(c)
	if err != nil {
		return zero, err
	}
	if fence != nil {
		return zero, errors.New("store fenced for migration")
	}
	var id, key string
	if selector != nil {
		id = *selector
		_, key, _ = core.NormalizeWorkspaceName(id)
	}
	rows, err := c.Query(`SELECT workspace_id,name,created_at,last_opened_at,name_key FROM workspaces w WHERE workspace_id!='default' OR workspace_id=? OR name_key=?
 OR EXISTS(SELECT 1 FROM session_contexts WHERE workspace_id=w.workspace_id) ORDER BY name_key`, id, key)
	if err != nil {
		return zero, err
	}
	defer rows.Close()
	var names []string
	var match core.WorkspaceRecord
	for rows.Next() {
		var r core.WorkspaceRecord
		var k string
		if err := rows.Scan(&r.ID, &r.Name, &r.CreatedAt, &r.LastOpenedAt, &k); err != nil {
			return zero, err
		}
		if id == r.ID {
			return r, nil
		}
		if selector == nil || key == k {
			match = r
		}
		names = append(names, r.Name+" ("+r.ID+")")
	}
	if err := rows.Err(); err != nil {
		return zero, err
	}
	if match.ID != "" && (selector != nil || len(names) == 1) {
		return match, nil
	}
	if selector != nil {
		if len(names) == 0 {
			return zero, fmt.Errorf("workspace %q not found; no workspaces exist", id)
		}
		return zero, fmt.Errorf("workspace %q not found; available workspaces: %s", id, strings.Join(names, ", "))
	}
	if len(names) == 0 {
		return zero, errors.New("no workspace exists to export")
	}
	return zero, fmt.Errorf("specify a workspace by name or ID; available workspaces: %s", strings.Join(names, ", "))
}

type WorkspaceExportCheckpoint struct {
	SessionID, Path, SHA256 string
	Frontier                uint64
	Managed                 bool
}

// WorkspaceExportPlan is valid while the source remains exclusively locked.
// Checkpoints includes managed archives without a database row (empty SHA256).
type WorkspaceExportPlan struct {
	WorkspaceID                                          string
	SessionIDs, OperationalSessions, HistoryOnlySessions []string
	ToolDetailBounds                                     map[string]int64
	Checkpoints                                          []WorkspaceExportCheckpoint
	Mirrors                                              []SessionMirrorRecord
	ActivitySeqs                                         []int64
	remove                                               bool
}

type WorkspaceExportDBStats struct{ Rows int64 }

// Groups are ordered for insertion. Purge walks them backwards. Predicates use
// temporary tables frozen before any deletes or cascades.
type exportPolicy struct{ kind, tables, where string }

const selected = " IN export_sessions"

// @ marks a lookup in the source database. Reference rows are shared and
// stay in the source. Derived rows come from triggers on the copied tables.
// Delivery queues are purged only; host_snapshot_cache stays in source so
// expiry sweeps still remove its host-side files before deleting those rows.
var workspaceExportTablePolicies = []exportPolicy{
	{"workspace", "workspaces workspace_layouts workspace_pane_sizes", "workspace_id IN export_workspace"},
	{"session", "session_contexts project_session_aliases sessions", "session_id" + selected},
	{"reference", "project_catalog project_aliases", "bundle_id IN export_bundles"},
	{"environment", "environments environment_workers environment_reports environment_bindings", "environment_id IN export_environments"},
	{"session", "subagent_sessions subagent_accounting subagent_handbacks", "child_session_id" + selected},
	{"session", "descendant_interrupts", "child_id" + selected},
	{"session", "stopped_subagents delegation_effects review_runs review_reports", "parent_session_id" + selected},
	{"session", "oracle_pool_rounds oracle_pool_members", "owner_session_id" + selected},
	{"session", "native_agents native_agent_transcript native_agent_replay activity_native_arrivals", "owner" + selected},
	{"session", `materialized_sessions materialized_transcript_items materialized_queued_prompts
        materialized_accepted_commands session_turn_usage session_quiet_turn_usage session_provider_cost
        session_turn_selections session_mirrors session_mirror_seals session_mirror_captures
        history_sessions history_messages history_actions history_native_ownership prompt_history
        decision_cards decision_card_appends`, "session_id" + selected},
	{"session", "decision_artifacts", "decision_id IN (SELECT decision_id FROM @decision_cards WHERE session_id" + selected + ")"},
	{"special", "detached_drafts", "(workspace_id IN export_workspace AND session_id IS NULL) OR session_id" + selected},
	{"special", "client_session_state client_read_frontiers", "workspace_id IN export_workspace AND session_id" + selected},
	{"session", "mailbox_outbox", "target_session_id" + selected},
	{"session", "mailbox_delivery_attempts", "event_key IN (SELECT event_key FROM @mailbox_outbox WHERE target_session_id" + selected + ")"},
	{"reference", "github_watch_items", "(owner,repo,number) IN (SELECT owner,repo,number FROM @github_watch_subscriptions WHERE session_id" + selected + ")"},
	{"session", `github_watch_subscriptions github_watch_self_actions github_watch_tool_cursors
        github_query_subscriptions github_query_requests github_query_cancellations`, "session_id" + selected},
	{"special", "activity_feed_entries", "seq IN export_activity_seqs"},
	{"special", "activity_read_frontier decision_card_sequence", "1"},
	{"special", "history_meta", "key='live_complete' OR key GLOB 'api_activity_*'"},
	{"blocker", `session_create_intents session_restart_intents session_resume_intents worker_restart_intents checkpoint_operations
        pending_retired_logins retained_move_sources session_keep_s3`, "session_id" + selected},
	{"blocker", "ec2_host_replacements", ""},
	{"derived", "subagent_report_marks tool_detail_pending pending_form_raises", ""},
	{"sourcePurgeOnly", "session_unfinished_turns", "session_id" + selected},
	{"sourcePurgeOnly", "project_discovery_changes", "session_id" + selected},
	{"sourcePurgeOnly", "push_episodes push_episode_counters push_entries", "session" + selected},
	{"sourcePurgeOnly", "push_deliveries", "episode IN (SELECT identity FROM push_episodes WHERE session" + selected + ")"},
	{"sourcePurgeOnly", "alert_baseline", "identity IN (SELECT identity FROM push_entries WHERE session" + selected + ")"},
	{"sourcePurgeOnly", "alert_events", "destination" + selected + " OR identity IN (SELECT identity FROM push_entries WHERE session" + selected + ")"},
	{"sourcePurgeOnly", "push_entry_deliveries", "flight_session" + selected + " OR identity IN (SELECT identity FROM push_entries WHERE session" + selected + ")"},
	{"session", "activity_dismissed_replies api_config_results api_events api_idempotency api_session_activity guardian_reviews internal_inference_usage mailbox_delivery_state mailbox_reset_frontiers operator_away_requests operator_away_workers session_activity_cutoffs session_checkpoints session_failure_facts session_memory_keys session_mount_access session_mounts session_moves session_native_conversations session_notices session_steering session_suspend_generations session_targets session_work_complete startup_steps subagent_turn_handbacks turn_review_state", "session_id" + selected},
	// Creation IDs belong to the accepting instance. Keep the receipt there
	// even when export removes the session, so a retry cannot recreate it.
	{"globalSkip", "session_create_commands", ""},
	{"globalSkip", "daemon_instance_metadata ec2_destroy_requests ec2_keep_s3_bucket_setup ec2_move_grants ec2_terminated_operations github_seen_items github_watch_cursors hidden_native_sessions host_container_sizes host_snapshot_cache mount_history operator_away oracle_preference pending_tree_removals profile_config_cache project_discovery_failures project_discovery_progress project_locations project_seed_failures project_seed_homes push_devices push_entry_cutover push_observation quota_history quota_preferred_profiles quota_reset_cache role_assignment_changes role_assignment_state schema_compatibility schema_migrations store_fence subagent_preference supervisor_preference target_secret_scrub_pending tool_detail_backfill writer_generation", ""},
}

// InspectWorkspaceExport reads a single snapshot. The controller repeats the
// inspection under the source store locks before staging any files.
func InspectWorkspaceExport(q Queryer, layout core.DataLayout, w string, remove bool) (*WorkspaceExportPlan, error) {
	if c, ok := q.(*Connection); ok && c.open == nil {
		tx, err := c.BeginWith(TransactionDeferred)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		q = tx
	}
	var id string
	if err := q.QueryRow("SELECT workspace_id FROM workspaces WHERE workspace_id=?", w).Scan(&id); err != nil {
		return nil, fmt.Errorf("workspace %s: %w", w, err)
	}
	p := &WorkspaceExportPlan{WorkspaceID: w, remove: remove, ToolDetailBounds: map[string]int64{}}
	ids := map[string]bool{}
	err := migrateQueryRows(q, `SELECT c.session_id,s.state,t.session_id IS NOT NULL,coalesce(s.placement_loss,'')
 FROM session_contexts c LEFT JOIN sessions s USING(session_id) LEFT JOIN session_targets t USING(session_id)
 WHERE c.workspace_id=? ORDER BY c.session_id`, []any{w}, func(scan func(...any) error) error {
		var id, loss string
		var state *string
		var target bool
		if err := scan(&id, &state, &target, &loss); err != nil {
			return err
		}
		ids[id] = true
		p.SessionIDs = append(p.SessionIDs, id)
		if state == nil {
			p.HistoryOnlySessions = append(p.HistoryOnlySessions, id)
			return nil
		}
		if err := core.ValidateID("session", id); err != nil {
			return err
		}
		s, ok := core.SessionStateFromStored(*state)
		if !ok || s.IsActive() || target && (s == core.SessionStateStopped || s == core.SessionStateLost && strings.TrimSpace(loss) == "") {
			return fmt.Errorf("session %s is %s or retains a target; finish cleanup before exporting", id, *state)
		}
		p.OperationalSessions = append(p.OperationalSessions, id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := p.checkRelations(q); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if err := p.checkLegacy(q); err != nil {
			return nil, err
		}
	}
	if err := p.inventory(q, layout, ids); err != nil {
		return nil, err
	}
	return p, nil
}

const workspaceSessions = "(SELECT session_id FROM session_contexts WHERE workspace_id=?1)"

func (p *WorkspaceExportPlan) checkRelations(q Queryer) error {
	w := p.WorkspaceID
	reject := func(label, sqlText string) error {
		var id string
		err := q.QueryRow(sqlText, w).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if label == "session_keep_s3" {
			return fmt.Errorf("session %s still has EC2 keep data or cleanup in S3; resume it on the source instance if needed to save keep files, then suspend or destroy it, wait for S3 cleanup to finish, and retry export", id)
		}
		return fmt.Errorf("cannot export workspace %s: %s (%s)", w, label, id)
	}
	for _, group := range workspaceExportTablePolicies {
		if group.kind == "blocker" && group.where != "" {
			for _, table := range strings.Fields(group.tables) {
				if err := reject(table, "SELECT session_id FROM "+table+" WHERE session_id IN "+workspaceSessions); err != nil {
					return err
				}
			}
		}
	}
	if err := reject("ec2_host_replacements", `SELECT json_extract(c.value,'$.session_id') FROM ec2_host_replacements r,json_each(r.sessions_to_resume_json) c
 WHERE phase IN ('preprovisioning','fencing','releasing_old_eip','provisioning','swapping_target','resuming_sessions')
 AND json_extract(c.value,'$.session_id') IN `+workspaceSessions); err != nil {
		return err
	}
	// An active environment with no worker leases, managed worktree, or
	// prepared move destination is an inert descriptor (for example from an
	// import or legacy migration) rather than a live physical checkout.
	const ownedEnvironment = `(e.phase!='reclaimed' AND (e.phase!='active' OR e.target_lease_id IS NOT NULL OR EXISTS(SELECT 1 FROM environment_workers ew WHERE ew.environment_id=e.environment_id) OR json_extract(e.placement_json,'$.managed_worktree') IS NOT NULL OR json_extract(e.placement_json,'$.prepared_destination') IS NOT NULL))`
	if err := reject("environment still owned", "SELECT e.owner_session_id FROM environments e WHERE "+ownedEnvironment+" AND e.owner_session_id IN "+workspaceSessions); err != nil {
		return err
	}
	edges := []string{
		"SELECT parent_session_id a,child_session_id b FROM subagent_sessions",
		"SELECT parent_session_id,child_session_id FROM subagent_accounting",
		"SELECT parent_session_id,child_session_id FROM stopped_subagents",
		"SELECT session_id,child_session_id FROM turn_review_state",
		"SELECT parent_session_id,child_session_id FROM review_reports",
		"SELECT owner_session_id,child_session_id FROM oracle_pool_members",
		"SELECT e.owner_session_id,t.worker_session_id FROM environments e JOIN environment_workers t ON e.target_lease_id=t.lease_id",
	}
	for _, edge := range []struct{ table, session, env string }{
		{"environment_bindings", "session_id", "environment_id"}, {"environment_workers", "worker_session_id", "environment_id"}, {"environment_reports", "child_session_id", "environment_id"}, {"session_moves", "session_id", "source_environment_id"}, {"retained_move_sources", "session_id", "environment_id"},
	} {
		link := " FROM environments e JOIN " + edge.table + " t ON e.environment_id=t." + edge.env
		if err := reject("environment still owned", "SELECT t."+edge.session+link+" WHERE "+ownedEnvironment+" AND t."+edge.session+" IN "+workspaceSessions); err != nil {
			return err
		}
		edges = append(edges, "SELECT e.owner_session_id,t."+edge.session+link)
	}
	return reject("cross-workspace relationship", `SELECT a||' in '||coalesce(x.workspace_id,'unknown workspace')||' links to '||b||' in '||y.workspace_id
 FROM (`+strings.Join(edges, " UNION ALL ")+`) LEFT JOIN session_contexts x ON x.session_id=a JOIN session_contexts y ON y.session_id=b
 WHERE (x.workspace_id IS ?1)<>(y.workspace_id=?1)`)
}

func (p *WorkspaceExportPlan) checkLegacy(q Queryer) error {
	var complete bool
	if err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM history_meta WHERE key='legacy_complete' AND value='1')").Scan(&complete); err != nil || complete {
		return err
	}
	path, err := core.SessionIndexDBPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	old, err := OpenConnectionReadOnly(path)
	if err != nil {
		return err
	}
	defer old.Close()
	for _, id := range p.SessionIDs {
		var found bool
		if err := old.QueryRow("SELECT EXISTS(SELECT 1 FROM archive WHERE session_id=?)", id).Scan(&found); err != nil {
			return err
		}
		if found {
			return fmt.Errorf("allow legacy history import to finish before exporting session %s", id)
		}
	}
	return nil
}

// ReferencedCheckpointArchiveNames maps each archive basename to one session
// outside excludeSessionIDs that still references it. A nil exclusion scans all sessions.
func ReferencedCheckpointArchiveNames(q Queryer, excludeSessionIDs map[string]bool) (map[string]string, error) {
	refs := map[string]string{}
	err := migrateQueryRows(q, `SELECT session_id,archive_path,1 FROM session_checkpoints UNION ALL
 SELECT session_id,j.atom,0 FROM session_moves,json_tree(operation_json) j WHERE j.key='archive_path' AND j.type='text'
 UNION ALL SELECT session_id,j.atom,0 FROM session_restart_intents,json_tree(handoff_json) j WHERE j.key='archive_path' AND j.type='text' `, nil, func(scan func(...any) error) error {
		var id string
		var raw []byte
		var blob bool
		if err := scan(&id, &raw, &blob); err != nil {
			return err
		}
		path := string(raw)
		if blob {
			path = blobToPath(raw)
		}
		name := filepath.Base(filepath.Clean(path))
		if !excludeSessionIDs[id] {
			refs[name] = id
		}
		return nil
	})
	return refs, err
}

func (p *WorkspaceExportPlan) inventory(q Queryer, layout core.DataLayout, ids map[string]bool) error {
	root, err := filepath.Abs(layout.SessionsDir())
	if err != nil {
		return err
	}
	managed := map[string]bool{}
	for _, id := range p.OperationalSessions {
		var bound int64
		if err := q.QueryRow("SELECT coalesce(max(detail_offset+detail_len),0) FROM materialized_transcript_items WHERE session_id=?", id).Scan(&bound); err != nil {
			return err
		}
		p.ToolDetailBounds[id] = bound
		mirror, err := publishedGenerationWith(q, id)
		if err != nil {
			return err
		}
		if mirror != nil {
			p.Mirrors = append(p.Mirrors, *mirror)
		}
		var path []byte
		cp := WorkspaceExportCheckpoint{SessionID: id}
		err = q.QueryRow("SELECT archive_path,sha256,event_frontier FROM session_checkpoints WHERE session_id=?", id).Scan(&path, &cp.SHA256, &cp.Frontier)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		cp.Path = decodeCheckpointArchivePath(blobToPath(path), root)
		if !filepath.IsAbs(cp.Path) {
			return fmt.Errorf("invalid checkpoint path %q", cp.Path)
		}
		cp.Managed = filepath.Dir(cp.Path) == root
		if cp.Managed {
			name := filepath.Base(cp.Path)
			if parsed := ParseManagedCheckpointArchiveName(name); parsed != nil && parsed.SessionID != id {
				return fmt.Errorf("checkpoint %s belongs to another session", name)
			}
			managed[name] = true
		}
		p.Checkpoints = append(p.Checkpoints, cp)
	}
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if parsed := ParseManagedCheckpointArchiveName(name); parsed != nil && ids[parsed.SessionID] && !managed[name] {
			managed[name] = true
			p.Checkpoints = append(p.Checkpoints, WorkspaceExportCheckpoint{SessionID: parsed.SessionID, Path: filepath.Join(root, name), Frontier: parsed.Frontier, Managed: true})
		}
	}
	if err := migrateQueryRows(q, "SELECT session_id,operation_id,close_requested_operation_id FROM session_moves WHERE session_id IN "+workspaceSessions, []any{p.WorkspaceID}, func(scan func(...any) error) error {
		var id, row string
		var closeID *string
		if err := scan(&id, &row, &closeID); err != nil {
			return err
		}
		op, _, err := loadStoredMoveWith(q, id)
		if err != nil {
			return err
		}
		_, owned := MoveRecoveryOwnerFor(nil, exactMoveCloseIntent(op.OperationID(), row, closeID))
		if m := op.Current; owned || m != nil && (m.IsActive() || m.AwaitsWorkerReload() || m.HoldsSourceEnvironment()) || op.Legacy != nil && op.Legacy.NeedsRecovery() {
			return fmt.Errorf("session %s has a pending move", id)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(managed) > 0 {
		refs, err := ReferencedCheckpointArchiveNames(q, ids)
		if err != nil {
			return err
		}
		for name := range managed {
			if id, ok := refs[name]; ok {
				return fmt.Errorf("checkpoint %s referenced by unrelated session %s", name, id)
			}
		}
	}
	return migrateQueryRows(q, "SELECT seq,entry_json FROM activity_feed_entries", nil, func(scan func(...any) error) error {
		var seq int64
		var raw []byte
		if err := scan(&seq, &raw); err != nil {
			return err
		}
		var entry core.ActivityFeedEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return err
		}
		if ids[entry.SessionID] || ids[entry.Holder] || entry.LaunchWorkspaceID == p.WorkspaceID {
			p.ActivitySeqs = append(p.ActivitySeqs, seq)
		}
		return nil
	})
}

func (p *WorkspaceExportPlan) prepare(tx *Transaction, prefix string) error {
	if _, err := tx.Exec("CREATE TEMP TABLE export_workspace AS SELECT ? AS id", p.WorkspaceID); err != nil {
		return err
	}
	for _, statement := range []string{
		"CREATE TEMP TABLE export_sessions(id TEXT PRIMARY KEY)",
		"INSERT INTO export_sessions SELECT session_id FROM @session_contexts WHERE workspace_id IN export_workspace",
		"CREATE TEMP TABLE export_environments AS SELECT environment_id FROM @environments WHERE owner_session_id IN export_sessions",
		"CREATE TEMP TABLE export_bundles AS SELECT bundle_id FROM @session_contexts WHERE session_id IN export_sessions UNION SELECT bundle_id FROM @project_session_aliases WHERE session_id IN export_sessions",
		"INSERT INTO export_bundles SELECT canonical_id FROM @project_aliases WHERE bundle_id IN export_bundles",
		"CREATE TEMP TABLE export_activity_seqs(seq INTEGER PRIMARY KEY)",
	} {
		if _, err := tx.Exec(strings.ReplaceAll(statement, "@", prefix)); err != nil {
			return err
		}
	}
	// Never expand a purge to rows that were absent during inspection.
	ids, err := schemaStrings(tx, "SELECT id FROM export_sessions ORDER BY id")
	if err != nil {
		return err
	}
	if !slices.Equal(ids, p.SessionIDs) {
		return errors.New("workspace membership changed since export inspection")
	}
	for _, seq := range p.ActivitySeqs {
		if _, err := tx.Exec("INSERT INTO export_activity_seqs VALUES(?)", seq); err != nil {
			return err
		}
	}
	return nil
}

func copyWorkspaceTable(tx *Transaction, table, where string) (int64, error) {
	from := " FROM src." + table + " WHERE " + strings.ReplaceAll(where, "@", "src.")
	var expected int64
	if err := tx.QueryRow("SELECT count(*)" + from).Scan(&expected); err != nil {
		return 0, err
	}
	// Even an empty INSERT SELECT creates a zero sqlite_sequence entry.
	if expected == 0 {
		return 0, nil
	}
	columns, err := schemaStrings(tx, `SELECT '"' || replace(name,'"','""') || '"' FROM pragma_table_xinfo(?, 'main') WHERE hidden=0 ORDER BY cid`, table)
	if err != nil {
		return 0, err
	}
	names := strings.Join(columns, ",")
	if table == "detached_drafts" {
		for i, col := range columns {
			if col == `"workspace_id"` {
				columns[i] = "(SELECT id FROM export_workspace)"
			}
			if col == `"owner_pid"` {
				columns[i] = "NULL"
			}
		}
	}
	if table == "api_events" {
		// Replay form raises and resolutions in event order.
		from += " ORDER BY seq"
	}
	result, err := tx.Exec("INSERT INTO main." + table + " (" + names + ") SELECT " + strings.Join(columns, ",") + from)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != expected {
		return 0, fmt.Errorf("expected %d rows, inserted %d", expected, n)
	}
	return n, nil
}

func commitWorkspace(tx *Transaction) error {
	var ok bool
	err := tx.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("workspace export foreign key violation")
	}
	return tx.Commit()
}

// ExportWorkspaceDatabase builds and validates a private staging file. The
// caller publishes it before calling PurgeExportedWorkspace.
func ExportWorkspaceDatabase(source, dest string, p *WorkspaceExportPlan, rewrites map[string]string, remove bool) (*WorkspaceExportDBStats, error) {
	if remove != p.remove {
		return nil, errors.New("workspace export removal mode changed")
	}
	if err := InitializeEmptyStoreAt(dest); err != nil {
		return nil, err
	}
	c, err := OpenConnectionReadWrite(dest)
	if err != nil {
		return nil, err
	}
	stats, err := p.copyDatabase(c, source, rewrites)
	if err = errors.Join(err, c.Close()); err != nil {
		return nil, err
	}
	if err := validateWorkspaceDatabase(dest); err != nil {
		return nil, err
	}
	if err := CheckpointTruncateStore(dest); err != nil {
		return nil, err
	}
	return stats, nil
}

func validateWorkspaceDatabase(dest string) error {
	// Windows cannot publish the staged file while a pooled handle is open.
	defer discardIdleReaders(dest)
	if _, err := LoadStateFrom(dest); err != nil {
		return err
	}
	_, err := ListWorkspacesFrom(dest)
	return err
}

func (p *WorkspaceExportPlan) copyDatabase(c *Connection, source string, rewrites map[string]string) (*WorkspaceExportDBStats, error) {
	if _, err := c.Exec("ATTACH DATABASE ?1 AS src", core.SQLiteFileURI(source, "mode=ro")); err != nil {
		return nil, err
	}
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("PRAGMA defer_foreign_keys=ON"); err != nil {
		return nil, err
	}
	if err := p.prepare(tx, "src."); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM workspaces WHERE workspace_id IN export_workspace OR name_key IN (SELECT name_key FROM src.workspaces WHERE workspace_id IN export_workspace);
 DELETE FROM activity_read_frontier; DELETE FROM decision_card_sequence; DELETE FROM history_meta; DELETE FROM daemon_instance_metadata;`); err != nil {
		return nil, err
	}
	stats := &WorkspaceExportDBStats{}
	var copied []string
	for _, group := range workspaceExportTablePolicies {
		if group.kind == "sourcePurgeOnly" || group.kind == "blocker" || group.where == "" {
			continue
		}
		for _, table := range strings.Fields(group.tables) {
			n, err := copyWorkspaceTable(tx, table, group.where)
			if err != nil {
				return nil, fmt.Errorf("copy %s: %w", table, err)
			}
			if n > 0 {
				copied = append(copied, table)
			}
			stats.Rows += n
		}
	}
	if err := rememberExportHistory(tx); err != nil {
		return nil, err
	}
	for _, cp := range p.Checkpoints {
		if _, ok := rewrites[cp.SessionID]; !ok && cp.SHA256 != "" {
			return nil, fmt.Errorf("checkpoint for session %s needs a managed name", cp.SessionID)
		}
	}
	for id, name := range rewrites {
		if _, ok := core.HostPathSingleNormal(name); !ok {
			return nil, fmt.Errorf("invalid checkpoint name %q", name)
		}
		result, err := tx.Exec("UPDATE session_checkpoints SET archive_path=? WHERE session_id=?", pathToBlob(name), id)
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, fmt.Errorf("no checkpoint for session %s", id)
		}
	}
	if _, err := tx.Exec("INSERT INTO history_meta VALUES('legacy_complete','1')"); err != nil {
		return nil, err
	}
	if err := advanceExportSequences(tx, copied); err != nil {
		return nil, err
	}
	if err := commitWorkspace(tx); err != nil {
		return nil, err
	}
	if _, err := c.Exec("DETACH DATABASE src"); err != nil {
		return nil, err
	}
	for _, fts := range []string{"prompt_history_text", "history_messages_fts"} {
		if _, err := c.Exec("INSERT INTO " + fts + "(" + fts + ",rank) VALUES('integrity-check',1)"); err != nil {
			return nil, err
		}
	}
	return stats, nil
}

// SQLite creates sqlite_sequence with the first AUTOINCREMENT table. The
// inserts already created entries for every copied table that uses it.
func advanceExportSequences(tx *Transaction, copied []string) error {
	var present bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')
 AND EXISTS(SELECT 1 FROM src.sqlite_schema WHERE name='sqlite_sequence')`).Scan(&present); err != nil || !present {
		return err
	}
	names, err := json.Marshal(copied)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE main.sqlite_sequence AS d SET seq=s.seq FROM src.sqlite_sequence AS s
 WHERE d.name=s.name AND d.seq<s.seq AND d.name IN (SELECT value FROM json_each(?))`, string(names))
	return err
}

// A history-only session may have lost its operational row before its
// native identity was recorded. Keep the poller from importing it again.
func rememberExportHistory(tx *Transaction) error {
	return migrateQueryRows(tx, `SELECT session_id,harness,native_id FROM history_sessions
 WHERE session_id IN export_sessions AND source='mjolnir' AND native_id IS NOT NULL AND native_id!=''`, nil, func(scan func(...any) error) error {
		var id, h, n string
		if err := scan(&id, &h, &n); err != nil {
			return err
		}
		kind, err := core.ParseHarnessKind(h)
		if err != nil {
			warnUnsupportedNativeHarnessOnce(h)
			return nil
		}
		key := core.NativeIdentityKey(kind, n)
		_, err = tx.Exec("INSERT INTO history_native_ownership VALUES(?,?,?) ON CONFLICT(harness,native_id) DO NOTHING", key.Harness.ID(), key.NativeSessionID, id)
		return err
	})
}

func PurgeExportedWorkspace(source string, p *WorkspaceExportPlan) error {
	if !p.remove {
		return errors.New("workspace not inspected for removal")
	}
	c, err := OpenConnectionReadWrite(source)
	if err != nil {
		return err
	}
	defer c.Close()
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := p.prepare(tx, ""); err != nil {
		return err
	}
	// The receipts stay (see the policy for session_create_commands); mark
	// them so a retry learns the session moved rather than was destroyed.
	if _, err := tx.Exec("UPDATE session_create_commands SET exported=1 WHERE session_id IN export_sessions"); err != nil {
		return fmt.Errorf("mark exported creation receipts: %w", err)
	}
	for _, id := range p.SessionIDs {
		if err := rememberHistoryOwnership(tx, id); err != nil {
			return err
		}
	}
	if err := rememberExportHistory(tx); err != nil {
		return err
	}
	for i := len(workspaceExportTablePolicies) - 1; i >= 0; i-- {
		group := workspaceExportTablePolicies[i]
		if group.where == "" || group.kind == "reference" || group.kind == "blocker" {
			continue
		}
		tables := strings.Fields(group.tables)
		for j := len(tables) - 1; j >= 0; j-- {
			table := tables[j]
			where := group.where
			switch table {
			case "client_session_state", "client_read_frontiers":
				// A move leaves old workspace rows behind. Only copy live pairs,
				// but purge stale rows on either side of the removed workspace.
				where = "workspace_id IN export_workspace OR session_id" + selected
			case "history_native_ownership":
				// Native files remain on the host. Both instances must suppress re-import.
				continue
			case "history_meta", "decision_card_sequence", "activity_read_frontier":
				continue
			case "workspaces", "workspace_layouts", "workspace_pane_sizes":
				if p.WorkspaceID == core.DefaultWorkspaceID {
					continue
				}
			}
			if _, err := tx.Exec("DELETE FROM " + table + " WHERE " + strings.ReplaceAll(where, "@", "")); err != nil {
				return fmt.Errorf("purge %s: %w", table, err)
			}
			if table == "detached_drafts" && p.WorkspaceID != core.DefaultWorkspaceID {
				// Unrevisioned drafts can still point at the workspace a session left.
				// Rebind them before removing that workspace and discard only orphans.
				if _, err := tx.Exec(`UPDATE detached_drafts AS d SET workspace_id=c.workspace_id
 FROM session_contexts AS c JOIN workspaces USING(workspace_id)
 WHERE d.workspace_id IN export_workspace AND d.session_id=c.session_id AND c.workspace_id!=d.workspace_id;
 DELETE FROM detached_drafts WHERE workspace_id IN export_workspace`); err != nil {
					return fmt.Errorf("rebind remaining session drafts: %w", err)
				}
			}
		}
	}
	if _, err := tx.Exec("UPDATE activity_read_frontier SET revision=revision+1"); err != nil {
		return err
	}
	var remaining int64
	if err := tx.QueryRow("SELECT count(*) FROM session_contexts WHERE session_id IN export_sessions").Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return fmt.Errorf("%d exported session contexts remain", remaining)
	}
	return commitWorkspace(tx)
}
