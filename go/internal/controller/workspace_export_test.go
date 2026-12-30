package controller

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type exportTestDaemon struct {
	events     string
	cancel     context.CancelFunc
	restartErr error
}

func (d *exportTestDaemon) DaemonConfiguredForContainer(context.Context) bool { return false }
func (d *exportTestDaemon) AcquireStartGuard(_ context.Context, path string) (any, error) {
	d.events += "guard "
	return core.AcquireFileLockBlocking(path)
}
func (d *exportTestDaemon) StopInstanceHolding(context.Context, any, bool) (bool, error) {
	d.events += "stop "
	if d.cancel != nil {
		d.cancel()
	}
	return true, nil
}
func (d *exportTestDaemon) ConnectOrStartHolding(ctx context.Context, g any) error {
	if ctx.Err() != nil || g.(*core.FileLock).File() == nil {
		return errors.New("lost guard or context")
	}
	d.events += "restart"
	return d.restartErr
}

func exportTestCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func exportTestSQL(t *testing.T, l core.DataLayout, q string, args ...any) {
	t.Helper()
	c, err := store.OpenConnectionReadWrite(l.Database())
	exportTestCheck(t, err)
	_, err = c.Exec(q, args...)
	exportTestCheck(t, errors.Join(err, c.Close()))
}
func exportTestSetup(t *testing.T) (core.DataLayout, WorkspaceExportOptions) {
	t.Helper()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	l := core.CurrentDataLayout()
	exportTestCheck(t, store.InitializeEmptyStoreAt(l.Database()))
	exportTestSQL(t, l, `INSERT INTO workspaces VALUES('keep','Keep','keep','2026-12-28T00:00:00Z','2026-12-28T00:00:00Z');
 INSERT INTO session_contexts(session_id,bundle_id,workspace_id,created_at) VALUES ('a','project','default','2026-12-28T00:00:00Z'),('b','project','default','2026-12-28T00:00:00Z'),('other','project','keep','2026-12-28T00:00:00Z');
 INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
 SELECT session_id,'title','codex','codex','local','stopped','2026-12-28T00:00:00Z' FROM session_contexts;`)
	dest := filepath.Join(t.TempDir(), "dest")
	id := "default"
	return l, WorkspaceExportOptions{Workspace: &id, DestDataDir: &dest, Remove: true}
}
func exportTestBlob(path string) []byte {
	if runtime.GOOS != "windows" {
		return []byte(path)
	}
	var blob []byte
	for _, unit := range utf16.Encode([]rune(path)) {
		blob = binary.LittleEndian.AppendUint16(blob, unit)
	}
	return blob
}

