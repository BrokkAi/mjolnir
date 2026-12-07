// Port of the tests of mj-worker/src/worker_runtime/unix/live_sync.rs.

//go:build unix

package worker

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// liveSyncReadBytes is the bytes readLiveSync serves.
func liveSyncReadBytes(t *testing.T, prepared *preparedSync, id string, file string, offset uint64, length uint64) []byte {
	t.Helper()
	payload, err := readLiveSync(prepared, id, file, offset, length)
	if err != nil {
		t.Fatal(err)
	}
	rangeData, ok := payload.(core.RelayResponsePayloadSyncRange)
	if !ok {
		t.Fatalf("expected a sync range, got %#v", payload)
	}
	data, err := base64.StdEncoding.DecodeString(rangeData.Data)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func liveSyncFile(t *testing.T, files []core.SyncFile, suffix string) core.SyncFile {
	t.Helper()
	for _, file := range files {
		if strings.HasSuffix(file.Path, suffix) {
			return file
		}
	}
	t.Fatalf("no file ending in %s among %#v", suffix, files)
	return core.SyncFile{}
}

func TestMultiRepoLiveSyncWorkerPrepareReadReleaseRealFiles(t *testing.T) {
	temp := t.TempDir()
	root := filepath.Join(temp, "worker")
	home := filepath.Join(temp, "home")
	repo := filepath.Join(temp, "repo")
	origin := filepath.Join(temp, "origin.git")
	for _, directory := range []string{root, repo} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	testSupportGit(temp, "init", "--bare", origin)
	testSupportGit(repo, "init", "-b", "main")
	testSupportGit(repo, "config", "user.email", "test@example.org")
	testSupportGit(repo, "config", "user.name", "Test")
	testSupportGit(repo, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("initial"), 0o666); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "add", "file")
	testSupportGit(repo, "commit", "-m", "initial")
	testSupportGit(repo, "push", "origin", "main")
	secondRepo := filepath.Join(temp, "second-repo")
	testSupportGit(temp, "clone", "--branch", "main", origin, secondRepo)
	testSupportGit(secondRepo, "config", "user.email", "test@example.org")
	testSupportGit(secondRepo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(secondRepo, "second"), []byte("new work"), 0o666); err != nil {
		t.Fatal(err)
	}
	testSupportGit(secondRepo, "add", "second")
	testSupportGit(secondRepo, "commit", "-m", "second")
	if err := os.WriteFile(filepath.Join(repo, "committed"), []byte("new work"), 0o666); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "add", "committed")
	testSupportGit(repo, "commit", "-m", "primary")
	repositories := []core.SyncRepository{
		{ID: "primary", Checkout: repo, Primary: true, OriginOverride: nil, Cutoff: nil},
		{ID: "second", Checkout: secondRepo, Primary: false, OriginOverride: nil, Cutoff: nil},
	}
	subdirectory := filepath.Join(repo, "nested")
	if err := os.MkdirAll(subdirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("edited outside nested cwd"), 0o666); err != nil {
		t.Fatal(err)
	}
	id := "session-a"
	log := filepath.Join(home, fmt.Sprintf("antigravity-cli/brain/%s/.system_generated/logs/transcript.jsonl", id))
	if err := os.MkdirAll(filepath.Dir(log), 0o777); err != nil {
		t.Fatal(err)
	}
	original := bytes.Repeat([]byte{'x'}, 100_000)
	if err := os.WriteFile(log, original, 0o666); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(home, fmt.Sprintf("antigravity-cli/conversations/%s.db", id))
	if err := os.MkdirAll(filepath.Dir(db), 0o777); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY, value TEXT); INSERT INTO steps VALUES (1, 'saved');"); err != nil {
		t.Fatal(err)
	}
	launch := map[string]any{
		"session_id":       id,
		"harness":          "antigravity",
		"harness_home":     home,
		"bridge_command":   "bridge",
		"bridge_args":      []string{},
		"environment":      map[string]string{},
		"cwd":              subdirectory,
		"execution_policy": "configured_approvals",
	}
	writeLaunch := func() {
		t.Helper()
		encoded, err := json.Marshal(launch)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "launch.json"), encoded, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	writeLaunch()
	durable, err := DurableRelayOpen(root, id, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	fields, err := durable.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	ordinal := fields.Ordinal
	lock := &sync.Mutex{}
	prepare := func(known []core.KnownFile, repositories []core.SyncRepository) (*preparedSync, core.RelayResponsePayloadSyncPrepared) {
		t.Helper()
		lock.Lock()
		prepared, reply, err := prepareLiveSync(root, known, repositories, nil, fields, &id, newLiveSyncPermit(lock))
		if err != nil {
			t.Fatal(err)
		}
		syncPrepared, ok := reply.(core.RelayResponsePayloadSyncPrepared)
		if !ok {
			t.Fatalf("expected a prepared sync, got %#v", reply)
		}
		return prepared, syncPrepared
	}
	first, reply := prepare([]core.KnownFile{}, slices.Clone(repositories))
	prepareID, files := reply.PrepareID, reply.Files
	if reply.WorkerFieldsOrdinal != ordinal {
		t.Fatalf("worker fields ordinal %d, want %d", reply.WorkerFieldsOrdinal, ordinal)
	}
	for _, capture := range reply.Git {
		if _, ok := capture.Capture.(core.GitCaptureCaptured); !ok {
			t.Fatalf("git %#v", reply.Git)
		}
	}
	for _, id := range []string{"primary", "second"} {
		for _, name := range []string{"metadata.json", "checkout.json", "pack"} {
			if _, present := first.paths["git/"+id+"/"+name]; !present {
				t.Fatalf("no git/%s/%s among %v", id, name, slices.Sorted(maps.Keys(first.paths)))
			}
		}
	}
	checkoutData, err := os.ReadFile(first.paths["git/primary/checkout.json"])
	if err != nil {
		t.Fatal(err)
	}
	var checkout struct {
		CheckoutSubdirectory string `json:"checkout_subdirectory"`
	}
	if err := json.Unmarshal(checkoutData, &checkout); err != nil {
		t.Fatal(err)
	}
	if checkout.CheckoutSubdirectory != "nested" {
		t.Fatalf("checkout subdirectory %q", checkout.CheckoutSubdirectory)
	}
	metadataData, err := os.ReadFile(first.paths["git/primary/metadata.json"])
	if err != nil {
		t.Fatal(err)
	}
	var metadata core.WorkspaceSnapshotMetadata
	if err := json.Unmarshal(metadataData, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.WorkingState == nil {
		t.Fatal("the root edit is not captured")
	}
	show := exec.Command("git", "show", *metadata.WorkingState+":file")
	show.Dir = repo
	shown, err := core.RunWithInput(show, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !shown.Status.Success() {
		t.Fatalf("git show: %s", fromUTF8Lossy(shown.Stderr))
	}
	if string(shown.Stdout) != "edited outside nested cwd" {
		t.Fatalf("the captured working state holds %q", shown.Stdout)
	}
	fieldsInfo, err := os.Stat(first.paths["fields.json"])
	if err != nil {
		t.Fatal(err)
	}
	fieldsData := liveSyncReadBytes(t, first, prepareID, "fields.json", 0, uint64(fieldsInfo.Size()))
	var captured core.SyncWorkerFields
	if err := json.Unmarshal(fieldsData, &captured); err != nil {
		t.Fatal(err)
	}
	if !core.ValueEqual(captured, fields) {
		t.Fatalf("captured %+v, want %+v", captured, fields)
	}
	logFile := liveSyncFile(t, files, "transcript.jsonl")
	if got := liveSyncReadBytes(t, first, prepareID, logFile.Path, 0, uint64(len(original))); !bytes.Equal(got, original) {
		t.Fatalf("the log read back as %d bytes", len(got))
	}
	dbFile := liveSyncFile(t, files, ".db")
	pages, ok := dbFile.Delta.(core.SyncFileDeltaPages)
	if !ok {
		t.Fatalf("expected pages, got %#v", dbFile.Delta)
	}
	pageData := liveSyncReadBytes(t, first, prepareID, dbFile.Path, 0, uint64(pages.PageSize)*uint64(pages.PageCount))
	restored := filepath.Join(temp, "restored.db")
	if err := os.WriteFile(restored, pageData, 0o666); err != nil {
		t.Fatal(err)
	}
	restoredDB, err := sql.Open("sqlite", restored)
	if err != nil {
		t.Fatal(err)
	}
	defer restoredDB.Close()
	var value string
	if err := restoredDB.QueryRow("SELECT value FROM steps").Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "saved" {
		t.Fatalf("restored value %q", value)
	}
	tail := sha256.Sum256(original[len(original)-65536:])
	known := core.KnownFile{
		Path:     logFile.Path,
		SyncType: logFile.SyncType,
		Inode:    logFile.Inode,
		State: core.KnownFileStateAppend{
			Len:        uint64(len(original)),
			TailSha256: core.LowerHex(tail[:]),
		},
	}
	staging := first.directory
	if _, err := releaseLiveSync(first, prepareID); err != nil {
		t.Fatal(err)
	}
	first.drop()
	if _, err := os.Stat(staging); err == nil {
		t.Fatal("the released staging is still there")
	}
	appended, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appended.Write([]byte("new bytes")); err != nil {
		t.Fatal(err)
	}
	if err := appended.Close(); err != nil {
		t.Fatal(err)
	}
	second, reply := prepare([]core.KnownFile{known}, []core.SyncRepository{})
	secondID, files := reply.PrepareID, reply.Files
	if len(reply.Git) != 0 {
		t.Fatalf("git %#v", reply.Git)
	}
	if !slices.ContainsFunc(files, func(file core.SyncFile) bool { return file.Path == "fields.json" }) {
		t.Fatalf("files %#v", files)
	}
	if slices.ContainsFunc(files, func(file core.SyncFile) bool { return strings.HasPrefix(file.Path, "git/") }) {
		t.Fatalf("files %#v", files)
	}
	if _, err := readLiveSync(second, prepareID, "fields.json", 0, 0); err == nil {
		t.Fatal("a stale prepare id read a file")
	}
	file := liveSyncFile(t, files, "transcript.jsonl")
	if delta, ok := file.Delta.(core.SyncFileDeltaAppend); !ok || delta.From != 100_000 || delta.To != 100_009 {
		t.Fatalf("delta %#v", file.Delta)
	}
	if got := liveSyncReadBytes(t, second, secondID, file.Path, 100_000, 9); string(got) != "new bytes" {
		t.Fatalf("appended bytes %q", got)
	}
	second.drop()
	launch["environment"] = map[string]string{core.SessionManagedSubagentEnv: "1"}
	writeLaunch()
	third, reply := prepare([]core.KnownFile{}, []core.SyncRepository{})
	if len(reply.Git) != 0 {
		t.Fatalf("git %#v", reply.Git)
	}
	third.drop()
	stale := filepath.Join(root, "sync-staging/stale/file")
	if err := os.MkdirAll(filepath.Dir(stale), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("stale"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := clearSyncStaging(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("the stale staging survived")
	}
	relay := NewRelayCell(durable)
	var active, other *preparedSync
	envelope := func(request core.RelayRequest) core.RelayRequestEnvelope {
		return core.RelayRequestEnvelope{RequestID: "test", ProtocolVersion: core.RelayProtocolVersion, Request: request}
	}
	answer := liveSyncResponse(relay, envelope(core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{}}), &active)
	ok2, isOk := answer.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("%#v", answer)
	}
	prepared, isPrepared := ok2.Payload.(core.RelayResponsePayloadSyncPrepared)
	if !isPrepared {
		t.Fatalf("%#v", answer)
	}
	rejected := liveSyncResponse(relay, envelope(core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{}}), &other)
	if _, isError := rejected.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("a second prepare was accepted: %#v", rejected)
	}
	released := liveSyncResponse(relay, envelope(core.RelayRequestReleaseSync{PrepareID: prepared.PrepareID}), &active)
	if body, isOk := released.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("%#v", released)
	} else if _, isReleased := body.Payload.(core.RelayResponsePayloadSyncReleased); !isReleased {
		t.Fatalf("%#v", released)
	}
	read := liveSyncResponse(relay, envelope(core.RelayRequestReadSyncRange{PrepareID: prepared.PrepareID, File: "fields.json", Offset: 0, Len: 1}), &active)
	if _, isError := read.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("a released sync was read: %#v", read)
	}
}
