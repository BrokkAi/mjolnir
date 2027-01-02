package checkpoint

import (
	"bytes"
	"net"
	"os"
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
	// Keep the unrelated 2.0 socket under another ID so "id" stays a true
	// legacy-only session.
	home := t.TempDir()
	t.Chdir(home)
	for _, dir := range []string{"agent-host/sessions/other/sockets", "sessions/key/other", legacy + "nested"} {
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
	// Any existing 2.0 session directory (empty, excluded files only, or
	// missing one backing file) beside a legacy shadow must fail capture and
	// live sync rather than falling back to stale 1.0 history.
	for _, tc := range []struct {
		name  string
		setup func(dir string)
	}{
		{"empty directory", func(string) {}},
		{"excluded files only", func(dir string) {
			checkpointMkdirAll(t, filepath.Join(dir, "sockets"))
			checkpointWriteFile(t, filepath.Join(dir, "usage.json"), []byte("{}"))
			checkpointWriteFile(t, filepath.Join(dir, ".meta.json.1.tmp"), []byte("{}"))
		}},
		{"only meta.json", func(dir string) {
			checkpointWriteFile(t, filepath.Join(dir, "meta.json"), []byte("{}"))
		}},
		{"only session.sqlite", func(dir string) {
			db := openTestDatabase(t, filepath.Join(dir, "session.sqlite"))
			checkpointNoError(t, db.Close())
		}},
	} {
		partialHome := t.TempDir()
		checkpointMkdirAll(t, filepath.Join(partialHome, legacy))
		checkpointWriteFile(t, filepath.Join(partialHome, legacy, "chat_history.jsonl"), []byte("{}"))
		dir := filepath.Join(partialHome, root)
		checkpointMkdirAll(t, dir)
		tc.setup(dir)
		if _, err := CollectNativeArtifacts(core.HarnessKindGrok, partialHome, "id", false); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("%s beside legacy: %v", tc.name, err)
		}
		if _, err := CollectNativeArtifacts(core.HarnessKindGrok, partialHome, "id", true); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("%s beside legacy (allowEmpty): %v", tc.name, err)
		}
		if _, err := CollectNativeSyncArtifacts(t.Context(), core.HarnessKindGrok, partialHome, "id", true, t.TempDir()); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("%s beside legacy (live sync): %v", tc.name, err)
		}
	}
	// A complete 2.0 store succeeds even when the stale legacy tree is
	// unreadable, and ignores sockets inside its own subdirectories.
	v2Home := t.TempDir()
	v2Dir := filepath.Join(v2Home, root)
	checkpointMkdirAll(t, v2Dir)
	checkpointWriteFile(t, filepath.Join(v2Dir, "meta.json"), []byte("{}"))
	v2DB := openTestDatabase(t, filepath.Join(v2Dir, "session.sqlite"))
	checkpointNoError(t, v2DB.Close())
	checkpointMkdirAll(t, filepath.Join(v2Dir, "sockets"))
	legacyRoot := filepath.Join(v2Home, "sessions")
	checkpointMkdirAll(t, filepath.Join(legacyRoot, "cwd", "id"))
	checkpointWriteFile(t, filepath.Join(legacyRoot, "cwd", "id", "chat_history.jsonl"), []byte("{}"))
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		checkpointNoError(t, os.Chmod(legacyRoot, 0o000))
		t.Cleanup(func() { _ = os.Chmod(legacyRoot, 0o700) })
	}
	v2Paths := nativeArtifactPaths(checkpointMust(CollectNativeArtifacts(core.HarnessKindGrok, v2Home, "id", false))(t))
	if !checkpointSamePaths(v2Paths, []string{root + "meta.json", root + "session.sqlite"}) {
		t.Fatalf("complete 2.0 collected %v", v2Paths)
	}
}

func TestGrokImportCollectsSelectedSourceAndRejectsSupersededLegacy(t *testing.T) {
	t.Parallel()
	const id = "session-import-id"
	home := t.TempDir()
	legacyDir := filepath.Join(home, "sessions", "%2Frepo", id)
	checkpointMkdirAll(t, legacyDir)
	checkpointWriteFile(t, filepath.Join(legacyDir, "chat_history.jsonl"), []byte("{}"))
	checkpointWriteFile(t, filepath.Join(legacyDir, "summary.json"), []byte(`{"info":{"cwd":"/repo"}}`))

	// Legacy-only import collects only the selected legacy directory.
	legacyGot := nativeArtifactPaths(checkpointMust(CollectImportNativeArtifacts(core.HarnessKindGrok, home, id, legacyDir))(t))
	wantLegacy := []string{
		filepath.Join("sessions", "%2Frepo", id, "chat_history.jsonl"),
		filepath.Join("sessions", "%2Frepo", id, "summary.json"),
	}
	if !checkpointSamePaths(legacyGot, wantLegacy) {
		t.Fatalf("legacy import collected %v, want %v", legacyGot, wantLegacy)
	}

	// Once a 2.0 directory exists for the same ID, importing the stale legacy
	// source must be refused rather than silently archiving 2.0 bytes.
	v2Dir := filepath.Join(home, "agent-host", "sessions", id)
	checkpointMkdirAll(t, v2Dir)
	if _, err := CollectImportNativeArtifacts(core.HarnessKindGrok, home, id, legacyDir); err == nil || !strings.Contains(err.Error(), "migrated") {
		t.Fatalf("superseded legacy import: %v", err)
	}
	// Incomplete 2.0 directory fails import.
	checkpointWriteFile(t, filepath.Join(v2Dir, "meta.json"), []byte(`{"workspacePaths":["/repo"]}`))
	if _, err := CollectImportNativeArtifacts(core.HarnessKindGrok, home, id, v2Dir); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("incomplete 2.0 import: %v", err)
	}
	// Complete 2.0 directory captures only meta.json and session.sqlite.
	db := openTestDatabase(t, filepath.Join(v2Dir, "session.sqlite"))
	execTestDatabase(t, db, "CREATE TABLE turns (body TEXT)")
	execTestDatabase(t, db, "INSERT INTO turns VALUES ('v2')")
	checkpointNoError(t, db.Close())
	v2Got := nativeArtifactPaths(checkpointMust(CollectImportNativeArtifacts(core.HarnessKindGrok, home, id, v2Dir))(t))
	wantV2 := []string{
		filepath.Join("agent-host", "sessions", id, "meta.json"),
		filepath.Join("agent-host", "sessions", id, "session.sqlite"),
	}
	if !checkpointSamePaths(v2Got, wantV2) {
		t.Fatalf("2.0 import collected %v, want %v", v2Got, wantV2)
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
