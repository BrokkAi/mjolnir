// The fixtures of mj-controller/src/migrate/transfer/tests.rs: a source and a
// destination host in one temporary directory, two ends of a 64 KiB pipe, and
// the source's side of the cutover. Integration tests of the transfer engine
// over small in-process pipes; the database pins are real helper processes
// (the test binary re-run), because the pin only works across processes.

//go:build unix

package controller

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// boundedPipe is one direction of tokio's `DuplexStream`: a buffer of at most
// `limit` bytes. A write that does not fit waits for the reader, which is
// what deadlocks a sender that writes everything before it reads.
type boundedPipe struct {
	mutex        sync.Mutex
	changed      *sync.Cond
	data         []byte
	limit        int
	writerClosed bool
	readerClosed bool
}

func newBoundedPipe(limit int) *boundedPipe {
	pipe := &boundedPipe{limit: limit}
	pipe.changed = sync.NewCond(&pipe.mutex)
	return pipe
}

func (p *boundedPipe) Write(bytesArg []byte) (int, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	written := 0
	for len(bytesArg) > 0 {
		for len(p.data) >= p.limit && !p.readerClosed && !p.writerClosed {
			p.changed.Wait()
		}
		if p.readerClosed || p.writerClosed {
			return written, io.ErrClosedPipe
		}
		count := min(p.limit-len(p.data), len(bytesArg))
		p.data = append(p.data, bytesArg[:count]...)
		bytesArg = bytesArg[count:]
		written += count
		p.changed.Broadcast()
	}
	return written, nil
}

func (p *boundedPipe) Read(buffer []byte) (int, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	for len(p.data) == 0 && !p.writerClosed && !p.readerClosed {
		p.changed.Wait()
	}
	if len(p.data) == 0 {
		if p.readerClosed {
			return 0, io.ErrClosedPipe
		}
		return 0, io.EOF
	}
	count := copy(buffer, p.data)
	p.data = append(p.data[:0], p.data[count:]...)
	p.changed.Broadcast()
	return count, nil
}

func (p *boundedPipe) closeWriter() {
	p.mutex.Lock()
	p.writerClosed = true
	p.changed.Broadcast()
	p.mutex.Unlock()
}

func (p *boundedPipe) closeReader() {
	p.mutex.Lock()
	p.readerClosed = true
	p.changed.Broadcast()
	p.mutex.Unlock()
}

// duplexEnd is one end of `tokio::io::duplex`. Closing it is dropping the
// stream: the other end reads what was buffered and then the end of the
// stream, and its writes fail.
type duplexEnd struct {
	in  *boundedPipe
	out *boundedPipe
}

func newDuplex(limit int) (*duplexEnd, *duplexEnd) {
	toSecond := newBoundedPipe(limit)
	toFirst := newBoundedPipe(limit)
	return &duplexEnd{in: toFirst, out: toSecond}, &duplexEnd{in: toSecond, out: toFirst}
}

func (e *duplexEnd) Read(buffer []byte) (int, error)    { return e.in.Read(buffer) }
func (e *duplexEnd) Write(bytesArg []byte) (int, error) { return e.out.Write(bytesArg) }

func (e *duplexEnd) Close() error {
	e.out.closeWriter()
	e.in.closeReader()
	return nil
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	inner io.Writer
	bytes *atomic.Int64
}

func (w countingWriter) Write(bytesArg []byte) (int, error) {
	count, err := w.inner.Write(bytesArg)
	w.bytes.Add(int64(count))
	return count, err
}

// transferPipe is `pipe()`: 64 KiB, the buffer size that deadlocks a sender
// that writes everything first.
type transferPipe struct {
	sender   *duplexEnd
	receiver *duplexEnd
	bytes    *atomic.Int64
}

func newTransferPipe() *transferPipe {
	sender, receiver := newDuplex(64 * 1024)
	return &transferPipe{sender: sender, receiver: receiver, bytes: new(atomic.Int64)}
}

// writer is the sender's writing half, counted.
func (p *transferPipe) writer() io.Writer {
	return countingWriter{inner: p.sender, bytes: p.bytes}
}

// spawnTransferReceiver is `spawn_receiver`: the receiver runs on its end of
// the stream, which is dropped when it returns.
func spawnTransferReceiver(config ReceiverConfig, end *duplexEnd) <-chan error {
	done := make(chan error, 1)
	go func() {
		err := RunReceiver(context.Background(), config, end, end)
		_ = end.Close()
		done <- err
	}()
	return done
}

type transferWorld struct {
	root     string
	aData    string
	aConfig  string
	aHome    string
	aWiki    string
	bData    string
	bConfig  string
	bHome    string
	bWiki    string
	opencode *store.Connection
}

