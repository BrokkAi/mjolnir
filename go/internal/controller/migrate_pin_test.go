// Port of the `test_roles` and `tests` modules (both `#[cfg(all(test, unix))]`)
// of mj-controller/src/migrate/pin.rs.

//go:build unix

package controller

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Separate-process roles for tests: the test binary re-runs itself as a pin
// helper or a database writer. The kernel isolates POSIX locks per process,
// which is exactly what these tests need.
const (
	pinTestRole = "MJ_MIGRATE_TEST_ROLE"
	pinTestDB   = "MJ_MIGRATE_TEST_DB"
	pinTestDir  = "MJ_MIGRATE_TEST_DIR"
	// pinTestChild is the Go name of Rust's
	// `migrate::pin::test_roles::child_role_entry`.
	pinTestChild = "TestMigratePinTestRolesChildRoleEntry"
)

func pinTestCommand(role string, db string, dir string) *exec.Cmd {
	executable, err := os.Executable()
	if err != nil {
		panic(err)
	}
	command := exec.Command(executable, "-test.run", "^"+pinTestChild+"$", "-test.v")
	command.Env = append(os.Environ(),
		targets.IsolatedTestChildEnv+"=1",
		pinTestRole+"="+role,
		pinTestDB+"="+db,
		pinTestDir+"="+dir,
	)
	return command
}

func pinTestPinCommand(db string) *exec.Cmd {
	return pinTestCommand("pin", db, filepath.Dir(db))
}

func pinTestRow(id int64, length int) []byte {
	state := uint64(id)*0x9E3779B97F4A7C15 | 1
	row := make([]byte, length)
	for i := range row {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		row[i] = byte(state >> 24)
	}
	return row
}

func pinTestTouch(dir string, name string) {
	if err := os.WriteFile(filepath.Join(dir, name), []byte("1"), 0o666); err != nil {
		panic(err)
	}
}

func pinTestWaitFor(dir string, name string) {
	limit := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return
		}
		if !time.Now().Before(limit) {
			panic(fmt.Sprintf("timed out waiting for %s", name))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pinTestMust(err error) {
	if err != nil {
		panic(err)
	}
}

// Not a test: the entry point of the child processes. Without a role it
// returns at once.
func TestMigratePinTestRolesChildRoleEntry(t *testing.T) {
	role, ok := os.LookupEnv(pinTestRole)
	if !ok {
		return
	}
	db := os.Getenv(pinTestDB)
	dir := os.Getenv(pinTestDir)
	switch role {
	case "pin":
		pinTestMust(RunPinHelper(db, bufio.NewReader(os.Stdin), os.Stdout))
	case "writer":
		connection, err := sqlitedb.Open(db)
		pinTestMust(err)
		_, err = connection.Exec("PRAGMA busy_timeout = 5000")
		pinTestMust(err)
		_, err = connection.Exec("PRAGMA wal_autocheckpoint=0; PRAGMA synchronous=NORMAL;")
		pinTestMust(err)
		// An idle reader keeps the pin helper's TRUNCATE from resetting the WAL.
		reader, err := sqlitedb.Open(db)
		pinTestMust(err)
		_, err = reader.Exec("BEGIN; SELECT count(*) FROM scratch;")
		pinTestMust(err)
		next := int64(0)
		insert := func(count int64) {
			tx, err := connection.Begin()
			pinTestMust(err)
			for range count {
				_, err := tx.Exec("INSERT INTO scratch(id, v) VALUES (?1, ?2)", next, pinTestRow(next, 4096))
				pinTestMust(err)
				next++
			}
			pinTestMust(tx.Commit())
		}
		for {
			info, err := os.Stat(WalPath(db))
			if err == nil && info.Size() >= 2_400_000 {
				break
			}
			insert(50)
		}
		pinTestTouch(dir, "ready")
		pinTestWaitFor(dir, "go")
		_, err = reader.Exec("COMMIT")
		pinTestMust(err)
		limit := time.Now().Add(60 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
				break
			}
			if !time.Now().Before(limit) {
				panic("writer was never told to stop")
			}
			insert(25)
			var busy, log, backfilled int64
			pinTestMust(connection.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &backfilled))
			if backfilled > 0 {
				pinTestTouch(dir, "checkpointed")
			}
		}
		pinTestMust(os.WriteFile(filepath.Join(dir, "result"), []byte(strconv.FormatInt(next, 10)), 0o666))
		pinTestMust(reader.Close())
		pinTestMust(connection.Close())
	default:
		panic(fmt.Sprintf("unknown test role %s", role))
	}
	os.Exit(0)
}