func TestExportWorkspaceRemove(t *testing.T) {
	l, o := exportTestSetup(t)
	dst := core.DataLayoutAt(*o.DestDataDir)
	data := []byte("sample")
	hash := store.MirrorManifestSHA256(data)
	managed := "a-3-archive-" + strings.Repeat("f", 32) + ".hel.zip"
	ext := filepath.Join(t.TempDir(), "archive.zip")
	detail := filepath.Join(l.ToolDetailsDir(), "a.mjtd")
	other := filepath.Join(l.ToolDetailsDir(), "other.mjtd")
	archive := filepath.Join(l.SessionsDir(), managed)
	live := filepath.Join(l.SessionMirrorBuildDir("a", "live"), "file")
	for _, path := range []string{other, archive, ext, live} {
		exportTestCheck(t, core.AtomicWrite(path, data))
	}
	body, err := json.Marshal(core.TranscriptBodySystem{Text: "tool details"})
	exportTestCheck(t, err)
	frame, err := store.AppendToolDetail(l.Root(), "a", "spill", string(body))
	exportTestCheck(t, err)
	exportTestSQL(t, l, "INSERT INTO materialized_sessions(session_id) VALUES('a')")
	exportTestSQL(t, l, "INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len) VALUES('a','spill',1,0,0,'{}',?,?)", frame.Offset, frame.Len)
	exportTestSQL(t, l, `INSERT INTO session_checkpoints VALUES('a',?,?,'2026-12-28T00:00:00Z',3),('b',?,?,'2026-12-28T00:00:00Z',4)`, exportTestBlob(managed), hash, exportTestBlob(ext), hash)
	m := checkpoint.Manifest{Git: core.GitCaptureCaptured{}, Files: []checkpoint.ManifestFile{{Path: "file", Storage: "live/file", SyncType: core.SyncTypeWholeFile, Len: uint64(len(data)), Sha256: &hash}}}
	shared := m.Files[0]
	shared.Path = "second"
	m.Files = append(m.Files, shared)
	raw, err := json.Marshal(m)
	exportTestCheck(t, err)
	exportTestCheck(t, core.AtomicWrite(filepath.Join(l.SessionMirrorBuildDir("a", "build"), "manifest.json"), raw))
	exportTestSQL(t, l, `INSERT INTO session_mirrors VALUES('a',1,1,'2026-12-28T00:00:00Z','build','',?)`, store.MirrorManifestSHA256(raw))
	a, err := core.AttachmentStoreControllerAt(l, "a")
	exportTestCheck(t, err)
	ref, err := core.NewFileAttachmentRef(data, "note.txt", "text/plain")
	exportTestCheck(t, err)
	exportTestCheck(t, a.InstallFile(&ref, data))
	daemon := &exportTestDaemon{}
	exportTestCheck(t, core.AtomicWrite(ext, []byte("bad")))
	if _, err = ExportWorkspace(t.Context(), o, daemon); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("corrupt archive: %v", err)
	}
	exportTestCheck(t, core.AtomicWrite(ext, data))
	daemon.events = ""
	r, err := ExportWorkspace(t.Context(), o, daemon)
	exportTestCheck(t, err)
	if !r.RemovedFromSource || r.WorkspaceRemoved || !r.SourceDaemonRestarted || len(r.CleanupWarnings) > 0 || r.ToolDetailFiles != 1 || r.CheckpointArchives != 2 || r.AttachmentSessions != 1 || r.MirrorSessions != 1 || daemon.events != "guard stop restart" {
		t.Fatalf("%+v %s", r, daemon.events)
	}
	for _, path := range []string{detail, archive, live, filepath.Join(dst.Root(), "config.toml"), dst.SessionAttachmentsDir("a") + ".deleted"} {
		exportTestCheck(t, exportAbsent(path))
	}
	dstID, ok, err := readStoreIdentity(dst)
	exportTestCheck(t, err)
	if !ok || dstID == core.LegacyInstanceIdentityFor("", l.Root()) {
		t.Fatalf("expected distinct destination identity, got %q (ok=%t)", dstID, ok)
	}
	_, err = os.Stat(l.SessionAttachmentsDir("a") + ".deleted")
	exportTestCheck(t, err)
	exportTestCheck(t, checkpoint.ValidatePublishedFiles(dst.SessionMirrorBuildDir("a", ""), &m))
	b, err := core.AttachmentStoreControllerAt(dst, "a")
	exportTestCheck(t, err)
	got, err := b.ReadFile(&ref)
	exportTestCheck(t, err)
	if string(got) != string(data) {
		t.Fatal("wrong attachment")
	}
	p, err := inspectExport(l, "keep", false)
	exportTestCheck(t, err)
	if strings.Join(p.SessionIDs, ",") != "other" {
		t.Fatal(p)
	}
	p, err = inspectExport(dst, "default", false)
	exportTestCheck(t, err)
	if len(p.Checkpoints) != 2 || !p.Checkpoints[1].Managed || store.ParseManagedCheckpointArchiveName(filepath.Base(p.Checkpoints[1].Path)) == nil {
		t.Fatal(p.Checkpoints)
	}
	_, err = store.ReadToolDetail(dst.Root(), "a", "spill", frame.Offset, frame.Len)
	exportTestCheck(t, err)
	for _, path := range []string{ext, other, filepath.Join(dst.SessionsDir(), managed), p.Checkpoints[1].Path} {
		digest, e := core.FileSHA256(path)
		if e != nil || digest != hash {
			t.Fatalf("%s: %s %v", path, digest, e)
		}
	}
}

func TestExportWorkspaceRestart(t *testing.T) {
	l, o := exportTestSetup(t)
	d := &exportTestDaemon{}
	exportTestSQL(t, l, "UPDATE sessions SET state='running' WHERE session_id='a'")
	if _, err := ExportWorkspace(t.Context(), o, d); err == nil || d.events != "" {
		t.Fatalf("active: %v %s", err, d.events)
	}
	exportTestSQL(t, l, `UPDATE sessions SET state='stopped';
 INSERT INTO materialized_sessions(session_id) VALUES('a');
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len) VALUES('a','spill',1,0,0,'{}',10,35)`)
	exportTestCheck(t, core.AtomicWrite(filepath.Join(l.ToolDetailsDir(), "a.mjtd"), []byte("short")))
	if _, err := ExportWorkspace(t.Context(), o, d); err == nil || !strings.Contains(err.Error(), "truncated") || d.events != "guard stop restart" {
		t.Fatalf("short: %v %s", err, d.events)
	}
	dst := core.DataLayoutAt(*o.DestDataDir)
	locks := map[string]os.FileInfo{}
	for _, path := range []string{dst.ControllerLock(), dst.DaemonStoreFenceLock(), dst.DaemonStartLock()} {
		info, err := os.Stat(path)
		exportTestCheck(t, err)
		locks[path] = info
	}
	exportTestCheck(t, exportAbsent(dst.Database()))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d = &exportTestDaemon{cancel: cancel}
	if _, err := ExportWorkspace(ctx, o, d); !errors.Is(err, context.Canceled) || d.events != "guard stop restart" {
		t.Fatalf("cancel: %v %s", err, d.events)
	}
	exportTestCheck(t, core.AtomicWrite(filepath.Join(l.ToolDetailsDir(), "a.mjtd"), make([]byte, 45)))
	_, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	exportTestCheck(t, err)
	for path, before := range locks {
		after, err := os.Stat(path)
		exportTestCheck(t, err)
		if !os.SameFile(before, after) {
			t.Fatalf("replaced lock %s", path)
		}
	}
}

