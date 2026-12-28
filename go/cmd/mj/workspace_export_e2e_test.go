package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWorkspaceExport(t *testing.T) {
	root := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LocalAppData", "XDG_DATA_HOME"} {
		t.Setenv(key, root)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	for _, key := range ambientVariables {
		t.Setenv(key, "")
	}
	run := func(instance string, args ...string) string {
		t.Helper()
		cmd := ownTestDaemons(mjCommand(t, append([]string{"--instance", instance}, args...)...))
		out, err := core.RunWithInput(cmd, nil)
		check(err)
		if !out.Status.Success() {
			t.Fatalf("%v: %s %s", cmd.Args, out.Stderr, out.Stdout)
		}
		return string(out.Stdout)
	}
	for _, instance := range []string{"src", "dst"} {
		t.Cleanup(func() { run(instance, "daemon", "stop") })
	}
	src, err := core.NamedInstanceDataLayout("src")
	check(err)
	dst, err := core.NamedInstanceDataLayout("dst")
	check(err)
	check(os.MkdirAll(src.Root(), 0700))
	check(store.InitializeEmptyStoreAt(src.Database()))
	data := []byte("export fixture")
	archive := "moved-3-archive-" + strings.Repeat("f", 32) + ".hel.zip"
	check(core.AtomicWrite(filepath.Join(src.SessionsDir(), archive), data))
	attachments, err := core.AttachmentStoreControllerAt(src, "moved")
	check(err)
	ref, err := core.NewFileAttachmentRef(data, "note.txt", "text/plain")
	check(err)
	check(attachments.InstallFile(&ref, data))
	body, err := json.Marshal(core.TranscriptBodySystem{Text: "spill text"})
	check(err)
	frame, err := store.AppendToolDetail(src.Root(), "moved", "spill", string(body))
	check(err)
	c, err := store.OpenConnectionReadWrite(src.Database())
	check(err)
	_, err = c.Exec(`INSERT INTO workspaces VALUES
('keep','keep-ws','keep-ws','2026-12-28T00:00:00Z','2026-12-28T00:00:00Z'),
('move','move-ws','move-ws','2026-12-28T00:00:00Z','2026-12-28T00:00:00Z');
INSERT INTO session_contexts(session_id,bundle_id,workspace_id,created_at) VALUES
('archived','project','move','2026-12-28T00:00:00Z');
INSERT INTO history_sessions(session_id,source,tool) VALUES('archived','mjolnir','codex');
INSERT INTO history_messages(id,session_id,item_key,sort_pos,role,text) VALUES(75,'archived','message',2,'user','recorded sample');`)
	check(err)
	check(c.Close())
	for id, ws := range map[string]string{"kept": "keep", "moved": "move"} {
		session := store.TestSession(id, "project")
		session.WorkspaceID = ws
		session.TargetTemplateID = "localhost"
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		session.TargetRuntime = &settings
		session.Target = nil
		if id == "moved" {
			session.Checkpoint.ArchivePath = filepath.Join(src.SessionsDir(), archive)
			session.Checkpoint.Sha256 = store.MirrorManifestSHA256(data)
			session.Checkpoint.EventFrontier = 3
		} else {
			session.Checkpoint = nil
		}
		check(store.SaveSessionTo(src.Database(), &session))
	}
	c, err = store.OpenConnectionReadWrite(src.Database())
	check(err)
	// Both stopped sessions have already released their environments.
	_, err = c.Exec("UPDATE environments SET phase='reclaimed'")
	check(err)
	_, err = c.Exec(`INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len) VALUES('moved','spill',1,0,0,'{}',?,?)`, frame.Offset, frame.Len)
	check(err)
	check(c.Close())
	run("src", "workspaces", "list", "--json")
	// Simulate a crash between hard-linking a payload and publishing the database.
	stage := ".mj-workspace-export-stage.interrupted"
	rel := filepath.Join("sessions", archive)
	staged := filepath.Join(dst.Root(), stage, rel)
	marker := filepath.Join(dst.Root(), ".mj-export-publish.interrupted.json")
	manifest, err := json.Marshal(map[string]any{"StageDir": stage, "OwnedPaths": []string{"sessions", rel}})
	check(err)
	check(core.AtomicWrite(staged, data))
	check(core.AtomicWrite(marker, manifest))
	check(os.Mkdir(dst.SessionsDir(), 0700))
	check(os.Link(staged, filepath.Join(dst.Root(), rel)))
	cmd := ownTestDaemons(mjCommand(t, "--instance", "dst", "workspaces", "list"))
	out, err := core.RunWithInput(cmd, nil)
	check(err)
	if out.Status.Success() || !strings.Contains(string(out.Stderr), "interrupted workspace export") {
		t.Fatalf("startup after interrupted export: %s %s", out.Stderr, out.Stdout)
	}
	for _, path := range []string{dst.Database(), dst.InstanceIdentity(), dst.SessionsDir(), filepath.Join(dst.Root(), stage), marker} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent: %v", path, err)
		}
	}
	output := run("src", "workspaces", "export", "move-ws", "--dest-instance", "dst", "--remove", "--json")
	var r controller.WorkspaceExportResult
	check(json.Unmarshal([]byte(output), &r))
	if !r.RemovedFromSource || !r.WorkspaceRemoved || !r.SourceDaemonRestarted ||
		r.OperationalSessions != 1 || r.HistoryOnlySessions != 1 || r.ToolDetailFiles != 1 ||
		r.CheckpointArchives != 1 || r.AttachmentSessions != 1 || r.MirrorSessions != 0 || len(r.CleanupWarnings) > 0 {
		t.Fatal(output)
	}
	verify := func(instance, want, exclude, session string, archived bool) {
		t.Helper()
		ws := run(instance, "workspaces", "list", "--json")
		if !strings.Contains(ws, want) || strings.Contains(ws, exclude) {
			t.Fatalf("%s: %s", instance, ws)
		}
		var list server.SessionListResponse
		sessions := run(instance, "sessions", "--json")
		check(json.Unmarshal([]byte(sessions), &list))
		if len(list.Sessions) != 1 || list.Sessions[0].ID != session {
			t.Fatalf("%s: %s", instance, sessions)
		}
		history := run(instance, "history", "search", "recorded", "--json")
		if strings.Contains(history, "archived") != archived {
			t.Fatalf("%s: %s", instance, history)
		}
	}
	verify("src", "keep-ws", "move-ws", "kept", false)
	verify("dst", "move-ws", "keep-ws", "moved", true)
	copied, err := os.ReadFile(filepath.Join(dst.SessionsDir(), archive))
	check(err)
	if string(copied) != string(data) {
		t.Fatal("checkpoint contents differ")
	}
	destAttachments, err := core.AttachmentStoreControllerAt(dst, "moved")
	check(err)
	attached, err := destAttachments.ReadFile(&ref)
	check(err)
	if string(attached) != string(data) {
		t.Fatal("attachment contents differ")
	}
	detail, err := store.ReadToolDetail(dst.Root(), "moved", "spill", frame.Offset, frame.Len)
	check(err)
	if detail.(core.TranscriptBodySystem).Text != "spill text" {
		t.Fatal(detail)
	}
	a, err := os.ReadFile(src.InstanceIdentity())
	check(err)
	b, err := os.ReadFile(dst.InstanceIdentity())
	check(err)
	if string(a) == string(b) {
		t.Fatal("shared instance identity")
	}
	if _, err := os.Stat(core.ConfigPathForInstance("dst")); !os.IsNotExist(err) {
		t.Fatalf("destination config: %v", err)
	}
}
