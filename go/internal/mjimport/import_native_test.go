// Port of mj-import/src/import/native_tests.rs.
//
// Every test here reads its fixture's conversation through the SessionWiki
// adapters, so each skips at that read while they are not ported.

package mjimport

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type nativeTestFixture struct {
	kind            core.HarnessKind
	home            string
	sourcePath      string
	nativeSessionID string
	cwd             string
	transcript      ClaudeTranscript
}

func nativeTestConfig() core.Config {
	github := "example/app"
	config := core.DefaultConfig()
	config.Bundles = map[string]core.ProjectBundle{
		"app": {
			PrimaryRepo:  "app",
			Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		},
	}
	config.Targets = map[string]core.TargetTemplate{
		"localhost": core.TargetTemplateLocalBare{},
		"podman":    core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "session-base:latest"}},
	}
	return config
}

func nativeTestNewFixture(t *testing.T, root string, kind core.HarnessKind) nativeTestFixture {
	t.Helper()
	cwd := filepath.Join(root, "app")
	importTestInitializeRepository(t, cwd, "app")
	if kind != core.HarnessKindMuse {
		t.Fatalf("unsupported native test harness %s", importHarnessDebug(kind))
	}
	id := MuseID
	sourcePath := filepath.Join(root, "muse", ".data/muse/sessions/2026/09/08", id, "session.jsonl")
	home := filepath.Join(root, "muse")
	importTestMkdir(t, filepath.Dir(sourcePath))
	WriteMuseSession(sourcePath, id, cwd)
	importNeedsSessionwiki(t)
	transcript, err := ReadNativeTranscript(kind, sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	return nativeTestFixture{
		kind:            kind,
		home:            home,
		sourcePath:      sourcePath,
		nativeSessionID: id,
		cwd:             cwd,
		transcript:      transcript,
	}
}

func nativeTestProgressControl(cancelled *atomic.Bool) ImportControl {
	return ImportControl{
		Cancelled:        cancelled,
		Progress:         func(ImportArchiveProgress) {},
		IncludeUntracked: true,
	}
}

func nativeTestImportFixture(t *testing.T, fixture *nativeTestFixture, root string) ImportedClaudeSession {
	t.Helper()
	config := nativeTestConfig()
	state := core.NewStateState()
	archiveDirectory := filepath.Join(root, "archives")
	importTestMkdir(t, archiveDirectory)
	imported, err := ImportNativeSession(&config, &state, NativeImportRequest{
		Harness:          fixture.kind,
		HarnessHome:      fixture.home,
		NativeSessionID:  fixture.nativeSessionID,
		SourcePath:       fixture.sourcePath,
		Transcript:       &fixture.transcript,
		BundleID:         "app",
		ArchiveDirectory: archiveDirectory,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return imported
}

func TestNativeDispatchAndImportPreserveIdentityAndSourceForMuse(t *testing.T) {
	kind := core.HarnessKindMuse
	directory := t.TempDir()
	fixture := nativeTestNewFixture(t, directory, kind)
	original, err := os.ReadFile(fixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	located, err := LocateNativeSession(kind, fixture.home, ClaudeSessionSelectionNativeSessionID(fixture.nativeSessionID))
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, located.NativeSessionID, fixture.nativeSessionID)
	importTestEqual(t, located.SourcePath, fixture.sourcePath)
	transcript, err := ReadNativeTranscript(kind, located.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, transcript.Cwd, fixture.cwd)
	importTestEqual(t, transcript.EditedPaths, []string{"native-marker.txt"})

	listings := []NativeSessionListing{}
	if err := ScanNativeSessions(kind, fixture.home, NewNativeScanCache(), func(progress SessionScanProgress[NativeSessionListing]) {
		if progress.Session != nil {
			listings = append(listings, *progress.Session)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(listings) != 1 {
		t.Fatal(len(listings))
	}
	importTestEqual(t, listings[0].NativeSessionID, fixture.nativeSessionID)
	if listings[0].UnavailableReason != nil {
		t.Fatal(*listings[0].UnavailableReason)
	}

	config := nativeTestConfig()
	state := core.NewStateState()
	archiveDirectory := filepath.Join(directory, "archives")
	importTestMkdir(t, archiveDirectory)
	imported, err := ImportNativeSession(&config, &state, NativeImportRequest{
		Harness:          kind,
		HarnessHome:      fixture.home,
		NativeSessionID:  fixture.nativeSessionID,
		SourcePath:       fixture.sourcePath,
		Transcript:       &transcript,
		BundleID:         "app",
		ArchiveDirectory: archiveDirectory,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, _ := state.Sessions.Get(imported.SessionID)
	importTestEqual(t, record.State, core.SessionStateStopped)
	if record.NativeSessionID == nil || *record.NativeSessionID != fixture.nativeSessionID {
		t.Fatalf("%v", record.NativeSessionID)
	}
	verified, err := checkpoint.VerifyArchiveStreaming(imported.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, verified.Manifest.Session.NativeSessionID, fixture.nativeSessionID)
	importTestNativePayload(t, &verified.Manifest, func(*core.PayloadDescriptor) bool { return true })
	after, err := os.ReadFile(fixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatal("the native source changed")
	}
}

func TestNativeCheckpointRestoreRelocatesMuseWithoutChangingIdentity(t *testing.T) {
	kind := core.HarnessKindMuse
	directory := t.TempDir()
	fixture := nativeTestNewFixture(t, directory, kind)
	imported := nativeTestImportFixture(t, &fixture, directory)
	restoredWorkspace := filepath.Join(directory, "restored-workspace")
	targetCwd := filepath.Join(restoredWorkspace, "app")
	importTestMkdir(t, targetCwd)
	restoredHome := filepath.Join(directory, "restored-home")
	if err := checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
		ReportRoot:            nil,
		ArchivePath:           imported.ArchivePath,
		WorkspaceRoot:         restoredWorkspace,
		RelayRoot:             filepath.Join(directory, "restored-relay"),
		HarnessHome:           restoredHome,
		RestoreRepositories:   false,
		RestoreNative:         true,
		QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: nil,
	}, checkpoint.SystemGit{}); err != nil {
		t.Fatal(err)
	}
	located, err := LocateNativeSession(kind, restoredHome, ClaudeSessionSelectionNativeSessionID(fixture.nativeSessionID))
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, located.NativeSessionID, fixture.nativeSessionID)
	transcript, err := ReadNativeTranscript(kind, located.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, transcript.Cwd, targetCwd)
	importTestEqual(t, transcript.EditedPaths, []string{"native-marker.txt"})
	found := false
	for _, item := range transcript.items {
		user, ok := item.Body.(core.TranscriptBodyUser)
		if !ok {
			continue
		}
		value, err := jsonvalue.Parse(user.Content[0])
		if err != nil {
			t.Fatal(err)
		}
		if text, ok := importJSONStr(importJSONGet(value, "text")); ok && strings.Contains(text, "import") {
			found = true
		}
	}
	if !found {
		t.Fatal("the imported prompt is missing")
	}
}

// Hard-won: 70c1a004a: file-backed Muse artifacts lost their captured content identity.
func TestNativeImportRejectsChangedPreviewAndCancellationWithoutPublishing(t *testing.T) {
	kind := core.HarnessKindMuse
	directory := t.TempDir()
	sourceFixture := nativeTestNewFixture(t, directory, kind)
	originalBytes, err := os.ReadFile(sourceFixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	original := string(originalBytes)
	changed := strings.ReplaceAll(original, "hello back", "changed native reply")
	if changed == original {
		t.Fatal("the fixture did not change")
	}
	importTestWrite(t, sourceFixture.sourcePath, changed)
	config := nativeTestConfig()
	archiveDirectory := filepath.Join(directory, "stale-archives")
	state := core.NewStateState()
	var cancelled atomic.Bool
	control := nativeTestProgressControl(&cancelled)
	_, err = ImportNativeSession(&config, &state, NativeImportRequest{
		Harness:          kind,
		HarnessHome:      sourceFixture.home,
		NativeSessionID:  sourceFixture.nativeSessionID,
		SourcePath:       sourceFixture.sourcePath,
		Transcript:       &sourceFixture.transcript,
		BundleID:         "app",
		ArchiveDirectory: archiveDirectory,
	}, &control)
	importTestErrorContains(t, err, "native session changed", "")
	if state.Sessions.Len() != 0 {
		t.Fatal("a session was recorded")
	}
	nativeTestNothingPublished(t, archiveDirectory)

	directory = t.TempDir()
	cancelledFixture := nativeTestNewFixture(t, directory, kind)
	config = nativeTestConfig()
	archiveDirectory = filepath.Join(directory, "cancelled-archives")
	state = core.NewStateState()
	var cancelledNow atomic.Bool
	cancelledNow.Store(true)
	control = nativeTestProgressControl(&cancelledNow)
	_, err = ImportNativeSession(&config, &state, NativeImportRequest{
		Harness:          kind,
		HarnessHome:      cancelledFixture.home,
		NativeSessionID:  cancelledFixture.nativeSessionID,
		SourcePath:       cancelledFixture.sourcePath,
		Transcript:       &cancelledFixture.transcript,
		BundleID:         "app",
		ArchiveDirectory: archiveDirectory,
	}, &control)
	importTestErrorContains(t, err, "import cancelled", "")
	if state.Sessions.Len() != 0 {
		t.Fatal("a session was recorded")
	}
	nativeTestNothingPublished(t, archiveDirectory)

	// A write after validation must not replace the captured native bytes
	// that were paired with the preview transcript.
	directory = t.TempDir()
	sourceFixture = nativeTestNewFixture(t, directory, kind)
	reply := strings.Repeat("h", 128*1024)
	largeBytes, err := os.ReadFile(sourceFixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestWrite(t, sourceFixture.sourcePath, strings.ReplaceAll(string(largeBytes), "hello back", reply))
	sourceFixture.transcript, err = ReadNativeTranscript(kind, sourceFixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	originalBytes, err = os.ReadFile(sourceFixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(originalBytes) <= 64*1024 {
		t.Fatal(len(originalBytes))
	}
	changed = strings.ReplaceAll(string(originalBytes), reply, "later native reply")
	config = nativeTestConfig()
	archiveDirectory = filepath.Join(directory, "snapshot-archives")
	state = core.NewStateState()
	var notCancelled atomic.Bool
	control = ImportControl{
		Cancelled: &notCancelled,
		Progress: func(progress ImportArchiveProgress) {
			if _, writing := progress.(ImportArchiveProgressWritingArchive); writing {
				if err := os.WriteFile(sourceFixture.sourcePath, []byte(changed), 0o666); err != nil {
					panic(err)
				}
			}
		},
		IncludeUntracked: true,
	}
	imported, err := ImportNativeSession(&config, &state, NativeImportRequest{
		Harness:          kind,
		HarnessHome:      sourceFixture.home,
		NativeSessionID:  sourceFixture.nativeSessionID,
		SourcePath:       sourceFixture.sourcePath,
		Transcript:       &sourceFixture.transcript,
		BundleID:         "app",
		ArchiveDirectory: archiveDirectory,
	}, &control)
	if err != nil {
		t.Fatal(err)
	}
	record, _ := state.Sessions.Get(imported.SessionID)
	checkpointMetadata := record.Checkpoint
	verified, err := checkpoint.VerifyArchiveStreaming(checkpointMetadata.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	native := importTestNativePayload(t, &verified.Manifest, func(payload *core.PayloadDescriptor) bool {
		name, ok := importPathFileName(payload.Role.RelativePath)
		return ok && name == "session.jsonl"
	})
	payload, err := checkpoint.ReadVerifiedCheckpointPayload(checkpointMetadata.ArchivePath, native, native.Size)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, originalBytes) {
		t.Fatal("the archive holds bytes written after capture")
	}
	current, err := os.ReadFile(sourceFixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, string(current), changed)
}

// nativeTestNothingPublished checks that an archive directory is missing or
// empty.
func nativeTestNothingPublished(t *testing.T, archiveDirectory string) {
	t.Helper()
	entries, err := os.ReadDir(archiveDirectory)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("published %v", entries)
	}
}

// nativeTestJSON is value as serde_json's `json!(...).to_string()` writes
// it: compact, with object keys sorted.
func nativeTestJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// nativeTestOpenSQLite opens one connection to the SQLite database at path,
// creating it, as rusqlite's Connection::open does.
func nativeTestOpenSQLite(t *testing.T, path string) *sql.Conn {
	t.Helper()
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func nativeTestExec(t *testing.T, conn *sql.Conn, query string, arguments ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), query, arguments...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func nativeTestCount(t *testing.T, conn *sql.Conn, query string, arguments ...any) int64 {
	t.Helper()
	var count int64
	if err := conn.QueryRowContext(context.Background(), query, arguments...).Scan(&count); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return count
}

// nativeTestTranscriptsEqual is ClaudeTranscript's derived equality.
func nativeTestTranscriptsEqual(left, right *ClaudeTranscript) bool {
	return left.Cwd == right.Cwd && slices.Equal(left.EditedPaths, right.EditedPaths) &&
		transcriptItemsEqual(left.items, right.items) && optionalInt64Equal(left.lastActivityAtMs, right.lastActivityAtMs)
}

func TestOpencodeImportValidatesCapturedSnapshotAgainstPreview(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "app")
	importTestInitializeRepository(t, cwd, "app")
	home := filepath.Join(root, "opencode")
	database := filepath.Join(home, checkpoint.OpencodeDatabase)
	importTestMkdir(t, filepath.Dir(database))
	conn := nativeTestOpenSQLite(t, database)
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=OFF",
		`CREATE TABLE session_v2 (
             id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER,
             time_updated INTEGER, parent_id TEXT
         )`,
		`CREATE TABLE session_message (
             id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER,
             seq INTEGER, data TEXT
         )`,
	} {
		nativeTestExec(t, conn, statement)
	}
	id := "selected"
	other := "unrelated"
	for _, sid := range []string{id, other} {
		nativeTestExec(t, conn, "INSERT INTO session_v2 VALUES (?1, ?2, 'OpenCode', 1794272400000, 1794272400000, NULL)", sid, cwd)
	}
	addMessage := func(conn *sql.Conn, sid, message string, seq int64) {
		t.Helper()
		nativeTestExec(t, conn, "INSERT INTO session_message VALUES (?1, ?2, 'user', 1794272400000 + ?3, ?3, ?4)",
			message, sid, seq, nativeTestJSON(t, map[string]any{"text": message}))
	}
	addMessage(conn, id, "preview", 1)

	harness := core.HarnessKindOpenCode
	located, err := LocateNativeSession(harness, home, ClaudeSessionSelectionNativeSessionID(id))
	if err != nil {
		t.Fatal(err)
	}
	sourcePath := located.SourcePath
	config := nativeTestConfig()
	archiveDirectory := filepath.Join(root, "archives")
	request := func(transcript *ClaudeTranscript) NativeImportRequest {
		return NativeImportRequest{
			Harness:          harness,
			HarnessHome:      home,
			NativeSessionID:  id,
			SourcePath:       sourcePath,
			Transcript:       transcript,
			BundleID:         "app",
			ArchiveDirectory: archiveDirectory,
		}
	}
	state := core.NewStateState()
	importNeedsSessionwiki(t)
	preview, err := ReadNativeTranscript(harness, sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	addMessage(conn, id, "before capture", 2)
	_, err = ImportNativeSession(&config, &state, request(&preview), nil)
	if err == nil || !strings.Contains(err.Error(), "native session changed") {
		t.Fatalf("import of a session changed since its preview: %v", err)
	}
	if state.Sessions.Len() != 0 {
		t.Fatal("the refused import registered a session")
	}
	if entries, err := os.ReadDir(archiveDirectory); err != nil || len(entries) != 0 {
		t.Fatalf("the refused import left %d entries (%v)", len(entries), err)
	}

	preview, err = ReadNativeTranscript(harness, sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	addMessage(conn, other, "unrelated write", 1)
	var cancelled atomic.Bool
	control := ImportControl{
		Cancelled: &cancelled,
		Progress: func(progress ImportArchiveProgress) {
			if _, writing := progress.(ImportArchiveProgressWritingArchive); writing {
				live := nativeTestOpenSQLite(t, database)
				addMessage(live, id, "after capture", 3)
			}
		},
		IncludeUntracked: true,
	}
	imported, err := ImportNativeSession(&config, &state, request(&preview), &control)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Sessions.Get(imported.SessionID); !ok {
		t.Fatal("the import registered no session")
	}
	current, err := ReadNativeTranscript(harness, sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if nativeTestTranscriptsEqual(&current, &preview) {
		t.Fatal("the write after capture did not reach the live session")
	}
	archive, err := checkpoint.ReadArchiveVerified(imported.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(archive.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleNativeArtifact && importComparePaths(payload.Role.RelativePath, checkpoint.OpencodeDatabase) == 0
	})
	if index < 0 {
		t.Fatal("the archive holds no OpenCode database")
	}
	payload, err := archive.Payload(&archive.Manifest.Payloads[index])
	if err != nil {
		t.Fatal(err)
	}
	archivedDB := filepath.Join(root, "archived.db")
	importTestWrite(t, archivedDB, string(payload))
	archivedKey := archivedDB + "\x1f" + id
	archivedTranscript, err := ReadNativeTranscript(harness, archivedKey)
	if err != nil {
		t.Fatal(err)
	}
	if !nativeTestTranscriptsEqual(&archivedTranscript, &preview) {
		t.Fatal("the archived session differs from the confirmed preview")
	}
	archived := nativeTestOpenSQLite(t, archivedDB)
	rows, err := archived.QueryContext(context.Background(), "SELECT id FROM session_message ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var messageIDs []string
	for rows.Next() {
		var messageID string
		if err := rows.Scan(&messageID); err != nil {
			t.Fatal(err)
		}
		messageIDs = append(messageIDs, messageID)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, messageIDs, []string{"preview", "before capture"})
}

func TestAntigravityImportRecoversWorkspaceFromLogWhenSummaryHasNone(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "agy")
	cwd := filepath.Join(directory, "workspace with spaces")
	// url::Url::from_directory_path(&cwd).to_string()
	workspaceURI := "file://" + (&url.URL{Path: filepath.ToSlash(cwd) + "/"}).EscapedPath()
	root := filepath.Join(home, "antigravity-cli")
	conversation := filepath.Join(root, "brain/session-id")
	importTestMkdir(t, conversation)
	importTestWrite(t, filepath.Join(conversation, "transcript.jsonl"), strings.Join([]string{
		nativeTestJSON(t, map[string]any{"type": "USER_INPUT", "step_index": 1, "content": "Read the workspace"}),
		nativeTestJSON(t, map[string]any{"cwd": "  ", "metadata": map[string]any{"workspaceUri": workspaceURI}}),
		"malformed JSONL row",
		nativeTestJSON(t, map[string]any{"type": "PLANNER_RESPONSE", "step_index": 2, "content": "Found it"}),
	}, "\n"))
	databases := filepath.Join(root, "conversations")
	if err := os.Mkdir(databases, 0o755); err != nil {
		t.Fatal(err)
	}
	nativeTestOpenSQLite(t, filepath.Join(databases, "session-id.db"))
	summaries := nativeTestOpenSQLite(t, filepath.Join(root, "conversation_summaries.db"))
	nativeTestExec(t, summaries, `CREATE TABLE conversation_summaries (
                conversation_id TEXT PRIMARY KEY, title TEXT, workspace_uris TEXT
             )`)
	nativeTestExec(t, summaries, "INSERT INTO conversation_summaries VALUES ('session-id', 'Summary title', NULL)")

	kind := core.HarnessKindAntigravity
	var sessions []NativeSessionListing
	if err := ScanNativeSessions(kind, home, NewNativeScanCache(), func(progress SessionScanProgress[NativeSessionListing]) {
		if progress.Session != nil {
			sessions = append(sessions, *progress.Session)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected one Antigravity session, got %#v", sessions)
	}
	listing := sessions[0]
	importTestEqual(t, listing.Title, "Summary title")
	if importComparePaths(listing.Cwd, cwd) != 0 {
		t.Fatalf("cwd = %s, want %s", listing.Cwd, cwd)
	}
	if listing.UnavailableReason != nil {
		t.Fatalf("unavailable: %s", *listing.UnavailableReason)
	}

	located, err := LocateNativeSession(kind, home, ClaudeSessionSelectionLatest{})
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, located.NativeSessionID, "session-id")
	importNeedsSessionwiki(t)
	transcript, err := ReadNativeTranscript(kind, located.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if importComparePaths(transcript.Cwd, cwd) != 0 {
		t.Fatalf("transcript cwd = %s, want %s", transcript.Cwd, cwd)
	}
}

func TestAntigravityDshAndOpencodeImportVerifiedNativeState(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "app")
	importTestInitializeRepository(t, cwd, "app")
	rawCwd := cwd + string(filepath.Separator) + "."
	id := "Literal-Session_ID"
	edited := "native-marker.txt"

	agy := filepath.Join(root, "agy")
	agyBrain := filepath.Join(agy, "antigravity-cli/brain", id)
	importTestMkdir(t, agyBrain)
	agyLog := filepath.Join(agyBrain, "transcript.jsonl")
	importTestWrite(t, agyLog, strings.Join([]string{
		nativeTestJSON(t, map[string]any{"type": "USER_INPUT", "step_index": 1, "cwd": rawCwd, "content": "import my session"}),
		nativeTestJSON(t, map[string]any{"type": "PLANNER_RESPONSE", "step_index": 2, "content": "I will edit it", "tool_calls": []any{
			map[string]any{"name": "write_file", "args": map[string]any{"path": edited}},
		}}),
		nativeTestJSON(t, map[string]any{"type": "GENERIC", "step_index": 3, "status": "DONE"}),
	}, "\n"))
	conversations := filepath.Join(agy, "antigravity-cli/conversations")
	importTestMkdir(t, conversations)
	agyDB := filepath.Join(conversations, id+".db")
	nativeTestExec(t, nativeTestOpenSQLite(t, agyDB), "CREATE TABLE trajectory_metadata_blob(id TEXT PRIMARY KEY, data BLOB)")
	nativeTestOpenSQLite(t, filepath.Join(conversations, "other.db"))

	dsh := filepath.Join(root, "dsh")
	dshRelative := filepath.Join("sessions", id+".json")
	importTestMkdir(t, filepath.Join(dsh, "sessions"))
	importTestWrite(t, filepath.Join(dsh, dshRelative), nativeTestJSON(t, map[string]any{
		"id": id, "cwd": rawCwd, "title": "Imported DSH",
		"created_at": "2026-11-10T00:00:00Z", "updated_at": "2026-11-10T00:01:00Z",
		"config": map[string]any{"model": "deepseek-flash", "mode": "agent", "permission_mode": "ask"},
		"messages": []any{
			map[string]any{"role": "user", "content": "import my session"},
			map[string]any{"role": "assistant", "content": "I will edit it", "tool_calls": []any{
				map[string]any{"id": "edit", "type": "function", "function": map[string]any{
					"name": "write_file", "arguments": nativeTestJSON(t, map[string]any{"path": edited}),
				}},
			}},
		},
	}))
	importTestWrite(t, filepath.Join(dsh, "sessions/child.json"), nativeTestJSON(t, map[string]any{
		"id": "child", "cwd": rawCwd, "parent_session_id": id,
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("delegate", 16_000)}},
	}))

	opencode := filepath.Join(root, "opencode")
	sqliteRelative := ".data/opencode/opencode.db"
	db := filepath.Join(opencode, sqliteRelative)
	importTestMkdir(t, filepath.Dir(db))
	conn := nativeTestOpenSQLite(t, db)
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=OFF",
		"CREATE TABLE session_v2(id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, parent_id TEXT)",
		"CREATE TABLE session_message(id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, seq INTEGER, data TEXT)",
		"CREATE TABLE session_part(message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, data TEXT)",
		"CREATE TABLE migration(id TEXT PRIMARY KEY, time_completed INTEGER)",
		"INSERT INTO migration VALUES ('20261029002625_session_part', 1)",
		"CREATE TABLE credential(id TEXT PRIMARY KEY, value TEXT)",
		"INSERT INTO credential VALUES ('credential', 'unrelated-provider-secret')",
		"CREATE TABLE private_plugin_config(value TEXT)",
		"INSERT INTO private_plugin_config VALUES ('unrelated-plugin-data')",
	} {
		nativeTestExec(t, conn, statement)
	}
	for _, session := range []struct {
		sid    string
		parent any
	}{{id, nil}, {"another", id}} {
		nativeTestExec(t, conn, "INSERT INTO session_v2 VALUES (?1, ?2, 'Imported OpenCode', 1794272400000, 1794272400000, ?3)", session.sid, rawCwd, session.parent)
		nativeTestExec(t, conn, "INSERT INTO session_message VALUES (?1, ?2, 'user', 1794272400000, 1, ?3)",
			session.sid+"-user", session.sid, nativeTestJSON(t, map[string]any{"text": "import my session"}))
		assistant := session.sid + "-assistant"
		nativeTestExec(t, conn, `INSERT INTO session_message VALUES (?1, ?2, 'assistant', 1794272399999, 2, '{"content":[{"type":"text","text":"I will edit it"}]}')`,
			assistant, session.sid)
		nativeTestExec(t, conn, "INSERT INTO session_part VALUES (?1, ?2, 0, 'tool', ?3)", assistant, session.sid,
			nativeTestJSON(t, map[string]any{"name": "write", "state": map[string]any{"status": "completed", "input": map[string]any{"filePath": edited}}}))
	}

	agyLogRelative, _ := importPathStripPrefix(agyLog, agy)
	agyDBRelative, _ := importPathStripPrefix(agyDB, agy)
	for _, harness := range []struct {
		kind      core.HarnessKind
		home      string
		artifacts []string
	}{
		{core.HarnessKindAntigravity, agy, []string{agyLogRelative, agyDBRelative}},
		{core.HarnessKindDsh, dsh, []string{dshRelative}},
		{core.HarnessKindOpenCode, opencode, []string{sqliteRelative}},
	} {
		kind, home := harness.kind, harness.home
		t.Run(string(kind), func(t *testing.T) {
			cache := NewNativeScanCache()
			scan := func() []NativeSessionListing {
				t.Helper()
				var sessions []NativeSessionListing
				if err := ScanNativeSessions(kind, home, cache, func(progress SessionScanProgress[NativeSessionListing]) {
					if progress.Session != nil {
						sessions = append(sessions, *progress.Session)
					}
				}); err != nil {
					t.Fatal(err)
				}
				return sessions
			}
			listings := scan()
			parsed := cache.ParsedFiles()
			importTestEqual(t, len(scan()), 1)
			importTestEqual(t, cache.ParsedFiles(), parsed)
			importTestEqual(t, len(listings), 1)
			importTestEqual(t, listings[0].NativeSessionID, id)
			importTestEqual(t, listings[0].Cwd, rawCwd)
			if listings[0].UnavailableReason != nil {
				t.Fatalf("unavailable: %s", *listings[0].UnavailableReason)
			}
			located, err := LocateNativeSession(kind, home, ClaudeSessionSelectionLatest{})
			if err != nil {
				t.Fatal(err)
			}
			byID, err := LocateNativeSession(kind, home, ClaudeSessionSelectionNativeSessionID(id))
			if err != nil {
				t.Fatal(err)
			}
			importTestEqual(t, located, byID)
			nativeID, ok := NativeSessionIDFromPath(kind, located.SourcePath)
			if !ok || nativeID != id {
				t.Fatalf("native session id from %s = %q, %t", located.SourcePath, nativeID, ok)
			}
			importNeedsSessionwiki(t)
			transcript, err := ReadNativeTranscript(kind, located.SourcePath)
			if err != nil {
				t.Fatal(err)
			}
			importTestEqual(t, transcript.Cwd, rawCwd)
			importTestEqual(t, transcript.EditedPaths, []string{edited})
			importTestEqual(t, transcript.items[0].StableID, "user-import-1")
			for index := 1; index < len(transcript.items); index++ {
				if transcript.items[index-1].CreatedAtMs > transcript.items[index].CreatedAtMs {
					t.Fatalf("items out of order: %#v", transcript.items)
				}
			}
			imported := nativeTestImportFixture(t, &nativeTestFixture{
				kind:            kind,
				home:            home,
				cwd:             cwd,
				transcript:      transcript,
				sourcePath:      located.SourcePath,
				nativeSessionID: located.NativeSessionID,
			}, root)
			archive, err := checkpoint.ReadArchiveVerified(imported.ArchivePath)
			if err != nil {
				t.Fatal(err)
			}
			if !checkpoint.ArchiveHoldsNativeConversation(&archive.Manifest) {
				t.Fatal("the archive holds no native conversation")
			}
			importTestEqual(t, archive.Manifest.Session.NativeSessionID, id)
			var actual []string
			for _, payload := range archive.Manifest.Payloads {
				if payload.Role.Kind == core.PayloadRoleNativeArtifact {
					actual = append(actual, payload.Role.RelativePath)
				}
			}
			slices.SortFunc(actual, importComparePaths)
			importTestEqual(t, actual, harness.artifacts)
			if kind != core.HarnessKindOpenCode {
				return
			}
			restoredHome := filepath.Join(root, "restored-opencode")
			targetCwd := filepath.Join(root, "relocated-app")
			importTestMkdir(t, targetCwd)
			if err := checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
				ArchivePath:           imported.ArchivePath,
				WorkspaceRoot:         root,
				RelayRoot:             filepath.Join(root, "restored-opencode-relay"),
				HarnessHome:           restoredHome,
				RestoreRepositories:   false,
				RestoreNative:         true,
				ReportRoot:            nil,
				QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
				PrimaryRepositoryRoot: &targetCwd,
			}, checkpoint.SystemGit{}); err != nil {
				t.Fatal(err)
			}
			copy := nativeTestOpenSQLite(t, filepath.Join(restoredHome, sqliteRelative))
			var savedCwd string
			if err := copy.QueryRowContext(context.Background(), "SELECT directory FROM session_v2 WHERE id = ?1", id).Scan(&savedCwd); err != nil {
				t.Fatal(err)
			}
			importTestEqual(t, savedCwd, targetCwd)
			for _, table := range []struct {
				name     string
				expected int64
			}{
				{"session_v2", 1},
				{"session_message", 2},
				{"session_part", 1},
				{"migration", 1},
				{"credential", 0},
				{"private_plugin_config", 0},
			} {
				if count := nativeTestCount(t, copy, "SELECT count(*) FROM "+table.name); count != table.expected {
					t.Fatalf("%s: %d rows, want %d", table.name, count, table.expected)
				}
			}
			importTestEqual(t, nativeTestCount(t, conn, "SELECT count(*) FROM session_v2"), int64(2))
		})
	}
}