func transferWrite(t *testing.T, path string, contents []byte) {
	t.Helper()
	requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
	requireNoError(t, os.WriteFile(path, contents, 0o666))
}

func transferBig(seed int64, length int) []byte {
	contents := make([]byte, 0, length)
	for id := seed; len(contents) < length; id++ {
		contents = append(contents, pinTestRow(id, 4096)...)
	}
	return contents[:length]
}

func transferWalDatabase(t *testing.T, path string, rows int64) *store.Connection {
	t.Helper()
	connection, err := transferWalDatabaseErr(path, rows)
	requireNoError(t, err)
	return connection
}

// transferWalDatabaseErr is `wal_database`, for a caller that is not the
// test's own goroutine.
func transferWalDatabaseErr(path string, rows int64) (*store.Connection, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	connection, err := store.OpenConnection(path)
	if err != nil {
		return nil, err
	}
	_, err = connection.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;" +
		" CREATE TABLE IF NOT EXISTS scratch(id INTEGER PRIMARY KEY, v BLOB NOT NULL);")
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	if err := transferInsertRowsErr(connection, 0, rows); err != nil {
		_ = connection.Close()
		return nil, err
	}
	return connection, nil
}

// transferDropDatabase closes a connection, as dropping it does.
func transferDropDatabase(t *testing.T, connection *store.Connection) {
	t.Helper()
	requireNoError(t, connection.Close())
}

func transferInsertRows(t *testing.T, connection *store.Connection, from int64, count int64) {
	t.Helper()
	requireNoError(t, transferInsertRowsErr(connection, from, count))
}

func transferInsertRowsErr(connection *store.Connection, from int64, count int64) error {
	transaction, err := connection.Begin()
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	for id := from; id < from+count; id++ {
		if _, err := transaction.Exec("INSERT INTO scratch(id, v) VALUES (?1, ?2)", id, pinTestRow(id, 4096)); err != nil {
			return err
		}
	}
	return transaction.Commit()
}

func transferCountRows(t *testing.T, path string) int64 {
	t.Helper()
	connection, err := store.OpenConnection(path)
	requireNoError(t, err)
	defer connection.Close()
	var count int64
	requireNoError(t, connection.QueryRow("SELECT count(*) FROM scratch").Scan(&count))
	return count
}

func transferSession() core.SessionRecord {
	session := store.TestSession("one", "bundle")
	session.Checkpoint = nil
	session.TargetTemplateID = "localhost"
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &settings
	return session
}

