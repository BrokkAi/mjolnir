// Port of the tests in mj-checkpoint/src/live_sync.rs that run on every
// platform.

package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func liveSyncSHA(data string) string {
	sum := sha256.Sum256([]byte(data))
	return core.LowerHex(sum[:])
}

func TestLiveSyncTrimsPartialZstdFrame(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "log.zstd")
	// libzstd's encode_all, which Rust builds the frames with, writes no
	// content checksum; with klauspost's default checksum the cut would take
	// only checksum bytes and never reach a block.
	encoder := checkpointMust(zstd.NewWriter(nil, zstd.WithEncoderCRC(false)))(t)
	defer encoder.Close()
	first := encoder.EncodeAll([]byte("first\n"), nil)
	second := encoder.EncodeAll([]byte("second\n"), nil)
	contents := append(append([]byte{}, first...), second[:len(second)-2]...)
	checkpointNoError(t, os.WriteFile(path, contents, 0o644))
	checkpointNoError(t, TrimCompressedAppendLog(path))
	if got := checkpointReadFile(t, path); !bytes.Equal(got, first) {
		t.Fatalf("trimmed to %d bytes, want the first frame of %d", len(got), len(first))
	}
}

// zstdRunFrame is a single-segment frame of size bytes of "x" in run-length
// blocks, a few KiB on disk however large the window it asks for.
func zstdRunFrame(size uint32) []byte {
	frame := []byte{0x28, 0xB5, 0x2F, 0xFD, 0xA0, byte(size), byte(size >> 8), byte(size >> 16), byte(size >> 24)}
	for left := size; left > 0; {
		block := min(left, zstdBlockMaximum)
		left -= block
		header := block<<3 | 1<<1
		if left == 0 {
			header |= 1
		}
		frame = append(frame, byte(header), byte(header>>8), byte(header>>16), 'x')
	}
	return frame
}

// libzstd's streaming decoder, which Rust trims with, refuses a window of
// more than (1 << 27) + 1 bytes (a single-segment frame's window is its
// size), so a log's frame beyond that is cut as a partial frame, and one at
// the limit is kept.
func TestLiveSyncTrimsFramesBeyondTheStreamingWindowLimit(t *testing.T) {
	t.Parallel()
	encoder := checkpointMust(zstd.NewWriter(nil, zstd.WithEncoderCRC(false)))(t)
	defer encoder.Close()
	first := encoder.EncodeAll([]byte("first\n"), nil)
	for _, test := range []struct {
		name string
		size uint32
		kept bool
	}{
		{"at the limit", 1<<27 + 1, true},
		{"over the limit", 1<<27 + 2, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "log.zstd")
			large := zstdRunFrame(test.size)
			checkpointNoError(t, os.WriteFile(path, append(append([]byte{}, first...), large...), 0o644))
			checkpointNoError(t, TrimCompressedAppendLog(path))
			want := first
			if test.kept {
				want = append(append([]byte{}, first...), large...)
			}
			if got := checkpointReadFile(t, path); !bytes.Equal(got, want) {
				t.Fatalf("trimmed to %d bytes, want %d", len(got), len(want))
			}
		})
	}
}

// ReplaceWhole stages a destination with no directory part in the current
// directory, as Rust's NamedTempFile::new_in("") does, not in $TMPDIR, which
// can be another filesystem; a $TMPDIR that does not exist shows the
// difference.
func TestReplaceWholeStagesABareDestinationInTheCurrentDirectory(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	checkpointNoError(t, os.WriteFile(source, []byte("snapshot"), 0o644))
	t.Chdir(dir)
	t.Setenv("TMPDIR", filepath.Join(dir, "missing"))
	checkpointNoError(t, ReplaceWhole(source, "destination"))
	if got := checkpointReadFile(t, filepath.Join(dir, "destination")); string(got) != "snapshot" {
		t.Fatalf("destination holds %q", got)
	}
}

