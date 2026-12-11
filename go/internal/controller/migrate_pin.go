// Port of mj-controller/src/migrate/pin.rs.

// A separate-process SQLite WAL read pin.
//
// SQLite holds POSIX `fcntl` byte-range locks, and POSIX drops every lock a
// process holds on a file when that process closes *any* descriptor for it.
// A process that holds a WAL read transaction and also reads the database file
// with ordinary file I/O therefore loses its read mark without noticing: the
// daemon's last connection can then checkpoint and delete the WAL, and the
// pinned snapshot silently vanishes.
//
// The structure that makes this impossible: [`run_pin_helper`] runs in its own
// OS process (`mj migrate-pin`) and touches the database only through
// `rusqlite`. The sender process reads raw bytes and never holds a SQLite
// connection that must survive those reads. The kernel isolates the two.

package controller

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// First token of the line [`run_pin_helper`] prints when the pin is held.
// The sender looks for it anywhere in a line and ignores other output.
const readyPrefix = "MJ-PIN-READY "

const release = "RELEASE"

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type PinReady struct {
	UserVersion int64  `json:"user_version"`
	JournalMode string `json:"journal_mode"`
}

// Hold a WAL read transaction on `db_path` until `RELEASE` or end of input.
//
// This function must run in a process that does nothing else with `db_path`:
// it never opens the file directly, only through SQLite.
func RunPinHelper(dbPath string, stdin *bufio.Reader, stdout io.Writer) error {
	// Best effort: start from an empty WAL so the pin generation is short.
	// A busy database (a live daemon) is the normal case and is not an error.
	if err := checkpointTruncateBriefly(dbPath); err != nil {
		slog.Debug("pin helper skipped the initial WAL checkpoint", "error", err)
	}

	pin, err := store.OpenConnectionReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("open %s read-only: %w", dbPath, err)
	}
	defer pin.Close()
	if _, err := pin.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		return err
	}
	// The read mark is taken by the first read inside the transaction.
	if _, err := pin.Exec("BEGIN DEFERRED"); err != nil {
		return err
	}
	var one int64
	if err := pin.QueryRow("SELECT 1 FROM sqlite_master LIMIT 1").Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("take the WAL read mark: %w", err)
	}
	var journalMode string
	if err := pin.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return err
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("%s is in journal mode %s, not wal; it cannot be pinned", dbPath, core.RustDebugString(journalMode))
	}
	var userVersion int64
	if err := pin.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		return err
	}
	ready, err := core.SerdeJSON(PinReady{UserVersion: userVersion, JournalMode: journalMode})
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "%s%s\n", readyPrefix, ready); err != nil {
		return err
	}
	if flusher, ok := stdout.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return err
		}
	}

	for {
		line, err := stdin.ReadString('\n')
		if strings.TrimSpace(line) == release {
			break
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	// Rolling back ends the read transaction cleanly; end of input does too.
	if _, err := pin.Exec("ROLLBACK"); err != nil {
		return err
	}
	return nil
}

func checkpointTruncateBriefly(dbPath string) error {
	connection, err := store.OpenConnectionReadWrite(dbPath)
	if err != nil {
		return err
	}
	defer connection.Close()
	if _, err := connection.Exec("PRAGMA busy_timeout = 200"); err != nil {
		return err
	}
	var busy int64
	return connection.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, new(int64), new(int64))
}

// What the sender sees of `<db>-wal`. Inspected by the sender process, never
// by [`run_pin_helper`].
type WalIdentity struct {
	Exists bool
	Inode  *uint64
	Header *[32]byte
	Size   uint64
}

const walMagicBigEndianChecksum uint32 = 0x377f0682

const walMagicLittleEndianChecksum uint32 = 0x377f0683

func WalPath(dbPath string) string {
	return dbPath + "-wal"
}

// Rust: `WalIdentity::inspect`.
func WalIdentityInspect(dbPath string) (WalIdentity, error) {
	path := WalPath(dbPath)
	metadata, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return WalIdentity{Exists: false, Inode: nil, Header: nil, Size: 0}, nil
	}
	if err != nil {
		return WalIdentity{}, fmt.Errorf("inspect %s: %w", path, err)
	}
	size := uint64(metadata.Size())
	var header *[32]byte
	if size >= 32 {
		var bytesRead [32]byte
		// The WAL file, not the database: reading it never disturbs the pin.
		if err := readWalHeader(path, &bytesRead); err != nil {
			return WalIdentity{}, fmt.Errorf("read WAL header %s: %w", path, err)
		}
		header = &bytesRead
	}
	return WalIdentity{
		Exists: true,
		Inode:  walInode(metadata),
		Header: header,
		Size:   size,
	}, nil
}

func readWalHeader(path string, header *[32]byte) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	_, err = io.ReadFull(file, header[:])
	return err
}