func TestExportWorkspaceCollisions(t *testing.T) {
	l, o := exportTestSetup(t)
	d := &exportTestDaemon{}
	existing := core.DataLayoutAt(t.TempDir())
	exportTestCheck(t, core.AtomicWrite(existing.Database(), []byte("old")))
	busy := core.DataLayoutAt(t.TempDir())
	lock, err := core.AcquireFileLockBlocking(busy.DaemonStartLock())
	exportTestCheck(t, err)
	defer lock.Drop()
	payload := core.DataLayoutAt(t.TempDir())
	exportTestCheck(t, os.Mkdir(payload.SessionsDir(), 0700))
	for _, path := range []string{payload.Root(), existing.Root(), busy.Root(), l.Root(), filepath.Dir(l.Root())} {
		o.DestDataDir = &path
		if _, err = ExportWorkspace(t.Context(), o, d); err == nil || d.events != "" {
			t.Fatalf("collision %s: %v %s", path, err, d.events)
		}
	}
	nested := filepath.Join(l.Root(), "instances", "new")
	o.DestDataDir = &nested
	o.Remove = false
	d.restartErr = errors.New("restart failed")
	r, err := ExportWorkspace(t.Context(), o, d)
	if !errors.Is(err, d.restartErr) || r == nil || r.SourceDaemonRestarted {
		t.Fatalf("nested export: %+v %v", r, err)
	}
}

func TestExportWorkspaceReconcile(t *testing.T) {
	l, _ := exportTestSetup(t)
	for _, id := range []string{"a", "gone"} {
		name := id + ".mjtd"
		exportTestCheck(t, core.AtomicWrite(filepath.Join(l.ToolDetailsDir(), name), []byte("sample")))
		data, err := json.Marshal(exportCleanup{SessionIDs: []string{id}, ToolDetails: []string{name}})
		exportTestCheck(t, err)
		exportTestCheck(t, core.AtomicWrite(filepath.Join(l.Root(), exportCleanupPrefix+id+".json"), data))
	}
	broken := filepath.Join(l.Root(), exportCleanupPrefix+"0.json")
	exportTestCheck(t, core.AtomicWrite(broken, []byte("{")))
	if err := ReconcileExportCleanup(); err == nil || !strings.Contains(err.Error(), broken) {
		t.Fatalf("missing cleanup error: %v", err)
	}
	_, err := os.Stat(broken)
	exportTestCheck(t, err)
	exportTestCheck(t, exportAbsent(filepath.Join(l.ToolDetailsDir(), "gone.mjtd")))
	_, err = os.Stat(filepath.Join(l.ToolDetailsDir(), "a.mjtd"))
	exportTestCheck(t, err)
	for _, id := range []string{"a", "gone"} {
		exportTestCheck(t, exportAbsent(filepath.Join(l.Root(), exportCleanupPrefix+id+".json")))
	}
}

func TestExportWorkspaceCleanupReferencedArchive(t *testing.T) {
	l, o := exportTestSetup(t)
	name := "gone-1-archive-" + strings.Repeat("a", 32) + ".hel.zip"
	archive := filepath.Join(l.SessionsDir(), name)
	exportTestCheck(t, core.AtomicWrite(archive, []byte("checkpoint")))
	intent := filepath.Join(l.Root(), exportCleanupPrefix+"gone.json")
	data, err := json.Marshal(exportCleanup{SessionIDs: []string{"gone"}, ManagedArchives: []string{name}})
	exportTestCheck(t, err)
	exportTestCheck(t, core.AtomicWrite(intent, data))
	exportTestSQL(t, l, `INSERT INTO session_checkpoints VALUES('other',?,lower(hex(zeroblob(32))),'2026-12-28T00:00:00Z',1)`, exportTestBlob(name))
	o.Remove = false
	if _, err = ExportWorkspace(t.Context(), o, &exportTestDaemon{}); err == nil || !strings.Contains(err.Error(), "still referenced") {
		t.Fatalf("expected surviving checkpoint reference, got %v", err)
	}
	for _, path := range []string{intent, archive} {
		_, err = os.Stat(path)
		exportTestCheck(t, err)
	}
	exportTestSQL(t, l, "DELETE FROM session_checkpoints WHERE session_id='other'")
	_, err = ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	exportTestCheck(t, err)
	for _, path := range []string{intent, archive} {
		exportTestCheck(t, exportAbsent(path))
	}
}