// pinTestKillOnDrop kills and reaps the child if the test ends first, so a
// failed assertion never leaves it running with the test's pipes open.
func pinTestKillOnDrop(t *testing.T, command *exec.Cmd) {
	t.Helper()
	t.Cleanup(func() {
		if command.Process != nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
}

func pinTestWaitForFile(t *testing.T, dir string, name string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPinnedWalAndATornBaseCopiedAcrossProcessesRecoverExactState(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	copyDir := filepath.Join(root, "copy")
	requireNoError(t, os.MkdirAll(source, 0o777))
	requireNoError(t, os.MkdirAll(copyDir, 0o777))
	db := filepath.Join(source, "mj.sqlite3")
	session := store.TestSession("one", "bundle")
	requireNoError(t, store.SaveSessionTo(db, &session))
	setup, err := sqlitedb.Open(db)
	requireNoError(t, err)
	var mode string
	requireNoError(t, setup.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal mode = %q, want wal", mode)
	}
	_, err = setup.Exec("CREATE TABLE scratch(id INTEGER PRIMARY KEY, v BLOB NOT NULL)")
	requireNoError(t, err)
	requireNoError(t, setup.Close())

	// A live writer process builds a WAL of more than 2 MiB.
	writer := pinTestCommand("writer", db, source)
	requireNoError(t, writer.Start())
	pinTestKillOnDrop(t, writer)
	pinTestWaitForFile(t, source, "ready")
	ctx := context.Background()
	pin, err := PinHandleSpawn(ctx, pinTestPinCommand(db))
	requireNoError(t, err)
	if pin.UserVersion() != store.StoreSchemaVersion() {
		t.Fatalf("user version = %d, want %d", pin.UserVersion(), store.StoreSchemaVersion())
	}
	initial, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if !initial.Exists || initial.Size <= 2*1024*1024 {
		t.Fatalf("%+v", initial)
	}

	// Raw-copy the first half of the database, let the writer backfill
	// pages and keep writing, then copy the rest: a torn base.
	input, err := os.Open(db)
	requireNoError(t, err)
	before, err := os.ReadFile(db)
	requireNoError(t, err)
	half := len(before) / 2
	output, err := os.Create(filepath.Join(copyDir, "mj.sqlite3"))
	requireNoError(t, err)
	firstHalf := make([]byte, half)
	_, err = io.ReadFull(input, firstHalf)
	requireNoError(t, err)
	_, err = output.Write(firstHalf)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(source, "go"), []byte("1"), 0o666))
	pinTestWaitForFile(t, source, "checkpointed")
	after, err := os.ReadFile(db)
	requireNoError(t, err)
	if bytes.Equal(before, after) {
		t.Fatal("the writer must have changed the database file under the copy")
	}
	_, err = input.Seek(int64(half), io.SeekStart)
	requireNoError(t, err)
	rest, err := io.ReadAll(input)
	requireNoError(t, err)
	_, err = output.Write(rest)
	requireNoError(t, err)
	requireNoError(t, output.Sync())
	requireNoError(t, output.Close())
	requireNoError(t, input.Close())

	requireNoError(t, os.WriteFile(filepath.Join(source, "stop"), []byte("1"), 0o666))
	requireNoError(t, writer.Wait())
	resultText, err := os.ReadFile(filepath.Join(source, "result"))
	requireNoError(t, err)
	total, err := strconv.ParseInt(string(resultText), 10, 64)
	requireNoError(t, err)

	// The fence, written by this process while the pin helper holds its mark.
	fence := store.StoreFenceRecord{
		Destination:   "b",
		FencedAt:      "now",
		FencedHost:    "a",
		FencedDataDir: source,
		Note:          nil,
	}
	requireNoError(t, store.SetStoreFenceFile(db, &fence))
	requireNoError(t, pin.EnsureAlive())
	current, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if !initial.IsValidContinuation(&current) {
		t.Fatalf("%+v %+v", initial, current)
	}
	if current.Size < initial.Size {
		t.Fatalf("the WAL shrank from %d to %d", initial.Size, current.Size)
	}

	// Only the complete WAL goes with the torn base, never the -shm.
	copied := filepath.Join(copyDir, "mj.sqlite3")
	wal, err := os.ReadFile(WalPath(db))
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(WalPath(copied), wal, 0o666))
	requireNoError(t, pin.Release(ctx))
	if _, err := os.Stat(filepath.Join(copyDir, "mj.sqlite3-shm")); err == nil {
		t.Fatal("the -shm file was copied")
	}

	recovered, err := sqlitedb.Open(copied)
	requireNoError(t, err)
	defer recovered.Close()
	var count, size int64
	requireNoError(t, recovered.QueryRow("SELECT count(*), sum(length(v)) FROM scratch").Scan(&count, &size))
	if count != total || size != total*4096 {
		t.Fatalf("(count, bytes) = (%d, %d), want (%d, %d)", count, size, total, total*4096)
	}
	var sample []byte
	requireNoError(t, recovered.QueryRow("SELECT v FROM scratch WHERE id = ?1", total/2).Scan(&sample))
	if !bytes.Equal(sample, pinTestRow(total/2, 4096)) {
		t.Fatal("the sampled row differs from what the writer wrote")
	}
	recoveredFence, err := store.ReadStoreFence(recovered)
	requireNoError(t, err)
	if recoveredFence == nil || *recoveredFence != fence {
		t.Fatalf("fence = %+v, want %+v", recoveredFence, fence)
	}
	var check string
	requireNoError(t, recovered.QueryRow("PRAGMA integrity_check").Scan(&check))
	if check != "ok" {
		t.Fatalf("integrity check = %q", check)
	}
}

