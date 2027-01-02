package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func exportFixture(t *testing.T) (*Connection, core.DataLayout) {
	t.Helper()
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	layout := core.DataLayoutAt(t.TempDir())
	c, err := openWritableCheckingFence(layout.Database(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	schemaTestExec(t, c, `INSERT INTO workspaces VALUES('keep','Keep','keep','2026-12-28T00:00:00Z','2026-12-28T00:00:00Z');
 INSERT INTO session_contexts(session_id,bundle_id,workspace_id,created_at) VALUES ('a','project','default','2026-12-28T00:00:00Z'),('history','project','default','2026-12-28T00:00:00Z'),('other','project','keep','2026-12-28T00:00:00Z');
 INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
 SELECT session_id,'title','codex','codex','local','stopped','2026-12-28T00:00:00Z' FROM session_contexts WHERE session_id!='history';`)
	return c, layout
}

func TestWorkspaceExportSchema(t *testing.T) {
	c, _ := exportFixture(t)
	policies := map[string]string{}
	for _, p := range workspaceExportTablePolicies {
		for _, name := range strings.Fields(p.tables) {
			if policies[name] != "" {
				t.Errorf("duplicate %s", name)
			}
			policies[name] = p.kind
		}
	}
	for _, fts := range []string{"prompt_history_text", "history_messages_fts"} {
		for _, suffix := range []string{"", "_data", "_idx", "_content", "_docsize", "_config"} {
			policies[fts+suffix] = "fts"
		}
	}
	names, err := schemaStrings(c, "SELECT name FROM pragma_table_list WHERE schema='main' AND name NOT GLOB 'sqlite_*'")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if policies[name] == "" {
			t.Errorf("unclassified %s", name)
		}
		delete(policies, name)
	}
	for name, kind := range policies {
		if kind != "fts" {
			t.Errorf("missing %s", name)
		}
	}
}

func TestWorkspaceExportRoundTrip(t *testing.T) {
	c, l := exportFixture(t)
	schemaTestExec(t, c, `
 INSERT INTO environments VALUES('env','a',NULL,'reclaimed','{}');
 INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,target_template_id) VALUES('lease','env','a','local','local');
 UPDATE environments SET target_lease_id='lease';
 INSERT INTO environment_reports VALUES('env','a','path');

 INSERT INTO session_mirrors VALUES('a',1,1,'2026-12-28T00:00:00Z','build','{}',NULL);
 INSERT INTO materialized_sessions(session_id) VALUES('a');
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len) VALUES('a','spill',1,0,0,'{}',10,35);
 INSERT INTO prompt_history(session_id,submitted_at,text,drawn_text) VALUES('a','2026-12-28T00:00:00Z','original','drawn sample');
 INSERT INTO history_sessions(session_id,source,tool) VALUES('history','mjolnir','codex');
 INSERT INTO history_messages(id,session_id,item_key,sort_pos,role,text) VALUES(75,'history','message',2,'user','recorded sample');
 INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status) VALUES('action','history',75,'call','completed');
 INSERT INTO role_assignment_changes VALUES(51,0,'global');
 INSERT INTO workspace_layouts VALUES('default','layout');
 INSERT INTO workspace_pane_sizes VALUES('default','standard','standard','standard');
 INSERT INTO session_unfinished_turns VALUES('a','stale');
 INSERT INTO api_events VALUES(12,'a',0,'{}'),(29,'other',0,'{}');
 INSERT INTO startup_steps(sequence,session_id,command_id,step_json) VALUES(3,'a','cmd','{}'),(36,'other','next','{}');
 INSERT INTO detached_drafts(draft_id,workspace_id,session_id,source,owner_pid,saved_at,text) VALUES('draft','keep','a','test',123,'2026-12-28T00:00:00Z','draft');
 INSERT INTO client_session_state VALUES('client','default','a','message','2026-12-28T00:00:00Z');
 INSERT INTO client_read_frontiers VALUES('client','default','a',95,'2026-12-28T00:00:00Z');
 INSERT INTO activity_feed_entries VALUES(2,'retained','one','{"seq":2,"kind":"decision","session_id":"a"}'),
 (4,'retained','two','{"seq":4,"kind":"response","holder":"a","response":{"choice":"yes"}}'),
 (6,'retained','three','{"seq":6,"kind":"launch","launch_workspace_id":"default"}'),
 (7,'retained','four','{"seq":7,"kind":"decision","session_id":"other"}');
 INSERT OR REPLACE INTO activity_read_frontier VALUES(1,10,5,7,1,9);
 INSERT INTO decision_cards(decision_id,session_id,status,created_at_ms,change_seq,headline,options_json) VALUES('decision','a','open',1,9,'choose','[]');
 INSERT OR REPLACE INTO decision_card_sequence VALUES(1,13);
 INSERT INTO decision_artifacts(artifact_id,decision_id,source_path,status,mime_type,width,height,created_at_ms,bytes) VALUES('image','decision','a.png','ready','image/png',2,3,1,x'89504e47');
 INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at) VALUES('owner','repo',1,'issue','item','url','2026-12-28T00:00:00Z');
 INSERT INTO github_watch_subscriptions VALUES('owner','repo',1,'a','creator','2026-12-28T00:00:00Z'),('owner','repo',1,'other','watcher','2026-12-28T00:00:00Z');`)
	schemaTestExec(t, c, "INSERT INTO session_checkpoints VALUES('a',?,lower(hex(zeroblob(32))),'2026-12-28T00:00:00Z',45)", pathToBlob(filepath.Join(t.TempDir(), "external.zip")))
	dst := core.DataLayoutAt(t.TempDir()).Database()
	p, err := InspectWorkspaceExport(c, l, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Checkpoints) != 1 || len(p.Mirrors) != 1 || p.ToolDetailBounds["a"] != 45 || len(p.HistoryOnlySessions) != 1 {
		t.Fatalf("%+v", p)
	}
	if _, err := ExportWorkspaceDatabase(l.Database(), dst, p, map[string]string{"a": "new.zip"}, true); err != nil {
		t.Fatal(err)
	}
	d, err := OpenConnectionReadOnly(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	assertRows := func(q Queryer, expected int, queries ...string) {
		t.Helper()
		for _, query := range queries {
			var n int
			if err := q.QueryRow("SELECT count(*) FROM " + query).Scan(&n); err != nil || n != expected {
				t.Errorf("%s = %d want %d (%v)", query, n, expected, err)
			}
		}
	}
	assertRows(d, 1, "sessions",
		"environments JOIN environment_workers ON target_lease_id=lease_id",
		"prompt_history_text WHERE prompt_history_text MATCH 'drawn'",
		"history_messages_fts WHERE history_messages_fts MATCH 'recorded'",
		"history_actions",
		"detached_drafts WHERE owner_pid IS NULL AND workspace_id='default'",
		"client_session_state WHERE workspace_id='default'",
		"client_read_frontiers WHERE workspace_id='default'",
		"decision_cards",
		"decision_artifacts WHERE artifact_id='image' AND status='ready' AND mime_type='image/png' AND bytes=x'89504e47'",
		"decision_card_sequence WHERE seq=13",
		"activity_read_frontier WHERE revision=10 AND high_water_seq=7 AND decision_seq=9",
		"sqlite_sequence WHERE name='api_events' AND seq=29",
		"sqlite_sequence WHERE name='startup_steps' AND seq=36",
		"history_meta WHERE key='legacy_complete' AND value='1'")
	var archive []byte
	schemaTestRow(t, d, "SELECT archive_path FROM session_checkpoints", nil, &archive)
	if blobToPath(archive) != "new.zip" {
		t.Fatal(blobToPath(archive))
	}
	assertRows(d, 3, "activity_feed_entries")
	assertRows(d, 0, "sqlite_sequence WHERE name='role_assignment_changes' AND seq=51")
	activity, err := loadActivityState(d)
	if err != nil {
		t.Fatal(err)
	}
	if answer := activity.Rows["two"]; answer.Response == nil || answer.Response.Choice != "yes" {
		t.Fatal(answer)
	}
	schemaTestExec(t, c, `INSERT INTO session_create_commands(command_id,request_digest,session_id) VALUES('exported','d','a'),('kept','d','other'),('destroyed','d','gone')`)
	if err := PurgeExportedWorkspace(l.Database(), p); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]CreateReceipt{
		"exported":  {SessionID: "a", Digest: "d", Status: CreateStatusExported},
		"kept":      {SessionID: "other", Digest: "d", Status: CreateStatusAvailable},
		"destroyed": {SessionID: "gone", Digest: "d", Status: CreateStatusDestroyed},
	} {
		if got, err := cancelCreateCommandWith(c, id); err != nil || got == nil || *got != want {
			t.Errorf("receipt %s = %+v (%v), want %+v", id, got, err, want)
		}
	}
	assertRows(c, 0, "session_unfinished_turns", "history_sessions", "session_keep_s3",
		"history_messages_fts WHERE history_messages_fts MATCH 'recorded'",
		"prompt_history_text WHERE prompt_history_text MATCH 'drawn'",
		"environments",
		"decision_cards",
		"decision_artifacts",
		"client_session_state")
	assertRows(c, 1, "workspaces WHERE workspace_id='default'",
		"workspace_layouts WHERE workspace_id='default' AND layout='layout'",
		"workspace_pane_sizes WHERE workspace_id='default'",
		"sessions WHERE session_id='other'",
		"session_contexts",
		"activity_feed_entries WHERE seq=7",
		"activity_read_frontier WHERE revision=11 AND high_water_seq=7",
		"github_watch_items",
		"github_watch_subscriptions WHERE session_id='other'")
	name := "KEEP"
	w, err := ResolveWorkspaceExportTarget(l.Database(), &name)
	if err != nil || w.ID != "keep" {
		t.Fatal(w, err)
	}
	second, err := InspectWorkspaceExport(c, l, w.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExportWorkspaceDatabase(l.Database(), filepath.Join(t.TempDir(), "mj.sqlite3"), second, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := PurgeExportedWorkspace(l.Database(), second); err != nil {
		t.Fatal(err)
	}
	assertRows(c, 0, "workspaces WHERE workspace_id='keep'")
}

func TestWorkspaceExportBlockers(t *testing.T) {
	c, l := exportFixture(t)
	if _, err := ResolveWorkspaceExportTarget(l.Database(), nil); err == nil || !strings.Contains(err.Error(), "Keep") {
		t.Fatal(err)
	}
	cases := map[string]string{
		"running":      "UPDATE sessions SET state='running' WHERE session_id='a'",
		"parked":       "UPDATE sessions SET state='parked' WHERE session_id='a'",
		"error":        "UPDATE sessions SET state='error' WHERE session_id='a'",
		"target":       "INSERT INTO session_targets(session_id,kind) VALUES('a','local')",
		"lost":         "UPDATE sessions SET state='lost' WHERE session_id='a'; INSERT INTO session_targets(session_id,kind) VALUES('a','local')",
		"subagent":     "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES('a','other','id','{}')",
		"accounting":   "INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES('other','a','task')",
		"environment":  "INSERT INTO environments VALUES('env','other',NULL,'reclaimed','{}'); INSERT INTO environment_bindings VALUES('a','env')",
		"orphanWorker": "INSERT INTO environments VALUES('env','missing',NULL,'active','{}');INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,target_template_id) VALUES('lease','env','a','local','local')",
		"retiring":     "INSERT INTO environments VALUES('env','a',NULL,'retiring','{}')",
		"restart":      "INSERT INTO session_restart_intents(session_id,operation_id,phase,updated_at) VALUES('a','op','stopping','now')",
		"resume":       "INSERT INTO session_resume_intents VALUES('a','op','repairing','env','ordinary',0,'{}',NULL,'now','now')",
		"worker":       "INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase) VALUES('a','op','{}','build','prepared')",
		"move":         "",
		"ec2":          `INSERT INTO ec2_host_replacements(target_name,replacement_id,old_operation,old_instance_id,region,account,phase,started_at,updated_at,placements_json,sessions_to_resume_json,resumed_sessions_json,reap_timestamps_json) VALUES('host','id','op','instance','region','account','fencing','now','now','[]','[{"session_id":"a"}]','{}','[]')`,
	}
	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			tx, err := c.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if name == "move" {
				record := session("a", "project")
				op := moveTestOperation(&record)
				moveTestSave(t, tx, &op)
			} else {
				schemaTestExec(t, tx, query)
			}
			if _, err := InspectWorkspaceExport(tx, l, "default", false); err == nil {
				t.Fatal("accepted blocked export")
			} else if name == "orphanWorker" && !strings.Contains(err.Error(), "environment still owned") {
				t.Fatal(err)
			} else if name == "move" && !strings.Contains(err.Error(), "pending move") {
				t.Fatal(err)
			}
		})
	}
	schemaTestExec(t, c, "DELETE FROM history_meta")
	path, err := core.SessionIndexDBPath()
	if err != nil {
		t.Fatal(err)
	}
	wiki, err := OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer wiki.Close()
	schemaTestExec(t, wiki, "CREATE TABLE archive(session_id TEXT); INSERT INTO archive VALUES('history')")
	for _, remove := range []bool{false, true} {
		if _, err := InspectWorkspaceExport(c, l, "default", remove); err == nil || !strings.Contains(err.Error(), "legacy history import to finish before exporting session history") {
			t.Fatalf("remove=%t: %v", remove, err)
		}
	}
}