func TestExportWorkspaceKeepS3(t *testing.T) {
	src, o := exportTestSetup(t)
	exportTestSQL(t, src, `INSERT INTO session_keep_s3(session_id,bucket,prefix,region,account,manifest_json,updated_at_ms)
 VALUES('a','bucket','prefix','region','account','{}',0),('other','bucket','other','region','account','{}',0)`)
	d := &exportTestDaemon{}
	before, err := core.FileSHA256(src.Database())
	exportTestCheck(t, err)
	for _, remove := range []bool{false, true} {
		o.Remove = remove
		r, e := ExportWorkspace(t.Context(), o, d)
		if r != nil || e == nil || !strings.Contains(e.Error(), "session a still has EC2 keep data") || d.events != "" {
			t.Fatalf("remove=%t: %+v %v %s", remove, r, e, d.events)
		}
		exportTestCheck(t, exportAbsent(*o.DestDataDir))
		markers, e := filepath.Glob(filepath.Join(src.Root(), exportCleanupPrefix+"*.json"))
		exportTestCheck(t, e)
		if len(markers) != 0 {
			t.Fatal(markers)
		}
		after, e := core.FileSHA256(src.Database())
		exportTestCheck(t, e)
		if after != before {
			t.Fatal("source modified by failed preflight")
		}
	}
	exportTestSQL(t, src, "DELETE FROM session_keep_s3 WHERE session_id='a'")
	r, err := ExportWorkspace(t.Context(), o, d)
	exportTestCheck(t, err)
	if !r.RemovedFromSource {
		t.Fatalf("unrelated S3 keep blocked removal: %+v", r)
	}
	if _, err = inspectExport(src, "keep", false); err == nil || !strings.Contains(err.Error(), "session other still has EC2 keep data") {
		t.Fatalf("unrelated S3 keep lost: %v", err)
	}
}

func simulateInterruptedExport(t *testing.T, dst core.DataLayout, state string) (marker, stage string) {
	t.Helper()
	stage = exportStagePrefix + "test"
	marker = filepath.Join(dst.Root(), exportPublishPrefix+"test.json")
	m := exportPublishManifest{StageDir: stage}
	for _, root := range []string{"tool-details", "sessions", "session-mirrors"} {
		rel := filepath.Join(root, "sample")
		m.OwnedPaths = append(m.OwnedPaths, root, rel)
		staged := filepath.Join(dst.Root(), stage, rel)
		exportTestCheck(t, core.AtomicWrite(staged, []byte("sample")))
		exportTestCheck(t, os.Mkdir(filepath.Join(dst.Root(), root), 0700))
		exportTestCheck(t, os.Link(staged, filepath.Join(dst.Root(), rel)))
	}
	switch state {
	case "published":
		exportTestCheck(t, store.InitializeEmptyStoreAt(dst.Database()))
	case "invalid path":
		m.OwnedPaths = append(m.OwnedPaths, "sessions"+string(filepath.Separator)+".."+string(filepath.Separator)+"other")
	}
	data, err := json.Marshal(m)
	exportTestCheck(t, err)
	exportTestCheck(t, core.AtomicWrite(marker, data))
	return marker, stage
}

func TestExportWorkspaceStartupRecovery(t *testing.T) {
	for _, state := range []string{"partial", "published"} {
		t.Run(state, func(t *testing.T) {
			src, o := exportTestSetup(t)
			dst := core.DataLayoutAt(*o.DestDataDir)
			marker, stage := simulateInterruptedExport(t, dst, state)
			t.Setenv("MJ_DATA_DIR", dst.Root())
			err := RecoverDestinationExportOnStartup()
			if state == "partial" {
				if err == nil || !strings.Contains(err.Error(), "rerun the original export command on the source instance") {
					t.Fatalf("expected retry notice: %v", err)
				}
			} else {
				exportTestCheck(t, err)
			}
			exportTestCheck(t, exportAbsent(marker))
			exportTestCheck(t, exportAbsent(filepath.Join(dst.Root(), stage)))
			for _, path := range []string{dst.ToolDetailsDir(), dst.SessionsDir(), dst.SessionMirrorBuildDir("", "")} {
				if state == "partial" {
					exportTestCheck(t, exportAbsent(path))
					continue
				}
				got, e := os.ReadFile(filepath.Join(path, "sample"))
				exportTestCheck(t, e)
				if string(got) != "sample" {
					t.Fatalf("changed published payload in %s", path)
				}
			}
			if state == "published" {
				_, err = store.ReadSchemaStateAt(dst.Database())
				exportTestCheck(t, err)
				return
			}
			exportTestCheck(t, exportAbsent(dst.Database()))
			// A deliberate second launch may now create a new store.
			exportTestCheck(t, RecoverDestinationExportOnStartup())
			t.Setenv("MJ_DATA_DIR", src.Root())
			_, err = ExportWorkspace(t.Context(), o, &exportTestDaemon{})
			exportTestCheck(t, err)
		})
	}
}