func newTransferWorld(t *testing.T) *transferWorld {
	t.Helper()
	root := t.TempDir()
	world := &transferWorld{
		root:    root,
		aData:   filepath.Join(root, "a/data"),
		aConfig: filepath.Join(root, "a/home/.config/mjolnir"),
		aHome:   filepath.Join(root, "a/home"),
		aWiki:   filepath.Join(root, "a/wiki/index.db"),
		bData:   filepath.Join(root, "b/data"),
		bConfig: filepath.Join(root, "b/home/.config/mjolnir"),
		bHome:   filepath.Join(root, "b/home"),
		bWiki:   filepath.Join(root, "b/wiki/index.db"),
	}
	db := core.DataLayoutAt(world.aData).Database()
	one := transferSession()
	one.Target = core.TargetLocatorLocalBare{WorkerRoot: core.DataLayoutAt(world.aData).WorkerRoot("one")}
	project := filepath.Join(world.aHome, "project")
	one.ProjectDirectory = &project
	requireNoError(t, os.MkdirAll(project, 0o777))
	requireNoError(t, store.SaveSessionTo(db, &one))
	connection, err := store.OpenConnection(db)
	requireNoError(t, err)
	_, err = connection.Exec("PRAGMA journal_mode=WAL; CREATE TABLE scratch(id INTEGER PRIMARY KEY, v BLOB NOT NULL);")
	requireNoError(t, err)
	transferDropDatabase(t, connection)
	// Three thousand 4 KiB rows: a database of about twelve 1 MiB blocks.
	scratch, err := store.OpenConnection(db)
	requireNoError(t, err)
	transferInsertRows(t, scratch, 0, 3000)
	transferDropDatabase(t, scratch)

	transferWrite(t, filepath.Join(world.aData, "instance-identity"), []byte("identity-a\n"))
	transferWrite(t, filepath.Join(world.aData, "api-token"), []byte("token"))
	transferWrite(t, filepath.Join(world.aData, "sessions/one/attachments/big.bin"), transferBig(1, 3*1024*1024+123))
	transferWrite(t, filepath.Join(world.aData, "sessions/one/attachments.deleted"), []byte{})
	transferWrite(t, filepath.Join(world.aData, "sessions/one/attachments.lock"), []byte("lock"))
	requireNoError(t, os.MkdirAll(filepath.Join(world.aData, "sessions/empty-dir"), 0o777))
	transferWrite(t, filepath.Join(world.aData, "tool-details/a/b.bin"), transferBig(9, 1_500_000))
	transferWrite(t, filepath.Join(world.aData, "tool-details/a/keep.txt"), []byte("keep"))
	transferWrite(t, filepath.Join(world.aData, "projects/x/memory/notes.md"), []byte("notes"))
	transferWrite(t, filepath.Join(world.aData, "unknown-user-file"), []byte("mine"))
	transferWrite(t, filepath.Join(world.aData, "workers/one/state"), []byte("local worker"))
	transferWrite(t, filepath.Join(world.aData, "daemon.log"), []byte("log"))

	requireNoError(t, os.MkdirAll(world.aConfig, 0o777))
	requireNoError(t, core.DefaultConfig().SaveTo(filepath.Join(world.aConfig, "config.toml")))
	transferWrite(t, filepath.Join(world.aConfig, "ec2/x/key"), []byte("ec2 key"))
	transferWrite(t, filepath.Join(world.aConfig, "ec2", core.Ec2OwnerFile), []byte(db))
	transferWrite(t, filepath.Join(world.aConfig, "ec2", core.Ec2OwnerLockFile), []byte{})
	transferWrite(t, filepath.Join(world.aHome, "secrets/actual"), []byte("credential"))
	requireNoError(t, os.MkdirAll(filepath.Join(world.aConfig, "keys"), 0o777))
	requireNoError(t, os.Symlink(filepath.Join(world.aHome, "secrets/actual"), filepath.Join(world.aConfig, "keys/linked")))

	transferWrite(t, filepath.Join(world.aHome, ".codex-personal/auth.json"), []byte(`{"a":1}`))
	requireNoError(t, os.Symlink("/nonexistent/absolute", filepath.Join(world.aHome, ".codex-personal/dangling")))
	transferWrite(t, filepath.Join(world.aHome, ".secrets/token-target"), []byte("private token"))
	requireNoError(t, os.Symlink(filepath.Join(world.aHome, ".secrets/token-target"), filepath.Join(world.aHome, ".secrets/token")))
	// A credential inside a copied profile home, and a profile home that is
	// itself a link to a directory elsewhere.
	transferWrite(t, filepath.Join(world.aHome, ".codex-personal/ssh_key"), []byte("ssh key"))
	outside := filepath.Join(filepath.Dir(world.aHome), "outside-profile")
	transferWrite(t, filepath.Join(outside, "auth.json"), []byte(`{"linked":1}`))
	transferWrite(t, filepath.Join(outside, "history.jsonl"), []byte("history"))
	requireNoError(t, os.Symlink(outside, filepath.Join(world.aHome, ".codex-linked")))
	// OpenCode's live database: its newest rows exist only in the WAL. The
	// connection stays open for the whole test, as the leaked one does.
	world.opencode = transferWalDatabase(t, filepath.Join(world.aHome, ".codex-personal/opencode.db"), 300)
	t.Cleanup(func() { _ = world.opencode.Close() })

	transferDropDatabase(t, transferWalDatabase(t, world.aWiki, 600))
	return world
}

func (w *transferWorld) plan(t *testing.T) SenderPlan {
	t.Helper()
	layout, err := newMigrationSourceLayout(w.aData, w.aConfig, w.aWiki, false)
	requireNoError(t, err)
	layout.RequiredFiles[scanKey{TransferScopeConfig, "keys/linked"}] = struct{}{}
	return SenderPlan{
		migrationSourceLayout: layout,
		HomeCopies: []HomeCopy{
			{
				Source:      filepath.Join(w.aHome, ".codex-personal"),
				Destination: filepath.Join(w.bHome, ".codex-personal"),
				Private:     false,
			},
			{
				Source:      filepath.Join(w.aHome, ".codex-personal/ssh_key"),
				Destination: filepath.Join(w.bHome, ".codex-personal/ssh_key"),
				Private:     true,
			},
			{
				Source:      filepath.Join(w.aHome, ".codex-linked"),
				Destination: filepath.Join(w.bHome, ".codex-linked"),
				Private:     false,
			},
			{
				Source:      filepath.Join(w.aHome, ".secrets/token"),
				Destination: filepath.Join(w.bHome, ".secrets/token"),
				Private:     true,
			},
		},
		MigrateSessionwiki: true,
		WarmBasePass:       true,
		PinCommand:         pinTestPinCommand,
	}
}