func (w *WalIdentity) hasValidHeader() bool {
	if w.Header == nil {
		return false
	}
	header := w.Header
	magic := uint32(header[0])<<24 | uint32(header[1])<<16 | uint32(header[2])<<8 | uint32(header[3])
	saltsSet := false
	for _, b := range header[16:24] {
		if b != 0 {
			saltsSet = true
		}
	}
	return (magic == walMagicBigEndianChecksum || magic == walMagicLittleEndianChecksum) && saltsSet
}

// Whether `after` is the same WAL generation as `self`, or its first one.
//
// With a pin held a WAL cannot be reset, so an existing WAL keeps its
// inode and 32-byte header (magic, version, page size, checkpoint
// sequence, salts) and only grows. A WAL that was absent or empty at pin
// time may gain its first header. Anything else means the pin lost its
// hold and a copied base plus WAL would not reproduce the source.
func (w *WalIdentity) IsValidContinuation(after *WalIdentity) bool {
	if !w.Exists || w.Size < 32 {
		return !after.Exists || after.Size == 0 || after.hasValidHeader()
	}
	return after.Exists &&
		optionalEqual(after.Inode, w.Inode) &&
		optionalHeaderEqual(after.Header, w.Header) &&
		after.Size >= w.Size
}

func optionalEqual(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func optionalHeaderEqual(a, b *[32]byte) bool {
	if a == nil || b == nil {
		return a == b
	}
	return bytes.Equal(a[:], b[:])
}

// A running `mj migrate-pin` child holding one database's read mark.
type PinHandle struct {
	child *core.SupervisedPipeChild
	stdin io.WriteCloser
	// Held so the helper's stdout pipe stays open until release or drop.
	stdout *bufio.Reader
	ready  PinReady
}

// Start `command` (`mj migrate-pin --db <path>`) and wait until it reports
// that the read transaction is open.
// Rust: `PinHandle::spawn`.
func PinHandleSpawn(ctx context.Context, command *exec.Cmd) (PinHandle, error) {
	child, err := core.SupervisedPipeChildSpawn(command)
	if err != nil {
		return PinHandle{}, err
	}
	stdin := child.TakeStdin()
	if stdin == nil {
		child.Close()
		return PinHandle{}, errors.New("pin helper has no stdin")
	}
	stdoutPipe := child.TakeStdout()
	if stdoutPipe == nil {
		child.Close()
		return PinHandle{}, errors.New("pin helper has no stdout")
	}
	// The helper dies with a cancelled caller, as dropping the future that
	// owns the child does.
	stopWatching := context.AfterFunc(ctx, child.Close)
	defer stopWatching()
	stdout := bufio.NewReader(stdoutPipe)
	var ready PinReady
	for {
		line, readErr := stdout.ReadString('\n')
		if line == "" && readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				child.Close()
				return PinHandle{}, ctxErr
			}
			if !errors.Is(readErr, io.EOF) {
				child.Close()
				return PinHandle{}, readErr
			}
			status, waitErr := child.Wait(ctx)
			var outcome any = status
			if waitErr != nil {
				outcome = nil
			}
			stderr := strings.TrimSpace(strings.ToValidUTF8(string(child.Stderr()), "�"))
			child.Close()
			return PinHandle{}, fmt.Errorf("pin helper exited before holding the database (%v): %s", outcome, stderr)
		}
		// The marker may follow other text on its line, such as a test harness's.
		if _, payload, found := strings.Cut(line, readyPrefix); found {
			if err := core.SerdeDecodeStruct([]byte(payload), &ready, false); err != nil {
				child.Close()
				return PinHandle{}, fmt.Errorf("parse pin helper readiness: %w", err)
			}
			break
		}
	}
	return PinHandle{child: child, stdin: stdin, stdout: stdout, ready: ready}, nil
}

func (p *PinHandle) UserVersion() int64 {
	return p.ready.UserVersion
}

// Fail if the helper exited; its read mark is gone with it.
func (p *PinHandle) EnsureAlive() error {
	if status, waitErr, exited := p.child.TryExited(); exited {
		var outcome any = status
		if waitErr != nil {
			outcome = waitErr
		}
		stderr := strings.TrimSpace(strings.ToValidUTF8(string(p.child.Stderr()), "�"))
		return fmt.Errorf("database pin was lost: helper exited (%v): %s", outcome, stderr)
	}
	return nil
}

// Ask the helper to end its transaction and wait for a clean exit.
func (p *PinHandle) Release(ctx context.Context) error {
	defer p.child.Close()
	if stdin := p.stdin; stdin != nil {
		p.stdin = nil
		_, writeErr := io.WriteString(stdin, release+"\n")
		closeErr := stdin.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	status, err := p.child.Wait(ctx)
	if err != nil {
		return err
	}
	if !status.Success() {
		stderr := strings.TrimSpace(strings.ToValidUTF8(string(p.child.Stderr()), "�"))
		return fmt.Errorf("pin helper failed (%s): %s", status, stderr)
	}
	return nil
}
