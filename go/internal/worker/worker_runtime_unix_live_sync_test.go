// Port of the tests of mj-worker/src/worker_runtime/unix/live_sync.rs.

package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// liveSyncReadBytes is the bytes readLiveSync serves.
func liveSyncReadBytes(t *testing.T, prepared *preparedSync, id string, file string, offset uint64, length uint64) []byte {
	t.Helper()
	payload, err := readLiveSync(context.Background(), prepared, id, file, offset, length)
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

// Cancel at the first check after the first blob is staged, without racing
// the filesystem or relying on how many checks precede attachment capture.
type cancelAfterAttachment struct {
	context.Context
	cancel context.CancelFunc
	sync   *preparedSync
	path   string
}

func (c cancelAfterAttachment) Err() error {
	if c.sync.paths[c.path] != "" {
		c.cancel()
	}
	return c.Context.Err()
}

func TestLiveSyncCancellationStopsBetweenAttachments(t *testing.T) {
	root := t.TempDir()
	launch := launchConfig(t.TempDir())
	runtimeRelayMust(t, launch.Write(filepath.Join(root, "launch.json")))
	store := core.AttachmentStoreWorker(root)
	runtimeRelayMkdirAll(t, store.Root())
	var paths []string
	for _, data := range [][]byte{[]byte("one"), []byte("two")} {
		digest := fmt.Sprintf("%x", sha256.Sum256(data))
		runtimeRelayWriteFile(t, filepath.Join(store.Root(), digest), data)
		paths = append(paths, core.LiveSyncNativePrefix+core.ArchiveAttachmentDir+"/"+digest)
	}
	slices.Sort(paths)
	prepared := &preparedSync{directory: t.TempDir(), paths: map[string]string{}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := prepared.stage(cancelAfterAttachment{ctx, cancel, prepared, paths[0]}, root, nil, nil, nil, core.SyncWorkerFields{}, nil)
	if !errors.Is(err, context.Canceled) || prepared.paths[paths[0]] == "" || prepared.paths[paths[1]] != "" {
		t.Fatalf("want cancellation after one attachment, got %v with paths %v", err, prepared.paths)
	}
}

func TestLiveSyncStagesOnlyChangedMemoryAndFreezesRangeReads(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	memory, baseline := filepath.Join(home, "memory"), filepath.Join(home, "baseline")
	launch, err := json.Marshal(map[string]any{
		"session_id": "memory", "harness": "codex", "harness_home": home, "cwd": home,
		"bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{},
		"execution_policy": true,
		"project_memory":   core.ProjectMemoryLaunchConfig{ProjectKey: "p", Root: memory, BaselineRoot: baseline},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtimeRelayWriteFile(t, filepath.Join(root, "launch.json"), launch)
	runtimeRelayMkdirAll(t, memory)
	runtimeRelayMkdirAll(t, baseline)
	note := filepath.Join(memory, "note.md")
	original := bytes.Repeat([]byte("a"), 96*1024)
	runtimeRelayWriteFile(t, note, original)
	runtimeRelayWriteFile(t, filepath.Join(baseline, "note.md"), original)
	for _, name := range []string{"grow", "truncate", "removed"} {
		runtimeRelayWriteFile(t, filepath.Join(memory, name), []byte("before"))
	}
	runtimeRelayWriteFile(t, filepath.Join(memory, "empty"), nil)
	lock := &sync.Mutex{}
	prepare := func(known []core.KnownFile) (*preparedSync, []core.SyncFile) {
		t.Helper()
		lock.Lock()
		p, response, err := prepareLiveSync(t.Context(), root, known, nil, nil, core.SyncWorkerFields{}, nil, newLiveSyncPermit(lock))
		if err != nil {
			t.Fatal(err)
		}
		return p, response.(core.RelayResponsePayloadSyncPrepared).Files
	}
	store := core.AttachmentStoreWorker(root)
	runtimeRelayMkdirAll(t, store.Root())
	attachments := map[string][]byte{}
	for _, data := range [][]byte{original, []byte("another attachment")} {
		digest := fmt.Sprintf("%x", sha256.Sum256(data))
		attachments[digest] = data
		runtimeRelayWriteFile(t, filepath.Join(store.Root(), digest), data)
	}
	const prefix = core.LiveSyncNativePrefix + core.ArchiveAttachmentDir + "/"
	first, files := prepare(nil)
	for digest, want := range attachments {
		path := prefix + digest
		f := liveSyncFile(t, files, path)
		if f.Path != path || f.SyncType != core.SyncTypeWholeFile || f.Delta != (core.SyncFileDeltaWhole{Len: uint64(len(want)), Sha256: digest}) {
			t.Fatalf("wrong attachment snapshot for %s: %#v", path, f)
		}
		source := filepath.Join(store.Root(), digest)
		runtimeRelayWriteFile(t, source, []byte("later edit"))
		if got := liveSyncReadBytes(t, first, first.id, path, 0, uint64(len(want))); !bytes.Equal(got, want) {
			t.Fatalf("%s served bytes from a later edit", path)
		}
		runtimeRelayWriteFile(t, source, want)
	}
	var known []core.KnownFile
	for _, f := range files {
		whole := f.Delta.(core.SyncFileDeltaWhole)
		known = append(known, core.KnownFile{Path: f.Path, SyncType: f.SyncType,
			State: core.KnownFileStateWhole{Sha256: whole.Sha256}})
	}
	first.drop()

	// Replacement with identical contents, including an empty file, costs
	// no transfer. The worker fields are generated in memory.
	if err := os.Rename(note, filepath.Join(home, "old")); err != nil {
		t.Fatal(err)
	}
	runtimeRelayWriteFile(t, note, original)
	second, files := prepare(known)
	for digest := range attachments {
		if f := liveSyncFile(t, files, prefix+digest); f.Path != prefix+digest {
			t.Fatalf("unexpected attachment path %s", f.Path)
		}
	}
	for _, f := range files {
		if _, ok := f.Delta.(core.SyncFileDeltaUnchanged); !ok {
			t.Fatalf("%s changed after identical replacement: %#v", f.Path, f.Delta)
		}
		if _, err := readLiveSync(context.Background(), second, second.id, f.Path, 0, 0); err == nil {
			t.Fatalf("unchanged %s served a range", f.Path)
		}
	}
	if err := filepath.WalkDir(second.directory, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("unchanged capture staged %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	second.drop()

	// A same-size edit with the same modification time must survive, even
	// when the shared memory and its private baseline have diverged.
	info, err := os.Stat(note)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Repeat([]byte("b"), len(original))
	runtimeRelayWriteFile(t, note, edited)
	if err := os.Chtimes(note, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	runtimeRelayWriteFile(t, filepath.Join(memory, "grow"), []byte("before and after"))
	runtimeRelayWriteFile(t, filepath.Join(memory, "truncate"), nil)
	if err := os.Rename(filepath.Join(memory, "removed"), filepath.Join(memory, "renamed")); err != nil {
		t.Fatal(err)
	}
	third, files := prepare(known)
	defer third.drop()
	runtimeRelayWriteFile(t, note, []byte("edit after preparation"))
	if _, present := third.paths["native/memory/removed"]; present {
		t.Fatal("a deleted file was retained")
	}
	if f := liveSyncFile(t, files, "baseline/note.md"); f.Delta != (core.SyncFileDeltaUnchanged{}) {
		t.Fatalf("baseline changed with replica: %#v", f)
	}
	for name, want := range map[string][]byte{
		"note.md":  edited,
		"grow":     []byte("before and after"),
		"truncate": nil,
		"renamed":  []byte("before"),
	} {
		f := liveSyncFile(t, files, "memory/"+name)
		sum := sha256.Sum256(want)
		if f.Delta != (core.SyncFileDeltaWhole{Len: uint64(len(want)), Sha256: core.LowerHex(sum[:])}) {
			t.Fatalf("wrong snapshot for %s: %#v", f.Path, f.Delta)
		}
		if got := liveSyncReadBytes(t, third, third.id, f.Path, 0, uint64(len(want))); !bytes.Equal(got, want) {
			t.Fatalf("%s served bytes from a later edit", f.Path)
		}
	}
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
	if _, err := releaseLiveSync(context.Background(), first, prepareID); err != nil {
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
	if _, err := readLiveSync(context.Background(), second, prepareID, "fields.json", 0, 0); err == nil {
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
	if capture, ok := captureOf(reply, "second").(core.GitCaptureRetained); !ok || filepath.ToSlash(capture.Checkout) != filepath.ToSlash(canonicalSecond) {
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
	liveSyncStream, liveSyncPeer := testUnixStreamPair(t)
	defer liveSyncStream.Close()
	defer liveSyncPeer.Close()
	envelope := func(request core.RelayRequest) core.RelayRequestEnvelope {
		return core.RelayRequestEnvelope{RequestID: "test", ProtocolVersion: core.RelayProtocolVersion, Request: request}
	}
	answer, _ := liveSyncResponse(context.Background(), relay, envelope(core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{}}), &active, nil, liveSyncStream, "test")
	ok2, isOk := answer.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("%#v", answer)
	}
	prepared, isPrepared := ok2.Payload.(core.RelayResponsePayloadSyncPrepared)
	if !isPrepared {
		t.Fatalf("%#v", answer)
	}
	rejected, _ := liveSyncResponse(context.Background(), relay, envelope(core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{}}), &other, nil, liveSyncStream, "test")
	if _, isError := rejected.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("a second prepare was accepted: %#v", rejected)
	}
	released, _ := liveSyncResponse(context.Background(), relay, envelope(core.RelayRequestReleaseSync{PrepareID: prepared.PrepareID}), &active, nil, liveSyncStream, "test")
	if body, isOk := released.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("%#v", released)
	} else if _, isReleased := body.Payload.(core.RelayResponsePayloadSyncReleased); !isReleased {
		t.Fatalf("%#v", released)
	}
	read, _ := liveSyncResponse(context.Background(), relay, envelope(core.RelayRequestReadSyncRange{PrepareID: prepared.PrepareID, File: "fields.json", Offset: 0, Len: 1}), &active, nil, liveSyncStream, "test")
	if _, isError := read.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("a released sync was read: %#v", read)
	}
}

func TestLiveSyncGitWithoutCredentials(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GH_TOKEN", "host")
	t.Setenv("GITHUB_TOKEN", "host")
	config := filepath.Join(home, "host-config")
	runtimeRelayWriteFile(t, config, []byte("[credential]\n helper = host-helper\n"))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	runner, err := liveSyncGitRunner(t.Context(), root, t.TempDir(), &core.WorkerLaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if runner.Env != nil {
		t.Fatal("expected worker Git without a published setup")
	}
	if got, err := runner.Run(root, &checkpoint.GitCommand{Arguments: []string{"--version"}}); err != nil || got.Status != 0 {
		t.Fatalf("bare Git: %v %s", err, got.Stderr)
	}
	for _, setup := range []bool{false, true} {
		if setup {
			if err := ConfigureGitSetupGeneration(root, core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS()), nil, nil, true); err != nil {
				t.Fatal(err)
			}
		}
		runner, err = liveSyncGitRunner(t.Context(), root, t.TempDir(), &core.WorkerLaunchConfig{NoGithubCredentials: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
			if _, ok := core.LookupEnvironment(runner.Env, key); ok {
				t.Fatalf("setup %t leaked %s", setup, key)
			}
		}
		got, err := runner.Run(root, &checkpoint.GitCommand{Arguments: []string{"config", "--list"}})
		if err != nil || got.Status != 0 || bytes.Contains(got.Stdout, []byte("host-helper")) {
			t.Fatalf("setup %t: Git config failed or exposed host helper: %v %s", setup, err, got.Stderr)
		}
		if setup {
			if _, err := runner.Run(filepath.Join(root, "missing"), &checkpoint.GitCommand{Arguments: []string{"status"}}); err == nil {
				t.Fatal("missing checkout was not reported")
			}
		}
	}
}

func TestLiveSyncGitSetupFailureKeepsReports(t *testing.T) {
	root, home, repo, report := t.TempDir(), t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "child")
	runtimeRelayMkdirAll(t, report)
	runtimeRelayWriteFile(t, filepath.Join(report, "report.txt"), []byte("hello"))
	launch, err := json.Marshal(map[string]any{
		"session_id": "sync", "harness": "codex", "harness_home": home, "cwd": repo,
		"bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{},
		"execution_policy": true, "no_github_credentials": true, "target_environment": map[string]string{"PATH": t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtimeRelayWriteFile(t, filepath.Join(root, "launch.json"), launch)
	repos := []core.SyncRepository{{ID: "one", Checkout: repo}, {ID: "two", Borrowed: true}, {ID: "three", Checkout: t.TempDir()}}
	lock := &sync.Mutex{}
	prepare := func(ctx context.Context) (*preparedSync, core.RelayResponsePayload, error) {
		if !lock.TryLock() {
			t.Fatal("sync permit was not released")
		}
		return prepareLiveSync(ctx, root, nil, repos, &[]string{report}, core.SyncWorkerFields{}, nil, newLiveSyncPermit(lock))
	}
	prepared, result, err := prepare(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prepared.drop)
	reply := result.(core.RelayResponsePayloadSyncPrepared)
	if len(reply.Git) != 3 {
		t.Fatalf("captures: %#v", reply.Git)
	}
	for i, entry := range reply.Git {
		if entry.ID != repos[i].ID {
			t.Fatalf("out of order: %#v", entry)
		}
		if repos[i].Borrowed {
			if _, ok := entry.Capture.(core.GitCaptureBorrowed); !ok {
				t.Fatalf("borrowed: %#v", entry)
			}
		} else if failure, ok := entry.Capture.(core.GitCaptureFailed); !ok || !strings.Contains(failure.Error, "prepare credential-free live sync Git environment") {
			t.Fatalf("owned: %#v", entry)
		}
	}
	for path := range prepared.paths {
		if strings.HasPrefix(path, "git/") || strings.Contains(path, "git-setup") {
			t.Fatalf("unexpected Git file %s", path)
		}
	}
	if string(liveSyncReadBytes(t, prepared, prepared.id, "native/mj-agent-reports/child/report.txt", 0, 5)) != "hello" || len(liveSyncReadBytes(t, prepared, prepared.id, "fields.json", 0, 1)) != 1 {
		t.Fatal("missing report or fields")
	}
	prepared.drop()
	if _, err := os.Stat(prepared.directory); !os.IsNotExist(err) {
		t.Fatalf("staging survived drop: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if p, _, err := prepare(ctx); p != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v %v", p, err)
	}
	if !lock.TryLock() {
		t.Fatal("cancelled sync kept permit")
	}
	lock.Unlock()
}

func TestLiveSyncGitBrokenPublishedSetup(t *testing.T) {
	root := t.TempDir()
	runtimeRelayWriteFile(t, filepath.Join(root, currentGitSetup), []byte(gitSetupPrefix+"missing"))
	if _, err := liveSyncGitRunner(t.Context(), root, t.TempDir(), &core.WorkerLaunchConfig{}); err == nil || !strings.Contains(err.Error(), SessionSetupGuidance) {
		t.Fatalf("broken setup: %v", err)
	}
}

// Progress frames report completed work only: idle time sends nothing, and a
// client that did not negotiate progress gets no frame.
func TestLiveSyncProgressRequiresWorkAndNegotiation(t *testing.T) {
	for _, version := range []uint32{core.RelayLiveSyncProgressProtocol - 1, core.RelayLiveSyncProgressProtocol} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream, peer := testUnixStreamPair(t)
				defer peer.Close()
				response := core.RelayResponseEnvelope{RequestID: "sync", ProtocolVersion: version}
				_, interrupted, err := runLiveSync(t.Context(), response, nil, stream, "session", "prepare_sync", func(ctx context.Context) (core.RelayResponsePayload, error) {
					time.Sleep(3 * core.LiveSyncProgressInterval / 2)
					for range 3 {
						if err := core.LiveSyncProgress(ctx); err != nil {
							return nil, err
						}
					}
					time.Sleep(3 * core.LiveSyncProgressInterval)
					return core.RelayResponsePayloadSyncReleased{}, nil
				})
				if err != nil || interrupted != nil {
					t.Fatalf("sync: %v, interruption: %v", err, interrupted)
				}
				stream.Close()
				wire, err := io.ReadAll(peer)
				if err != nil {
					t.Fatal(err)
				}
				if version < core.RelayLiveSyncProgressProtocol {
					if len(wire) != 0 {
						t.Fatalf("legacy client received %q", wire)
					}
					return
				}
				var frame core.RelayResponseEnvelope
				if err := json.Unmarshal(wire, &frame); err != nil {
					t.Fatalf("expected one progress frame, got %q: %v", wire, err)
				}
				body, ok := frame.Body.(core.RelayResponseBodyOk)
				if !ok || frame.RequestID != response.RequestID || frame.ProtocolVersion != version {
					t.Fatalf("bad progress frame: %#v", frame)
				}
				if progress, ok := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); !ok || progress.Sequence != 3 {
					t.Fatalf("unexpected payload: %#v", body.Payload)
				}
			})
		})
	}
}

// A failed progress write ends the connection, stops the work and joins it.
func TestLiveSyncProgressWriteFailureCancelsAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, peer := testUnixStreamPair(t)
		defer peer.Close()
		stream.Close()
		joined := false
		response := core.RelayResponseEnvelope{RequestID: "sync", ProtocolVersion: core.RelayLiveSyncProgressProtocol}
		_, interrupted, err := runLiveSync(t.Context(), response, nil, stream, "session", "prepare_sync", func(ctx context.Context) (core.RelayResponsePayload, error) {
			if err := core.LiveSyncProgress(ctx); err != nil {
				return nil, err
			}
			<-ctx.Done()
			joined = true
			return nil, ctx.Err()
		})
		if interrupted == nil || interrupted.err == nil || !errors.Is(err, context.Canceled) || !joined {
			t.Fatalf("interruption: %v, task: %v, joined: %t", interrupted, err, joined)
		}
	})
}

