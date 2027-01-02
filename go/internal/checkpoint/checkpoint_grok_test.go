package checkpoint

import (
	"bytes"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGrokConversationFiles(t *testing.T) {
	const root = "agent-host/sessions/id/"
	const legacy = "sessions/cwd/id/"
	for _, paths := range [][]string{
		{root + "meta.json"},
		{root + "session.sqlite"},
		{root + "usage.json"},
		{root + "meta.json", "agent-host/sessions/other/session.sqlite"},
		{root + "meta.json", legacy + "chat_history.jsonl"},
		{root + "session.sqlite", legacy + "chat_history.jsonl"},
		{legacy + "summary.json"},
	} {
		if NativeArtifactsHoldConversation(core.HarnessKindGrok, paths) {
			t.Fatalf("accepted incomplete %v", paths)
		}
	}
	for _, name := range []string{"chat_history.jsonl", "updates.jsonl", "history.jsonl"} {
		if !NativeArtifactsHoldConversation(core.HarnessKindGrok, []string{legacy + name}) {
			t.Fatalf("missing legacy %s", name)
		}
	}
	// Relative socket names fit even when the system temp path is long.
	home := t.TempDir()
	t.Chdir(home)
	for _, dir := range []string{"agent-host/sessions/other", root + "sockets", "sessions/key/other", legacy + "nested"} {
		checkpointMkdirAll(t, dir)
		if runtime.GOOS != "windows" {
			socket := checkpointMust(net.Listen("unix", filepath.Join(dir, "sock")))(t)
			t.Cleanup(func() { checkpointNoError(t, socket.Close()) })
		}
	}
	checkpointWriteFile(t, legacy+"updates.jsonl", []byte("{}"))
	paths := nativeArtifactPaths(checkpointMust(CollectNativeArtifacts(core.HarnessKindGrok, home, "id", false))(t))
	if !checkpointSamePaths(paths, []string{legacy + "updates.jsonl"}) {
		t.Fatalf("collected %v", paths)
	}
	// A partial 2.0 store beside a legacy shadow must fail capture rather than
	// falling back to stale legacy history or shipping an unresumable partial dir.
	for _, partial := range []string{"meta.json", "session.sqlite"} {
		partialHome := t.TempDir()
		checkpointMkdirAll(t, filepath.Join(partialHome, legacy))
		checkpointWriteFile(t, filepath.Join(partialHome, legacy, "chat_history.jsonl"), []byte("{}"))
		checkpointMkdirAll(t, filepath.Join(partialHome, root))
		partialPath := filepath.Join(partialHome, root, partial)
		if partial == "session.sqlite" {
			db := openTestDatabase(t, partialPath)
			checkpointNoError(t, db.Close())
		} else {
			checkpointWriteFile(t, partialPath, []byte("{}"))
		}
		if _, err := CollectNativeArtifacts(core.HarnessKindGrok, partialHome, "id", false); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("partial %s beside legacy: %v", partial, err)
		}
		if _, err := CollectNativeArtifacts(core.HarnessKindGrok, partialHome, "id", true); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("partial %s beside legacy (allowEmpty): %v", partial, err)
		}
	}
}