func TestLiveSyncSqliteDirectHoldsSnapshotDuringWalCommit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := filepath.Join(dir, "live.db")
	connection := openTestDatabase(t, db)
	defer connection.Close()
	execTestDatabase(t, connection, "PRAGMA journal_mode=WAL")
	execTestDatabase(t, connection, "PRAGMA wal_autocheckpoint=0")
	execTestDatabase(t, connection, "CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('before');")
	base := filepath.Join(dir, "base")
	first := checkpointMust(PrepareSqliteDirect("db", db, base, nil))(t)
	firstPages, ok := first.File.Delta.(core.SyncFileDeltaPages)
	if !ok {
		t.Fatalf("expected pages, got %#v", first.File.Delta)
	}
	pageSize := firstPages.PageSize
	baseBytes := checkpointReadFile(t, base)
	hashes := []string{}
	for offset := 0; offset+int(pageSize) <= len(baseBytes); offset += int(pageSize) {
		sum := sha256.Sum256(baseBytes[offset : offset+int(pageSize)])
		hashes = append(hashes, core.LowerHex(sum[:]))
	}
	known := core.KnownFile{
		Path:     "db",
		SyncType: core.SyncTypeSqlitePages,
		Inode:    nil,
		State:    core.KnownFileStatePages{PageSize: pageSize, PageHashes: hashes},
	}
	execTestDatabase(t, connection, "INSERT INTO t VALUES ('middle')")
	expected := filepath.Join(dir, "expected")
	checkpointMust(PrepareSqliteDirect("db", db, expected, nil))(t)
	// A writer commits to the WAL after the capture holds its snapshot and
	// before it reads a page.
	proceed := make(chan struct{})
	committed := make(chan error, 1)
	writerDB, err := sql.Open("sqlite", core.SQLiteFileURI(db, "_pragma=busy_timeout(5000)"))
	checkpointNoError(t, err)
	defer writerDB.Close()
	go func() {
		<-proceed
		_, err := writerDB.Exec("INSERT INTO t VALUES ('after')")
		committed <- err
	}()
	actual := filepath.Join(dir, "actual")
	var writeErr error
	prepared := checkpointMust(prepareSqliteDirectWithSnapshot("db", db, actual, &known, func() {
		proceed <- struct{}{}
		writeErr = <-committed
	}))(t)
	checkpointNoError(t, writeErr)
	pages, ok := prepared.File.Delta.(core.SyncFileDeltaPages)
	if !ok {
		t.Fatalf("expected pages, got %#v", prepared.File.Delta)
	}
	checkpointNoError(t, ApplyPages(base, actual, pages.PageSize, pages.PageCount, pages.Changed))
	if !bytes.Equal(checkpointReadFile(t, expected), checkpointReadFile(t, base)) {
		t.Fatal("the pages captured during a WAL commit are not the pages before it")
	}
	var count int64
	checkpointNoError(t, connection.QueryRow("SELECT count(*) FROM t").Scan(&count))
	if count != 3 {
		t.Fatalf("%d rows, want 3", count)
	}
}