func TestExportWorkspaceRecoverPublication(t *testing.T) {
	for _, state := range []string{"partial", "published", "invalid path"} {
		t.Run(state, func(t *testing.T) {
			_, o := exportTestSetup(t)
			dst := core.DataLayoutAt(*o.DestDataDir)
			marker, stage := simulateInterruptedExport(t, dst, state)
			d := &exportTestDaemon{}
			r, err := ExportWorkspace(t.Context(), o, d)
			if state == "partial" {
				exportTestCheck(t, err)
				if r == nil || !r.RemovedFromSource {
					t.Fatalf("missing export result: %+v", r)
				}
			} else if err == nil || d.events != "" {
				t.Fatalf("expected refusal, got %v %s", err, d.events)
			}
			for _, root := range []string{"tool-details", "sessions", "session-mirrors"} {
				path := filepath.Join(dst.Root(), root, "sample")
				if state == "partial" {
					exportTestCheck(t, exportAbsent(path))
				} else {
					_, e := os.Stat(path)
					exportTestCheck(t, e)
				}
			}
			if state == "invalid path" {
				_, e := os.Stat(marker)
				exportTestCheck(t, e)
				return
			}
			exportTestCheck(t, exportAbsent(marker))
			exportTestCheck(t, exportAbsent(filepath.Join(dst.Root(), stage)))
			plan, e := inspectExport(dst, "default", false)
			exportTestCheck(t, e)
			if (len(plan.SessionIDs) == 0) != (state == "published") {
				t.Fatalf("unexpected destination sessions %v", plan.SessionIDs)
			}
		})
	}
}

func TestExportWorkspaceRelativeCheckpointPaths(t *testing.T) {
	src, o := exportTestSetup(t)
	t.Chdir(filepath.Dir(src.Root()))
	t.Setenv("MJ_DATA_DIR", filepath.Base(src.Root()))
	dest := filepath.Join("nested", "a", "b", "dst") + string(filepath.Separator)
	o.DestDataDir = &dest
	resolvedDest, err := core.ResolveStoreRoot(dest)
	exportTestCheck(t, err)
	dst := core.DataLayoutAt(resolvedDest)
	bare := "a-1-archive-" + strings.Repeat("a", 32) + ".hel.zip"
	legacy := "b-2-archive-" + strings.Repeat("b", 32) + ".hel.zip"
	loose := "b-3-archive-" + strings.Repeat("c", 32) + ".hel.zip"
	for _, name := range []string{bare, legacy, loose} {
		path := filepath.Join(src.SessionsDir(), name)
		exportTestCheck(t, core.AtomicWrite(path, []byte(name)))
	}
	exportTestSQL(t, src, `INSERT INTO session_checkpoints VALUES('a',?,?,'2026-12-28T00:00:00Z',1),('b',?,?,'2026-12-28T00:00:00Z',2)`,
		exportTestBlob(bare), store.MirrorManifestSHA256([]byte(bare)), exportTestBlob(filepath.Join(src.SessionsDir(), legacy)), store.MirrorManifestSHA256([]byte(legacy)))
	r, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	exportTestCheck(t, err)
	if !r.RemovedFromSource || r.CheckpointArchives != 3 || len(r.CleanupWarnings) > 0 || r.DestDataDir != dst.Root() {
		t.Fatalf("%+v", r)
	}
	p, err := inspectExport(dst, "default", false)
	exportTestCheck(t, err)
	if len(p.Checkpoints) != 3 {
		t.Fatal(p.Checkpoints)
	}
	for _, cp := range p.Checkpoints {
		name := map[string]string{"a": bare, "b": legacy}[cp.SessionID]
		if cp.SHA256 == "" {
			name = loose
		}
		expected, e := filepath.Abs(filepath.Join(dst.SessionsDir(), name))
		exportTestCheck(t, e)
		if !cp.Managed || cp.Path != expected {
			t.Fatalf("want %s, got %+v", expected, cp)
		}
		digest, e := core.FileSHA256(expected)
		exportTestCheck(t, e)
		if digest != store.MirrorManifestSHA256([]byte(name)) || cp.SHA256 != "" && cp.SHA256 != digest {
			t.Fatalf("bad hash for %s", name)
		}
		exportTestCheck(t, exportAbsent(filepath.Join(src.SessionsDir(), name)))
	}
}

func TestExportWorkspaceCleanupSyncReplay(t *testing.T) {
	src, o := exportTestSetup(t)
	detail := filepath.Join(src.ToolDetailsDir(), "a.mjtd")
	exportTestCheck(t, core.AtomicWrite(detail, []byte("sample")))
	syncDir := exportSyncDir
	t.Cleanup(func() { exportSyncDir = syncDir })
	attempts := 0
	exportSyncDir = func(path string) error {
		if path == src.ToolDetailsDir() {
			exportTestCheck(t, exportAbsent(detail))
			attempts++
			if attempts == 1 {
				return errors.New("injected detail sync failure")
			}
		}
		return syncDir(path)
	}
	r, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	exportTestCheck(t, err)
	if !r.RemovedFromSource || len(r.CleanupWarnings) != 1 || !strings.Contains(r.CleanupWarnings[0], "injected detail sync failure") {
		t.Fatalf("%+v", r)
	}
	markers, err := filepath.Glob(filepath.Join(src.Root(), exportCleanupPrefix+"*.json"))
	exportTestCheck(t, err)
	if len(markers) != 1 {
		t.Fatal(markers)
	}
	exportTestCheck(t, ReconcileExportCleanup())
	if attempts != 2 {
		t.Fatalf("sync attempts: %d", attempts)
	}
	exportTestCheck(t, exportAbsent(markers[0]))
}

