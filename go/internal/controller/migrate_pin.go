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
	"context"
	"io"
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	panic("unported: mj-controller/src/migrate/pin.rs run_pin_helper")
}

func checkpointTruncateBriefly(dbPath string) error {
	panic("unported: mj-controller/src/migrate/pin.rs checkpoint_truncate_briefly")
}

// What the sender sees of `<db>-wal`. Inspected by the sender process, never
// by [`run_pin_helper`].
type WalIdentity struct {
	Exists bool
	Inode  *uint64
	Header *[]byte
	Size   uint64
}

const walMagicBigEndianChecksum uint32 = 0x377f0682

const walMagicLittleEndianChecksum uint32 = 0x377f0683

func WalPath(dbPath string) string {
	panic("unported: mj-controller/src/migrate/pin.rs wal_path")
}

// Rust: `WalIdentity::inspect`.
func WalIdentityInspect(dbPath string) (WalIdentity, error) {
	panic("unported: mj-controller/src/migrate/pin.rs WalIdentity::inspect")
}

func (w *WalIdentity) hasValidHeader() bool {
	panic("unported: mj-controller/src/migrate/pin.rs WalIdentity::has_valid_header")
}

// Whether `after` is the same WAL generation as `self`, or its first one.
//
// With a pin held a WAL cannot be reset, so an existing WAL keeps its
// inode and 32-byte header (magic, version, page size, checkpoint
// sequence, salts) and only grows. A WAL that was absent or empty at pin
// time may gain its first header. Anything else means the pin lost its
// hold and a copied base plus WAL would not reproduce the source.
func (w *WalIdentity) IsValidContinuation(after *WalIdentity) bool {
	panic("unported: mj-controller/src/migrate/pin.rs WalIdentity::is_valid_continuation")
}

// A running `mj migrate-pin` child holding one database's read mark.
type PinHandle struct {
	child core.SupervisedPipeChild
	stdin io.WriteCloser
	// Held so the helper's stdout pipe stays open until release or drop.
	stdout *bufio.Reader
	ready  PinReady
}

// Start `command` (`mj migrate-pin --db <path>`) and wait until it reports
// that the read transaction is open.
// Rust: `PinHandle::spawn`.
func PinHandleSpawn(ctx context.Context, command *exec.Cmd) (PinHandle, error) {
	panic("unported: mj-controller/src/migrate/pin.rs PinHandle::spawn")
}

func (p *PinHandle) UserVersion() int64 {
	panic("unported: mj-controller/src/migrate/pin.rs PinHandle::user_version")
}

// Fail if the helper exited; its read mark is gone with it.
func (p *PinHandle) EnsureAlive() error {
	panic("unported: mj-controller/src/migrate/pin.rs PinHandle::ensure_alive")
}

// Ask the helper to end its transaction and wait for a clean exit.
func (p *PinHandle) Release(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/pin.rs PinHandle::release")
}
