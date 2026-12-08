// Port of the #[cfg(test)] module of mj-session-runtime/src/live_sync.rs.

package sessionruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	_ "modernc.org/sqlite"
)

// liveSyncMirrorDir is a session mirror directory under a session-mirrors root.
func liveSyncMirrorDir(t *testing.T) string {
	t.Helper()
	path := filepath.Join(writableTempDir(t), "session-mirrors", "session")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// liveSyncBytes serves a byte slice.
type liveSyncBytes []byte

func (s liveSyncBytes) Read(_ context.Context, _ string, offset uint64, length uint64) ([]byte, error) {
	return slices.Clone(s[offset : offset+length]), nil
}

func liveSyncAnswer(delta core.SyncFileDelta, syncType core.SyncType) *PrepareSyncAnswer {
	inode := "inode"
	return &PrepareSyncAnswer{
		Files: []core.SyncFile{{
			Path:     "native/test",
			SyncType: syncType,
			Inode:    &inode,
			Delta:    delta,
		}},
		WorkerFieldsOrdinal: 1,
		Git:                 []core.RepositoryGitCapture{{ID: "", Capture: core.GitCaptureBorrowed{}}},
		CaptureTime:         time.Now().UTC(),
		CheckpointTime:      nil,
		PrimaryID:           "",
	}
}

func liveSyncDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return core.LowerHex(sum[:])
}

func materializeGeneration(ctx context.Context, sessionDir string, published *checkpoint.Manifest, answer *PrepareSyncAnswer, trigger string, source SyncByteSource) (BuiltGeneration, error) {
	return materializeGenerationWithIntent(ctx, sessionDir, published, answer, trigger, source, false)
}

func liveSyncWhole(t *testing.T, dir string, data []byte, published *checkpoint.Manifest) BuiltGeneration {
	t.Helper()
	built, err := materializeGeneration(context.Background(), dir, published, liveSyncAnswer(
		core.SyncFileDeltaWhole{Len: uint64(len(data)), Sha256: liveSyncDigest(data)},
		core.SyncTypeAppendLog,
	), "test", liveSyncBytes(data))
	if err != nil {
		t.Fatal(err)
	}
	return built
}

func liveSyncReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func liveSyncRepeat(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }

func liveSyncBuildDirs(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "build-") {
			count++
		}
	}
	return count
}