func TestExportWorkspaceAncestorSyncFailure(t *testing.T) {
	src, o := exportTestSetup(t)
	// The export syncs the resolved path, which a short 8.3 name is not.
	root, err := core.Canonicalize(t.TempDir())
	exportTestCheck(t, err)
	parent := filepath.Join(root, "new")
	dest := filepath.Join(parent, "also-new", "dst") + string(filepath.Separator)
	dst := core.DataLayoutAt(filepath.Clean(dest))
	o.DestDataDir = &dest
	syncDir := exportSyncDir
	t.Cleanup(func() { exportSyncDir = syncDir })
	fail := errors.New("injected ancestor sync failure")
	exportSyncDir = func(path string) error {
		if path == parent {
			return fail
		}
		return syncDir(path)
	}
	r, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	if !errors.Is(err, fail) || r == nil || r.RemovedFromSource {
		t.Fatalf("result %+v, error %v", r, err)
	}
	p, err := inspectExport(src, "default", true)
	exportTestCheck(t, err)
	if len(p.SessionIDs) != 2 {
		t.Fatal(p.SessionIDs)
	}
	markers, err := exportPublishMarkers(dst)
	exportTestCheck(t, err)
	if len(markers) != 1 {
		t.Fatal(markers)
	}
	// Recovery must retain its record until stage removal is durable.
	exportSyncDir = func(path string) error {
		if path == dst.Root() {
			return fail
		}
		return syncDir(path)
	}
	if _, err = ExportWorkspace(t.Context(), o, &exportTestDaemon{}); !errors.Is(err, fail) {
		t.Fatalf("recovery: %v", err)
	}
	_, err = os.Stat(markers[0])
	exportTestCheck(t, err)
	exportSyncDir = syncDir
	if _, err = ExportWorkspace(t.Context(), o, &exportTestDaemon{}); err == nil {
		t.Fatal("overwrote published database")
	}
	exportTestCheck(t, exportAbsent(markers[0]))
}

func TestExportWorkspaceSweepsAbandonedStageDir(t *testing.T) {
	t.Run("export retry sweeps pre-manifest stage", func(t *testing.T) {
		_, o := exportTestSetup(t)
		dst := core.DataLayoutAt(*o.DestDataDir)
		abandoned := filepath.Join(dst.Root(), exportStagePrefix+"crashed")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(abandoned))
		exportTestCheck(t, writeExportStageOwner(dst, abandoned))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(abandoned, "mj.sqlite3"), []byte("staged-db")))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(abandoned, "sessions", "archive.hel.zip"), []byte("archive")))

		r, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
		exportTestCheck(t, err)
		if !r.RemovedFromSource {
			t.Fatalf("%+v", r)
		}
		exportTestCheck(t, exportAbsent(abandoned))
	})

	t.Run("daemon startup sweeps pre-manifest stage without creating DB", func(t *testing.T) {
		src, o := exportTestSetup(t)
		dst := core.DataLayoutAt(*o.DestDataDir)
		abandoned := filepath.Join(dst.Root(), exportStagePrefix+"crashed-startup")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(abandoned))
		exportTestCheck(t, writeExportStageOwner(dst, abandoned))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(abandoned, "mj.sqlite3"), []byte("staged-db")))

		t.Setenv("MJ_DATA_DIR", dst.Root())
		err := RecoverDestinationExportOnStartup()
		if err == nil || !strings.Contains(err.Error(), "interrupted workspace export") {
			t.Fatalf("got %v, want interrupted export notice", err)
		}
		exportTestCheck(t, exportAbsent(abandoned))
		exportTestCheck(t, exportAbsent(dst.Database()))

		// Retrying export from the source now succeeds cleanly.
		t.Setenv("MJ_DATA_DIR", src.Root())
		r, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
		exportTestCheck(t, err)
		if !r.RemovedFromSource {
			t.Fatalf("%+v", r)
		}

		// A stray exporter-owned stage dir beside a completed DB is swept without failing startup.
		stray := filepath.Join(dst.Root(), exportStagePrefix+"post-publish")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(stray))
		exportTestCheck(t, writeExportStageOwner(dst, stray))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(stray, "leftover"), []byte("x")))
		t.Setenv("MJ_DATA_DIR", dst.Root())
		exportTestCheck(t, RecoverDestinationExportOnStartup())
		exportTestCheck(t, exportAbsent(stray))
		if _, err := os.Stat(dst.Database()); err != nil {
			t.Fatalf("published DB missing: %v", err)
		}
	})

	t.Run("unowned stage-prefixed directories are never deleted", func(t *testing.T) {
		_, o := exportTestSetup(t)
		dst := core.DataLayoutAt(*o.DestDataDir)
		unmarked := filepath.Join(dst.Root(), exportStagePrefix+"user-backup")
		exportTestCheck(t, core.AtomicWrite(filepath.Join(unmarked, "mj.sqlite3"), []byte("keep-me")))
		wrongOwner := filepath.Join(dst.Root(), exportStagePrefix+"other-dest")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(wrongOwner))
		exportTestCheck(t, writeExportStageOwner(core.DataLayoutAt(t.TempDir()), wrongOwner))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(wrongOwner, "mj.sqlite3"), []byte("keep-me-too")))
		locked := filepath.Join(dst.Root(), exportStagePrefix+"live-store")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(locked))
		exportTestCheck(t, writeExportStageOwner(dst, locked))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(locked, "controller.lock"), nil))
		exportTestCheck(t, core.AtomicWrite(filepath.Join(locked, "mj.sqlite3"), []byte("live-db")))

		t.Setenv("MJ_DATA_DIR", dst.Root())
		exportTestCheck(t, RecoverDestinationExportOnStartup())
		for _, dir := range []string{unmarked, wrongOwner, locked} {
			if _, err := os.Stat(filepath.Join(dir, "mj.sqlite3")); err != nil {
				t.Fatalf("unowned directory %s was removed: %v", dir, err)
			}
		}
	})

	t.Run("same-directory alias owner matches via file identity", func(t *testing.T) {
		dstDir := filepath.Join(t.TempDir(), "ExportStore")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(dstDir))
		alias := filepath.Join(t.TempDir(), "exportstore")
		if err := os.Symlink(dstDir, alias); err != nil {
			t.Skip(err)
		}
		stage := filepath.Join(dstDir, exportStagePrefix+"aliased")
		exportTestCheck(t, core.CreateOwnerOnlyDirectory(stage))
		data, err := json.Marshal(exportStageOwner{DestRoot: alias})
		exportTestCheck(t, err)
		exportTestCheck(t, core.AtomicWrite(filepath.Join(stage, exportStageOwnerFile), data))
		owned, err := isOwnedExportStageDir(core.DataLayoutAt(dstDir), filepath.Base(stage))
		exportTestCheck(t, err)
		if !owned {
			t.Fatal("expected alias pointing to same destination directory to match ownership")
		}
	})
}