func TestGrokMigrationAndWALRestore(t *testing.T) {
	t.Parallel()
	const grok = core.HarnessKindGrok
	archive := input()
	archive.Session.HarnessKind = grok
	archive.Repositories = nil
	id := archive.Session.NativeSessionID
	home := t.TempDir()
	legacy := filepath.Join(home, "sessions", "old", id)
	checkpointMkdirAll(t, legacy)
	checkpointWriteFile(t, filepath.Join(legacy, "chat_history.jsonl"), []byte("{}"))
	checkpointWriteFile(t, filepath.Join(legacy, "summary.json"), []byte(`{"info":{"cwd":"old"}}`))
	cwd := t.TempDir()
	capture := func() CheckpointRestoreSpec {
		t.Helper()
		archive.NativeArtifacts = checkpointMust(CollectNativeArtifacts(grok, home, id, false))(t)
		spec := CheckpointRestoreSpec{
			ArchivePath:           filepath.Join(t.TempDir(), "archive.zip"),
			WorkspaceRoot:         t.TempDir(),
			RelayRoot:             filepath.Join(t.TempDir(), "relay"),
			HarnessHome:           t.TempDir(),
			RestoreNative:         true,
			QueuePolicy:           QueueRestorePolicyDiscard,
			PrimaryRepositoryRoot: &cwd,
		}
		checkpointMust(WriteArchiveHashed(spec.ArchivePath, &archive))(t)
		return spec
	}
	old := capture()
	checkpointNoError(t, RestoreCheckpoint(&old, SystemGit{}))
	relocated := filepath.Join(old.HarnessHome, "sessions", grokCwdKey(cwd), id)
	summary := checkpointReadFile(t, filepath.Join(relocated, "summary.json"))
	if !checkpointExists(filepath.Join(relocated, "chat_history.jsonl")) || checkpointJSONString(t, summary, "info", "cwd") != cwd {
		t.Fatalf("legacy restore: %s", summary)
	}

	root := filepath.Join("agent-host", "sessions", id)
	dir := filepath.Join(home, root)
	checkpointMkdirAll(t, dir)
	meta := []byte(" { \"workspacePaths\" : [\"/old\"], \"unknown\": 1 }\n")
	checkpointWriteFile(t, filepath.Join(dir, "meta.json"), meta)
	for _, path := range []string{"agent-host/data.sqlite", "agent-host/sessions/other/session.sqlite", filepath.Join(root, "session.lock"), filepath.Join(root, ".meta.json.42.tmp"), filepath.Join(root, "other-journal")} {
		path = filepath.Join(home, path)
		checkpointMkdirAll(t, filepath.Dir(path))
		checkpointWriteFile(t, path, nil)
	}
	dbPath := filepath.Join(root, "session.sqlite")
	source := filepath.Join(home, dbPath)
	live := openTestDatabase(t, source)
	defer live.Close()
	execTestDatabase(t, live, "PRAGMA journal_mode=WAL")
	execTestDatabase(t, live, "PRAGMA wal_autocheckpoint=0")
	execTestDatabase(t, live, "CREATE TABLE turns (body TEXT)")
	before := checkpointReadFile(t, source)
	execTestDatabase(t, live, "INSERT INTO turns VALUES ('wal-only')")
	if !bytes.Equal(before, checkpointReadFile(t, source)) {
		t.Fatal("insert reached main file")
	}
	spec := capture()
	want := []string{filepath.Join(root, "meta.json"), dbPath}
	if paths := nativeArtifactPaths(archive.NativeArtifacts); !checkpointSamePaths(paths, want) {
		t.Fatalf("captured %v", paths)
	}
	checkTurn := func(path, want string) {
		t.Helper()
		db := openTestDatabase(t, path)
		defer db.Close()
		var body string
		checkpointNoError(t, db.QueryRow("SELECT body FROM turns").Scan(&body))
		if body != want {
			t.Fatalf("turn = %q, want %q", body, want)
		}
	}
	staging := t.TempDir()
	syncFiles := checkpointMust(CollectNativeSyncArtifacts(t.Context(), grok, home, id, false, staging))(t)
	if len(syncFiles) != 2 || syncFiles[1].SyncType != core.SyncTypeSqlitePages || syncFiles[1].Derived {
		t.Fatalf("unexpected sync files: %v", syncFiles)
	}
	snapshot := filepath.Join(staging, "snapshot")
	checkpointMust(PrepareSqliteDirect(t.Context(), dbPath, string(syncFiles[1].Artifact.Data.(core.NativeArtifactDataFile)), snapshot, nil))(t)
	checkTurn(snapshot, "wal-only")

	restored := filepath.Join(spec.HarnessHome, dbPath)
	checkpointMkdirAll(t, filepath.Dir(restored))
	for _, suffix := range []string{"-wal", "-shm"} {
		checkpointWriteFile(t, restored+suffix, []byte("stale"))
	}
	repair := spec
	repair.RelayRoot = filepath.Join(t.TempDir(), "relay")
	if _, err := RestoreMissingParentCheckpoint(&repair, noNativeCheckpointState{}, nil); err == nil || !strings.Contains(err.Error(), "sidecar remains") || checkpointExists(restored) {
		t.Fatalf("orphan sidecars: %v", err)
	}
	checkpointNoError(t, RestoreCheckpoint(&spec, SystemGit{}))
	if checkpointExists(restored+"-wal") || checkpointExists(restored+"-shm") {
		t.Fatal("stale sidecars survived restore")
	}
	if got := checkpointReadFile(t, filepath.Join(spec.HarnessHome, root, "meta.json")); !bytes.Equal(got, meta) {
		t.Fatalf("metadata changed: %s", got)
	}
	checkTurn(restored, "wal-only")
	db := openTestDatabase(t, restored)
	execTestDatabase(t, db, "UPDATE turns SET body='newer'")
	checkpointNoError(t, db.Close())
	checkpointMust(RestoreMissingParentCheckpoint(&repair, noNativeCheckpointState{}, nil))(t)
	checkTurn(restored, "newer")
}
