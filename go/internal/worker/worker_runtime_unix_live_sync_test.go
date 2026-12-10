// Port of the tests of mj-worker/src/worker_runtime/unix/live_sync.rs.

//go:build unix

package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/unix"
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
		{ID: "primary", Checkout: repo, Primary: true, Managed: false, OriginOverride: nil, AcceptedOrigin: core.AcceptedOrigin{}, Cutoff: nil},
		{ID: "second", Checkout: secondRepo, Primary: false, Managed: false, OriginOverride: nil, AcceptedOrigin: core.AcceptedOrigin{}, Cutoff: nil},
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
	durable, err := openRelay(t, root, id, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	fields, err := durable.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	ordinal := fields.Ordinal
	// Cancel from inside the real SQLite page scan, after it reported work.
	largeID := "cancelled-session"
	largeDB := filepath.Join(home, "antigravity-cli/conversations", largeID+".db")
	largeConn, err := sql.Open("sqlite", largeDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := largeConn.Exec("CREATE TABLE data (value BLOB); INSERT INTO data VALUES (zeroblob(2097152))"); err != nil {
		t.Fatal(err)
	}
	if err := largeConn.Close(); err != nil {
		t.Fatal(err)
	}
	scanLock := &sync.Mutex{}
	scanLock.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	progressCount := 0
	started := time.Now()
	_, _, err = prepareLiveSyncContext(ctx, root, nil, nil, nil, fields, &largeID, newLiveSyncPermit(scanLock), func(phase string) {
		if phase == "native" {
			staged, _ := filepath.Glob(filepath.Join(root, "sync-staging", "*", "file-1"))
			if len(staged) > 0 {
				progressCount++
				cancel()
			}
		}
	})
	cancel()
	if !errors.Is(err, context.Canceled) || progressCount == 0 {
		t.Fatalf("cancelled SQLite scan: progress=%d err=%v", progressCount, err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("cancelled SQLite scan did not stop promptly")
	}
	if !scanLock.TryLock() {
		t.Fatal("cancelled SQLite scan kept permit")
	}
	scanLock.Unlock()
	staged, err := os.ReadDir(filepath.Join(root, "sync-staging"))
	if err != nil || len(staged) != 0 {
		t.Fatalf("cancelled SQLite staging: %v %v", staged, err)
	}
	lock := &sync.Mutex{}
	prepare := func(known []core.KnownFile, repositories []core.SyncRepository) (*preparedSync, core.RelayResponsePayloadSyncPrepared) {
		t.Helper()
		lock.Lock()
		prepared, reply, err := prepareLiveSync(context.Background(), root, known, repositories, nil, fields, &id, newLiveSyncPermit(lock))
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
	// captureOf is the Git capture reported for repository id.
	captureOf := func(reply core.RelayResponsePayloadSyncPrepared, id string) core.GitCapture {
		t.Helper()
		for _, entry := range reply.Git {
			if entry.ID == id {
				return entry.Capture
			}
		}
		t.Fatalf("no capture for %s among %#v", id, reply.Git)
		return nil
	}
	// A local-only checkout survives Restart in place; no Git part may be sent
	// as if it could reconstruct that checkout elsewhere.
	testSupportGit(repositories[1].Checkout, "remote", "remove", "origin")
	retained, reply := prepare([]core.KnownFile{}, slices.Clone(repositories))
	canonicalSecond, err := core.Canonicalize(repositories[1].Checkout)
	if err != nil {
		t.Fatal(err)
	}
	if capture, ok := captureOf(reply, "second").(core.GitCaptureRetained); !ok || capture.Checkout != canonicalSecond {
		t.Fatalf("a local-only checkout reported %#v", captureOf(reply, "second"))
	}
	for path := range retained.paths {
		if strings.HasPrefix(path, "git/second/") {
			t.Fatalf("a retained checkout staged %s", path)
		}
	}
	retained.drop()
	accepted := slices.Clone(repositories)
	accepted[1].AcceptedOrigin = core.AcceptedOrigin{Kind: core.AcceptedOriginKindURL, URL: origin}
	withOrigin, reply := prepare([]core.KnownFile{}, slices.Clone(accepted))
	if _, ok := captureOf(reply, "second").(core.GitCaptureCaptured); !ok {
		t.Fatalf("an accepted origin URL reported %#v", captureOf(reply, "second"))
	}
	withOrigin.drop()
	testSupportGit(repositories[1].Checkout, "remote", "add", "origin", origin)
	accepted[1].AcceptedOrigin = core.AcceptedOrigin{Kind: core.AcceptedOriginKindNoOrigin}
	withoutOrigin, reply := prepare([]core.KnownFile{}, slices.Clone(accepted))
	if _, ok := captureOf(reply, "second").(core.GitCaptureRetained); !ok {
		t.Fatalf("an accepted absence of an origin reported %#v", captureOf(reply, "second"))
	}
	withoutOrigin.drop()
	cutoff := slices.Clone(repositories)
	cutoff[1].AcceptedOrigin = core.AcceptedOrigin{Kind: core.AcceptedOriginKindNoOrigin}
	cutoff[1].Cutoff = &[]string{}
	cutoffSync, reply := prepare([]core.KnownFile{}, cutoff)
	if _, ok := captureOf(reply, "second").(core.GitCaptureCaptured); !ok {
		t.Fatalf("a cutoff checkout reported %#v", captureOf(reply, "second"))
	}
	cutoffSync.drop()
	testSupportGit(repositories[1].Checkout, "remote", "remove", "origin")
	unknown := slices.Clone(repositories)
	unknown[1].AcceptedOrigin = core.AcceptedOrigin{Kind: core.AcceptedOriginKindPresentURLUnknown}
	failed, reply := prepare([]core.KnownFile{}, unknown)
	if _, ok := captureOf(reply, "second").(core.GitCaptureFailed); !ok {
		t.Fatalf("an origin that is no longer configured reported %#v", captureOf(reply, "second"))
	}
	failed.drop()
	launch["environment"] = map[string]string{core.SessionManagedSubagentEnv: "1"}
	launch["handback_tool"] = true
	reportDirectory := filepath.Join(temp, "previous-layout/child-a")
	if err := os.MkdirAll(reportDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reportDirectory, "report.txt"), []byte("report from the owned environment"), 0o666); err != nil {
		t.Fatal(err)
	}
	writeLaunch()
	lock.Lock()
	third, thirdPayload, err := prepareLiveSync(context.Background(), root, []core.KnownFile{}, []core.SyncRepository{}, &[]string{reportDirectory}, fields, &id, newLiveSyncPermit(lock))
	if err != nil {
		t.Fatal(err)
	}
	reply, ok = thirdPayload.(core.RelayResponsePayloadSyncPrepared)
	if !ok {
		t.Fatalf("expected a prepared sync, got %#v", thirdPayload)
	}
	if len(reply.Git) != 0 {
		t.Fatalf("git %#v", reply.Git)
	}
	if !slices.ContainsFunc(reply.Files, func(file core.SyncFile) bool {
		return file.Path == "native/mj-agent-reports/child-a/report.txt"
	}) {
		t.Fatalf("files %#v", reply.Files)
	}
	const reportText = "report from the owned environment"
	if got := liveSyncReadBytes(t, third, reply.PrepareID, "native/mj-agent-reports/child-a/report.txt", 0, uint64(len(reportText))); string(got) != reportText {
		t.Fatalf("report bytes %q", got)
	}
	third.drop()
	// Hard-won: #1873: an environment-owning sub-agent's final sync captured no repositories
	testSupportGit(repositories[1].Checkout, "remote", "add", "origin", origin)
	ownedSync, ownedReply := prepare([]core.KnownFile{}, slices.Clone(repositories))
	for _, id := range []string{"primary", "second"} {
		if _, ok := captureOf(ownedReply, id).(core.GitCaptureCaptured); !ok {
			t.Fatalf("managed marker with an unflagged %s repository reported %#v", id, captureOf(ownedReply, id))
		}
	}
	ownedSync.drop()
	flagged := slices.Clone(repositories)
	for i := range flagged {
		flagged[i].Borrowed = true
	}
	borrowedSync, borrowedReply := prepare([]core.KnownFile{}, flagged)
	for _, id := range []string{"primary", "second"} {
		if _, ok := captureOf(borrowedReply, id).(core.GitCaptureBorrowed); !ok {
			t.Fatalf("a flagged %s repository reported %#v", id, captureOf(borrowedReply, id))
		}
	}
	borrowedSync.drop()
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
	// Drive the connection's progress framing over multiple real file chunks.
	rangePath := filepath.Join(root, "range-source")
	if err := os.WriteFile(rangePath, bytes.Repeat([]byte("x"), 800000), 0600); err != nil {
		t.Fatal(err)
	}
	relay.liveSync.Lock()
	active = &preparedSync{id: "range", directory: filepath.Join(root, "range-staging"), paths: map[string]string{"file": rangePath}, permit: newLiveSyncPermit(&relay.liveSync)}
	var wire bytes.Buffer
	request := envelope(core.RelayRequestReadSyncRange{PrepareID: "range", File: "file", Len: 800000})
	pending, ended, err := serveLiveSync(context.Background(), relay, make(chan connectionFrame), request, &wire, func() {}, "test", &active)
	if err != nil || ended || pending != nil {
		t.Fatalf("serve range: ended=%v err=%v", ended, err)
	}
	var last uint64
	count := 0
	var replyBytes uint64
	for _, line := range strings.Split(strings.TrimSpace(wire.String()), "\n") {
		var response core.RelayResponseEnvelope
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatal(err)
		}
		if response.RequestID != "test" {
			t.Fatalf("request id %q", response.RequestID)
		}
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("response %#v", response)
		}
		if update, ok := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); ok {
			if update.Step <= last || replyBytes != 0 {
				t.Fatalf("progress %#v", update)
			}
			if update.Phase == "reply" {
				replyBytes = update.ReplyBytes
			} else if update.Phase != "read" || update.ReplyBytes != 0 {
				t.Fatalf("progress %#v", update)
			}
			last = update.Step
			count++
		} else if _, ok := body.Payload.(core.RelayResponsePayloadSyncRange); !ok || replyBytes != uint64(len(line)+1) {
			t.Fatalf("response %#v, announced %d actual %d", response, replyBytes, len(line)+1)
		}
	}
	if count == 0 {
		t.Fatal("no progress frames")
	}
	active.drop()
	active = nil
	launch["environment"] = map[string]string{}
	launch["handback_tool"] = false
	writeLaunch()
	fakeDir := filepath.Join(temp, "fake-bin")
	if err := os.Mkdir(fakeDir, 0700); err != nil {
		t.Fatal(err)
	}
	pidfile := filepath.Join(temp, "git-pid")
	if err := os.WriteFile(filepath.Join(fakeDir, "git"), []byte("#!/bin/sh\necho $$ > \"$FAKE_GIT_PID\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GIT_PID", pidfile)
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Fill the server's socket buffer with progress while the peer never
	// reads, then half-close only its request direction.
	for i := 0; i < 2000; i++ {
		if err := os.WriteFile(filepath.Join(reportDirectory, fmt.Sprintf("bulk-%04d", i)), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	server, client := runtimeRelayPair(t)
	if err := server.SetWriteBuffer(1024); err != nil {
		t.Fatal(err)
	}
	fatal, _ := fatalReports()
	task := core.Spawn(func() error {
		return serveClientWithMemory(context.Background(), server, relay, runtimeRelayDroppedWake(), testCredentials(), defaultConnectionRuntime(), fatal)
	})
	request = envelope(core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: repositories, ReportDirectories: &[]string{reportDirectory}})
	runtimeRelaySend(t, client, request)
	deadline := time.After(10 * time.Second)
	pid := 0
	for pid == 0 {
		select {
		case <-deadline:
			t.Fatal("fake git did not start")
		default:
		}
		data, _ := os.ReadFile(pidfile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := server.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var writable bool
	if err := raw.Control(func(fd uintptr) {
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		_, err = unix.Poll(poll, 0)
		writable = poll[0].Revents&unix.POLLOUT != 0
	}); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if writable {
		t.Fatal("progress did not fill the socket send buffer")
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = runtimeRelayJoin(t, task, "serve half-closed live sync")
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("git pid %d survived", pid)
	}
	entries, err := os.ReadDir(filepath.Join(root, "sync-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging remains: %v", entries)
	}
	if !relay.liveSync.TryLock() {
		t.Fatal("permit remains held")
	}
	relay.liveSync.Unlock()
	nextServer, nextClient := runtimeRelayPair(t)
	nextTask := core.Spawn(func() error {
		return serveClientWithMemory(context.Background(), nextServer, relay, runtimeRelayDroppedWake(), testCredentials(), defaultConnectionRuntime(), fatal)
	})
	request = envelope(core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{}})
	runtimeRelaySend(t, nextClient, request)
	lines := bufio.NewReader(nextClient)
	last = 0
	count = 0
	finished := false
	prepareID = ""
	replyBytes = 0
	for !finished {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		response := runtimeRelayDecode(t, strings.TrimSuffix(line, "\n"))
		if response.RequestID != request.RequestID {
			t.Fatalf("request id %q", response.RequestID)
		}
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("response %#v", response)
		}
		if update, ok := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); ok {
			if update.Step <= last || replyBytes != 0 {
				t.Fatalf("progress %#v", update)
			}
			if update.Phase == "reply" {
				replyBytes = update.ReplyBytes
			} else if update.ReplyBytes != 0 {
				t.Fatalf("progress %#v", update)
			}
			last = update.Step
			count++
		} else if prepared, ok := body.Payload.(core.RelayResponsePayloadSyncPrepared); ok {
			prepareID = prepared.PrepareID
			if replyBytes != uint64(len(line)) {
				t.Fatalf("announced %d reply bytes; got %d", replyBytes, len(line))
			}
			finished = true
		} else {
			t.Fatalf("response %#v", response)
		}
	}
	if count == 0 {
		t.Fatal("no prepare progress")
	}
	// A sequential client sends each next request immediately after reading
	// the prior reply, including while the writer completion is in flight.
	nextReply := func(id string) core.RelayResponsePayload {
		t.Helper()
		for {
			response := runtimeRelayReadResponse(t, lines)
			if response.RequestID != id {
				t.Fatalf("request ID: got %q want %q", response.RequestID, id)
			}
			body, ok := response.Body.(core.RelayResponseBodyOk)
			if !ok {
				t.Fatalf("response %#v", response)
			}
			if _, ok := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); !ok {
				return body.Payload
			}
		}
	}
	for iteration := 0; iteration < 200; iteration++ {
		readID := fmt.Sprintf("read-%d", iteration)
		runtimeRelaySend(t, nextClient, core.RelayRequestEnvelope{RequestID: readID, ProtocolVersion: core.RelayProtocolVersion, Request: core.RelayRequestReadSyncRange{PrepareID: prepareID, File: "fields.json", Len: 1}})
		if payload := nextReply(readID); payload == nil {
			t.Fatal("missing range")
		} else if _, ok := payload.(core.RelayResponsePayloadSyncRange); !ok {
			t.Fatalf("range reply %#v", payload)
		}
		releaseID := fmt.Sprintf("release-%d", iteration)
		runtimeRelaySend(t, nextClient, core.RelayRequestEnvelope{RequestID: releaseID, ProtocolVersion: core.RelayProtocolVersion, Request: core.RelayRequestReleaseSync{PrepareID: prepareID}})
		if payload := nextReply(releaseID); payload == nil {
			t.Fatal("missing release")
		} else if _, ok := payload.(core.RelayResponsePayloadSyncReleased); !ok {
			t.Fatalf("release reply %#v", payload)
		}
		prepareRequestID := fmt.Sprintf("prepare-%d", iteration)
		runtimeRelaySend(t, nextClient, core.RelayRequestEnvelope{RequestID: prepareRequestID, ProtocolVersion: core.RelayProtocolVersion, Request: core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{}}})
		payload := nextReply(prepareRequestID)
		value, ok := payload.(core.RelayResponsePayloadSyncPrepared)
		if !ok {
			t.Fatalf("prepare reply %#v", payload)
		}
		prepareID = value.PrepareID
	}
	if err := nextClient.Close(); err != nil {
		t.Fatal(err)
	}
	_ = runtimeRelayJoin(t, nextTask, "serve following live sync")
}