func TestLiveSyncSqlitePageDeltaReconstructsALiveWalSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	data := filepath.Join(home, ".data/opencode")
	checkpointMkdirAll(t, data)
	db := filepath.Join(data, "opencode.db")
	live := openTestDatabase(t, db)
	defer live.Close()
	execTestDatabase(t, live, "PRAGMA journal_mode=WAL")
	execTestDatabase(t, live, "PRAGMA wal_autocheckpoint=0")
	execTestDatabase(t, live, "CREATE TABLE session (value TEXT); INSERT INTO session VALUES ('first');")
	firstDir := filepath.Join(dir, "first")
	checkpointMkdirAll(t, firstDir)
	first := checkpointMust(CollectNativeSyncArtifacts(core.HarnessKindOpenCode, home, "s", false, firstDir))(t)[0]
	baseSource, ok := first.Artifact.Data.(core.NativeArtifactDataFile)
	if !ok {
		t.Fatal("expected staged DB")
	}
	base := filepath.Join(dir, "base.db")
	checkpointNoError(t, os.WriteFile(base, checkpointReadFile(t, string(baseSource)), 0o644))
	baseBytes := checkpointReadFile(t, base)
	raw := uint32(baseBytes[16])<<8 | uint32(baseBytes[17])
	pageSize := raw
	if raw == 1 {
		pageSize = 65536
	}
	hashes := []string{}
	for offset := 0; offset+int(pageSize) <= len(baseBytes); offset += int(pageSize) {
		sum := sha256.Sum256(baseBytes[offset : offset+int(pageSize)])
		hashes = append(hashes, core.LowerHex(sum[:]))
	}
	known := core.KnownFile{
		Path:     "native/db",
		SyncType: core.SyncTypeSqlitePages,
		Inode:    nil,
		State:    core.KnownFileStatePages{PageSize: pageSize, PageHashes: hashes},
	}
	execTestDatabase(t, live, "INSERT INTO session VALUES ('second')")
	// A second connection holds a write transaction open, uncommitted, while
	// the snapshot is taken. Rust runs it on a thread that waits to commit;
	// the connection is the same, so the test holds it from this goroutine.
	writer := openTestDatabase(t, db)
	defer writer.Close()
	execTestDatabase(t, writer, "BEGIN IMMEDIATE; INSERT INTO session VALUES ('uncommitted');")
	secondDir := filepath.Join(dir, "second")
	checkpointMkdirAll(t, secondDir)
	second := checkpointMust(CollectNativeSyncArtifacts(core.HarnessKindOpenCode, home, "s", false, secondDir))(t)[0]
	execTestDatabase(t, writer, "COMMIT;")
	sourceFile, ok := second.Artifact.Data.(core.NativeArtifactDataFile)
	if !ok {
		t.Fatal("expected staged DB")
	}
	source := string(sourceFile)
	delta := filepath.Join(dir, "delta")
	prepared := checkpointMust(PrepareFile("native/db", source, delta, core.SyncTypeSqlitePages, &known))(t)
	pages, ok := prepared.File.Delta.(core.SyncFileDeltaPages)
	if !ok {
		t.Fatalf("expected pages, got %#v", prepared.File.Delta)
	}
	expected := checkpointReadFile(t, source)
	expectedCount := 0
	for index := 0; (index+1)*int(pages.PageSize) <= len(expected); index++ {
		page := expected[index*int(pages.PageSize) : (index+1)*int(pages.PageSize)]
		if (index+1)*int(pages.PageSize) > len(baseBytes) ||
			!bytes.Equal(baseBytes[index*int(pages.PageSize):(index+1)*int(pages.PageSize)], page) {
			expectedCount++
		}
	}
	if len(pages.Changed) != expectedCount {
		t.Fatalf("%d changed pages, want %d", len(pages.Changed), expectedCount)
	}
	checkpointNoError(t, ApplyPages(base, delta, pages.PageSize, pages.PageCount, pages.Changed))
	if !bytes.Equal(checkpointReadFile(t, base), expected) {
		t.Fatal("the base does not equal the live snapshot after applying the pages")
	}
	restored := openTestDatabase(t, base)
	defer restored.Close()
	var count int64
	checkpointNoError(t, restored.QueryRow("SELECT count(*) FROM session").Scan(&count))
	if count != 2 {
		t.Fatalf("%d sessions", count)
	}
}

// countedReader counts the bytes read from the file under it.
type countedReader struct {
	inner *bytes.Reader
	bytes int
}

func (c *countedReader) Read(data []byte) (int, error) {
	count, err := c.inner.Read(data)
	c.bytes += count
	return count, err
}

func (c *countedReader) Seek(offset int64, whence int) (int64, error) {
	return c.inner.Seek(offset, whence)
}

var _ io.ReadSeeker = (*countedReader)(nil)

func TestLiveSyncLargeAppendReadsOnlyTailAndNewBytes(t *testing.T) {
	t.Parallel()
	from := 8 * 1024 * 1024
	data := bytes.Repeat([]byte{'a'}, from)
	data = append(data, "new bytes"...)
	sum := sha256.Sum256(data[from-int(AppendRewriteWindow) : from])
	tail := core.LowerHex(sum[:])
	input := &countedReader{inner: bytes.NewReader(data)}
	delta, err := appendDelta(input, uint64(from), uint64(from+9), tail)
	checkpointNoError(t, err)
	if _, ok := delta.(core.SyncFileDeltaAppend); !ok {
		t.Fatalf("delta %#v", delta)
	}
	if input.bytes != int(AppendRewriteWindow)+9 {
		t.Fatalf("read %d bytes, want %d", input.bytes, int(AppendRewriteWindow)+9)
	}
}