func TestExportWorkspaceMigratesLegacyV1Store(t *testing.T) {
	root := t.TempDir()
	src := core.DataLayoutAt(filepath.Join(root, "src"))
	dstDir := filepath.Join(root, "dst")
	dst := core.DataLayoutAt(dstDir)
	exportTestCheck(t, core.CreateOwnerOnlyDirectory(src.Root()))

	legacySQL, err := os.ReadFile(filepath.Join("..", "store", "testdata", "database", "legacy_v1.sql"))
	exportTestCheck(t, err)
	c, err := store.OpenConnection(src.Database())
	exportTestCheck(t, err)
	_, err = c.Exec(string(legacySQL))
	exportTestCheck(t, err)
	_, err = c.Exec(`INSERT INTO session_contexts(session_id, bundle_id, created_at)
		VALUES ('legacy-s1', 'repo', '2026-01-01T00:00:00Z');
		INSERT INTO sessions(
		session_id, title, harness_kind, last_profile, target_template_id, state, updated_at
	) VALUES (
		'legacy-s1', 'Legacy session', 'codex', 'codex', 'local', 'archived', '2026-01-01T00:00:00Z'
	)`)
	exportTestCheck(t, err)
	exportTestCheck(t, c.Close())

	t.Setenv("MJ_DATA_DIR", src.Root())
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "cfg"))
	r, err := ExportWorkspace(t.Context(), WorkspaceExportOptions{DestDataDir: &dstDir, Remove: true}, &exportTestDaemon{})
	exportTestCheck(t, err)
	if r.WorkspaceID != core.DefaultWorkspaceID || r.OperationalSessions != 1 || !r.RemovedFromSource || r.WorkspaceRemoved {
		t.Fatalf("unexpected result: %+v", r)
	}
	loaded, err := store.LoadStateFrom(dst.Database())
	exportTestCheck(t, err)
	if _, ok := loaded.Sessions.Get("legacy-s1"); !ok {
		t.Fatal("legacy session missing from exported destination")
	}
	srcLoaded, err := store.LoadStateFrom(src.Database())
	exportTestCheck(t, err)
	if _, ok := srcLoaded.Sessions.Get("legacy-s1"); ok {
		t.Fatal("legacy session not purged from source")
	}
}