// Hard-won: #1868: a disconnected stalled capture kept the live-sync slot.
func TestStalledLiveSyncCaptureIsStoppedWhenTheConnectionEnds(t *testing.T) {
	temp := t.TempDir()
	root, repo, origin := filepath.Join(temp, "worker"), filepath.Join(temp, "repo"), filepath.Join(temp, "origin.git")
	for _, dir := range []string{root, repo} {
		if err := os.MkdirAll(dir, 0777); err != nil {
			t.Fatal(err)
		}
	}
	testSupportGit(temp, "init", "--bare", origin)
	testSupportGit(repo, "init", "-b", "main")
	testSupportGit(repo, "config", "user.email", "test@example.org")
	testSupportGit(repo, "config", "user.name", "Test")
	testSupportGit(repo, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("initial"), 0666); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "add", "file")
	testSupportGit(repo, "commit", "-m", "initial")
	testSupportGit(repo, "push", "origin", "main")
	launch, err := json.Marshal(map[string]any{"session_id": "session-a", "harness": "antigravity", "harness_home": filepath.Join(temp, "home"), "bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{}, "cwd": repo, "execution_policy": "configured_approvals"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launch.json"), launch, 0666); err != nil {
		t.Fatal(err)
	}
	durable, err := DurableRelayOpen(root, "session-a", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	wake, fatal := newDispatchWakeChannel(), make(chan error, 1)
	connect := func() (*net.UnixConn, *bufio.Reader, *core.JoinHandle[error]) {
		server, client := runtimeUnixStreamPair(t)
		task := core.Spawn(func() error {
			return serveClientWithMemory(context.Background(), server, relay, wake, credentialEndpointResult{err: errors.New("no credentials")}, defaultConnectionRuntime(), fatal)
		})
		t.Cleanup(func() { client.Close() })
		return client, bufio.NewReader(client), task
	}
	join := func(task *core.JoinHandle[error]) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err, joinErr := task.Join(ctx)
		if err != nil || joinErr != nil {
			t.Fatalf("server: %v, join: %v", err, joinErr)
		}
	}
	request := func(c *net.UnixConn, r *bufio.Reader, body core.RelayRequest) core.RelayResponseEnvelope {
		t.Helper()
		runtimeUnixSend(t, c, "test", body)
		for {
			response := runtimeUnixReceive(t, r, c)
			if body, ok := response.Body.(core.RelayResponseBodyOk); ok {
				if _, progress := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); progress {
					continue
				}
			}
			return response
		}
	}
	repository := core.SyncRepository{ID: "primary", Checkout: repo, Primary: true}
	prepare := func(c *net.UnixConn, r *bufio.Reader) core.RelayResponsePayloadSyncPrepared {
		t.Helper()
		payload := runtimeUnixPayload(t, request(c, r, core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{repository}}))
		prepared, ok := payload.(core.RelayResponsePayloadSyncPrepared)
		if !ok {
			t.Fatalf("prepare: %#v", payload)
		}
		return prepared
	}
	release := func(c *net.UnixConn, r *bufio.Reader, id string) {
		t.Helper()
		payload := runtimeUnixPayload(t, request(c, r, core.RelayRequestReleaseSync{PrepareID: id}))
		if _, ok := payload.(core.RelayResponsePayloadSyncReleased); !ok {
			t.Fatalf("release: %#v", payload)
		}
	}
	empty := func() {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(root, "sync-staging"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("staging: %v, %v", entries, err)
		}
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(temp, "bin")
	if err := os.Mkdir(bin, 0777); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	stall, fail, ready := filepath.Join(temp, "stall"), filepath.Join(temp, "fail"), filepath.Join(temp, "ready")
	pidFile, childFile := filepath.Join(temp, "pid"), filepath.Join(temp, "child-pid")
	indexFilePathFile := filepath.Join(temp, "index-file")
	originalPath := os.Getenv("PATH")
	// The resolved Git may itself be a wrapper that looks up Git on PATH.
	// The stall is inside `git stash create`, holding the lock Git takes on
	// the capture's private index, as a real Git does while writing it.
	script := fmt.Sprintf("#!/bin/sh\nif [ -e %s ]; then\n case \" $* \" in *\" stash create \"*)\n  echo \"$GIT_INDEX_FILE\" > %s\n  : > \"$GIT_INDEX_FILE.lock\"\n  : > \"$GIT_INDEX_FILE.stash.12345\"\n  : > \"$GIT_INDEX_FILE.stash.12345.lock\"\n  echo $$ > %s\n  sleep 600 &\n  echo $! > %s\n  : > %s\n  wait;;\n esac\nfi\nif [ -e %s ]; then exit 1; fi\nPATH=%s; export PATH\nexec %s \"$@\"\n", quote(stall), quote(indexFilePathFile), quote(pidFile), quote(childFile), quote(ready), quote(fail), quote(originalPath), quote(realGit))
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+originalPath)
	touch := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, nil, 0666); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(what string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !condition() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("edited"), 0666); err != nil {
		t.Fatal(err)
	}
	touch(stall)
	a, _, taskA := connect()
	runtimeUnixSend(t, a, "stall", core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{repository}})
	wait("git ready", func() bool { _, err := os.Stat(ready); return err == nil })
	indexFileData, err := os.ReadFile(indexFilePathFile)
	if err != nil {
		t.Fatal(err)
	}
	indexFile := strings.TrimSpace(string(indexFileData))
	if indexFile == "" {
		t.Fatal("the Git stub did not record GIT_INDEX_FILE")
	}
	pids := []int{}
	for _, file := range []string{pidFile, childFile} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			if pid != 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	a.Close()
	join(taskA)
	for i, pid := range pids {
		// The killed fixture's sleep is reparented; a zombie left for a PID 1
		// that does not reap counts as gone.
		wait(fmt.Sprintf("pid %d to exit", pid), func() bool { return acpTestsProcessIsGone(pid) })
		pids[i] = 0
	}
	empty()
	if _, err := os.Stat(indexFile); !os.IsNotExist(err) {
		t.Fatalf("the cancelled capture left private index %s (%v)", indexFile, err)
	}
	if sidecars, err := filepath.Glob(indexFile + ".*"); err != nil || len(sidecars) != 0 {
		t.Fatalf("the cancelled capture left private index sidecars %v (%v)", sidecars, err)
	}
	if locks, err := filepath.Glob(filepath.Join(repo, ".git", ".tmp*")); err != nil || len(locks) != 0 {
		t.Fatalf("the cancelled capture left %v in the Git directory (%v)", locks, err)
	}
	if !relay.liveSync.TryLock() {
		t.Fatal("sync lock still held")
	}
	relay.liveSync.Unlock()
	remove(stall)
	touch(fail)
	b, reader, taskB := connect()
	failed := prepare(b, reader)
	if len(failed.Git) != 1 {
		t.Fatalf("git: %#v", failed.Git)
	}
	if _, ok := failed.Git[0].Capture.(core.GitCaptureFailed); !ok {
		t.Fatalf("capture: %#v", failed.Git)
	}
	release(b, reader, failed.PrepareID)
	invalid := repository
	invalid.ID = "../x"
	answer := request(b, reader, core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{invalid}})
	if _, ok := answer.Body.(core.RelayResponseBodyError); !ok {
		t.Fatalf("invalid repository: %#v", answer)
	}
	remove(fail)
	captured := prepare(b, reader)
	if len(captured.Git) != 1 {
		t.Fatalf("git: %#v", captured.Git)
	}
	if _, ok := captured.Git[0].Capture.(core.GitCaptureCaptured); !ok {
		t.Fatalf("capture: %#v", captured.Git)
	}
	payload := runtimeUnixPayload(t, request(b, reader, core.RelayRequestReadSyncRange{PrepareID: captured.PrepareID, File: "fields.json", Len: 1}))
	if _, ok := payload.(core.RelayResponsePayloadSyncRange); !ok {
		t.Fatalf("read: %#v", payload)
	}
	release(b, reader, captured.PrepareID)
	_ = prepare(b, reader)
	b.Close()
	join(taskB)
	empty()
	c, readerC, taskC := connect()
	last := prepare(c, readerC)
	release(c, readerC, last.PrepareID)
	c.Close()
	join(taskC)
	empty()
}