func TestWorkspaceExportRefusesIgnoredRow(t *testing.T) {
	c, l := exportFixture(t)
	// Simulate a legacy mailbox entry with only a context left for its target.
	schemaTestExec(t, c, `DROP TRIGGER mailbox_outbox_live_target;
 INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at) VALUES('message','history','{}',0,'now')`)
	p, err := InspectWorkspaceExport(c, l, "default", false)
	if err != nil {
		t.Fatal(err)
	}
	dst := core.DataLayoutAt(t.TempDir()).Database()
	if _, err := ExportWorkspaceDatabase(l.Database(), dst, p, nil, false); err == nil || !strings.Contains(err.Error(), "expected 1 rows, inserted 0") {
		t.Fatal(err)
	}
}

func TestWorkspaceExportManagedArchiveReferences(t *testing.T) {
	c, l := exportFixture(t)
	if err := os.MkdirAll(l.SessionsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	name := "a-5-archive-" + strings.Repeat("a", 32) + ".hel.zip"
	for _, file := range []string{name, "other-" + name, name + ".temp"} {
		if err := os.WriteFile(filepath.Join(l.SessionsDir(), file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := InspectWorkspaceExport(c, l, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Checkpoints) != 1 || p.Checkpoints[0].Frontier != 5 || !p.Checkpoints[0].Managed {
		t.Fatal(p.Checkpoints)
	}
	schemaTestExec(t, c, "INSERT INTO session_checkpoints VALUES('other',?,lower(hex(zeroblob(32))),'now',5)", pathToBlob(name))
	if _, err := InspectWorkspaceExport(c, l, "default", true); err == nil || !strings.Contains(err.Error(), "unrelated session other") {
		t.Fatal(err)
	}
	schemaTestExec(t, c, `DELETE FROM session_checkpoints;INSERT INTO session_restart_intents(session_id,operation_id,phase,updated_at,handoff_json) VALUES('other','op','stopping','now',json_object('archive_path',?))`, filepath.Join(l.SessionsDir(), name))
	if _, err := InspectWorkspaceExport(c, l, "default", true); err == nil || !strings.Contains(err.Error(), "unrelated session other") {
		t.Fatal(err)
	}
	schemaTestExec(t, c, "DELETE FROM session_restart_intents;UPDATE session_contexts SET workspace_id='default' WHERE session_id='other'")
	if err := PurgeExportedWorkspace(l.Database(), p); err == nil || !strings.Contains(err.Error(), "membership changed") {
		t.Fatal(err)
	}
}

func TestWorkspaceExportEmpty(t *testing.T) {
	l := core.DataLayoutAt(t.TempDir())
	c, err := openWritableCheckingFence(l.Database(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	missing := "missing"
	checkMissing := func(selector *string, want string) {
		t.Helper()
		if _, err := ResolveWorkspaceExportTarget(l.Database(), selector); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	checkMissing(nil, "no workspace exists to export")
	checkMissing(&missing, `workspace "missing" not found; no workspaces exist`)
	schemaTestExec(t, c, `INSERT INTO workspaces VALUES('empty','Empty','empty','now','now');
 INSERT INTO detached_drafts(draft_id,workspace_id,source,saved_at,text) VALUES('draft','empty','test','now','draft');`)
	checkMissing(&missing, `workspace "missing" not found; available workspaces: Empty (empty)`)
	w, err := ResolveWorkspaceExportTarget(l.Database(), nil)
	if err != nil || w.ID != "empty" {
		t.Fatal(w, err)
	}
	p, err := InspectWorkspaceExport(c, l, w.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	dst := core.DataLayoutAt(t.TempDir()).Database()
	if _, err := ExportWorkspaceDatabase(l.Database(), dst, p, nil, true); err != nil {
		t.Fatal(err)
	}
	d, err := OpenConnectionReadOnly(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var count int
	schemaTestRow(t, d, "SELECT count(*) FROM detached_drafts WHERE workspace_id='empty' AND session_id IS NULL", nil, &count)
	if count != 1 {
		t.Fatal(count)
	}
	schemaTestRow(t, d, "SELECT count(*) FROM sqlite_sequence WHERE name IN ('api_events','startup_steps')", nil, &count)
	if count != 0 {
		t.Fatal(count)
	}
	if err := PurgeExportedWorkspace(l.Database(), p); err != nil {
		t.Fatal(err)
	}
	checkMissing(nil, "no workspace exists to export")
}

func TestWorkspaceExportRetainsNativeOwners(t *testing.T) {
	c, l := exportFixture(t)
	schemaTestExec(t, c, `UPDATE sessions SET native_session_id='current' WHERE session_id='a';
 INSERT INTO session_native_conversations(session_id,harness_kind,native_session_id,released_seq) VALUES('a','codex','prior',0);
 INSERT INTO history_sessions(session_id,source,tool,harness,native_id) VALUES('history','mjolnir','codex','codex','archived');
 INSERT INTO history_native_ownership VALUES('codex','known','history');`)
	p, err := InspectWorkspaceExport(c, l, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	dst := core.DataLayoutAt(t.TempDir()).Database()
	if _, err = ExportWorkspaceDatabase(l.Database(), dst, p, nil, true); err != nil {
		t.Fatal(err)
	}
	if err = PurgeExportedWorkspace(l.Database(), p); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"sessions", "session_contexts", "session_native_conversations", "history_sessions"} {
		var n int
		schemaTestRow(t, c, "SELECT count(*) FROM "+table+" WHERE session_id IN ('a','history')", nil, &n)
		if n != 0 {
			t.Fatalf("remaining rows in %s: %d", table, n)
		}
	}
	d, err := OpenConnectionReadOnly(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for name, conn := range map[string]*Connection{"source": c, "destination": d} {
		owners, err := NativeHistoryOwners(conn)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"current", "prior", "known", "archived"} {
			if !owners[NativeHistoryID("codex", id)] {
				t.Errorf("%s missing owner for %s", name, id)
			}
		}
	}
}

func TestWorkspaceExportKeepS3(t *testing.T) {
	c, l := exportFixture(t)
	schemaTestExec(t, c, `INSERT INTO session_keep_s3(session_id,bucket,prefix,region,account,manifest_json,updated_at_ms) VALUES('a','bucket','prefix','region','account','{}',0)`)
	for _, manifest := range []string{`{"retired":false}`, `{"retired":true}`, `{"prune_pending":true}`, `{"pending_cleanup":[{}]}`, "{}", ""} {
		schemaTestExec(t, c, "UPDATE session_keep_s3 SET manifest_json=?", manifest)
		for _, remove := range []bool{false, true} {
			if _, err := InspectWorkspaceExport(c, l, "default", remove); err == nil || !strings.Contains(err.Error(), "session a still has EC2 keep data") {
				t.Fatalf("manifest %q remove=%t: %v", manifest, remove, err)
			}
			if _, err := InspectWorkspaceExport(c, l, "keep", remove); err != nil {
				t.Fatalf("unrelated workspace: %v", err)
			}
		}
	}
}

func TestWorkspaceExportRelativeCheckpoint(t *testing.T) {
	c, l := exportFixture(t)
	t.Chdir(filepath.Dir(l.Root()))
	t.Setenv("MJ_DATA_DIR", filepath.Base(l.Root()))
	rel := core.CurrentDataLayout()
	name := "a-1-archive-" + strings.Repeat("f", 32) + ".hel.zip"
	schemaTestExec(t, c, `INSERT INTO session_checkpoints VALUES('a',?,lower(hex(zeroblob(32))),'now',1)`, pathToBlob(name))
	p, err := InspectWorkspaceExport(c, rel, "default", false)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := filepath.Abs(filepath.Join(rel.SessionsDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Checkpoints) != 1 || !p.Checkpoints[0].Managed || p.Checkpoints[0].Path != expected {
		t.Fatalf("%+v", p.Checkpoints)
	}
	if _, err := ExportWorkspaceDatabase(rel.Database(), core.DataLayoutAt(t.TempDir()).Database(), p, nil, false); err == nil || !strings.Contains(err.Error(), "needs a managed name") {
		t.Fatalf("missing rewrite: %v", err)
	}
	schemaTestExec(t, c, "UPDATE session_checkpoints SET archive_path=?", pathToBlob(filepath.Join("nested", name)))
	if _, err := InspectWorkspaceExport(c, rel, "default", false); err == nil || !strings.Contains(err.Error(), "invalid checkpoint path") {
		t.Fatalf("relative path: %v", err)
	}
}

func TestWorkspaceExportMovedSession(t *testing.T) {
	for _, workspace := range []string{"keep", "new"} {
		t.Run(workspace, func(t *testing.T) {
			c, l := exportFixture(t)
			schemaTestExec(t, c, `INSERT INTO workspaces VALUES('new','New','new','2026-12-28T00:00:00Z','2026-12-28T00:00:00Z');
 INSERT INTO client_session_state VALUES('client','keep','other','stale','now');
 INSERT INTO client_read_frontiers VALUES('client','keep','other',5,'now');
 INSERT INTO detached_drafts(draft_id,workspace_id,session_id,source,owner_pid,saved_at,text)
 VALUES('moved','keep','other','test',123,'now','moved draft'),('workspace','keep',NULL,'test',321,'now','workspace draft');`)
			if err := SetSessionsWorkspaceAt(l.Database(), []string{"other"}, "new"); err != nil {
				t.Fatal(err)
			}
			schemaTestExec(t, c, `INSERT INTO client_session_state VALUES('client','new','other','live','now');
 INSERT INTO client_read_frontiers VALUES('client','new','other',42,'now');`)
			p, err := InspectWorkspaceExport(c, l, workspace, true)
			if err != nil {
				t.Fatal(err)
			}
			dst := core.DataLayoutAt(t.TempDir()).Database()
			if _, err = ExportWorkspaceDatabase(l.Database(), dst, p, nil, true); err != nil {
				t.Fatal(err)
			}
			if err = PurgeExportedWorkspace(l.Database(), p); err != nil {
				t.Fatal(err)
			}
			d, err := OpenConnectionReadOnly(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			check := func(q Queryer, want int, tables ...string) {
				t.Helper()
				for _, table := range tables {
					var count int
					schemaTestRow(t, q, "SELECT count(*) FROM "+table, nil, &count)
					if count != want {
						t.Errorf("%s count=%d, want %d", table, count, want)
					}
				}
			}
			check(c, 0, "workspaces WHERE workspace_id='"+workspace+"'")
			owner, without := Queryer(c), Queryer(d)
			pid := "owner_pid=123"
			if workspace == "new" {
				owner, without = d, c
				pid = "owner_pid IS NULL"
			}
			check(owner, 1, "client_session_state", "client_session_state WHERE workspace_id='new' AND draft='live'", "client_read_frontiers", "client_read_frontiers WHERE workspace_id='new' AND through_event_ordinal=42",
				"detached_drafts WHERE workspace_id='new' AND session_id='other' AND revision IS NULL AND text='moved draft' AND "+pid)
			check(owner, 0, "detached_drafts WHERE session_id IS NULL")
			check(without, 0, "client_session_state", "client_read_frontiers", "detached_drafts WHERE session_id IS NOT NULL", "session_contexts WHERE session_id='other'")
			check(without, 1, "detached_drafts WHERE workspace_id='keep' AND session_id IS NULL AND text='workspace draft'")
		})
	}
}

func TestWorkspaceExportPreservesHostSnapshotCache(t *testing.T) {
	c, l := exportFixture(t)
	schemaTestExec(t, c, `INSERT INTO host_snapshot_cache(session_id,host,sha256,path,written_at)
 VALUES('a','local','sha-a','/cache/a.hel.zip','2026-12-28T00:00:00Z'),
 ('other','local','sha-other','/cache/other.hel.zip','2026-12-28T00:00:00Z')`)
	p, err := InspectWorkspaceExport(c, l, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	dst := core.DataLayoutAt(t.TempDir()).Database()
	if _, err := ExportWorkspaceDatabase(l.Database(), dst, p, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := PurgeExportedWorkspace(l.Database(), p); err != nil {
		t.Fatal(err)
	}
	var srcCount, dstCount int
	schemaTestRow(t, c, "SELECT count(*) FROM host_snapshot_cache WHERE session_id='a'", nil, &srcCount)
	if srcCount != 1 {
		t.Fatalf("source host_snapshot_cache rows for purged session=%d, want 1", srcCount)
	}
	d, err := OpenConnectionReadOnly(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	schemaTestRow(t, d, "SELECT count(*) FROM host_snapshot_cache", nil, &dstCount)
	if dstCount != 0 {
		t.Fatalf("destination host_snapshot_cache rows=%d, want 0", dstCount)
	}
}