// Releasing reports each removed entry and stops between entries once the
// connection is gone.
func TestLiveSyncReleaseRemovalProgressAndCancellation(t *testing.T) {
	stage := func() string {
		directory := filepath.Join(t.TempDir(), "staging")
		if err := os.MkdirAll(filepath.Join(directory, "git", "primary"), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a", "b", "c", "git/primary/pack"} {
			if err := os.WriteFile(filepath.Join(directory, name), bytes.Repeat([]byte(name), 1<<16), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return directory
	}
	directory := stage()
	var completed int
	ctx := core.WithLiveSyncProgress(t.Context(), func() { completed++ })
	if _, err := releaseLiveSync(ctx, &preparedSync{id: "prepared", directory: directory}, "prepared"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging remains: %v", err)
	}
	if completed < 4 {
		t.Fatalf("progress for %d completed entries", completed)
	}

	directory = stage()
	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelCtx = core.WithLiveSyncProgress(cancelCtx, cancel)
	_, err := releaseLiveSync(cancelCtx, &preparedSync{id: "prepared", directory: directory}, "prepared")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled release: %v", err)
	}
	if remaining, readErr := os.ReadDir(directory); readErr != nil || len(remaining) == 0 {
		t.Fatalf("release did not stop between entries: %v, %v", remaining, readErr)
	}
}

func TestLiveSyncRangeCancellationAfterRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "staged")
	data := bytes.Repeat([]byte("range"), 32768)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	prepared := &preparedSync{id: "prepared", paths: map[string]string{"test": path}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = core.WithLiveSyncProgress(ctx, cancel)
	payload, err := readLiveSync(ctx, prepared, prepared.id, "test", 0, uint64(len(data)))
	if payload != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancellation: %T, %v", payload, err)
	}
}