func (w *transferWorld) receiver(hook PublicationHook) ReceiverConfig {
	return ReceiverConfig{
		DataDir:       w.bData,
		ConfigDir:     w.bConfig,
		HomeDir:       w.bHome,
		SessionwikiDb: w.bWiki,
		StartDaemon:   nil,
		Hook:          hook,
	}
}

func (w *transferWorld) fence(at string) store.StoreFenceRecord {
	return store.StoreFenceRecord{
		Destination:   "b",
		FencedAt:      at,
		FencedHost:    "a",
		FencedDataDir: w.aData,
		Note:          nil,
	}
}

// transferHooks is the source's side of the cutover as the tests run it.
type transferHooks struct {
	t                    *testing.T
	aDb                  string
	fenceRecord          store.StoreFenceRecord
	world                *transferWorld
	overwriteSessionwiki bool
	log                  []string
}

func newTransferHooks(t *testing.T, world *transferWorld, fence store.StoreFenceRecord) *transferHooks {
	return &transferHooks{
		t:           t,
		aDb:         core.DataLayoutAt(world.aData).Database(),
		fenceRecord: fence,
		world:       world,
	}
}

func (h *transferHooks) StopAndLock(ctx context.Context) error {
	h.log = append(h.log, "stop")
	return nil
}

func (h *transferHooks) Recheck(ctx context.Context, pinnedUserVersion int64, layout *migrationSourceLayout) error {
	if pinnedUserVersion != store.StoreSchemaVersion {
		h.t.Fatalf("pinned user version = %d, want %d", pinnedUserVersion, store.StoreSchemaVersion)
	}
	h.log = append(h.log, "recheck")
	if !layout.shared {
		return nil
	}
	connection, err := openDb(h.aDb)
	if err != nil {
		return err
	}
	defer connection.Close()
	check, err := store.InspectMigrationPreconditions(connection, layout.dataDir)
	if err != nil {
		return err
	}
	return layout.setLocalWorkers(check.LocalBareWorkerIDs)
}

func (h *transferHooks) Fence(ctx context.Context, stageID *string) (store.StoreFenceRecord, error) {
	h.log = append(h.log, "fence")
	if err := store.SetStoreFenceFile(h.aDb, &h.fenceRecord); err != nil {
		return store.StoreFenceRecord{}, err
	}
	return h.fenceRecord, nil
}

func (h *transferHooks) ClearFence(ctx context.Context) error {
	h.log = append(h.log, "clear")
	return store.ClearStoreFenceFile(h.aDb, &h.fenceRecord)
}

func (h *transferHooks) BuildCommit(ctx context.Context, fence *store.StoreFenceRecord, destination *HelloAck, homeTargets []HomeTarget) (CommitPublication, error) {
	h.log = append(h.log, "build")
	world := h.world
	sourceSSH := core.SshConnection{Host: "source", User: nil, IdentityFile: nil, ExtraArgs: nil}
	machine, err := core.NewMachineID("source")
	if err != nil {
		return CommitPublication{}, err
	}
	return CommitPublication{
		RewriteSpec: store.MigrationRewriteSpec{
			ExpectedFence:     *fence,
			OldDataRoot:       world.aData,
			NewDataRoot:       world.bData,
			OldConfigRoot:     world.aConfig,
			NewConfigRoot:     world.bConfig,
			OldHome:           world.aHome,
			NewHome:           world.bHome,
			RemoteTemplateIDs: nil,
			SourceSSH:         sourceSSH,
			SourceMachineID:   machine,
			SourceTemplates:   store.SourceTemplateMap{},
			PinnedMemoryKeys:  map[string]string{},
			StagedSessionsDir: "",
		},
		ConfigRewriteSpec: StagedConfigRewriteSpec{
			OldConfigRoot:            world.aConfig,
			NewConfigRoot:            world.bConfig,
			OldHome:                  world.aHome,
			NewHome:                  world.bHome,
			SourceMachineID:          machine,
			SourceSSH:                sourceSSH,
			HistoricalLocalTemplates: map[string]map[string]struct{}{"localhost": {"local-bare": {}}},
		},
		HomeTargets:          append([]HomeTarget(nil), homeTargets...),
		MigrateSessionwiki:   true,
		OverwriteSessionwiki: h.overwriteSessionwiki,
		StartDaemon:          false,
	}, nil
}

func (h *transferHooks) Rollback(ctx context.Context) error {
	h.log = append(h.log, "rollback")
	return nil
}

func (h *transferHooks) Activated(ctx context.Context, summary *PublicationSummary) error {
	h.log = append(h.log, "activated")
	return nil
}