func TestLiveSyncPublishesNativeOnlyGeneration(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	data := []byte("worker fields")
	request := liveSyncAnswer(core.SyncFileDeltaWhole{Len: uint64(len(data)), Sha256: liveSyncDigest(data)}, core.SyncTypeWholeFile)
	request.Files[0].Path = "fields.json"
	request.Git = nil
	generation, err := materializeGeneration(context.Background(), dir, nil, request, "test", liveSyncBytes(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(generation.Manifest.RepositoriesCovered) != 0 {
		t.Fatalf("repositories covered: %v", generation.Manifest.RepositoriesCovered)
	}
	if generation.Manifest.GitOrdinal != nil {
		t.Fatalf("git ordinal: %v", *generation.Manifest.GitOrdinal)
	}
	if len(generation.Manifest.Files) != 1 {
		t.Fatalf("files: %d", len(generation.Manifest.Files))
	}
	if generation.Manifest.Files[0].Path != "fields.json" {
		t.Fatalf("path: %q", generation.Manifest.Files[0].Path)
	}
}

func TestLiveSyncFirstGenerationSyncsAncestorEntries(t *testing.T) {
	data := writableTempDir(t)
	root := filepath.Join(data, "session-mirrors")
	session := filepath.Join(root, "session")
	var synced []string
	ctx := withLiveSyncProbe(context.Background(), &liveSyncProbe{syncedDir: func(path string) { synced = append(synced, path) }})
	_, err := materializeGeneration(ctx, session, nil, liveSyncAnswer(
		core.SyncFileDeltaWhole{Len: 4, Sha256: liveSyncDigest([]byte("data"))},
		core.SyncTypeAppendLog,
	), "test", liveSyncBytes("data"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{session, root, data} {
		if !slices.Contains(synced, want) {
			t.Fatalf("directory %s was not synced: %v", want, synced)
		}
	}
}

func TestLiveSyncInheritanceNeverCrossesNewerCheckpoint(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	metadata := func(notice string) []byte {
		encoded, err := core.SerdeJSON(core.WorkspaceSnapshotMetadata{
			ObjectFormat: "sha1",
			Notices:      []string{notice},
			Head:         core.SnapshotHead{Kind: core.SnapshotHeadDetached, Commit: "abc"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	oldBytes := metadata("old")
	newBytes := metadata("new")
	gitFile := func(path string, content []byte) core.SyncFile {
		return core.SyncFile{
			Path:     path,
			SyncType: core.SyncTypeWholeFile,
			Inode:    nil,
			Delta:    core.SyncFileDeltaWhole{Len: uint64(len(content)), Sha256: liveSyncDigest(content)},
		}
	}
	captured := func(ids ...string) []core.RepositoryGitCapture {
		var captures []core.RepositoryGitCapture
		for _, id := range ids {
			captures = append(captures, core.RepositoryGitCapture{ID: id, Capture: core.GitCaptureCaptured{}})
		}
		return captures
	}
	first := &PrepareSyncAnswer{
		Files: []core.SyncFile{
			gitFile("git/primary/metadata.json", oldBytes),
			gitFile("git/second/metadata.json", oldBytes),
			gitFile("git/primary/checkout.json", oldBytes),
			gitFile("git/second/checkout.json", oldBytes),
			gitFile("git/second/pack", oldBytes),
		},
		WorkerFieldsOrdinal: 10,
		Git:                 captured("primary", "second"),
		CaptureTime:         time.Now().UTC(),
		CheckpointTime:      nil,
		PrimaryID:           "primary",
	}
	old, err := materializeGeneration(context.Background(), dir, nil, first, "test", liveSyncBytes(oldBytes))
	if err != nil {
		t.Fatal(err)
	}
	history := &PrepareSyncAnswer{
		Files:               nil,
		WorkerFieldsOrdinal: 11,
		Git:                 nil,
		CaptureTime:         time.Now().UTC(),
		CheckpointTime:      nil,
		PrimaryID:           "",
	}
	native, err := materializeGenerationWithIntent(context.Background(), dir, &old.Manifest, history, "suspend", liveSyncBytes(nil), true)
	if err != nil {
		t.Fatal(err)
	}
	if !native.Manifest.HistoryOnly {
		t.Fatal("history-only generation is not marked")
	}
	for _, file := range native.Manifest.Files {
		if strings.HasPrefix(file.Path, "git/") {
			t.Fatalf("history-only generation carries %s", file.Path)
		}
	}
	if len(native.Manifest.RepositoriesCovered) != 0 {
		t.Fatalf("repositories covered: %v", native.Manifest.RepositoriesCovered)
	}
	if len(native.Manifest.GitOrdinals) != 0 {
		t.Fatalf("git ordinals: %v", native.Manifest.GitOrdinals)
	}
	if native.Manifest.GitOrdinal != nil {
		t.Fatalf("git ordinal: %v", *native.Manifest.GitOrdinal)
	}
	second := &PrepareSyncAnswer{
		Files: []core.SyncFile{
			gitFile("git/primary/metadata.json", newBytes),
			gitFile("git/primary/checkout.json", newBytes),
		},
		WorkerFieldsOrdinal: 20,
		Git: []core.RepositoryGitCapture{
			{ID: "primary", Capture: core.GitCaptureCaptured{}},
			{ID: "second", Capture: core.GitCaptureFailed{Error: "injected"}},
		},
		CaptureTime:    time.Now().UTC(),
		CheckpointTime: nil,
		PrimaryID:      "primary",
	}
	next, err := materializeGeneration(context.Background(), dir, &old.Manifest, second, "test", liveSyncBytes(newBytes))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"primary", "second"}; !slices.Equal(next.Manifest.RepositoriesCovered, want) {
		t.Fatalf("repositories covered %v, want %v", next.Manifest.RepositoriesCovered, want)
	}
	if next.Manifest.GitOrdinals["primary"] != 20 {
		t.Fatalf("primary ordinal %d", next.Manifest.GitOrdinals["primary"])
	}
	if next.Manifest.GitOrdinals["second"] != 10 {
		t.Fatalf("second ordinal %d", next.Manifest.GitOrdinals["second"])
	}
	for _, name := range []string{"checkout.json", "pack"} {
		path := "git/second/" + name
		index := slices.IndexFunc(next.Manifest.Files, func(file checkpoint.ManifestFile) bool { return file.Path == path })
		if index < 0 {
			t.Fatalf("%s is missing from the generation", path)
		}
		got := liveSyncReadFile(t, filepath.Join(dir, next.Manifest.Files[index].Storage))
		if !bytes.Equal(got, oldBytes) {
			t.Fatalf("%s was not inherited: %q", path, got)
		}
	}
	if got, want := (*next.Manifest.GitCaptureTimes)["second"], (*old.Manifest.GitCaptureTimes)["second"]; got != want {
		t.Fatalf("inherited capture time %q, want %q", got, want)
	}
	checkpointTime := first.CaptureTime.Add(time.Second)
	second.CheckpointTime = &checkpointTime
	fenced, err := materializeGeneration(context.Background(), dir, &old.Manifest, second, "test", liveSyncBytes(newBytes))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"primary"}; !slices.Equal(fenced.Manifest.RepositoriesCovered, want) {
		t.Fatalf("fenced repositories covered %v, want %v", fenced.Manifest.RepositoriesCovered, want)
	}
	for _, file := range fenced.Manifest.Files {
		if strings.HasPrefix(file.Path, "git/second/") {
			t.Fatalf("fenced generation inherited %s", file.Path)
		}
	}
	if _, found := fenced.Manifest.GitOrdinals["second"]; found {
		t.Fatal("fenced generation kept the second ordinal")
	}
	index := slices.IndexFunc(next.Manifest.Files, func(file checkpoint.ManifestFile) bool { return file.Path == "git/second/metadata.json" })
	if index < 0 {
		t.Fatal("git/second/metadata.json is missing")
	}
	if got := liveSyncReadFile(t, filepath.Join(dir, next.Manifest.Files[index].Storage)); !bytes.Equal(got, oldBytes) {
		t.Fatalf("inherited metadata %q", got)
	}
}

func TestLiveSyncMaterializeAppendAndFallback(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	live := filepath.Join(dir, core.SessionMirrorLiveDir)
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	loosened := []string{filepath.Dir(dir), dir, live}
	for _, path := range loosened {
		if err := os.Chmod(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	old := liveSyncWhole(t, dir, []byte("before"), nil)
	for _, path := range loosened {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode %o", path, info.Mode().Perm())
		}
	}
	info, err := os.Stat(filepath.Join(dir, old.Manifest.Files[0].Storage))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("storage mode %o", info.Mode().Perm())
	}
	appendDelta := liveSyncAnswer(core.SyncFileDeltaAppend{From: 6, To: 12, RangeSha256: liveSyncDigest([]byte(" after"))}, core.SyncTypeAppendLog)
	next, err := materializeGeneration(context.Background(), dir, &old.Manifest, appendDelta, "test", liveSyncBytes("before after"))
	if err != nil {
		t.Fatal(err)
	}
	got := liveSyncReadFile(t, filepath.Join(dir, old.Manifest.Files[0].Storage))
	if !bytes.Equal(got[:old.Manifest.Files[0].Len], []byte("before")) {
		t.Fatalf("published prefix %q", got[:old.Manifest.Files[0].Len])
	}
	replacement := liveSyncWhole(t, dir, []byte("replacement"), &next.Manifest)
	if replacement.Manifest.Files[0].Storage == old.Manifest.Files[0].Storage {
		t.Fatal("replacement reused the old storage")
	}
	if got := liveSyncReadFile(t, filepath.Join(dir, old.Manifest.Files[0].Storage)); !bytes.Equal(got, []byte("before after")) {
		t.Fatalf("old storage %q", got)
	}
	known := checkpoint.KnownFiles(&next.Manifest)
	want := core.KnownFileStateAppend{Len: 12, TailSha256: liveSyncDigest([]byte("before after"))}
	if got, ok := known[0].State.(core.KnownFileStateAppend); !ok || got != want {
		t.Fatalf("known state %#v, want %#v", known[0].State, want)
	}
}

func TestLiveSyncMaterializeAppendReadsOnlyChangedChunks(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	data := liveSyncRepeat(42, int(chunk)*8+12_345)
	old := liveSyncWhole(t, dir, data, nil)
	offset := len(data)
	data = append(data, liveSyncRepeat(17, int(chunk)+91)...)
	delta := liveSyncAnswer(core.SyncFileDeltaAppend{From: uint64(offset), To: uint64(len(data)), RangeSha256: liveSyncDigest(data[offset:])}, core.SyncTypeAppendLog)
	var read uint64
	ctx := withLiveSyncProbe(context.Background(), &liveSyncProbe{logHashRead: func(n uint64) { read += n }})
	next, err := materializeGeneration(ctx, dir, &old.Manifest, delta, "test", liveSyncBytes(data))
	if err != nil {
		t.Fatal(err)
	}
	if limit := chunk + uint64(len(data)-offset) + 64*1024; read > limit {
		t.Fatalf("read %d bytes", read)
	}
	file := next.Manifest.Files[0]
	var expected []string
	for start := 0; start < len(data); start += int(chunk) {
		expected = append(expected, liveSyncDigest(data[start:min(start+int(chunk), len(data))]))
	}
	if !slices.Equal(file.ChunkHashes, expected) {
		t.Fatalf("chunk hashes %v, want %v", file.ChunkHashes, expected)
	}
	if file.TailSha256 == nil || *file.TailSha256 != liveSyncDigest(data[len(data)-65536:]) {
		t.Fatalf("tail hash %v", file.TailSha256)
	}
}

func TestLiveSyncMaterializeTailCrossesChunkBoundary(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	data := liveSyncRepeat(5, int(chunk)*2)
	old := liveSyncWhole(t, dir, data, nil)
	data = append(data, "new"...)
	delta := liveSyncAnswer(core.SyncFileDeltaAppend{From: chunk * 2, To: uint64(len(data)), RangeSha256: liveSyncDigest([]byte("new"))}, core.SyncTypeAppendLog)
	next, err := materializeGeneration(context.Background(), dir, &old.Manifest, delta, "test", liveSyncBytes(data))
	if err != nil {
		t.Fatal(err)
	}
	var expected []string
	for start := 0; start < len(data); start += int(chunk) {
		expected = append(expected, liveSyncDigest(data[start:min(start+int(chunk), len(data))]))
	}
	if !slices.Equal(next.Manifest.Files[0].ChunkHashes, expected) {
		t.Fatalf("chunk hashes %v, want %v", next.Manifest.Files[0].ChunkHashes, expected)
	}
	if tail := next.Manifest.Files[0].TailSha256; tail == nil || *tail != liveSyncDigest(data[len(data)-65536:]) {
		t.Fatalf("tail hash %v", tail)
	}
}

func TestLiveSyncMaterializeHashMismatchAndLargeAppend(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	old := liveSyncWhole(t, dir, []byte("start"), nil)
	payload := liveSyncRepeat('x', 2_500_000)
	data := append([]byte("start"), payload...)
	delta := liveSyncAnswer(core.SyncFileDeltaAppend{From: 5, To: uint64(len(data)), RangeSha256: liveSyncDigest([]byte("wrong"))}, core.SyncTypeAppendLog)
	if _, err := materializeGeneration(context.Background(), dir, &old.Manifest, delta, "test", liveSyncBytes(data)); err == nil {
		t.Fatal("a wrong range hash was accepted")
	}
	if got := liveSyncReadFile(t, filepath.Join(dir, old.Manifest.Files[0].Storage)); !bytes.Equal(got, []byte("start")) {
		t.Fatalf("published storage %q", got)
	}
	delta.Files[0].Delta = core.SyncFileDeltaAppend{From: 5, To: uint64(len(data)), RangeSha256: liveSyncDigest(payload)}
	next, err := materializeGeneration(context.Background(), dir, &old.Manifest, delta, "test", liveSyncBytes(data))
	if err != nil {
		t.Fatal(err)
	}
	if got := liveSyncReadFile(t, filepath.Join(dir, next.Manifest.Files[0].Storage)); !bytes.Equal(got, data) {
		t.Fatalf("appended storage has %d bytes, want %d", len(got), len(data))
	}
}

// liveSyncCancellingSource cancels the sync from inside its first read.
type liveSyncCancellingSource struct{ cancel context.CancelFunc }

func (s liveSyncCancellingSource) Read(_ context.Context, _ string, _ uint64, length uint64) ([]byte, error) {
	s.cancel()
	return make([]byte, length), nil
}

func TestLiveSyncMaterializeCancellationBetweenChunks(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	old := liveSyncWhole(t, dir, []byte("published"), nil)
	slot := &core.ProjectMemorySyncSlot{}
	guard, turn, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the slot did not start a turn")
	}
	token, cancel := context.WithCancel(turn)
	defer cancel()
	data := make([]byte, chunk+1)
	request := liveSyncAnswer(core.SyncFileDeltaWhole{Len: uint64(len(data)), Sha256: liveSyncDigest(data)}, core.SyncTypeWholeFile)
	finished := make(chan error, 1)
	go func() {
		_, err := materializeGeneration(token, dir, &old.Manifest, request, "test", liveSyncCancellingSource{cancel: cancel})
		finished <- err
	}()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("a cancelled transfer succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("transfer cancellation should finish promptly")
	}
	guard.Release()
	if again, _, ok := slot.StartTurn(); !ok {
		t.Fatal("the slot was not released")
	} else {
		again.Release()
	}
	if got := liveSyncBuildDirs(t, dir); got != 1 {
		t.Fatalf("%d build directories, want 1", got)
	}
	if got := liveSyncReadFile(t, filepath.Join(dir, old.Manifest.Files[0].Storage)); !bytes.Equal(got, []byte("published")) {
		t.Fatalf("published storage %q", got)
	}
}

// liveSyncFailingSource fails every read past the first chunk.
type liveSyncFailingSource struct{}

func (liveSyncFailingSource) Read(_ context.Context, _ string, offset uint64, length uint64) ([]byte, error) {
	if offset > 0 {
		return nil, errors.New("injected disconnect")
	}
	return make([]byte, length), nil
}

func TestLiveSyncFailedTransferCleansBuild(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	old := liveSyncWhole(t, dir, []byte("published"), nil)
	request := liveSyncAnswer(core.SyncFileDeltaWhole{Len: chunk + 1, Sha256: liveSyncDigest(make([]byte, chunk+1))}, core.SyncTypeWholeFile)
	if _, err := materializeGeneration(context.Background(), dir, &old.Manifest, request, "test", liveSyncFailingSource{}); err == nil {
		t.Fatal("a failed transfer succeeded")
	}
	if got := liveSyncBuildDirs(t, dir); got != 1 {
		t.Fatalf("%d build directories, want 1", got)
	}
	if got := liveSyncReadFile(t, filepath.Join(dir, old.Manifest.Files[0].Storage)); !bytes.Equal(got, []byte("published")) {
		t.Fatalf("published storage %q", got)
	}
}

func TestLiveSyncMaterializeRecoversUnpublishedTail(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	old := liveSyncWhole(t, dir, []byte("start"), nil)
	path := filepath.Join(dir, old.Manifest.Files[0].Storage)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("unpublished"); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := openPublishedFile(context.Background(), dir, &old.Manifest.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(prefix, []byte("start")) {
		t.Fatalf("published prefix %q", prefix)
	}
	delta := liveSyncAnswer(core.SyncFileDeltaAppend{From: 5, To: 9, RangeSha256: liveSyncDigest([]byte(" new"))}, core.SyncTypeAppendLog)
	if _, err := materializeGeneration(context.Background(), dir, &old.Manifest, delta, "test", liveSyncBytes("start new")); err != nil {
		t.Fatal(err)
	}
	if got := liveSyncReadFile(t, path); !bytes.Equal(got, []byte("start new")) {
		t.Fatalf("recovered log %q", got)
	}
}

// liveSyncSqlite opens one SQLite connection, so every statement sees the same
// database file state.
func liveSyncSqlite(t *testing.T, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { database.Close() })
	return database
}

func liveSyncSqliteValue(t *testing.T, path string) string {
	t.Helper()
	database := liveSyncSqlite(t, path)
	var value string
	if err := database.QueryRow("SELECT value FROM items").Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func liveSyncPageDigests(data []byte, size int) []string {
	var digests []string
	for start := 0; start < len(data); start += size {
		digests = append(digests, liveSyncDigest(data[start:min(start+size, len(data))]))
	}
	return digests
}

func TestLiveSyncSqlitePageSizeChangeRebuildsBase(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	db := filepath.Join(dir, "source.db")
	conn := liveSyncSqlite(t, db)
	if _, err := conn.Exec("PRAGMA page_size=4096; CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('before');"); err != nil {
		t.Fatal(err)
	}
	original := liveSyncReadFile(t, db)
	pagesFor := func(content []byte, size uint32, changed []uint32) *PrepareSyncAnswer {
		return liveSyncAnswer(core.SyncFileDeltaPages{PageSize: size, PageCount: uint32(len(content)) / size, Changed: changed}, core.SyncTypeSqlitePages)
	}
	var all []uint32
	for page := uint32(0); page < uint32(len(original))/4096; page++ {
		all = append(all, page)
	}
	first, err := materializeGeneration(context.Background(), dir, nil, pagesFor(original, 4096, all), "test", liveSyncBytes(original))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("PRAGMA page_size=32768; VACUUM; UPDATE items SET value='after';"); err != nil {
		t.Fatal(err)
	}
	rebuilt := liveSyncReadFile(t, db)
	count := uint32(len(rebuilt)) / 32768
	if _, err := materializeGeneration(context.Background(), dir, &first.Manifest, pagesFor(rebuilt, 32768, nil), "test", liveSyncBytes(rebuilt)); err == nil {
		t.Fatal("a page size change without all pages was accepted")
	}
	var reversed []uint32
	for page := count; page > 0; page-- {
		reversed = append(reversed, page-1)
	}
	next, err := materializeGeneration(context.Background(), dir, &first.Manifest, pagesFor(rebuilt, 32768, reversed), "test", liveSyncBytes(rebuilt))
	if err != nil {
		t.Fatal(err)
	}
	file := next.Manifest.Files[0]
	if len(file.Patches) != 0 {
		t.Fatalf("patches after a rebuild: %d", len(file.Patches))
	}
	if want := liveSyncPageDigests(rebuilt, 32768); !slices.Equal(file.PageHashes, want) {
		t.Fatalf("page hashes %v, want %v", file.PageHashes, want)
	}
	if value := liveSyncSqliteValue(t, filepath.Join(dir, file.Storage)); value != "after" {
		t.Fatalf("value %q", value)
	}
}

func TestLiveSyncMaterializeSqlitePages(t *testing.T) {
	dir := liveSyncMirrorDir(t)
	db := filepath.Join(dir, "source.db")
	conn := liveSyncSqlite(t, db)
	if _, err := conn.Exec("CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('first'); CREATE TABLE pad(value BLOB); INSERT INTO pad VALUES (zeroblob(100000));"); err != nil {
		t.Fatal(err)
	}
	data := liveSyncReadFile(t, db)
	pageSize := uint32(binary.BigEndian.Uint16(data[16:18]))
	count := uint32(len(data)) / pageSize
	delta := func(changed []uint32) *PrepareSyncAnswer {
		return liveSyncAnswer(core.SyncFileDeltaPages{PageSize: pageSize, PageCount: count, Changed: changed}, core.SyncTypeSqlitePages)
	}
	allPages := func() []uint32 {
		var pages []uint32
		for page := uint32(0); page < count; page++ {
			pages = append(pages, page)
		}
		return pages
	}
	differing := func(before []byte, after []byte) []uint32 {
		var pages []uint32
		for page := uint32(0); page < count; page++ {
			i := int(page) * int(pageSize)
			if !bytes.Equal(before[i:i+int(pageSize)], after[i:i+int(pageSize)]) {
				pages = append(pages, page)
			}
		}
		return pages
	}
	first, err := materializeGeneration(context.Background(), dir, nil, delta(allPages()), "test", liveSyncBytes(data))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("UPDATE items SET value='second'"); err != nil {
		t.Fatal(err)
	}
	updated := liveSyncReadFile(t, db)
	second, err := materializeGeneration(context.Background(), dir, &first.Manifest, delta(differing(data, updated)), "test", liveSyncBytes(updated))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Manifest.Files[0].Patches) == 0 {
		t.Fatal("the second generation has no patch")
	}
	patch := second.Manifest.Files[0].Patches[0]
	info, err := os.Stat(filepath.Join(dir, patch.Storage))
	if err != nil {
		t.Fatal(err)
	}
	if want := patch.DataOffset + uint64(len(patch.Pages))*uint64(pageSize); uint64(info.Size()) != want {
		t.Fatalf("patch size %d, want %d", info.Size(), want)
	}
	secondBytes := liveSyncReadFile(t, db)
	if _, err := conn.Exec("UPDATE items SET value='third'"); err != nil {
		t.Fatal(err)
	}
	thirdBytes := liveSyncReadFile(t, db)
	third, err := materializeGeneration(context.Background(), dir, &second.Manifest, delta(differing(secondBytes, thirdBytes)), "test", liveSyncBytes(thirdBytes))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(third.Manifest.Files[0].Patches); got != 2 {
		t.Fatalf("third generation has %d patches, want 2", got)
	}
	if want := liveSyncPageDigests(thirdBytes, int(pageSize)); !slices.Equal(third.Manifest.Files[0].PageHashes, want) {
		t.Fatalf("page hashes %v, want %v", third.Manifest.Files[0].PageHashes, want)
	}
	fourth, err := materializeGeneration(context.Background(), dir, &third.Manifest, delta(allPages()), "test", liveSyncBytes(thirdBytes))
	if err != nil {
		t.Fatal(err)
	}
	if len(fourth.Manifest.Files[0].Patches) != 0 {
		t.Fatal("patches should compact when larger than the base")
	}
	cases := []struct {
		generation BuiltGeneration
		expected   string
		content    []byte
	}{
		{first, "first", data},
		{second, "second", secondBytes},
		{third, "third", thirdBytes},
		{fourth, "third", thirdBytes},
	}
	for number, c := range cases {
		input, err := openPublishedFile(context.Background(), dir, &c.generation.Manifest.Files[0])
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(input)
		input.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, c.content) {
			t.Fatalf("generation %d content differs", number)
		}
		copyPath := filepath.Join(dir, "query-"+string(rune('0'+number))+".db")
		if err := os.WriteFile(copyPath, got, 0o600); err != nil {
			t.Fatal(err)
		}
		if value := liveSyncSqliteValue(t, copyPath); value != c.expected {
			t.Fatalf("generation %d value %q, want %q", number, value, c.expected)
		}
	}
}