func TestAKilledPinHelperIsReportedAsLost(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "db.sqlite3")
	setup, err := sqlitedb.Open(db)
	requireNoError(t, err)
	_, err = setup.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(a); INSERT INTO t VALUES (1);")
	requireNoError(t, err)
	requireNoError(t, setup.Close())
	ctx := context.Background()
	pin, err := PinHandleSpawn(ctx, pinTestPinCommand(db))
	requireNoError(t, err)
	requireNoError(t, pin.EnsureAlive())
	_, err = pin.child.Terminate(ctx)
	requireNoError(t, err)
	lost := pin.EnsureAlive()
	if lost == nil || !strings.Contains(lost.Error(), "pin was lost") {
		t.Fatalf("error = %v", lost)
	}
	if err := pin.Release(ctx); err == nil {
		t.Fatal("releasing a lost pin succeeded")
	}
}

func TestAResetWalIsNotAContinuationOfThePinnedOne(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "db.sqlite3")
	absent, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if absent.Exists {
		t.Fatal("a WAL exists before the database does")
	}
	connection, err := sqlitedb.Open(db)
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE t(a BLOB);
                 INSERT INTO t VALUES (zeroblob(5000));`)
	requireNoError(t, err)
	pinned, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if pinned.Size < 32 {
		t.Fatalf("the WAL is %d bytes", pinned.Size)
	}
	// A WAL absent or empty at pin time may gain its first valid header.
	if !absent.IsValidContinuation(&pinned) {
		t.Fatal("a first WAL header was refused")
	}
	_, err = connection.Exec("INSERT INTO t VALUES (zeroblob(5000));")
	requireNoError(t, err)
	grown, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if !pinned.IsValidContinuation(&grown) {
		t.Fatal("a grown WAL was refused")
	}
	// Reset and rewritten: same inode, new salts.
	var busy, log, checkpointed int64
	requireNoError(t, connection.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed))
	truncated, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if pinned.IsValidContinuation(&truncated) {
		t.Fatal("a truncated WAL was accepted")
	}
	_, err = connection.Exec("INSERT INTO t VALUES (zeroblob(5000));")
	requireNoError(t, err)
	rewritten, err := WalIdentityInspect(db)
	requireNoError(t, err)
	if rewritten.Inode == nil || pinned.Inode == nil || *rewritten.Inode != *pinned.Inode {
		t.Fatalf("inodes %v and %v differ", rewritten.Inode, pinned.Inode)
	}
	if rewritten.Header == nil || pinned.Header == nil || *rewritten.Header == *pinned.Header {
		t.Fatalf("headers %v and %v are the same", rewritten.Header, pinned.Header)
	}
	if pinned.IsValidContinuation(&rewritten) {
		t.Fatal("a rewritten WAL was accepted")
	}
	if pinned.IsValidContinuation(&absent) {
		t.Fatal("an absent WAL was accepted")
	}
}