func TestExportWorkspaceDistinctIdentityUnderSameInstanceName(t *testing.T) {
	src, o := exportTestSetup(t)
	t.Setenv("MJ_INSTANCE", "shared")
	srcID, err := core.EnsureInstanceIdentityAt("shared", src.Root())
	exportTestCheck(t, err)
	if srcID != "shared" {
		t.Fatalf("expected source identity 'shared', got %q", srcID)
	}
	o.Remove = false

	// Refuses a pre-existing destination carrying the source's ownership identity.
	colliding := filepath.Join(t.TempDir(), "colliding")
	exportTestCheck(t, core.AtomicWrite(core.DataLayoutAt(colliding).InstanceIdentity(), []byte("shared")))
	collideOpts := o
	collideOpts.DestDataDir = &colliding
	if _, err := ExportWorkspace(t.Context(), collideOpts, &exportTestDaemon{}); err == nil || !strings.Contains(err.Error(), "ownership identity") {
		t.Fatalf("expected colliding identity error, got %v", err)
	}

	// Preserves a valid distinct pre-existing destination identity.
	preset := filepath.Join(t.TempDir(), "preset")
	exportTestCheck(t, core.AtomicWrite(core.DataLayoutAt(preset).InstanceIdentity(), []byte("other-instance")))
	presetOpts := o
	presetOpts.DestDataDir = &preset
	_, err = ExportWorkspace(t.Context(), presetOpts, &exportTestDaemon{})
	exportTestCheck(t, err)
	presetID, err := core.EnsureInstanceIdentityAt("other-instance", preset)
	exportTestCheck(t, err)
	if presetID != "other-instance" {
		t.Fatalf("expected preset identity to remain 'other-instance', got %q", presetID)
	}

	// Mints a fresh distinct identity when the destination has none.
	_, err = ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	exportTestCheck(t, err)
	dst := core.DataLayoutAt(*o.DestDataDir)
	dstID, err := core.EnsureInstanceIdentityAt("shared", dst.Root())
	exportTestCheck(t, err)
	if dstID == srcID || dstID == "shared" {
		t.Fatalf("destination collided with source identity %q", dstID)
	}
}

func TestExportWorkspaceSymlinkedDestinationRecovery(t *testing.T) {
	src, o := exportTestSetup(t)
	realDest := filepath.Join(t.TempDir(), "real-dest")
	exportTestCheck(t, core.CreateOwnerOnlyDirectory(realDest))
	linkDest := filepath.Join(t.TempDir(), "link-dest")
	if err := os.Symlink(realDest, linkDest); err != nil {
		t.Skip(err)
	}
	o.DestDataDir = &linkDest
	dst := core.DataLayoutAt(realDest)

	// Simulate an interrupted publication reached through the symlinked root.
	stageName := exportStagePrefix + "symlinked"
	stageDir := filepath.Join(realDest, stageName)
	exportTestCheck(t, core.CreateOwnerOnlyDirectory(stageDir))
	exportTestCheck(t, writeExportStageOwner(core.DataLayoutAt(linkDest), stageDir))
	exportTestCheck(t, core.AtomicWrite(filepath.Join(realDest, "sessions", "orphan.hel.zip"), []byte("x")))
	exportTestCheck(t, core.AtomicWrite(dst.InstanceIdentity(), []byte("0123456789abcdef")))
	manifest, err := json.Marshal(exportPublishManifest{
		StageDir:   stageName,
		OwnedPaths: []string{"sessions", filepath.Join("sessions", "orphan.hel.zip"), filepath.Base(dst.InstanceIdentity())},
	})
	exportTestCheck(t, err)
	marker := filepath.Join(realDest, exportPublishPrefix+"symlink.json")
	exportTestCheck(t, core.AtomicWrite(marker, manifest))

	// Daemon startup via the symlinked path recovers cleanly without creating a DB.
	t.Setenv("MJ_DATA_DIR", linkDest)
	err = RecoverDestinationExportOnStartup()
	if err == nil || !strings.Contains(err.Error(), "interrupted workspace export") {
		t.Fatalf("got %v, want interrupted export notice", err)
	}
	exportTestCheck(t, exportAbsent(marker))
	exportTestCheck(t, exportAbsent(stageDir))
	exportTestCheck(t, exportAbsent(filepath.Join(realDest, "sessions")))
	exportTestCheck(t, exportAbsent(dst.InstanceIdentity()))
	exportTestCheck(t, exportAbsent(dst.Database()))

	// Now simulate a pre-manifest stage dir and retry export through the symlinked path.
	stage2 := filepath.Join(realDest, exportStagePrefix+"premanifest")
	exportTestCheck(t, core.CreateOwnerOnlyDirectory(stage2))
	exportTestCheck(t, writeExportStageOwner(core.DataLayoutAt(linkDest), stage2))
	exportTestCheck(t, core.AtomicWrite(filepath.Join(stage2, "mj.sqlite3"), []byte("staged")))
	t.Setenv("MJ_DATA_DIR", src.Root())
	r, err := ExportWorkspace(t.Context(), o, &exportTestDaemon{})
	exportTestCheck(t, err)
	if !r.RemovedFromSource {
		t.Fatalf("%+v", r)
	}
	exportTestCheck(t, exportAbsent(stage2))
	if _, err := os.Stat(dst.Database()); err != nil {
		t.Fatalf("published DB missing: %v", err)
	}
}