// A write between backup batches would restart SQLite's incremental
// backup. The live-sync copy holds one read snapshot instead, so it reports
// steady progress, finishes, and copies the database as of its start
// (#1870).
func TestSqliteCopyHoldsOneSnapshotWhileAnotherConnectionWrites(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.db")
	writer, err := sql.Open("sqlite", core.SQLiteFileURI(source, "_pragma=busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec("PRAGMA journal_mode = WAL; PRAGMA page_size = 4096; CREATE TABLE t (n INTEGER, body BLOB)"); err != nil {
		t.Fatal(err)
	}
	// About 640 pages: ten batches of 64.
	for n := 0; n < 640; n++ {
		if _, err := writer.Exec("INSERT INTO t VALUES (?, zeroblob(3500))", n); err != nil {
			t.Fatal(err)
		}
	}
	reports, writes := 0, 0
	progress := func() {
		reports++
		// A write after every batch: without the snapshot each one restarts
		// the backup, which never reaches the end.
		if _, err := writer.Exec("INSERT INTO t VALUES (-1, zeroblob(3500))"); err != nil {
			t.Error(err)
		}
		writes++
	}
	destination := filepath.Join(dir, "copy.db")
	if err := sqliteCopyIntoContext(t.Context(), progress, source, destination, "test", func(*sql.Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if writes < 5 || reports > 20 {
		t.Fatalf("%d writes during the copy, %d progress reports", writes, reports)
	}
	copied, err := sql.Open("sqlite", core.SQLiteFileURI(destination, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	var count int
	if err := copied.QueryRow("SELECT count(*) FROM t").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 640 {
		t.Fatalf("copy has %d rows, want the 640 of its snapshot", count)
	}
}

func TestLiveSyncAttachmentArchiveProgressAndCancellation(t *testing.T) {
	root := t.TempDir()
	store := core.AttachmentStoreWorker(root)
	data := bytes.Repeat([]byte("attachment-data"), 150000)
	ref, err := core.NewFileAttachmentRef(data, "sample.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InstallFile(&ref, data); err != nil {
		t.Fatal(err)
	}
	calls := 0
	artifacts, _, err := CollectCheckpointSupplementalArtifactsContext(context.Background(), func() { calls++ }, root, t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 || calls < 2 {
		t.Fatalf("artifacts=%d progress=%d", len(artifacts), calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls = 0
	_, _, err = CollectCheckpointSupplementalArtifactsContext(ctx, func() {
		calls++
		if calls == 2 {
			cancel()
		}
	}, root, t.TempDir(), t.TempDir(), nil)
	if !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("cancellation: %v, progress %d", err, calls)
	}
}

func TestLiveSyncOpenCodeVacuumProgressAndCancellation(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.db")
	db := openTestDatabase(t, source)
	execTestDatabase(t, db, "CREATE TABLE session (data BLOB); WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 128) INSERT INTO session SELECT zeroblob(1048576) FROM n")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "vacuum.db")
	var calls atomic.Int32
	if err := vacuumOpenCodeSnapshot(context.Background(), func() { calls.Add(1) }, source, target); err != nil {
		t.Fatal(err)
	}
	if calls.Load() == 0 {
		t.Fatal("vacuum reported no output progress")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls.Store(0)
	cancelledPath := filepath.Join(dir, "cancelled.db")
	err := vacuumOpenCodeSnapshot(ctx, func() { calls.Add(1); cancel() }, source, cancelledPath)
	if !errors.Is(err, context.Canceled) || calls.Load() == 0 {
		t.Fatalf("vacuum cancellation: %v, progress %d", err, calls.Load())
	}
	if _, err := os.Stat(cancelledPath); !os.IsNotExist(err) {
		t.Fatalf("cancelled vacuum left output: %v", err)
	}
}
